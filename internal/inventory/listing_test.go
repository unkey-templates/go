package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestPaginationAndFilters(t *testing.T) {
	t.Parallel()
	f := setup(t)
	w := f.warehouse("MAIN")
	var products []Product
	for i := 0; i < 5; i++ {
		products = append(products, f.product(fmt.Sprintf("SKU_%d", i)))
	}
	f.adjust(products[0], w, 10)

	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		path := "/v1/products?limit=2"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		var page Page[Product]
		f.call("GET", path, nil, 200, &page)
		pages++
		for _, p := range page.Data {
			if seen[p.ID] {
				t.Fatalf("duplicate product %s", p.ID)
			}
			seen[p.ID] = true
		}
		if page.NextCursor == nil {
			equal(t, page.HasMore, false)
			break
		}
		cursor = *page.NextCursor
		if pages > 5 {
			t.Fatal("pagination did not terminate")
		}
	}
	equal(t, len(seen), 5)
	equal(t, pages, 3)

	check := func(path string, want int) {
		t.Helper()
		var page Page[Product]
		f.call("GET", path, nil, 200, &page)
		equal(t, len(page.Data), want)
	}
	check("/v1/products?lowStock=false", 1)
	check("/v1/products?lowStock=true", 4)
	check("/v1/products?category=tools&q=sku_1", 1)
	check("/v1/products?q="+url.QueryEscape("%"), 0)
	check("/v1/products?archived=true", 0)
	check("/v1/products?category=other", 0)

	f.call("GET", "/v1/products?cursor=invalid", nil, 400)
	f.call("GET", "/v1/warehouses?cursor="+url.QueryEscape(cursor), nil, 400)
	var warehouses Page[Warehouse]
	f.call("GET", "/v1/warehouses?q=main", nil, 200, &warehouses)
	equal(t, len(warehouses.Data), 1)

	f.call("PATCH", "/v1/products/"+products[0].ID, map[string]any{"name": "=1+2"}, 200)
	csv := f.call("GET", "/v1/reports/stock.csv", nil, 200)
	if !strings.Contains(string(csv.body), "'=1+2") {
		t.Errorf("CSV did not escape formula: %s", csv.body)
	}
}

func TestValidation(t *testing.T) {
	t.Parallel()
	f := setup(t)
	p := f.product("VALID")
	tests := []struct {
		name, method, path string
		body               any
		headers            map[string]string
		want               int
	}{
		{"malformed", "POST", "/v1/products", "{", nil, 400},
		{"array", "POST", "/v1/products", "[]", nil, 422},
		{"null body", "POST", "/v1/products", "null", nil, 422},
		{"missing fields", "POST", "/v1/products", "{}", nil, 422},
		{"unknown field", "POST", "/v1/products", `{"sku":"X","name":"X","priceCents":1,"extra":true}`, nil, 422},
		{"wrong case", "POST", "/v1/products", `{"SKU":"X","name":"X","priceCents":1}`, nil, 422},
		{"duplicate field", "POST", "/v1/products", `{"sku":"X","sku":"Y","name":"X","priceCents":1}`, nil, 400},
		{"null field", "PATCH", "/v1/products/" + p.ID, `{"name":null}`, nil, 422},
		{"blank name", "PATCH", "/v1/products/" + p.ID, `{"name":"   "}`, nil, 422},
		{"fraction", "PATCH", "/v1/products/" + p.ID, `{"priceCents":1.5}`, nil, 422},
		{"empty patch", "PATCH", "/v1/products/" + p.ID, "{}", nil, 422},
		{"content type", "POST", "/v1/products", "{}", map[string]string{"Content-Type": "text/plain"}, 415},
		{"large body", "POST", "/v1/products", `{"name":"` + strings.Repeat("a", maxBodyBytes) + `"}`, nil, 413},
		{"bad id", "GET", "/v1/products/nope", nil, nil, 422},
		{"bad limit", "GET", "/v1/products?limit=101", nil, nil, 422},
		{"duplicate query", "GET", "/v1/products?limit=1&limit=2", nil, nil, 422},
		{"unknown query", "GET", "/v1/products?sort=name", nil, nil, 422},
		{"bad bool", "GET", "/v1/products?archived=yes", nil, nil, 422},
		{"bad query escaping", "GET", "/v1/products?q=%zz", nil, nil, 400},
		{"unknown route", "GET", "/v1/nope", nil, nil, 404},
		{"wrong method", "PUT", "/v1/products/" + p.ID, nil, nil, 405},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sub := *f
			sub.t = t
			sub.callWith(tt.method, tt.path, tt.body, tt.headers, tt.want)
		})
	}
	w := f.warehouse("MAIN")
	f.call("POST", "/v1/stock/adjustments", adjustmentInput{ProductID: p.ID, WarehouseID: w.ID, Delta: 0, Reason: "Zero"}, 422)
	f.call("POST", "/v1/orders", orderInput{Reference: "DUP", Customer: "C", WarehouseID: w.ID,
		Items: []orderItemInput{{ProductID: p.ID, Quantity: 1}, {ProductID: strings.ToUpper(p.ID), Quantity: 1}}}, 422)
}

