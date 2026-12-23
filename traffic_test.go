package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// newTestService builds the handler that every listener serves, with the admin
// pages enabled for the credentials of adminPage.
func newTestService(t *testing.T) (http.Handler, *lobbyHandler) {
	t.Helper()
	lobby := newLobbyHandler(DefaultConfig())
	app, err := newApplicationHandler(applicationConfig{AdminUsername: "operator", AdminPassword: "password"}, lobby)
	if err != nil {
		t.Fatal(err)
	}
	limiter := newRateLimiter(1000, 1000, time.Minute)
	t.Cleanup(app.Close)
	t.Cleanup(limiter.Stop)
	return newHTTPHandler(app, limiter, &lobby.Metrics.traffic), lobby
}

func request(handler http.Handler, method, target string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	r.RemoteAddr = "198.51.100.10:32000"
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, r)
	return recorder
}

func TestTrafficNamesRoutesAndCountsErrors(t *testing.T) {
	handler, lobby := newTestService(t)
	for _, test := range []struct {
		method, target, route string
		status                int
	}{
		{"GET", "/", "/", 200},
		{"HEAD", "/health", "/health", 200},
		{"POST", "/events", "/events", 405},
		{"PUT", "/api/v1/lobbies/ABC123", "/api/v1/lobbies/{key}", 415},
		{"PUT", "/api/v1/matchmaking/TicketA", "/api/v1/matchmaking/{ticket}", 415},
		{"PUT", "/api/v1/matchmaking/TicketA?wait=5", "/api/v1/matchmaking/{ticket}?wait", 415},
		{"POST", "/api/v1/matchmaking/TicketA/outcome", "/api/v1/matchmaking/{ticket}/outcome", 415},
		{"GET", "/api/v1/reports/crash", "/api/v1/reports/crash", 405},
		{"OPTIONS", "/api/v1/lobbies/ABC123", routePreflight, 204},
		{"GET", "/admin/", "/admin/", 400},
		{"GET", "/wp-login.php", routeUnknown, 404},
		{"BREW", "/coffee", routeUnknown, 404},
	} {
		if got := request(handler, test.method, test.target).Code; got != test.status {
			t.Errorf("%s %s = %d, want %d", test.method, test.target, got, test.status)
		}
		routes := lobby.Metrics.traffic.snapshot(time.Now()).Routes
		if !slices.ContainsFunc(routes, func(route routeSummary) bool {
			return route.routeKey == routeKey{knownMethod(test.method), test.route} && route.Requests == 1
		}) {
			t.Errorf("%s %s was not counted as %q: %+v", test.method, test.target, test.route, routes)
		}
	}

	snapshot := lobby.Metrics.traffic.snapshot(time.Now())
	hour := snapshot.Hours[len(snapshot.Hours)-1]
	// The successful health check is a request, but not part of the rates.
	if hour.Requests != 11 || hour.ClientErrors != 9 || hour.ServerErrors != 0 || hour.NotFound != 2 {
		t.Errorf("traffic this hour = %+v", hour)
	}
	if cause := snapshot.Causes[0]; cause.Key != (errorCause{404, "OTHER", routeUnknown, "Invalid path"}) {
		t.Errorf("latest cause = %+v", cause)
	}
}

func TestTrafficCountsRejectionsAndPanics(t *testing.T) {
	limiter := newRateLimiter(1, 1, time.Minute)
	defer limiter.Stop()
	traffic := &httpTraffic{}
	handler := newHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		panic("handler failed")
	}), limiter, traffic)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic did not reach net/http")
			}
		}()
		request(handler, http.MethodGet, "/")
	}()
	if got := request(handler, http.MethodGet, "/").Code; got != http.StatusTooManyRequests {
		t.Fatalf("second request = %d, want 429", got)
	}
	snapshot := traffic.snapshot(time.Now())
	minute := snapshot.Minutes[len(snapshot.Minutes)-1]
	if minute.Requests != 2 || minute.ServerErrors != 1 || minute.RateLimited != 1 {
		t.Errorf("traffic this minute = %+v", minute)
	}
	want := []errorCause{
		{429, "GET", routeRejected, "Rate limit exceeded"},
		{500, "GET", routeUnknown, "Handler panicked"},
	}
	for i, cause := range snapshot.Causes {
		if cause.Key != want[i] || cause.Count != 1 {
			t.Errorf("cause %d = %+v, want %+v", i, cause, want[i])
		}
	}
}

func TestErrorCausesUseTheCodeOfJSONErrors(t *testing.T) {
	for body, want := range map[string]string{
		"Lobby full\n": "Lobby full",
		`{"error":"incompatible_client","expected_compatibility_id":"antistatic-v1"}`: "incompatible_client",
		"": "", "cut \xe2\x80": "cut ",
	} {
		if got := errorMessage([]byte(body)); got != want {
			t.Errorf("message of %q = %q, want %q", body, got, want)
		}
	}
}

