package config

import (
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dp1sign "github.com/display-protocol/dp1-go/sign"

	"github.com/display-protocol/dp1-feed-v2/internal/dp1svc"
)

// 32-byte Ed25519 seed as 64 hex chars (matches dev config style).
const testSeedHex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
const testWebhookPrivateKeyHex = "0000000000000000000000000000000000000000000000000000000000000001"

func TestConfig_Address(t *testing.T) {
	c := &Config{
		Server: ServerConfig{Host: "127.0.0.1", Port: 9999},
	}
	if got, want := c.Address(), "127.0.0.1:9999"; got != want {
		t.Fatalf("Address() = %q, want %q", got, want)
	}
}

func TestLoad_minimalYAML_derivesSigningKid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	content := strings.TrimSpace(`
database:
  url: postgres://user:pass@localhost:5432/db?sslmode=disable
playlist:
  signing_key_hex: "` + testSeedHex + `"
`)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Database.URL == "" {
		t.Fatalf("expected database url from yaml")
	}
	if cfg.Playlist.SigningKeyHex != testSeedHex {
		t.Fatalf("signing key hex mismatch")
	}
	// Not set in yaml — the delete-intent freshness window keeps its default.
	if cfg.Auth.IntentMaxClockSkew != DefaultIntentMaxClockSkew {
		t.Fatalf("IntentMaxClockSkew = %s, want default %s", cfg.Auth.IntentMaxClockSkew, DefaultIntentMaxClockSkew)
	}

	priv, err := dp1svc.Ed25519PrivateKeyFromHex(testSeedHex)
	if err != nil {
		t.Fatal(err)
	}
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		t.Fatal("public key type")
	}
	wantKid, err := dp1sign.Ed25519DIDKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Playlist.SigningKid != wantKid {
		t.Fatalf("SigningKid = %q, want %q", cfg.Playlist.SigningKid, wantKid)
	}
	if !strings.HasPrefix(cfg.Playlist.SigningKid, "did:key:") {
		t.Fatalf("SigningKid should be did:key: %q", cfg.Playlist.SigningKid)
	}
	if cfg.Server.ResponseWriteReserve.String() != "1s" {
		t.Fatalf("response write reserve = %s, want 1s", cfg.Server.ResponseWriteReserve)
	}
}

func TestLoad_envOverrides(t *testing.T) {
	t.Setenv("DP1_FEED_DATABASE_URL", "postgres://from-env/db")
	t.Setenv("DP1_FEED_SIGNING_KEY_HEX", testSeedHex)
	t.Setenv("DP1_FEED_INTENT_MAX_CLOCK_SKEW", "90s")
	t.Setenv("DP1_FEED_SERVER_HOST", "10.0.0.1")
	t.Setenv("DP1_FEED_SERVER_PORT", "12345")
	t.Setenv("DP1_FEED_LOG_DEBUG", "true")
	t.Setenv("DP1_FEED_CLOUDFLARE_STREAM_URL", "https://stream.example")
	t.Setenv("DP1_FEED_CLOUDFLARE_API_KEY", "send-token")
	t.Setenv("DP1_FEED_LOG_SERVICE", "custom-feed")
	t.Setenv("DP1_FEED_LOG_ENVIRONMENT", "staging")
	t.Setenv("DP1_FEED_EXTENSIONS_ENABLED", "0")
	t.Setenv("DP1_FEED_PUBLIC_BASE_URL", "https://example.com/")
	t.Setenv("DP1_FEED_WEBHOOK_PRIVATE_KEY_HEX", testWebhookPrivateKeyHex)
	t.Setenv("DP1_FEED_NOTIFICATION_CLIENTS", `[{"name":"catalog","url":"https://catalog.example/webhooks/v1/channels"}]`)

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Database.URL != "postgres://from-env/db" {
		t.Fatalf("DATABASE_URL override: got %q", cfg.Database.URL)
	}
	if cfg.Auth.IntentMaxClockSkew != 90*time.Second {
		t.Fatalf("INTENT_MAX_CLOCK_SKEW override: got %s", cfg.Auth.IntentMaxClockSkew)
	}
	if cfg.Server.Host != "10.0.0.1" || cfg.Server.Port != 12345 {
		t.Fatalf("server override: host=%q port=%d", cfg.Server.Host, cfg.Server.Port)
	}
	if !cfg.Logging.Debug {
		t.Fatalf("LOG_DEBUG override")
	}
	if got := cfg.Logging.Cloudflare.StreamURL; got != "https://stream.example" {
		t.Fatalf("CLOUDFLARE_STREAM_URL override = %q", got)
	}
	if got := cfg.Logging.Cloudflare.APIKey; got != "send-token" {
		t.Fatalf("CLOUDFLARE_API_KEY override = %q", got)
	}
	if got := cfg.Logging.Service; got != "custom-feed" {
		t.Fatalf("LOG_SERVICE override = %q", got)
	}
	if got := cfg.Logging.Environment; got != "staging" {
		t.Fatalf("LOG_ENVIRONMENT override = %q", got)
	}
	if cfg.Extensions.Enabled {
		t.Fatalf("EXTENSIONS_ENABLED=0 should disable extensions")
	}
	if cfg.Playlist.PublicBaseURL != "https://example.com" {
		t.Fatalf("PUBLIC_BASE_URL should trim trailing slash: got %q", cfg.Playlist.PublicBaseURL)
	}
	if len(cfg.Notifications.Clients) != 1 || cfg.Notifications.Clients[0].Name != "catalog" {
		t.Fatalf("notification clients override: %#v", cfg.Notifications.Clients)
	}
	if !strings.HasPrefix(cfg.Notifications.PublicKey, "p256:") {
		t.Fatalf("derived webhook public key = %q", cfg.Notifications.PublicKey)
	}
}

