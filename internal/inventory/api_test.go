package inventory

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

type fixture struct {
	t      *testing.T
	db     *pgxpool.Pool
	server *Server
	logs   *syncBuffer

	workspace string // The workspace that send's default principal belongs to.
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func testDatabaseURL(t *testing.T) (name, raw string) {
	t.Helper()
	raw = os.Getenv("TEST_DATABASE_URL")
	name = "TEST_DATABASE_URL"
	if raw == "" {
		raw = os.Getenv("DATABASE_URL")
		name = "DATABASE_URL"
	}
	if raw == "" {
		t.Fatal("TEST_DATABASE_URL or DATABASE_URL must point to a real Postgres database")
	}
	return name, raw
}

func setup(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	name, raw := testDatabaseURL(t)
	db := openTestSchema(t, name, raw)
	if err := Migrate(ctx, db, nil); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	s, err := New(db, slog.New(slog.NewJSONHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, db: db, server: s, logs: logs}
	f.workspace = f.newWorkspace()
	return f
}

// newWorkspace creates a workspace without an account, for tests that only use /v1.
func (f *fixture) newWorkspace() string {
	f.t.Helper()
	var id string
	if err := f.db.QueryRow(context.Background(), "INSERT INTO workspaces (name) VALUES ('Test') RETURNING id::text").Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// in returns a fixture whose default principal belongs to another workspace.
func (f *fixture) in(workspace string) *fixture {
	other := *f
	other.workspace = workspace
	return &other
}

// openTestSchema returns a pool on a new, empty schema that is dropped after the test.
func openTestSchema(t *testing.T, name, raw string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	admin, err := Open(ctx, name, raw, 2)
	if err != nil {
		t.Fatal(err)
	}
	schemaName := "test_" + strings.ToLower(randomID())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	cfg, err := poolConfig(name, raw, 10)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schemaName
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		if _, err := admin.Exec(context.Background(), "DROP SCHEMA "+schemaName+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
		admin.Close()
	})
	return db
}

// principal is the header that the gateway sends for a key without an identity
// whose metadata names this fixture's workspace.
func (f *fixture) principal(subject string, permissions ...string) string {
	if permissions == nil {
		permissions = []string{}
	}
	b, _ := json.Marshal(map[string]any{
		"version": "v1", "subject": subject,
		"source": map[string]any{"key": map[string]any{"keyId": "key_test", "keySpaceId": "ks_test", "permissions": permissions, "meta": map[string]any{"workspaceId": f.workspace}}},
	})
	return string(b)
}

type response struct {
	status int
	body   []byte
	header http.Header
}

func (f *fixture) send(method, path string, body any, headers map[string]string) response {
	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		reader = strings.NewReader(b)
	default:
		data, err := json.Marshal(b)
		if err != nil {
			panic(err)
		}
		reader = bytes.NewReader(data)
	}
	r := httptest.NewRequestWithContext(context.Background(), method, path, reader)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("X-Unkey-Principal", f.principal("tester", PermRead, PermWrite))
	for k, v := range headers {
		if v == "" {
			r.Header.Del(k)
		} else {
			r.Header.Set(k, v)
		}
	}
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, r)
	return response{status: w.Code, body: w.Body.Bytes(), header: w.Header()}
}

func (f *fixture) call(method, path string, body any, want int, out ...any) response {
	f.t.Helper()
	return f.callWith(method, path, body, nil, want, out...)
}

func (f *fixture) callWith(method, path string, body any, headers map[string]string, want int, out ...any) response {
	f.t.Helper()
	r := f.send(method, path, body, headers)
	if r.status != want {
		f.t.Fatalf("%s %s: status %d, want %d; body: %s", method, path, r.status, want, r.body)
	}
	if want >= 400 {
		if ct := r.header.Get("Content-Type"); ct != "application/problem+json" {
			f.t.Fatalf("%s %s: error content type %q", method, path, ct)
		}
		var p ProblemBody
		if err := json.Unmarshal(r.body, &p); err != nil || p.Status != want || p.RequestID == "" {
			f.t.Fatalf("invalid problem response: %s", r.body)
		}
	}
	if len(out) > 0 {
		if err := json.Unmarshal(r.body, out[0]); err != nil {
			f.t.Fatalf("decode response: %v; body: %s", err, r.body)
		}
	}
	return r
}

func (f *fixture) product(sku string) Product {
	f.t.Helper()
	var p Product
	f.call("POST", "/v1/products", map[string]any{"sku": sku, "name": "Product " + sku, "category": "tools", "priceCents": 1250, "reorderPoint": 2}, 201, &p)
	return p
}

