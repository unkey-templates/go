package inventory

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const testPassword = "correct horse battery"

// browser sends requests the way the dashboard does: with a session cookie and
// a CSRF token, and without X-Unkey-Principal.
type browser struct {
	*fixture
	cookie  *http.Cookie
	session Session
}

func (b *browser) headers(extra map[string]string) map[string]string {
	h := map[string]string{"X-Unkey-Principal": "", "Sec-Fetch-Site": "same-origin"}
	if b.cookie != nil {
		h["Cookie"] = b.cookie.Name + "=" + b.cookie.Value
		h[csrfHeader] = b.session.CSRFToken
	}
	maps.Copy(h, extra)
	return h
}

func (b *browser) do(method, path string, body any, extra map[string]string, want int, out ...any) response {
	b.t.Helper()
	return b.callWith(method, path, body, b.headers(extra), want, out...)
}

func (b *browser) authenticate(path string, body any, extra map[string]string, want int) response {
	b.t.Helper()
	var session Session
	r := b.do("POST", path, body, extra, want, &session)
	b.cookie, b.session = responseCookie(b.t, r), session
	return r
}

func responseCookie(t *testing.T, r response) *http.Cookie {
	t.Helper()
	cookies := (&http.Response{Header: r.header}).Cookies()
	if len(cookies) != 1 {
		t.Fatalf("got %d cookies, want 1", len(cookies))
	}
	return cookies[0]
}

func (f *fixture) signUp(email string) *browser {
	f.t.Helper()
	b := &browser{fixture: f}
	b.authenticate("/auth/sign-up", signUpInput{Name: "Test User", Email: email, Password: testPassword}, nil, 201)
	return b
}

// signedOut checks that /auth/me reports no session, with a 200 response.
func (b *browser) signedOut() {
	b.t.Helper()
	r := b.do("GET", "/auth/me", nil, nil, 200)
	equal(b.t, strings.TrimSpace(string(r.body)), `{"authenticated":false,"user":null}`)
}

