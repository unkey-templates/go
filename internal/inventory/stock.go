package inventory

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

type adjustmentInput struct {
	ProductID   string `json:"productId"`
	WarehouseID string `json:"warehouseId"`
	Delta       int64  `json:"delta"`
	Reason      string `json:"reason"`
}

type transferInput struct {
	ProductID       string `json:"productId"`
	FromWarehouseID string `json:"fromWarehouseId"`
	ToWarehouseID   string `json:"toWarehouseId"`
	Quantity        int64  `json:"quantity"`
	Reason          string `json:"reason"`
}

func (s *Server) stockRoutes() []*route {
	stockFilters := []parameter{
		filter("productId", "Only this product.", uuidSchema()),
		filter("warehouseId", "Only this warehouse.", uuidSchema()),
	}
	return []*route{
		{
			method: "GET", path: "/stock", summary: "List stock by product and warehouse", tag: "Stock", operationID: "listStock",
			permission: PermRead, response: Page[Stock]{}, status: 200, query: pagination(stockFilters...),
			handle: func(r *request) (result, error) {
				q := r.scoped("s")
				addStockFilters(r, q, "s")
				return list(r, s.db, stockSelect, "s", q, func(v Stock) int64 { return v.Seq })
			},
		},
		{
			method: "POST", path: "/stock/adjustments", summary: "Receive, remove, or correct stock", tag: "Stock", operationID: "adjustStock",
			permission: PermWrite, response: StockChange{}, status: 201, idempotent: true,
			input: object([]string{"productId", "warehouseId", "delta", "reason"}, map[string]schema{
				"productId": uuidSchema(), "warehouseId": uuidSchema(),
				"delta":  integer(-1000000, 1000000),
				"reason": text(1, 500),
			}),
			handle: func(r *request) (result, error) {
				var in adjustmentInput
				if err := decode(r.body, &in); err != nil {
					return result{}, err
				}
				if in.Delta == 0 {
					return result{}, invalid("delta", "must not be zero")
				}
				return s.mutate(r, func(t pgx.Tx) (result, error) {
					ch, err := adjust(r.Context(), t, r.workspace(), in, r.actor())
					return result{status: http.StatusCreated, body: ch}, err
				})
			},
		},
		{
			method: "POST", path: "/stock/transfers", summary: "Transfer available stock between warehouses", tag: "Stock", operationID: "transferStock",
			permission: PermWrite, response: Transfer{}, status: 201, idempotent: true,
			input: object([]string{"productId", "fromWarehouseId", "toWarehouseId", "quantity", "reason"}, map[string]schema{
				"productId": uuidSchema(), "fromWarehouseId": uuidSchema(), "toWarehouseId": uuidSchema(),
				"quantity": integer(1, 1000000), "reason": text(1, 500),
			}),
			handle: s.transferStock,
		},
		{
			method: "GET", path: "/movements", summary: "List the stock ledger, newest first", tag: "Stock", operationID: "listMovements",
			permission: PermRead, response: Page[Movement]{}, status: 200,
			query: pagination(append(append([]parameter{}, stockFilters...),
				filter("orderId", "Only movements for this order.", uuidSchema()),
				filter("kind", "Movement type.", enum("adjustment", "transfer_in", "transfer_out", "reserve", "release", "ship")))...),
			handle: func(r *request) (result, error) {
				q := r.scoped("m")
				addStockFilters(r, q, "m")
				if v := r.query.Get("orderId"); v != "" {
					q.add("m.order_id = " + q.arg(v) + "::uuid")
				}
				if v := r.query.Get("kind"); v != "" {
					q.add("m.kind = " + q.arg(v))
				}
				return list(r, s.db, movementSelect, "m", q, func(v Movement) int64 { return v.Seq })
			},
		},
		{
			method: "GET", path: "/summary", summary: "Get inventory totals", tag: "Reports", operationID: "getSummary",
			permission: PermRead, response: Summary{}, status: 200,
			handle: func(r *request) (result, error) {
				sum, err := one[Summary](r.Context(), s.db, `SELECT
					(SELECT count(*) FROM products WHERE workspace_id=$1::uuid AND NOT archived) AS products,
					(SELECT count(*) FROM warehouses WHERE workspace_id=$1::uuid) AS warehouses,
					(SELECT COALESCE(sum(on_hand),0)::bigint FROM stock WHERE workspace_id=$1::uuid) AS units_on_hand,
					(SELECT COALESCE(sum(reserved),0)::bigint FROM stock WHERE workspace_id=$1::uuid) AS units_reserved,
					(SELECT count(*) FROM (`+productSelect+` WHERE p.workspace_id=$1::uuid) x WHERE x.low_stock) AS low_stock,
					(SELECT count(*) FROM orders WHERE workspace_id=$1::uuid AND status='reserved') AS open_orders,
					(SELECT COALESCE(sum(s.on_hand * p.price_cents),0)::bigint FROM stock s JOIN products p ON p.id=s.product_id WHERE s.workspace_id=$1::uuid) AS inventory_value`, r.workspace())
				sum.Currency = "USD"
				return ok(sum), err
			},
		},
		{
			method: "GET", path: "/reports/stock.csv", summary: "Export all stock levels as CSV", tag: "Reports", operationID: "exportStock",
			permission: PermRead, status: 200, handle: s.exportStock, query: stockFilters,
		},
	}
}

