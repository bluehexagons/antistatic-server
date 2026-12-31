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
	"net/netip"
	"path"
	"slices"
	"strconv"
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

var trustedProxyRanges []netip.Prefix

var (
	headerCORSOrigin       = []string{"*"}
	headerCORSMethods      = []string{"GET, HEAD, PUT, POST, DELETE, OPTIONS"}
	headerCORSAllowHeaders = []string{"Authorization, Content-Type, X-Request-ID"}
	headerCORSExpose       = []string{"Retry-After, X-Request-ID"}
	headerCORSMaxAge       = []string{"3600"}
	headerHSTS             = []string{"max-age=31536000"}
	headerNoSniff          = []string{"nosniff"}
	headerFrameDeny        = []string{"DENY"}
	headerNoReferrer       = []string{"no-referrer"}
	headerNoIndex          = []string{"noindex, nofollow"}
	headerNoStore          = []string{"no-store"}
	headerCSPLanding       = []string{"default-src 'none'; style-src 'self'; img-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'"}
	headerCSPDefault       = []string{"default-src 'none'"}
	headerCORPSameOrigin   = []string{"same-origin"}
	headerCOOPSameOrigin   = []string{"same-origin"}
	headerCSPAdmin         = []string{"default-src 'none'; style-src 'self'; img-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"}
	headerJSONUTF8         = []string{"application/json; charset=utf-8"}
	headerJSON             = []string{"application/json"}
)

// newHTTPHandler wraps the application in the middleware shared by every
// listener that serves it. Headers go outside the limiter so its rejections
// carry them too; without CORS headers a browser client cannot read a 429.
// Traffic goes outside everything, so that it counts every answer.
func newHTTPHandler(app http.Handler, limiter *rateLimiter, traffic *httpTraffic) http.Handler {
	inner := securityHeaders(
		limiter.middleware(
			maxBytes(maxRequestBytes)(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
					defer cancel()
					if ids := w.Header()["X-Request-Id"]; len(ids) > 0 {
						ctx = context.WithValue(ctx, requestIDKey, ids[0])
					}
					app.ServeHTTP(w, r.WithContext(ctx))
				}),
			),
		),
	)
	return traffic.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var requestID string
		if values := r.Header["X-Request-Id"]; len(values) > 0 {
			requestID = values[0]
		}
		if !validRequestID(requestID) {
			requestID = generateRequestID()
		}
		w.Header()["X-Request-Id"] = []string{requestID}
		inner.ServeHTTP(w, r)
	}))
}

func generateRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	var dst [16]byte
	hex.Encode(dst[:], b[:])
	return string(dst[:])
}

func requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var requestID string
		if values := r.Header["X-Request-Id"]; len(values) > 0 {
			requestID = values[0]
		}
		if !validRequestID(requestID) {
			requestID = generateRequestID()
		}
		w.Header()["X-Request-Id"] = []string{requestID}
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
	if trustProxy {
		if remote, _, ok := remoteAddr(r); ok && isTrustedProxyAddr(remote) {
			forwarded := r.Header["X-Forwarded-Proto"]
			return len(forwarded) == 1 && strings.EqualFold(strings.TrimSpace(forwarded[0]), "https")
		}
	}
	return r.TLS != nil
}

func isAdminPath(p string) bool {
	return p == "/admin" || strings.HasPrefix(p, "/admin/")
}

