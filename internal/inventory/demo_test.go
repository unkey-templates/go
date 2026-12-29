package inventory

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func decodePage[T any](t *testing.T, body []byte) Page[T] {
	t.Helper()
	var p Page[T]
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("decode page: %v: %s", err, body)
	}
	return p
}

func TestPublicDemoIsReadOnlyAndNeedsNoKey(t *testing.T) {
	f := setup(t)
	noKey := map[string]string{"X-Unkey-Principal": ""}

	for _, path := range []string{"/", "/assets/app.js"} {
		r := f.send(http.MethodGet, path, nil, noKey)
		if r.status != 200 {
			t.Fatalf("GET %s = %d", path, r.status)
		}
	}
	page := f.send(http.MethodGet, "/", nil, noKey)
	if !strings.Contains(string(page.body), "demo-banner") {
		t.Fatal("homepage does not include the demo banner")
	}
	js := f.send(http.MethodGet, "/assets/app.js", nil, noKey)
	if !strings.Contains(string(js.body), "startDemo();") {
		t.Fatal("dashboard does not open the demo on load")
	}

	for _, path := range []string{
		"/demo/summary", "/demo/products", "/demo/warehouses", "/demo/stock",
		"/demo/orders", "/demo/movements", "/demo/reports/stock.csv",
	} {
		r := f.send(http.MethodGet, path, nil, noKey)
		if r.status != 200 {
			t.Errorf("GET %s without a key = %d: %s", path, r.status, r.body)
		}
		if r.header.Get("X-Demo-Source") != "sample" {
			t.Errorf("GET %s missing X-Demo-Source", path)
		}
	}

	products := decodePage[Product](t, f.send(http.MethodGet, "/demo/products?archived=false", nil, noKey).body)
	if len(products.Data) != 6 {
		t.Fatalf("demo products = %d, want 6", len(products.Data))
	}
	orders := decodePage[Order](t, f.send(http.MethodGet, "/demo/orders", nil, noKey).body)
	if len(orders.Data) != 2 || len(orders.Data[0].Items) == 0 {
		t.Fatalf("demo orders = %+v", orders.Data)
	}
	one := f.send(http.MethodGet, "/demo/orders/"+orders.Data[0].ID, nil, noKey)
	if one.status != 200 {
		t.Fatalf("GET demo order = %d", one.status)
	}
	stock := decodePage[Stock](t, f.send(http.MethodGet, "/demo/stock?productId="+products.Data[0].ID, nil, noKey).body)
	if len(stock.Data) != 2 {
		t.Fatalf("demo stock for one product = %d, want 2", len(stock.Data))
	}
	low := decodePage[Product](t, f.send(http.MethodGet, "/demo/products?lowStock=true", nil, noKey).body)
	if len(low.Data) == 0 || len(low.Data) >= 6 {
		t.Fatalf("low stock filter returned %d", len(low.Data))
	}
	first := decodePage[Product](t, f.send(http.MethodGet, "/demo/products?limit=2", nil, noKey).body)
	if len(first.Data) != 2 || !first.HasMore || first.NextCursor == nil {
		t.Fatalf("demo pagination: %+v", first)
	}
	second := decodePage[Product](t, f.send(http.MethodGet, "/demo/products?limit=2&cursor="+*first.NextCursor, nil, noKey).body)
	if len(second.Data) != 2 || second.Data[0].ID == first.Data[0].ID {
		t.Fatalf("demo second page: %+v", second)
	}
	csv := f.send(http.MethodGet, "/demo/reports/stock.csv", nil, noKey)
	if !strings.HasPrefix(string(csv.body), "sku,product,warehouse") || !strings.Contains(csv.header.Get("Content-Disposition"), "stockroom-stock.csv") {
		t.Fatalf("demo csv: %s %s", csv.header.Get("Content-Disposition"), csv.body)
	}

	for _, method := range []string{http.MethodPost, http.MethodPatch, http.MethodDelete} {
		r := f.send(method, "/demo/products", map[string]any{"sku": "X"}, noKey)
		if r.status != http.StatusMethodNotAllowed {
			t.Errorf("%s /demo/products = %d, want 405", method, r.status)
		}
	}
	if r := f.send(http.MethodGet, "/demo/nope", nil, noKey); r.status != 404 {
		t.Errorf("GET /demo/nope = %d", r.status)
	}
	if r := f.send(http.MethodGet, "/demo/products?bogus=1", nil, noKey); r.status != 422 {
		t.Errorf("unknown demo query = %d", r.status)
	}

	// The real API still requires the principal that the Unkey gateway adds.
	if r := f.send(http.MethodGet, "/v1/products", nil, noKey); r.status != 401 {
		t.Errorf("GET /v1/products without principal = %d, want 401", r.status)
	}
}

func TestPublicDemoDoesNotShowDatabaseInventory(t *testing.T) {
	f := setup(t)
	created := f.call(http.MethodPost, "/v1/products", map[string]any{"sku": "PRIVATE-1", "name": "Private product", "priceCents": 500}, 201)
	_ = created
	r := f.send(http.MethodGet, "/demo/products?limit=100", nil, map[string]string{"X-Unkey-Principal": ""})
	if strings.Contains(string(r.body), "PRIVATE-1") {
		t.Fatal("demo exposed a product created through the API")
	}
}
