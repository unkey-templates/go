package inventory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
)

// mutate runs a write in a transaction. If the caller supplies an
// Idempotency-Key, the first successful response is stored in the same
// transaction and returned for identical retries by the same caller.
func (s *Server) mutate(r *request, fn func(pgx.Tx) (result, error)) (result, error) {
	return tx(r.Context(), s, pgx.TxOptions{}, func(t pgx.Tx) (result, error) {
		ctx := r.Context()
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			return fn(t)
		}
		p := principalFrom(ctx)
		scopeBytes, _ := json.Marshal([]string{p.KeySpaceID, p.Subject})
		scope := string(scopeBytes)
		if _, err := t.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", scope+"\n"+key); err != nil {
			return result{}, err
		}

		var canonical bytes.Buffer
		if len(r.body.data) > 0 {
			// encoding/json sorts map keys, so equivalent objects have the same fingerprint.
			dec := json.NewDecoder(bytes.NewReader(r.body.data))
			dec.UseNumber()
			var v any
			if err := dec.Decode(&v); err != nil {
				return result{}, err
			}
			if err := json.NewEncoder(&canonical).Encode(v); err != nil {
				return result{}, err
			}
		}
		sum := sha256.Sum256([]byte(r.Method + " " + r.URL.Path + "\n" + canonical.String()))
		fingerprint := hex.EncodeToString(sum[:])

		var storedFingerprint string
		var status int
		var response []byte
		err := t.QueryRow(ctx, "SELECT fingerprint, status, response FROM idempotency_keys WHERE scope=$1 AND key=$2", scope, key).
			Scan(&storedFingerprint, &status, &response)
		if err == nil {
			if storedFingerprint != fingerprint {
				return result{}, problem(409, "idempotency_conflict", "This Idempotency-Key was already used for a different request")
			}
			r.w.Header().Set("Idempotency-Replayed", "true")
			return result{status: status, body: json.RawMessage(response)}, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return result{}, err
		}
		res, err := fn(t)
		if err != nil {
			return result{}, err
		}
		data, err := encodeJSON(res.body)
		if err != nil {
			return result{}, err
		}
		if _, err := t.Exec(ctx, "INSERT INTO idempotency_keys (scope, key, fingerprint, status, response) VALUES ($1, $2, $3, $4, $5::jsonb)",
			scope, key, fingerprint, res.status, string(data)); err != nil {
			return result{}, err
		}
		return res, nil
	})
}

type movementInput struct {
	productID   string
	warehouseID string
	kind        string
	onHand      int64
	reserved    int64
	reason      string
	actor       string
	orderID     *string
	transferID  *string
}

// recordChange applies a stock change. The caller must hold the product lock.
func recordChange(ctx context.Context, t pgx.Tx, m movementInput) (StockChange, error) {
	if _, err := t.Exec(ctx, "INSERT INTO stock (product_id, warehouse_id) VALUES ($1::uuid, $2::uuid) ON CONFLICT (product_id, warehouse_id) DO NOTHING",
		m.productID, m.warehouseID); err != nil {
		return StockChange{}, err
	}
	st, err := one[Stock](ctx, t, stockSelect+" WHERE s.product_id=$1::uuid AND s.warehouse_id=$2::uuid FOR UPDATE OF s", m.productID, m.warehouseID)
	if err != nil {
		return StockChange{}, err
	}
	onHand := st.OnHand + m.onHand
	reserved := st.Reserved + m.reserved
	if onHand-reserved < 0 || reserved < 0 || onHand < 0 {
		if m.kind == "adjustment" || m.kind == "transfer_out" || m.kind == "reserve" {
			return StockChange{}, insufficientStock("Not enough available stock for " + st.SKU + " in warehouse " + st.WarehouseCode)
		}
		return StockChange{}, conflict("The stock change would violate inventory limits")
	}
	if onHand > 1000000000 {
		return StockChange{}, conflict("The stock change exceeds the maximum of 1000000000 units")
	}
	if _, err := t.Exec(ctx, "UPDATE stock SET on_hand=$2, reserved=$3, updated_at=now() WHERE id=$1::uuid", st.ID, onHand, reserved); err != nil {
		return StockChange{}, err
	}
	var mid string
	err = t.QueryRow(ctx, `INSERT INTO movements
		(product_id, warehouse_id, order_id, transfer_id, kind, on_hand_delta, reserved_delta, on_hand_after, reserved_after, reason, actor)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7, $8, $9, $10, $11) RETURNING id::text`,
		m.productID, m.warehouseID, m.orderID, m.transferID, m.kind, m.onHand, m.reserved, onHand, reserved, m.reason, m.actor).Scan(&mid)
	if err != nil {
		return StockChange{}, err
	}
	st, err = one[Stock](ctx, t, stockSelect+" WHERE s.id=$1::uuid", st.ID)
	if err != nil {
		return StockChange{}, err
	}
	mv, err := one[Movement](ctx, t, movementSelect+" WHERE m.id=$1::uuid", mid)
	return StockChange{Stock: st, Movement: mv}, err
}
