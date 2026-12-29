package inventory

import (
	"bytes"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The public demo serves a fixed sample inventory that is built into the
// binary. It never reads the database, so visitors can browse the dashboard
// without an API key and never see inventory that API callers created.

var demoTime = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func demoID(kind byte, n int) string {
	return "00000000-0000-4000-8000-" + string(kind) + "000000000" + strconv.Itoa(n/10) + strconv.Itoa(n%10)
}

type demoData struct {
	warehouses []Warehouse
	products   []Product
	stock      []Stock
	orders     []Order
	movements  []Movement
}

func buildDemo() demoData {
	var d demoData
	at := func(hours int) time.Time { return demoTime.Add(time.Duration(hours) * time.Hour) }
	wh := []struct{ code, name, location string }{
		{"RDU", "Raleigh distribution center", "Raleigh, NC"},
		{"SFO", "Bay Area warehouse", "Oakland, CA"},
	}
	for i, w := range wh {
		d.warehouses = append(d.warehouses, Warehouse{ID: demoID('a', i+1), Seq: int64(i + 1), Code: w.code, Name: w.name, Location: w.location, CreatedAt: at(0), UpdatedAt: at(0)})
	}
	type prod struct {
		sku, name, category, description string
		price, reorder, east, west       int64
	}
	prods := []prod{
		{"MUG-CERAMIC", "Ceramic coffee mug", "kitchen", "Stoneware mug, 350 ml.", 1800, 20, 84, 46},
		{"BOTTLE-750", "Insulated water bottle", "kitchen", "Stainless steel, 750 ml.", 3200, 15, 38, 12},
		{"NOTE-A5", "A5 dotted notebook", "stationery", "Cloth-bound notebook, 160 pages.", 1400, 25, 120, 75},
		{"PEN-BRASS", "Brass ballpoint pen", "stationery", "Refillable brass pen.", 2800, 10, 6, 3},
		{"LAMP-DESK", "Adjustable desk lamp", "lighting", "Dimmable LED desk lamp.", 8900, 8, 17, 9},
		{"TOTE-CANVAS", "Canvas tote bag", "accessories", "Heavy cotton canvas tote.", 2200, 20, 12, 7},
	}
	seq := int64(0)
	move := func(p int, w int, kind string, onHand, reserved int64, onAfter, resAfter int64, order *string, reason string, hours int) {
		seq++
		d.movements = append(d.movements, Movement{
			ID: demoID('d', int(seq)), Seq: seq, ProductID: d.products[p].ID, SKU: prods[p].sku,
			WarehouseID: d.warehouses[w].ID, WarehouseCode: d.warehouses[w].Code, OrderID: order,
			Kind: kind, OnHandDelta: onHand, ReservedDelta: reserved, OnHandAfter: onAfter, ReservedAfter: resAfter,
			Reason: reason, Actor: "seed", CreatedAt: at(hours),
		})
	}
	reservedEast := map[int]int64{0: 4, 2: 10}
	reservedWest := map[int]int64{4: 2}
	for i, p := range prods {
		d.products = append(d.products, Product{
			ID: demoID('b', i+1), Seq: int64(i + 1), SKU: p.sku, Name: p.name, Description: p.description,
			Category: p.category, PriceCents: p.price, ReorderPoint: p.reorder, CreatedAt: at(0), UpdatedAt: at(0),
		})
	}
	for i, p := range prods {
		for w, qty := range []int64{p.east, p.west} {
			move(i, w, "adjustment", qty, 0, qty, 0, nil, "Opening stock", 1)
		}
	}
	order := func(n int, ref, customer, notes string, w int, lines [][2]int64, hours int) {
		id := demoID('c', n)
		o := Order{ID: id, Seq: int64(n), Reference: ref, Customer: customer, WarehouseID: d.warehouses[w].ID,
			WarehouseCode: d.warehouses[w].Code, Status: "reserved", Currency: "USD", Notes: notes,
			CreatedBy: "seed", Items: []OrderItem{}, CreatedAt: at(hours), UpdatedAt: at(hours)}
		for _, l := range lines {
			p := int(l[0])
			o.Items = append(o.Items, OrderItem{ProductID: d.products[p].ID, SKU: prods[p].sku, Name: prods[p].name, Quantity: l[1], UnitPriceCents: prods[p].price})
			o.TotalCents += l[1] * prods[p].price
			onHand := prods[p].east
			if w == 1 {
				onHand = prods[p].west
			}
			move(p, w, "reserve", 0, l[1], onHand, l[1], &id, "Reserved for order "+ref, hours)
		}
		d.orders = append(d.orders, o)
	}
	order(1, "SO-1001", "Northside Studio", "", 0, [][2]int64{{0, 4}, {2, 10}}, 3)
	order(2, "SO-1002", "Harbor Books", "Leave at the front desk.", 1, [][2]int64{{4, 2}}, 4)

	stockSeq := int64(0)
	for i, p := range prods {
		var onHand, reserved int64
		for w, qty := range []int64{p.east, p.west} {
			res := reservedEast[i]
			if w == 1 {
				res = reservedWest[i]
			}
			stockSeq++
			d.stock = append(d.stock, Stock{
				ID: demoID('e', int(stockSeq)), Seq: stockSeq, ProductID: d.products[i].ID, SKU: p.sku, ProductName: p.name,
				WarehouseID: d.warehouses[w].ID, WarehouseCode: d.warehouses[w].Code,
				OnHand: qty, Reserved: res, Available: qty - res, UpdatedAt: at(4),
			})
			onHand += qty
			reserved += res
		}
		pr := &d.products[i]
		pr.OnHand, pr.Reserved, pr.Available = onHand, reserved, onHand-reserved
		pr.LowStock = pr.Available <= pr.ReorderPoint
		pr.UpdatedAt = at(4)
	}
	return d
}

var demo = buildDemo()

func containsFold(haystack, needle string) bool {
	return strings.Contains(strings.ToLower(haystack), strings.ToLower(needle))
}

// demoQuery parses and checks the query string of a demo request.
func demoQuery(r *http.Request, allowed ...string) (url.Values, int, int64, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, 0, 0, badRequest("The query string is malformed")
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var fields []FieldError
	for _, k := range keys {
		if !slices.Contains(allowed, k) {
			fields = append(fields, FieldError{Path: k, Message: "is not a recognized query parameter"})
		} else if len(q[k]) != 1 {
			fields = append(fields, FieldError{Path: k, Message: "must be specified only once"})
		}
	}
	limit := 20
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			fields = append(fields, FieldError{Path: "limit", Message: "must be an integer between 1 and 100"})
		} else {
			limit = n
		}
	}
	for _, k := range []string{"productId", "warehouseId", "orderId"} {
		if v := q.Get(k); v != "" {
			if !compiled(uuidSchema()["pattern"].(string)).MatchString(v) {
				fields = append(fields, FieldError{Path: k, Message: "must be a UUID"})
			}
			q.Set(k, strings.ToLower(v))
		}
	}
	for _, k := range []string{"lowStock", "archived"} {
		if v := q.Get(k); v != "" && v != "true" && v != "false" {
			fields = append(fields, FieldError{Path: k, Message: "must be true or false"})
		}
	}
	if v := q.Get("status"); v != "" && !slices.Contains([]string{"reserved", "fulfilled", "cancelled"}, v) {
		fields = append(fields, FieldError{Path: "status", Message: "must be reserved, fulfilled, or cancelled"})
	}
	if v := q.Get("kind"); v != "" && !slices.Contains([]string{"adjustment", "transfer_in", "transfer_out", "reserve", "release", "ship"}, v) {
		fields = append(fields, FieldError{Path: "kind", Message: "is not a recognized movement type"})
	}
	var before int64
	if raw := q.Get("cursor"); raw != "" {
		b, err := base64.RawURLEncoding.DecodeString(raw)
		var c cursor
		if err != nil || json.Unmarshal(b, &c) != nil || c.Resource != r.URL.Path || c.Before < 1 {
			if len(fields) == 0 {
				return nil, 0, 0, badRequest("Invalid cursor")
			}
		}
		before = c.Before
	}
	if len(fields) > 0 {
		return nil, 0, 0, &Problem{Status: http.StatusUnprocessableEntity, Code: "validation_failed", Detail: "The request contains invalid data", Errors: fields}
	}
	return q, limit, before, nil
}

