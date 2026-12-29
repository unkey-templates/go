package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// client sends a request as one workspace and checks the status.
type client func(method, path string, body any, want int, out ...any) response

func (b *browser) client() client {
	return func(method, path string, body any, want int, out ...any) response {
		b.t.Helper()
		return b.do(method, "/api"+path, body, nil, want, out...)
	}
}

func (f *fixture) client() client {
	return func(method, path string, body any, want int, out ...any) response {
		f.t.Helper()
		return f.call(method, "/v1"+path, body, want, out...)
	}
}

type records struct {
	product   Product
	warehouse Warehouse
	spare     Warehouse
	order     Order
}

// createRecords uses the same codes in every workspace.
func createRecords(c client) records {
	var r records
	c("POST", "/products", map[string]any{"sku": "SAME", "name": "Same", "priceCents": 100}, 201, &r.product)
	c("POST", "/warehouses", map[string]any{"code": "MAIN", "name": "Main"}, 201, &r.warehouse)
	c("POST", "/warehouses", map[string]any{"code": "SPARE", "name": "Spare"}, 201, &r.spare)
	c("POST", "/stock/adjustments", adjustmentInput{ProductID: r.product.ID, WarehouseID: r.warehouse.ID, Delta: 10, Reason: "Opening"}, 201)
	c("POST", "/orders", orderInput{Reference: "SO-1", Customer: "Customer", WarehouseID: r.warehouse.ID,
		Items: []orderItemInput{{ProductID: r.product.ID, Quantity: 2}}}, 201, &r.order)
	return r
}

var listPaths = []string{"/products", "/warehouses", "/stock", "/movements", "/orders"}

// snapshot returns everything a workspace can read.
func snapshot(c client) string {
	var b strings.Builder
	for _, path := range append([]string{"/summary", "/reports/stock.csv"}, listPaths...) {
		b.Write(c("GET", path, nil, 200).body)
	}
	return b.String()
}

func TestWorkspaceIsolation(t *testing.T) {
	t.Parallel()
	for _, prefix := range []string{"/api", "/v1"} {
		t.Run(prefix, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			var a, b client
			if prefix == "/api" {
				a, b = f.signUp("a@example.com").client(), f.signUp("b@example.com").client()
			} else {
				a, b = f.client(), f.in(f.newWorkspace()).client()
			}

			mine := createRecords(a)
			for _, path := range listPaths {
				var page Page[json.RawMessage]
				b("GET", path, nil, 200, &page)
				equal(t, len(page.Data), 0)
			}
			// The same codes, SKUs, and order references don't collide.
			theirs := createRecords(b)
			before := snapshot(a)

			patches := map[string]any{"/products/": map[string]any{"name": "Taken"}, "/warehouses/": map[string]any{"name": "Taken"}}
			for path, id := range map[string]string{"/products/": mine.product.ID, "/warehouses/": mine.warehouse.ID} {
				b("GET", path+id, nil, 404)
				b("PATCH", path+id, patches[path], 404)
				b("DELETE", path+id, nil, 404)
			}
			b("DELETE", "/warehouses/"+mine.spare.ID, nil, 404)
			b("GET", "/orders/"+mine.order.ID, nil, 404)
			b("POST", "/orders/"+mine.order.ID+"/fulfill", nil, 404)
			b("POST", "/orders/"+mine.order.ID+"/cancel", nil, 404)

			// References to another workspace fail wherever they appear in a body.
			for _, ids := range [][2]string{
				{mine.product.ID, mine.warehouse.ID}, {mine.product.ID, theirs.warehouse.ID}, {theirs.product.ID, mine.warehouse.ID},
			} {
				b("POST", "/stock/adjustments", adjustmentInput{ProductID: ids[0], WarehouseID: ids[1], Delta: 1, Reason: "Cross"}, 404)
				b("POST", "/orders", orderInput{Reference: "CROSS", Customer: "C", WarehouseID: ids[1],
					Items: []orderItemInput{{ProductID: ids[0], Quantity: 1}}}, 404)
			}
			for _, in := range []transferInput{
				{ProductID: mine.product.ID, FromWarehouseID: mine.warehouse.ID, ToWarehouseID: mine.spare.ID},
				{ProductID: theirs.product.ID, FromWarehouseID: mine.warehouse.ID, ToWarehouseID: theirs.spare.ID},
				{ProductID: theirs.product.ID, FromWarehouseID: theirs.warehouse.ID, ToWarehouseID: mine.spare.ID},
			} {
				in.Quantity, in.Reason = 1, "Cross"
				b("POST", "/stock/transfers", in, 404)
			}

			// An ID from another workspace looks the same as one that doesn't exist.
			problemOf := func(id string) string {
				var p ProblemBody
				b("GET", "/products/"+id, nil, 404, &p)
				return p.Code + p.Detail
			}
			equal(t, problemOf(mine.product.ID), problemOf(demoID('f', 1)))
			for _, q := range []string{
				"/stock?productId=" + mine.product.ID, "/stock?warehouseId=" + mine.warehouse.ID,
				"/movements?productId=" + mine.product.ID, "/movements?warehouseId=" + mine.warehouse.ID, "/movements?orderId=" + mine.order.ID,
				"/orders?warehouseId=" + mine.warehouse.ID,
			} {
				var page Page[json.RawMessage]
				b("GET", q, nil, 200, &page)
				equal(t, len(page.Data), 0)
			}

			// Nothing above changed the first workspace, and neither side sees the other's records.
			equal(t, snapshot(a), before)
			for _, id := range []string{mine.product.ID, mine.warehouse.ID, mine.order.ID} {
				if strings.Contains(snapshot(b), id) {
					t.Errorf("a list contains %s from another workspace", id)
				}
			}
			var sum Summary
			b("GET", "/summary", nil, 200, &sum)
			equal(t, sum, Summary{Products: 1, Warehouses: 2, UnitsOnHand: 10, UnitsReserved: 2, OpenOrders: 1, InventoryValue: 1000, Currency: "USD"})
			b("POST", "/orders/"+theirs.order.ID+"/fulfill", nil, 200)
			equal(t, snapshot(a), before)
		})
	}
}