func cleanURLPath(p string) string {
	if len(p) == 0 || p[0] != '/' {
		return path.Clean("/" + p)
	}
	if p == "/" {
		return "/"
	}
	if p[len(p)-1] == '/' {
		return path.Clean(p)
	}
	for i := 1; i < len(p); i++ {
		if p[i-1] == '/' && (p[i] == '/' || p[i] == '.') {
			return path.Clean(p)
		}
	}
	return p
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cleanPath := cleanURLPath(r.URL.Path)
		// ServeMux unescapes individual segments. A decoded dot or slash
		// inside one can make path.Clean lose the admin prefix.
		adminRequest := isAdminPath(r.URL.Path) || isAdminPath(cleanPath)
		ingestionRequest := isIngestionPath(cleanPath)
		h := w.Header()
		if !adminRequest && !ingestionRequest {
			h["Access-Control-Allow-Origin"] = headerCORSOrigin
			h["Access-Control-Allow-Methods"] = headerCORSMethods
			h["Access-Control-Allow-Headers"] = headerCORSAllowHeaders
			h["Access-Control-Expose-Headers"] = headerCORSExpose
			h["Access-Control-Max-Age"] = headerCORSMaxAge
		}
		// A server operator may not control other hosts below this one.
		if requestIsHTTPS(r) {
			h["Strict-Transport-Security"] = headerHSTS
		}
		h["X-Content-Type-Options"] = headerNoSniff
		h["X-Frame-Options"] = headerFrameDeny
		h["Referrer-Policy"] = headerNoReferrer
		h["X-Robots-Tag"] = headerNoIndex
		if adminRequest {
			adminHeaders(h)
		} else if cleanPath == "/" {
			h["Content-Security-Policy"] = headerCSPLanding
		} else {
			h["Content-Security-Policy"] = headerCSPDefault
		}

		if r.Method == http.MethodOptions && !adminRequest && !ingestionRequest {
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

func isIngestionPath(p string) bool {
	switch p {
	case apiPrefix + "/reports/crash",
		apiPrefix + "/reports/feedback",
		apiPrefix + "/metrics/gameplay",
		apiPrefix + "/metrics/performance":
		return true
	default:
		return false
	}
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
	shards        [rateLimiterShardCount]rateLimiterShard
	seed          maphash.Seed
	rate          float64
	burst         float64
	ratePerSecond float64
	interval      time.Duration
	metrics       *serverMetrics
	stop          chan struct{}
	stopOnce      sync.Once
	cleanupWG     sync.WaitGroup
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
		seed:          maphash.MakeSeed(),
		rate:          float64(rate),
		burst:         float64(burst),
		ratePerSecond: float64(rate) / interval.Seconds(),
		interval:      interval,
		stop:          make(chan struct{}),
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
	refill := now.Sub(b.lastSeen).Seconds() * rl.ratePerSecond
	return min(rl.burst, b.tokens+refill)
}

// ipv6ClientPrefix is how much of an IPv6 address identifies one client. A /56
// is the least that providers are advised to give each home. Counting by /64
// instead would make 65,536 clients out of the /48 that comes with a free tunnel,
// enough to hold every tag lease and lobby on the server.
const ipv6ClientPrefix = 56

func parseCanonicalAddr(ip string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func rateLimitKeyAppend(dst []byte, addr netip.Addr) []byte {
	addr = addr.Unmap()
	if addr.Is4() || addr.IsLoopback() {
		return addr.AppendTo(dst)
	}
	return netip.PrefixFrom(addr, ipv6ClientPrefix).Masked().AppendTo(dst)
}

// rateLimitKey canonicalizes IPv4/IPv4-mapped addresses and aggregates
// non-loopback IPv6 addresses to their client prefix so one allocation cannot
// fan out across unlimited rate-limit buckets or shard slots.
func rateLimitKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil || addr.Zone() != "" {
		return ip
	}
	if addr.Is4() {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is4() || addr.IsLoopback() {
		return addr.String()
	}
	var buf [48]byte
	return string(netip.PrefixFrom(addr, ipv6ClientPrefix).Masked().AppendTo(buf[:0]))
}

// allow spends one of an address's tokens.
func (rl *rateLimiter) allow(ip string) bool {
	if addr, ok := parseCanonicalAddr(ip); ok {
		return rl.allowAddr(addr)
	}
	return rl.allowKey(ip)
}

func (rl *rateLimiter) allowAddr(addr netip.Addr) bool {
	var buf [48]byte
	key := rateLimitKeyAppend(buf[:0], addr)
	shard := &rl.shards[maphash.Bytes(rl.seed, key)%rateLimiterShardCount]
	shard.mu.Lock()
	defer shard.mu.Unlock()

	now := time.Now()
	b, exists := shard.clients[string(key)]
	if !exists {
		if len(shard.clients) >= maxRateLimitClientsPerShard {
			rl.evictRefilledLocked(shard, now)
			if len(shard.clients) >= maxRateLimitClientsPerShard {
				return false
			}
		}
		shard.clients[string(key)] = &bucket{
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
		addr, _, ok := getClientAddr(r)
		// Local health monitors connect directly, without a forwarded identity.
		// Keep this exception out of getClientIP so application endpoints never
		// treat a proxy's address as the identity of one of its clients.
		if !ok && (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/health" &&
			len(r.Header["X-Forwarded-For"]) == 0 && len(r.Header["X-Real-Ip"]) == 0 {
			if remote, _, remoteOK := remoteAddr(r); remoteOK && remote.IsLoopback() {
				addr, ok = remote, true
			}
		}
		if !ok {
			nameRoute(w, routeRejected)
			if rl.metrics != nil {
				rl.metrics.recordHTTPError("Unable to determine client IP", http.StatusBadRequest)
			}
			http.Error(w, "Unable to determine client IP", http.StatusBadRequest)
			return
		}
		if !rl.allowAddr(addr) {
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
	ranges := make([]netip.Prefix, 0, len(parts))
	for _, part := range parts {
		cidr := strings.TrimSpace(part)
		if cidr == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return fmt.Errorf("parse trusted proxy CIDR %q: %w", cidr, err)
		}
		if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		ranges = append(ranges, prefix.Masked())
	}

	if len(ranges) == 0 {
		return errors.New("trusted proxy CIDR list was empty")
	}

	trustedProxyRanges = ranges
	return nil
}

func remoteAddr(r *http.Request) (netip.Addr, string, bool) {
	raw := r.RemoteAddr
	if ap, err := netip.ParseAddrPort(raw); err == nil {
		addr := ap.Addr()
		if addr.Zone() != "" {
			return netip.Addr{}, "", false
		}
		if addr.Is4() {
			if host, _, ok := strings.Cut(raw, ":"); ok {
				return addr, host, true
			}
		}
		return addr.Unmap(), "", true
	}
	host, _, err := net.SplitHostPort(raw)
	if err != nil {
		host = raw
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, "", false
	}
	if addr.Is4() {
		return addr, host, true
	}
	return addr.Unmap(), "", true
}

func remoteIP(r *http.Request) string {
	addr, canonical, ok := remoteAddr(r)
	if !ok {
		return ""
	}
	if canonical != "" {
		return canonical
	}
	return addr.String()
}

func isTrustedProxyAddr(addr netip.Addr) bool {
	for _, network := range trustedProxyRanges {
		if network.Contains(addr) {
			return true
		}
	}
	return false
}

func getClientAddr(r *http.Request) (netip.Addr, string, bool) {
	remote, remoteCanonical, ok := remoteAddr(r)
	if !ok {
		return netip.Addr{}, "", false
	}

	if trustProxy && isTrustedProxyAddr(remote) {
		forwardedValues := r.Header["X-Forwarded-For"]
		realValues := r.Header["X-Real-Ip"]
		forwarded, forwardedCanonical, forwardedOK := forwardedClientAddr(forwardedValues)
		real, realCanonical, realOK := forwardedClientAddr(realValues)
		if (len(forwardedValues) > 0 && !forwardedOK) || (len(realValues) > 0 && !realOK) {
			return netip.Addr{}, "", false
		}
		if forwardedOK && realOK && real != forwarded {
			return netip.Addr{}, "", false
		}
		if forwardedOK {
			return forwarded, forwardedCanonical, true
		}
		if realOK {
			return real, realCanonical, true
		}

		// The proxy address is not a client identity. Falling back to it would
		// group unrelated users into the same rate-limit and private-endpoint
		// visibility cohort.
		return netip.Addr{}, "", false
	}

	return remote, remoteCanonical, true
}

func getClientIP(r *http.Request) string {
	addr, canonical, ok := getClientAddr(r)
	if !ok {
		return ""
	}
	if canonical != "" {
		return canonical
	}
	return addr.String()
}

func forwardedClientAddr(values []string) (netip.Addr, string, bool) {
	if len(values) != 1 {
		return netip.Addr{}, "", false
	}
	value := strings.TrimSpace(values[0])
	if value == "" || strings.IndexByte(value, ',') >= 0 {
		return netip.Addr{}, "", false
	}
	addr, err := netip.ParseAddr(value)
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, "", false
	}
	if addr.Is4() {
		return addr, value, true
	}
	return addr.Unmap(), "", true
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
