package main

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func newTestLobbyHandler() *lobbyHandler {
	config := DefaultConfig()
	config.Service.CompatibilityID = "0.9.5"
	return newLobbyHandler(config)
}

func serveLobbyRequest(h *lobbyHandler, method, target, remoteAddr string) *httptest.ResponseRecorder {
	return serveLobbyRequestWithToken(h, method, target, remoteAddr, "")
}

func serveLobbyRequestWithToken(h *lobbyHandler, method, target, remoteAddr string, token string) *httptest.ResponseRecorder {
	return serveLobbyRequestWithBody(h, method, target, remoteAddr, token, "")
}

// serveLobbyRequestWithBody accepts the compact test tuple
// /<client_version>/lobby/<key>/<port>, then always sends the current /api/v1
// request and JSON body.
// The tuple is fixture syntax only; TestLegacyProtocolRoutesAreRemoved exercises
// the actual router boundary directly.
func serveLobbyRequestWithBody(h *lobbyHandler, method, target, remoteAddr, token, body string) *httptest.ResponseRecorder {
	rawTarget, query, _ := strings.Cut(target, "?")
	parts := strings.Split(strings.Trim(rawTarget, "/"), "/")
	if len(parts) != 4 || parts[1] != "lobby" {
		panic("invalid lobby test target: " + target)
	}
	key := parts[2]
	port, _ := strconv.Atoi(parts[3])
	payload := make(map[string]any)
	if body != "" {
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			payload = nil
		}
	}
	if payload != nil {
		payload["client_version"] = parts[0]
		payload["compatibility_id"] = h.Config.Service.CompatibilityID
		payload["port"] = port
		data, _ := json.Marshal(payload)
		body = string(data)
	}
	target = apiPrefix + "/lobbies/" + key
	if query != "" {
		target += "?" + query
	}
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.RemoteAddr = remoteAddr
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	return rec
}

func decodeLobbyResponse(t *testing.T, rec *httptest.ResponseRecorder) lobbyResponse {
	t.Helper()

	var response lobbyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("unable to decode response: %v; body=%q", err, rec.Body.String())
	}

	return response
}

func decodeHealthResponse(t *testing.T, rec *httptest.ResponseRecorder) healthResponse {
	t.Helper()

	var response healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("unable to decode health response: %v; body=%q", err, rec.Body.String())
	}

	return response
}

func TestHealthReportsStartupMetrics(t *testing.T) {
	h := newTestLobbyHandler()
	h.Metrics.recordLobbyCreated()
	h.Metrics.recordSuccessfulMatch()
	h.Metrics.recordError("test error", http.StatusInternalServerError)
	h.Metrics.recordError("Invalid path", http.StatusNotFound)

	resp := h.healthResponse()
	if resp.Status != "ok" || resp.LobbiesCreated != 1 || resp.SuccessfulMatches != 1 || resp.GameErrorCount != 1 || resp.HTTPErrorCount != 1 {
		t.Fatalf("health response = %#v, want counters to be reported", resp)
	}
	if len(resp.RecentGameErrors) != 1 || resp.RecentGameErrors[0].Code != "test_error" {
		t.Fatalf("game errors = %#v, want one anonymized game error", resp.RecentGameErrors)
	}
	if len(resp.RecentHTTPErrors) != 1 || resp.RecentHTTPErrors[0].Code != "invalid_path" {
		t.Fatalf("HTTP errors = %#v, want one anonymized HTTP error", resp.RecentHTTPErrors)
	}
}

func TestHealthDoesNotListScannedURLs(t *testing.T) {
	handler, lobby := newTestService(t)
	for _, target := range []string{"/wp-login.php", "/.env", "/api/v2/lobbies/ABC123"} {
		if got := request(handler, http.MethodGet, target).Code; got != http.StatusNotFound {
			t.Fatalf("%s = %d, want 404", target, got)
		}
	}
	if health := lobby.healthResponse(); health.HTTPErrorCount != 3 || len(health.RecentHTTPErrors) != 0 {
		t.Fatalf("health counted %d errors and listed %+v, want 3 unlisted", health.HTTPErrorCount, health.RecentHTTPErrors)
	}
	request(handler, http.MethodGet, apiPrefix+"/unknown/ABC123")
	if health := lobby.healthResponse(); health.HTTPErrorCount != 4 || len(health.RecentHTTPErrors) != 1 {
		t.Fatalf("health counted %d errors and listed %+v, want the API error listed", health.HTTPErrorCount, health.RecentHTTPErrors)
	}
}

func TestNormalizeMetricCode(t *testing.T) {
	tests := []struct {
		name    string
		message string
		want    string
	}{
		{name: "lowercase and collapse separators", message: "  Request REJECTED: invalid/path!  ", want: "request_rejected_invalid_path"},
		{name: "empty", message: "!@#$", want: ""},
		{name: "bounded", message: strings.Repeat("A", 80), want: strings.Repeat("a", 64)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeMetricCode(tt.message); got != tt.want {
				t.Fatalf("normalizeMetricCode(%q) = %q, want %q", tt.message, got, tt.want)
			}
		})
	}
}