func TestAPIKeyWorkspace(t *testing.T) {
	t.Parallel()
	f := setup(t)
	b := f.signUp("a@example.com")
	mine, other := b.session.Workspace.ID, f.newWorkspace()
	header := func(identity, meta string) map[string]string {
		h := `{"version":"v1","type":"API_KEY","subject":"subject",` + identity +
			`"source":{"key":{"keyId":"key_1","keySpaceId":"ks_1","permissions":["inventory.read","inventory.write"]` + meta + `}}}`
		return map[string]string{"X-Unkey-Principal": h}
	}
	identity := func(id string) string { return fmt.Sprintf(`"identity":{"externalId":%q,"meta":{}},`, id) }
	meta := func(id string) string { return fmt.Sprintf(`,"meta":{"workspaceId":%q}`, id) }

	for name, tt := range map[string]struct {
		identity, meta string
		want           int
	}{
		"external ID":                  {identity(mine), `,"meta":{}`, 200},
		"metadata":                     {"", meta(mine), 200},
		"both agree":                   {identity(mine), meta(strings.ToUpper(mine)), 200},
		"neither":                      {"", `,"meta":{"region":"eu"}`, 403},
		"no metadata":                  {"", "", 403},
		"conflict":                     {identity(mine), meta(other), 403},
		"conflict reversed":            {identity(other), meta(mine), 403},
		"external ID is not a UUID":    {identity("user_123"), "", 403},
		"metadata is not a UUID":       {"", meta("default"), 403},
		"empty metadata value":         {"", meta(""), 403},
		"valid with invalid metadata":  {identity(mine), meta("nope"), 403},
		"unknown external ID":          {identity(demoID('f', 1)), "", 403},
		"unknown metadata workspace":   {"", meta(demoID('f', 1)), 403},
		"identity metadata is ignored": {`"identity":{"externalId":"user_123","meta":{"workspaceId":"` + mine + `"}},`, "", 403},
		"metadata has the wrong type":  {"", `,"meta":{"workspaceId":7}`, 401},
		"empty external ID":            {identity(""), meta(mine), 401},
		"identity has the wrong type":  {`"identity":"` + mine + `",`, "", 401},
	} {
		t.Run(name, func(t *testing.T) {
			sub := *f
			sub.t = t
			for _, path := range []string{"/v1/warehouses", "/v1/summary"} {
				r := sub.callWith("GET", path, nil, header(tt.identity, tt.meta), tt.want)
				if tt.want == 403 {
					equal(t, problemCode(t, r), "workspace_forbidden")
				}
			}
			if tt.want != 200 {
				sub.callWith("POST", "/v1/warehouses", map[string]any{"code": "NO", "name": "No"}, header(tt.identity, tt.meta), tt.want)
			}
		})
	}
	equal(t, f.count("SELECT count(*) FROM warehouses"), 0)

	// The dashboard and the key use the same workspace. With an external ID, the
	// ledger names the key, because the subject is the workspace ID.
	var w Warehouse
	b.do("POST", "/api/warehouses", map[string]any{"code": "MAIN", "name": "Main"}, nil, 201, &w)
	var p Product
	f.callWith("POST", "/v1/products", map[string]any{"sku": "A", "name": "A", "priceCents": 1}, header(identity(mine), ""), 201, &p)
	in := adjustmentInput{ProductID: p.ID, WarehouseID: w.ID, Delta: 1, Reason: "Delivery"}
	var c StockChange
	f.callWith("POST", "/v1/stock/adjustments", in, header(identity(mine), ""), 201, &c)
	equal(t, c.Movement.Actor, "key_1")
	f.callWith("POST", "/v1/stock/adjustments", in, header("", meta(mine)), 201, &c)
	equal(t, c.Movement.Actor, "subject")
	f.callWith("GET", "/v1/warehouses/"+w.ID, nil, header(identity(other), ""), 404)
}

