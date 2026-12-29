package inventory

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SampleData reports whether a request added the sample inventory.
type SampleData struct {
	Created bool `json:"created"`
}

func (s *Server) sampleDataRoute() *route {
	return &route{
		method: "POST", path: "/sample-data", summary: "Load sample inventory once per workspace", tag: "Workspace", operationID: "loadSampleData",
		permission: PermWrite, response: SampleData{}, status: 200,
		handle: func(r *request) (result, error) {
			created, err := Seed(r.Context(), s.db, r.workspace(), r.actor())
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				err = problem(http.StatusConflict, "already_exists", "The workspace already has a warehouse, product, or order with the same code as the sample data")
			}
			return ok(SampleData{Created: created}), err
		},
	}
}

// Seed inserts sample inventory once per workspace. Running it again does not
// change data or restore sample records that the user has edited or removed.
func Seed(ctx context.Context, db *pgxpool.Pool, workspaceID, actor string) (bool, error) {
	if exists, err := workspaceExists(ctx, db, workspaceID); err != nil {
		return false, err
	} else if !exists {
		return false, notFound("Workspace")
	}
	created := false
	err := pgx.BeginFunc(ctx, db, func(t pgx.Tx) error {
		tag, err := t.Exec(ctx, "INSERT INTO seed_runs (workspace_id, name) VALUES ($1::uuid, 'stockroom-v1') ON CONFLICT (workspace_id, name) DO NOTHING", workspaceID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		created = true
		warehouses := []warehouseInput{
			{Code: "RDU", Name: "Raleigh distribution center", Location: "Raleigh, NC"},
			{Code: "SFO", Name: "Bay Area warehouse", Location: "Oakland, CA"},
		}
		wids := make([]string, len(warehouses))
		for i, in := range warehouses {
			res, err := insertWarehouse(ctx, t, workspaceID, in)
			if err != nil {
				return err
			}
			wids[i] = res.body.(Warehouse).ID
		}
		products := []struct {
			in         productInput
			east, west int64
		}{
			{productInput{SKU: "MUG-CERAMIC", Name: "Ceramic coffee mug", Category: "kitchen", PriceCents: 1800, ReorderPoint: 20, Description: "Stoneware mug, 350 ml."}, 84, 46},
			{productInput{SKU: "BOTTLE-750", Name: "Insulated water bottle", Category: "kitchen", PriceCents: 3200, ReorderPoint: 15, Description: "Stainless steel, 750 ml."}, 38, 12},
			{productInput{SKU: "NOTE-A5", Name: "A5 dotted notebook", Category: "stationery", PriceCents: 1400, ReorderPoint: 25, Description: "Cloth-bound notebook, 160 pages."}, 120, 75},
			{productInput{SKU: "PEN-BRASS", Name: "Brass ballpoint pen", Category: "stationery", PriceCents: 2800, ReorderPoint: 10, Description: "Refillable brass pen."}, 6, 3},
			{productInput{SKU: "LAMP-DESK", Name: "Adjustable desk lamp", Category: "lighting", PriceCents: 8900, ReorderPoint: 8, Description: "Dimmable LED desk lamp."}, 17, 9},
			{productInput{SKU: "TOTE-CANVAS", Name: "Canvas tote bag", Category: "accessories", PriceCents: 2200, ReorderPoint: 20, Description: "Heavy cotton canvas tote."}, 12, 7},
		}
		pids := make([]string, len(products))
		for i, p := range products {
			res, err := insertProduct(ctx, t, workspaceID, p.in)
			if err != nil {
				return err
			}
			pids[i] = res.body.(Product).ID
			for j, qty := range []int64{p.east, p.west} {
				if _, err := adjust(ctx, t, workspaceID, adjustmentInput{ProductID: pids[i], WarehouseID: wids[j], Delta: qty, Reason: "Opening stock"}, actor); err != nil {
					return err
				}
			}
		}
		_, err = reserveOrder(ctx, t, workspaceID, orderInput{
			Reference: "SO-1001", Customer: "Northside Studio", WarehouseID: wids[0],
			Items: []orderItemInput{{ProductID: pids[0], Quantity: 4}, {ProductID: pids[2], Quantity: 10}},
		}, actor)
		if err != nil {
			return err
		}
		_, err = reserveOrder(ctx, t, workspaceID, orderInput{
			Reference: "SO-1002", Customer: "Harbor Books", WarehouseID: wids[1],
			Notes: "Leave at the front desk.",
			Items: []orderItemInput{{ProductID: pids[4], Quantity: 2}},
		}, actor)
		return err
	})
	if err != nil {
		return false, err
	}
	return created, nil
}