func TestConfigValidateCloudflareLogging(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		configure func(*Config)
		wantError string
	}{
		{
			name: "valid",
			configure: func(cfg *Config) {
				cfg.Logging.Environment = "production"
				cfg.Logging.Cloudflare.StreamURL = "https://stream.example"
				cfg.Logging.Cloudflare.APIKey = "send-token"
			},
		},
		{
			name: "missing API key",
			configure: func(cfg *Config) {
				cfg.Logging.Environment = "production"
				cfg.Logging.Cloudflare.StreamURL = "https://stream.example"
			},
			wantError: "cloudflare api key is required",
		},
		{
			name: "missing stream URL",
			configure: func(cfg *Config) {
				cfg.Logging.Environment = "production"
				cfg.Logging.Cloudflare.APIKey = "send-token"
			},
			wantError: "cloudflare stream url is required",
		},
		{
			name: "missing environment",
			configure: func(cfg *Config) {
				cfg.Logging.Cloudflare.StreamURL = "https://stream.example"
				cfg.Logging.Cloudflare.APIKey = "send-token"
			},
			wantError: "logging environment is required",
		},
		{
			name: "missing service",
			configure: func(cfg *Config) {
				cfg.Logging.Service = ""
				cfg.Logging.Environment = "production"
				cfg.Logging.Cloudflare.StreamURL = "https://stream.example"
				cfg.Logging.Cloudflare.APIKey = "send-token"
			},
			wantError: "logging service is required",
		},
		{
			name: "non-HTTPS stream URL",
			configure: func(cfg *Config) {
				cfg.Logging.Environment = "production"
				cfg.Logging.Cloudflare.StreamURL = "http://stream.example"
				cfg.Logging.Cloudflare.APIKey = "send-token"
			},
			wantError: "must use https",
		},
		{
			name: "stream URL with query",
			configure: func(cfg *Config) {
				cfg.Logging.Environment = "production"
				cfg.Logging.Cloudflare.StreamURL = "https://stream.example?token=wrong-place"
				cfg.Logging.Cloudflare.APIKey = "send-token"
			},
			wantError: "must not contain credentials",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := defaultConfig()
			cfg.Playlist.SigningKeyHex = testSeedHex
			tt.configure(cfg)
			err := cfg.validate()
			if tt.wantError == "" {
				if err != nil {
					t.Fatalf("validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("validate error = %v, want %q", err, tt.wantError)
			}
		})
	}
}