func TestMissingURLsAreRedactedAndBounded(t *testing.T) {
	traffic := &httpTraffic{}
	handler := traffic.middleware(http.NotFoundHandler())
	for target, want := range map[string]string{
		"/.env?token=secret":                       "/.env",
		"/0.9.125/lobby/FRIENDS/45860":             "/0.9.125/lobby/{key}/{port}",
		"/api/v1/matchmaking/TicketA/unknown":      "/api/v1/matchmaking/{ticket}/unknown",
		"/api/v1/lobbies/ABC123/members":           "/api/v1/lobbies/{key}/members",
		"/api/v1/lobbies":                          "/api/v1/lobbies",
		"/%3Cscript%3E%E2%80%AE":                   "/%3Cscript%3E%E2%80%AE",
		"/" + strings.Repeat("a", maxPathLength*2): "/" + strings.Repeat("a", maxRecordedURLLength-1) + "…",
	} {
		request(handler, http.MethodGet, target)
		if got := traffic.snapshot(time.Now()).Missing[0].Key; got != (missingURL{"GET", want}) {
			t.Errorf("%s was recorded as %+v, want %q", target, got, want)
		}
	}

	request(handler, http.MethodGet, "/popular")
	for i := range maxMissingURLs {
		request(handler, http.MethodGet, fmt.Sprintf("/scan/%d", i))
		request(handler, http.MethodGet, "/popular")
	}
	snapshot := traffic.snapshot(time.Now())
	if len(snapshot.Missing) != maxMissingURLs || snapshot.ForgottenMissing != 8 {
		t.Errorf("%d URLs kept and %d forgotten, want %d and 8", len(snapshot.Missing), snapshot.ForgottenMissing, maxMissingURLs)
	}
	if top := mostRequested(snapshot.Missing)[0]; top.Key.URL != "/popular" || top.Count != maxMissingURLs+1 {
		t.Errorf("most requested = %+v", top)
	}
}

func TestTrafficRingsForgetOldPeriods(t *testing.T) {
	traffic := &httpTraffic{}
	now := time.Date(2026, 12, 23, 12, 30, 0, 0, time.UTC)
	count := func(at time.Time) { countTraffic(traffic.minutes[:], time.Minute, at, http.StatusOK) }
	count(now.Add(-trafficMinutes * time.Minute))
	count(now.Add(-59 * time.Minute))
	count(now)
	count(now)
	recent := recentTraffic(traffic.minutes[:], time.Minute, now)
	if len(recent) != trafficMinutes || recent[0].Requests != 1 || recent[len(recent)-1].Requests != 2 {
		t.Fatalf("first and last minutes = %+v, %+v", recent[0], recent[len(recent)-1])
	}
	later := recentTraffic(traffic.minutes[:], time.Minute, now.Add(2*time.Hour))
	for i, bucket := range later {
		if bucket.Requests != 0 || !bucket.Start.Equal(now.Add(2*time.Hour-time.Duration(len(later)-1-i)*time.Minute)) {
			t.Fatalf("minute %d after a quiet period = %+v", i, bucket)
		}
	}
}

// Counting responses must not hide net/http's writer from MaxBytesReader, which
// uses it to hang up on clients that send too much.
func TestOversizedBodyClosesConnection(t *testing.T) {
	handler, _ := newTestService(t)
	server := httptest.NewServer(handler)
	defer server.Close()
	put, _ := http.NewRequest(http.MethodPut, server.URL+apiPrefix+"/lobbies/ABC123", strings.NewReader(`"`+strings.Repeat("x", maxRequestBytes)))
	put.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(put)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusRequestEntityTooLarge || !response.Close {
		t.Errorf("oversized body = %d with close %v, want 413 and a closed connection", response.StatusCode, response.Close)
	}
}

func TestResponseTimeQuantiles(t *testing.T) {
	var counts [len(responseTimeBounds) + 1]int64
	quantile := func(share float64) string { return formatQuantile(responseTimeBounds[:], counts[:], share) }
	if got := quantile(0.5); got != "–" {
		t.Errorf("median of nothing = %q", got)
	}
	for _, took := range []time.Duration{0, time.Millisecond, 3 * time.Millisecond, time.Minute} {
		counts[boundIndex(responseTimeBounds[:], took)]++
	}
	for share, want := range map[float64]string{0.5: "≤ 1 ms", 0.75: "≤ 5 ms", 0.95: "> 15 s"} {
		if got := quantile(share); got != want {
			t.Errorf("%v of the responses = %q, want %q", share, got, want)
		}
	}
}
