package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/acme/autocert"
)

func TestGetClientIP(t *testing.T) {
	trustProxy = true
	if err := setTrustedProxyCIDRs("10.0.0.0/8,127.0.0.1/32"); err != nil {
		t.Fatalf("setTrustedProxyCIDRs() error = %v", err)
	}
	defer func() {
		trustProxy = false
		trustedProxyRanges = nil
	}()

	tests := []struct {
		remoteAddr string
		headers    map[string]string
		expected   string
	}{
		{"192.168.1.1:12345", map[string]string{}, "192.168.1.1"},
		{"10.0.0.1:12345", map[string]string{"X-Forwarded-For": "203.0.113.1"}, "203.0.113.1"},
		{"10.0.0.1:12345", map[string]string{"X-Forwarded-For": "203.0.113.1, 198.51.100.1"}, ""},
		{"10.0.0.1:12345", map[string]string{"X-Real-IP": "203.0.113.5"}, "203.0.113.5"},
		{"10.0.0.1:12345", map[string]string{"X-Forwarded-For": "203.0.113.5", "X-Real-IP": "203.0.113.5"}, "203.0.113.5"},
		{"10.0.0.1:12345", map[string]string{"X-Forwarded-For": "203.0.113.5", "X-Real-IP": "203.0.113.6"}, ""},
	}

	for _, tt := range tests {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = tt.remoteAddr
		for k, v := range tt.headers {
			req.Header.Set(k, v)
		}
		if got := getClientIP(req); got != tt.expected {
			t.Errorf("getClientIP() = %q, want %q", got, tt.expected)
		}
	}
}

func TestGetClientIPRejectsDuplicateForwardedHeaders(t *testing.T) {
	trustProxy = true
	if err := setTrustedProxyCIDRs("10.0.0.0/8"); err != nil {
		t.Fatalf("setTrustedProxyCIDRs() error = %v", err)
	}
	defer func() {
		trustProxy = false
		trustedProxyRanges = nil
	}()

	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "10.0.0.1:12345"
	req.Header.Add("X-Forwarded-For", "203.0.113.1")
	req.Header.Add("X-Forwarded-For", "203.0.113.2")

	if got := getClientIP(req); got != "" {
		t.Fatalf("getClientIP() = %q, want empty string", got)
	}
}

func TestRateLimiterRejectsTrustedProxyWithoutClientIdentity(t *testing.T) {
	trustProxy = true
	if err := setTrustedProxyCIDRs("10.0.0.0/8"); err != nil {
		t.Fatalf("setTrustedProxyCIDRs() error = %v", err)
	}
	defer func() {
		trustProxy = false
		trustedProxyRanges = nil
	}()

	called := false
	limiter := newRateLimiter(1, 1, time.Second)
	defer limiter.Stop()
	handler := limiter.middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		called = true
	}))
	req := httptest.NewRequest("GET", "/health", nil)
	req.RemoteAddr = "10.0.0.1:12345"
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if called {
		t.Fatal("handler was called without an authoritative client identity")
	}
}

func TestGetClientIPIgnoresForwardedHeadersFromUntrustedProxy(t *testing.T) {
	trustProxy = true
	if err := setTrustedProxyCIDRs("10.0.0.0/8"); err != nil {
		t.Fatalf("setTrustedProxyCIDRs() error = %v", err)
	}
	defer func() {
		trustProxy = false
		trustedProxyRanges = nil
	}()

	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "198.51.100.10:12345"
	req.Header.Set("X-Forwarded-For", "203.0.113.1")

	if got := getClientIP(req); got != "198.51.100.10" {
		t.Fatalf("getClientIP() = %q, want %q", got, "198.51.100.10")
	}
}

