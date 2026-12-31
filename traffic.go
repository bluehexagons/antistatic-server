package main

import (
	"cmp"
	"container/list"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Traffic statistics are for the admin pages. They stay in memory, within these
// limits, and leave out addresses, query strings and request bodies.
const trafficMinutes = 60
const trafficHours = activityWindowDays * 24
const maxMissingURLs = 500
const maxErrorCauses = 200
const maxRecordedURLLength = 200
const maxErrorMessageLength = 160

// responseTimeBounds are the upper limits of the response time histogram. Its
// last count has no limit.
var responseTimeBounds = [...]time.Duration{
	time.Millisecond, 2 * time.Millisecond, 5 * time.Millisecond, 10 * time.Millisecond,
	25 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond, 250 * time.Millisecond,
	500 * time.Millisecond, time.Second, 2500 * time.Millisecond, 5 * time.Second,
	10 * time.Second, 15 * time.Second,
}

type trafficBucket struct {
	Start        time.Time
	Requests     int64
	ClientErrors int64
	ServerErrors int64
	NotFound     int64
	RateLimited  int64
}

func (b trafficBucket) Errors() int64 {
	return b.ClientErrors + b.ServerErrors
}

func (b *trafficBucket) add(other trafficBucket) {
	b.Requests += other.Requests
	b.ClientErrors += other.ClientErrors
	b.ServerErrors += other.ServerErrors
	b.NotFound += other.NotFound
	b.RateLimited += other.RateLimited
}

func (b *trafficBucket) count(status int) {
	b.Requests++
	switch {
	case status >= 500:
		b.ServerErrors++
	case status >= 400:
		b.ClientErrors++
	}
	switch status {
	case http.StatusNotFound:
		b.NotFound++
	case http.StatusTooManyRequests:
		b.RateLimited++
	}
}

// ringIndex is the slot of the period starting at start in a ring that covers
// the most recent periods.
func ringIndex(start time.Time, period time.Duration, length int) int {
	index := int(start.Unix() / int64(period/time.Second) % int64(length))
	if index < 0 {
		index += length
	}
	return index
}

func countTraffic(ring []trafficBucket, period time.Duration, now time.Time, status int) {
	start := now.UTC().Truncate(period)
	bucket := &ring[ringIndex(start, period, len(ring))]
	if !bucket.Start.Equal(start) {
		*bucket = trafficBucket{Start: start}
	}
	bucket.count(status)
}

// recentTraffic copies the latest count periods of a ring in time order, ending
// with the current period.
func recentTrafficCount(ring []trafficBucket, period time.Duration, now time.Time, count int) []trafficBucket {
	if count <= 0 {
		return nil
	}
	if count > len(ring) {
		count = len(ring)
	}
	recent := make([]trafficBucket, count)
	first := now.UTC().Truncate(period).Add(-time.Duration(count-1) * period)
	idx := ringIndex(first, period, len(ring))
	for i := range recent {
		start := first.Add(time.Duration(i) * period)
		if bucket := ring[idx]; bucket.Start.Equal(start) {
			recent[i] = bucket
		} else {
			recent[i].Start = start
		}
		idx++
		if idx == len(ring) {
			idx = 0
		}
	}
	return recent
}

// recentTraffic copies a ring in time order, ending with the current period.
func recentTraffic(ring []trafficBucket, period time.Duration, now time.Time) []trafficBucket {
	return recentTrafficCount(ring, period, now, len(ring))
}

// tally counts events by key. A full tally makes room by forgetting the key
// that has gone longest without an event.
type tally[K comparable] struct {
	entries   map[K]*list.Element
	order     list.List // Latest event first.
	forgotten int64
}

type tallyEntry[K comparable] struct {
	Key         K
	Count       int64
	First, Last time.Time
}

func (t *tally[K]) add(key K, limit int, now time.Time) {
	if element := t.entries[key]; element != nil {
		entry := element.Value.(*tallyEntry[K])
		entry.Count++
		entry.Last = now
		t.order.MoveToFront(element)
		return
	}
	if t.entries == nil {
		t.entries = make(map[K]*list.Element)
	}
	if len(t.entries) >= limit {
		delete(t.entries, t.order.Remove(t.order.Back()).(*tallyEntry[K]).Key)
		t.forgotten++
	}
	t.entries[key] = t.order.PushFront(&tallyEntry[K]{Key: key, Count: 1, First: now, Last: now})
}

// latest copies the entries, starting with the one that had the latest event.
func (t *tally[K]) latest() []tallyEntry[K] {
	entries := make([]tallyEntry[K], 0, len(t.entries))
	for element := t.order.Front(); element != nil; element = element.Next() {
		entries = append(entries, *element.Value.(*tallyEntry[K]))
	}
	return entries
}

type routeKey struct {
	Method, Route string
}

type routeStats struct {
	bucket  trafficBucket
	slowest time.Duration
	times   [len(responseTimeBounds) + 1]int64
}

type missingURL struct {
	Method, URL string
}

type errorCause struct {
	Status                 int
	Method, Route, Message string
}

type httpTraffic struct {
	mu      sync.Mutex
	minutes [trafficMinutes]trafficBucket
	hours   [trafficHours]trafficBucket
	routes  map[routeKey]*routeStats
	missing tally[missingURL]
	causes  tally[errorCause]
}

// observedResponse remembers what a handler answered. The middleware between
// it and the handlers passes it on unchanged, so that they can name the route.
type observedResponse struct {
	http.ResponseWriter
	route   string
	status  int
	message []byte
	named   bool // The message is set, whatever the response says.
}

func (w *observedResponse) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *observedResponse) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *observedResponse) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	// An error without a name is a short text of its own.
	if room := maxErrorMessageLength - len(w.message); w.status >= 400 && !w.named && room > 0 {
		w.message = append(w.message, body[:min(room, len(body))]...)
	}
	return w.ResponseWriter.Write(body)
}

