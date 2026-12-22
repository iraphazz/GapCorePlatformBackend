// Package config loads runtime settings from the environment (and, in
// development, from a local .env file).
package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/secret"
)

type Config struct {
	Env  string // "development" | "production"
	Addr string

	DatabaseURL string

	// Origins allowed to call state-changing endpoints (CSRF defence).
	AllowedOrigins []string

	SessionTTL          time.Duration // "manter conectado"
	SessionTTLShort     time.Duration // browser-session logins
	SessionCookieSecure bool
	TrustProxyHeaders   bool // honour X-Forwarded-For (only behind your own proxy)

	// Google sign-in. New people join only through an invitation to their e-mail.
	GoogleClientID     string
	GoogleClientSecret string

	// Public address of the frontend, used in invitation links.
	AppURL string

	// Outgoing e-mail (invitations). Empty host: links are only logged and
	// shown to the admin to share by hand.
	SMTPHost     string
	SMTPPort     string
	SMTPUser     string
	SMTPPassword string
	SMTPFrom     string

	// WhatsApp by QR code: the WAHA server the platform runs (empty = the
	// QR code option is hidden). WebhookBase is how WAHA reaches this API.
	WahaURL         string
	WahaAPIKey      string
	WahaSession     string
	WahaWebhookBase string

	// Claude API key for the CRM assistant (resumo, rascunhos, atualizar o CRM).
	// Empty: the AI buttons don't appear.
	AnthropicAPIKey string

	// SecretKey encrypts the credentials customers save (Google tokens,
	// WhatsApp/Meta keys, webhook signing secrets). Required in production;
	// losing it makes those credentials unreadable (they must be reconnected).
	SecretKey []byte
}

func (c Config) IsProd() bool { return c.Env == "production" }

func (c Config) GoogleEnabled() bool { return c.GoogleClientID != "" && c.GoogleClientSecret != "" }

// Load reads .env (if present, never overriding real env vars) and the environment.
func Load() (Config, error) {
	_ = loadDotEnv(".env")

	c := Config{
		Env:                get("APP_ENV", "development"),
		Addr:               get("ADDR", ":8080"),
		DatabaseURL:        os.Getenv("DATABASE_URL"),
		AllowedOrigins:     list(get("ALLOWED_ORIGINS", "http://localhost:5173")),
		SessionTTL:         duration("SESSION_TTL", 30*24*time.Hour),
		SessionTTLShort:    duration("SESSION_TTL_SHORT", 12*time.Hour),
		TrustProxyHeaders:  boolean("TRUST_PROXY_HEADERS", false),
		GoogleClientID:     os.Getenv("GOOGLE_CLIENT_ID"),
		GoogleClientSecret: os.Getenv("GOOGLE_CLIENT_SECRET"),
		SMTPHost:           os.Getenv("SMTP_HOST"),
		SMTPPort:           get("SMTP_PORT", "587"),
		SMTPUser:           os.Getenv("SMTP_USER"),
		SMTPPassword:       os.Getenv("SMTP_PASSWORD"),
		SMTPFrom:           get("SMTP_FROM", "GapCore <no-reply@gapcore.com>"),
	}
	c.AppURL = get("APP_URL", firstOr(c.AllowedOrigins, "http://localhost:5173"))
	c.WahaURL = strings.TrimRight(os.Getenv("WAHA_URL"), "/")
	c.WahaAPIKey = os.Getenv("WAHA_API_KEY")
	c.WahaSession = get("WAHA_SESSION", "default")
	c.WahaWebhookBase = strings.TrimRight(get("WAHA_WEBHOOK_BASE", c.AppURL), "/")
	c.SessionCookieSecure = boolean("SESSION_COOKIE_SECURE", c.IsProd())
	c.AnthropicAPIKey = strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY"))

	var errs []error
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if c.IsProd() && !c.SessionCookieSecure {
		errs = append(errs, errors.New("SESSION_COOKIE_SECURE must be true in production"))
	}
	if v := os.Getenv("SECRET_KEY"); v != "" {
		k, err := secret.ParseKey(v)
		if err != nil {
			errs = append(errs, err)
		}
		c.SecretKey = k
	} else if c.IsProd() {
		errs = append(errs, errors.New("SECRET_KEY is required in production (openssl rand -base64 32)"))
	}
	if len(c.AllowedOrigins) == 0 {
		errs = append(errs, errors.New("ALLOWED_ORIGINS must list at least one origin"))
	}
	return c, errors.Join(errs...)
}

func firstOr(v []string, def string) string {
	if len(v) > 0 {
		return v[0]
	}
	return def
}

func get(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func list(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, strings.ToLower(p))
		}
	}
	return out
}

func boolean(key string, def bool) bool {
	v, err := strconv.ParseBool(get(key, strconv.FormatBool(def)))
	if err != nil {
		return def
	}
	return v
}

func duration(key string, def time.Duration) time.Duration {
	v, err := time.ParseDuration(get(key, def.String()))
	if err != nil {
		return def
	}
	return v
}

// loadDotEnv is a tiny KEY=VALUE reader so development needs no extra tooling.
func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for line := 1; s.Scan(); line++ {
		t := strings.TrimSpace(s.Text())
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		k, v, ok := strings.Cut(t, "=")
		if !ok {
			return fmt.Errorf("%s:%d: expected KEY=VALUE", path, line)
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if _, exists := os.LookupEnv(k); !exists {
			os.Setenv(k, v)
		}
	}
	return s.Err()
}
