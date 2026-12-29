package inventory

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"
)

// Dashboard accounts use email, password, and a session cookie. This file never
// reads X-Unkey-Principal, and auth.go never reads cookies, so neither
// credential works on the other's routes.

const (
	sessionCookie = "stockroom_session"
	sessionTTL    = 7 * 24 * time.Hour
	csrfHeader    = "X-CSRF-Token"
	bcryptCost    = 12
	// bcrypt only reads the first 72 bytes of a password.
	maxPasswordBytes = 72
)

// User is a dashboard account.
type User struct {
	ID    string `json:"id" db:"id"`
	Email string `json:"email" db:"email"`
	Name  string `json:"name" db:"name"`
}

// Workspace holds one account's inventory.
type Workspace struct {
	ID   string `json:"id" db:"id"`
	Name string `json:"name" db:"name"`
}

// Session is returned to the dashboard. Session.CSRFToken must be sent in the
// X-CSRF-Token header on requests that change data.
type Session struct {
	Authenticated bool      `json:"authenticated"`
	User          User      `json:"user"`
	Workspace     Workspace `json:"workspace"`
	CSRFToken     string    `json:"csrfToken"`
	ExpiresAt     time.Time `json:"expiresAt"`
}

// signedOut is the /auth/me response without a valid session.
type signedOut struct {
	Authenticated bool  `json:"authenticated"`
	User          *User `json:"user"`
}

