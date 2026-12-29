package config

import (
	"log/slog"
	"strings"
	"testing"
)

// a valid key: 32 bytes in base64, as `openssl rand -base64 32` prints it.
const testKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

// env turns a map into the lookup function Load expects.
func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestLoadDefaults(t *testing.T) {
	// The key is the only setting without a default.
	cfg, err := Load(env(map[string]string{"ENCRYPTION_KEY": testKey}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PublicURL != "http://localhost:8080" || cfg.ListenAddr != ":8080" || cfg.ResourceURL() != "http://localhost:8080/mcp" {
		t.Errorf("addresses: %q, %q, %q", cfg.PublicURL, cfg.ListenAddr, cfg.ResourceURL())
	}
	if cfg.DatabasePath != "data/beds24-mcp.db" || cfg.Beds24BaseURL != "https://api.beds24.com/v2" {
		t.Errorf("database %q, Beds24 %q", cfg.DatabasePath, cfg.Beds24BaseURL)
	}
	// Empty by default: trusting a header nobody fills in would let any
	// caller choose the address the rate limits apply to.
	if cfg.ClientIPHeader != "" {
		t.Errorf("CLIENT_IP_HEADER defaults to %q, want empty", cfg.ClientIPHeader)
	}
	if cfg.LogLevel != slog.LevelInfo || len(cfg.EncryptionKey) != 32 {
		t.Errorf("log level %v, key of %d bytes", cfg.LogLevel, len(cfg.EncryptionKey))
	}
}

func TestLoadAsDeployed(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"ENCRYPTION_KEY":   "  " + testKey + "\n", // pasted with stray whitespace
		"PUBLIC_URL":       "https://beds24-mcp.example.com/",
		"PORT":             "9000",
		"DATABASE_PATH":    "/data/beds24-mcp.db",
		"CLIENT_IP_HEADER": "Fly-Client-IP",
		"LOG_LEVEL":        "debug",
	}))
	if err != nil {
		t.Fatal(err)
	}
	// The slash at the end is dropped, so that the MCP address and every
	// address in the sign-in metadata come out without a double slash.
	if cfg.PublicURL != "https://beds24-mcp.example.com" || cfg.ResourceURL() != "https://beds24-mcp.example.com/mcp" {
		t.Errorf("PublicURL %q, ResourceURL %q", cfg.PublicURL, cfg.ResourceURL())
	}
	if cfg.ListenAddr != ":9000" || cfg.DatabasePath != "/data/beds24-mcp.db" || cfg.ClientIPHeader != "Fly-Client-IP" || cfg.LogLevel != slog.LevelDebug {
		t.Errorf("config = %+v", cfg)
	}
}

func TestLoadReportsEveryProblemAtOnce(t *testing.T) {
	_, err := Load(env(map[string]string{
		"PUBLIC_URL": "https://example.com/some/path",
		"LOG_LEVEL":  "chatty",
		// ENCRYPTION_KEY is missing.
	}))
	if err == nil {
		t.Fatal("a broken configuration was accepted")
	}
	for _, want := range []string{"PUBLIC_URL", "ENCRYPTION_KEY is not set", "LOG_LEVEL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not mention %q:\n%v", want, err)
		}
	}
}

func TestLoadRejectsAWeakKey(t *testing.T) {
	for name, key := range map[string]string{
		"a password":                  "correct horse battery staple",
		"too short":                   "c2hvcnQ=",
		"hex, not base64 of 32 bytes": strings.Repeat("ab", 32),
	} {
		_, err := Load(env(map[string]string{"ENCRYPTION_KEY": key}))
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		// The message must help, and must not repeat the secret back.
		if !strings.Contains(err.Error(), "openssl rand -base64 32") || strings.Contains(err.Error(), key) {
			t.Errorf("%s: unhelpful or leaking error: %v", name, err)
		}
	}
}