func (f *fixture) warehouse(code string) Warehouse {
	f.t.Helper()
	var w Warehouse
	f.call("POST", "/v1/warehouses", map[string]any{"code": code, "name": "Warehouse " + code}, 201, &w)
	return w
}

func (f *fixture) adjust(p Product, w Warehouse, delta int) StockChange {
	f.t.Helper()
	var c StockChange
	f.call("POST", "/v1/stock/adjustments", adjustmentInput{ProductID: p.ID, WarehouseID: w.ID, Delta: int64(delta), Reason: "Test adjustment"}, 201, &c)
	return c
}

func (f *fixture) stock(p Product, w Warehouse) Stock {
	f.t.Helper()
	var page Page[Stock]
	f.call("GET", "/v1/stock?productId="+p.ID+"&warehouseId="+w.ID, nil, 200, &page)
	if len(page.Data) == 0 {
		return Stock{}
	}
	return page.Data[0]
}

func equal[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestCatalog(t *testing.T) {
	t.Parallel()
	f := setup(t)
	p := f.product("ALPHA")
	equal(t, p.Available, int64(0))
	equal(t, p.LowStock, true)

	f.call("POST", "/v1/products", map[string]any{"sku": "ALPHA", "name": "Duplicate", "priceCents": 1}, 409)
	var updated Product
	f.call("PATCH", "/v1/products/"+p.ID, map[string]any{"name": "Renamed", "priceCents": 0}, 200, &updated)
	equal(t, updated.Name, "Renamed")
	equal(t, updated.PriceCents, int64(0))
	equal(t, updated.SKU, "ALPHA")

	w := f.warehouse("EAST")
	f.call("GET", "/v1/warehouses/"+w.ID, nil, 200)
	f.call("PATCH", "/v1/warehouses/"+w.ID, map[string]any{"location": "Raleigh"}, 200, &w)
	equal(t, w.Location, "Raleigh")
	f.adjust(p, w, 5)
	f.call("DELETE", "/v1/products/"+p.ID, nil, 409)
	f.call("DELETE", "/v1/warehouses/"+w.ID, nil, 409)

	unused := f.product("UNUSED")
	f.call("DELETE", "/v1/products/"+unused.ID, nil, 204)
	f.call("GET", "/v1/products/"+unused.ID, nil, 404)
	empty := f.warehouse("EMPTY")
	f.call("DELETE", "/v1/warehouses/"+empty.ID, nil, 204)

	f.call("PATCH", "/v1/products/"+p.ID, map[string]any{"archived": true}, 200, &updated)
	equal(t, updated.Archived, true)
	f.call("POST", "/v1/stock/adjustments", adjustmentInput{ProductID: p.ID, WarehouseID: w.ID, Delta: 1, Reason: "Receive"}, 409)
	f.adjust(p, w, -1)
}

func TestOrdersAndTransfers(t *testing.T) {
	t.Parallel()
	f := setup(t)
	a, b := f.product("A"), f.product("B")
	east, west := f.warehouse("EAST"), f.warehouse("WEST")
	f.adjust(a, east, 10)
	f.adjust(b, east, 3)

	var tr Transfer
	f.call("POST", "/v1/stock/transfers", transferInput{ProductID: a.ID, FromWarehouseID: east.ID, ToWarehouseID: west.ID, Quantity: 4, Reason: "Rebalance"}, 201, &tr)
	equal(t, tr.From.Stock.OnHand, int64(6))
	equal(t, tr.To.Stock.OnHand, int64(4))
	f.call("POST", "/v1/stock/transfers", transferInput{ProductID: a.ID, FromWarehouseID: east.ID, ToWarehouseID: east.ID, Quantity: 1, Reason: "Same"}, 422)

	in := orderInput{Reference: "ORD-1", Customer: "Customer", WarehouseID: east.ID,
		Items: []orderItemInput{{ProductID: a.ID, Quantity: 5}, {ProductID: b.ID, Quantity: 4}}}
	// The second item is unavailable, so the whole order must roll back.
	f.call("POST", "/v1/orders", in, 409)
	equal(t, f.stock(a, east).Reserved, int64(0))

	in.Items[1].Quantity = 2
	var o Order
	f.call("POST", "/v1/orders", in, 201, &o)
	equal(t, o.TotalCents, int64(8750))
	equal(t, len(o.Items), 2)
	equal(t, f.stock(a, east).Available, int64(1))
	f.call("PATCH", "/v1/products/"+a.ID, map[string]any{"archived": true}, 409)
	f.call("POST", "/v1/stock/adjustments", adjustmentInput{ProductID: a.ID, WarehouseID: east.ID, Delta: -2, Reason: "Too much"}, 409)

	// Existing order prices remain unchanged when the catalog price changes.
	f.call("PATCH", "/v1/products/"+a.ID, map[string]any{"priceCents": 9999}, 200)
	f.call("POST", "/v1/orders/"+o.ID+"/fulfill", nil, 200, &o)
	equal(t, o.Status, "fulfilled")
	equal(t, o.TotalCents, int64(8750))
	st := f.stock(a, east)
	equal(t, st.OnHand, int64(1))
	equal(t, st.Reserved, int64(0))
	f.call("POST", "/v1/orders/"+o.ID+"/cancel", nil, 409)

	in.Reference = "ORD-2"
	in.Items = []orderItemInput{{ProductID: a.ID, Quantity: 1}, {ProductID: b.ID, Quantity: 1}}
	f.call("POST", "/v1/orders", in, 201, &o)
	f.call("POST", "/v1/orders/"+o.ID+"/cancel", nil, 200, &o)
	equal(t, o.Status, "cancelled")
	equal(t, f.stock(a, east).Reserved, int64(0))

	var ledger Page[Movement]
	f.call("GET", "/v1/movements?orderId="+o.ID, nil, 200, &ledger)
	equal(t, len(ledger.Data), 4)
	f.call("GET", "/v1/orders?status=fulfilled&warehouseId="+east.ID+"&q=customer", nil, 200, new(Page[Order]))

	var sum Summary
	f.call("GET", "/v1/summary", nil, 200, &sum)
	equal(t, sum.UnitsOnHand, int64(6))
	equal(t, sum.OpenOrders, int64(0))

	// Every stock balance must equal the sum of its ledger entries.
	var mismatches int
	err := f.db.QueryRow(context.Background(), `SELECT count(*) FROM stock s WHERE
	 s.on_hand <> (SELECT COALESCE(SUM(on_hand_delta),0) FROM movements m WHERE m.product_id=s.product_id AND m.warehouse_id=s.warehouse_id)
	 OR s.reserved <> (SELECT COALESCE(SUM(reserved_delta),0) FROM movements m WHERE m.product_id=s.product_id AND m.warehouse_id=s.warehouse_id)`).Scan(&mismatches)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, mismatches, 0)
}

