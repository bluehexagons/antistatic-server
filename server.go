package main

import (
	"bytes"
	"container/list"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var jsonEncodeOptions = json.DefaultOptionsV1()

var jsonBufferPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 1024))
	},
}

// writeJSONResponse encodes value into a pooled buffer before writing status
// and headers, avoiding intermediate byte-slice clones and failing cleanly
// before writing if encoding ever errors.
func writeJSONResponse(w http.ResponseWriter, status int, contentType []string, value any, trimNewline bool) error {
	buf := jsonBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 64<<10 {
			jsonBufferPool.Put(buf)
		}
	}()
	if err := jsonv2.MarshalWrite(buf, value, jsonEncodeOptions); err != nil {
		return err
	}
	if !trimNewline {
		buf.WriteByte('\n')
	}
	w.Header()["Content-Type"] = contentType
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
	return nil
}

const maxPathLength = 512
const maxLobbies = 10000
const lobbyCapacitySweepInterval = time.Second

const recentErrorCap = 20
const activityWindowDays = 14
const activityBucketCount = activityWindowDays * 24
const activityPrivacyThreshold = 3
const activityHourCount = 24
const activityBucketDuration = time.Hour
const healthTimestampPrecision = 15 * time.Minute

func lobbyStorageKey(version, key string) string {
	return version + "|" + key
}

var serverVersion = resolveServerVersion()
var serverStartTime = time.Now()

func resolveServerVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" {
		return "unknown"
	}
	return normalizeServerVersion(info.Main.Version)
}

func normalizeServerVersion(version string) string {
	if len(version) > 1 && version[0] == 'v' && version[1] >= '0' && version[1] <= '9' {
		return version[1:]
	}
	return version
}

type recentError struct {
	Time   time.Time `json:"time"`
	Code   string    `json:"code"`
	Status int       `json:"status"`
}

type recentGameError struct {
	Time     time.Time `json:"time"`
	Code     string    `json:"code"`
	ReportID string    `json:"-"`
}

// queueWaitBounds are the upper limits of the queue time histogram. Its last
// count has no limit.
var queueWaitBounds = [...]time.Duration{
	5 * time.Second, 10 * time.Second, 15 * time.Second, 20 * time.Second, 30 * time.Second,
	45 * time.Second, time.Minute, 90 * time.Second, 2 * time.Minute, 3 * time.Minute,
	5 * time.Minute, 10 * time.Minute,
}

type queueWaits [len(queueWaitBounds) + 1]int64

type activityBucket struct {
	Start              time.Time
	Attempts           int64
	Matches            int64
	MatchWaitTotal     int64
	MatchSuccesses     int64
	MatchFailures      int64
	QueueCancellations int64
	QueueExpirations   int64
	Matched            queueWaits // Players by how long they searched for a match.
	Unmatched          queueWaits // Players by how long they searched in vain.
	Reports            [len(gameReportEvents)]int64
}

func (b *activityBucket) add(other activityBucket) {
	b.Attempts += other.Attempts
	b.Matches += other.Matches
	b.MatchWaitTotal += other.MatchWaitTotal
	b.MatchSuccesses += other.MatchSuccesses
	b.MatchFailures += other.MatchFailures
	b.QueueCancellations += other.QueueCancellations
	b.QueueExpirations += other.QueueExpirations
	for i := range b.Matched {
		b.Matched[i] += other.Matched[i]
		b.Unmatched[i] += other.Unmatched[i]
	}
	for i := range b.Reports {
		b.Reports[i] += other.Reports[i]
	}
}

func (w queueWaits) total() int64 {
	var total int64
	for _, count := range w {
		total += count
	}
	return total
}

type activityHour struct {
	HourUTC            int   `json:"hour_utc"`
	Attempts           int64 `json:"attempts,omitempty"`
	Matches            int64 `json:"matches,omitempty"`
	MatchSuccesses     int64 `json:"match_successes,omitempty"`
	MatchFailures      int64 `json:"match_failures,omitempty"`
	QueueCancellations int64 `json:"queue_cancellations,omitempty"`
	QueueExpirations   int64 `json:"queue_expirations,omitempty"`
	AverageMatchWaitMs int64 `json:"average_match_wait_ms,omitempty"`
	Suppressed         bool  `json:"suppressed,omitempty"`
}