func TestAuthentication(t *testing.T) {
	t.Parallel()
	f := setup(t)
	tests := []struct {
		name, method, header string
		want                 int
	}{
		{"missing", "GET", "", 401},
		{"malformed", "GET", "{", 401},
		{"wrong version", "GET", `{"version":"v2","subject":"x","source":{"key":{"keyId":"k","keySpaceId":"s"}}}`, 401},
		{"no permissions", "GET", f.principal("tester"), 403},
		{"read only", "GET", f.principal("tester", PermRead), 200},
		{"read only write", "POST", f.principal("tester", PermRead), 403},
		{"write only read", "GET", f.principal("tester", PermWrite), 403},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sub := *f
			sub.t = t
			r := sub.callWith(tt.method, "/v1/warehouses", nil, map[string]string{"X-Unkey-Principal": tt.header}, tt.want)
			equal(t, r.header.Get("Cache-Control"), "no-store")
		})
	}
}

func TestMigrationsSeedAndHealth(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	applied := 0
	if err := Migrate(ctx, f.db, func(string) { applied++ }); err != nil {
		t.Fatal(err)
	}
	equal(t, applied, 0)

	created, err := Seed(ctx, f.db, f.workspace, "seed")
	if err != nil {
		t.Fatal(err)
	}
	equal(t, created, true)
	created, err = Seed(ctx, f.db, f.workspace, "seed")
	if err != nil {
		t.Fatal(err)
	}
	equal(t, created, false)

	if _, err := f.db.Exec(ctx, "UPDATE stockroom_migrations SET checksum='changed'"); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, f.db, nil); err == nil {
		t.Fatal("expected changed migration to fail")
	}

	var h Health
	f.call("GET", "/healthz", nil, 200, &h)
	equal(t, h.Database, "up")
	for _, path := range []string{"/", "/docs", "/assets/app.js", "/assets/styles.css", "/assets/docs.js", "/assets/favicon.svg"} {
		f.call("GET", path, nil, 200)
	}
	r := f.call("GET", "/openapi.json", nil, 200)
	var doc struct {
		OpenAPI string                    `json:"openapi"`
		Paths   map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(r.body, &doc); err != nil {
		t.Fatal(err)
	}
	equal(t, doc.OpenAPI, "3.1.0")
	for _, rt := range f.server.routes {
		if _, ok := doc.Paths["/v1"+rt.path][strings.ToLower(rt.method)]; !ok {
			t.Errorf("OpenAPI is missing %s %s", rt.method, rt.path)
		}
	}

	secret := f.principal("private-subject", PermRead)
	f.callWith("GET", "/v1/products", nil, map[string]string{"X-Unkey-Principal": secret, "X-Request-ID": "test-request"}, 200)
	logs := f.logs.String()
	if strings.Contains(logs, "private-subject") || strings.Contains(logs, "key_test") {
		t.Error("logs contain principal data")
	}
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if !json.Valid([]byte(line)) {
			t.Errorf("log is not JSON: %s", line)
		}
	}

	down, err := Open(ctx, "DATABASE_URL", "postgres://nobody@127.0.0.1:1/none?sslmode=disable&connect_timeout=1", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer down.Close()
	s, err := New(down, f.server.log)
	if err != nil {
		t.Fatal(err)
	}
	sub := *f
	sub.server = s
	sub.call("GET", "/healthz", nil, 200, &h)
	equal(t, h.Database, "down")
	sub.call("GET", "/v1/products", nil, 503)
}

func TestConfigAndTLS(t *testing.T) {
	t.Parallel()
	env := map[string]string{"DATABASE_URL": "postgres://example.com:6432/db?sslmode=verify-full&channel_binding=require"}
	get := func(k string) string { return env[k] }
	c, err := LoadConfig(get)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, c.Port, 3000)
	equal(t, c.MigrationDatabaseURL, env["DATABASE_URL"])
	env["DATABASE_UNPOOLED_URL"] = "postgres://example.com:5432/db"
	c, err = LoadConfig(get)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, c.MigrationDatabaseURL, env["DATABASE_UNPOOLED_URL"])

	cfg, err := poolConfig("DATABASE_URL", env["DATABASE_URL"], 5)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnConfig.TLSConfig == nil || cfg.ConnConfig.TLSConfig.InsecureSkipVerify || cfg.ConnConfig.TLSConfig.ServerName != "example.com" {
		t.Error("verify-full TLS was not preserved")
	}
	equal(t, cfg.ConnConfig.ChannelBinding, "require")

	for k, v := range map[string]string{"PORT": "0", "LOG_LEVEL": "loud", "DB_MAX_CONNS": "101"} {
		_, err := LoadConfig(func(key string) string {
			if key == k {
				return v
			}
			return ""
		})
		if err == nil {
			t.Errorf("expected invalid %s to fail", k)
		}
	}
	_, err = poolConfig("DATABASE_URL", "mysql://user:secret-password@host/db", 1)
	if err == nil || strings.Contains(err.Error(), "secret-password") {
		t.Errorf("expected a redacted configuration error, got %v", err)
	}
}