func TestHealthActivityAggregatesAndSuppressesSmallBuckets(t *testing.T) {
	h := newTestLobbyHandler()
	now := time.Date(2026, time.July, 15, 12, 30, 0, 0, time.UTC)
	for i := range 2 {
		h.Metrics.recordMatchmakingAttempt(now.Add(-time.Duration(i) * 24 * time.Hour))
	}
	for i := range 3 {
		h.Metrics.recordMatchmakingAttempt(now.Add(-time.Duration(i) * 24 * time.Hour).Add(-2 * time.Hour))
	}
	h.Metrics.recordMatchmakingMatch(now.Add(-2*time.Hour), 4*time.Second)

	activity := h.Metrics.snapshotActivity(now)
	if activity.WindowDays != activityWindowDays || activity.Timezone != "UTC" || len(activity.Hours) != 24 {
		t.Fatalf("activity summary = %#v, want 14-day UTC hourly summary", activity)
	}
	if !activity.Hours[12].Suppressed || activity.Hours[12].Attempts != 0 {
		t.Fatalf("small activity bucket = %#v, want suppressed", activity.Hours[12])
	}
	if activity.Hours[10].Suppressed || activity.Hours[10].Attempts != 3 || activity.Hours[10].Matches != 1 || activity.Hours[10].AverageMatchWaitMs != 4000 {
		t.Fatalf("activity bucket = %#v, want aggregate counts and wait", activity.Hours[10])
	}
}

func TestActivityIndexCoversFullWindowWithoutHourlyCollisions(t *testing.T) {
	h := newTestLobbyHandler()
	base := time.Date(2026, time.July, 15, 0, 0, 0, 0, time.UTC)
	seen := make(map[int]time.Time, activityBucketCount)
	for i := range activityBucketCount {
		ts := base.Add(time.Duration(i) * activityBucketDuration)
		idx := h.Metrics.activityIndex(ts)
		if idx < 0 || idx >= activityBucketCount {
			t.Fatalf("activityIndex(%v) = %d, out of range [0, %d)", ts, idx, activityBucketCount)
		}
		if prev, exists := seen[idx]; exists {
			t.Fatalf("activityIndex collision at %d between %v and %v", idx, prev, ts)
		}
		seen[idx] = ts
	}

	now := base.Add(23*time.Hour + 30*time.Minute)
	for hour := range activityHourCount {
		ts := base.Add(time.Duration(hour) * time.Hour)
		for range activityPrivacyThreshold {
			h.Metrics.recordMatchmakingAttempt(ts)
		}
	}
	activity := h.Metrics.snapshotActivity(now)
	for hour := range activityHourCount {
		if activity.Hours[hour].Attempts != activityPrivacyThreshold {
			t.Fatalf("hour %d attempts = %d, want %d", hour, activity.Hours[hour].Attempts, activityPrivacyThreshold)
		}
	}
}