type activitySummary struct {
	WindowDays int            `json:"window_days"`
	Timezone   string         `json:"timezone"`
	Hours      []activityHour `json:"hours"`
}

type serverMetrics struct {
	lobbiesCreated     atomic.Int64
	successfulMatches  atomic.Int64
	queueAttempts      atomic.Int64
	matchSuccesses     atomic.Int64
	matchFailures      atomic.Int64
	queueCancellations atomic.Int64
	queueExpirations   atomic.Int64
	httpErrors         atomic.Int64
	gameErrors         atomic.Int64

	recentMu         sync.Mutex
	recentHTTPErrors []recentError
	recentGameErrors []recentGameError

	activityMu      sync.Mutex
	activity        [activityBucketCount]activityBucket
	activityUnsaved bool

	traffic httpTraffic
}

func (m *serverMetrics) recordLobbyCreated() {
	m.lobbiesCreated.Add(1)
}

func (m *serverMetrics) recordSuccessfulMatch() {
	m.successfulMatches.Add(1)
}

func normalizeMetricCode(message string) string {
	var b strings.Builder
	lastSeparator := false
	for _, c := range strings.ToLower(message) {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
			lastSeparator = false
		case !lastSeparator:
			b.WriteByte('_')
			lastSeparator = true
		}
		if b.Len() >= 64 {
			break
		}
	}
	return strings.Trim(b.String(), "_")
}

func healthTime(t time.Time) time.Time {
	return t.UTC().Truncate(healthTimestampPrecision)
}

func (m *serverMetrics) recordHTTPError(msg string, status int) {
	m.httpErrors.Add(1)
	entry := recentError{
		Time:   healthTime(time.Now()),
		Code:   normalizeMetricCode(msg),
		Status: status,
	}
	m.recentMu.Lock()
	if len(m.recentHTTPErrors) >= recentErrorCap {
		copy(m.recentHTTPErrors, m.recentHTTPErrors[1:])
		m.recentHTTPErrors[len(m.recentHTTPErrors)-1] = entry
	} else {
		m.recentHTTPErrors = append(m.recentHTTPErrors, entry)
	}
	m.recentMu.Unlock()
}

func (m *serverMetrics) recordGameError(msg string) {
	m.recordGameErrorWithReportID(msg, "")
}

func (m *serverMetrics) recordGameErrorWithReportID(msg, reportID string) {
	m.gameErrors.Add(1)
	entry := recentGameError{
		Time:     healthTime(time.Now()),
		Code:     normalizeMetricCode(msg),
		ReportID: reportID,
	}
	m.recentMu.Lock()
	if len(m.recentGameErrors) >= recentErrorCap {
		copy(m.recentGameErrors, m.recentGameErrors[1:])
		m.recentGameErrors[len(m.recentGameErrors)-1] = entry
	} else {
		m.recentGameErrors = append(m.recentGameErrors, entry)
	}
	m.recentMu.Unlock()
}

// recordError is retained as the single response-error entry point. Anything
// the client can correct is an HTTP error; 5xx responses are server/game
// failures. Neither category stores request paths or other user input.
func (m *serverMetrics) recordError(msg string, status int) {
	if status >= 500 {
		m.recordGameError(msg)
	} else {
		m.recordHTTPError(msg, status)
	}
}

func (m *serverMetrics) snapshotRecentErrors() ([]recentError, []recentGameError) {
	m.recentMu.Lock()
	defer m.recentMu.Unlock()
	var httpErrors []recentError
	if len(m.recentHTTPErrors) > 0 {
		httpErrors = append([]recentError(nil), m.recentHTTPErrors...)
	}
	var gameErrors []recentGameError
	if len(m.recentGameErrors) > 0 {
		gameErrors = append([]recentGameError(nil), m.recentGameErrors...)
	}
	return httpErrors, gameErrors
}

