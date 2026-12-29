package inventory

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

type orderItemInput struct {
	ProductID string `json:"productId"`
	Quantity  int64  `json:"quantity"`
}

type orderInput struct {
	Reference   string           `json:"reference"`
	Customer    string           `json:"customer"`
	WarehouseID string           `json:"warehouseId"`
	Notes       string           `json:"notes"`
	Items       []orderItemInput `json:"items"`
}

func (s *Server) orderRoutes() []*route {
	return []*route{
		{
			method: "POST", path: "/orders", summary: "Create an order and reserve all of its items", tag: "Orders", operationID: "createOrder",
			permission: PermWrite, response: Order{}, status: 201, idempotent: true, handle: s.createOrder,
			input: object([]string{"reference", "customer", "warehouseId", "items"}, map[string]schema{
				"reference":   pattern(1, 64, "^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$"),
				"customer":    text(1, 160),
				"warehouseId": uuidSchema(),
				"notes":       str(0, 2000),
				"items": array(object([]string{"productId", "quantity"}, map[string]schema{
					"productId": uuidSchema(), "quantity": integer(1, 1000000),
				}), 1, 100),
			}),
		},
		{
			method: "GET", path: "/orders", summary: "List orders", tag: "Orders", operationID: "listOrders",
			permission: PermRead, response: Page[Order]{}, status: 200, handle: s.listOrders,
			query: pagination(
				filter("status", "Order status.", enum("reserved", "fulfilled", "cancelled")),
				filter("warehouseId", "Only this warehouse.", uuidSchema()),
				filter("q", "Case-insensitive search in reference and customer.", str(1, 160)),
			),
		},
		{
			method: "GET", path: "/orders/{id}", summary: "Get an order", tag: "Orders", operationID: "getOrder",
			permission: PermRead, response: Order{}, status: 200,
			handle: func(r *request) (result, error) {
				o, err := tx(r.Context(), s, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(t pgx.Tx) (Order, error) {
					return getOrder(r.Context(), t, r.workspace(), r.id(), false)
				})
				return ok(o), err
			},
		},
		{
			method: "POST", path: "/orders/{id}/fulfill", summary: "Ship a reserved order and deduct its stock", tag: "Orders", operationID: "fulfillOrder",
			permission: PermWrite, response: Order{}, status: 200,
			handle: func(r *request) (result, error) { return s.finishOrder(r, "fulfilled") },
		},
		{
			method: "POST", path: "/orders/{id}/cancel", summary: "Cancel a reserved order and release its stock", tag: "Orders", operationID: "cancelOrder",
			permission: PermWrite, response: Order{}, status: 200,
			handle: func(r *request) (result, error) { return s.finishOrder(r, "cancelled") },
		},
	}
}

func loadOrderItems(ctx context.Context, db queryer, workspaceID string, orders []Order) error {
	if len(orders) == 0 {
		return nil
	}
	ids := make([]string, len(orders))
	index := make(map[string]int, len(orders))
	for i := range orders {
		ids[i] = orders[i].ID
		index[orders[i].ID] = i
		orders[i].Items = []OrderItem{}
	}
	rows, err := db.Query(ctx, "SELECT order_id::text, product_id::text, sku, name, quantity, unit_price_cents FROM order_items WHERE workspace_id = $1::uuid AND order_id = ANY($2::uuid[]) ORDER BY order_id, product_id", workspaceID, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var orderID string
		var item OrderItem
		if err := rows.Scan(&orderID, &item.ProductID, &item.SKU, &item.Name, &item.Quantity, &item.UnitPriceCents); err != nil {
			return err
		}
		i := index[orderID]
		orders[i].Items = append(orders[i].Items, item)
	}
	return rows.Err()
}

func getOrder(ctx context.Context, db queryer, workspaceID, id string, lock bool) (Order, error) {
	sql := orderSelect + " WHERE o.workspace_id=$1::uuid AND o.id=$2::uuid"
	if lock {
		sql += " FOR UPDATE OF o"
	}
	o, err := one[Order](ctx, db, sql, workspaceID, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, notFound("Order")
	}
	if err != nil {
		return o, err
	}
	orders := []Order{o}
	if err := loadOrderItems(ctx, db, workspaceID, orders); err != nil {
		return o, err
	}
	return orders[0], nil
}

func (s *Server) createOrder(r *request) (result, error) {
	var in orderInput
	if err := decode(r.body, &in); err != nil {
		return result{}, err
	}
	seen := map[string]bool{}
	for i := range in.Items {
		in.Items[i].ProductID = strings.ToLower(in.Items[i].ProductID)
		id := in.Items[i].ProductID
		if seen[id] {
			return result{}, invalid("items", "must not contain the same product more than once")
		}
		seen[id] = true
	}
	return s.mutate(r, func(t pgx.Tx) (result, error) {
		o, err := reserveOrder(r.Context(), t, r.workspace(), in, r.actor())
		return result{status: http.StatusCreated, body: o}, err
	})
}