func addStockFilters(r *request, q *queryBuilder, alias string) {
	if v := r.query.Get("productId"); v != "" {
		q.add(alias + ".product_id = " + q.arg(v) + "::uuid")
	}
	if v := r.query.Get("warehouseId"); v != "" {
		q.add(alias + ".warehouse_id = " + q.arg(v) + "::uuid")
	}
}

func requireWarehouse(ctx context.Context, t pgx.Tx, workspaceID, id string) error {
	var found string
	err := t.QueryRow(ctx, "SELECT id::text FROM warehouses WHERE workspace_id=$1::uuid AND id=$2::uuid FOR KEY SHARE", workspaceID, id).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound("Warehouse")
	}
	return err
}

func archivedProduct(p lockedProduct) error {
	if p.Archived {
		return conflict("Product " + p.SKU + " is archived")
	}
	return nil
}

func adjust(ctx context.Context, t pgx.Tx, workspaceID string, in adjustmentInput, actor string) (StockChange, error) {
	p, err := lockProduct(ctx, t, workspaceID, in.ProductID)
	if err != nil {
		return StockChange{}, err
	}
	if in.Delta > 0 {
		if err := archivedProduct(p); err != nil {
			return StockChange{}, err
		}
	}
	if err := requireWarehouse(ctx, t, workspaceID, in.WarehouseID); err != nil {
		return StockChange{}, err
	}
	return recordChange(ctx, t, movementInput{
		workspaceID: workspaceID, productID: p.ID, warehouseID: in.WarehouseID, kind: "adjustment",
		onHand: in.Delta, reason: strings.TrimSpace(in.Reason), actor: actor,
	})
}

func (s *Server) transferStock(r *request) (result, error) {
	var in transferInput
	if err := decode(r.body, &in); err != nil {
		return result{}, err
	}
	if strings.EqualFold(in.FromWarehouseID, in.ToWarehouseID) {
		return result{}, invalid("toWarehouseId", "must differ from fromWarehouseId")
	}
	return s.mutate(r, func(t pgx.Tx) (result, error) {
		ctx := r.Context()
		p, err := lockProduct(ctx, t, r.workspace(), in.ProductID)
		if err != nil {
			return result{}, err
		}
		if err := requireWarehouse(ctx, t, r.workspace(), in.FromWarehouseID); err != nil {
			return result{}, err
		}
		if err := requireWarehouse(ctx, t, r.workspace(), in.ToWarehouseID); err != nil {
			return result{}, err
		}
		var id string
		if err := t.QueryRow(ctx, "SELECT gen_random_uuid()::text").Scan(&id); err != nil {
			return result{}, err
		}
		base := movementInput{workspaceID: r.workspace(), productID: p.ID, reason: strings.TrimSpace(in.Reason), actor: r.actor(), transferID: &id}
		out := base
		out.kind, out.warehouseID, out.onHand = "transfer_out", in.FromWarehouseID, -in.Quantity
		from, err := recordChange(ctx, t, out)
		if err != nil {
			return result{}, err
		}
		into := base
		into.kind, into.warehouseID, into.onHand = "transfer_in", in.ToWarehouseID, in.Quantity
		to, err := recordChange(ctx, t, into)
		if err != nil {
			return result{}, err
		}
		return result{status: http.StatusCreated, body: Transfer{TransferID: id, From: from, To: to}}, nil
	})
}

// csvSafe prevents spreadsheet applications from interpreting user text as formulas.
func csvSafe(v string) string {
	trimmed := strings.TrimLeft(v, " ")
	if trimmed == "" {
		return v
	}
	switch trimmed[0] {
	case '=', '+', '-', '@', '\t', '\r', '\n':
		return "'" + v
	}
	return v
}

func (s *Server) exportStock(r *request) (result, error) {
	q := r.scoped("s")
	addStockFilters(r, q, "s")
	rows, err := s.db.Query(r.Context(), stockSelect+q.sql()+" ORDER BY s.seq DESC", q.args...)
	if err != nil {
		return result{}, err
	}
	defer rows.Close()
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	if err := w.Write([]string{"sku", "product", "warehouse", "on_hand", "reserved", "available", "updated_at"}); err != nil {
		return result{}, err
	}
	for rows.Next() {
		st, err := pgx.RowToStructByNameLax[Stock](rows)
		if err != nil {
			return result{}, err
		}
		if err := w.Write([]string{
			csvSafe(st.SKU), csvSafe(st.ProductName), csvSafe(st.WarehouseCode),
			strconv.FormatInt(st.OnHand, 10), strconv.FormatInt(st.Reserved, 10),
			strconv.FormatInt(st.Available, 10), st.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		}); err != nil {
			return result{}, err
		}
	}
	if err := rows.Err(); err != nil {
		return result{}, err
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return result{}, err
	}
	r.w.Header().Set("Content-Disposition", "attachment; filename=\"stockroom-stock.csv\"")
	return result{status: http.StatusOK, body: buf.Bytes(), contentType: "text/csv; charset=utf-8"}, nil
}