func TestRateLimiterAllowsOnlyDirectLoopbackHealthProbes(t *testing.T) {
	trustProxy = true
	if err := setTrustedProxyCIDRs("127.0.0.1/32,::1/128,10.0.0.0/8"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		trustProxy = false
		trustedProxyRanges = nil
	}()

	tests := []struct {
		name, method, path, remote string
		headers                    map[string]string
		want                       int
	}{
		{"IPv4 probe", "GET", "/health", "127.0.0.1:12345", nil, http.StatusOK},
		{"IPv6 probe", "GET", "/health", "[::1]:12345", nil, http.StatusOK},
		{"HEAD probe", "HEAD", "/health", "127.0.0.1:12345", nil, http.StatusOK},
		{"non-loopback proxy", "GET", "/health", "10.0.0.1:12345", nil, http.StatusBadRequest},
		{"application route", "GET", "/", "127.0.0.1:12345", nil, http.StatusBadRequest},
		{"health HTML", "GET", "/health.html", "127.0.0.1:12345", nil, http.StatusBadRequest},
		{"write method", "POST", "/health", "127.0.0.1:12345", nil, http.StatusBadRequest},
		{"empty forwarding", "GET", "/health", "127.0.0.1:12345", map[string]string{"X-Real-IP": ""}, http.StatusBadRequest},
		{"malformed forwarding", "GET", "/health", "127.0.0.1:12345", map[string]string{"X-Forwarded-For": "invalid"}, http.StatusBadRequest},
		{"conflicting forwarding", "GET", "/health", "127.0.0.1:12345", map[string]string{"X-Forwarded-For": "192.0.2.1", "X-Real-IP": "192.0.2.2"}, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limiter := newRateLimiter(1, 1, time.Minute)
			defer limiter.Stop()
			handler := limiter.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(tt.method, tt.path, nil)
			req.RemoteAddr = tt.remote
			for name, value := range tt.headers {
				req.Header.Set(name, value)
			}
			if got := getClientIP(req); got != "" {
				t.Fatalf("getClientIP() = %q, want no application identity", got)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d", rec.Code, tt.want)
			}
			if tt.want == http.StatusOK {
				rec = httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusTooManyRequests {
					t.Fatalf("second probe status = %d, want rate limit", rec.Code)
				}
			}
		})
	}
}

func TestGetClientIPRejectsTrustedProxyWithoutForwardedIdentity(t *testing.T) {
	trustProxy = true
	if err := setTrustedProxyCIDRs("10.0.0.0/8"); err != nil {
		t.Fatalf("setTrustedProxyCIDRs() error = %v", err)
	}
	defer func() {
		trustProxy = false
		trustedProxyRanges = nil
	}()

	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "10.1.2.3:12345"

	if got := getClientIP(req); got != "" {
		t.Fatalf("getClientIP() = %q, want empty string", got)
	}
}

func TestSetTrustedProxyCIDRsRejectsInvalidCIDR(t *testing.T) {
	defer func() { trustedProxyRanges = nil }()

	if err := setTrustedProxyCIDRs("not-a-cidr"); err == nil {
		t.Fatal("setTrustedProxyCIDRs() error = nil, want invalid CIDR error")
	}
}

func TestGetClientIPRejectsMalformedRemoteAddr(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "not-an-ip"

	if got := getClientIP(req); got != "" {
		t.Fatalf("getClientIP() = %q, want empty string", got)
	}
}

func TestRateLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rl := newRateLimiter(2, 2, time.Second)
		defer rl.Stop()

		if !rl.allow("192.168.1.1") {
			t.Error("First request should be allowed")
		}
		if !rl.allow("192.168.1.1") {
			t.Error("Second request should be allowed")
		}
		if rl.allow("192.168.1.1") {
			t.Error("Third request should be denied")
		}
		if !rl.allow("192.168.1.2") {
			t.Error("Request from different IP should be allowed")
		}

		time.Sleep(time.Second)
		if !rl.allow("192.168.1.1") {
			t.Error("Request should be allowed after refill")
		}
	})
}