func reserveOrder(ctx context.Context, t pgx.Tx, workspaceID string, in orderInput, actor string) (Order, error) {
	items := slices.Clone(in.Items)
	slices.SortFunc(items, func(a, b orderItemInput) int { return strings.Compare(a.ProductID, b.ProductID) })
	products := make([]lockedProduct, len(items))
	var total int64
	for i, item := range items {
		p, err := lockProduct(ctx, t, workspaceID, item.ProductID)
		if err != nil {
			return Order{}, err
		}
		if err := archivedProduct(p); err != nil {
			return Order{}, err
		}
		products[i] = p
		total += p.PriceCents * item.Quantity
	}
	if err := requireWarehouse(ctx, t, workspaceID, in.WarehouseID); err != nil {
		return Order{}, err
	}
	var id string
	err := t.QueryRow(ctx, `INSERT INTO orders (workspace_id, reference, customer, warehouse_id, status, total_cents, notes, created_by)
		VALUES ($1::uuid, $2, $3, $4::uuid, 'reserved', $5, $6, $7) RETURNING id::text`,
		workspaceID, in.Reference, strings.TrimSpace(in.Customer), in.WarehouseID, total, in.Notes, actor).Scan(&id)
	if err != nil {
		return Order{}, err
	}
	for i, item := range items {
		p := products[i]
		if _, err := t.Exec(ctx, `INSERT INTO order_items (workspace_id, order_id, product_id, sku, name, quantity, unit_price_cents)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7)`, workspaceID, id, p.ID, p.SKU, p.Name, item.Quantity, p.PriceCents); err != nil {
			return Order{}, err
		}
		_, err := recordChange(ctx, t, movementInput{
			workspaceID: workspaceID, productID: p.ID, warehouseID: in.WarehouseID, kind: "reserve", reserved: item.Quantity,
			reason: "Reserved for order " + in.Reference, actor: actor, orderID: &id,
		})
		if err != nil {
			return Order{}, err
		}
	}
	return getOrder(ctx, t, workspaceID, id, false)
}

func (s *Server) finishOrder(r *request, status string) (result, error) {
	return s.mutate(r, func(t pgx.Tx) (result, error) {
		ctx := r.Context()
		o, err := getOrder(ctx, t, r.workspace(), r.id(), true)
		if err != nil {
			return result{}, err
		}
		if o.Status != "reserved" {
			return result{}, conflict("Order is already " + o.Status)
		}
		// Order items are sorted by product ID.
		for _, item := range o.Items {
			if _, err := lockProduct(ctx, t, r.workspace(), item.ProductID); err != nil {
				return result{}, err
			}
		}
		for _, item := range o.Items {
			m := movementInput{
				workspaceID: r.workspace(), productID: item.ProductID, warehouseID: o.WarehouseID, reserved: -item.Quantity,
				actor: r.actor(), orderID: &o.ID,
			}
			if status == "fulfilled" {
				m.kind, m.onHand, m.reason = "ship", -item.Quantity, "Fulfilled order "+o.Reference
			} else {
				m.kind, m.reason = "release", "Cancelled order "+o.Reference
			}
			if _, err := recordChange(ctx, t, m); err != nil {
				return result{}, err
			}
		}
		if _, err := t.Exec(ctx, "UPDATE orders SET status=$2, updated_at=now() WHERE id=$1::uuid AND workspace_id=$3::uuid", o.ID, status, r.workspace()); err != nil {
			return result{}, err
		}
		o, err = getOrder(ctx, t, r.workspace(), o.ID, false)
		return ok(o), err
	})
}

func (s *Server) listOrders(r *request) (result, error) {
	return tx(r.Context(), s, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(t pgx.Tx) (result, error) {
		q := r.scoped("o")
		if v := r.query.Get("status"); v != "" {
			q.add("o.status = " + q.arg(v))
		}
		if v := r.query.Get("warehouseId"); v != "" {
			q.add("o.warehouse_id = " + q.arg(v) + "::uuid")
		}
		if v := r.query.Get("q"); v != "" {
			a := q.arg(searchPattern(v))
			q.add("(o.reference ILIKE " + a + " OR o.customer ILIKE " + a + ")")
		}
		res, err := list(r, t, orderSelect, "o", q, func(o Order) int64 { return o.Seq })
		if err != nil {
			return result{}, err
		}
		page := res.body.(Page[Order])
		if err := loadOrderItems(r.Context(), t, r.workspace(), page.Data); err != nil {
			return result{}, err
		}
		return res, nil
	})
}