func (m *serverMetrics) activityIndex(start time.Time) int {
	return ringIndex(start, activityBucketDuration, activityBucketCount)
}

func (m *serverMetrics) activityBucketLocked(now time.Time) *activityBucket {
	start := now.UTC().Truncate(activityBucketDuration)
	index := m.activityIndex(start)
	bucket := &m.activity[index]
	if !bucket.Start.Equal(start) {
		*bucket = activityBucket{Start: start}
	}
	m.activityUnsaved = true // Callers are about to count something.
	return bucket
}

func (m *serverMetrics) recordMatchmakingAttempt(now time.Time) {
	m.queueAttempts.Add(1)
	m.activityMu.Lock()
	m.activityBucketLocked(now).Attempts++
	m.activityMu.Unlock()
}

func (m *serverMetrics) recordMatchmakingMatch(now time.Time, wait time.Duration) {
	m.activityMu.Lock()
	bucket := m.activityBucketLocked(now)
	bucket.Matches++
	bucket.MatchWaitTotal += max(0, wait.Milliseconds())
	m.activityMu.Unlock()
}

// recordSearches counts players whose search ended by how long it lasted.
func (m *serverMetrics) recordSearches(now time.Time, matched bool, waits ...time.Duration) {
	m.activityMu.Lock()
	defer m.activityMu.Unlock()
	bucket := m.activityBucketLocked(now)
	counts := &bucket.Unmatched
	if matched {
		counts = &bucket.Matched
	}
	for _, wait := range waits {
		counts[boundIndex(queueWaitBounds[:], wait)]++
	}
}

func (m *serverMetrics) recordMatchmakingOutcome(now time.Time, event string) {
	m.activityMu.Lock()
	defer m.activityMu.Unlock()
	bucket := m.activityBucketLocked(now)
	if index := gameReportEventIndex(event); index >= 0 {
		bucket.Reports[index]++
	}
	switch event {
	case "match_connected":
		m.matchSuccesses.Add(1)
		bucket.MatchSuccesses++
	case "match_connect_failed", "match_handshake_failed":
		m.matchFailures.Add(1)
		bucket.MatchFailures++
	}
}

func (m *serverMetrics) recordQueueCancellation(now time.Time) {
	m.queueCancellations.Add(1)
	m.activityMu.Lock()
	m.activityBucketLocked(now).QueueCancellations++
	m.activityMu.Unlock()
}

func (m *serverMetrics) recordQueueExpiration(now time.Time) {
	m.queueExpirations.Add(1)
	m.activityMu.Lock()
	m.activityBucketLocked(now).QueueExpirations++
	m.activityMu.Unlock()
}

// recentActivity copies the hourly activity in time order, ending with the
// current hour.
func (m *serverMetrics) recentActivity(now time.Time) []activityBucket {
	return m.recentActivityHours(now, activityBucketCount)
}

func (m *serverMetrics) recentActivityHours(now time.Time, count int) []activityBucket {
	if count <= 0 {
		return nil
	}
	if count > activityBucketCount {
		count = activityBucketCount
	}
	recent := make([]activityBucket, count)
	first := now.UTC().Truncate(activityBucketDuration).Add(-time.Duration(count-1) * activityBucketDuration)
	idx := m.activityIndex(first)
	m.activityMu.Lock()
	for i := range recent {
		start := first.Add(time.Duration(i) * activityBucketDuration)
		if bucket := &m.activity[idx]; bucket.Start.Equal(start) {
			recent[i] = *bucket
		} else {
			recent[i].Start = start
		}
		idx++
		if idx == activityBucketCount {
			idx = 0
		}
	}
	m.activityMu.Unlock()
	return recent
}

// activityByHour combines activity from the same hour of different UTC days.
func activityByHour(buckets []activityBucket) [activityHourCount]activityBucket {
	var hours [activityHourCount]activityBucket
	for _, bucket := range buckets {
		hours[bucket.Start.Hour()].add(bucket)
	}
	return hours
}

