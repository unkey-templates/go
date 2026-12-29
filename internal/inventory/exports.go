package inventory

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
)

// OpenAPI returns the OpenAPI document generated from the registered routes.
func (s *Server) OpenAPI() []byte { return append([]byte(nil), s.openapi...) }

// SafeError summarizes an error without exposing connection strings.
func SafeError(err error) string { return safeError(err) }

func safeError(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return fmt.Sprintf("postgres %s: %s", pg.Code, pg.Message)
	}
	var connect *pgconn.ConnectError
	if errors.As(err, &connect) {
		return "could not connect to Postgres"
	}
	if errors.Is(err, context.Canceled) {
		return "request cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline exceeded"
	}
	return err.Error()
}
