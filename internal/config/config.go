// Package config reads the server's settings from environment variables.
//
// Environment variables are the usual way to configure a program that runs
// in a container: the same image runs anywhere, and secrets stay out of the
// code and out of the image. Every setting is read and checked once, at
// start-up, so a wrong value stops the server with a clear message instead of
// causing a strange failure an hour later.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"

	"github.com/sliproad/beds24-mcp/internal/beds24"
	"github.com/sliproad/beds24-mcp/internal/secret"
)

// Config holds every setting. The comment on each field names its
// environment variable. .env.example lists them all with examples.
type Config struct {
	// PUBLIC_URL: the address people and apps reach this server at, without
	// a slash at the end, for example https://beds24-mcp.example.com.
	// Defaults to http://localhost:PORT for local development.
	PublicURL string

	// PORT: the TCP port to listen on. Default 8080.
	ListenAddr string

	// DATABASE_PATH: the SQLite file. Default data/beds24-mcp.db. In
	// production it must be on a disk that survives restarts.
	DatabasePath string

	// ENCRYPTION_KEY: 32 random bytes in base64. Required, no default.
	// Create one with: openssl rand -base64 32
	EncryptionKey []byte

	// BEDS24_BASE_URL: where the Beds24 API is. Only tests change it.
	Beds24BaseURL string

	// CLIENT_IP_HEADER: the request header that holds the visitor's IP
	// address when the server runs behind a proxy, for example
	// Fly-Client-IP on Fly.io. Leave empty when clients connect directly.
	// Never set it unless a trusted proxy fills the header in, because
	// otherwise anyone can put any address there.
	ClientIPHeader string

	// LOG_LEVEL: debug, info, warn or error. Default info.
	LogLevel slog.Level

	// PRIVACY_URL, SUPPORT_EMAIL, REPOSITORY_URL: shown on the pages.
	PrivacyURL    string
	SupportEmail  string
	RepositoryURL string
}

// ResourceURL is the address of the MCP endpoint: what a person pastes into
// Claude or ChatGPT.
func (c Config) ResourceURL() string { return c.PublicURL + "/mcp" }

// Load reads the settings. getenv is normally os.Getenv; tests pass their
// own function.
func Load(getenv func(string) string) (Config, error) {
	get := func(name, fallback string) string {
		if value := strings.TrimSpace(getenv(name)); value != "" {
			return value
		}
		return fallback
	}

	port := get("PORT", "8080")
	cfg := Config{
		PublicURL:      strings.TrimRight(get("PUBLIC_URL", "http://localhost:"+port), "/"),
		ListenAddr:     net.JoinHostPort("", port),
		DatabasePath:   get("DATABASE_PATH", "data/beds24-mcp.db"),
		Beds24BaseURL:  get("BEDS24_BASE_URL", beds24.DefaultBaseURL),
		ClientIPHeader: get("CLIENT_IP_HEADER", ""),
		PrivacyURL:     get("PRIVACY_URL", "https://sliproad.dev/privacy/"),
		SupportEmail:   get("SUPPORT_EMAIL", "support@sliproad.dev"),
		RepositoryURL:  get("REPOSITORY_URL", "https://github.com/sliproad/beds24-mcp"),
	}

	// Collect every problem before returning, so that fixing the
	// configuration takes one attempt and not one per mistake.
	var problems []error

	if u, err := url.Parse(cfg.PublicURL); err != nil || u.Host == "" {
		problems = append(problems, fmt.Errorf("PUBLIC_URL %q is not a full address such as https://beds24-mcp.example.com", cfg.PublicURL))
	} else if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		problems = append(problems, fmt.Errorf("PUBLIC_URL %q must be only scheme and host, with nothing after the host name", cfg.PublicURL))
	}

	rawKey := getenv("ENCRYPTION_KEY")
	if strings.TrimSpace(rawKey) == "" {
		problems = append(problems, errors.New("ENCRYPTION_KEY is not set. Create a key with `openssl rand -base64 32` and keep it secret; it protects every stored Beds24 credential"))
	} else if key, err := secret.ParseKey(rawKey); err != nil {
		problems = append(problems, fmt.Errorf("ENCRYPTION_KEY: %w", err))
	} else {
		cfg.EncryptionKey = key
	}

	if err := cfg.LogLevel.UnmarshalText([]byte(get("LOG_LEVEL", "info"))); err != nil {
		problems = append(problems, fmt.Errorf("LOG_LEVEL must be debug, info, warn or error: %w", err))
	}

	if len(problems) > 0 {
		return Config{}, errors.Join(problems...)
	}
	return cfg, nil
}
