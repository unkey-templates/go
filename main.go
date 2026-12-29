// Stockroom is an inventory management web application and REST API.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/unkey-templates/go/internal/inventory"
)

const usage = "usage: stockroom [serve|migrate|seed <workspace-id>|openapi|version]"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := loadDotEnv(".env"); err != nil {
		log.Error("could not load .env", "error", err.Error())
		return 1
	}
	command := "serve"
	if len(args) > 2 || (len(args) == 2) != (len(args) > 0 && args[0] == "seed") {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	if len(args) > 0 {
		command = args[0]
	}
	switch command {
	case "help", "-h", "--help":
		fmt.Println(usage)
		return 0
	case "version":
		fmt.Println(inventory.Version)
		return 0
	case "openapi":
		s, err := inventory.New(nil, log)
		if err != nil {
			log.Error("could not generate OpenAPI", "error", err.Error())
			return 1
		}
		_, _ = os.Stdout.Write(s.OpenAPI())
		return 0
	case "serve", "migrate", "seed":
	default:
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}

	cfg, err := inventory.LoadEnv()
	if err != nil {
		log.Error("invalid configuration", "error", err.Error())
		return 1
	}
	log = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	name, raw := "DATABASE_URL", cfg.DatabaseURL
	maxConns := cfg.MaxDBConnections
	if command != "serve" {
		raw = cfg.MigrationDatabaseURL
		maxConns = 1
		if _, set := os.LookupEnv("DATABASE_UNPOOLED_URL"); set && strings.TrimSpace(os.Getenv("DATABASE_UNPOOLED_URL")) != "" {
			name = "DATABASE_UNPOOLED_URL"
		}
	}
	db, err := inventory.Open(ctx, name, raw, maxConns)
	if err != nil {
		log.Error("invalid database configuration", "error", err.Error())
		return 1
	}
	defer db.Close()

	switch command {
	case "migrate":
		err := inventory.Migrate(ctx, db, func(m string) { log.Info("migration applied", "migration", m) })
		if err != nil {
			log.Error("migration failed", "error", inventory.SafeError(err))
			return 1
		}
		log.Info("migrations are up to date")
		return 0
	case "seed":
		created, err := inventory.Seed(ctx, db, args[1], "seed")
		if err != nil {
			log.Error("seed failed", "error", inventory.SafeError(err))
			return 1
		}
		if created {
			log.Info("sample data created")
		} else {
			log.Info("sample data was already created; nothing changed")
		}
		return 0
	}

	handler, err := inventory.New(db, log)
	if err != nil {
		log.Error("could not create server", "error", err.Error())
		return 1
	}
	addr := net.JoinHostPort("0.0.0.0", strconv.Itoa(cfg.Port))
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 * 1024,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		log.Error("could not listen", "address", addr, "error", err.Error())
		return 1
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(listener) }()
	log.Info("server started", "address", addr, "version", inventory.Version,
		"region", os.Getenv("UNKEY_REGION"), "deploymentId", os.Getenv("UNKEY_DEPLOYMENT_ID"))

	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Error("server stopped", "error", err.Error())
			return 1
		}
		return 0
	case <-ctx.Done():
	}
	log.Info("server shutting down")
	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		log.Error("graceful shutdown failed", "error", err.Error())
		_ = srv.Close()
		return 1
	}
	return 0
}

// loadDotEnv reads KEY=VALUE lines. Existing environment variables win.
// Values are literal: the file is never executed as a shell script.
func loadDotEnv(path string) error {
	f, err := os.Open(path) // #nosec G304 -- fixed local filename.
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	line := 0
	for sc.Scan() {
		line++
		v := strings.TrimSpace(sc.Text())
		if v == "" || strings.HasPrefix(v, "#") {
			continue
		}
		v = strings.TrimPrefix(v, "export ")
		k, value, ok := strings.Cut(v, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return fmt.Errorf("%s:%d: expected KEY=VALUE", path, line)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'')) {
			value = value[1 : len(value)-1]
		}
		if _, exists := os.LookupEnv(k); !exists {
			if err := os.Setenv(k, value); err != nil {
				return fmt.Errorf("%s:%d: invalid variable name", path, line)
			}
		}
	}
	return sc.Err()
}