func TestVersionedLobbyCheckInIgnoresQueryString(t *testing.T) {
	h := newTestLobbyHandler()
	rec := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860?debug=1", "198.51.100.10:32000")

	if rec.Code != http.StatusOK {
		t.Fatalf("PUT returned status %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	response := decodeLobbyResponse(t, rec)

	if response.Endpoint.IP != "198.51.100.10" || response.Endpoint.Port != 45860 {
		t.Fatalf("response endpoint = %s:%d, want 198.51.100.10:45860", response.Endpoint.IP, response.Endpoint.Port)
	}
	if response.Token == "" {
		t.Fatalf("response token was empty")
	}
	if response.Lobby == nil || response.Lobby.Key != "ABC123" {
		t.Fatalf("response lobby = %#v, want ABC123", response.Lobby)
	}
	if len(response.Lobby.Members) != 1 || len(response.Lobby.Members[0].Endpoints) != 1 || response.Lobby.Members[0].Endpoints[0].IP != "198.51.100.10" {
		t.Fatalf("response members = %#v, want one checked-in member", response.Lobby.Members)
	}
	// MemberView intentionally lacks a Token field; the leak this test used
	// to guard against is now structurally impossible.
}

func TestLobbyCheckIn(t *testing.T) {
	h := newTestLobbyHandler()
	rec := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.20:32000")

	if rec.Code != http.StatusOK {
		t.Fatalf("PUT returned status %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	response := decodeLobbyResponse(t, rec)

	if response.Lobby == nil || response.Lobby.Key != "ABC123" {
		t.Fatalf("lobby = %#v, want ABC123", response.Lobby)
	}
	if len(response.Lobby.Members) != 1 || len(response.Lobby.Members[0].Endpoints) != 1 || response.Lobby.Members[0].Endpoints[0].Port != 45860 {
		t.Fatalf("response members = %#v, want one checked-in member", response.Lobby.Members)
	}
}

func TestLobbyCodeUsesCompatibilityIdentityInsteadOfClientVersion(t *testing.T) {
	h := newTestLobbyHandler()

	first := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000")
	second := serveLobbyRequest(h, http.MethodPut, "/0.9.6/lobby/ABC123/45861", "198.51.100.20:32001")
	third := serveLobbyRequest(h, http.MethodPut, "/0.9.7/lobby/ABC123/45862", "198.51.100.30:32002")

	for label, rec := range map[string]*httptest.ResponseRecorder{"first": first, "second": second, "third": third} {
		if rec.Code != http.StatusOK {
			t.Fatalf("%s PUT returned status %d: %s", label, rec.Code, rec.Body.String())
		}
	}

	response := decodeLobbyResponse(t, third)
	if got := len(h.Lobbies); got != 1 || len(response.Lobby.Members) != 3 {
		t.Fatalf("stored lobbies/members = %d/%d, want one compatible lobby with three members", got, len(response.Lobby.Members))
	}
}

func TestLobbyRejectsInvalidClientVersion(t *testing.T) {
	h := newTestLobbyHandler()
	body := `{"client_version":"bad!version","compatibility_id":"0.9.5","port":45860}`
	req := httptest.NewRequest(http.MethodPut, apiPrefix+"/lobbies/ABC123", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "198.51.100.10:32000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestAPIV1RejectsIncompatibleClientWithStructuredError(t *testing.T) {
	h := newTestLobbyHandler()
	body := `{"client_version":"0.10.8","compatibility_id":"other-game-v1","port":45860}`
	req := httptest.NewRequest(http.MethodPut, apiPrefix+"/lobbies/ABC123", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "198.51.100.10:32000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUpgradeRequired {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusUpgradeRequired, rec.Body.String())
	}
	var response apiErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Error != "incompatible_client" || response.ExpectedCompatibilityID != "0.9.5" {
		t.Fatalf("response = %#v, want expected compatibility ID", response)
	}
}

func TestLegacyProtocolRoutesAreRemoved(t *testing.T) {
	h := newTestLobbyHandler()
	for _, path := range []string{"/lobby/ABC123/45860", "/0.9.5/lobby/ABC123/45860", "/0.9.5/matchmaking/default/TicketA/45860"} {
		req := httptest.NewRequest(http.MethodPut, path, nil)
		req.RemoteAddr = "198.51.100.10:32000"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("legacy route %s returned %d, want 404", path, rec.Code)
		}
	}
}

func TestLobbyRejectsOverlongPath(t *testing.T) {
	h := newTestLobbyHandler()
	rec := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/"+strings.Repeat("A", maxPathLength)+"/45860", "198.51.100.10:32000")

	if rec.Code != http.StatusRequestURITooLong {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusRequestURITooLong)
	}
}

// TestLobbyMergesDualFamilyCheckIns covers the two-family enrollment flow:
// the same client posts once over IPv4 and once over IPv6 with the same
// lobby key + token. The server must merge them into a single member with
// two endpoints rather than treating them as two separate members.
func TestLobbyMergesDualFamilyCheckIns(t *testing.T) {
	h := newTestLobbyHandler()

	rec := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000")
	if rec.Code != http.StatusOK {
		t.Fatalf("v4 PUT status = %d", rec.Code)
	}
	token := decodeLobbyResponse(t, rec).Token
	if token == "" {
		t.Fatalf("missing token from first PUT")
	}

	rec = serveLobbyRequestWithToken(h, http.MethodPut, "/0.9.5/lobby/ABC123/45861", "[2001:db8::1]:32001", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("v6 PUT status = %d: %s", rec.Code, rec.Body.String())
	}

	resp := decodeLobbyResponse(t, rec)
	if len(resp.Lobby.Members) != 1 {
		t.Fatalf("members = %d, want 1 merged member", len(resp.Lobby.Members))
	}
	endpoints := resp.Lobby.Members[0].Endpoints
	if len(endpoints) != 2 {
		t.Fatalf("endpoints = %#v, want both v4 + v6 endpoints", endpoints)
	}
	gotV4 := false
	gotV6 := false
	for _, e := range endpoints {
		if e.IP == "198.51.100.10" && e.Port == 45860 {
			gotV4 = true
		}
		if e.IP == "2001:db8::1" && e.Port == 45861 {
			gotV6 = true
		}
	}
	if !gotV4 || !gotV6 {
		t.Fatalf("endpoints = %#v, want v4 (198.51.100.10:45860) and v6 (2001:db8::1:45861)", endpoints)
	}
}

func TestLobbyExpiresEndpointFamiliesIndependently(t *testing.T) {
	lobby := &Lobby{Key: "ABC123"}
	now := time.Unix(1000, 0)
	timeout := 30 * time.Second
	checkIn := func(ip string, port int, token string, at time.Time) string {
		t.Helper()
		result, err := lobby.CheckIn(ip, port, token, []string{"192.168.1.10"}, nil, at)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	token := checkIn("198.51.100.10", 45860, "", now)
	checkIn("2001:db8::1", 45861, token, now.Add(timeout/2))
	lobby.Clean(now.Add(timeout+time.Second), timeout)
	members := lobby.SnapshotFor("198.51.100.10").Members
	if len(members) != 1 || len(members[0].Endpoints) != 1 || members[0].Endpoints[0].IP != "2001:db8::1" || len(members[0].LocalIPs) != 0 {
		t.Fatalf("expected only the fresh IPv6 route and no LAN disclosure to the stale address: %#v", members)
	}
	if got := checkIn("198.51.100.10", 45862, token, now.Add(timeout+2*time.Second)); got != token {
		t.Fatal("recovering IPv4 should reuse the membership token")
	}
	members = lobby.SnapshotFor("198.51.100.10").Members
	if len(members) != 1 || len(members[0].Endpoints) != 2 || len(members[0].LocalIPs) != 1 {
		t.Fatalf("expected recovered IPv4 on the same membership: %#v", members)
	}
}

// TestLobbyReplacesEndpointInSameFamilyOnRefresh checks that a port-mapping
// shift on one family (common with carrier-grade NATs) updates that family's
// endpoint without disturbing the other family's recorded endpoint.
func TestLobbyReplacesEndpointInSameFamilyOnRefresh(t *testing.T) {
	h := newTestLobbyHandler()

	rec := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000")
	token := decodeLobbyResponse(t, rec).Token
	_ = serveLobbyRequestWithToken(h, http.MethodPut, "/0.9.5/lobby/ABC123/45861", "[2001:db8::1]:32001", token)

	// v4 port shifts; v6 stays.
	rec = serveLobbyRequestWithToken(h, http.MethodPut, "/0.9.5/lobby/ABC123/45870", "198.51.100.10:32000", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("v4 re-PUT status = %d", rec.Code)
	}
	resp := decodeLobbyResponse(t, rec)
	if len(resp.Lobby.Members) != 1 || len(resp.Lobby.Members[0].Endpoints) != 2 {
		t.Fatalf("endpoints after v4 port shift = %#v, want still two", resp.Lobby.Members[0].Endpoints)
	}
	for _, e := range resp.Lobby.Members[0].Endpoints {
		if ipFamily(e.IP) == 4 && e.Port != 45870 {
			t.Fatalf("v4 endpoint did not update after port shift: %#v", resp.Lobby.Members[0].Endpoints)
		}
		if ipFamily(e.IP) == 6 && e.Port != 45861 {
			t.Fatalf("v6 endpoint changed when only v4 should have: %#v", resp.Lobby.Members[0].Endpoints)
		}
	}
}

func TestLobbyAcceptsIPv6RemoteAddress(t *testing.T) {
	h := newTestLobbyHandler()
	rec := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "[2001:db8::1]:32000")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}

	response := decodeLobbyResponse(t, rec)
	if response.Endpoint.IP != "2001:db8::1" || response.Endpoint.Port != 45860 {
		t.Fatalf("response endpoint = %s:%d, want 2001:db8::1:45860", response.Endpoint.IP, response.Endpoint.Port)
	}
}

func TestLobbyRefreshRequiresMemberToken(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000")
	token := decodeLobbyResponse(t, first).Token

	rec := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("refresh without token status = %d, want %d", rec.Code, http.StatusForbidden)
	}

	rec = serveLobbyRequestWithToken(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh with token status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestFullLobbyOnlyRejectsNewMembers(t *testing.T) {
	h := newTestLobbyHandler()
	lobby := &Lobby{Key: "ABC123"}
	h.Lobbies[lobbyStorageKey(h.Config.Service.CompatibilityID, lobby.Key)] = lobby
	now := time.Now()
	for i := range maxLobbyMembers {
		if _, err := lobby.CheckIn("198.51.100.10", 30000+i, "", nil, nil, now); err != nil {
			t.Fatal(err)
		}
	}

	// The v1 client distinguishes this response from a service outage.
	// Switching the guest to another deployment would split the lobby.
	const target = "/0.9.5/lobby/ABC123/45860"
	const address = "198.51.100.10:32000"
	full := serveLobbyRequest(h, http.MethodPut, target, address)
	if full.Code != http.StatusServiceUnavailable || strings.TrimSpace(full.Body.String()) != "Lobby full" {
		t.Fatalf("full lobby returned %d %q", full.Code, full.Body.String())
	}
	token := lobby.Members[0].Token
	refresh := serveLobbyRequestWithToken(h, http.MethodPut, target, address, token)
	if refresh.Code != http.StatusOK || len(lobby.Members) != maxLobbyMembers {
		t.Fatalf("refresh returned %d with %d members", refresh.Code, len(lobby.Members))
	}
	if leave := serveLobbyRequestWithToken(h, http.MethodDelete, target, address, token); leave.Code != http.StatusNoContent {
		t.Fatalf("leave returned %d", leave.Code)
	}
	if retry := serveLobbyRequest(h, http.MethodPut, target, address); retry.Code != http.StatusOK {
		t.Fatalf("admission after leave returned %d", retry.Code)
	}
}

func TestRejectedLobbyRefreshDoesNotCreateLobby(t *testing.T) {
	h := newTestLobbyHandler()
	response := serveLobbyRequestWithToken(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000", "expired-token")
	if response.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", response.Code)
	}
	if len(h.Lobbies) != 0 || h.Metrics.lobbiesCreated.Load() != 0 {
		t.Fatal("a rejected refresh created lobby state")
	}
}

func TestLobbyAdmissionReclaimsExpiredCapacity(t *testing.T) {
	h := newTestLobbyHandler()
	now := time.Now()
	expired := now.Add(-h.Config.Timeouts.LobbyMember.Duration() - time.Second)
	for i := range maxLobbies {
		key := strconv.Itoa(i)
		h.Lobbies[lobbyStorageKey(h.Config.Service.CompatibilityID, key)] = &Lobby{
			Key: key, Members: []*Member{{CheckedIn: expired}},
		}
	}
	active := h.Lobbies[lobbyStorageKey(h.Config.Service.CompatibilityID, "0")]
	active.Members[0].CheckedIn = now
	response := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000")
	if response.Code != http.StatusOK || len(h.Lobbies) != 2 {
		t.Fatalf("admission status = %d, lobbies = %d", response.Code, len(h.Lobbies))
	}
	if h.Lobbies[lobbyStorageKey(h.Config.Service.CompatibilityID, "0")] != active {
		t.Fatal("capacity sweep retired a live lobby")
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
}

func TestBearerTokenRequiresUnambiguousHeader(t *testing.T) {
	for _, test := range []struct {
		headers []string
		token   string
		valid   bool
	}{
		{nil, "", true},
		{[]string{"Bearer owner-token"}, "owner-token", true},
		{[]string{""}, "", false},
		{[]string{"Bearer owner-token", "Bearer other-token"}, "", false},
		{[]string{"Bearer owner-token,other-token"}, "", false},
	} {
		r := httptest.NewRequest(http.MethodPut, "/", nil)
		for _, header := range test.headers {
			r.Header.Add("Authorization", header)
		}
		token, valid := bearerToken(r)
		if token != test.token || valid != test.valid {
			t.Errorf("bearerToken(%q) = %q, %v", test.headers, token, valid)
		}
	}
}

func TestLobbyDeleteRequiresMemberToken(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000")
	token := decodeLobbyResponse(t, first).Token

	rec := serveLobbyRequestWithToken(h, http.MethodDelete, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000", "wrong-token")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("DELETE with wrong token status = %d, want %d", rec.Code, http.StatusForbidden)
	}

	h.Mu.RLock()
	if len(h.Lobbies[lobbyStorageKey("0.9.5", "ABC123")].Members) != 1 {
		t.Fatalf("member was removed by wrong-token delete")
	}
	h.Mu.RUnlock()

	rec = serveLobbyRequestWithToken(h, http.MethodDelete, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE with token status = %d, want %d", rec.Code, http.StatusNoContent)
	}
	h.Mu.RLock()
	_, ok := h.Lobbies[lobbyStorageKey("0.9.5", "ABC123")]
	h.Mu.RUnlock()
	if ok {
		t.Fatalf("lobby remained after authorized delete")
	}
}

func TestMaintainSweepsExpiredStateUntilStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTestLobbyHandler()
		h.Maintain()
		h.Maintain() // Only one sweeper may run.
		join := func() {
			t.Helper()
			lobby := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000")
			ticket := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000",
				matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
			if lobby.Code != http.StatusOK || ticket.Code != http.StatusOK {
				t.Fatalf("join returned %d and %d", lobby.Code, ticket.Code)
			}
		}
		counts := func() (int, int) {
			health := h.healthResponse()
			return health.LobbyCount, health.TicketCount
		}

		join()
		time.Sleep(30*time.Second + tickInterval)
		synctest.Wait()
		if lobbies, tickets := counts(); lobbies != 0 || tickets != 0 {
			t.Fatalf("%d lobbies and %d tickets outlived their timeout by a full tick", lobbies, tickets)
		}

		join()
		h.Stop()
		h.Stop()
		time.Sleep(10 * tickInterval)
		if lobbies, tickets := counts(); lobbies != 1 || tickets != 1 {
			t.Fatalf("stopped maintenance still swept: %d lobbies, %d tickets", lobbies, tickets)
		}
	})
}

// A client may outlive its membership timeout, for example while suspended.
// What it is told must not depend on whether a sweep ran in between.
func TestExpiredLobbyBehavesTheSameBeforeAndAfterSweep(t *testing.T) {
	const target, address = "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000"
	for _, swept := range []bool{false, true} {
		for _, test := range []struct {
			name, method string
			withToken    bool
			want         int
			lobbies      int
		}{
			{"leave", http.MethodDelete, true, http.StatusNoContent, 0},
			{"refresh", http.MethodPut, true, http.StatusForbidden, 0},
			{"rejoin", http.MethodPut, false, http.StatusOK, 1},
		} {
			synctest.Test(t, func(t *testing.T) {
				h := newTestLobbyHandler()
				token := decodeLobbyResponse(t, serveLobbyRequest(h, http.MethodPut, target, address)).Token
				time.Sleep(h.Config.Timeouts.LobbyMember.Duration() + time.Second)
				if swept {
					h.maintainAt(time.Now())
				}
				if !test.withToken {
					token = ""
				}
				recorder := serveLobbyRequestWithToken(h, test.method, target, address, token)
				if recorder.Code != test.want || len(h.Lobbies) != test.lobbies {
					t.Errorf("%s with swept=%v = %d and %d lobbies, want %d and %d", test.name, swept, recorder.Code, len(h.Lobbies), test.want, test.lobbies)
				}
				if created := h.Metrics.lobbiesCreated.Load(); created != int64(1+test.lobbies) {
					t.Errorf("%s with swept=%v counted %d created lobbies, want %d", test.name, swept, created, 1+test.lobbies)
				}
			})
		}
	}
}

func TestLobbyDeleteUsesTokenAcrossAddressFamilies(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "[2001:db8::1]:32000")
	token := decodeLobbyResponse(t, first).Token

	// The HTTP route used for cleanup need not match any UDP endpoint stored
	// on the member. This happens when a dual-stack client checks in over one
	// family but DNS selects the other family for its DELETE.
	rec := serveLobbyRequestWithToken(
		h,
		http.MethodDelete,
		"/0.9.5/lobby/ABC123/45860",
		"198.51.100.10:32000",
		token,
	)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("cross-family DELETE with token status = %d, want %d", rec.Code, http.StatusNoContent)
	}

	h.Mu.RLock()
	_, ok := h.Lobbies[lobbyStorageKey("0.9.5", "ABC123")]
	h.Mu.RUnlock()
	if ok {
		t.Fatalf("lobby remained after cross-family authorized delete")
	}
}

