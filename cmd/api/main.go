// Command api runs the GapCore HTTP API.
//
//	api                 start the server (applies pending migrations first)
//	api create-company  create a company: -name, -slug, -modules crm,prospect,social,world
//	api create-user     create a password user: -email, -name, -password, -company, -role
//	api set-modules     choose a company's modules: -company, -modules
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/config"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/db"
	"github.com/Gapcore/GapCorePlatformBackend/internal/server"
	"github.com/Gapcore/GapCorePlatformBackend/internal/world"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := newLogger(cfg)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Connect(ctx, cfg.DatabaseURL, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool, log); err != nil {
		return err
	}

	app := server.New(server.Deps{Config: cfg, DB: pool, Log: log})

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "create-user":
			return createUser(ctx, app, os.Args[2:])
		case "create-company":
			return createCompany(ctx, app, os.Args[2:])
		case "set-modules":
			return setModules(ctx, app, os.Args[2:])
		default:
			return fmt.Errorf("unknown command %q (create-company, create-user, set-modules)", os.Args[1])
		}
	}

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           app.Handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}

	// Credentials saved before encryption (or without SECRET_KEY) are sealed now.
	if len(cfg.SecretKey) == 0 {
		log.Warn("SECRET_KEY not set: integration credentials are stored as plain text")
	} else if n, err := app.CRM.SealStoredSecrets(ctx); err != nil {
		return fmt.Errorf("encrypting stored credentials: %w", err)
	} else if n > 0 {
		log.Info("stored credentials encrypted", "rows", n)
	}

	go sweepSessions(ctx, app, log)
	go app.CRM.RunDispatcher(ctx)          // "Avisar outro sistema": delivers CRM events
	go app.CRM.RunSheetSync(ctx)           // "Google Planilhas": keeps synced sheets up to date
	go app.World.Warm(ctx, world.Capitals) // World: the capitals answer instantly
	go app.Notify.Run(ctx)                 // the bell: notifications and task reminders
	go app.CRM.RunAutomations(ctx)         // "Quando… então…": the CRM acts by itself

	errc := make(chan error, 1)
	go func() {
		log.Info("api listening", "addr", cfg.Addr, "env", cfg.Env, "google", cfg.GoogleEnabled())
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
	return nil
}

func newLogger(cfg config.Config) *slog.Logger {
	if cfg.IsProd() {
		return slog.New(slog.NewJSONHandler(os.Stdout, nil))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, nil))
}

func sweepSessions(ctx context.Context, app *server.App, log *slog.Logger) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if n, err := app.Auth.DeleteExpiredSessions(ctx); err != nil && ctx.Err() == nil {
			log.Error("session sweep failed", "err", err)
		} else if n > 0 {
			log.Info("expired sessions removed", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func createUser(ctx context.Context, app *server.App, args []string) error {
	fs := flag.NewFlagSet("create-user", flag.ContinueOnError)
	email := fs.String("email", "", "e-mail (required)")
	name := fs.String("name", "", "display name (defaults to one derived from the e-mail)")
	password := fs.String("password", "", "password, at least 8 characters (required)")
	company := fs.String("company", "", "company slug (optional when only one company exists)")
	role := fs.String("role", "seller", "admin | manager | seller")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *email == "" || *password == "" {
		fs.Usage()
		return errors.New("-email and -password are required")
	}
	c, err := findCompany(ctx, app, *company)
	if err != nil {
		return err
	}
	u, err := app.Auth.CreatePasswordUser(ctx, c.ID, auth.Role(*role), *email, *name, *password)
	if err != nil {
		return err
	}
	fmt.Printf("user created: %s <%s> (%s) — %s at %s\n", u.Name, u.Email, u.ID, u.Role, c.Name)
	return nil
}

func createCompany(ctx context.Context, app *server.App, args []string) error {
	fs := flag.NewFlagSet("create-company", flag.ContinueOnError)
	name := fs.String("name", "", "company name (required)")
	slug := fs.String("slug", "", "short handle, e.g. acme (required)")
	modules := fs.String("modules", strings.Join(auth.Modules, ","), "comma-separated: crm,prospect,social,world")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" || *slug == "" {
		fs.Usage()
		return errors.New("-name and -slug are required")
	}
	mods, err := parseModules(*modules)
	if err != nil {
		return err
	}
	c, err := auth.NewPgStore(app.DB).CreateCompany(ctx, *name, *slug, mods)
	if err != nil {
		return err
	}
	fmt.Printf("company created: %s (%s) with %s\n", c.Name, c.Slug, strings.Join(mods, ", "))
	fmt.Printf("next: api create-user -company %s -role admin -email … -password …\n", c.Slug)
	return nil
}

func setModules(ctx context.Context, app *server.App, args []string) error {
	fs := flag.NewFlagSet("set-modules", flag.ContinueOnError)
	company := fs.String("company", "", "company slug (optional when only one company exists)")
	modules := fs.String("modules", "", "comma-separated: crm,prospect,social,world (required; empty string removes all)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	mods, err := parseModules(*modules)
	if err != nil {
		return err
	}
	c, err := findCompany(ctx, app, *company)
	if err != nil {
		return err
	}
	if err := auth.NewPgStore(app.DB).SetCompanyModules(ctx, c.ID, mods); err != nil {
		return err
	}
	fmt.Printf("%s now has: %s\n", c.Name, strings.Join(mods, ", "))
	return nil
}

func findCompany(ctx context.Context, app *server.App, slug string) (auth.Company, error) {
	st := auth.NewPgStore(app.DB)
	if slug != "" {
		c, err := st.CompanyBySlug(ctx, slug)
		if errors.Is(err, auth.ErrNotFound) {
			return c, fmt.Errorf("company %q not found", slug)
		}
		return c, err
	}
	c, err := st.SoleCompany(ctx)
	if errors.Is(err, auth.ErrNotFound) {
		return c, errors.New("-company is required (there is not exactly one company); create one with create-company")
	}
	return c, err
}

func parseModules(v string) ([]string, error) {
	mods := []string{}
	for _, m := range strings.Split(v, ",") {
		if m = strings.TrimSpace(m); m == "" {
			continue
		}
		if !slices.Contains(auth.Modules, m) {
			return nil, fmt.Errorf("unknown module %q (crm, prospect, social, world)", m)
		}
		if !slices.Contains(mods, m) {
			mods = append(mods, m)
		}
	}
	return mods, nil
}