func demoPage[T any](path string, items []T, limit int, before int64, seq func(T) int64) Page[T] {
	sorted := slices.Clone(items)
	slices.SortFunc(sorted, func(a, b T) int {
		switch {
		case seq(a) > seq(b):
			return -1
		case seq(a) < seq(b):
			return 1
		}
		return 0
	})
	if before > 0 {
		sorted = slices.DeleteFunc(sorted, func(v T) bool { return seq(v) >= before })
	}
	page := Page[T]{Data: sorted}
	if page.Data == nil {
		page.Data = []T{}
	}
	if len(sorted) > limit {
		page.Data = sorted[:limit]
		page.HasMore = true
		b, _ := json.Marshal(cursor{Resource: path, Before: seq(sorted[limit-1])})
		c := base64.RawURLEncoding.EncodeToString(b)
		page.NextCursor = &c
	}
	return page
}

func demoSummary() Summary {
	s := Summary{Currency: "USD"}
	for _, p := range demo.products {
		if !p.Archived {
			s.Products++
		}
		if p.LowStock {
			s.LowStock++
		}
	}
	s.Warehouses = int64(len(demo.warehouses))
	for _, st := range demo.stock {
		s.UnitsOnHand += st.OnHand
		s.UnitsReserved += st.Reserved
		for _, p := range demo.products {
			if p.ID == st.ProductID {
				s.InventoryValue += st.OnHand * p.PriceCents
			}
		}
	}
	for _, o := range demo.orders {
		if o.Status == "reserved" {
			s.OpenOrders++
		}
	}
	return s
}