func TestLoad_notificationClientsFromYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	content := strings.TrimSpace(`
database:
  url: postgres://user:pass@localhost:5432/db?sslmode=disable
playlist:
  signing_key_hex: "` + testSeedHex + `"
  public_base_url: https://feed.example
notifications:
  timeout: 7s
  private_key_hex: "` + testWebhookPrivateKeyHex + `"
  clients:
    - name: catalog
      url: https://catalog.example/webhooks/v1/channels
`)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Notifications.Timeout.String() != "7s" {
		t.Fatalf("notification timeout = %s", cfg.Notifications.Timeout)
	}
	if len(cfg.Notifications.Clients) != 1 {
		t.Fatalf("notification clients = %#v", cfg.Notifications.Clients)
	}
	client := cfg.Notifications.Clients[0]
	if client.Name != "catalog" || client.URL != "https://catalog.example/webhooks/v1/channels" {
		t.Fatalf("notification client = %#v", client)
	}
	if !strings.HasPrefix(cfg.Notifications.PublicKey, "p256:") {
		t.Fatalf("derived webhook public key = %q", cfg.Notifications.PublicKey)
	}
}

func TestLoad_exampleConfigRejectsNotificationsWithLoopbackPublicBase(t *testing.T) {
	t.Setenv("DP1_FEED_SIGNING_KEY_HEX", testSeedHex)
	t.Setenv("DP1_FEED_WEBHOOK_PRIVATE_KEY_HEX", testWebhookPrivateKeyHex)
	t.Setenv("DP1_FEED_NOTIFICATION_CLIENTS", `[{"name":"catalog","url":"https://catalog.example/webhooks/v1/channels"}]`)

	path := filepath.Join("..", "..", "config", "config.yaml.example")
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "must not use a loopback host") {
		t.Fatalf("Load error = %v, want loopback public base error", err)
	}
}

func TestLoad_invalidNotificationClientsEnv(t *testing.T) {
	t.Setenv("DP1_FEED_DATABASE_URL", "postgres://x")
	t.Setenv("DP1_FEED_SIGNING_KEY_HEX", testSeedHex)
	t.Setenv("DP1_FEED_NOTIFICATION_CLIENTS", "not-json")

	_, err := Load("")
	if err == nil || !strings.Contains(err.Error(), "notification clients") {
		t.Fatalf("Load error = %v, want notification clients error", err)
	}
}

func TestLoad_invalidIntentMaxClockSkewEnv(t *testing.T) {
	t.Setenv("DP1_FEED_DATABASE_URL", "postgres://x")
	t.Setenv("DP1_FEED_SIGNING_KEY_HEX", testSeedHex)
	t.Setenv("DP1_FEED_INTENT_MAX_CLOCK_SKEW", "not-a-duration")

	_, err := Load("")
	if err == nil || !strings.Contains(err.Error(), "intent max clock skew") {
		t.Fatalf("Load error = %v, want intent max clock skew error", err)
	}
}

func TestLoad_invalidNotificationClient(t *testing.T) {
	t.Setenv("DP1_FEED_DATABASE_URL", "postgres://x")
	t.Setenv("DP1_FEED_SIGNING_KEY_HEX", testSeedHex)
	t.Setenv("DP1_FEED_PUBLIC_BASE_URL", "https://feed.example")
	t.Setenv("DP1_FEED_NOTIFICATION_CLIENTS", `[{"name":"catalog","url":"https://catalog.example/webhooks/v1/channels"}]`)

	_, err := Load("")
	if err == nil || !strings.Contains(err.Error(), "webhook private key is required") {
		t.Fatalf("Load error = %v, want missing private key", err)
	}
}

func TestLoad_invalidWebhookPrivateKey(t *testing.T) {
	t.Setenv("DP1_FEED_DATABASE_URL", "postgres://x")
	t.Setenv("DP1_FEED_SIGNING_KEY_HEX", testSeedHex)
	t.Setenv("DP1_FEED_PUBLIC_BASE_URL", "https://feed.example")

	t.Setenv("DP1_FEED_WEBHOOK_PRIVATE_KEY_HEX", "not-a-private-key")

	_, err := Load("")
	if err == nil || !strings.Contains(err.Error(), "webhook private key") {
		t.Fatalf("Load error = %v, want invalid webhook private key", err)
	}
}

