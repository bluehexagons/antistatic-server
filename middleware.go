package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/maphash"
	"net"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

type contextKey string

const requestIDKey contextKey = "requestID"
const maxRequestIDLength = 128
const rateLimiterShardCount = 64
const maxRateLimitClients = 65536
const maxRateLimitClientsPerShard = maxRateLimitClients / rateLimiterShardCount
const maxRequestBytes = 10 << 10
const maxHeaderBytes = 32 << 10

var trustedProxyRanges []*net.IPNet

// newHTTPHandler wraps the application in the middleware shared by every
// listener that serves it. Headers go outside the limiter so its rejections
// carry them too; without CORS headers a browser client cannot read a 429.
// Traffic goes outside everything, so that it counts every answer.
func newHTTPHandler(app http.Handler, limiter *rateLimiter, traffic *httpTraffic) http.Handler {
	return traffic.middleware(
		requestIDMiddleware(
			securityHeaders(
				limiter.middleware(
					maxBytes(maxRequestBytes)(
						withTimeout(requestTimeout)(app),
					),
				),
			),
		),
	)
}

func generateRequestID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get("X-Request-ID")
		if !validRequestID(requestID) {
			requestID = generateRequestID()
		}
		w.Header().Set("X-Request-ID", requestID)
		ctx := context.WithValue(r.Context(), requestIDKey, requestID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLength {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '.', '-', '_', ':':
			continue
		default:
			return false
		}
	}
	return true
}

func getRequestID(r *http.Request) string {
	if id, ok := r.Context().Value(requestIDKey).(string); ok {
		return id
	}
	return ""
}

func requestIsHTTPS(r *http.Request) bool {
	// With a trusted proxy, TLS on this hop says nothing about the client hop.
	if trustProxy && isTrustedProxy(remoteIP(r)) {
		forwarded := r.Header.Values("X-Forwarded-Proto")
		return len(forwarded) == 1 && strings.EqualFold(strings.TrimSpace(forwarded[0]), "https")
	}
	return r.TLS != nil
}

