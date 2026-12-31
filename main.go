package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"
)

var host = ""
var tlsHost = ""
var port = 80
var tlsPort = 0
var noHTTP = false
var useTLS = false
var tlsCert = "cert.crt"
var tlsKey = "cert.key"
var autocertDomain = ""
var autocertCacheDir = "certs"
var requestTimeout = 30 * time.Second
var shutdownTimeout = 30 * time.Second
var readTimeout = 15 * time.Second
var writeTimeout = 15 * time.Second
var idleTimeout = 60 * time.Second
var trustProxy = false
var trustedProxyCIDRs = ""
var stunHost = ""
var stunPort = 0
var configPath = ""

func listenAddress(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func validateServerPorts(httpPort, tlsPort, stunPort int) error {
	ports := []struct {
		name string
		port int
	}{
		{name: "HTTP", port: httpPort},
		{name: "TLS", port: tlsPort},
		{name: "STUN", port: stunPort},
	}
	for _, candidate := range ports {
		if !validatePort(candidate.port) {
			return fmt.Errorf("%s port must be between 0 and 65535", candidate.name)
		}
	}
	return nil
}

func serveHealth(lobby *lobbyHandler, w http.ResponseWriter, r *http.Request) {
	if !publicReadMethod(w, r) {
		return
	}
	w.Header()["Cache-Control"] = headerNoStore
	_ = writeJSONResponse(w, http.StatusOK, headerJSONUTF8, lobby.healthResponse(), false)
}

var healthHTMLTemplate = template.Must(template.New("health").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <title>{{.ServiceName}} server health</title>
</head>
<body>
  <h1>{{.ServiceName}} server health</h1>
  <p>Status: <strong>{{.Status}}</strong> · Version: {{.Version}}</p>
  <p>Started: {{.StartTime.UTC}}</p>

  <h2>Live state</h2>
  <table border="1">
    <tr><th>Item</th><th>Count</th></tr>
    <tr><td>Lobbies</td><td>{{.LobbyCount}}</td></tr>
    <tr><td>Tickets</td><td>{{.TicketCount}}</td></tr>
    <tr><td>Matches</td><td>{{.MatchCount}}</td></tr>
    <tr><td>Tag leases</td><td>{{.TagLeaseCount}}</td></tr>
  </table>

  <h2>Totals</h2>
  <table border="1">
    <tr><th>Metric</th><th>Count</th></tr>
    <tr><td>Lobby creations</td><td>{{.LobbiesCreated}}</td></tr>
    <tr><td>Successful matches</td><td>{{.SuccessfulMatches}}</td></tr>
    <tr><td>Queue attempts</td><td>{{.QueueAttemptCount}}</td></tr>
    <tr><td>Match connection successes</td><td>{{.MatchSuccessCount}}</td></tr>
    <tr><td>Match connection failures</td><td>{{.MatchFailureCount}}</td></tr>
    <tr><td>Queue cancellations</td><td>{{.QueueCancelCount}}</td></tr>
    <tr><td>Queue expirations</td><td>{{.QueueExpireCount}}</td></tr>
    <tr><td>HTTP errors</td><td>{{.HTTPErrorCount}}</td></tr>
    <tr><td>Game errors</td><td>{{.GameErrorCount}}</td></tr>
  </table>

  <h2>Queue activity</h2>
  <p>Anonymous aggregate from the last {{.Activity.WindowDays}} days, grouped by UTC hour. Buckets with fewer than three attempts are hidden.</p>
  <table border="1">
    <tr><th>UTC hour</th><th>Attempts</th><th>Matches</th><th>Connected</th><th>Failed</th><th>Average match wait</th></tr>
    {{range .Activity.Hours}}
    <tr><td>{{printf "%02d:00" .HourUTC}}</td><td>{{if .Suppressed}}&lt; 3{{else}}{{.Attempts}}{{end}}</td><td>{{if .Suppressed}}—{{else}}{{.Matches}}{{end}}</td><td>{{if .Suppressed}}—{{else}}{{.MatchSuccesses}}{{end}}</td><td>{{if .Suppressed}}—{{else}}{{.MatchFailures}}{{end}}</td><td>{{if .Suppressed}}—{{else if .AverageMatchWaitMs}}{{.AverageMatchWaitMs}} ms{{else}}—{{end}}</td></tr>
    {{end}}
  </table>

  <h2>Recurring community queues</h2>
  <table border="1">
    <tr><th>Event</th><th>Region</th><th>UTC schedule</th><th>Status</th></tr>
    {{range .Events}}<tr><td>{{.Name}}</td><td>{{.Region}}</td><td>{{.StartsAtUTC}} – {{.EndsAtUTC}}</td><td>{{if .Active}}Active{{else}}Upcoming{{end}}</td></tr>{{end}}
  </table>

  <h2>Recent HTTP errors</h2>
  {{if .RecentHTTPErrors}}<ul>{{range .RecentHTTPErrors}}<li>{{.Time.UTC}} · HTTP {{.Status}} · {{.Code}}</li>{{end}}</ul>{{else}}<p>None recorded.</p>{{end}}

  <h2>Recent game errors</h2>
  {{if .RecentGameErrors}}<ul>{{range .RecentGameErrors}}<li>{{.Time.UTC}} · {{.Code}}</li>{{end}}</ul>{{else}}<p>None recorded.</p>{{end}}
</body>
</html>`))

func serveHealthHTML(lobby *lobbyHandler, w http.ResponseWriter, r *http.Request) {
	if !publicReadMethod(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeHTML(w, healthHTMLTemplate, struct {
		healthResponse
		ServiceName string
	}{healthResponse: lobby.healthResponse(), ServiceName: lobby.Config.Service.Name})
}

// writeHTML renders a page before sending any of it. Rendering fails only
// because of a bug, which is logged. Sending fails when the client leaves, with
// an error that names its address, which must not be.
func writeHTML(w http.ResponseWriter, page *template.Template, data any) {
	writeHTMLStatus(w, http.StatusOK, page, data)
}

var htmlBufferPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 8192))
	},
}

func writeHTMLStatus(w http.ResponseWriter, status int, page *template.Template, data any) {
	body := htmlBufferPool.Get().(*bytes.Buffer)
	body.Reset()
	defer func() {
		if body.Cap() <= 256<<10 {
			htmlBufferPool.Put(body)
		}
	}()
	if err := page.Execute(body, data); err != nil {
		slog.Error("Page rendering failed", "error", err)
		http.Error(w, "Page unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(body.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

func main() {
	history := &logHistory{}
	slog.SetDefault(slog.New(slog.NewJSONHandler(io.MultiWriter(history, os.Stdout), nil)))

	flag.StringVar(&host, "host", host, "HTTP host to listen on")
	flag.StringVar(&tlsHost, "tlshost", tlsHost, "TLS host to listen on")
	flag.IntVar(&port, "port", port, "HTTP port to listen on")
	flag.IntVar(&tlsPort, "tlsport", tlsPort, "TLS port to listen on")
	flag.BoolVar(&noHTTP, "nohttp", noHTTP, "Disables HTTP")
	flag.BoolVar(&useTLS, "tls", useTLS, "Enables TLS (sets tlsport to 443 if unspecified)")
	flag.StringVar(&tlsCert, "cert", tlsCert, "File to use as TLS cert")
	flag.StringVar(&tlsKey, "key", tlsKey, "File to use as TLS key")
	flag.StringVar(&autocertDomain, "autocert", autocertDomain, "Domain for automatic TLS (Let's Encrypt)")
	flag.StringVar(&autocertCacheDir, "autocert-cache", autocertCacheDir, "Cache directory for autocert certificates")
	flag.DurationVar(&readTimeout, "read-timeout", readTimeout, "HTTP read timeout")
	flag.DurationVar(&writeTimeout, "write-timeout", writeTimeout, "HTTP write timeout")
	flag.DurationVar(&idleTimeout, "idle-timeout", idleTimeout, "HTTP idle timeout")
	flag.BoolVar(&trustProxy, "trust-proxy", trustProxy, "Trust X-Forwarded-For and X-Real-IP headers")
	flag.StringVar(&trustedProxyCIDRs, "trusted-proxy-cidrs", trustedProxyCIDRs, "Comma-separated CIDR allowlist for trusted reverse proxies")
	flag.StringVar(&stunHost, "stun-host", stunHost, "Host to bind the built-in STUN responder (default: dual-stack any-address)")
	flag.IntVar(&stunPort, "stun-port", stunPort, "UDP port for the built-in STUN responder (0 disables; conventional value is 3478)")
	flag.StringVar(&configPath, "config", configPath, "Optional JSON game profile (defaults to the bundled Antistatic profile)")
	showLicenses := flag.Bool("licenses", false, "Print the licenses of the server and the code it includes, then exit")
	checkAddress := flag.String("check", "", "Host a lobby and make matches on the server at this URL, then exit; fails if anything goes wrong")
	flag.Parse()

	if flag.NArg() > 0 {
		// Parsing stopped here, so any flags after this one were ignored.
		slog.Error("Unexpected argument; set boolean flags with -flag or -flag=value", "argument", flag.Arg(0))
		os.Exit(2)
	}
	if *showLicenses {
		fmt.Print(licenseText, "\n", thirdPartyNotices)
		return
	}
	if *checkAddress != "" {
		gameConfig, err := LoadConfig(configPath)
		if err == nil {
			err = checkServer(context.Background(), *checkAddress, gameConfig)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Check failed:", err)
			os.Exit(1)
		}
		fmt.Println("Lobbies, Quick Play and Match by Code work")
		return
	}
	if err := validateServerPorts(port, tlsPort, stunPort); err != nil {
		slog.Error("Invalid server port", "error", err)
		os.Exit(2)
	}
	if err := setTrustedProxyCIDRs(trustedProxyCIDRs); err != nil {
		slog.Error("Invalid trusted proxy CIDRs", "error", err)
		os.Exit(2)
	}
	if trustProxy && len(trustedProxyRanges) == 0 {
		slog.Error("-trust-proxy requires -trusted-proxy-cidrs")
		os.Exit(2)
	}
	gameConfig, err := LoadConfig(configPath)
	if err != nil {
		slog.Error("Invalid game configuration", "error", err)
		os.Exit(2)
	}
	config, err := applicationConfigFromEnv(gameConfig)
	if err != nil {
		slog.Error("Invalid application configuration", "error", err)
		os.Exit(2)
	}
	if timer := config.Security.warnBeforeExpiry(time.Now()); timer != nil {
		defer timer.Stop()
	}
	config.Log = history
	lobby := newLobbyHandler(gameConfig)
	applicationHandler, err := newApplicationHandler(config, lobby)
	if err != nil {
		slog.Error("Failed to construct application handler", "error", err)
		os.Exit(2)
	}

	if tlsPort <= 0 && useTLS {
		tlsPort = 443
	}
	useTLS = tlsPort > 0
	if config.AdminUsername != "" && !noHTTP && !trustProxy {
		slog.Error("Admin credentials require -nohttp or a trusted TLS-terminating proxy")
		os.Exit(2)
	}

	if autocertDomain != "" && useTLS {
		slog.Warn("Both autocert and manual TLS are enabled; disabling manual TLS in favor of autocert")
		useTLS = false
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	lobby.stopping = ctx.Done()

	mux := http.NewServeMux()
	mux.Handle("/", applicationHandler)

	var mgr *autocert.Manager
	if autocertDomain != "" {
		mgr = &autocert.Manager{
			Cache:      autocert.DirCache(autocertCacheDir),
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(autocertDomain),
		}
		mux.Handle("/.well-known/acme-challenge/", mgr.HTTPHandler(http.NotFoundHandler()))
	}

	rl := newRateLimiter(60, 120, time.Minute)
	rl.metrics = &lobby.Metrics
	defer rl.Stop()

	lobby.Maintain()
	err = serve(ctx, newHTTPHandler(mux, rl, &lobby.Metrics.traffic), mgr)
	lobby.Stop()
	applicationHandler.Close()
	config.Accounts.Close()
	if config.Store != nil {
		config.Store.Close()
	}
	if err != nil {
		slog.Error("Server failed", "error", err)
		os.Exit(1)
	}
	slog.Info("Server stopped gracefully")
}

// acmeHTTPHandler serves ACME HTTP-01 challenges and redirects only the
// configured autocert domain to HTTPS, preventing open redirects via Host.
func acmeHTTPHandler(mgr *autocert.Manager, domain string) http.Handler {
	return securityHeaders(mgr.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !publicReadMethod(w, r) {
			return
		}
		host := r.Host
		if parsedHost, _, err := net.SplitHostPort(host); err == nil {
			host = parsedHost
		}
		if domain == "" || !strings.EqualFold(host, domain) {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "https://"+domain+r.URL.RequestURI(), http.StatusFound)
	})))
}

// addressInUse also recognizes Windows' WSAEADDRINUSE. The syscall package has
// no name for it, and its EADDRINUSE is a placeholder there that never matches.
func addressInUse(err error) bool {
	const wsaAddressInUse = syscall.Errno(10048)
	return errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, wsaAddressInUse)
}

// httpErrorLog adds net/http's own messages to the structured log without the
// peer addresses they mention. Most are scanners failing the TLS handshake.
type httpErrorLog struct{}

var peerAddress = regexp.MustCompile(`(\d{1,3}(\.\d{1,3}){3}|\[[0-9A-Fa-f:.]+(%[^\]]*)?\]):\d+`)

func (httpErrorLog) Write(message []byte) (int, error) {
	level := slog.LevelInfo
	if bytes.Contains(message, []byte("panic serving")) {
		level = slog.LevelError
	}
	redacted := peerAddress.ReplaceAll(bytes.TrimSpace(message), []byte("[address]"))
	slog.Log(context.Background(), level, string(redacted))
	return len(message), nil
}

// Bind every configured socket before serving /health. In particular, an
// old deployment may still own the UDP port while the new HTTP port is free.
func serve(ctx context.Context, httpHandler http.Handler, mgr *autocert.Manager) error {
	type endpoint struct {
		name     string
		server   *http.Server
		listener net.Listener
	}
	var endpoints []endpoint
	bind := func(name, addr string, h http.Handler, config *tls.Config) error {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("%s listen: %w", name, err)
		}
		srv := &http.Server{
			Addr:              addr,
			Handler:           h,
			ReadTimeout:       readTimeout,
			WriteTimeout:      writeTimeout,
			IdleTimeout:       idleTimeout,
			ReadHeaderTimeout: 5 * time.Second,
			MaxHeaderBytes:    maxHeaderBytes,
			TLSConfig:         config,
			ErrorLog:          log.New(httpErrorLog{}, "", 0),
		}
		endpoints = append(endpoints, endpoint{name, srv, ln})
		return nil
	}
	defer func() {
		for _, ep := range endpoints {
			_ = ep.listener.Close()
		}
	}()

	if mgr != nil {
		acmePort := tlsPort
		if acmePort == 0 {
			acmePort = 443
		}
		config := mgr.TLSConfig()
		config.MinVersion = tls.VersionTLS12
		if err := bind("HTTPS autocert", listenAddress("", acmePort), httpHandler, config); err != nil {
			return err
		}
		if noHTTP {
			if err := bind("ACME challenge HTTP", ":80", acmeHTTPHandler(mgr, autocertDomain), nil); err != nil {
				return err
			}
		}
	}
	if !noHTTP {
		if err := bind("HTTP", listenAddress(host, port), httpHandler, nil); err != nil {
			return err
		}
	}
	if useTLS {
		cert, err := tls.LoadX509KeyPair(tlsCert, tlsKey)
		if err != nil {
			return fmt.Errorf("load TLS key pair: %w", err)
		}
		config := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
		if err := bind("TLS", listenAddress(tlsHost, tlsPort), httpHandler, config); err != nil {
			return err
		}
	}

	var stun *stunServer
	if stunPort > 0 {
		var err error
		stun, err = startStunServer(stunHost, stunPort)
		if addressInUse(err) {
			return fmt.Errorf("STUN listen: %w (one process per host can own this UDP port; start the others with -stun-port 0)", err)
		}
		if err != nil {
			return fmt.Errorf("STUN listen: %w", err)
		}
		slog.Info("STUN responder listening", "addr", stun.localAddr().String())
	} else if len(endpoints) == 0 {
		return fmt.Errorf("no listeners enabled")
	}

	// A listener that fails after startup must also stop the service so the
	// supervisor can recover it. Allow every goroutine to report during shutdown.
	failures := make(chan error, len(endpoints))
	var wg sync.WaitGroup
	for _, ep := range endpoints {
		slog.Info(ep.name+" listening", "addr", ep.listener.Addr().String())
		wg.Go(func() {
			var err error
			if ep.server.TLSConfig != nil {
				err = ep.server.ServeTLS(ep.listener, "", "")
			} else {
				err = ep.server.Serve(ep.listener)
			}
			if err != nil && err != http.ErrServerClosed {
				failures <- fmt.Errorf("%s: %w", ep.name, err)
			}
		})
	}

	var failure error
	select {
	case failure = <-failures:
	case <-ctx.Done():
		slog.Info("Shutdown signal received, starting graceful shutdown...")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	for _, ep := range endpoints {
		wg.Go(func() {
			if err := ep.server.Shutdown(shutdownCtx); err != nil {
				slog.Error("Server shutdown error", "error", err)
				_ = ep.server.Close()
			}
		})
	}
	stun.Close(shutdownCtx)
	wg.Wait()
	return failure
}
