package inventory

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Version is the application version.
const Version = "1.0.0"

//go:embed web
var webFiles embed.FS

type contextKey struct{}

type request struct {
	*http.Request
	w      http.ResponseWriter
	params map[string]string
	query  url.Values
	body   rawBody
	route  *route
}

func (r *request) id() string { return r.params["id"] }
func (r *request) actor() string {
	return callerFrom(r.Context()).actor
}

// workspace is the ID of the only workspace this request may read or change.
// Every inventory query must filter by it.
func (r *request) workspace() string {
	return callerFrom(r.Context()).workspaceID
}

// scoped starts a query that only matches rows in the caller's workspace.
func (r *request) scoped(alias string) *queryBuilder {
	q := &queryBuilder{}
	q.add(alias + ".workspace_id = " + q.arg(r.workspace()) + "::uuid")
	return q
}

type callerKey struct{}

// caller is the authenticated user or API key behind a request. The inventory
// handlers see only this, whichever way the request was authenticated.
type caller struct {
	workspaceID string
	actor       string   // Recorded in the ledger and on orders.
	scope       []string // Separates the idempotency keys of different callers.
}

func callerFrom(ctx context.Context) caller {
	c, _ := ctx.Value(callerKey{}).(caller)
	return c
}

type result struct {
	status      int
	body        any
	contentType string
}

type parameter struct {
	name        string
	description string
	schema      schema
}

// A route is served under /v1 for API keys and under /api for dashboard
// sessions. The path has neither prefix.
type route struct {
	method      string
	path        string
	summary     string
	tag         string
	operationID string
	permission  string
	input       schema
	query       []parameter
	response    any
	status      int
	idempotent  bool
	handle      func(*request) (result, error)
	segments    []string
}

// Server serves the dashboard and the inventory API.
type Server struct {
	db      *pgxpool.Pool
	log     *slog.Logger
	started time.Time
	routes  []*route
	openapi []byte

	crossOrigin *http.CrossOriginProtection
}

// New registers the HTTP routes and builds the OpenAPI document.
func New(db *pgxpool.Pool, log *slog.Logger) (*Server, error) {
	s := &Server{db: db, log: log, started: time.Now(), crossOrigin: http.NewCrossOriginProtection()}
	s.routes = append(s.catalogRoutes(), s.stockRoutes()...)
	s.routes = append(s.routes, s.orderRoutes()...)
	s.routes = append(s.routes, s.sampleDataRoute())
	for _, rt := range s.routes {
		rt.segments = strings.Split(rt.path, "/")
		if rt.permission != PermRead && rt.permission != PermWrite {
			return nil, fmt.Errorf("route %s has no permission", rt.path)
		}
	}
	doc, err := s.buildOpenAPI()
	if err != nil {
		return nil, err
	}
	s.openapi = doc
	return s, nil
}

type responseWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (w *responseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}
func (w *responseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}
func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

var requestIDPattern = regexp.MustCompile("^[A-Za-z0-9._-]{1,128}$")

func requestID(ctx context.Context) string {
	id, _ := ctx.Value(contextKey{}).(string)
	return id
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id := r.Header.Get("X-Request-ID")
	if !requestIDPattern.MatchString(id) {
		id = rand.Text()
	}
	ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), contextKey{}, id), 15*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	rw := &responseWriter{ResponseWriter: w}
	w.Header().Set("X-Request-ID", id)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	routeName := "unmatched"
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("panic recovered", "requestId", id, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			if rw.status == 0 {
				s.writeProblem(rw, r, errors.New("panic"))
			}
		}
		status := rw.status
		if status == 0 {
			status = http.StatusOK
		}
		level := slog.LevelInfo
		if status >= 500 {
			level = slog.LevelError
		}
		s.log.Log(context.WithoutCancel(ctx), level, "http request",
			"requestId", id, "method", r.Method, "route", routeName,
			"status", status, "bytes", rw.bytes,
			"durationMs", float64(time.Since(start).Microseconds())/1000)
	}()

	switch prefix, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/"); prefix {
	case "v1":
		routeName = s.inventory(rw, r, "/v1", s.authenticateKey)
	case "api":
		routeName = s.inventory(rw, r, "/api", func(r *http.Request, _ string) (caller, error) { return s.authenticateUser(r) })
	case "auth":
		routeName = s.authRoute(rw, r)
	default:
		routeName = s.public(rw, r)
	}
}