// One request from each of many addresses used to occupy a shard for ten
// intervals, refusing every new client that hashed to it in the meantime.
func TestRateLimiterFullShardRecoversAsBucketsRefill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const burst = 120
		rl := newRateLimiter(60, burst, time.Minute)
		defer rl.Stop()
		const target = "198.51.100.250"
		shard := rl.shard(rateLimitKey(target))
		nextKey := 0
		keyInShard := func() string {
			for {
				key := fmt.Sprintf("client-%d", nextKey)
				nextKey++
				if rl.shard(key) == shard {
					return key
				}
			}
		}

		drained := keyInShard()
		for range burst {
			if !rl.allowKey(drained) {
				t.Fatal("client was limited before spending its burst")
			}
		}
		for len(shard.clients) < maxRateLimitClientsPerShard {
			if !rl.allowKey(keyInShard()) {
				t.Fatal("shard refused a client below its limit")
			}
		}
		if rl.allow(target) {
			t.Fatal("full shard admitted a client while every bucket was still refilling")
		}

		time.Sleep(time.Second)
		if !rl.allow(target) {
			t.Fatal("full shard still refused a new client after its buckets refilled")
		}
		if len(shard.clients) != 2 {
			t.Fatalf("shard retained %d buckets, want the drained and new clients", len(shard.clients))
		}
		if !rl.allowKey(drained) || rl.allowKey(drained) {
			t.Fatal("eviction changed a drained client's budget, want exactly the one refilled token")
		}
	})
}

func TestRateLimiterCleanupKeepsOnlyRefillingBuckets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rl := newRateLimiter(1, 20, time.Minute)
		defer rl.Stop()
		const idle, busy = "198.51.100.1", "198.51.100.2"
		rl.allow(idle)
		for range 20 {
			rl.allow(busy)
		}

		// The first periodic cleanup runs after ten intervals: long enough to
		// refill one spent token, but only half of the busy client's burst.
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		tracked := func(ip string) bool {
			key := rateLimitKey(ip)
			shard := rl.shard(key)
			shard.mu.Lock()
			defer shard.mu.Unlock()
			return shard.clients[key] != nil
		}
		if tracked(idle) || !tracked(busy) {
			t.Fatalf("cleanup tracked idle/busy clients = %v/%v, want false/true", tracked(idle), tracked(busy))
		}
	})
}

func TestHTTPHandlerDecoratesRejectedRequests(t *testing.T) {
	limiter := newRateLimiter(1, 1, time.Minute)
	defer limiter.Stop()
	handler := newHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), limiter, &httpTraffic{})

	for _, test := range []struct {
		name, remote string
		want         int
	}{
		{"accepted", "198.51.100.10:32000", http.StatusNoContent},
		{"rate limited", "198.51.100.10:32000", http.StatusTooManyRequests},
		{"unidentified", "not-an-ip", http.StatusBadRequest},
	} {
		request := httptest.NewRequest(http.MethodPut, apiPrefix+"/lobbies/ABC123", nil)
		request.RemoteAddr = test.remote
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != test.want {
			t.Fatalf("%s status = %d, want %d", test.name, recorder.Code, test.want)
		}
		for _, name := range []string{"Access-Control-Allow-Origin", "Content-Security-Policy", "X-Content-Type-Options", "X-Request-ID"} {
			if recorder.Header().Get(name) == "" {
				t.Errorf("%s response omitted %s", test.name, name)
			}
		}
	}
}

func TestHTTPHandlerBoundsBodyAndDuration(t *testing.T) {
	limiter := newRateLimiter(1, 1, time.Minute)
	defer limiter.Stop()
	called := false
	handler := newHTTPHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		called = true
		if _, ok := r.Context().Deadline(); !ok {
			t.Error("application request has no deadline")
		}
		body, err := io.ReadAll(r.Body)
		if _, ok := errors.AsType[*http.MaxBytesError](err); !ok || len(body) != maxRequestBytes {
			t.Errorf("oversized body read = %d bytes, %v; want %d and a size error", len(body), err, maxRequestBytes)
		}
	}), limiter, &httpTraffic{})
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", maxRequestBytes+1)))
	request.RemoteAddr = "198.51.100.10:32000"
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if !called {
		t.Fatal("request did not reach the application")
	}
}