type activityHourTotals struct {
	Attempts           int64
	Matches            int64
	MatchWaitTotal     int64
	MatchSuccesses     int64
	MatchFailures      int64
	QueueCancellations int64
	QueueExpirations   int64
}

// snapshotActivity is the public summary, which hides hours with few players.
func (m *serverMetrics) snapshotActivity(now time.Time) activitySummary {
	first := now.UTC().Truncate(activityBucketDuration).Add(-(activityBucketCount - 1) * activityBucketDuration)
	idx := m.activityIndex(first)
	hour := first.Hour()
	var byHour [activityHourCount]activityHourTotals

	m.activityMu.Lock()
	for i := range activityBucketCount {
		start := first.Add(time.Duration(i) * activityBucketDuration)
		if bucket := &m.activity[idx]; bucket.Start.Equal(start) {
			totals := &byHour[hour]
			totals.Attempts += bucket.Attempts
			totals.Matches += bucket.Matches
			totals.MatchWaitTotal += bucket.MatchWaitTotal
			totals.MatchSuccesses += bucket.MatchSuccesses
			totals.MatchFailures += bucket.MatchFailures
			totals.QueueCancellations += bucket.QueueCancellations
			totals.QueueExpirations += bucket.QueueExpirations
		}
		idx++
		if idx == activityBucketCount {
			idx = 0
		}
		hour++
		if hour == activityHourCount {
			hour = 0
		}
	}
	m.activityMu.Unlock()

	hours := make([]activityHour, activityHourCount)
	for h := range activityHourCount {
		bucket := byHour[h]
		entry := activityHour{HourUTC: h}
		if bucket.Attempts < activityPrivacyThreshold {
			entry.Suppressed = bucket.Attempts > 0
		} else {
			entry.Attempts = bucket.Attempts
			entry.Matches = bucket.Matches
			entry.MatchSuccesses = bucket.MatchSuccesses
			entry.MatchFailures = bucket.MatchFailures
			entry.QueueCancellations = bucket.QueueCancellations
			entry.QueueExpirations = bucket.QueueExpirations
			if bucket.Matches > 0 {
				entry.AverageMatchWaitMs = bucket.MatchWaitTotal / bucket.Matches
			}
		}
		hours[h] = entry
	}
	return activitySummary{WindowDays: activityWindowDays, Timezone: "UTC", Hours: hours}
}

type lobbyHandler struct {
	Config               Config
	Mu                   sync.RWMutex
	Lobbies              map[string]*Lobby
	lastLobbySweep       time.Time
	Tickets              map[string]*MatchmakingTicket
	reportTickets        list.List // Report-only tickets, longest retained first.
	Waiting              map[matchmakingPool]map[string]*MatchmakingTicket
	waitingBuilds        map[matchmakingSearch]map[matchmakingPool]struct{} // The pools in Waiting by queue.
	Matches              map[string]*Match
	Queues               map[matchmakingPool]*MatchmakingQueue
	queueOrder           list.List // Matchmaking queues ordered by lastActive, oldest first.
	TagLeases            map[string]*MatchmakingTagLease
	tagLeaseCounts       map[string]int
	Generations          map[[32]byte]*matchmakingGeneration
	lastMatchmakingSweep time.Time
	lastTagLeaseSweep    time.Time
	lastGenerationSweep  time.Time
	Metrics              serverMetrics
	eventsCache          eventsCache
	Ticker               *time.Ticker
	Done                 chan struct{}
	Once                 sync.Once
	StopOnce             sync.Once
	MaintainWG           sync.WaitGroup
	Store                *reportStore
	Accounts             *accountAPI
	stopping             <-chan struct{} // Closed when the process is asked to exit.
}

