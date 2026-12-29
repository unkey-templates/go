-- Every account owns one workspace, and all inventory belongs to a workspace.
-- owner_id is null only for inventory that existed before the first account, or
-- after its owner is deleted. No one can open such a workspace in the dashboard
-- until an operator sets owner_id.
CREATE TABLE workspaces (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 140),
    owner_id uuid UNIQUE REFERENCES users (id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

INSERT INTO workspaces (name, owner_id)
SELECT name || '''s workspace', id FROM users;

-- Stock, orders, and movements can't exist without a product and a warehouse.
INSERT INTO workspaces (name)
SELECT 'Imported inventory'
WHERE NOT EXISTS (SELECT FROM users)
  AND (EXISTS (SELECT FROM warehouses) OR EXISTS (SELECT FROM products)
    OR EXISTS (SELECT FROM idempotency_keys) OR EXISTS (SELECT FROM seed_runs));

-- Existing rows move to the workspace of the first account, or to the workspace
-- without an owner when there are no accounts.
DO $$
DECLARE
    target uuid;
    tbl text;
BEGIN
    SELECT w.id INTO target
    FROM workspaces w LEFT JOIN users u ON u.id = w.owner_id
    ORDER BY u.created_at, u.id
    LIMIT 1;

    FOREACH tbl IN ARRAY ARRAY['warehouses', 'products', 'stock', 'orders', 'order_items', 'movements', 'idempotency_keys', 'seed_runs'] LOOP
        EXECUTE format('ALTER TABLE %I ADD COLUMN workspace_id uuid REFERENCES workspaces (id) ON DELETE RESTRICT', tbl);
        EXECUTE format('UPDATE %I SET workspace_id = $1', tbl) USING target;
        EXECUTE format('ALTER TABLE %I ALTER COLUMN workspace_id SET NOT NULL', tbl);
    END LOOP;
END $$;

-- Codes, SKUs, and order references are unique within a workspace.
-- UNIQUE (workspace_id, id) is the target of the foreign keys below.
ALTER TABLE warehouses
    DROP CONSTRAINT warehouses_code_key,
    ADD CONSTRAINT warehouses_workspace_code_key UNIQUE (workspace_id, code),
    ADD CONSTRAINT warehouses_workspace_id_key UNIQUE (workspace_id, id);

ALTER TABLE products
    DROP CONSTRAINT products_sku_key,
    ADD CONSTRAINT products_workspace_sku_key UNIQUE (workspace_id, sku),
    ADD CONSTRAINT products_workspace_id_key UNIQUE (workspace_id, id);

ALTER TABLE orders
    DROP CONSTRAINT orders_reference_key,
    ADD CONSTRAINT orders_workspace_reference_key UNIQUE (workspace_id, reference),
    ADD CONSTRAINT orders_workspace_id_key UNIQUE (workspace_id, id);

ALTER TABLE idempotency_keys
    DROP CONSTRAINT idempotency_keys_pkey,
    ADD PRIMARY KEY (workspace_id, scope, key);

ALTER TABLE seed_runs
    DROP CONSTRAINT seed_runs_pkey,
    ADD PRIMARY KEY (workspace_id, name);

-- Postgres rejects a row that refers to a record in another workspace.
ALTER TABLE stock
    DROP CONSTRAINT stock_product_id_fkey,
    DROP CONSTRAINT stock_warehouse_id_fkey,
    ADD CONSTRAINT stock_product_fkey FOREIGN KEY (workspace_id, product_id) REFERENCES products (workspace_id, id) ON DELETE RESTRICT,
    ADD CONSTRAINT stock_warehouse_fkey FOREIGN KEY (workspace_id, warehouse_id) REFERENCES warehouses (workspace_id, id) ON DELETE RESTRICT;

ALTER TABLE orders
    DROP CONSTRAINT orders_warehouse_id_fkey,
    ADD CONSTRAINT orders_warehouse_fkey FOREIGN KEY (workspace_id, warehouse_id) REFERENCES warehouses (workspace_id, id) ON DELETE RESTRICT;

ALTER TABLE order_items
    DROP CONSTRAINT order_items_order_id_fkey,
    DROP CONSTRAINT order_items_product_id_fkey,
    ADD CONSTRAINT order_items_order_fkey FOREIGN KEY (workspace_id, order_id) REFERENCES orders (workspace_id, id) ON DELETE CASCADE,
    ADD CONSTRAINT order_items_product_fkey FOREIGN KEY (workspace_id, product_id) REFERENCES products (workspace_id, id) ON DELETE RESTRICT;

ALTER TABLE movements
    DROP CONSTRAINT movements_product_id_fkey,
    DROP CONSTRAINT movements_warehouse_id_fkey,
    DROP CONSTRAINT movements_order_id_fkey,
    ADD CONSTRAINT movements_product_fkey FOREIGN KEY (workspace_id, product_id) REFERENCES products (workspace_id, id) ON DELETE RESTRICT,
    ADD CONSTRAINT movements_warehouse_fkey FOREIGN KEY (workspace_id, warehouse_id) REFERENCES warehouses (workspace_id, id) ON DELETE RESTRICT,
    ADD CONSTRAINT movements_order_fkey FOREIGN KEY (workspace_id, order_id) REFERENCES orders (workspace_id, id) ON DELETE RESTRICT;

-- Lists are filtered by workspace and sorted by seq.
CREATE INDEX warehouses_workspace_seq_idx ON warehouses (workspace_id, seq);
CREATE INDEX products_workspace_seq_idx ON products (workspace_id, seq);
CREATE INDEX stock_workspace_seq_idx ON stock (workspace_id, seq);
CREATE INDEX orders_workspace_seq_idx ON orders (workspace_id, seq);
CREATE INDEX movements_workspace_seq_idx ON movements (workspace_id, seq);

DROP INDEX products_category_idx;
CREATE INDEX products_workspace_category_idx ON products (workspace_id, category);
DROP INDEX orders_status_idx;
CREATE INDEX orders_workspace_status_idx ON orders (workspace_id, status, seq);