func TestValidate_notificationConfiguration(t *testing.T) {
	t.Parallel()

	valid := defaultConfig()
	valid.Database.URL = "postgres://x"
	valid.Playlist.SigningKeyHex = testSeedHex
	valid.Playlist.PublicBaseURL = "https://feed.example"
	valid.Notifications.PrivateKeyHex = testWebhookPrivateKeyHex
	valid.Notifications.Clients = []NotificationClientConfig{{
		Name: "catalog",
		URL:  "https://catalog.example/webhooks/v1/channels",
	}}

	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name: "unsupported webhook scheme",
			mutate: func(cfg *Config) {
				cfg.Notifications.Clients[0].URL = "ftp://catalog.example/webhooks"
			},
			wantErr: "absolute HTTP(S) URL",
		},
		{
			name: "webhook credentials",
			mutate: func(cfg *Config) {
				cfg.Notifications.Clients[0].URL = "https://user:token@catalog.example/webhooks"
			},
			wantErr: "must not contain credentials",
		},
		{
			name: "webhook missing hostname",
			mutate: func(cfg *Config) {
				cfg.Notifications.Clients[0].URL = "http://:8787/webhooks"
			},
			wantErr: "absolute HTTP(S) URL",
		},
		{
			name: "webhook query",
			mutate: func(cfg *Config) {
				cfg.Notifications.Clients[0].URL = "https://catalog.example/webhooks?token=secret"
			},
			wantErr: "must not contain a query",
		},
		{
			name: "webhook empty query",
			mutate: func(cfg *Config) {
				cfg.Notifications.Clients[0].URL = "https://catalog.example/webhooks?"
			},
			wantErr: "must not contain a query",
		},
		{
			name: "public base missing hostname",
			mutate: func(cfg *Config) {
				cfg.Playlist.PublicBaseURL = "http://:8787"
			},
			wantErr: "absolute HTTP(S) URL",
		},
		{
			name: "public base query",
			mutate: func(cfg *Config) {
				cfg.Playlist.PublicBaseURL = "https://feed.example?tenant=x"
			},
			wantErr: "must not contain a query or fragment",
		},
		{
			name: "public base fragment",
			mutate: func(cfg *Config) {
				cfg.Playlist.PublicBaseURL = "https://feed.example#channels"
			},
			wantErr: "must not contain a query or fragment",
		},
		{
			name: "public base empty query",
			mutate: func(cfg *Config) {
				cfg.Playlist.PublicBaseURL = "https://feed.example?"
			},
			wantErr: "must not contain a query or fragment",
		},
		{
			name: "public base empty fragment",
			mutate: func(cfg *Config) {
				cfg.Playlist.PublicBaseURL = "https://feed.example#"
			},
			wantErr: "must not contain a query or fragment",
		},
		{
			name: "public base credentials",
			mutate: func(cfg *Config) {
				cfg.Playlist.PublicBaseURL = "https://user:password@feed.example"
			},
			wantErr: "must not contain credentials",
		},
		{
			name: "public base unspecified IPv4",
			mutate: func(cfg *Config) {
				cfg.Playlist.PublicBaseURL = "http://0.0.0.0:8787"
			},
			wantErr: "must not use an unspecified host",
		},
		{
			name: "public base unspecified IPv6",
			mutate: func(cfg *Config) {
				cfg.Playlist.PublicBaseURL = "http://[::]:8787"
			},
			wantErr: "must not use an unspecified host",
		},
		{
			name: "public base scoped loopback IPv6",
			mutate: func(cfg *Config) {
				cfg.Playlist.PublicBaseURL = "http://[::1%25lo]:8787"
			},
			wantErr: "must not use a loopback host",
		},
		{
			name: "public base scoped unspecified IPv6",
			mutate: func(cfg *Config) {
				cfg.Playlist.PublicBaseURL = "http://[::%25lo]:8787"
			},
			wantErr: "must not use an unspecified host",
		},
		{
			name: "non-positive fetch timeout",
			mutate: func(cfg *Config) {
				cfg.Playlist.FetchTimeout = 0
			},
			wantErr: "fetch timeout must be positive",
		},
		{
			name: "write timeout does not reserve notification time",
			mutate: func(cfg *Config) {
				cfg.Server.WriteTimeout = cfg.Playlist.FetchTimeout + cfg.Notifications.Timeout + cfg.Server.ResponseWriteReserve
			},
			wantErr: "write timeout must exceed",
		},
		{
			// Without notification clients the only budget check used to be against the reserve, so a config
			// could allow 30s per fetch while handing reference-resolving writes a 1s deadline. That is
			// accepted at startup and then fails every channel write that actually fetches, which is
			// the worst combination: valid-looking config, unserveable requests.
			name: "write timeout does not cover a fetch when no notification clients are configured",
			mutate: func(cfg *Config) {
				cfg.Notifications.Clients = nil
				cfg.Playlist.FetchTimeout = 30 * time.Second
				cfg.Server.ResponseWriteReserve = time.Second
				cfg.Server.WriteTimeout = 2 * time.Second
			},
			wantErr: "write timeout must exceed playlist fetch timeout plus response write reserve",
		},
		{
			name: "non-positive response write reserve",
			mutate: func(cfg *Config) {
				cfg.Server.ResponseWriteReserve = 0
			},
			wantErr: "response write reserve must be positive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := *valid
			cfg.Notifications.Clients = append([]NotificationClientConfig(nil), valid.Notifications.Clients...)
			tt.mutate(&cfg)
			err := cfg.validate()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validate error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoad_corsAllowOriginsEnv(t *testing.T) {
	t.Setenv("DP1_FEED_DATABASE_URL", "postgres://x")
	t.Setenv("DP1_FEED_SIGNING_KEY_HEX", testSeedHex)
	t.Setenv("DP1_FEED_CORS_ALLOW_ORIGINS", " https://app.example.com , https://other.example.com ")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.CORS.AllowOrigins) != 2 {
		t.Fatalf("CORS allow_origins: got %#v", cfg.CORS.AllowOrigins)
	}
	if cfg.CORS.AllowOrigins[0] != "https://app.example.com" || cfg.CORS.AllowOrigins[1] != "https://other.example.com" {
		t.Fatalf("CORS allow_origins mismatch: %#v", cfg.CORS.AllowOrigins)
	}
}

