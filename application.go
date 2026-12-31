package main

import (
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

type applicationConfig struct {
	Store         *reportStore
	AdminUsername string
	AdminPassword string
	Game          Config
	Security      securityTextConfig
	Accounts      *accountAPI
	Log           *logHistory
}

type application struct {
	handler       http.Handler
	reportLimiter *rateLimiter
}

func (app *application) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// ServeMux leaves its choice in the request. The lobby handler takes every
	// path that nothing else does and names its own routes.
	defer func() {
		if r.Pattern != "" && r.Pattern != "/" {
			nameRoute(w, r.Pattern)
		}
	}()
	app.handler.ServeHTTP(w, r)
}

func (app *application) Close() {
	app.reportLimiter.Stop()
}

func (c applicationConfig) validateAdminCredentials() error {
	if (c.AdminUsername == "") != (c.AdminPassword == "") {
		return errors.New("ANTISTATIC_ADMIN_USERNAME and ANTISTATIC_ADMIN_PASSWORD must both be set")
	}
	if strings.Contains(c.AdminUsername, ":") {
		return errors.New("ANTISTATIC_ADMIN_USERNAME cannot contain a colon")
	}
	for _, value := range []string{c.AdminUsername, c.AdminPassword} {
		if strings.IndexFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return errors.New("admin credentials cannot contain ASCII control characters")
		}
	}
	return nil
}

func applicationConfigFromEnv(game Config) (applicationConfig, error) {
	config := applicationConfig{
		AdminUsername: os.Getenv("ANTISTATIC_ADMIN_USERNAME"),
		AdminPassword: os.Getenv("ANTISTATIC_ADMIN_PASSWORD"),
		Game:          game,
	}
	if err := config.validateAdminCredentials(); err != nil {
		return applicationConfig{}, err
	}
	security, err := parseSecurityTextConfig(
		os.Getenv("ANTISTATIC_SECURITY_CONTACT"), os.Getenv("ANTISTATIC_SECURITY_EXPIRES"),
		os.Getenv("ANTISTATIC_SECURITY_CANONICAL"), os.Getenv("ANTISTATIC_SECURITY_POLICY"),
	)
	if err != nil {
		return applicationConfig{}, err
	}
	if security.expired(time.Now()) {
		slog.Warn("ANTISTATIC_SECURITY_EXPIRES has passed; security.txt is not served until it is renewed", "expires", security.Expires)
	}
	config.Security = security
	config.Accounts, err = newAccountAPI(os.Getenv("ANTISTATIC_ACCOUNT_API_ORIGIN"), os.Getenv("ANTISTATIC_RELAY_TOKEN"))
	if err != nil {
		return applicationConfig{}, err
	}
	if dataDir := strings.TrimSpace(os.Getenv("ANTISTATIC_DATA_DIR")); dataDir != "" {
		store, err := newReportStoreForFeatures(dataDir, game.Features)
		if err != nil {
			return applicationConfig{}, err
		}
		config.Store = store
	}
	return config, nil
}

func newApplicationHandler(config applicationConfig, lobby *lobbyHandler) (*application, error) {
	if err := config.validateAdminCredentials(); err != nil {
		return nil, err
	}
	if lobby == nil {
		return nil, errors.New("lobby handler is required")
	}
	if config.Game.SchemaVersion == 0 {
		config.Game = DefaultConfig()
	}
	if err := validateConfig(config.Game); err != nil {
		return nil, err
	}
	if err := config.Security.validate(); err != nil {
		return nil, err
	}
	lobby.Config = config.Game
	lobby.eventsCache.entry.Store(nil)
	lobby.Store = config.Store
	lobby.Accounts = config.Accounts
	if config.Store != nil {
		// Losing the history must not keep players from meeting.
		if err := config.Store.loadActivity(&lobby.Metrics); err != nil {
			slog.Error("Earlier matchmaking activity could not be read", "error", err)
		}
	}
	reportLimiter := newRateLimiter(10, 20, time.Minute)
	api := reportAPI{store: config.Store, limiter: reportLimiter, config: config.Game}
	mux := http.NewServeMux()
	registerAntistaticPublicRoutes(mux)
	mux.HandleFunc(securityTextPath, config.Security.serveHTTP)
	mux.HandleFunc("/security.txt", config.Security.serveHTTP)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { serveHealth(lobby, w, r) })
	mux.HandleFunc("/health.html", func(w http.ResponseWriter, r *http.Request) { serveHealthHTML(lobby, w, r) })
	if config.Game.Features.Events {
		mux.HandleFunc("/events", eventsHandler(config.Game.Events))
	}
	mux.HandleFunc("/robots.txt", robotsHandler)
	if config.Game.Features.CrashReports {
		mux.HandleFunc(apiPrefix+"/reports/crash", postOnly(api.crash))
	}
	if config.Game.Features.FeedbackReports {
		mux.HandleFunc(apiPrefix+"/reports/feedback", postOnly(api.feedback))
	}
	if config.Game.Features.GameplayMetrics {
		mux.HandleFunc(apiPrefix+"/metrics/gameplay", postOnly(api.gameplay))
	}
	if config.Game.Features.PerformanceMetrics {
		mux.HandleFunc(apiPrefix+"/metrics/performance", postOnly(api.performance))
	}
	if config.AdminUsername != "" {
		admin := newAdminHandler(config, lobby)
		mux.Handle("/admin", admin)
		mux.Handle("/admin/", admin)
	}
	mux.Handle("/", lobby)
	return &application{handler: mux, reportLimiter: reportLimiter}, nil
}

func postOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !methodAllowed(w, r, http.MethodPost) {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		next(w, r)
	}
}
