package inventory

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Config holds runtime settings. The server and the migration command read
// different database URLs when DATABASE_UNPOOLED_URL is set.
type Config struct {
	DatabaseURL          string
	MigrationDatabaseURL string
	Port                 int
	LogLevel             slog.Level
	MaxDBConnections     int32
}

// LoadConfig reads and validates configuration.
func LoadConfig(lookup func(string) string) (Config, error) {
	get := func(k string) string { return strings.TrimSpace(lookup(k)) }
	c := Config{
		DatabaseURL:          get("DATABASE_URL"),
		MigrationDatabaseURL: get("DATABASE_UNPOOLED_URL"),
		Port:                 3000,
		LogLevel:             slog.LevelInfo,
		MaxDBConnections:     10,
	}
	if v := get("PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || p < 1 || p > 65535 {
			return Config{}, errors.New("PORT must be an integer between 1 and 65535")
		}
		c.Port = p
	}
	if v := strings.ToLower(get("LOG_LEVEL")); v != "" {
		switch v {
		case "debug":
			c.LogLevel = slog.LevelDebug
		case "info":
			c.LogLevel = slog.LevelInfo
		case "warn":
			c.LogLevel = slog.LevelWarn
		case "error":
			c.LogLevel = slog.LevelError
		default:
			return Config{}, errors.New("LOG_LEVEL must be debug, info, warn, or error")
		}
	}
	if v := get("DB_MAX_CONNS"); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 1 || n > 100 {
			return Config{}, errors.New("DB_MAX_CONNS must be an integer between 1 and 100")
		}
		c.MaxDBConnections = int32(n)
	}
	if c.MigrationDatabaseURL == "" {
		c.MigrationDatabaseURL = c.DatabaseURL
	}
	return c, nil
}

// LoadEnv reads configuration from the process environment.
func LoadEnv() (Config, error) { return LoadConfig(os.Getenv) }

func validateDatabaseURL(name, raw string) error {
	if raw == "" {
		return fmt.Errorf("%s is required", name)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		// Do not include the URL: it contains credentials.
		return fmt.Errorf("%s must be a postgres:// or postgresql:// URL", name)
	}
	return nil
}