func TestLoad_corsAllowOriginsFromYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	content := strings.TrimSpace(`
database:
  url: postgres://user:pass@localhost:5432/db?sslmode=disable
cors:
  allow_origins:
    - "https://alpha.example"
    - "https://bravo.example"
playlist:
  signing_key_hex: "` + testSeedHex + `"
`)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.CORS.AllowOrigins) != 2 {
		t.Fatalf("expected 2 origins, got %#v", cfg.CORS.AllowOrigins)
	}
	if cfg.CORS.AllowOrigins[0] != "https://alpha.example" || cfg.CORS.AllowOrigins[1] != "https://bravo.example" {
		t.Fatalf("CORS allow_origins mismatch: %#v", cfg.CORS.AllowOrigins)
	}
}

func TestLoad_serverPort_invalidEnvIgnored(t *testing.T) {
	t.Setenv("DP1_FEED_DATABASE_URL", "postgres://x")
	t.Setenv("DP1_FEED_SIGNING_KEY_HEX", testSeedHex)
	t.Setenv("DP1_FEED_SERVER_PORT", "not-a-number")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Port != 8787 {
		t.Fatalf("invalid SERVER_PORT should leave default port: got %d", cfg.Server.Port)
	}
}

func TestLoad_validateErrors(t *testing.T) {
	dir := t.TempDir()

	t.Run("missing_database_url", func(t *testing.T) {
		path := filepath.Join(dir, "no-db.yaml")
		yaml := strings.TrimSpace(`
database:
  url: ""
playlist:
  signing_key_hex: "` + testSeedHex + `"
`)
		if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path)
		if err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(err.Error(), "database url is required") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("no_auth_section_is_valid", func(t *testing.T) {
		// There is no API key to require: a config with DB + signing key must load without an auth block.
		path := filepath.Join(dir, "no-auth.yaml")
		yaml := strings.TrimSpace(`
database:
  url: postgres://x
playlist:
  signing_key_hex: "` + testSeedHex + `"
`)
		if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Auth.IntentMaxClockSkew != DefaultIntentMaxClockSkew {
			t.Fatalf("IntentMaxClockSkew = %s, want default %s", cfg.Auth.IntentMaxClockSkew, DefaultIntentMaxClockSkew)
		}
	})

	t.Run("negative_intent_max_clock_skew", func(t *testing.T) {
		path := filepath.Join(dir, "neg-skew.yaml")
		yaml := strings.TrimSpace(`
database:
  url: postgres://x
auth:
  intent_max_clock_skew: -1s
playlist:
  signing_key_hex: "` + testSeedHex + `"
`)
		if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), "intent max clock skew must not be negative") {
			t.Fatalf("Load error = %v, want negative skew error", err)
		}
	})

	t.Run("missing_signing_key", func(t *testing.T) {
		path := filepath.Join(dir, "no-sign.yaml")
		yaml := strings.TrimSpace(`
database:
  url: postgres://x
`)
		if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path)
		if err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(err.Error(), "signing key is required") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestLoad_badYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(path, []byte("database: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "config yaml") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoad_missingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "nope.yaml"))
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "config read") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoad_invalidSigningKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	yaml := strings.TrimSpace(`
database:
  url: postgres://x
playlist:
  signing_key_hex: "deadbeef"
`)
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "playlist signing key") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoad_yamlMergesWithDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	yaml := strings.TrimSpace(`
database:
  url: postgres://x
playlist:
  signing_key_hex: "` + testSeedHex + `"
server:
  port: 1111
`)
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Port != 1111 {
		t.Fatalf("yaml server.port override")
	}
	// Not set in yaml — should remain default from defaultConfig().
	if cfg.Server.Host != "0.0.0.0" {
		t.Fatalf("expected default host, got %q", cfg.Server.Host)
	}
	if cfg.Extensions.Enabled != true {
		t.Fatalf("expected default extensions enabled")
	}
	if cfg.Playlist.FetchMaxBodyBytes != 4<<20 {
		t.Fatalf("expected default fetch max body bytes")
	}
}