func newLobbyHandler(config Config) *lobbyHandler {
	return &lobbyHandler{
		Config:         config,
		Lobbies:        make(map[string]*Lobby),
		Tickets:        make(map[string]*MatchmakingTicket),
		Waiting:        make(map[matchmakingPool]map[string]*MatchmakingTicket),
		waitingBuilds:  make(map[matchmakingSearch]map[matchmakingPool]struct{}),
		Matches:        make(map[string]*Match),
		Queues:         make(map[matchmakingPool]*MatchmakingQueue),
		TagLeases:      make(map[string]*MatchmakingTagLease),
		tagLeaseCounts: make(map[string]int),
		Generations:    make(map[[32]byte]*matchmakingGeneration),
	}
}

type healthResponse struct {
	Status                  string                `json:"status"`
	StartTime               time.Time             `json:"start_time"`
	LobbyCount              int                   `json:"lobby_count"`
	TicketCount             int                   `json:"ticket_count"`
	MatchCount              int                   `json:"match_count"`
	TagLeaseCount           int                   `json:"tag_lease_count"`
	LobbiesCreated          int64                 `json:"lobbies_created"`
	SuccessfulMatches       int64                 `json:"successful_matches"`
	QueueAttemptCount       int64                 `json:"queue_attempt_count"`
	MatchSuccessCount       int64                 `json:"match_connection_success_count"`
	MatchFailureCount       int64                 `json:"match_connection_failure_count"`
	QueueCancelCount        int64                 `json:"queue_cancellation_count"`
	QueueExpireCount        int64                 `json:"queue_expiration_count"`
	HTTPErrorCount          int64                 `json:"http_error_count"`
	GameErrorCount          int64                 `json:"game_error_count"`
	RecentHTTPErrors        []recentError         `json:"http_errors,omitempty"`
	RecentGameErrors        []recentGameError     `json:"game_errors,omitempty"`
	Activity                activitySummary       `json:"activity"`
	Events                  []recurringQueueEvent `json:"events"`
	Version                 string                `json:"version"`
	AccountMatchmakingQueue string                `json:"account_matchmaking_queue,omitempty"`
}

func (h *lobbyHandler) healthResponse() healthResponse {
	h.Mu.RLock()
	lobbyCount := len(h.Lobbies)
	ticketCount := len(h.Tickets)
	matchCount := len(h.Matches)
	tagLeaseCount := len(h.TagLeases)
	hasAccounts := h.Accounts != nil
	h.Mu.RUnlock()

	now := time.Now()
	httpErrors, gameErrors := h.Metrics.snapshotRecentErrors()
	resp := healthResponse{
		Status:            "ok",
		StartTime:         serverStartTime,
		LobbyCount:        lobbyCount,
		TicketCount:       ticketCount,
		MatchCount:        matchCount,
		TagLeaseCount:     tagLeaseCount,
		LobbiesCreated:    h.Metrics.lobbiesCreated.Load(),
		SuccessfulMatches: h.Metrics.successfulMatches.Load(),
		QueueAttemptCount: h.Metrics.queueAttempts.Load(),
		MatchSuccessCount: h.Metrics.matchSuccesses.Load(),
		MatchFailureCount: h.Metrics.matchFailures.Load(),
		QueueCancelCount:  h.Metrics.queueCancellations.Load(),
		QueueExpireCount:  h.Metrics.queueExpirations.Load(),
		HTTPErrorCount:    h.Metrics.httpErrors.Load(),
		GameErrorCount:    h.Metrics.gameErrors.Load(),
		RecentHTTPErrors:  httpErrors,
		RecentGameErrors:  gameErrors,
		Activity:          h.Metrics.snapshotActivity(now),
		Events:            h.recurringEvents(now),
		Version:           serverVersion,
	}
	if hasAccounts {
		resp.AccountMatchmakingQueue = accountMatchmakingQueue
	}
	return resp
}

func (h *lobbyHandler) respondError(w http.ResponseWriter, msg string, status int) {
	h.Metrics.recordError(msg, status)
	http.Error(w, msg, status)
}

// decodeRequest decodes a coordination request body, or answers and records why
// it cannot.
func (h *lobbyHandler) decodeRequest(w http.ResponseWriter, r *http.Request, destination any) bool {
	status := decodeStrictJSON(w, r, destination)
	switch status {
	case 0:
		return true
	case http.StatusUnsupportedMediaType:
		h.respondError(w, "Content-Type must be application/json", status)
	case http.StatusRequestEntityTooLarge:
		h.respondError(w, "Request body too large", status)
	default:
		h.respondError(w, "Invalid request body", status)
	}
	return false
}

