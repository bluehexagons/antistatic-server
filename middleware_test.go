package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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

	time.Sleep(time.Second + 100*time.Millisecond)
	if !rl.allow("192.168.1.1") {
		t.Error("Request should be allowed after refill")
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
	if got := rec.Header().Get("Access-Control-Expose-Headers"); got != "X-Request-ID" {
		t.Errorf("Access-Control-Expose-Headers = %q, want X-Request-ID", got)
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

func TestRequestIDMiddleware(t *testing.T) {
	handler := requestIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	handler := requestIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	handler := requestIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

func TestRateLimiterGroupsIPv6PrefixAndEvictsExpiredOnDemand(t *testing.T) {
	rl := newRateLimiter(1, 1, time.Minute)
	defer rl.Stop()

	if !rl.allow("2001:db8:abcd::1") {
		t.Fatal("first IPv6 request should be allowed")
	}
	if rl.allow("2001:db8:abcd::2") {
		t.Fatal("second address in the same IPv6 /64 should share the rate-limit bucket")
	}
	if !rl.allow("2001:db8:abce::1") {
		t.Fatal("different IPv6 /64 should have its own bucket")
	}

	target := "198.51.100.250"
	shard := rl.shard(rateLimitKey(target))
	maxPerShard := (maxRateLimitClients + rateLimiterShardCount - 1) / rateLimiterShardCount
	expired := time.Now().Add(-rl.interval*10 - time.Second)
	shard.mu.Lock()
	for len(shard.clients) < maxPerShard {
		shard.clients[string(rune(len(shard.clients)+1000))] = &bucket{tokens: 1, lastSeen: expired}
	}
	shard.mu.Unlock()

	if !rl.allow(target) {
		t.Fatal("full shard containing expired buckets should evict them on demand")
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
