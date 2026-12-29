// Command smoke starts the built binary against the configured database and
// checks the public pages, API authentication, dashboard accounts, and an
// inventory write.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "smoke test failed:", err)
		os.Exit(1)
	}
}

type client struct {
	base string
	http *http.Client
	csrf string
}

func (c client) request(method, path, principal string, body any, want int) ([]byte, error) {
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, c.base+path, in)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if principal != "" {
		req.Header.Set("X-Unkey-Principal", principal)
	}
	if c.csrf != "" {
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(res.Body)
	closeErr := res.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return nil, err
	}
	if res.StatusCode != want {
		return nil, fmt.Errorf("%s %s: got %d, want %d: %s", method, path, res.StatusCode, want, data)
	}
	return data, nil
}

func (c client) check(method, path, principal string, body any, want int, contains string) error {
	data, err := c.request(method, path, principal, body, want)
	if err != nil {
		return err
	}
	if !bytes.Contains(data, []byte(contains)) {
		return fmt.Errorf("%s %s: response does not contain %q", method, path, contains)
	}
	fmt.Printf("ok %s %s %d\n", method, path, want)
	return nil
}

func run() (err error) {
	binary := "bin/stockroom"
	if len(os.Args) > 1 {
		binary = os.Args[1]
	}
	if os.Getenv("DATABASE_URL") == "" {
		return errors.New("set DATABASE_URL to a migrated test database")
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		return err
	}
	cmd := exec.CommandContext(context.Background(), binary) // #nosec G204 G702 -- the developer or CI chooses the binary under test.
	cmd.Env = append(os.Environ(), "PORT="+strconv.Itoa(port), "LOG_LEVEL=warn")
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	stopped := false
	defer func() {
		if !stopped {
			_ = cmd.Process.Kill()
			<-done //nolint:errcheck // The process was killed during cleanup.
		}
	}()

	c := client{base: "http://127.0.0.1:" + strconv.Itoa(port), http: &http.Client{Timeout: 5 * time.Second}}
	defer c.http.CloseIdleConnections()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := c.request("GET", "/healthz", "", nil, 200); err == nil {
			break
		}
		select {
		case e := <-done:
			stopped = true
			return errors.Join(errors.New("server exited during startup"), e)
		default:
		}
		if time.Now().After(deadline) {
			return errors.New("server did not become ready")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// A verified key that isn't linked to a workspace.
	unlinked := principal("")
	checks := []struct {
		path, auth, contains string
		status               int
	}{
		{"/", "", "<title>Stockroom</title>", 200},
		{"/healthz", "", `"database":"up"`, 200},
		{"/openapi.json", "", `"3.1.0"`, 200},
		{"/docs", "", "Stockroom API reference", 200},
		{"/assets/app.js", "", "use strict", 200},
		{"/v1/products", "", "unauthorized", 401},
		{"/api/warehouses", "", "unauthorized", 401},
		{"/api/warehouses", unlinked, "unauthorized", 401},
		{"/v1/warehouses", unlinked, "workspace_forbidden", 403},
		{"/auth/me", "", `"authenticated":false`, 200},
		{"/", "", "demo-banner", 200},
		{"/demo/summary", "", `"products":6`, 200},
		{"/demo/products", "", "MUG-CERAMIC", 200},
		{"/demo/orders", "", "SO-1001", 200},
	}
	for _, ch := range checks {
		if err := c.check("GET", ch.path, ch.auth, nil, ch.status, ch.contains); err != nil {
			return err
		}
	}

	if err := c.checkAccount(); err != nil {
		return err
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		return err
	}
	select {
	case e := <-done:
		stopped = true
		if e != nil {
			return fmt.Errorf("shutdown: %w", e)
		}
	case <-time.After(20 * time.Second):
		return errors.New("server did not shut down")
	}
	fmt.Println("ok graceful shutdown")
	return nil
}

// checkAccount signs up, signs out, signs in, and uses the new workspace through
// the dashboard API and the programmatic API.
func (c client) checkAccount() error {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	c.http = &http.Client{Timeout: 10 * time.Second, Jar: jar}
	defer c.http.CloseIdleConnections()
	email := "smoke-" + strings.ToLower(rand.Text()) + "@example.com"
	password := rand.Text()
	var workspace string
	authenticate := func(path string, body map[string]string, want int) error {
		data, err := c.request("POST", path, "", body, want)
		if err != nil {
			return err
		}
		var session struct {
			CSRFToken string `json:"csrfToken"`
			Workspace struct {
				ID string `json:"id"`
			} `json:"workspace"`
		}
		if err := json.Unmarshal(data, &session); err != nil {
			return err
		}
		if session.CSRFToken == "" || session.Workspace.ID == "" {
			return fmt.Errorf("POST %s: no CSRF token or workspace", path)
		}
		c.csrf, workspace = session.CSRFToken, session.Workspace.ID
		fmt.Printf("ok POST %s %d\n", path, want)
		return nil
	}
	if err := authenticate("/auth/sign-up", map[string]string{"name": "Smoke test", "email": email, "password": password}, 201); err != nil {
		return err
	}
	if err := c.check("POST", "/auth/sign-out", "", nil, 204, ""); err != nil {
		return err
	}
	if err := c.check("GET", "/api/warehouses", "", nil, 401, "unauthorized"); err != nil {
		return err
	}
	c.csrf = ""
	if err := authenticate("/auth/sign-in", map[string]string{"email": email, "password": password}, 200); err != nil {
		return err
	}
	if err := c.check("GET", "/auth/me", "", nil, 200, email); err != nil {
		return err
	}
	if err := c.check("GET", "/api/warehouses", "", nil, 200, `"data":[]`); err != nil {
		return err
	}
	// A session does not open the programmatic API.
	if err := c.check("GET", "/v1/warehouses", "", nil, 401, "unauthorized"); err != nil {
		return err
	}
	warehouse := map[string]string{"code": "SMOKE-" + rand.Text()[:20], "name": "Smoke test warehouse"}
	token := c.csrf
	c.csrf = ""
	if err := c.check("POST", "/api/warehouses", "", warehouse, 403, "csrf_failed"); err != nil {
		return err
	}
	c.csrf = token
	data, err := c.request("POST", "/api/warehouses", "", warehouse, 201)
	if err != nil {
		return err
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &created); err != nil {
		return err
	}
	if err := c.check("DELETE", "/api/warehouses/"+created.ID, "", nil, 204, ""); err != nil {
		return err
	}
	if err := c.check("POST", "/api/sample-data", "", nil, 200, `"created":true`); err != nil {
		return err
	}
	if err := c.checkKey(principal(workspace)); err != nil {
		return err
	}
	return c.check("POST", "/auth/sign-out", "", nil, 204, "")
}

// checkKey uses /v1 as an API key linked to the workspace.
func (c client) checkKey(auth string) error {
	if err := c.check("GET", "/v1/products", auth, nil, 200, "MUG-CERAMIC"); err != nil {
		return err
	}
	if err := c.check("GET", "/v1/summary", auth, nil, 200, `"products":6`); err != nil {
		return err
	}
	data, err := c.request("POST", "/v1/products", auth, map[string]any{"sku": "SMOKE", "name": "Smoke test product", "priceCents": 100}, 201)
	if err != nil {
		return err
	}
	var product struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &product); err != nil {
		return err
	}
	return c.check("DELETE", "/v1/products/"+product.ID, auth, nil, 204, "")
}

// principal is the header that the Unkey gateway sets after it verifies an API
// key. The external ID of the key's identity is the workspace ID.
func principal(workspace string) string {
	p := map[string]any{
		"version": "v1", "type": "API_KEY", "subject": "key_smoke",
		"source": map[string]any{"key": map[string]any{
			"keyId": "key_smoke", "keySpaceId": "ks_smoke", "meta": map[string]any{},
			"permissions": []string{"inventory.read", "inventory.write"},
		}},
	}
	if workspace != "" {
		p["subject"] = workspace
		p["identity"] = map[string]any{"externalId": workspace, "meta": map[string]any{}}
	}
	b, err := json.Marshal(p)
	if err != nil {
		panic(err)
	}
	return string(b)
}