// The same caller and Idempotency-Key in two workspaces are two requests.
func TestIdempotencyKeysPerWorkspace(t *testing.T) {
	t.Parallel()
	f := setup(t)
	key := map[string]string{"Idempotency-Key": "same"}
	in := map[string]any{"code": "MAIN", "name": "Main"}
	var a, b Warehouse
	f.callWith("POST", "/v1/warehouses", in, key, 201, &a)
	r := f.in(f.newWorkspace()).callWith("POST", "/v1/warehouses", in, key, 201, &b)
	equal(t, r.header.Get("Idempotency-Replayed"), "")
	if a.ID == b.ID {
		t.Error("a response from another workspace was replayed")
	}
}

func TestSampleData(t *testing.T) {
	t.Parallel()
	f := setup(t)
	a, b := f.signUp("a@example.com"), f.signUp("b@example.com")
	var sum Summary
	a.do("GET", "/api/summary", nil, nil, 200, &sum)
	equal(t, sum, Summary{Currency: "USD"})

	// Concurrent requests load it once.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if r := a.send("POST", "/api/sample-data", nil, a.headers(nil)); r.status != 200 {
				t.Errorf("load sample data: %d %s", r.status, r.body)
			}
		})
	}
	wg.Wait()
	a.do("GET", "/api/summary", nil, nil, 200, &sum)
	equal(t, sum.Products, int64(6))
	equal(t, sum.Warehouses, int64(2))
	equal(t, sum.OpenOrders, int64(2))
	var out SampleData
	a.do("POST", "/api/sample-data", nil, nil, 200, &out)
	equal(t, out.Created, false)
	b.do("GET", "/api/summary", nil, nil, 200, &sum)
	equal(t, sum.Products, int64(0))

	// A code that is already in use rolls everything back, so it can be retried.
	var w Warehouse
	b.do("POST", "/api/warehouses", map[string]any{"code": "SFO", "name": "Mine"}, nil, 201, &w)
	b.do("POST", "/api/sample-data", nil, nil, 409)
	equal(t, f.count("SELECT count(*) FROM products WHERE workspace_id = $1::uuid", b.session.Workspace.ID), 0)
	b.do("DELETE", "/api/warehouses/"+w.ID, nil, nil, 204)
	b.do("POST", "/api/sample-data", nil, nil, 200, &out)
	equal(t, out.Created, true)
	b.do("POST", "/api/sample-data", nil, map[string]string{csrfHeader: ""}, 403)

	if _, err := Seed(context.Background(), f.db, demoID('f', 1), "seed"); err == nil {
		t.Error("seeding an unknown workspace succeeded")
	}
}

// A user without a workspace can exist if an older version of the app created
// the account after the migration ran. Signing in creates the workspace.
func TestSignInCreatesMissingWorkspace(t *testing.T) {
	t.Parallel()
	f := setup(t)
	b := f.signUp("a@example.com")
	if _, err := f.db.Exec(context.Background(), "DELETE FROM workspaces WHERE owner_id IS NOT NULL"); err != nil {
		t.Fatal(err)
	}
	b.signedOut()
	b.authenticate("/auth/sign-in", signInInput{Email: "a@example.com", Password: testPassword}, nil, 200)
	b.do("GET", "/api/warehouses", nil, nil, 200)
	first := b.session.Workspace.ID
	b.authenticate("/auth/sign-in", signInInput{Email: "a@example.com", Password: testPassword}, nil, 200)
	equal(t, b.session.Workspace.ID, first)
}