type signUpInput struct {
	Name     string `json:"name"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

type signInInput struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func signUpSchema() schema {
	return object([]string{"name", "email", "password"}, map[string]schema{
		"name": text(1, 120),
		// The ASCII address syntax that browsers accept, plus a required dot in the domain.
		"email":    pattern(3, 254, "^[A-Za-z0-9.!#$%&'*+/=?^_\x60{|}~-]+@[A-Za-z0-9-]+(\\.[A-Za-z0-9-]+)+$"),
		"password": str(8, maxPasswordBytes),
	})
}

func signInSchema() schema {
	return object([]string{"email", "password"}, map[string]schema{
		"email": str(1, 1000), "password": str(1, 1000),
	})
}

// authRoute serves the account endpoints under /auth/.
func (s *Server) authRoute(w http.ResponseWriter, r *http.Request) string {
	w.Header().Set("Cache-Control", "no-store")
	path := r.URL.Path
	var method string
	var handle func(http.ResponseWriter, *http.Request) (result, error)
	switch path {
	case "/auth/sign-up":
		method, handle = http.MethodPost, s.signUp
	case "/auth/sign-in":
		method, handle = http.MethodPost, s.signIn
	case "/auth/sign-out":
		method, handle = http.MethodPost, s.signOut
	case "/auth/me":
		method, handle = http.MethodGet, s.me
	default:
		s.writeProblem(w, r, notFound("Route"))
		return "unmatched"
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		s.writeProblem(w, r, problem(http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed"))
		return path
	}
	res, err := handle(w, r)
	if err != nil {
		s.writeProblem(w, r, err)
		return path
	}
	s.writeResult(w, r, res)
	return path
}

func (s *Server) signUp(w http.ResponseWriter, r *http.Request) (result, error) {
	if err := s.checkOrigin(r); err != nil {
		return result{}, err
	}
	var in signUpInput
	if err := readInput(w, r, signUpSchema(), &in); err != nil {
		return result{}, err
	}
	if len(in.Password) > maxPasswordBytes {
		return result{}, invalid("password", "must be at most 72 bytes")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(in.Password), bcryptCost)
	if err != nil {
		return result{}, err
	}
	session, err := tx(r.Context(), s, pgx.TxOptions{}, func(t pgx.Tx) (issuedSession, error) {
		user, err := one[User](r.Context(), t, `INSERT INTO users (email, name, password_hash) VALUES ($1, $2, $3)
			RETURNING id::text AS id, email, name`, strings.ToLower(in.Email), strings.TrimSpace(in.Name), string(hash))
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return issuedSession{}, problem(http.StatusConflict, "email_taken", "An account with this email already exists")
			}
			return issuedSession{}, err
		}
		return createSession(r, t, user)
	})
	if err != nil {
		return result{}, err
	}
	setSessionCookie(w, r, session.token)
	return result{status: http.StatusCreated, body: session.Session}, nil
}

func (s *Server) signIn(w http.ResponseWriter, r *http.Request) (result, error) {
	if err := s.checkOrigin(r); err != nil {
		return result{}, err
	}
	var in signInInput
	if err := readInput(w, r, signInSchema(), &in); err != nil {
		return result{}, err
	}
	account, err := one[struct {
		User
		PasswordHash string `db:"password_hash"`
	}](r.Context(), s.db, "SELECT id::text AS id, email, name, password_hash FROM users WHERE lower(email) = lower($1)", in.Email)
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return result{}, err
	}
	hash := account.PasswordHash
	if !found {
		// Compare anyway, so response time doesn't reveal whether the account exists.
		hash = unknownUserHash
	}
	matches := bcrypt.CompareHashAndPassword([]byte(hash), []byte(in.Password)) == nil
	if !found || !matches || len(in.Password) > maxPasswordBytes {
		return result{}, problem(http.StatusUnauthorized, "invalid_credentials", "The email or password is incorrect")
	}
	session, err := tx(r.Context(), s, pgx.TxOptions{}, func(t pgx.Tx) (issuedSession, error) {
		return createSession(r, t, account.User)
	})
	if err != nil {
		return result{}, err
	}
	setSessionCookie(w, r, session.token)
	return ok(session.Session), nil
}

func (s *Server) signOut(w http.ResponseWriter, r *http.Request) (result, error) {
	session, err := s.authenticateSession(r)
	if err != nil {
		return result{}, err
	}
	if err := s.checkCSRF(r, session); err != nil {
		return result{}, err
	}
	if _, err := s.db.Exec(r.Context(), "DELETE FROM sessions WHERE token_hash = $1", presentedTokenHash(r)); err != nil {
		return result{}, err
	}
	clearSessionCookie(w, r)
	return result{status: http.StatusNoContent}, nil
}

// me returns 200 to signed-out visitors too, because browsers log a 401 as an
// error on every visit to the public demo.
func (s *Server) me(_ http.ResponseWriter, r *http.Request) (result, error) {
	session, err := s.authenticateSession(r)
	var p *Problem
	if errors.As(err, &p) && p.Status == http.StatusUnauthorized {
		return ok(signedOut{}), nil
	}
	return ok(session), err
}

// unknownUserHash is a bcryptCost hash of a random value that was discarded.
const unknownUserHash = "$2a$12$sODl/poUNWHtgXiPUnY3V.fhW/bPO/Y/z1WnA9OMnhgtWDxASZwJC"

type issuedSession struct {
	Session
	token string
}

// ensureWorkspace returns the user's workspace and creates it on first use.
func ensureWorkspace(ctx context.Context, t pgx.Tx, user User) (Workspace, error) {
	if _, err := t.Exec(ctx, "INSERT INTO workspaces (name, owner_id) VALUES ($1, $2::uuid) ON CONFLICT (owner_id) DO NOTHING",
		user.Name+"'s workspace", user.ID); err != nil {
		return Workspace{}, err
	}
	return one[Workspace](ctx, t, "SELECT id::text AS id, name FROM workspaces WHERE owner_id = $1::uuid", user.ID)
}

// createSession stores a new session and replaces the one the browser already
// had, if any. It also removes expired sessions, so the table needs no cleanup job.
func createSession(r *http.Request, t pgx.Tx, user User) (issuedSession, error) {
	workspace, err := ensureWorkspace(r.Context(), t, user)
	if err != nil {
		return issuedSession{}, err
	}
	token, csrf := randomToken(), randomToken()
	expires := time.Now().Add(sessionTTL).UTC().Truncate(time.Second)
	if _, err := t.Exec(r.Context(), "DELETE FROM sessions WHERE expires_at <= now() OR token_hash = $1", presentedTokenHash(r)); err != nil {
		return issuedSession{}, err
	}
	if _, err := t.Exec(r.Context(), "INSERT INTO sessions (user_id, token_hash, csrf_token, expires_at) VALUES ($1::uuid, $2, $3, $4)",
		user.ID, hashToken(token), csrf, expires); err != nil {
		return issuedSession{}, err
	}
	return issuedSession{Session: Session{Authenticated: true, User: user, Workspace: workspace, CSRFToken: csrf, ExpiresAt: expires}, token: token}, nil
}

func (s *Server) authenticateSession(r *http.Request) (Session, error) {
	if _, err := r.Cookie(cookieName(r)); err != nil {
		return Session{}, unauthorized("Sign in to continue")
	}
	session := Session{Authenticated: true}
	err := s.db.QueryRow(r.Context(), `SELECT u.id::text, u.email, u.name, w.id::text, w.name, s.csrf_token, s.expires_at
		FROM sessions s JOIN users u ON u.id = s.user_id JOIN workspaces w ON w.owner_id = u.id
		WHERE s.token_hash = $1 AND s.expires_at > now()`, presentedTokenHash(r)).
		Scan(&session.User.ID, &session.User.Email, &session.User.Name, &session.Workspace.ID, &session.Workspace.Name, &session.CSRFToken, &session.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, unauthorized("Your session has expired. Sign in again")
	}
	return session, err
}

// checkCSRF rejects a state-changing request unless it comes from this origin
// and carries the session's token.
func (s *Server) checkCSRF(r *http.Request, session Session) error {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return nil
	}
	if err := s.checkOrigin(r); err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(csrfHeader)), []byte(session.CSRFToken)) != 1 {
		return problem(http.StatusForbidden, "csrf_failed", csrfHeader+" is missing or invalid. Reload the page and try again")
	}
	return nil
}

// checkOrigin compares Sec-Fetch-Site, or Origin and Host in older browsers.
func (s *Server) checkOrigin(r *http.Request) error {
	if err := s.crossOrigin.Check(r); err != nil {
		return &Problem{Status: http.StatusForbidden, Code: "csrf_failed", Detail: "Cross-origin requests are not allowed", Cause: err}
	}
	return nil
}

// authenticateUser returns the caller for a dashboard request under /api/. The
// workspace comes from the session, never from the request.
func (s *Server) authenticateUser(r *http.Request) (caller, error) {
	session, err := s.authenticateSession(r)
	if err != nil {
		return caller{}, err
	}
	if err := s.checkCSRF(r, session); err != nil {
		return caller{}, err
	}
	return caller{workspaceID: session.Workspace.ID, actor: session.User.Email, scope: []string{"user", session.User.ID}}, nil
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error.
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func presentedTokenHash(r *http.Request) []byte {
	c, err := r.Cookie(cookieName(r))
	if err != nil {
		return nil
	}
	return hashToken(c.Value)
}

// isHTTPS reports whether the browser used HTTPS. Unkey terminates TLS at the
// gateway, which sets X-Forwarded-Proto.
func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// cookieName adds the __Host- prefix on HTTPS. Browsers then refuse a cookie of
// that name set by another subdomain.
func cookieName(r *http.Request) string {
	if isHTTPS(r) {
		return "__Host-" + sessionCookie
	}
	return sessionCookie
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	writeSessionCookie(w, r, token, int(sessionTTL.Seconds()))
}

func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	writeSessionCookie(w, r, "", -1)
}

func writeSessionCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- Secure is set on HTTPS; local development uses HTTP.
		Name: cookieName(r), Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: isHTTPS(r), SameSite: http.SameSiteLaxMode,
	})
}

func readInput(w http.ResponseWriter, r *http.Request, sc schema, dst any) error {
	body, err := readBody(w, r)
	if err != nil {
		return err
	}
	var fields []FieldError
	validate(sc, body.fields, "body", &fields)
	if len(fields) > 0 {
		return &Problem{Status: http.StatusUnprocessableEntity, Code: "validation_failed", Detail: "The request contains invalid data", Errors: fields}
	}
	return decode(body, dst)
}