func TestSecurityHeaders(t *testing.T) {
	handler := securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("CORS header not set")
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("X-Content-Type-Options header not set")
	}
	if rec.Header().Get("X-Robots-Tag") != "noindex, nofollow" {
		t.Error("X-Robots-Tag must discourage indexing service responses")
	}
	if rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Error("Referrer-Policy must omit the service URL from outgoing links")
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(got, "Authorization") {
		t.Errorf("Access-Control-Allow-Headers = %q, want Authorization", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, "POST") {
		t.Errorf("Access-Control-Allow-Methods = %q, want POST", got)
	}
	if got := rec.Header().Get("Access-Control-Expose-Headers"); got != "Retry-After, X-Request-ID" {
		t.Errorf("Access-Control-Expose-Headers = %q, want Retry-After and X-Request-ID", got)
	}
}

func TestSecurityHeadersOptions(t *testing.T) {
	handler := securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("Handler should not be called for OPTIONS")
	}))

	req := httptest.NewRequest("OPTIONS", "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Errorf("OPTIONS should return 204, got %d", rec.Code)
	}
}

func TestSecurityHeadersOmitCORSForIngestionRoutes(t *testing.T) {
	handler := securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, path := range []string{
		apiPrefix + "/reports/crash",
		apiPrefix + "/reports/feedback",
		apiPrefix + "/metrics/gameplay",
		apiPrefix + "/metrics/performance",
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, path, nil))
		if recorder.Header().Get("Access-Control-Allow-Origin") != "" || recorder.Header().Get("Access-Control-Expose-Headers") != "" {
			t.Fatalf("ingestion route %s exposed CORS headers: %#v", path, recorder.Header())
		}
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPut, apiPrefix+"/lobbies/ABC", nil))
	if recorder.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("lobby CORS origin = %q, want wildcard preserved", recorder.Header().Get("Access-Control-Allow-Origin"))
	}
}

func newTestHTTPHandler(t *testing.T, app http.Handler) http.Handler {
	t.Helper()
	limiter := newRateLimiter(60, 120, time.Minute)
	t.Cleanup(limiter.Stop)
	return newHTTPHandler(app, limiter, &httpTraffic{})
}

func TestRequestIDMiddleware(t *testing.T) {
	handler := newTestHTTPHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if getRequestID(r) == "" {
			t.Error("Request ID should not be empty")
		}
	}))

	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Header().Get("X-Request-ID") == "" {
		t.Error("X-Request-ID header should be set")
	}
}

func TestRequestIDMiddlewareWithExisting(t *testing.T) {
	existingID := "test-id-123"
	handler := newTestHTTPHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if getRequestID(r) != existingID {
			t.Errorf("Request ID = %q, want %q", getRequestID(r), existingID)
		}
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Request-ID", existingID)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Header().Get("X-Request-ID") != existingID {
		t.Errorf("X-Request-ID = %q, want %q", rec.Header().Get("X-Request-ID"), existingID)
	}
}

func TestRequestIDMiddlewareRejectsUnsafeExistingID(t *testing.T) {
	existingID := "bad\nid"
	handler := newTestHTTPHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if getRequestID(r) == existingID {
			t.Error("unsafe request ID should be replaced")
		}
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Request-ID", existingID)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Header().Get("X-Request-ID") == existingID {
		t.Error("unsafe X-Request-ID header should be replaced")
	}
}

func TestRemoteIPCanonicalizesAndRejectsInvalid(t *testing.T) {
	tests := []struct {
		remote string
		want   string
	}{
		{"[::ffff:198.51.100.7]:4321", "198.51.100.7"},
		{"[2001:0db8::0001]:4321", "2001:db8::1"},
		{"not-an-ip:4321", ""},
	}
	for _, tt := range tests {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = tt.remote
		if got := remoteIP(req); got != tt.want {
			t.Errorf("remoteIP(%q) = %q, want %q", tt.remote, got, tt.want)
		}
	}
}