// legacyInventory matches what the previous version's seed command stored.
const legacyInventory = `
INSERT INTO warehouses (code, name) VALUES ('RDU', 'Raleigh'), ('SFO', 'Bay Area');
INSERT INTO products (sku, name, price_cents) SELECT 'SKU-' || n, 'Product ' || n, 100 * n FROM generate_series(1, 6) n;
INSERT INTO stock (product_id, warehouse_id, on_hand, reserved) SELECT p.id, w.id, 50, 0 FROM products p, warehouses w;
INSERT INTO orders (reference, customer, warehouse_id, status, total_cents, created_by)
  SELECT 'SO-100' || n, 'Customer', (SELECT id FROM warehouses WHERE code = 'RDU'), 'reserved', 200, 'seed' FROM generate_series(1, 2) n;
INSERT INTO order_items (order_id, product_id, sku, name, quantity, unit_price_cents)
  SELECT o.id, p.id, p.sku, p.name, 2, 100 FROM orders o, products p WHERE p.sku = 'SKU-1';
UPDATE stock SET reserved = 4 FROM products p, warehouses w WHERE p.id = product_id AND w.id = warehouse_id AND p.sku = 'SKU-1' AND w.code = 'RDU';
INSERT INTO movements (product_id, warehouse_id, kind, on_hand_delta, reserved_delta, on_hand_after, reserved_after, reason, actor)
  SELECT product_id, warehouse_id, 'adjustment', 50, 0, 50, 0, 'Opening stock', 'seed' FROM stock;
INSERT INTO movements (product_id, warehouse_id, order_id, kind, on_hand_delta, reserved_delta, on_hand_after, reserved_after, reason, actor)
  SELECT i.product_id, o.warehouse_id, o.id, 'reserve', 0, 2, 50, 2, 'Reserved', 'seed' FROM orders o JOIN order_items i ON i.order_id = o.id;
INSERT INTO idempotency_keys (scope, key, fingerprint, status, response) VALUES ('["ks","subject"]', 'k', 'f', 201, '{}');
INSERT INTO seed_runs (name) VALUES ('stockroom-v1');`

const legacyUsers = `
INSERT INTO users (email, name, password_hash, created_at) VALUES
  ('second@example.com', 'Second', 'x', '2026-02-01'), ('first@example.com', 'First', 'x', '2026-01-01');
INSERT INTO sessions (user_id, token_hash, csrf_token, expires_at)
  SELECT id, sha256('token'), 'csrf', now() + interval '1 day' FROM users WHERE email = 'first@example.com';`

var workspaceTables = []string{"warehouses", "products", "stock", "orders", "order_items", "movements", "idempotency_keys", "seed_runs"}

func migrateLegacy(t *testing.T, data string) *fixture {
	t.Helper()
	ctx := context.Background()
	name, raw := testDatabaseURL(t)
	db := openTestSchema(t, name, raw)
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if ms[2].name != "migrations/0003_workspaces.sql" {
		t.Fatalf("unexpected migration %s", ms[2].name)
	}
	if err := applyMigrations(ctx, db, ms[:2], nil); err != nil {
		t.Fatal(err)
	}
	if data != "" {
		if _, err := db.Exec(ctx, data, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatal(err)
		}
	}
	before := tableContents(t, db)
	if err := Migrate(ctx, db, nil); err != nil {
		t.Fatal(err)
	}
	for table, rows := range tableContents(t, db) {
		if rows != before[table] {
			t.Errorf("migration changed %s:\n%s\n%s", table, before[table], rows)
		}
	}
	logs := &syncBuffer{}
	s, err := New(db, slog.New(slog.NewJSONHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, db: db, server: s, logs: logs}
}

// tableContents returns every row of every table, without workspace_id.
func tableContents(t *testing.T, db *pgxpool.Pool) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, table := range append([]string{"users", "sessions"}, workspaceTables...) {
		var rows string
		sql := "SELECT COALESCE(string_agg(r, E'\\n' ORDER BY r), '') FROM (SELECT (to_jsonb(x) - 'workspace_id')::text AS r FROM " + table + " x) y"
		if err := db.QueryRow(context.Background(), sql).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		out[table] = rows
	}
	return out
}