func (f *fixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.db.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func problemCode(t *testing.T, r response) string {
	t.Helper()
	var p ProblemBody
	if err := json.Unmarshal(r.body, &p); err != nil {
		t.Fatal(err)
	}
	return p.Code
}

func TestAccounts(t *testing.T) {
	t.Parallel()
	f := setup(t)
	b := &browser{fixture: f}
	r := b.authenticate("/auth/sign-up", signUpInput{Name: " Ada ", Email: "Ada@Example.com", Password: testPassword}, nil, 201)
	equal(t, b.session.User.Email, "ada@example.com")
	equal(t, b.session.User.Name, "Ada")
	equal(t, r.header.Get("Cache-Control"), "no-store")
	equal(t, b.cookie.Name, "stockroom_session")
	equal(t, b.cookie.HttpOnly, true)
	equal(t, b.cookie.SameSite, http.SameSiteLaxMode)
	equal(t, b.cookie.Path, "/")
	equal(t, b.cookie.Domain, "")
	equal(t, b.cookie.MaxAge, 7*24*60*60)
	equal(t, b.cookie.Secure, false)
	if strings.Contains(string(r.body), b.cookie.Value) || strings.Contains(string(r.body), "$2a$") {
		t.Error("the response contains the session token or password hash")
	}

	var hash string
	var tokenHash []byte
	err := f.db.QueryRow(context.Background(), "SELECT u.password_hash, s.token_hash FROM users u JOIN sessions s ON s.user_id = u.id").Scan(&hash, &tokenHash)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{hash, unknownUserHash} {
		cost, err := bcrypt.Cost([]byte(h))
		if err != nil {
			t.Fatal(err)
		}
		equal(t, cost, bcryptCost)
	}
	if !bytes.Equal(tokenHash, hashToken(b.cookie.Value)) {
		t.Error("the stored value is not the SHA-256 of the session token")
	}

	// The session and its CSRF token survive a reload.
	var me Session
	b.do("GET", "/auth/me", nil, nil, 200, &me)
	equal(t, me.Authenticated, true)
	equal(t, me.User, b.session.User)
	equal(t, me.Workspace, b.session.Workspace)
	equal(t, me.Workspace.Name, "Ada's workspace")
	equal(t, me.CSRFToken, b.session.CSRFToken)

	visitor := &browser{fixture: f}
	visitor.signedOut()
	r = visitor.do("POST", "/auth/sign-up", signUpInput{Name: "Other", Email: "ADA@example.COM", Password: testPassword}, nil, 409)
	equal(t, problemCode(t, r), "email_taken")

	wrong := visitor.do("POST", "/auth/sign-in", signInInput{Email: "ada@example.com", Password: "wrong password"}, nil, 401)
	unknown := visitor.do("POST", "/auth/sign-in", signInInput{Email: "nobody@example.com", Password: testPassword}, nil, 401)
	equal(t, problemCode(t, wrong), "invalid_credentials")
	equal(t, problemCode(t, unknown), "invalid_credentials")
	equal(t, wrong.header.Get("Set-Cookie"), "")

	// Signing in again replaces the browser's previous session.
	old := *b
	b.authenticate("/auth/sign-in", signInInput{Email: "ADA@example.com", Password: testPassword}, nil, 200)
	old.signedOut()
	equal(t, f.count("SELECT count(*) FROM sessions"), 1)

	b.do("POST", "/auth/sign-out", nil, map[string]string{csrfHeader: ""}, 403)
	r = b.do("POST", "/auth/sign-out", nil, nil, 204)
	cleared := responseCookie(t, r)
	equal(t, cleared.Name, "stockroom_session")
	equal(t, cleared.Value, "")
	equal(t, cleared.MaxAge, -1)
	equal(t, f.count("SELECT count(*) FROM sessions"), 0)
	b.signedOut()
	b.do("GET", "/api/warehouses", nil, nil, 401)
	b.do("POST", "/auth/sign-out", nil, nil, 401)

	if logs := f.logs.String(); strings.Contains(strings.ToLower(logs), "ada@") || strings.Contains(logs, b.cookie.Value) {
		t.Error("logs contain account data")
	}
}

func TestAccountValidation(t *testing.T) {
	t.Parallel()
	f := setup(t)
	b := &browser{fixture: f}
	for name, in := range map[string]any{
		"short password": signUpInput{Name: "A", Email: "a@example.com", Password: "seven77"},
		"long password":  signUpInput{Name: "A", Email: "a@example.com", Password: strings.Repeat("a", 73)},
		"password bytes": signUpInput{Name: "A", Email: "a@example.com", Password: strings.Repeat("é", 37)},
		"blank name":     signUpInput{Name: "  ", Email: "a@example.com", Password: testPassword},
		"no domain":      signUpInput{Name: "A", Email: "a@example", Password: testPassword},
		"spaces":         signUpInput{Name: "A", Email: "a b@example.com", Password: testPassword},
		"unknown field":  map[string]any{"name": "A", "email": "a@example.com", "password": testPassword, "admin": true},
		"missing fields": map[string]any{},
		"not an object":  "[]",
	} {
		t.Run(name, func(t *testing.T) {
			sub := *f
			sub.t = t
			(&browser{fixture: &sub}).do("POST", "/auth/sign-up", in, nil, 422)
		})
	}
	equal(t, f.count("SELECT count(*) FROM users"), 0)
	b.do("POST", "/auth/sign-in", "a=b", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, 415)
	b.do("GET", "/auth/sign-in", nil, nil, 405)
	b.do("POST", "/auth/me", nil, nil, 405)
	b.do("GET", "/auth/nope", nil, nil, 404)
}

func TestSecureCookie(t *testing.T) {
	t.Parallel()
	f := setup(t)
	https := map[string]string{"X-Forwarded-Proto": "https"}
	b := &browser{fixture: f}
	b.authenticate("/auth/sign-up", signUpInput{Name: "A", Email: "a@example.com", Password: testPassword}, https, 201)
	equal(t, b.cookie.Name, "__Host-stockroom_session")
	equal(t, b.cookie.Secure, true)
	equal(t, b.cookie.HttpOnly, true)
	equal(t, b.cookie.Path, "/")
	b.do("GET", "/api/warehouses", nil, https, 200)

	// A cookie without the prefix could come from another subdomain.
	b.do("GET", "/api/warehouses", nil, map[string]string{"X-Forwarded-Proto": "https", "Cookie": "stockroom_session=" + b.cookie.Value}, 401)

	r := b.do("POST", "/auth/sign-out", nil, https, 204)
	equal(t, responseCookie(t, r).Secure, true)
}

func TestSessionExpiry(t *testing.T) {
	t.Parallel()
	f := setup(t)
	b := f.signUp("a@example.com")
	if d := time.Until(b.session.ExpiresAt); d < sessionTTL-time.Minute || d > sessionTTL {
		t.Errorf("session expires in %s", d)
	}
	if _, err := f.db.Exec(context.Background(), "UPDATE sessions SET expires_at = now() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	b.signedOut()
	b.do("GET", "/api/warehouses", nil, nil, 401)

	// The next sign-in removes expired sessions.
	f.signUp("b@example.com")
	equal(t, f.count("SELECT count(*) FROM sessions"), 1)
	if _, err := f.db.Exec(context.Background(), "DELETE FROM users"); err != nil {
		t.Fatal(err)
	}
	equal(t, f.count("SELECT count(*) FROM sessions"), 0)
}

func TestCSRF(t *testing.T) {
	t.Parallel()
	f := setup(t)
	b := f.signUp("a@example.com")
	other := f.signUp("b@example.com")
	in := map[string]any{"code": "MAIN", "name": "Main"}
	for name, h := range map[string]map[string]string{
		"missing token":     {csrfHeader: ""},
		"wrong token":       {csrfHeader: "wrong"},
		"another user":      {csrfHeader: other.session.CSRFToken},
		"cross-site":        {"Sec-Fetch-Site": "cross-site"},
		"sibling subdomain": {"Sec-Fetch-Site": "same-site"},
		"foreign origin":    {"Sec-Fetch-Site": "", "Origin": "https://evil.example"},
		"null origin":       {"Sec-Fetch-Site": "", "Origin": "null"},
	} {
		t.Run(name, func(t *testing.T) {
			sub := *f
			sub.t = t
			sb := &browser{fixture: &sub, cookie: b.cookie, session: b.session}
			for _, c := range []struct{ method, path string }{
				{"POST", "/api/warehouses"},
				{"PATCH", "/api/warehouses/" + demoID('a', 1)},
				{"DELETE", "/api/warehouses/" + demoID('a', 1)},
				{"POST", "/auth/sign-out"},
			} {
				r := sb.do(c.method, c.path, in, h, 403)
				equal(t, problemCode(t, r), "csrf_failed")
			}
		})
	}
	equal(t, f.count("SELECT count(*) FROM warehouses"), 0)

	// Signing in has no session token yet, so the origin check protects it.
	for _, path := range []string{"/auth/sign-in", "/auth/sign-up"} {
		(&browser{fixture: f}).do("POST", path, signUpInput{Name: "C", Email: "c@example.com", Password: testPassword},
			map[string]string{"Sec-Fetch-Site": "cross-site"}, 403)
	}
	equal(t, f.count("SELECT count(*) FROM users"), 2)

	b.do("POST", "/api/warehouses", in, nil, 201)
	b.do("POST", "/api/warehouses", map[string]any{"code": "WEST", "name": "West"},
		map[string]string{"Sec-Fetch-Site": "", "Origin": "http://example.com"}, 201)
}

func TestDashboardAPI(t *testing.T) {
	t.Parallel()
	f := setup(t)
	b := f.signUp("ada@example.com")
	visitor := &browser{fixture: f}
	f.workspace = b.session.Workspace.ID
	forged := f.principal("tester", PermRead, PermWrite)

	// Every inventory route exists under both prefixes, and each prefix accepts
	// only its own credential.
	for _, rt := range f.server.routes {
		path := strings.ReplaceAll(rt.path, "{id}", demoID('a', 1))
		for _, h := range []map[string]string{
			nil,
			{"X-Unkey-Principal": forged},
			{"Authorization": "Bearer unkey_123"},
			{"Cookie": "stockroom_session=invalid"},
		} {
			r := visitor.do(rt.method, "/api"+path, nil, h, 401)
			equal(t, r.header.Get("Cache-Control"), "no-store")
			equal(t, r.header.Get("WWW-Authenticate"), "")
		}
		r := b.do(rt.method, "/v1"+path, nil, nil, 401)
		equal(t, r.header.Get("WWW-Authenticate"), "Bearer")
	}
	visitor.do("GET", "/api/nope", nil, nil, 401)
	visitor.do("GET", "/api", nil, nil, 401)
	b.do("GET", "/api/nope", nil, nil, 404)
	b.do("PUT", "/api/warehouses", nil, nil, 405)

	// Both prefixes use the same data and record who made each change. A forged
	// principal never replaces the signed-in user.
	var w Warehouse
	b.do("POST", "/api/warehouses", map[string]any{"code": "MAIN", "name": "Main"}, nil, 201, &w)
	p := f.product("SHARED")
	f.adjust(p, w, 2)
	var c StockChange
	b.do("POST", "/api/stock/adjustments", adjustmentInput{ProductID: p.ID, WarehouseID: w.ID, Delta: 3, Reason: "Delivery"},
		map[string]string{"X-Unkey-Principal": forged}, 201, &c)
	equal(t, c.Movement.Actor, "ada@example.com")
	equal(t, c.Stock.OnHand, int64(5))
	var ledger Page[Movement]
	b.do("GET", "/api/movements", nil, nil, 200, &ledger)
	equal(t, len(ledger.Data), 2)
	equal(t, ledger.Data[1].Actor, "tester")

	key := map[string]string{"Idempotency-Key": "delivery-1"}
	in := adjustmentInput{ProductID: p.ID, WarehouseID: w.ID, Delta: 1, Reason: "Delivery"}
	b.do("POST", "/api/stock/adjustments", in, key, 201)
	r := b.do("POST", "/api/stock/adjustments", in, key, 201)
	equal(t, r.header.Get("Idempotency-Replayed"), "true")
	r = f.callWith("POST", "/v1/stock/adjustments", in, key, 201)
	equal(t, r.header.Get("Idempotency-Replayed"), "")
	equal(t, f.stock(p, w).OnHand, int64(7))
}

func TestDashboardSendsNoAPICredentials(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"app.js", "index.html"} {
		b, err := webFiles.ReadFile("web/" + name)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"X-Unkey", "Authorization", "Bearer", `"/v1`, "localStorage"} {
			if bytes.Contains(b, []byte(forbidden)) {
				t.Errorf("%s contains %q", name, forbidden)
			}
		}
	}
	s, err := New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{`"/api/`, `"/auth/`} {
		if bytes.Contains(s.OpenAPI(), []byte(private)) {
			t.Errorf("OpenAPI documents %s", private)
		}
	}
}