func TestRateLimiterGroupsIPv6Prefix(t *testing.T) {
	rl := newRateLimiter(1, 1, time.Minute)
	defer rl.Stop()

	for _, test := range []struct {
		name, ip string
		want     bool
	}{
		{"first address", "2001:db8:abcd:1200::1", true},
		{"same subnet", "2001:db8:abcd:1200::2", false},
		{"last subnet of the same /56", "2001:db8:abcd:12ff::1", false},
		{"next /56", "2001:db8:abcd:1300::1", true},
	} {
		if got := rl.allow(test.ip); got != test.want {
			t.Errorf("%s allowed = %v, want %v", test.name, got, test.want)
		}
	}
	if clients := 1 << (ipv6ClientPrefix - 48); clients*maxMatchmakingTagLeasesPerIP > maxMatchmakingTagLeases/2 {
		t.Errorf("a /48 counts as %d clients, enough to lease most of the %d tags", clients, maxMatchmakingTagLeases)
	}
}

func TestSecurityHeadersCleansPathBeforeCORS(t *testing.T) {
	nextCalled := false
	handler := securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	for _, rawPath := range []string{
		"/api/v1/reports/../reports/crash",
		"/api/v1//metrics/gameplay",
		"/admin/../admin/login",
	} {
		nextCalled = false
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodOptions, rawPath, nil)
		req.URL.Path = rawPath
		handler.ServeHTTP(rec, req)
		if rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s exposed CORS header", rawPath)
		}
		if !nextCalled {
			t.Errorf("%s OPTIONS short-circuited instead of reaching handler", rawPath)
		}
	}
}

func TestAcmeHTTPHandlerRejectsUntrustedHostRedirect(t *testing.T) {
	mgr := &autocert.Manager{HostPolicy: autocert.HostWhitelist("lobby.example.com")}
	handler := acmeHTTPHandler(mgr, "lobby.example.com")

	badReq := httptest.NewRequest(http.MethodGet, "http://evil.example/path?x=1", nil)
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusNotFound {
		t.Fatalf("untrusted host status = %d, want 404", badRec.Code)
	}
	if badRec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing security headers on ACME HTTP handler")
	}

	okReq := httptest.NewRequest(http.MethodGet, "http://lobby.example.com/status?ok=1", nil)
	okRec := httptest.NewRecorder()
	handler.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusFound || okRec.Header().Get("Location") != "https://lobby.example.com/status?ok=1" {
		t.Fatalf("trusted host redirect = %d %q", okRec.Code, okRec.Header().Get("Location"))
	}
}

func TestStrictTransportSecurity(t *testing.T) {
	oldTrust, oldRanges := trustProxy, trustedProxyRanges
	t.Cleanup(func() { trustProxy, trustedProxyRanges = oldTrust, oldRanges })
	trustProxy = true
	if err := setTrustedProxyCIDRs("127.0.0.1/32"); err != nil {
		t.Fatal(err)
	}
	app, err := newApplicationHandler(applicationConfig{AdminUsername: "user", AdminPassword: "password"}, newTestLobbyHandler())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	handler := securityHeaders(app)
	for _, tc := range []struct {
		url, remote string
		proto       []string
		want        bool
	}{
		{"https://example.com/", "192.0.2.1:42", nil, true},
		{"https://example.com/admin/", "192.0.2.1:42", nil, true},
		{"https://example.com/missing", "192.0.2.1:42", nil, true},
		{"http://example.com/", "192.0.2.1:42", []string{"https"}, false},
		{"http://example.com/health", "127.0.0.1:42", []string{"https"}, true},
		{"https://example.com/", "127.0.0.1:42", []string{"http"}, false},
		{"https://example.com/", "127.0.0.1:42", []string{"https", "http"}, false},
		{"https://example.com/", "127.0.0.1:42", nil, false},
	} {
		req := httptest.NewRequest("GET", tc.url, nil)
		req.RemoteAddr = tc.remote
		req.Header["X-Forwarded-Proto"] = tc.proto
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		values := rec.Header().Values("Strict-Transport-Security")
		if tc.want && (len(values) != 1 || values[0] != "max-age=31536000") || !tc.want && len(values) != 0 {
			t.Errorf("%+v: HSTS = %q", tc, values)
		}
	}
}

