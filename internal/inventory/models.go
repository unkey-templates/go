package inventory

import "time"

// Warehouse is a location that stores inventory.
type Warehouse struct {
	ID        string    `json:"id" db:"id"`
	Seq       int64     `json:"-" db:"seq"`
	Code      string    `json:"code" db:"code"`
	Name      string    `json:"name" db:"name"`
	Location  string    `json:"location" db:"location"`
	CreatedAt time.Time `json:"createdAt" db:"created_at"`
	UpdatedAt time.Time `json:"updatedAt" db:"updated_at"`
}

// Product is a catalog item with stock totals across warehouses.
type Product struct {
	ID           string    `json:"id" db:"id"`
	Seq          int64     `json:"-" db:"seq"`
	SKU          string    `json:"sku" db:"sku"`
	Name         string    `json:"name" db:"name"`
	Description  string    `json:"description" db:"description"`
	Category     string    `json:"category" db:"category"`
	PriceCents   int64     `json:"priceCents" db:"price_cents"`
	ReorderPoint int64     `json:"reorderPoint" db:"reorder_point"`
	Archived     bool      `json:"archived" db:"archived"`
	OnHand       int64     `json:"onHand" db:"on_hand"`
	Reserved     int64     `json:"reserved" db:"reserved"`
	Available    int64     `json:"available" db:"available"`
	LowStock     bool      `json:"lowStock" db:"low_stock"`
	CreatedAt    time.Time `json:"createdAt" db:"created_at"`
	UpdatedAt    time.Time `json:"updatedAt" db:"updated_at"`
}

// Stock is the quantity of one product in one warehouse.
type Stock struct {
	ID            string    `json:"id" db:"id"`
	Seq           int64     `json:"-" db:"seq"`
	ProductID     string    `json:"productId" db:"product_id"`
	SKU           string    `json:"sku" db:"sku"`
	ProductName   string    `json:"productName" db:"product_name"`
	WarehouseID   string    `json:"warehouseId" db:"warehouse_id"`
	WarehouseCode string    `json:"warehouseCode" db:"warehouse_code"`
	OnHand        int64     `json:"onHand" db:"on_hand"`
	Reserved      int64     `json:"reserved" db:"reserved"`
	Available     int64     `json:"available" db:"available"`
	UpdatedAt     time.Time `json:"updatedAt" db:"updated_at"`
}

// Movement is an entry in the inventory ledger.
type Movement struct {
	ID            string    `json:"id" db:"id"`
	Seq           int64     `json:"-" db:"seq"`
	ProductID     string    `json:"productId" db:"product_id"`
	SKU           string    `json:"sku" db:"sku"`
	WarehouseID   string    `json:"warehouseId" db:"warehouse_id"`
	WarehouseCode string    `json:"warehouseCode" db:"warehouse_code"`
	OrderID       *string   `json:"orderId" db:"order_id"`
	TransferID    *string   `json:"transferId" db:"transfer_id"`
	Kind          string    `json:"kind" db:"kind"`
	OnHandDelta   int64     `json:"onHandDelta" db:"on_hand_delta"`
	ReservedDelta int64     `json:"reservedDelta" db:"reserved_delta"`
	OnHandAfter   int64     `json:"onHandAfter" db:"on_hand_after"`
	ReservedAfter int64     `json:"reservedAfter" db:"reserved_after"`
	Reason        string    `json:"reason" db:"reason"`
	Actor         string    `json:"actor" db:"actor"`
	CreatedAt     time.Time `json:"createdAt" db:"created_at"`
}

// OrderItem is a product line in an order, with the price at the time of reservation.
type OrderItem struct {
	ProductID      string `json:"productId" db:"product_id"`
	SKU            string `json:"sku" db:"sku"`
	Name           string `json:"name" db:"name"`
	Quantity       int64  `json:"quantity" db:"quantity"`
	UnitPriceCents int64  `json:"unitPriceCents" db:"unit_price_cents"`
}

