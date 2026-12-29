// Command smoke starts the built binary against the configured database and
// checks the public pages, authentication, and an inventory write.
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
	"os"
	"os/exec"
	"strconv"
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
		return errors.New("set DATABASE_URL to a migrated and seeded test database")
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

	auth := `{"version":"v1","subject":"smoke","source":{"key":{"keyId":"key_smoke","keySpaceId":"ks_smoke","permissions":["inventory.read","inventory.write"]}}}`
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
		{"/", "", "demo-banner", 200},
		{"/demo/summary", "", `"products":6`, 200},
		{"/demo/products", "", "MUG-CERAMIC", 200},
		{"/demo/orders", "", "SO-1001", 200},
		{"/v1/products", auth, `"data"`, 200},
		{"/v1/summary", auth, `"currency":"USD"`, 200},
	}
	for _, ch := range checks {
		if err := c.check("GET", ch.path, ch.auth, nil, ch.status, ch.contains); err != nil {
			return err
		}
	}

	code := "SMOKE-" + rand.Text()
	data, err := c.request("POST", "/v1/products", auth, map[string]any{"sku": code, "name": "Smoke test product", "priceCents": 100}, 201)
	if err != nil {
		return err
	}
	var product struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &product); err != nil {
		return err
	}
	if err := c.check("DELETE", "/v1/products/"+product.ID, auth, nil, 204, ""); err != nil {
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