func TestLoad_profileTrustedPublishers(t *testing.T) {
	t.Setenv("DP1_FEED_DATABASE_URL", "postgres://from-env/db")
	t.Setenv("DP1_FEED_SIGNING_KEY_HEX", testSeedHex)

	t.Setenv("DP1_FEED_PROFILE_TRUSTED_PUBLISHERS", " did:key:z6MkA , ,did:pkh:eip155:1:0xAb ")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Profiles.TrustedPublishers; len(got) != 2 || got[0] != "did:key:z6MkA" || got[1] != "did:pkh:eip155:1:0xAb" {
		t.Fatalf("trusted publishers = %#v", got)
	}

	t.Setenv("DP1_FEED_PROFILE_TRUSTED_PUBLISHERS", "did:key:z6MkA,not-a-did")
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "must be a DID") {
		t.Fatalf("non-DID publisher: err = %v", err)
	}
}

func TestLoad_profileMaxSignersPerID(t *testing.T) {
	t.Setenv("DP1_FEED_DATABASE_URL", "postgres://from-env/db")
	t.Setenv("DP1_FEED_SIGNING_KEY_HEX", testSeedHex)

	cfg, err := Load("")
	if err != nil || cfg.Profiles.MaxSignersPerID != DefaultProfileMaxSigners {
		t.Fatalf("default: %v %d", err, cfg.Profiles.MaxSignersPerID)
	}
	t.Setenv("DP1_FEED_PROFILE_MAX_SIGNERS_PER_ID", " 4 ")
	if cfg, err = Load(""); err != nil || cfg.Profiles.MaxSignersPerID != 4 {
		t.Fatalf("env: %v %d", err, cfg.Profiles.MaxSignersPerID)
	}
	t.Setenv("DP1_FEED_PROFILE_MAX_SIGNERS_PER_ID", "0")
	if _, err := Load(""); err == nil {
		t.Fatal("0 must be refused")
	}
}
