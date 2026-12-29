package inventory

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// FieldError describes one invalid request field.
type FieldError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// Problem is a typed error returned to API clients.
type Problem struct {
	Status int
	Code   string
	Detail string
	Errors []FieldError
	Cause  error
}

func (p *Problem) Error() string {
	if p.Cause != nil {
		return p.Code + ": " + p.Detail + ": " + p.Cause.Error()
	}
	return p.Code + ": " + p.Detail
}

func (p *Problem) Unwrap() error { return p.Cause }

// ProblemBody is an RFC 9457 error response.
type ProblemBody struct {
	Type      string       `json:"type"`
	Title     string       `json:"title"`
	Status    int          `json:"status"`
	Code      string       `json:"code"`
	Detail    string       `json:"detail"`
	Instance  string       `json:"instance"`
	RequestID string       `json:"requestId"`
	Errors    []FieldError `json:"errors"`
}

func problem(status int, code, detail string) *Problem {
	return &Problem{Status: status, Code: code, Detail: detail}
}
func badRequest(detail string) *Problem { return problem(http.StatusBadRequest, "bad_request", detail) }
func notFound(what string) *Problem {
	return problem(http.StatusNotFound, "not_found", what+" not found")
}
func conflict(detail string) *Problem { return problem(http.StatusConflict, "conflict", detail) }
func unauthorized(detail string) *Problem {
	return problem(http.StatusUnauthorized, "unauthorized", detail)
}
func insufficientStock(detail string) *Problem {
	return problem(http.StatusConflict, "insufficient_stock", detail)
}
func invalid(path, message string) *Problem {
	p := problem(http.StatusUnprocessableEntity, "validation_failed", "The request contains invalid data")
	p.Errors = []FieldError{{Path: path, Message: message}}
	return p
}

func asProblem(err error) *Problem {
	var p *Problem
	if errors.As(err, &p) {
		return p
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		var out *Problem
		switch pgErr.Code {
		case "23505":
			out = problem(http.StatusConflict, "already_exists", "A record with the same unique value already exists")
		case "23503", "23001":
			out = problem(http.StatusConflict, "referenced_record", "The record is referenced by other records or refers to a missing record")
		case "23514", "23502":
			out = invalid("body", "The data violates a database constraint")
		case "40001", "40P01", "55P03":
			out = problem(http.StatusConflict, "concurrent_update", "Another request changed this data. Retry the request")
		default:
			if strings.HasPrefix(pgErr.Code, "08") || pgErr.Code == "57P01" || pgErr.Code == "57P03" || pgErr.Code == "53300" || pgErr.Code == "42P01" || pgErr.Code == "42703" {
				out = problem(http.StatusServiceUnavailable, "database_unavailable", "The database is unavailable or has not been migrated")
			}
		}
		if out != nil {
			out.Cause = err
			return out
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return &Problem{Status: http.StatusNotFound, Code: "not_found", Detail: "Record not found", Cause: err}
	}
	var connectErr *pgconn.ConnectError
	var netErr net.Error
	if errors.As(err, &connectErr) || errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) {
		return &Problem{Status: http.StatusServiceUnavailable, Code: "database_unavailable", Detail: "The database is unavailable or the request timed out", Cause: err}
	}
	return &Problem{Status: http.StatusInternalServerError, Code: "internal_error", Detail: "An unexpected error occurred", Cause: err}
}