func demoCSV(w http.ResponseWriter, q url.Values) result {
	var buf bytes.Buffer
	cw := csv.NewWriter(&buf)
	_ = cw.Write([]string{"sku", "product", "warehouse", "on_hand", "reserved", "available", "updated_at"})
	rows := slices.Clone(demo.stock)
	slices.SortFunc(rows, func(a, b Stock) int {
		switch {
		case a.Seq > b.Seq:
			return -1
		case a.Seq < b.Seq:
			return 1
		}
		return 0
	})
	for _, st := range rows {
		if v := q.Get("productId"); v != "" && v != st.ProductID {
			continue
		}
		if v := q.Get("warehouseId"); v != "" && v != st.WarehouseID {
			continue
		}
		_ = cw.Write([]string{
			csvSafe(st.SKU), csvSafe(st.ProductName), csvSafe(st.WarehouseCode),
			strconv.FormatInt(st.OnHand, 10), strconv.FormatInt(st.Reserved, 10),
			strconv.FormatInt(st.Available, 10), st.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		})
	}
	cw.Flush()
	w.Header().Set("Content-Disposition", "attachment; filename=\"stockroom-stock.csv\"")
	return result{status: http.StatusOK, body: buf.Bytes(), contentType: "text/csv; charset=utf-8"}
}