// Order reserves, ships, or releases stock in one warehouse.
type Order struct {
	ID            string      `json:"id" db:"id"`
	Seq           int64       `json:"-" db:"seq"`
	Reference     string      `json:"reference" db:"reference"`
	Customer      string      `json:"customer" db:"customer"`
	WarehouseID   string      `json:"warehouseId" db:"warehouse_id"`
	WarehouseCode string      `json:"warehouseCode" db:"warehouse_code"`
	Status        string      `json:"status" db:"status"`
	TotalCents    int64       `json:"totalCents" db:"total_cents"`
	Currency      string      `json:"currency" db:"currency"`
	Notes         string      `json:"notes" db:"notes"`
	CreatedBy     string      `json:"createdBy" db:"created_by"`
	Items         []OrderItem `json:"items" db:"-"`
	CreatedAt     time.Time   `json:"createdAt" db:"created_at"`
	UpdatedAt     time.Time   `json:"updatedAt" db:"updated_at"`
}

// Summary contains inventory totals for the dashboard.
type Summary struct {
	Products       int64  `json:"products" db:"products"`
	Warehouses     int64  `json:"warehouses" db:"warehouses"`
	UnitsOnHand    int64  `json:"unitsOnHand" db:"units_on_hand"`
	UnitsReserved  int64  `json:"unitsReserved" db:"units_reserved"`
	LowStock       int64  `json:"lowStock" db:"low_stock"`
	OpenOrders     int64  `json:"openOrders" db:"open_orders"`
	InventoryValue int64  `json:"inventoryValueCents" db:"inventory_value"`
	Currency       string `json:"currency" db:"-"`
}

// StockChange is the resulting stock level and its ledger entry.
type StockChange struct {
	Stock    Stock    `json:"stock"`
	Movement Movement `json:"movement"`
}

// Transfer records the two sides of a movement between warehouses.
type Transfer struct {
	TransferID string      `json:"transferId"`
	From       StockChange `json:"from"`
	To         StockChange `json:"to"`
}

// Page is a cursor-paginated list.
type Page[T any] struct {
	Data       []T     `json:"data"`
	NextCursor *string `json:"nextCursor"`
	HasMore    bool    `json:"hasMore"`
}

// Health reports process and database health.
type Health struct {
	Status        string `json:"status"`
	Database      string `json:"database"`
	UptimeSeconds int64  `json:"uptimeSeconds"`
}

const warehouseSelect = "SELECT id::text AS id, seq, code, name, location, created_at, updated_at FROM warehouses"

const productSelect = `SELECT p.id::text AS id, p.seq, p.sku, p.name, p.description, p.category,
 p.price_cents, p.reorder_point::bigint AS reorder_point, p.archived,
 t.on_hand, t.reserved, (t.on_hand - t.reserved)::bigint AS available,
 (NOT p.archived AND t.on_hand - t.reserved <= p.reorder_point) AS low_stock,
 p.created_at, p.updated_at
 FROM products p
 CROSS JOIN LATERAL (
   SELECT COALESCE(SUM(s.on_hand), 0)::bigint AS on_hand,
          COALESCE(SUM(s.reserved), 0)::bigint AS reserved
   FROM stock s WHERE s.product_id = p.id
 ) t`

const stockSelect = `SELECT s.id::text AS id, s.seq, s.product_id::text AS product_id,
 p.sku, p.name AS product_name, s.warehouse_id::text AS warehouse_id,
 w.code AS warehouse_code, s.on_hand, s.reserved,
 (s.on_hand - s.reserved)::bigint AS available, s.updated_at
 FROM stock s JOIN products p ON p.id = s.product_id
 JOIN warehouses w ON w.id = s.warehouse_id`

const movementSelect = `SELECT m.id::text AS id, m.seq, m.product_id::text AS product_id,
 p.sku, m.warehouse_id::text AS warehouse_id, w.code AS warehouse_code,
 m.order_id::text AS order_id, m.transfer_id::text AS transfer_id, m.kind,
 m.on_hand_delta, m.reserved_delta, m.on_hand_after, m.reserved_after,
 m.reason, m.actor, m.created_at
 FROM movements m JOIN products p ON p.id = m.product_id
 JOIN warehouses w ON w.id = m.warehouse_id`

const orderSelect = `SELECT o.id::text AS id, o.seq, o.reference, o.customer,
 o.warehouse_id::text AS warehouse_id, w.code AS warehouse_code, o.status,
 o.total_cents, 'USD'::text AS currency, o.notes, o.created_by,
 o.created_at, o.updated_at
 FROM orders o JOIN warehouses w ON w.id = o.warehouse_id`