// inventory serves the inventory routes under prefix. The handlers are the same
// for API keys and dashboard sessions; only authenticate differs.
func (s *Server) inventory(w http.ResponseWriter, r *http.Request, prefix string, authenticate func(*http.Request, string) (caller, error)) string {
	w.Header().Set("Cache-Control", "no-store")
	name := "unmatched"
	rt, params, allowed := s.match(r.Method, strings.TrimPrefix(r.URL.Path, prefix))
	// Authenticate every API path before revealing which routes exist.
	perm := PermRead
	if rt != nil {
		name = rt.method + " " + prefix + rt.path
		perm = rt.permission
	} else if r.Method != http.MethodGet && r.Method != http.MethodHead {
		perm = PermWrite
	}
	c, err := authenticate(r, perm)
	if err != nil {
		s.writeProblem(w, r, err)
		return name
	}
	r = r.WithContext(context.WithValue(r.Context(), callerKey{}, c))
	if rt == nil {
		if len(allowed) > 0 {
			w.Header().Set("Allow", strings.Join(allowed, ", "))
			s.writeProblem(w, r, problem(http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed"))
		} else {
			s.writeProblem(w, r, notFound("Route"))
		}
		return name
	}
	res, _, err := s.dispatch(w, r, rt, params)
	if err != nil {
		s.writeProblem(w, r, err)
		return name
	}
	s.writeResult(w, r, res)
	return name
}

func (s *Server) match(method, path string) (*route, map[string]string, []string) {
	parts := strings.Split(path, "/")
	var allowed []string
	for _, rt := range s.routes {
		if len(rt.segments) != len(parts) {
			continue
		}
		params := map[string]string{}
		ok := true
		for i, seg := range rt.segments {
			if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
				if parts[i] == "" {
					ok = false
					break
				}
				params[seg[1:len(seg)-1]] = parts[i]
			} else if seg != parts[i] {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if rt.method == method {
			return rt, params, nil
		}
		allowed = append(allowed, rt.method)
	}
	return nil, nil, allowed
}

var idempotencyPattern = regexp.MustCompile("^[A-Za-z0-9._:-]{1,128}$")

func (s *Server) dispatch(w http.ResponseWriter, r *http.Request, rt *route, params map[string]string) (result, *request, error) {
	req := &request{Request: r, w: w, params: params, route: rt}
	for name, value := range params {
		if !compiled(uuidSchema()["pattern"].(string)).MatchString(value) {
			return result{}, req, invalid(name, "must be a UUID")
		}
		params[name] = strings.ToLower(value)
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return result{}, req, badRequest("The query string is malformed")
	}
	req.query = q
	known := map[string]schema{}
	for _, p := range rt.query {
		known[p.name] = p.schema
	}
	var fields []FieldError
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		sc, ok := known[k]
		if !ok {
			fields = append(fields, FieldError{Path: k, Message: "is not a recognized query parameter"})
			continue
		}
		if len(q[k]) != 1 {
			fields = append(fields, FieldError{Path: k, Message: "must be specified only once"})
			continue
		}
		v := q.Get(k)
		var value any = v
		switch sc["type"] {
		case "integer":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || strconv.FormatInt(n, 10) != v {
				fields = append(fields, FieldError{Path: k, Message: "must be an integer"})
				continue
			}
			value = json.Number(v)
		case "boolean":
			if v != "true" && v != "false" {
				fields = append(fields, FieldError{Path: k, Message: "must be true or false"})
				continue
			}
			value = v == "true"
		}
		validate(sc, value, k, &fields)
		if f, _ := sc["format"].(string); f == "uuid" {
			q.Set(k, strings.ToLower(v))
		}
	}
	if rt.input != nil {
		req.body, err = readBody(w, r)
		if err != nil {
			return result{}, req, err
		}
		var v any
		dec := json.NewDecoder(strings.NewReader(string(req.body.data)))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			return result{}, req, badRequest("The request body must be valid JSON")
		}
		validate(rt.input, v, "body", &fields)
	}
	if len(r.Header.Values("Idempotency-Key")) > 0 {
		if !rt.idempotent {
			fields = append(fields, FieldError{Path: "Idempotency-Key", Message: "is not supported for this operation"})
		} else if len(r.Header.Values("Idempotency-Key")) != 1 || !idempotencyPattern.MatchString(r.Header.Get("Idempotency-Key")) {
			fields = append(fields, FieldError{Path: "Idempotency-Key", Message: "must be 1 to 128 letters, digits, or . _ : -"})
		}
	}
	if len(fields) > 0 {
		return result{}, req, &Problem{Status: http.StatusUnprocessableEntity, Code: "validation_failed", Detail: "The request contains invalid data", Errors: fields}
	}
	res, err := rt.handle(req)
	return res, req, err
}

func normalizeTimes(v reflect.Value) {
	timeType := reflect.TypeFor[time.Time]()
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			normalizeTimes(v.Elem())
		}
	case reflect.Struct:
		if v.Type() == timeType {
			if v.CanSet() {
				t := v.Interface().(time.Time)
				v.Set(reflect.ValueOf(t.UTC()))
			}
			return
		}
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				normalizeTimes(v.Field(i))
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			normalizeTimes(v.Index(i))
		}
	}
}