// demoRoute serves the read-only public demo under /demo/.
func (s *Server) demoRoute(w http.ResponseWriter, r *http.Request) string {
	path := r.URL.Path
	name := path
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.writeProblem(w, r, problem(http.StatusMethodNotAllowed, "method_not_allowed", "The demo is read-only"))
		return "demo"
	}
	w.Header().Set("X-Demo-Source", "sample")
	fail := func(err error) string {
		s.writeProblem(w, r, err)
		return name
	}
	send := func(res result) string {
		s.writeResult(w, r, res)
		return name
	}
	parts := strings.Split(strings.TrimPrefix(path, "/demo/"), "/")
	id := ""
	if len(parts) == 2 {
		id = strings.ToLower(parts[1])
	}
	switch {
	case path == "/demo/summary":
		if _, _, _, err := demoQuery(r); err != nil {
			return fail(err)
		}
		return send(ok(demoSummary()))
	case path == "/demo/products" || (len(parts) == 2 && parts[0] == "products"):
		if id != "" && !compiled(uuidSchema()["pattern"].(string)).MatchString(id) {
			return fail(invalid("id", "must be a UUID"))
		}
		if id != "" {
			for _, p := range demo.products {
				if p.ID == id {
					return send(ok(p))
				}
			}
			return fail(notFound("Product"))
		}
		q, limit, before, err := demoQuery(r, "limit", "cursor", "q", "category", "lowStock", "archived")
		if err != nil {
			return fail(err)
		}
		var out []Product
		for _, p := range demo.products {
			if v := q.Get("q"); v != "" && !containsFold(p.SKU, v) && !containsFold(p.Name, v) {
				continue
			}
			if v := q.Get("category"); v != "" && v != p.Category {
				continue
			}
			if v := q.Get("lowStock"); v != "" && (v == "true") != p.LowStock {
				continue
			}
			if v := q.Get("archived"); v != "" && (v == "true") != p.Archived {
				continue
			}
			out = append(out, p)
		}
		return send(ok(demoPage(path, out, limit, before, func(p Product) int64 { return p.Seq })))
	case path == "/demo/warehouses" || (len(parts) == 2 && parts[0] == "warehouses"):
		if id != "" && !compiled(uuidSchema()["pattern"].(string)).MatchString(id) {
			return fail(invalid("id", "must be a UUID"))
		}
		if id != "" {
			for _, x := range demo.warehouses {
				if x.ID == id {
					return send(ok(x))
				}
			}
			return fail(notFound("Warehouse"))
		}
		q, limit, before, err := demoQuery(r, "limit", "cursor", "q")
		if err != nil {
			return fail(err)
		}
		var out []Warehouse
		for _, x := range demo.warehouses {
			if v := q.Get("q"); v != "" && !containsFold(x.Code, v) && !containsFold(x.Name, v) && !containsFold(x.Location, v) {
				continue
			}
			out = append(out, x)
		}
		return send(ok(demoPage(path, out, limit, before, func(x Warehouse) int64 { return x.Seq })))
	case path == "/demo/stock":
		q, limit, before, err := demoQuery(r, "limit", "cursor", "productId", "warehouseId")
		if err != nil {
			return fail(err)
		}
		var out []Stock
		for _, x := range demo.stock {
			if v := q.Get("productId"); v != "" && v != x.ProductID {
				continue
			}
			if v := q.Get("warehouseId"); v != "" && v != x.WarehouseID {
				continue
			}
			out = append(out, x)
		}
		return send(ok(demoPage(path, out, limit, before, func(x Stock) int64 { return x.Seq })))
	case path == "/demo/movements":
		q, limit, before, err := demoQuery(r, "limit", "cursor", "productId", "warehouseId", "orderId", "kind")
		if err != nil {
			return fail(err)
		}
		var out []Movement
		for _, x := range demo.movements {
			if v := q.Get("productId"); v != "" && v != x.ProductID {
				continue
			}
			if v := q.Get("warehouseId"); v != "" && v != x.WarehouseID {
				continue
			}
			if v := q.Get("orderId"); v != "" && (x.OrderID == nil || v != *x.OrderID) {
				continue
			}
			if v := q.Get("kind"); v != "" && v != x.Kind {
				continue
			}
			out = append(out, x)
		}
		return send(ok(demoPage(path, out, limit, before, func(x Movement) int64 { return x.Seq })))
	case path == "/demo/orders" || (len(parts) == 2 && parts[0] == "orders"):
		if id != "" && !compiled(uuidSchema()["pattern"].(string)).MatchString(id) {
			return fail(invalid("id", "must be a UUID"))
		}
		if id != "" {
			for _, x := range demo.orders {
				if x.ID == id {
					return send(ok(x))
				}
			}
			return fail(notFound("Order"))
		}
		q, limit, before, err := demoQuery(r, "limit", "cursor", "status", "warehouseId", "q")
		if err != nil {
			return fail(err)
		}
		var out []Order
		for _, x := range demo.orders {
			if v := q.Get("status"); v != "" && v != x.Status {
				continue
			}
			if v := q.Get("warehouseId"); v != "" && v != x.WarehouseID {
				continue
			}
			if v := q.Get("q"); v != "" && !containsFold(x.Reference, v) && !containsFold(x.Customer, v) {
				continue
			}
			out = append(out, x)
		}
		return send(ok(demoPage(path, out, limit, before, func(x Order) int64 { return x.Seq })))
	case path == "/demo/reports/stock.csv":
		q, _, _, err := demoQuery(r, "productId", "warehouseId")
		if err != nil {
			return fail(err)
		}
		return send(demoCSV(w, q))
	}
	s.writeProblem(w, r, notFound("Route"))
	return "unmatched"
}