func isAdminPath(p string) bool {
	return p == "/admin" || strings.HasPrefix(p, "/admin/")
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cleanPath := path.Clean("/" + r.URL.Path)
		// ServeMux unescapes individual segments. A decoded dot or slash
		// inside one can make path.Clean lose the admin prefix.
		adminRequest := isAdminPath(r.URL.Path) || isAdminPath(cleanPath)
		ingestionRequest := isIngestionPath(cleanPath)
		if !adminRequest && !ingestionRequest {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, PUT, POST, DELETE, OPTIONS")
			w.Header().Set(
				"Access-Control-Allow-Headers",
				"Authorization, Content-Type, X-Request-ID",
			)
			w.Header().Set("Access-Control-Expose-Headers", "Retry-After, X-Request-ID")
			w.Header().Set("Access-Control-Max-Age", "3600")
		}
		// A server operator may not control other hosts below this one.
		if requestIsHTTPS(r) {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		if adminRequest {
			adminHeaders(w.Header())
		} else if cleanPath == "/" {
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
		} else {
			w.Header().Set("Content-Security-Policy", "default-src 'none'")
		}

		if r.Method == "OPTIONS" && !adminRequest && !ingestionRequest {
			nameRoute(w, routePreflight)
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// methodAllowed reports whether a route takes the request's method. When it does
// not, the response names the methods it takes, as HTTP requires of a 405.
func methodAllowed(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	if slices.Contains(methods, r.Method) {
		return true
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	return false
}

func isIngestionPath(path string) bool {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) != 4 || parts[0] != "api" || parts[1] != "v1" {
		return false
	}
	return (parts[2] == "reports" && (parts[3] == "crash" || parts[3] == "feedback")) ||
		(parts[2] == "metrics" && (parts[3] == "gameplay" || parts[3] == "performance"))
}

func withTimeout(timeout time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

type rateLimiter struct {
	shards    [rateLimiterShardCount]rateLimiterShard
	seed      maphash.Seed
	rate      float64
	burst     float64
	interval  time.Duration
	metrics   *serverMetrics
	stop      chan struct{}
	stopOnce  sync.Once
	cleanupWG sync.WaitGroup
}

type rateLimiterShard struct {
	mu      sync.Mutex
	clients map[string]*bucket
}

type bucket struct {
	tokens   float64
	lastSeen time.Time
}

func newRateLimiter(rate, burst int, interval time.Duration) *rateLimiter {
	rl := &rateLimiter{
		seed:     maphash.MakeSeed(),
		rate:     float64(rate),
		burst:    float64(burst),
		interval: interval,
		stop:     make(chan struct{}),
	}
	for i := range rl.shards {
		rl.shards[i].clients = make(map[string]*bucket)
	}
	rl.cleanupWG.Go(func() {
		ticker := time.NewTicker(interval * 10)
		defer ticker.Stop()
		for {
			select {
			case <-rl.stop:
				return
			case <-ticker.C:
				rl.cleanup()
			}
		}
	})
	return rl
}

func (rl *rateLimiter) Stop() {
	rl.stopOnce.Do(func() {
		close(rl.stop)
	})
	rl.cleanupWG.Wait()
}

func (rl *rateLimiter) cleanup() {
	now := time.Now()
	for i := range rl.shards {
		shard := &rl.shards[i]
		shard.mu.Lock()
		rl.evictRefilledLocked(shard, now)
		shard.mu.Unlock()
	}
}

// evictRefilledLocked drops every bucket that has recovered its full burst.
// Such a bucket limits its client no more than a new one would, so evicting it
// grants nobody extra requests, and a burst of one-off addresses cannot hold a
// shard's slots any longer than their own refill time.
func (rl *rateLimiter) evictRefilledLocked(shard *rateLimiterShard, now time.Time) {
	for key, b := range shard.clients {
		if rl.available(b, now) >= rl.burst {
			delete(shard.clients, key)
		}
	}
}

// available is the number of tokens a bucket has recovered to by now.
func (rl *rateLimiter) available(b *bucket, now time.Time) float64 {
	refill := now.Sub(b.lastSeen).Seconds() * rl.rate / rl.interval.Seconds()
	return min(rl.burst, b.tokens+refill)
}

// ipv6ClientPrefix is how much of an IPv6 address identifies one client. A /56
// is the least that providers are advised to give each home. Counting by /64
// instead would make 65,536 clients out of the /48 that comes with a free tunnel,
// enough to hold every tag lease and lobby on the server.
const ipv6ClientPrefix = 56

// rateLimitKey canonicalizes IPv4/IPv4-mapped addresses and aggregates
// non-loopback IPv6 addresses to their client prefix so one allocation cannot
// fan out across unlimited rate-limit buckets or shard slots.
func rateLimitKey(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return ip
	}
	if v4 := parsed.To4(); v4 != nil {
		return v4.String()
	}
	if parsed.IsLoopback() {
		return parsed.String()
	}
	return fmt.Sprintf("%s/%d", parsed.Mask(net.CIDRMask(ipv6ClientPrefix, 128)), ipv6ClientPrefix)
}

// allow spends one of an address's tokens.
func (rl *rateLimiter) allow(ip string) bool {
	return rl.allowKey(rateLimitKey(ip))
}

// allowKey spends one token from a caller-defined bucket. A key that covers an
// address must include it as rateLimitKey(ip), or IPv6 clients can rotate
// through their prefix for a fresh bucket each time.
func (rl *rateLimiter) allowKey(key string) bool {
	shard := rl.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	now := time.Now()
	b, exists := shard.clients[key]
	if !exists {
		if len(shard.clients) >= maxRateLimitClientsPerShard {
			rl.evictRefilledLocked(shard, now)
			if len(shard.clients) >= maxRateLimitClientsPerShard {
				return false
			}
		}
		shard.clients[key] = &bucket{
			tokens:   rl.burst - 1,
			lastSeen: now,
		}
		return true
	}

	b.tokens = rl.available(b, now)
	b.lastSeen = now

	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

func (rl *rateLimiter) shard(key string) *rateLimiterShard {
	return &rl.shards[maphash.String(rl.seed, key)%rateLimiterShardCount]
}

func (rl *rateLimiter) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := getClientIP(r)
		// Local health monitors connect directly, without a forwarded identity.
		// Keep this exception out of getClientIP so application endpoints never
		// treat a proxy's address as the identity of one of its clients.
		if ip == "" && (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/health" &&
			len(r.Header.Values("X-Forwarded-For")) == 0 && len(r.Header.Values("X-Real-IP")) == 0 {
			if remote := net.ParseIP(remoteIP(r)); remote != nil && remote.IsLoopback() {
				ip = remote.String()
			}
		}
		if ip == "" {
			nameRoute(w, routeRejected)
			if rl.metrics != nil {
				rl.metrics.recordHTTPError("Unable to determine client IP", http.StatusBadRequest)
			}
			http.Error(w, "Unable to determine client IP", http.StatusBadRequest)
			return
		}
		if !rl.allow(ip) {
			nameRoute(w, routeRejected)
			if rl.metrics != nil {
				rl.metrics.recordHTTPError("Rate limit exceeded", http.StatusTooManyRequests)
			}
			http.Error(w, "Rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func setTrustedProxyCIDRs(value string) error {
	if strings.TrimSpace(value) == "" {
		trustedProxyRanges = nil
		return nil
	}

	parts := strings.Split(value, ",")
	ranges := make([]*net.IPNet, 0, len(parts))
	for _, part := range parts {
		cidr := strings.TrimSpace(part)
		if cidr == "" {
			continue
		}
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			return fmt.Errorf("parse trusted proxy CIDR %q: %w", cidr, err)
		}
		ranges = append(ranges, network)
	}

	if len(ranges) == 0 {
		return errors.New("trusted proxy CIDR list was empty")
	}

	trustedProxyRanges = ranges
	return nil
}

func remoteIP(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	if parsed := net.ParseIP(ip); parsed != nil {
		return parsed.String()
	}
	return ""
}

func isTrustedProxy(ip string) bool {
	if len(trustedProxyRanges) == 0 {
		return false
	}

	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}

	for _, network := range trustedProxyRanges {
		if network.Contains(parsed) {
			return true
		}
	}
	return false
}

func getClientIP(r *http.Request) string {
	remote := remoteIP(r)
	if remote == "" {
		return ""
	}

	if trustProxy && isTrustedProxy(remote) {
		forwardedValues := r.Header.Values("X-Forwarded-For")
		realValues := r.Header.Values("X-Real-IP")
		forwarded := forwardedClientIP(forwardedValues)
		real := forwardedClientIP(realValues)
		if (len(forwardedValues) > 0 && forwarded == "") || (len(realValues) > 0 && real == "") {
			return ""
		}
		if forwarded != "" && real != "" && real != forwarded {
			return ""
		}
		if forwarded != "" {
			return forwarded
		}
		if real != "" {
			return real
		}

		// The proxy address is not a client identity. Falling back to it would
		// group unrelated users into the same rate-limit and private-endpoint
		// visibility cohort.
		return ""
	}

	return remote
}

func forwardedClientIP(values []string) string {
	if len(values) != 1 {
		return ""
	}
	value := strings.TrimSpace(values[0])
	if value == "" || strings.Contains(value, ",") {
		return ""
	}
	parsed := net.ParseIP(value)
	if parsed == nil {
		return ""
	}
	return parsed.String()
}

func maxBytes(n int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Only net/http's own writer can close the connection of a client
			// that sends too much, rather than read the rest of its body.
			limited := w
			if observed, ok := w.(*observedResponse); ok {
				limited = observed.Unwrap()
			}
			r.Body = http.MaxBytesReader(limited, r.Body, n)
			next.ServeHTTP(w, r)
		})
	}
}