func encodeJSON(v any) ([]byte, error) {
	if v != nil {
		cp := reflect.New(reflect.TypeOf(v)).Elem()
		cp.Set(reflect.ValueOf(v))
		normalizeTimes(cp)
		v = cp.Interface()
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func (s *Server) writeResult(w http.ResponseWriter, r *http.Request, res result) {
	if res.status == http.StatusNoContent {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	ct := res.contentType
	var data []byte
	switch b := res.body.(type) {
	case json.RawMessage:
		data = append([]byte(b), '\n')
	case []byte:
		data = b
	default:
		var err error
		data, err = encodeJSON(res.body)
		if err != nil {
			s.writeProblem(w, r, err)
			return
		}
	}
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(res.status)
	_, _ = w.Write(data)
}

func (s *Server) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	p := asProblem(err)
	if p.Status >= 500 {
		// Connection errors can contain host details. Log only the error class
		// and request ID, never the request body or authentication headers.
		s.log.Error("request failed", "requestId", requestID(r.Context()), "code", p.Code, "error", safeError(err))
	}
	if p.Status == http.StatusUnauthorized && strings.HasPrefix(r.URL.Path, "/v1") {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	fields := p.Errors
	if fields == nil {
		fields = []FieldError{}
	}
	body := ProblemBody{
		Type:      "https://unkey.com/problems/" + strings.ReplaceAll(p.Code, "_", "-"),
		Title:     http.StatusText(p.Status),
		Status:    p.Status,
		Code:      p.Code,
		Detail:    p.Detail,
		Instance:  r.URL.Path,
		RequestID: requestID(r.Context()),
		Errors:    fields,
	}
	b, _ := json.Marshal(body)
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	_, _ = w.Write(append(b, '\n'))
}

var scalarURL = "https://cdn.jsdelivr.net/npm/@scalar/api-reference@1.89.0/dist/browser/standalone.js"

func (s *Server) public(w http.ResponseWriter, r *http.Request) string {
	path := r.URL.Path
	if path == "/docs" {
		return s.publicMethod(w, r, "/docs", func() {
			w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src https://cdn.jsdelivr.net; style-src 'unsafe-inline'; img-src 'self' data: https:; font-src https://cdn.jsdelivr.net data:; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'")
			page := "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width, initial-scale=1\"><title>Stockroom API reference</title></head><body><div id=\"app\"></div><script src=\"" + scalarURL + "\"></script><script src=\"/assets/docs.js\"></script></body></html>"
			s.writeResult(w, r, result{status: 200, body: []byte(page), contentType: "text/html; charset=utf-8"})
		})
	}
	switch path {
	case "/healthz":
		return s.publicMethod(w, r, path, func() {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			h := Health{Status: "ok", Database: "up", UptimeSeconds: int64(time.Since(s.started).Seconds())}
			if err := s.db.Ping(ctx); err != nil {
				h.Database = "down"
				s.log.Warn("database health check failed", "requestId", requestID(r.Context()), "error", safeError(err))
			}
			w.Header().Set("Cache-Control", "no-store")
			s.writeResult(w, r, result{status: 200, body: h})
		})
	case "/openapi.json":
		return s.publicMethod(w, r, path, func() {
			s.writeResult(w, r, result{status: 200, body: s.openapi, contentType: "application/json"})
		})
	case "/":
		return s.publicMethod(w, r, path, func() { s.asset(w, r, "index.html") })
	case "/assets/app.js", "/assets/styles.css", "/assets/docs.js", "/assets/favicon.svg":
		return s.publicMethod(w, r, "/assets/*", func() { s.asset(w, r, strings.TrimPrefix(path, "/assets/")) })
	default:
		if path == "/demo" || strings.HasPrefix(path, "/demo/") {
			return s.demoRoute(w, r)
		}
		s.writeProblem(w, r, notFound("Route"))
		return "unmatched"
	}
}

func (s *Server) publicMethod(w http.ResponseWriter, r *http.Request, name string, fn func()) string {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.writeProblem(w, r, problem(http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed"))
		return name
	}
	fn()
	return name
}

func (s *Server) asset(w http.ResponseWriter, r *http.Request, name string) {
	b, err := fs.ReadFile(webFiles, "web/"+name)
	if err != nil {
		s.writeProblem(w, r, notFound("Asset"))
		return
	}
	types := map[string]string{
		"index.html":  "text/html; charset=utf-8",
		"app.js":      "text/javascript; charset=utf-8",
		"docs.js":     "text/javascript; charset=utf-8",
		"styles.css":  "text/css; charset=utf-8",
		"favicon.svg": "image/svg+xml",
	}
	w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("Cache-Control", "no-cache")
	s.writeResult(w, r, result{status: 200, body: b, contentType: types[name]})
}

type cursor struct {
	Resource string `json:"r"`
	Before   int64  `json:"b"`
}

func pagination(extra ...parameter) []parameter {
	return append([]parameter{
		{name: "limit", description: "Number of records to return.", schema: withDefault(integer(1, 100), 20)},
		{name: "cursor", description: "Value of nextCursor from the previous page.", schema: str(1, 512)},
	}, extra...)
}

func filter(name, description string, s schema) parameter {
	return parameter{name: name, description: description, schema: s}
}

func list[T any](r *request, db queryer, base, alias string, q *queryBuilder, seq func(T) int64) (result, error) {
	limit := 20
	if v := r.query.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return result{}, invalid("limit", "must be an integer")
		}
		limit = n
	}
	resource := r.route.path
	if raw := r.query.Get("cursor"); raw != "" {
		b, err := base64.RawURLEncoding.DecodeString(raw)
		var c cursor
		if err != nil || json.Unmarshal(b, &c) != nil || c.Resource != resource || c.Before < 1 {
			return result{}, badRequest("Invalid cursor")
		}
		q.add(alias + ".seq < " + q.arg(c.Before))
	}
	sql := base + q.sql() + " ORDER BY " + alias + ".seq DESC LIMIT " + q.arg(limit+1)
	rows, err := many[T](r.Context(), db, sql, q.args...)
	if err != nil {
		return result{}, err
	}
	page := Page[T]{Data: rows}
	if len(rows) > limit {
		page.Data = rows[:limit]
		page.HasMore = true
		b, _ := json.Marshal(cursor{Resource: resource, Before: seq(rows[limit-1])})
		c := base64.RawURLEncoding.EncodeToString(b)
		page.NextCursor = &c
	}
	return result{status: http.StatusOK, body: page}, nil
}

func ok(v any) result { return result{status: http.StatusOK, body: v} }

func tx[T any](ctx context.Context, s *Server, opts pgx.TxOptions, fn func(pgx.Tx) (T, error)) (T, error) {
	var out T
	err := pgx.BeginTxFunc(ctx, s.db, opts, func(t pgx.Tx) error {
		var err error
		out, err = fn(t)
		return err
	})
	return out, err
}