func TestMigrateExistingInventoryWithUsers(t *testing.T) {
	t.Parallel()
	f := migrateLegacy(t, legacyInventory+legacyUsers)
	equal(t, f.count("SELECT count(*) FROM workspaces"), 2)
	equal(t, f.count("SELECT count(*) FROM workspaces WHERE owner_id IS NULL"), 0)
	for _, table := range workspaceTables {
		if f.count("SELECT count(*) FROM "+table) == 0 {
			t.Errorf("%s has no test data", table)
		}
		equal(t, f.count("SELECT count(*) FROM "+table+` x WHERE x.workspace_id <>
			(SELECT w.id FROM workspaces w JOIN users u ON u.id = w.owner_id WHERE u.email = 'first@example.com')`), 0)
	}

	// The first account's existing session opens the inventory.
	cookie := map[string]string{"X-Unkey-Principal": "", "Cookie": "stockroom_session=token"}
	var sum Summary
	f.callWith("GET", "/api/summary", nil, cookie, 200, &sum)
	equal(t, sum.Products, int64(6))
	equal(t, sum.Warehouses, int64(2))
	equal(t, sum.OpenOrders, int64(2))
	var session Session
	f.callWith("GET", "/auth/me", nil, cookie, 200, &session)
	created, err := Seed(context.Background(), f.db, session.Workspace.ID, "seed")
	if err != nil {
		t.Fatal(err)
	}
	equal(t, created, false)

	// Existing orders still work, and the second account has its own empty workspace.
	f.workspace = session.Workspace.ID
	var orders Page[Order]
	f.call("GET", "/v1/orders", nil, 200, &orders)
	f.call("POST", "/v1/orders/"+orders.Data[0].ID+"/fulfill", nil, 200)
	var second string
	if err := f.db.QueryRow(context.Background(), "SELECT w.id::text FROM workspaces w JOIN users u ON u.id = w.owner_id WHERE u.email = 'second@example.com'").Scan(&second); err != nil {
		t.Fatal(err)
	}
	f.in(second).call("GET", "/v1/summary", nil, 200, &sum)
	equal(t, sum, Summary{Currency: "USD"})
	createRecords(f.in(second).client())
}

func TestMigrateExistingInventoryWithoutUsers(t *testing.T) {
	t.Parallel()
	f := migrateLegacy(t, legacyInventory)
	equal(t, f.count("SELECT count(*) FROM workspaces WHERE owner_id IS NULL"), 1)
	for _, table := range workspaceTables {
		equal(t, f.count("SELECT count(*) FROM "+table+" x JOIN workspaces w ON w.id = x.workspace_id"), f.count("SELECT count(*) FROM "+table))
	}
	// A new account doesn't get inventory it doesn't own.
	var sum Summary
	b := f.signUp("new@example.com")
	b.do("GET", "/api/summary", nil, nil, 200, &sum)
	equal(t, sum.Products, int64(0))

	// An operator can hand it over with the statements in the README.
	for _, sql := range []string{
		"DELETE FROM workspaces WHERE owner_id = (SELECT id FROM users WHERE email = 'new@example.com')",
		"UPDATE workspaces SET owner_id = (SELECT id FROM users WHERE email = 'new@example.com') WHERE owner_id IS NULL",
	} {
		if _, err := f.db.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	b.do("GET", "/api/summary", nil, nil, 200, &sum)
	equal(t, sum.Products, int64(6))
}

func TestMigrateEmptyDatabase(t *testing.T) {
	t.Parallel()
	equal(t, migrateLegacy(t, "").count("SELECT count(*) FROM workspaces"), 0)
	f := migrateLegacy(t, legacyUsers)
	equal(t, f.count("SELECT count(*) FROM workspaces w JOIN users u ON u.id = w.owner_id"), 2)
}

// The foreign keys hold even if a query forgets to check the workspace.
func TestDatabaseRejectsCrossWorkspaceRows(t *testing.T) {
	t.Parallel()
	f := setup(t)
	other := f.newWorkspace()
	a, b := createRecords(f.client()), createRecords(f.in(other).client())
	for name, q := range map[string]struct {
		sql  string
		args []any
	}{
		"stock":      {"INSERT INTO stock (workspace_id, product_id, warehouse_id) VALUES ($1::uuid, $2::uuid, $3::uuid)", []any{other, a.product.ID, b.spare.ID}},
		"order":      {"INSERT INTO orders (workspace_id, reference, customer, warehouse_id, status, total_cents, created_by) VALUES ($1::uuid, 'X', 'X', $2::uuid, 'reserved', 0, 'x')", []any{other, a.warehouse.ID}},
		"order item": {"UPDATE order_items SET product_id = $2::uuid WHERE workspace_id = $1::uuid", []any{other, a.product.ID}},
		"movement":   {"UPDATE movements SET order_id = $2::uuid WHERE workspace_id = $1::uuid", []any{other, a.order.ID}},
		"move":       {"UPDATE products SET workspace_id = $1::uuid, sku = 'MOVED' WHERE id = $2::uuid", []any{other, a.product.ID}},
	} {
		_, err := f.db.Exec(context.Background(), q.sql, q.args...)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || (pgErr.Code != "23503" && pgErr.Code != "23001") {
			t.Errorf("%s: got %v, want a foreign key violation", name, err)
		}
	}
}