// Routes of requests that no handler was chosen for.
const (
	routeUnknown   = "(unknown path)"
	routeRejected  = "(rejected before routing)"
	routePreflight = "(CORS preflight)"
)

// nameRoute labels a response for the traffic statistics. A label must come
// from a fixed set, because every new one takes memory until a restart.
func nameRoute(w http.ResponseWriter, route string) {
	if observed, ok := w.(*observedResponse); ok {
		observed.route = route
	}
}

// nameError sets the message of an error that is answered with a whole page.
// Like a route, it must come from a fixed set.
func nameError(w http.ResponseWriter, message string) {
	if observed, ok := w.(*observedResponse); ok {
		observed.message, observed.named = []byte(message), true
	}
}

func (t *httpTraffic) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed := &observedResponse{ResponseWriter: w}
		started := time.Now()
		returned := false
		defer func() {
			if !returned {
				observed.status, observed.message = http.StatusInternalServerError, []byte("Handler panicked")
			}
			finished := time.Now()
			t.record(r, observed, finished, finished.Sub(started))
		}()
		next.ServeHTTP(observed, r)
		returned = true
	})
}

func (t *httpTraffic) record(r *http.Request, response *observedResponse, finished time.Time, took time.Duration) {
	status, route, method := response.status, response.route, knownMethod(r.Method)
	if status == 0 {
		status = http.StatusOK
	}
	if route == "" {
		route = routeUnknown
	}
	// Most labels are ServeMux patterns, which can start with a method and end
	// with a mark for an exact match.
	route = strings.TrimSuffix(strings.TrimPrefix(route, "GET "), "{$}")

	t.mu.Lock()
	defer t.mu.Unlock()
	key := routeKey{method, route}
	stats := t.routes[key]
	if stats == nil {
		if t.routes == nil {
			t.routes = make(map[routeKey]*routeStats)
		}
		stats = &routeStats{}
		t.routes[key] = stats
	}
	stats.bucket.count(status)
	stats.slowest = max(stats.slowest, took)
	stats.times[boundIndex(responseTimeBounds[:], took)]++

	// Monitors check health several times a minute, and operators look at these
	// very numbers. Both would hide the error rate of everything else on a quiet
	// server.
	watching := route == "/health" || route == "/health.html" || strings.HasPrefix(route, "/admin")
	if status >= 400 || !watching {
		countTraffic(t.minutes[:], time.Minute, finished, status)
		countTraffic(t.hours[:], time.Hour, finished, status)
	}
	if status >= 400 {
		t.causes.add(errorCause{status, method, route, errorMessage(response.message)}, maxErrorCauses, finished)
	}
	if status == http.StatusNotFound {
		url := route
		if !strings.Contains(route, "{") {
			url = missingPath(r)
		}
		t.missing.add(missingURL{method, url}, maxMissingURLs, finished)
	}
}