func (h *lobbyHandler) admitClient(w http.ResponseWriter, identity clientIdentity) bool {
	status, code := validateClientIdentity(w, h.Config, identity)
	if status != 0 {
		h.Metrics.recordHTTPError(code, status)
	}
	return status == 0
}

func (h *lobbyHandler) recurringEvents(now time.Time) []recurringQueueEvent {
	if !h.Config.Features.Events {
		return emptyRecurringEvents
	}
	return h.eventsCache.get(h.Config.Events, now)
}

func (h *lobbyHandler) Maintain() {
	h.Once.Do(func() {
		maintenance := time.NewTicker(tickInterval)
		h.Ticker = maintenance
		h.Done = make(chan struct{})
		h.MaintainWG.Go(func() {
			defer maintenance.Stop()
			for {
				select {
				case <-h.Done:
					return
				case <-maintenance.C:
					h.maintainAt(time.Now())
				}
			}
		})
	})
}

func (h *lobbyHandler) cleanLobbiesLocked(now time.Time) {
	h.lastLobbySweep = now
	previousCount := len(h.Lobbies)
	memberTimeout := h.Config.Timeouts.LobbyMember.Duration()
	for k, l := range h.Lobbies {
		l.Mu.Lock()
		l.cleanLocked(now, memberTimeout)
		if len(l.Members) == 0 {
			l.retired = true
			delete(h.Lobbies, k)
		}
		l.Mu.Unlock()
	}
	if expired := previousCount - len(h.Lobbies); expired > 0 {
		slog.Info("Empty lobbies expired", "count", expired)
	}
}

func (h *lobbyHandler) sweepExpired(now time.Time) {
	h.Mu.Lock()
	defer h.Mu.Unlock()
	h.cleanLobbiesLocked(now)
	h.cleanupMatchmakingLocked(now)
}

func (h *lobbyHandler) maintainAt(now time.Time) {
	h.sweepExpired(now)
	if h.Store != nil {
		h.Store.maintain(now)
		h.Store.maintainActivity(&h.Metrics, now)
	}
}

func (h *lobbyHandler) Stop() {
	h.StopOnce.Do(func() {
		if h.Done != nil {
			close(h.Done)
		}
	})
	h.MaintainWG.Wait()
	if h.Store != nil {
		if err := h.Store.saveActivity(&h.Metrics, time.Now()); err != nil {
			slog.Error("Matchmaking activity could not be saved", "error", err)
		}
	}
}

type lobbyResponse struct {
	Lobby    *LobbySnapshot `json:"lobby"`
	Endpoint Endpoint       `json:"endpoint"`
	Token    string         `json:"token,omitempty"`
}