func TestHealthEndpointIncludesMetrics(t *testing.T) {
	handler := newTestLobbyHandler()
	handler.Mu.Lock()
	handler.Lobbies["ABC123"] = &Lobby{Key: "ABC123"}
	handler.Matches["match-1"] = &Match{}
	handler.Mu.Unlock()
	handler.Metrics.recordLobbyCreated()
	handler.Metrics.recordSuccessfulMatch()
	handler.Metrics.recordError("test error", http.StatusBadRequest)
	handler.Metrics.recordGameErrorWithReportID("match failed", "nr-0123456789abcdef")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	serveHealth(handler, rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}

	resp := decodeHealthResponse(t, rec)
	if resp.LobbyCount != 1 || resp.MatchCount != 1 || resp.LobbiesCreated != 1 || resp.SuccessfulMatches != 1 || resp.HTTPErrorCount != 1 {
		t.Fatalf("health payload = %#v, want counters", resp)
	}
	if resp.Version != serverVersion {
		t.Fatalf("health version = %q, want %q", resp.Version, serverVersion)
	}
	if strings.Contains(rec.Body.String(), "nr-0123456789abcdef") {
		t.Fatal("public health JSON must not expose report IDs")
	}
}

func TestHealthHTMLEndpoint(t *testing.T) {
	handler := newTestLobbyHandler()
	handler.Metrics.recordHTTPError("Invalid path", http.StatusNotFound)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health.html", nil)
	serveHealthHTML(handler, rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("HTML health response = status %d, content type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	body := rec.Body.String()
	for _, want := range []string{"Antistatic server health", "Queue activity", "Recent HTTP errors", "invalid_path"} {
		if !strings.Contains(body, want) {
			t.Fatalf("HTML health body missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "<script") {
		t.Fatal("HTML health view should not contain scripts")
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(body)) {
		t.Fatalf("HTML health view declares %s bytes and sends %d", got, len(body))
	}
}

type disconnectedWriter struct{ http.ResponseWriter }

func (disconnectedWriter) Write([]byte) (int, error) {
	return 0, &net.OpError{Op: "write", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 51234}, Err: syscall.EPIPE}
}

// Writing to a client that has left fails with an error that names its address.
func TestHealthDoesNotLogClientsThatLeave(t *testing.T) {
	handler := newTestLobbyHandler()
	logs := captureLog(t)
	request := httptest.NewRequest(http.MethodGet, "/health", nil)
	serveHealth(handler, disconnectedWriter{httptest.NewRecorder()}, request)
	serveHealthHTML(handler, disconnectedWriter{httptest.NewRecorder()}, request)
	if len(logs.records) != 0 {
		t.Fatalf("a client that left was logged: %+v", logs.records)
	}
}

func TestFailedPageIsLoggedAndNotSent(t *testing.T) {
	logs := captureLog(t)
	rec := httptest.NewRecorder()
	writeHTML(rec, template.Must(template.New("broken").Parse("<p>started{{.Missing}}")), struct{}{})
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "started") {
		t.Fatalf("failed page = %d, %q, want only an error", rec.Code, rec.Body.String())
	}
	if len(logs.records) != 1 || logs.records[0].Level != "ERROR" {
		t.Fatalf("failed page logged %+v, want one error", logs.records)
	}
}

func TestNormalizeServerVersion(t *testing.T) {
	if got := normalizeServerVersion("v0.9.0"); got != "0.9.0" {
		t.Fatalf("normalizeServerVersion(v0.9.0) = %q, want 0.9.0", got)
	}
	if got := normalizeServerVersion("(devel)"); got != "(devel)" {
		t.Fatalf("normalizeServerVersion((devel)) = %q, want (devel)", got)
	}
}

// TestLobbyLocalIPsRevealedOnlyToSamePublicIP verifies that LAN candidate
// addresses published via the PUT body are echoed back to peers behind the
// same public IP (so they can hairpin via LAN), but withheld from peers on
// other public IPs. This is the privacy contract for the same-NAT tunneling
// fallback.
func TestLobbyLocalIPsRevealedOnlyToSamePublicIP(t *testing.T) {
	h := newTestLobbyHandler()

	body := `{"local_ips":["192.168.1.5","10.0.0.5"],"local_endpoints":[{"ip":"192.168.1.5","port":45860},{"ip":"10.0.0.99","port":45860},{"ip":"127.0.0.1","port":45860}]}`
	rec := serveLobbyRequestWithBody(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "203.0.113.5:32000", "", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("first PUT status = %d: %s", rec.Code, rec.Body.String())
	}

	// Second peer behind same NAT (same public IP) should see the LAN IPs.
	rec = serveLobbyRequestWithBody(h, http.MethodPut, "/0.9.5/lobby/ABC123/45861", "203.0.113.5:32001", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("same-NAT PUT status = %d: %s", rec.Code, rec.Body.String())
	}
	resp := decodeLobbyResponse(t, rec)
	var firstMember *MemberView
	for i := range resp.Lobby.Members {
		eps := resp.Lobby.Members[i].Endpoints
		if len(eps) > 0 && eps[0].Port == 45860 {
			firstMember = &resp.Lobby.Members[i]
		}
	}
	if firstMember == nil {
		t.Fatalf("did not find member with port 45860 in response: %#v", resp.Lobby.Members)
	}
	if len(firstMember.LocalIPs) != 2 {
		t.Fatalf("same-NAT peer saw local_ips = %v, want both LAN addresses", firstMember.LocalIPs)
	}
	wantLocalEndpoints := []Endpoint{{IP: "192.168.1.5", Port: 45860}, {IP: "127.0.0.1", Port: 45860}}
	if !reflect.DeepEqual(firstMember.LocalEndpoints, wantLocalEndpoints) {
		t.Fatalf("same-NAT peer saw local_endpoints = %v, want %v", firstMember.LocalEndpoints, wantLocalEndpoints)
	}

	// Third peer on a different public IP must not see the LAN IPs.
	rec = serveLobbyRequestWithBody(h, http.MethodPut, "/0.9.5/lobby/ABC123/45862", "198.51.100.10:32002", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("stranger PUT status = %d: %s", rec.Code, rec.Body.String())
	}
	resp = decodeLobbyResponse(t, rec)
	for _, m := range resp.Lobby.Members {
		if len(m.Endpoints) > 0 && m.Endpoints[0].IP == "203.0.113.5" && (m.LocalIPs != nil || m.LocalEndpoints != nil) {
			t.Fatalf("stranger received local data %v / %v from a peer behind a different NAT", m.LocalIPs, m.LocalEndpoints)
		}
	}
}

// TestLobbyRejectsMalformedCheckInBody guards against a malformed JSON body
// being silently accepted.
func TestLobbyRejectsMalformedCheckInBody(t *testing.T) {
	h := newTestLobbyHandler()
	rec := serveLobbyRequestWithBody(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000", "", `{"local_ips":`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}

	rec = serveLobbyRequestWithBody(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000", "", `{} {}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestCoordinationRequestFailuresAreDescribedAndCounted(t *testing.T) {
	const identity = `"client_version":"0.9.5","compatibility_id":"0.9.5"`
	for _, path := range []string{"/lobbies/ABC123", "/matchmaking/TicketA", "/matchmaking/TicketA/outcome"} {
		for _, test := range []struct {
			name, contentType, body string
			status                  int
			message, code           string
		}{
			{"malformed JSON", "application/json", `{"port":`, http.StatusBadRequest, "Invalid request body\n", "invalid_request_body"},
			{"unknown field", "application/json", `{` + identity + `,"address":"198.51.100.1"}`, http.StatusBadRequest, "Invalid request body\n", "invalid_request_body"},
			{"missing content type", "", `{` + identity + `}`, http.StatusUnsupportedMediaType, "Content-Type must be application/json\n", "content_type_must_be_application_json"},
			{"oversized body", "application/json", `{"client_version":"` + strings.Repeat("x", maxRequestBytes) + `"}`, http.StatusRequestEntityTooLarge, "Request body too large\n", "request_body_too_large"},
			{"invalid version", "application/json", `{"client_version":"","compatibility_id":"0.9.5"}`, http.StatusBadRequest, `{"error":"invalid_client_version"}` + "\n", "invalid_client_version"},
			{"another game", "application/json", `{"client_version":"0.9.5","compatibility_id":"other"}`, http.StatusUpgradeRequired, `{"error":"incompatible_client","expected_compatibility_id":"0.9.5"}` + "\n", "incompatible_client"},
		} {
			h := newTestLobbyHandler()
			method := http.MethodPut
			if strings.HasSuffix(path, "/outcome") {
				method = http.MethodPost
			}
			request := httptest.NewRequest(method, apiPrefix+path, strings.NewReader(test.body))
			request.Header.Set("Content-Type", test.contentType)
			request.RemoteAddr = "198.51.100.10:32000"
			recorder := httptest.NewRecorder()
			maxBytes(maxRequestBytes)(h).ServeHTTP(recorder, request)
			if recorder.Code != test.status || recorder.Body.String() != test.message {
				t.Errorf("%s %s = %d %q, want %d %q", path, test.name, recorder.Code, recorder.Body.String(), test.status, test.message)
			}
			health := h.healthResponse()
			if health.HTTPErrorCount != 1 || len(health.RecentHTTPErrors) != 1 ||
				health.RecentHTTPErrors[0].Code != test.code || health.RecentHTTPErrors[0].Status != test.status {
				t.Errorf("%s %s recorded %d errors %#v, want one %s", path, test.name, health.HTTPErrorCount, health.RecentHTTPErrors, test.code)
			}
		}
	}
}

func TestLobbyRejectsZeroPeerPortAndOversizedToken(t *testing.T) {
	h := newTestLobbyHandler()
	rec := serveLobbyRequest(h, http.MethodPut, "/0.9.5/lobby/ABC123/0", "198.51.100.10:32000")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("zero-port status = %d, want %d", rec.Code, http.StatusBadRequest)
	}

	rec = serveLobbyRequestWithToken(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000", strings.Repeat("a", maxBearerTokenLength+1))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized-token status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestLobbyLeaveRejectsCheckInOnlyFields(t *testing.T) {
	h := newTestLobbyHandler()
	rec := serveLobbyRequestWithBody(h, http.MethodDelete, "/0.9.5/lobby/ABC123/45860", "198.51.100.10:32000", "", `{"local_ips":["192.168.1.10"]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("DELETE with check-in fields status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

// TestLobbyDropsPublicLocalIPs verifies that a hostile or buggy client cannot
// have public IPs propagated through the lobby; sanitizeLocalIPs filters them
// out before storage.
func TestLobbyDropsPublicLocalIPs(t *testing.T) {
	h := newTestLobbyHandler()
	body := `{"local_ips":["8.8.8.8","192.168.5.10"]}`
	rec := serveLobbyRequestWithBody(h, http.MethodPut, "/0.9.5/lobby/ABC123/45860", "203.0.113.5:32000", "", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status = %d", rec.Code)
	}

	rec = serveLobbyRequestWithBody(h, http.MethodPut, "/0.9.5/lobby/ABC123/45861", "203.0.113.5:32001", "", "")
	resp := decodeLobbyResponse(t, rec)
	for _, m := range resp.Lobby.Members {
		if len(m.Endpoints) == 0 || m.Endpoints[0].Port != 45860 {
			continue
		}
		for _, ip := range m.LocalIPs {
			if ip == "8.8.8.8" {
				t.Fatalf("public IP leaked through local_ips: %v", m.LocalIPs)
			}
		}
	}
}

func TestLobbyRefreshCannotDuplicateAnotherMembersEndpoint(t *testing.T) {
	h := newTestLobbyHandler()
	const addr = "198.51.100.10:32000"
	const first = "/0.9.5/lobby/ABC123/45860"
	const second = "/0.9.5/lobby/ABC123/45861"
	owner := decodeLobbyResponse(t, serveLobbyRequest(h, http.MethodPut, first, addr))
	other := decodeLobbyResponse(t, serveLobbyRequest(h, http.MethodPut, second, addr))
	for _, pair := range []struct{ target, token string }{{first, other.Token}, {second, owner.Token}} {
		rec := serveLobbyRequestWithToken(h, http.MethodPut, pair.target, addr, pair.token)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("conflicting refresh = %d, want 403", rec.Code)
		}
	}
	refresh := decodeLobbyResponse(t, serveLobbyRequestWithToken(h, http.MethodPut, first, addr, owner.Token))
	if !reflect.DeepEqual(refresh.Lobby, other.Lobby) {
		t.Fatal("rejected refresh changed a lobby endpoint")
	}
}

func TestLobbyConcurrentCheckInLeaveAndSweep(t *testing.T) {
	h := newTestLobbyHandler()
	h.Config.Timeouts.LobbyMember = ConfigDuration(2 * time.Millisecond)

	const workers = 6
	const iterations = 80
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			ip := fmt.Sprintf("198.51.100.%d", 10+w)
			port := 40000 + w
			req := lobbyCheckInBody{
				clientIdentity: clientIdentity{ClientVersion: "0.11.0", CompatibilityID: "antistatic-v1"},
				Port:           port,
			}
			for i := range iterations {
				resp, err := h.checkInToLobby("RACE1", ip, "", req)
				if err != nil {
					t.Errorf("worker %d iter %d join failed: %v", w, i, err)
					return
				}
				if resp.Lobby == nil || len(resp.Lobby.Members) == 0 {
					t.Errorf("worker %d iter %d returned empty lobby snapshot", w, i)
					return
				}
				// Refresh once (may fail with token mismatch if swept right before refresh).
				_, err = h.checkInToLobby("RACE1", ip, resp.Token, req)
				if err != nil && err != errLobbyMemberTokenMismatch {
					t.Errorf("worker %d iter %d refresh error: %v", w, i, err)
					return
				}
				if err := h.leaveLobby("antistatic-v1", "RACE1", resp.Token); err != nil && err != errLobbyMemberTokenMismatch {
					t.Errorf("worker %d iter %d leave error: %v", w, i, err)
					return
				}
			}
		})
	}
	done := make(chan struct{})
	var sweeperWG sync.WaitGroup
	sweeperWG.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				h.sweepExpired(time.Now())
				_ = h.healthResponse()
				_, _, _ = h.capacity(time.Now())
				time.Sleep(time.Millisecond)
			}
		}
	})
	wg.Wait()
	close(done)
	sweeperWG.Wait()

	// After all workers leave, a final sweep past the member timeout must leave no orphan lobby.
	h.sweepExpired(time.Now().Add(time.Second))
	h.Mu.RLock()
	remaining := len(h.Lobbies)
	h.Mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("remaining lobbies after final sweep = %d, want 0", remaining)
	}
}
