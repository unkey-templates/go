package inventory

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

var (
	skuSchema      = pattern(1, 64, "^[A-Z0-9][A-Z0-9_-]{0,63}$")
	codeSchema     = pattern(1, 32, "^[A-Z0-9][A-Z0-9_-]{0,31}$")
	categorySchema = pattern(1, 60, "^[a-z0-9][a-z0-9_-]{0,59}$")
)

type productInput struct {
	SKU          string `json:"sku"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	Category     string `json:"category"`
	PriceCents   int64  `json:"priceCents"`
	ReorderPoint int64  `json:"reorderPoint"`
	Archived     bool   `json:"archived"`
}

type warehouseInput struct {
	Code     string `json:"code"`
	Name     string `json:"name"`
	Location string `json:"location"`
}

func productFields() map[string]schema {
	return map[string]schema{
		"sku":          skuSchema,
		"name":         text(1, 160),
		"description":  str(0, 2000),
		"category":     categorySchema,
		"priceCents":   integer(0, 1000000000),
		"reorderPoint": integer(0, 1000000),
	}
}

func warehouseFields() map[string]schema {
	return map[string]schema{
		"code":     codeSchema,
		"name":     text(1, 120),
		"location": str(0, 200),
	}
}

func searchPattern(s string) string {
	return "%" + strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(s) + "%"
}

func (s *Server) catalogRoutes() []*route {
	pp := productFields()
	pp["archived"] = boolean()
	return []*route{
		{
			method: "POST", path: "/v1/products", summary: "Create a product", tag: "Products", operationID: "createProduct",
			permission: PermWrite, input: object([]string{"sku", "name", "priceCents"}, productFields()),
			response: Product{}, status: 201, idempotent: true, handle: s.createProduct,
		},
		{
			method: "GET", path: "/v1/products", summary: "List products with total stock across warehouses", tag: "Products", operationID: "listProducts",
			permission: PermRead, response: Page[Product]{}, status: 200, handle: s.listProducts,
			query: pagination(
				filter("q", "Case-insensitive search in SKU and name.", str(1, 160)),
				filter("category", "Exact category.", categorySchema),
				filter("lowStock", "Filter by low-stock status. Available stock must be at or below the reorder point.", boolean()),
				filter("archived", "Filter by archived status. Both archived and active products are returned when omitted.", boolean()),
			),
		},
		{
			method: "GET", path: "/v1/products/{id}", summary: "Get a product", tag: "Products", operationID: "getProduct",
			permission: PermRead, response: Product{}, status: 200,
			handle: func(r *request) (result, error) {
				p, err := getProduct(r.Context(), s.db, r.id())
				return ok(p), err
			},
		},
		{
			method: "PATCH", path: "/v1/products/{id}", summary: "Update, archive, or restore a product", tag: "Products", operationID: "updateProduct",
			permission: PermWrite, input: patchObject(pp), response: Product{}, status: 200, handle: s.updateProduct,
		},
		{
			method: "DELETE", path: "/v1/products/{id}", summary: "Delete a product that has no stock history", tag: "Products", operationID: "deleteProduct",
			permission: PermWrite, status: 204,
			handle: func(r *request) (result, error) { return s.remove(r, "products", "Product") },
		},
		{
			method: "POST", path: "/v1/warehouses", summary: "Create a warehouse", tag: "Warehouses", operationID: "createWarehouse",
			permission: PermWrite, input: object([]string{"code", "name"}, warehouseFields()),
			response: Warehouse{}, status: 201, idempotent: true, handle: s.createWarehouse,
		},
		{
			method: "GET", path: "/v1/warehouses", summary: "List warehouses", tag: "Warehouses", operationID: "listWarehouses",
			permission: PermRead, response: Page[Warehouse]{}, status: 200,
			query: pagination(filter("q", "Case-insensitive search in code, name, and location.", str(1, 120))),
			handle: func(r *request) (result, error) {
				q := &queryBuilder{}
				if v := r.query.Get("q"); v != "" {
					q.add("(w.code ILIKE " + q.arg(searchPattern(v)) + " ESCAPE '\\' OR w.name ILIKE " + q.arg(searchPattern(v)) + " ESCAPE '\\' OR w.location ILIKE " + q.arg(searchPattern(v)) + " ESCAPE '\\')")
				}
				return list(r, s.db, "SELECT w.* FROM ("+warehouseSelect+") w", "w", q, func(w Warehouse) int64 { return w.Seq })
			},
		},
		{
			method: "GET", path: "/v1/warehouses/{id}", summary: "Get a warehouse", tag: "Warehouses", operationID: "getWarehouse",
			permission: PermRead, response: Warehouse{}, status: 200,
			handle: func(r *request) (result, error) {
				w, err := getWarehouse(r.Context(), s.db, r.id())
				return ok(w), err
			},
		},
		{
			method: "PATCH", path: "/v1/warehouses/{id}", summary: "Update a warehouse", tag: "Warehouses", operationID: "updateWarehouse",
			permission: PermWrite, input: patchObject(warehouseFields()), response: Warehouse{}, status: 200, handle: s.updateWarehouse,
		},
		{
			method: "DELETE", path: "/v1/warehouses/{id}", summary: "Delete a warehouse that has no stock history or orders", tag: "Warehouses", operationID: "deleteWarehouse",
			permission: PermWrite, status: 204,
			handle: func(r *request) (result, error) { return s.remove(r, "warehouses", "Warehouse") },
		},
	}
}

func getProduct(ctx context.Context, db queryer, id string) (Product, error) {
	p, err := one[Product](ctx, db, productSelect+" WHERE p.id = $1::uuid", id)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, notFound("Product")
	}
	return p, err
}

func getWarehouse(ctx context.Context, db queryer, id string) (Warehouse, error) {
	w, err := one[Warehouse](ctx, db, warehouseSelect+" WHERE id = $1::uuid", id)
	if errors.Is(err, pgx.ErrNoRows) {
		return w, notFound("Warehouse")
	}
	return w, err
}

func (s *Server) createProduct(r *request) (result, error) {
	in := productInput{Category: "general"}
	if err := decode(r.body, &in); err != nil {
		return result{}, err
	}
	return s.mutate(r, func(t pgx.Tx) (result, error) {
		return insertProduct(r.Context(), t, in)
	})
}

func insertProduct(ctx context.Context, t pgx.Tx, in productInput) (result, error) {
	var id string
	err := t.QueryRow(ctx, `INSERT INTO products (sku, name, description, category, price_cents, reorder_point)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id::text`,
		in.SKU, strings.TrimSpace(in.Name), in.Description, in.Category, in.PriceCents, in.ReorderPoint).Scan(&id)
	if err != nil {
		return result{}, err
	}
	p, err := getProduct(ctx, t, id)
	return result{status: http.StatusCreated, body: p}, err
}

func applyProductFilters(r *request, q *queryBuilder) {
	if v := r.query.Get("q"); v != "" {
		a := q.arg(searchPattern(v))
		q.add("(x.sku ILIKE " + a + " OR x.name ILIKE " + a + ")")
	}
	if v := r.query.Get("category"); v != "" {
		q.add("x.category = " + q.arg(v))
	}
	if v := r.query.Get("lowStock"); v != "" {
		q.add("x.low_stock = " + q.arg(v == "true"))
	}
	if v := r.query.Get("archived"); v != "" {
		q.add("x.archived = " + q.arg(v == "true"))
	}
}

func (s *Server) listProducts(r *request) (result, error) {
	q := &queryBuilder{}
	applyProductFilters(r, q)
	return list(r, s.db, "SELECT x.* FROM ("+productSelect+") x", "x", q, func(p Product) int64 { return p.Seq })
}

type lockedProduct struct {
	ID         string
	SKU        string
	Name       string
	PriceCents int64
	Archived   bool
}

// lockProducts serializes stock changes per product. Callers acquire order
// locks first and product locks in sorted order to avoid deadlocks.
func lockProduct(ctx context.Context, t pgx.Tx, id string) (lockedProduct, error) {
	var p lockedProduct
	err := t.QueryRow(ctx, "SELECT id::text, sku, name, price_cents, archived FROM products WHERE id = $1::uuid FOR UPDATE", id).
		Scan(&p.ID, &p.SKU, &p.Name, &p.PriceCents, &p.Archived)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, notFound("Product")
	}
	return p, err
}

func (s *Server) updateProduct(r *request) (result, error) {
	return s.mutate(r, func(t pgx.Tx) (result, error) {
		ctx := r.Context()
		if _, err := lockProduct(ctx, t, r.id()); err != nil {
			return result{}, err
		}
		p, err := getProduct(ctx, t, r.id())
		if err != nil {
			return result{}, err
		}
		in := productInput{SKU: p.SKU, Name: p.Name, Description: p.Description, Category: p.Category, PriceCents: p.PriceCents, ReorderPoint: p.ReorderPoint, Archived: p.Archived}
		if err := decode(r.body, &in); err != nil {
			return result{}, err
		}
		if in.Archived && p.Reserved > 0 {
			return result{}, conflict("The product has reserved stock. Fulfill or cancel its orders before archiving it")
		}
		_, err = t.Exec(ctx, `UPDATE products SET sku=$2, name=$3, description=$4, category=$5,
			price_cents=$6, reorder_point=$7, archived=$8, updated_at=now() WHERE id=$1::uuid`,
			r.id(), in.SKU, strings.TrimSpace(in.Name), in.Description, in.Category, in.PriceCents, in.ReorderPoint, in.Archived)
		if err != nil {
			return result{}, err
		}
		p, err = getProduct(ctx, t, r.id())
		return ok(p), err
	})
}

func insertWarehouse(ctx context.Context, t pgx.Tx, in warehouseInput) (result, error) {
	w, err := one[Warehouse](ctx, t, `INSERT INTO warehouses (code, name, location) VALUES ($1, $2, $3)
		RETURNING id::text AS id, seq, code, name, location, created_at, updated_at`,
		in.Code, strings.TrimSpace(in.Name), in.Location)
	return result{status: http.StatusCreated, body: w}, err
}

func (s *Server) createWarehouse(r *request) (result, error) {
	var in warehouseInput
	if err := decode(r.body, &in); err != nil {
		return result{}, err
	}
	return s.mutate(r, func(t pgx.Tx) (result, error) { return insertWarehouse(r.Context(), t, in) })
}

func (s *Server) updateWarehouse(r *request) (result, error) {
	return s.mutate(r, func(t pgx.Tx) (result, error) {
		ctx := r.Context()
		w, err := one[Warehouse](ctx, t, warehouseSelect+" WHERE id=$1::uuid FOR UPDATE", r.id())
		if errors.Is(err, pgx.ErrNoRows) {
			return result{}, notFound("Warehouse")
		}
		if err != nil {
			return result{}, err
		}
		in := warehouseInput{Code: w.Code, Name: w.Name, Location: w.Location}
		if err := decode(r.body, &in); err != nil {
			return result{}, err
		}
		w, err = one[Warehouse](ctx, t, `UPDATE warehouses SET code=$2, name=$3, location=$4, updated_at=now()
			WHERE id=$1::uuid RETURNING id::text AS id, seq, code, name, location, created_at, updated_at`,
			r.id(), in.Code, strings.TrimSpace(in.Name), in.Location)
		return ok(w), err
	})
}

func (s *Server) remove(r *request, table, label string) (result, error) {
	if table != "products" && table != "warehouses" {
		return result{}, errors.New("unsupported table")
	}
	return s.mutate(r, func(t pgx.Tx) (result, error) {
		tag, err := t.Exec(r.Context(), "DELETE FROM "+table+" WHERE id=$1::uuid", r.id())
		if err != nil {
			return result{}, err
		}
		if tag.RowsAffected() == 0 {
			return result{}, notFound(label)
		}
		return result{status: http.StatusNoContent}, nil
	})
}