func TestConcurrentReservations(t *testing.T) {
	t.Parallel()
	f := setup(t)
	p := f.product("LAST")
	w := f.warehouse("MAIN")
	f.adjust(p, w, 5)
	const attempts = 20
	statuses := make(chan int, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := f.send("POST", "/v1/orders", orderInput{
				Reference: fmt.Sprintf("C-%d", i), Customer: "Concurrent", WarehouseID: w.ID,
				Items: []orderItemInput{{ProductID: p.ID, Quantity: 1}},
			}, nil)
			statuses <- r.status
		}(i)
	}
	wg.Wait()
	close(statuses)
	counts := map[int]int{}
	for s := range statuses {
		counts[s]++
	}
	equal(t, counts[201], 5)
	equal(t, counts[409], 15)
	equal(t, f.stock(p, w).Reserved, int64(5))
}

func TestIdempotency(t *testing.T) {
	t.Parallel()
	f := setup(t)
	p := f.product("RETRY")
	w := f.warehouse("MAIN")
	in := adjustmentInput{ProductID: p.ID, WarehouseID: w.ID, Delta: 3, Reason: "Delivery"}
	h := map[string]string{"Idempotency-Key": "delivery-1"}
	first := f.callWith("POST", "/v1/stock/adjustments", in, h, 201)

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := f.send("POST", "/v1/stock/adjustments", in, h)
			if r.status != 201 || r.header.Get("Idempotency-Replayed") != "true" {
				t.Errorf("retry: %d %s", r.status, r.body)
			}
		}()
	}
	wg.Wait()
	equal(t, f.stock(p, w).OnHand, int64(3))

	in.Delta = 4
	f.callWith("POST", "/v1/stock/adjustments", in, h, 409)
	other := map[string]string{"Idempotency-Key": "delivery-1", "X-Unkey-Principal": f.principal("someone-else", PermRead, PermWrite)}
	f.callWith("POST", "/v1/stock/adjustments", in, other, 201)
	equal(t, f.stock(p, w).OnHand, int64(7))

	// Failed requests do not consume an idempotency key.
	in.Delta = -100
	h["Idempotency-Key"] = "failed"
	f.callWith("POST", "/v1/stock/adjustments", in, h, 409)
	in.Delta = -1
	f.callWith("POST", "/v1/stock/adjustments", in, h, 201)
	f.callWith("GET", "/v1/products", nil, map[string]string{"Idempotency-Key": "x"}, 422)
	if len(first.body) == 0 {
		t.Fatal("empty response")
	}
}

func randomID() string { return strings.ToLower(rand.Text()) }