func (h *lobbyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.Path) > maxPathLength {
		h.respondError(w, "Path too long", http.StatusRequestURITooLong)
		return
	}

	ip := getClientIP(r)
	if ip == "" {
		h.respondError(w, "Invalid remote address", http.StatusBadRequest)
		slog.Error("Request rejected: invalid remote address", "requestID", getRequestID(r))
		return
	}

	trimmed := strings.Trim(r.URL.Path, "/")
	rest, ok := strings.CutPrefix(trimmed, "api/v1/")
	if !ok {
		// Scanners probe every public host. Count them, but leave the short
		// list of recent errors to clients of this API.
		h.Metrics.httpErrors.Add(1)
		http.Error(w, "Invalid path", http.StatusNotFound)
		return
	}
	resource, afterResource, hasAfterResource := strings.Cut(rest, "/")
	if !hasAfterResource {
		h.respondError(w, "Invalid path", http.StatusNotFound)
		return
	}
	id, extra, hasExtra := strings.Cut(afterResource, "/")

	w.Header()["Cache-Control"] = headerNoStore
	switch {
	case !hasExtra && resource == "lobbies":
		nameRoute(w, apiPrefix+"/lobbies/{key}")
		if h.allowMethods(w, r, http.MethodPut, http.MethodDelete) {
			h.serveLobby(w, r, ip, id)
		}
	case !hasExtra && resource == "matchmaking":
		// Long polls wait on purpose, so they need response times of their own.
		if r.Method == http.MethodPut && parseLongPollWait(r) > 0 {
			nameRoute(w, apiPrefix+"/matchmaking/{ticket}?wait")
		} else {
			nameRoute(w, apiPrefix+"/matchmaking/{ticket}")
		}
		if h.allowMethods(w, r, http.MethodPut, http.MethodDelete) {
			h.serveMatchmaking(w, r, ip, id)
		}
	case hasExtra && resource == "matchmaking" && extra == "outcome" && h.Config.Features.MatchmakingReports:
		nameRoute(w, apiPrefix+"/matchmaking/{ticket}/outcome")
		if h.allowMethods(w, r, http.MethodPost) {
			h.serveGameReport(w, r, id)
		}
	default:
		h.respondError(w, "Invalid path", http.StatusNotFound)
	}
}

func (h *lobbyHandler) allowMethods(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	if methodAllowed(w, r, methods...) {
		return true
	}
	h.respondError(w, "Method not allowed", http.StatusMethodNotAllowed)
	return false
}

// tickInterval bounds how long expired state, and any addresses in it, outlives
// its deadline. Sweeping completely full tables takes about 25 ms.
const tickInterval = 30 * time.Second

type lobbyCheckInBody struct {
	clientIdentity
	Port           int        `json:"port"`
	LocalIPs       []string   `json:"local_ips,omitempty"`
	LocalEndpoints []Endpoint `json:"local_endpoints,omitempty"`
}

type lobbyLeaveBody struct {
	clientIdentity
	Port int `json:"port"`
}

