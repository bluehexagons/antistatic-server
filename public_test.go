package main

import (
	"bytes"
	"encoding/json"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPublicRoutes(t *testing.T) {
	lobby := newTestLobbyHandler()
	app, err := newApplicationHandler(applicationConfig{}, lobby)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	handler := securityHeaders(app)
	for _, route := range []struct {
		path        string
		contentType string
	}{
		{"/", "text/html; charset=utf-8"},
		{"/site.css", "text/css; charset=utf-8"},
		{"/favicon.ico", "image/png"},
		{"/robots.txt", "text/plain; charset=utf-8"},
	} {
		t.Run(route.path, func(t *testing.T) {
			get := httptest.NewRecorder()
			handler.ServeHTTP(get, httptest.NewRequest(http.MethodGet, route.path, nil))
			if get.Code != http.StatusOK || get.Header().Get("Content-Type") != route.contentType {
				t.Fatalf("GET %s = %d, %q", route.path, get.Code, get.Header().Get("Content-Type"))
			}
			if get.Header().Get("X-Robots-Tag") != "noindex, nofollow" || get.Header().Get("Cache-Control") != "no-cache" {
				t.Fatalf("missing indexing or cache headers: %v", get.Header())
			}
			if route.path == "/" {
				const links = `</health>; rel="status"; type="application/json", </health.html>; rel="status"; type="text/html"`
				if get.Header().Get("Link") != links || !strings.Contains(strings.Join(get.Header().Values("Access-Control-Expose-Headers"), ","), "Link") {
					t.Fatalf("missing public status links: %v", get.Header())
				}
			} else if get.Header().Get("Link") != "" {
				t.Errorf("unexpected discovery links on %s", route.path)
			}
			if route.path == "/robots.txt" && get.Body.String() != "User-agent: *\nDisallow: /\nAllow: /$\n" {
				t.Fatalf("robots.txt must allow reading noindex at the root while disallowing service paths: %q", get.Body.String())
			}
			head := httptest.NewRecorder()
			handler.ServeHTTP(head, httptest.NewRequest(http.MethodHead, route.path, nil))
			if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != strconv.Itoa(get.Body.Len()) || head.Header().Get("Link") != get.Header().Get("Link") {
				t.Fatalf("HEAD %s = %d, length %q, body length %d", route.path, head.Code, head.Header().Get("Content-Length"), head.Body.Len())
			}
			repeat := httptest.NewRequest(http.MethodGet, route.path, nil)
			repeat.Header.Set("If-None-Match", get.Header().Get("ETag"))
			unchanged := httptest.NewRecorder()
			handler.ServeHTTP(unchanged, repeat)
			if unchanged.Code != http.StatusNotModified || unchanged.Body.Len() != 0 {
				t.Fatalf("unchanged %s = %d with %d bytes, want an empty 304", route.path, unchanged.Code, unchanged.Body.Len())
			}
			for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
				rejected := httptest.NewRecorder()
				handler.ServeHTTP(rejected, httptest.NewRequest(method, route.path, nil))
				if rejected.Code != http.StatusMethodNotAllowed || rejected.Header().Get("Allow") != "GET, HEAD" {
					t.Fatalf("%s %s = %d, Allow %q", method, route.path, rejected.Code, rejected.Header().Get("Allow"))
				}
			}
		})
	}
	if lobby.Metrics.httpErrors.Load() != 0 {
		t.Fatal("public route requests were counted as API errors")
	}
	unknown := httptest.NewRecorder()
	handler.ServeHTTP(unknown, httptest.NewRequest(http.MethodGet, "/unrecognized", nil))
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown path = %d, want 404 rather than the landing page", unknown.Code)
	}
}