// errorMessage is the text of an error response, or the code of a JSON one.
func errorMessage(body []byte) string {
	message := strings.ToValidUTF8(strings.TrimSpace(string(body)), "")
	if code, ok := strings.CutPrefix(message, `{"error":"`); ok {
		message, _, _ = strings.Cut(code, `"`)
	}
	return message
}

// knownMethod keeps invented methods from adding routes without limit.
func knownMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	}
	return "OTHER"
}

// missingPath is the requested path in its printable encoded form. Lobby keys
// and ticket IDs are left out, along with the ports that 0.9 clients put after
// them, which also gathers the requests of those clients into a few entries.
func missingPath(r *http.Request) string {
	segments := strings.Split(r.URL.EscapedPath(), "/")
	for i := 1; i < len(segments); i++ {
		if segments[i] == "" {
			continue
		}
		placeholder := ""
		switch segments[i-1] {
		case "lobby", "lobbies":
			placeholder = "{key}"
		case "matchmaking":
			placeholder = "{ticket}"
		default:
			continue
		}
		segments[i] = placeholder
		if i+1 < len(segments) && segments[i+1] != "" && strings.Trim(segments[i+1], "0123456789") == "" {
			segments[i+1] = "{port}"
		}
	}
	path := strings.Join(segments, "/")
	if path == "" {
		return "(no path)"
	}
	if len(path) > maxRecordedURLLength {
		return path[:maxRecordedURLLength] + "…"
	}
	return path
}

// boundIndex is the histogram count that a duration belongs to.
func boundIndex(bounds []time.Duration, value time.Duration) int {
	index, _ := slices.BinarySearch(bounds, value)
	return index
}

// boundQuantile returns the shortest limit that holds at least the given share
// of a histogram. The boolean is false when the share lies beyond every limit,
// or when nothing was counted.
func boundQuantile(bounds []time.Duration, counts []int64, share float64) (time.Duration, bool) {
	var total int64
	for _, count := range counts {
		total += count
	}
	var reached int64
	for i, bound := range bounds {
		reached += counts[i]
		if reached > 0 && float64(reached) >= share*float64(total) {
			return bound, true
		}
	}
	return 0, false
}

type routeSummary struct {
	routeKey
	trafficBucket
	Slowest time.Duration
	Times   [len(responseTimeBounds) + 1]int64
}

type trafficSnapshot struct {
	Minutes, Hours   []trafficBucket
	Routes           []routeSummary
	Causes           []tallyEntry[errorCause]
	Missing          []tallyEntry[missingURL]
	ForgottenCauses  int64
	ForgottenMissing int64
}

func (t *httpTraffic) overviewBuckets(now time.Time) (minutes, hours []trafficBucket) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return recentTrafficCount(t.minutes[:], time.Minute, now, trafficMinutes),
		recentTrafficCount(t.hours[:], time.Hour, now, 24)
}

func (t *httpTraffic) snapshot(now time.Time) trafficSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	snapshot := trafficSnapshot{
		Minutes: recentTraffic(t.minutes[:], time.Minute, now),
		Hours:   recentTraffic(t.hours[:], time.Hour, now),
		Causes:  t.causes.latest(), ForgottenCauses: t.causes.forgotten,
		Missing: t.missing.latest(), ForgottenMissing: t.missing.forgotten,
	}
	for key, stats := range t.routes {
		snapshot.Routes = append(snapshot.Routes, routeSummary{
			routeKey: key, trafficBucket: stats.bucket, Slowest: stats.slowest, Times: stats.times,
		})
	}
	slices.SortFunc(snapshot.Routes, func(a, b routeSummary) int {
		return cmp.Or(
			cmp.Compare(b.Requests, a.Requests),
			cmp.Compare(a.Route, b.Route),
			cmp.Compare(a.Method, b.Method),
		)
	})
	return snapshot
}