func (h *lobbyHandler) serveLobby(w http.ResponseWriter, r *http.Request, ip, key string) {
	if !validateLobbyKey(key) {
		h.respondError(w, "Invalid lobby key", http.StatusBadRequest)
		return
	}
	var request lobbyCheckInBody
	var destination any = &request
	var leave lobbyLeaveBody
	if r.Method == http.MethodDelete {
		destination = &leave
	}
	if !h.decodeRequest(w, r, destination) {
		return
	}
	if r.Method == http.MethodDelete {
		request.clientIdentity = leave.clientIdentity
		request.Port = leave.Port
	}
	if !h.admitClient(w, request.clientIdentity) {
		return
	}
	if !validatePeerPort(request.Port) {
		h.respondError(w, "Invalid port", http.StatusBadRequest)
		return
	}
	request.LocalIPs = sanitizeLocalIPs(request.LocalIPs)
	request.LocalEndpoints = sanitizeLocalEndpoints(request.LocalEndpoints, request.LocalIPs)
	token, validAuthorization := bearerToken(r)
	if !validAuthorization {
		h.respondError(w, "Invalid authorization", http.StatusBadRequest)
		return
	}

	var response lobbyResponse
	var err error
	if r.Method == http.MethodDelete {
		err = h.leaveLobby(request.CompatibilityID, key, token)
	} else {
		response, err = h.checkInToLobby(key, ip, token, request)
	}
	switch err {
	case nil:
	case errLobbyMemberTokenMismatch:
		h.respondError(w, "Invalid lobby member token", http.StatusForbidden)
		return
	case errLobbyFull:
		h.respondError(w, "Lobby full", http.StatusServiceUnavailable)
		return
	case errLobbyCapacity:
		h.respondError(w, "Server busy", http.StatusServiceUnavailable)
		return
	default:
		h.respondError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	_ = writeJSONResponse(w, http.StatusOK, headerJSONUTF8, response, false)
}

// liveLobbyLocked drops a lobby's expired members before returning it. A lobby
// left without members is gone, whether or not a sweep has reached it yet.
func (h *lobbyHandler) liveLobbyLocked(storageKey string, now time.Time) *Lobby {
	lobby := h.Lobbies[storageKey]
	if lobby == nil {
		return nil
	}
	lobby.Mu.Lock()
	lobby.cleanLocked(now, h.Config.Timeouts.LobbyMember.Duration())
	if len(lobby.Members) == 0 {
		lobby.retired = true
		delete(h.Lobbies, storageKey)
		lobby.Mu.Unlock()
		return nil
	}
	lobby.Mu.Unlock()
	return lobby
}

func (h *lobbyHandler) checkInToLobby(key, ip, token string, request lobbyCheckInBody) (lobbyResponse, error) {
	now := time.Now()
	storageKey := lobbyStorageKey(request.CompatibilityID, key)

	// Fast path: check in to an already-live lobby under its own mutex so
	// concurrent rooms, matchmaking, and /health do not serialize on h.Mu.
	h.Mu.RLock()
	lobby := h.Lobbies[storageKey]
	memberTimeout := h.Config.Timeouts.LobbyMember.Duration()
	h.Mu.RUnlock()
	if lobby != nil {
		lobby.Mu.Lock()
		if !lobby.retired {
			lobby.cleanLocked(now, memberTimeout)
			if len(lobby.Members) > 0 {
				memberToken, err := lobby.checkInLocked(ip, request.Port, token, request.LocalIPs, request.LocalEndpoints, now)
				if err != nil {
					lobby.Mu.Unlock()
					return lobbyResponse{}, err
				}
				snapshot := lobby.snapshotForLocked(ip)
				lobby.Mu.Unlock()
				return lobbyResponse{
					Lobby:    snapshot,
					Endpoint: Endpoint{IP: ip, Port: request.Port},
					Token:    memberToken,
				}, nil
			}
		}
		lobby.Mu.Unlock()
	}

	h.Mu.Lock()
	defer h.Mu.Unlock()
	now = time.Now()
	lobby = h.liveLobbyLocked(storageKey, now)
	created := false
	if lobby == nil {
		if token != "" {
			return lobbyResponse{}, errLobbyMemberTokenMismatch
		}
		if len(h.Lobbies) >= maxLobbies && now.Sub(h.lastLobbySweep) >= lobbyCapacitySweepInterval {
			h.cleanLobbiesLocked(now)
		}
		if len(h.Lobbies) >= maxLobbies {
			return lobbyResponse{}, errLobbyCapacity
		}
		lobby = &Lobby{Key: key}
		h.Lobbies[storageKey] = lobby
		created = true
	}
	lobby.Mu.Lock()
	memberToken, err := lobby.checkInLocked(ip, request.Port, token, request.LocalIPs, request.LocalEndpoints, now)
	if err != nil {
		if created {
			lobby.retired = true
			delete(h.Lobbies, storageKey)
		}
		lobby.Mu.Unlock()
		return lobbyResponse{}, err
	}
	if created {
		h.Metrics.recordLobbyCreated()
	}
	snapshot := lobby.snapshotForLocked(ip)
	lobby.Mu.Unlock()
	return lobbyResponse{
		Lobby:    snapshot,
		Endpoint: Endpoint{IP: ip, Port: request.Port},
		Token:    memberToken,
	}, nil
}

func (h *lobbyHandler) leaveLobby(compatibilityID, key, token string) error {
	h.Mu.Lock()
	defer h.Mu.Unlock()
	storageKey := lobbyStorageKey(compatibilityID, key)
	lobby := h.Lobbies[storageKey]
	if lobby == nil {
		return nil
	}
	lobby.Mu.Lock()
	defer lobby.Mu.Unlock()
	lobby.cleanLocked(time.Now(), h.Config.Timeouts.LobbyMember.Duration())
	if len(lobby.Members) == 0 {
		lobby.retired = true
		delete(h.Lobbies, storageKey)
		return nil
	}
	if err := lobby.checkOutLocked(token); err != nil {
		return err
	}
	if len(lobby.Members) == 0 {
		lobby.retired = true
		delete(h.Lobbies, storageKey)
	}
	return nil
}