func TestLandingPageLinksAndPrivacy(t *testing.T) {
	app, err := newApplicationHandler(applicationConfig{}, newTestLobbyHandler())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	recorder := httptest.NewRecorder()
	securityHeaders(app).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	body := recorder.Body.String()
	for _, want := range []string{
		`href="https://bluehexagons.com/antistatic"`,
		`href="https://store.steampowered.com/app/944500/Antistatic/"`,
		`href="https://bluehexagons.itch.io/antistatic"`,
		`name="robots" content="noindex, nofollow"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("landing page missing %s", want)
		}
	}
	if recorder.Header().Get("Location") != "" || strings.Contains(body, "/health") || strings.Contains(body, "/admin") {
		t.Fatal("landing page redirects or advertises operational pages")
	}
	csp := recorder.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "style-src 'self'") || !strings.Contains(csp, "img-src 'self'") || strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("landing page CSP does not allow its local assets safely: %q", csp)
	}
	icon, err := png.Decode(bytes.NewReader(antistaticIcon))
	if err != nil || icon.Bounds().Empty() {
		t.Fatalf("favicon is not a valid PNG: %v", err)
	}
}

func TestSecurityTextConfiguration(t *testing.T) {
	future := time.Now().Add(180 * 24 * time.Hour).UTC().Format(time.RFC3339)
	for _, contact := range []string{
		"mailto:security@example.com",
		"mailto:security%2Bserver@example.com",
		"mailto:security@example.com?subject=Server%20security",
		"https://example.com/security",
		"https://example.com/security?team=Server%20security",
	} {
		config, err := parseSecurityTextConfig(contact, future, "", "")
		if err != nil || config.Contact != contact || config.Expires.IsZero() {
			t.Fatalf("valid security configuration = %#v, %v", config, err)
		}
	}
	for _, test := range []struct{ contact, expires string }{
		{"mailto:security@example.com", ""},
		{"", future},
		{"mailto:security@example.com", "tomorrow"},
		{"http://example.com/security", future},
		{"mailto:invalid", future},
		{"https://", future},
		{"https://user:password@example.com", future},
		{"https://example.com/security?team=%zz", future},
		{"mailto:security@example.com?subject=%zz", future},
		{"mailto:security@example.com\nPolicy: https://example.com", future},
		{"https://example.com/" + strings.Repeat("a", 2048), future},
	} {
		if _, err := parseSecurityTextConfig(test.contact, test.expires, "", ""); err == nil {
			t.Errorf("invalid security configuration accepted: %#v", test)
		}
	}
	if _, err := parseSecurityTextConfig("", "", "", ""); err != nil {
		t.Fatalf("disabled security configuration rejected: %v", err)
	}
	t.Setenv("ANTISTATIC_SECURITY_CONTACT", "https://example.com/security")
	t.Setenv("ANTISTATIC_SECURITY_EXPIRES", future)
	t.Setenv("ANTISTATIC_ADMIN_USERNAME", "")
	t.Setenv("ANTISTATIC_ADMIN_PASSWORD", "")
	t.Setenv("ANTISTATIC_DATA_DIR", "")
	config, err := applicationConfigFromEnv(DefaultConfig())
	if err != nil || config.Security.Contact != "https://example.com/security" {
		t.Fatalf("security environment configuration = %#v, %v", config.Security, err)
	}
}

func TestSecurityTextRoutes(t *testing.T) {
	config := securityTextConfig{Contact: "mailto:security@example.com", Expires: time.Now().Add(24 * time.Hour).Truncate(time.Second).UTC()}
	app, err := newApplicationHandler(applicationConfig{Security: config}, newTestLobbyHandler())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	canonical := "https://example.com/.well-known/security.txt"
	get := httptest.NewRecorder()
	app.ServeHTTP(get, httptest.NewRequest(http.MethodGet, canonical, nil))
	want := "Contact: mailto:security@example.com\nExpires: " + config.Expires.Format(time.RFC3339) + "\nPreferred-Languages: en\n"
	if get.Code != http.StatusOK || get.Body.String() != want || get.Header().Get("Content-Type") != "text/plain; charset=utf-8" || get.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("security.txt = %d, %v, %q", get.Code, get.Header(), get.Body.String())
	}
	head := httptest.NewRecorder()
	app.ServeHTTP(head, httptest.NewRequest(http.MethodHead, canonical, nil))
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != strconv.Itoa(len(want)) {
		t.Fatalf("HEAD security.txt = %d, %v, %q", head.Code, head.Header(), head.Body.String())
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		legacy := httptest.NewRecorder()
		app.ServeHTTP(legacy, httptest.NewRequest(method, "https://example.com/security.txt", nil))
		if legacy.Code != http.StatusTemporaryRedirect || legacy.Header().Get("Location") != "/.well-known/security.txt" || legacy.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("legacy security.txt = %d, %v", legacy.Code, legacy.Header())
		}
	}
	for _, path := range []string{"/security.txt", "/.well-known/security.txt"} {
		insecure := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "http://example.com"+path, nil)
		request.Header.Set("X-Forwarded-Proto", "https")
		app.ServeHTTP(insecure, request)
		if insecure.Code != http.StatusUpgradeRequired || strings.Contains(insecure.Body.String(), config.Contact) {
			t.Fatalf("insecure security.txt = %d, %q", insecure.Code, insecure.Body.String())
		}
		post := httptest.NewRecorder()
		app.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "https://example.com"+path, nil))
		if post.Code != http.StatusMethodNotAllowed || post.Header().Get("Allow") != "GET, HEAD" {
			t.Fatalf("POST security.txt = %d, %v", post.Code, post.Header())
		}
	}
}

func TestSecurityTextUnavailableWhenDisabledOrExpired(t *testing.T) {
	app, err := newApplicationHandler(applicationConfig{}, newTestLobbyHandler())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	for _, path := range []string{"/security.txt", "/.well-known/security.txt"} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "https://example.com"+path, nil)
		app.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("disabled %s = %d", path, recorder.Code)
		}
		expired := securityTextConfig{Contact: "mailto:security@example.com", Expires: time.Now().Add(-time.Second)}
		recorder = httptest.NewRecorder()
		expired.serveHTTP(recorder, request)
		if recorder.Code != http.StatusNotFound || recorder.Header().Get("Cache-Control") != "no-store" || recorder.Header().Get("Location") != "" || strings.Contains(recorder.Body.String(), expired.Contact) {
			t.Fatalf("expired %s = %d, %v, %q", path, recorder.Code, recorder.Header(), recorder.Body.String())
		}
	}
}

// The date passes while the server runs, so the next restart, which may be an
// unattended reboot, has to come back up.
func TestExpiredSecurityTextDoesNotPreventStartup(t *testing.T) {
	t.Setenv("ANTISTATIC_SECURITY_CONTACT", "https://example.com/security")
	t.Setenv("ANTISTATIC_SECURITY_EXPIRES", time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
	t.Setenv("ANTISTATIC_ADMIN_USERNAME", "")
	t.Setenv("ANTISTATIC_ADMIN_PASSWORD", "")
	t.Setenv("ANTISTATIC_DATA_DIR", "")
	logs := captureLog(t)
	config, err := applicationConfigFromEnv(DefaultConfig())
	if err != nil {
		t.Fatalf("expired security.txt was refused: %v", err)
	}
	if record := logs.await(t, "ANTISTATIC_SECURITY_EXPIRES has passed"); record.Level != "WARN" {
		t.Fatalf("expired security.txt logged %+v, want a warning", record)
	}
	app, err := newApplicationHandler(config, newTestLobbyHandler())
	if err != nil {
		t.Fatalf("expired security.txt was refused: %v", err)
	}
	t.Cleanup(app.Close)
	for path, want := range map[string]int{
		"/.well-known/security.txt": http.StatusNotFound,
		"/security.txt":             http.StatusNotFound,
		"/health":                   http.StatusOK,
	} {
		recorder := httptest.NewRecorder()
		app.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "https://example.com"+path, nil))
		if recorder.Code != want {
			t.Errorf("%s = %d, want %d", path, recorder.Code, want)
		}
	}
}

func TestSecurityTextBehindTrustedHTTPSProxy(t *testing.T) {
	previousTrustProxy, previousRanges := trustProxy, trustedProxyRanges
	t.Cleanup(func() { trustProxy, trustedProxyRanges = previousTrustProxy, previousRanges })
	trustProxy = true
	if err := setTrustedProxyCIDRs("10.0.0.0/8"); err != nil {
		t.Fatal(err)
	}
	config := securityTextConfig{Contact: "https://example.com/security", Expires: time.Now().Add(time.Hour)}
	app, err := newApplicationHandler(applicationConfig{Security: config}, newTestLobbyHandler())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	for _, test := range []struct {
		remote, proto string
		want          int
	}{
		{"10.1.2.3:1234", "https", http.StatusOK},
		{"10.1.2.3:1234", "http", http.StatusUpgradeRequired},
		{"198.51.100.10:1234", "https", http.StatusUpgradeRequired},
	} {
		request := httptest.NewRequest(http.MethodGet, "/.well-known/security.txt", nil)
		request.RemoteAddr = test.remote
		request.Header.Set("X-Forwarded-Proto", test.proto)
		recorder := httptest.NewRecorder()
		app.ServeHTTP(recorder, request)
		if recorder.Code != test.want {
			t.Fatalf("remote=%s proto=%s status=%d, want %d", test.remote, test.proto, recorder.Code, test.want)
		}
	}
}

func TestDeploymentSecurityText(t *testing.T) {
	raw, err := os.ReadFile("basaltwater.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Components []struct {
			Build string
			Env   map[string]string `json:"runtime_env"`
		}
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	service := manifest.Components[0]
	if !strings.Contains(service.Build, "-X main.securityBuildTime=") {
		t.Fatal("deployment build must stamp its timestamp")
	}
	for key, value := range service.Env {
		if strings.HasPrefix(key, "ANTISTATIC_SECURITY_") {
			t.Setenv(key, strings.ReplaceAll(value, "{{domain}}", "beta.example.com"))
		}
	}
	t.Setenv("ANTISTATIC_DATA_DIR", "")
	t.Setenv("ANTISTATIC_ADMIN_USERNAME", "")
	t.Setenv("ANTISTATIC_ADMIN_PASSWORD", "")
	old := securityBuildTime
	t.Cleanup(func() { securityBuildTime = old })
	securityBuildTime = ""
	if _, err := applicationConfigFromEnv(DefaultConfig()); err == nil {
		t.Fatal("unstamped binary accepted automatic expiry")
	}
	built := time.Now().UTC().Truncate(time.Second).Add(-24 * time.Hour)
	securityBuildTime = built.Format(time.RFC3339)
	config, err := applicationConfigFromEnv(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	want := "Contact: mailto:security@antistaticgame.com\nExpires: " + built.Add(180*24*time.Hour).Format(time.RFC3339) +
		"\nCanonical: https://beta.example.com/.well-known/security.txt\nPolicy: https://github.com/bluehexagons/antistatic-server/security/policy\nPreferred-Languages: en\n"
	rec := httptest.NewRecorder()
	config.Security.serveHTTP(rec, httptest.NewRequest("GET", "https://unrelated.example/.well-known/security.txt", nil))
	if rec.Code != 200 || rec.Body.String() != want {
		t.Fatalf("security.txt = %d %q", rec.Code, rec.Body.String())
	}
}

func TestSecurityTextURLs(t *testing.T) {
	const contact, expiry = "mailto:security@example.com", "2030-06-01T00:00:00Z"
	for _, bad := range []string{"http://example.com", "https://name@example.com", "mailto:security@example.com", "https://example.com/\nContact: other", "https://example.com/?q=%zz"} {
		if _, err := parseSecurityTextConfig(contact, expiry, "", bad); err == nil {
			t.Errorf("accepted policy %q", bad)
		}
	}
	for _, bad := range []string{"http://example.com/.well-known/security.txt", "https://example.com/security.txt", "https://example.com/.well-known/security.txt?q", "https://example.com/.well-known/security.txt#part"} {
		if _, err := parseSecurityTextConfig(contact, expiry, bad, ""); err == nil {
			t.Errorf("accepted canonical %q", bad)
		}
	}
	if _, err := parseSecurityTextConfig("", "", "", "https://example.com/policy"); err == nil {
		t.Error("accepted a policy without a contact")
	}
}

func TestSecurityTextExpiryWarning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLog(t)
		config := securityTextConfig{Contact: "mailto:security@example.com", Expires: time.Now().Add(31 * 24 * time.Hour)}
		timer := config.warnBeforeExpiry(time.Now())
		if timer == nil {
			t.Fatal("missing scheduled warning")
		}
		defer timer.Stop()
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if len(logs.records) != 1 || logs.records[0].Level != "WARN" {
			t.Fatalf("expected a warning at 30 days: %v", logs.records)
		}
		if config.warnBeforeExpiry(time.Now()) != nil || len(logs.records) != 2 {
			t.Fatal("expected an immediate warning on restart")
		}
	})
}
