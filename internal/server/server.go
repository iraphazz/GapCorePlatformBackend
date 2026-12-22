// Package server wires modules into one HTTP handler. Adding a module means
// constructing it here and calling its Routes(mux).
package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/config"
	"github.com/Gapcore/GapCorePlatformBackend/internal/crm"
	"github.com/Gapcore/GapCorePlatformBackend/internal/home"
	"github.com/Gapcore/GapCorePlatformBackend/internal/notify"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/mail"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/secret"
	"github.com/Gapcore/GapCorePlatformBackend/internal/team"
	"github.com/Gapcore/GapCorePlatformBackend/internal/world"
)

type Deps struct {
	Config config.Config
	DB     *pgxpool.Pool
	Log    *slog.Logger
}

type App struct {
	Handler http.Handler
	Auth    *auth.Service
	DB      *pgxpool.Pool
	CRM     *crm.Service
	World   *world.Service
	Notify  *notify.Service
}

func New(d Deps) *App {
	var google auth.GoogleVerifier
	if d.Config.GoogleEnabled() {
		google = auth.NewGoogleOAuth(d.Config.GoogleClientID, d.Config.GoogleClientSecret)
	}
	authSvc := auth.NewService(auth.NewPgStore(d.DB), google, auth.ServiceConfig{
		SessionTTL:      d.Config.SessionTTL,
		SessionTTLShort: d.Config.SessionTTLShort,
	})
	authHTTP := auth.NewHandler(authSvc, d.Log, auth.HandlerConfig{
		CookieSecure:   d.Config.SessionCookieSecure,
		TrustProxy:     d.Config.TrustProxyHeaders,
		GoogleClientID: d.Config.GoogleClientID,
	})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", httpx.Handle(d.Log, func(w http.ResponseWriter, r *http.Request) error {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := d.DB.Ping(ctx); err != nil {
			httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "degraded", "db": "down"})
			return nil
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok", "db": "ok"})
		return nil
	}))
	authHTTP.Routes(mux)

	sender := mail.New(mail.SMTPConfig{
		Host:     d.Config.SMTPHost,
		Port:     d.Config.SMTPPort,
		User:     d.Config.SMTPUser,
		Password: d.Config.SMTPPassword,
		From:     d.Config.SMTPFrom,
	}, d.Log)
	authSvc.WithMail(sender, d.Config.AppURL, d.Log) // "Esqueci minha senha"
	team.NewHandler(team.NewService(team.NewPgStore(d.DB), sender, d.Config.AppURL), authHTTP, d.Log).Routes(mux)

	homeHTTP := home.NewHandler(authSvc, authHTTP, d.Log)
	homeHTTP.Routes(mux)

	cnpj := crm.NewBrasilAPI()
	box, err := secret.New(d.Config.SecretKey)
	if err != nil {
		panic(err) // config.Load already checked the key
	}
	crmStore := crm.NewPgStore(d.DB).WithSecrets(box)
	crmSvc := crm.NewService(crmStore, cnpj, d.Log, crm.Receita{Lookup: cnpj}).
		WithIntegrations(crmStore, crm.IntegrationConfig{AppURL: d.Config.AppURL, AllowPrivateTargets: !d.Config.IsProd()}).
		WithWhatsApp(crmStore, crm.WhatsAppConfig{
			WahaURL: d.Config.WahaURL, WahaAPIKey: d.Config.WahaAPIKey,
			WahaSession: d.Config.WahaSession, WahaWebhookBase: d.Config.WahaWebhookBase,
		}).
		WithMailer(crm.MailAdapter{Sender: sender}).
		WithGoogle(d.Config.GoogleClientID, d.Config.GoogleClientSecret)
	if d.Config.AnthropicAPIKey != "" {
		crmSvc.WithAI(crm.NewClaude(d.Config.AnthropicAPIKey))
	}
	crm.NewHandler(crmSvc, authHTTP, d.Log).Routes(mux)
	homeHTTP.Register("crm", crmSvc.Home)
	worldSvc := world.NewService(world.NewPgStore(d.DB), world.NewOverpass(), d.Log)
	world.NewHandler(worldSvc, authHTTP, d.Log).Routes(mux)
	// Next modules (prospect, social) mount the same way.

	notifySvc := notify.NewService(d.DB, sender, d.Config.AppURL, d.Log)
	notify.NewHandler(notifySvc, authHTTP, d.Log).Routes(mux)

	mux.HandleFunc("/api/", httpx.Handle(d.Log, func(http.ResponseWriter, *http.Request) error {
		return httpx.ErrNotFound
	}))

	h := httpx.Chain(mux,
		httpx.WithRequestID,
		httpx.Recover(d.Log),
		httpx.Logger(d.Log),
		httpx.SecureHeaders(d.Config.IsProd()),
		// Links other systems post to carry their own secret, not a cookie.
		httpx.SameOrigin(d.Config.AllowedOrigins, "/api/hooks/"),
	)
	return &App{Handler: h, Auth: authSvc, DB: d.DB, CRM: crmSvc, World: worldSvc, Notify: notifySvc}
}