func TestCleanURLPathMatchesPathClean(t *testing.T) {
	for _, raw := range []string{
		"", "/", "/health", "/api/v1/lobbies/ABC123", "/api/v1/lobbies/ABC123/",
		"/api/v1//metrics/gameplay", "/api/v1/reports/../reports/crash",
		"/admin", "/admin/", "/admin/.", "/admin/..", "/admin/%2e%2e/health",
		"/.well-known/security.txt", "/a/b.", "/a/.hidden", "relative/path",
	} {
		want := path.Clean("/" + raw)
		if got := cleanURLPath(raw); got != want {
			t.Errorf("cleanURLPath(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestRateLimitKeyCanonicalizationAndAllowAddrParity(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"198.51.100.10", "198.51.100.10"},
		{"::ffff:198.51.100.10", "198.51.100.10"},
		{"::1", "::1"},
		{"2001:db8:abcd:12ff::1", "2001:db8:abcd:1200::/56"},
		{"2001:0db8:abcd:1200:0000::0001", "2001:db8:abcd:1200::/56"},
		{"fe80::1%eth0", "fe80::1%eth0"},
		{"not-an-ip", "not-an-ip"},
	} {
		if got := rateLimitKey(tc.in); got != tc.want {
			t.Errorf("rateLimitKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	rl := newRateLimiter(1, 1, time.Minute)
	defer rl.Stop()
	if !rl.allow("::ffff:198.51.100.42") || rl.allow("198.51.100.42") {
		t.Error("IPv4-mapped IPv6 and IPv4 must share a rate-limit bucket")
	}
	if !rl.allow("2001:db8:abcd:1200::1") || rl.allow("2001:db8:abcd:12ff::ffff") {
		t.Error("IPv6 addresses in the same /56 must share a rate-limit bucket")
	}
}

func TestASCIIValidatorsMatchOriginalPatterns(t *testing.T) {
	idRe := regexp.MustCompile(`^[a-zA-Z0-9_\-\.]{1,64}$`)
	tagRe := regexp.MustCompile(`^[A-Z0-9]{4,8}$`)
	charRe := regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9 _\-\.]{0,63}$`)
	verRe := regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_\-\.]{0,31}$`)

	peerVersionRe := regexp.MustCompile(`^[A-Za-z0-9_./-]{0,128}$`)

	samples := []string{
		"", "a", "A", "0", "-", "_", ".", " ", "/", "a b", " a", "a/b", "ABCD", "ABCD1234",
		"ABCD12345", "abcd", "ABC!", "0.11.0", "0.11.0/r1", "antistatic-v1",
		strings.Repeat("a", 32), strings.Repeat("a", 33),
		strings.Repeat("a", 64), strings.Repeat("a", 65),
		strings.Repeat("a", 128), strings.Repeat("a", 129),
		"café", "bad\nline",
	}
	for _, s := range samples {
		if got, want := validateLobbyKey(s), idRe.MatchString(s); got != want {
			t.Errorf("validateLobbyKey(%q) = %v, want %v", s, got, want)
		}
		if got, want := validateMatchmakingTicket(s), idRe.MatchString(s); got != want {
			t.Errorf("validateMatchmakingTicket(%q) = %v, want %v", s, got, want)
		}
		if got, want := validateMatchmakingQueue(s), idRe.MatchString(s); got != want {
			t.Errorf("validateMatchmakingQueue(%q) = %v, want %v", s, got, want)
		}
		if got, want := validateMatchmakingTag(s), tagRe.MatchString(s); got != want {
			t.Errorf("validateMatchmakingTag(%q) = %v, want %v", s, got, want)
		}
		if got, want := validateMatchmakingCharacter(s), charRe.MatchString(s); got != want {
			t.Errorf("validateMatchmakingCharacter(%q) = %v, want %v", s, got, want)
		}
		if got, want := validateVersion(s), verRe.MatchString(s); got != want {
			t.Errorf("validateVersion(%q) = %v, want %v", s, got, want)
		}
		if got, want := validatePeerVersion(s), peerVersionRe.MatchString(s); got != want {
			t.Errorf("validatePeerVersion(%q) = %v, want %v", s, got, want)
		}
	}
}
