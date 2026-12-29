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

func TestPublicDemoIsReadOnlyAndNeedsNoAccount(t *testing.T) {
	t.Parallel()
	f := setup(t)
	anonymous := map[string]string{"X-Unkey-Principal": ""}

	for _, path := range []string{"/", "/healthz", "/docs", "/openapi.json", "/assets/app.js"} {
		r := f.send(http.MethodGet, path, nil, anonymous)
		if r.status != 200 {
			t.Fatalf("GET %s = %d", path, r.status)
		}
	}
	page := f.send(http.MethodGet, "/", nil, anonymous)
	for _, want := range []string{"demo-banner", "sign-in-form", "sign-up-form"} {
		if !strings.Contains(string(page.body), want) {
			t.Errorf("homepage does not include %s", want)
		}
	}

	for _, path := range []string{
		"/demo/summary", "/demo/products", "/demo/warehouses", "/demo/stock",
		"/demo/orders", "/demo/movements", "/demo/reports/stock.csv",
	} {
		r := f.send(http.MethodGet, path, nil, anonymous)
		if r.status != 200 {
			t.Errorf("GET %s without credentials = %d: %s", path, r.status, r.body)
		}
		if r.header.Get("X-Demo-Source") != "sample" {
			t.Errorf("GET %s missing X-Demo-Source", path)
		}
	}

	products := decodePage[Product](t, f.send(http.MethodGet, "/demo/products?archived=false", nil, anonymous).body)
	if len(products.Data) != 6 {
		t.Fatalf("demo products = %d, want 6", len(products.Data))
	}
	orders := decodePage[Order](t, f.send(http.MethodGet, "/demo/orders", nil, anonymous).body)
	if len(orders.Data) != 2 || len(orders.Data[0].Items) == 0 {
		t.Fatalf("demo orders = %+v", orders.Data)
	}
	one := f.send(http.MethodGet, "/demo/orders/"+orders.Data[0].ID, nil, anonymous)
	if one.status != 200 {
		t.Fatalf("GET demo order = %d", one.status)
	}
	stock := decodePage[Stock](t, f.send(http.MethodGet, "/demo/stock?productId="+products.Data[0].ID, nil, anonymous).body)
	if len(stock.Data) != 2 {
		t.Fatalf("demo stock for one product = %d, want 2", len(stock.Data))
	}
	low := decodePage[Product](t, f.send(http.MethodGet, "/demo/products?lowStock=true", nil, anonymous).body)
	if len(low.Data) == 0 || len(low.Data) >= 6 {
		t.Fatalf("low stock filter returned %d", len(low.Data))
	}
	first := decodePage[Product](t, f.send(http.MethodGet, "/demo/products?limit=2", nil, anonymous).body)
	if len(first.Data) != 2 || !first.HasMore || first.NextCursor == nil {
		t.Fatalf("demo pagination: %+v", first)
	}
	second := decodePage[Product](t, f.send(http.MethodGet, "/demo/products?limit=2&cursor="+*first.NextCursor, nil, anonymous).body)
	if len(second.Data) != 2 || second.Data[0].ID == first.Data[0].ID {
		t.Fatalf("demo second page: %+v", second)
	}
	csv := f.send(http.MethodGet, "/demo/reports/stock.csv", nil, anonymous)
	if !strings.HasPrefix(string(csv.body), "sku,product,warehouse") || !strings.Contains(csv.header.Get("Content-Disposition"), "stockroom-stock.csv") {
		t.Fatalf("demo csv: %s %s", csv.header.Get("Content-Disposition"), csv.body)
	}

	for _, method := range []string{http.MethodPost, http.MethodPatch, http.MethodDelete} {
		r := f.send(method, "/demo/products", map[string]any{"sku": "X"}, anonymous)
		if r.status != http.StatusMethodNotAllowed {
			t.Errorf("%s /demo/products = %d, want 405", method, r.status)
		}
	}
	if r := f.send(http.MethodGet, "/demo/nope", nil, anonymous); r.status != 404 {
		t.Errorf("GET /demo/nope = %d", r.status)
	}
	if r := f.send(http.MethodGet, "/demo/products?bogus=1", nil, anonymous); r.status != 422 {
		t.Errorf("unknown demo query = %d", r.status)
	}

	// The real API still requires the principal that the Unkey gateway adds.
	if r := f.send(http.MethodGet, "/v1/products", nil, anonymous); r.status != 401 {
		t.Errorf("GET /v1/products without principal = %d, want 401", r.status)
	}
}

func TestPublicDemoDoesNotShowDatabaseInventory(t *testing.T) {
	t.Parallel()
	f := setup(t)
	created := f.call(http.MethodPost, "/v1/products", map[string]any{"sku": "PRIVATE-1", "name": "Private product", "priceCents": 500}, 201)
	_ = created
	r := f.send(http.MethodGet, "/demo/products?limit=100", nil, map[string]string{"X-Unkey-Principal": ""})
	if strings.Contains(string(r.body), "PRIVATE-1") {
		t.Fatal("demo exposed a product created through the API")
	}
}
