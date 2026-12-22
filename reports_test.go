package main

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func reportTestHandler(t *testing.T, store *reportStore) http.Handler {
	t.Helper()
	lobby := newTestLobbyHandler()
	application, err := newApplicationHandler(applicationConfig{Store: store}, lobby)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(application.Close)
	return maxBytes(10 * 1024)(application)
}

func postJSON(target, body string) *http.Request {
	parts := strings.Split(strings.Trim(target, "/"), "/")
	target = apiPrefix + "/" + strings.Join(parts[1:], "/")
	var payload map[string]any
	if json.Unmarshal([]byte(body), &payload) == nil {
		clientVersion := parts[0]
		if appVersion, ok := payload["app_version"].(string); ok {
			clientVersion = appVersion
			delete(payload, "app_version")
		}
		payload["client_version"] = clientVersion
		payload["compatibility_id"] = DefaultConfig().Service.CompatibilityID
		data, _ := json.Marshal(payload)
		body = string(data)
	}
	request := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.RemoteAddr = "198.51.100.10:1234"
	request.TLS = &tls.ConnectionState{}
	return request
}

func TestCrashAndMetricEndpointsPersistAndDedupe(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	handler := reportTestHandler(t, store)
	crashBody := `{"event_id":"random-event-id-1001","app_version":"1.1.9","platform":"linux","arch":"amd64","reason_code":"segfault","symbols":["game::update"]}`
	firstRequest := postJSON("/1.2.3/reports/crash", crashBody)
	firstRequest.Header.Set("Authorization", "Bearer must-not-be-stored")
	firstRequest.Header.Set("User-Agent", "private-user-agent")
	first := httptest.NewRecorder()
	handler.ServeHTTP(first, firstRequest)
	if first.Code != http.StatusCreated {
		t.Fatalf("crash status = %d: %s", first.Code, first.Body.String())
	}
	var response reportResponse
	if err := json.Unmarshal(first.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.ReportID == "" {
		t.Fatalf("crash response = %#v", response)
	}
	second := httptest.NewRecorder()
	handler.ServeHTTP(second, postJSON("/1.2.3/reports/crash", crashBody))
	var duplicate reportResponse
	_ = json.Unmarshal(second.Body.Bytes(), &duplicate)
	if second.Code != http.StatusCreated || duplicate.ReportID != response.ReportID {
		t.Fatalf("duplicate crash = %d / %q, want stable ID %q", second.Code, duplicate.ReportID, response.ReportID)
	}
	crashes, _ := store.crashes()
	if len(crashes) != 1 || crashes[0].AppVersion != "1.1.9" {
		t.Fatalf("stored crashes = %#v, want originating app version 1.1.9", crashes)
	}
	storedCrash, err := os.ReadFile(store.collectionPath(crashCollection))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"must-not-be-stored", "private-user-agent", "198.51.100.10"} {
		if strings.Contains(string(storedCrash), forbidden) {
			t.Fatalf("stored crash contains transport data %q: %s", forbidden, storedCrash)
		}
	}

	gameplayBody := `{"event_id":"random-event-id-1002","mode":"versus","stage":"arena","character":"carbon","opponent_character":"silicon","online":true,"completed":true,"duration_frames":3600,"local_players":1,"cpu_players":0,"result":"win"}`
	for range 2 {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, postJSON("/1.2.3/metrics/gameplay", gameplayBody))
		if recorder.Code != http.StatusNoContent {
			t.Fatalf("gameplay status = %d: %s", recorder.Code, recorder.Body.String())
		}
	}
	gameplay, _ := store.gameplay()
	if len(gameplay) != 1 {
		t.Fatalf("stored gameplay records = %d, want deduplicated 1", len(gameplay))
	}

	feedbackBody := `{"event_id":"random-event-id-1003","category":"feedback","subject":"Controller feel","body":"The new timing feels better","related_report_id":"` + response.ReportID + `"}`
	feedbackRecorder := httptest.NewRecorder()
	handler.ServeHTTP(feedbackRecorder, postJSON("/1.2.3/reports/feedback", feedbackBody))
	if feedbackRecorder.Code != http.StatusCreated || decodeReportID(t, feedbackRecorder) == "" {
		t.Fatalf("feedback response = %d: %s", feedbackRecorder.Code, feedbackRecorder.Body.String())
	}
	performanceBody := `{"event_id":"random-event-id-1004","platform":"linux","arch":"amd64","renderer_family":"vulkan","gpu_vendor":"amd","memory_gib_bucket":"16-31","cpu_cores_bucket":"9-16","resolution_bucket":"1440p","sample_frames":600,"frame_ms_avg":8.4,"frame_ms_p95":12.1}`
	performanceRecorder := httptest.NewRecorder()
	handler.ServeHTTP(performanceRecorder, postJSON("/1.2.3/metrics/performance", performanceBody))
	if performanceRecorder.Code != http.StatusNoContent {
		t.Fatalf("performance status = %d: %s", performanceRecorder.Code, performanceRecorder.Body.String())
	}
	performance, _ := store.performance()
	if len(performance) != 1 || performance[0].GPUVendor != "amd" {
		t.Fatalf("stored performance = %#v", performance)
	}
}

func TestReportEndpointsEnforceStrictJSONAndPrivacyBoundary(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	handler := reportTestHandler(t, store)
	valid := `{"client_version":"1.2.3","compatibility_id":"antistatic-v1","event_id":"random-event-id-2001","category":"bug","subject":"A subject","body":"A bounded description"}`
	tests := []struct {
		name        string
		contentType string
		body        string
		want        int
	}{
		{"missing content type", "", valid, http.StatusUnsupportedMediaType},
		{"unknown IP field", "application/json", strings.TrimSuffix(valid, "}") + `,"client_ip":"198.51.100.1"}`, http.StatusBadRequest},
		{"unknown timestamp", "application/json", strings.TrimSuffix(valid, "}") + `,"timestamp":"2026-01-01T00:00:00Z"}`, http.StatusBadRequest},
		{"unknown metadata", "application/json", strings.TrimSuffix(valid, "}") + `,"metadata":{"token":"secret"}}`, http.StatusBadRequest},
		{"trailing JSON", "application/json", valid + `{}`, http.StatusBadRequest},
		{"invalid related ID", "application/json", strings.TrimSuffix(valid, "}") + `,"related_report_id":"/tmp/report"}`, http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, apiPrefix+"/reports/feedback", strings.NewReader(test.body))
			request.Header.Set("Content-Type", test.contentType)
			request.RemoteAddr = "198.51.100.10:1234"
			request.TLS = &tls.ConnectionState{}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != test.want {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, test.want, recorder.Body.String())
			}
		})
	}
	missingSymbols := httptest.NewRecorder()
	handler.ServeHTTP(missingSymbols, postJSON("/1.2.3/reports/crash", `{"event_id":"random-event-id-2003","app_version":"1.2.2","platform":"linux","arch":"amd64","reason_code":"segfault"}`))
	if missingSymbols.Code != http.StatusBadRequest {
		t.Fatalf("missing crash symbols status = %d, want 400", missingSymbols.Code)
	}
	for name, body := range map[string]string{
		"missing": `{"compatibility_id":"antistatic-v1","event_id":"random-event-id-2005","platform":"linux","arch":"amd64","reason_code":"segfault","symbols":[]}`,
		"invalid": `{"client_version":"bad/version","compatibility_id":"antistatic-v1","event_id":"random-event-id-2006","platform":"linux","arch":"amd64","reason_code":"segfault","symbols":[]}`,
	} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, apiPrefix+"/reports/crash", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.TLS = &tls.ConnectionState{}
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s crash client_version status = %d, want 400", name, recorder.Code)
		}
	}
	missingBooleans := httptest.NewRecorder()
	handler.ServeHTTP(missingBooleans, postJSON("/1.2.3/metrics/gameplay", `{"event_id":"random-event-id-2004","mode":"versus","stage":"arena","character":"carbon","opponent_character":"silicon","duration_frames":10,"local_players":1,"cpu_players":0,"result":"win"}`))
	if missingBooleans.Code != http.StatusBadRequest {
		t.Fatalf("missing gameplay booleans status = %d, want 400", missingBooleans.Code)
	}

	oversized := `{"event_id":"random-event-id-2002","category":"bug","subject":"subject","body":"` + strings.Repeat("x", 11000) + `"}`
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, postJSON("/1.2.3/reports/feedback", oversized))
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413: %s", recorder.Code, recorder.Body.String())
	}
	feedback, _ := store.feedback()
	if len(feedback) != 0 {
		t.Fatalf("invalid requests persisted %d feedback records", len(feedback))
	}
}

func TestReportEndpointValidationAndUnavailableStorage(t *testing.T) {
	unavailable := reportTestHandler(t, nil)
	recorder := httptest.NewRecorder()
	unavailable.ServeHTTP(recorder, postJSON("/1.2.3/reports/crash", `{}`))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured storage status = %d, want 503", recorder.Code)
	}

	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	handler := reportTestHandler(t, store)
	invalidCrash := `{"event_id":"random-event-id-3001","app_version":"1.2.3","platform":"linux","arch":"amd64","reason_code":"segfault","symbols":["/home/player/crash.log"]}`
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, postJSON("/1.2.3/reports/crash", invalidCrash))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("path-like symbol status = %d, want 400", recorder.Code)
	}
	invalidPerformance := `{"event_id":"random-event-id-3002","platform":"linux","arch":"amd64","renderer_family":"vulkan","gpu_vendor":"nvidia","memory_gib_bucket":"8-15","cpu_cores_bucket":"5-8","resolution_bucket":"1440p","sample_frames":600,"frame_ms_avg":20,"frame_ms_p95":10}`
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, postJSON("/1.2.3/metrics/performance", invalidPerformance))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("invalid percentile status = %d, want 400", recorder.Code)
	}
}

func TestReportEndpointUpgradeRequiredRepresentations(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	request := postJSON("/1.2.3/reports/crash", `{}`)
	request.TLS = nil
	recorder := httptest.NewRecorder()
	api := reportAPI{store: store, config: DefaultConfig()}
	api.crash(recorder, request)
	if recorder.Code != http.StatusUpgradeRequired {
		t.Fatalf("plain HTTP report status = %d, want 426", recorder.Code)
	}
	if contentType := recorder.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/plain") {
		t.Fatalf("plain HTTP report content type = %q, want text/plain", contentType)
	}

	request = httptest.NewRequest(http.MethodPost, apiPrefix+"/reports/crash", strings.NewReader(`{"client_version":"1.2.3","compatibility_id":"another-game"}`))
	request.Header.Set("Content-Type", "application/json")
	request.RemoteAddr = "198.51.100.10:1234"
	request.TLS = &tls.ConnectionState{}
	recorder = httptest.NewRecorder()
	api.crash(recorder, request)
	if recorder.Code != http.StatusUpgradeRequired {
		t.Fatalf("incompatible report status = %d, want 426", recorder.Code)
	}
	if contentType := recorder.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "application/json") {
		t.Fatalf("incompatible report content type = %q, want application/json", contentType)
	}
}

func TestReportEndpointsRateLimitByClientAndPath(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	limiter := newRateLimiter(1, 1, time.Minute)
	defer limiter.Stop()
	api := reportAPI{store: store, limiter: limiter, config: DefaultConfig()}
	for i, eventID := range []string{"random-event-id-4001", "random-event-id-4002"} {
		request := postJSON("/1.2.3/reports/crash", `{"event_id":"`+eventID+`","app_version":"1.2.3","platform":"linux","arch":"amd64","reason_code":"segfault","symbols":[]}`)
		recorder := httptest.NewRecorder()
		api.crash(recorder, request)
		want := http.StatusCreated
		if i == 1 {
			want = http.StatusTooManyRequests
		}
		if recorder.Code != want {
			t.Fatalf("request %d status = %d, want %d: %s", i, recorder.Code, want, recorder.Body.String())
		}
	}
}

func TestReportEndpointsRateLimitIPv6ByPrefix(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	limiter := newRateLimiter(1, 1, time.Minute)
	defer limiter.Stop()
	api := reportAPI{store: store, limiter: limiter, config: DefaultConfig()}
	crash := `{"event_id":"random-event-id-4101","app_version":"1.2.3","platform":"linux","arch":"amd64","reason_code":"segfault","symbols":[]}`
	feedback := `{"event_id":"random-event-id-4102","category":"bug","subject":"Subject","body":"Body"}`
	for _, test := range []struct {
		name, remote, path, body string
		handler                  http.HandlerFunc
		want                     int
	}{
		{"first address", "[2001:db8:1:200::1]:1234", "/1.2.3/reports/crash", crash, api.crash, http.StatusCreated},
		{"same /56", "[2001:db8:1:2ff::2]:1234", "/1.2.3/reports/crash", crash, api.crash, http.StatusTooManyRequests},
		{"another /56", "[2001:db8:1:300::1]:1234", "/1.2.3/reports/crash", crash, api.crash, http.StatusCreated},
		{"another endpoint", "[2001:db8:1:200::1]:1234", "/1.2.3/reports/feedback", feedback, api.feedback, http.StatusCreated},
	} {
		request := postJSON(test.path, test.body)
		request.RemoteAddr = test.remote
		recorder := httptest.NewRecorder()
		test.handler(recorder, request)
		if recorder.Code != test.want {
			t.Fatalf("%s status = %d, want %d: %s", test.name, recorder.Code, test.want, recorder.Body.String())
		}
	}
}

// Anything the request limits accept must also fit in the store. Otherwise the
// client is told to retry a report that can never be saved.
func TestLargestAcceptedReportsAreStored(t *testing.T) {
	dir := t.TempDir()
	store, err := newReportStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	handler := reportTestHandler(t, store)
	post := func(path, body string) {
		t.Helper()
		if len(body) > maxRequestBytes {
			t.Fatalf("%s test body is %d bytes, over the request limit", path, len(body))
		}
		request := httptest.NewRequest(http.MethodPost, apiPrefix+path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.RemoteAddr = "198.51.100.10:1234"
		request.TLS = &tls.ConnectionState{}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusCreated {
			t.Fatalf("%s status = %d: %s", path, recorder.Code, recorder.Body.String())
		}
	}

	symbols := slices.Repeat([]string{strings.Repeat("<", 120)}, 48)
	post("/reports/crash", `{"client_version":"1.2.3","compatibility_id":"antistatic-v1","event_id":"random-event-id-6001","platform":"linux","arch":"amd64","reason_code":"segfault","symbols":["`+strings.Join(symbols, `","`)+`"]}`)

	// The decoder turns each invalid byte into a three-byte replacement
	// character, and the encoder writes each three-byte line separator as six.
	// Both together grow a feedback body further than any other valid text.
	feedback := []string{
		strings.Repeat("<", 6000),
		strings.Repeat("\u2028", 1950) + strings.Repeat("\xff", 4050),
	}
	for i, body := range feedback {
		post("/reports/feedback", fmt.Sprintf(`{"client_version":"1.2.3","compatibility_id":"antistatic-v1","event_id":"random-event-id-610%d","category":"bug","subject":"Subject","body":"%s"}`, i, body))
	}

	// Startup compaction rewrites every retained record.
	reopened, err := newReportStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	crashes, err := reopened.crashes()
	if err != nil || len(crashes) != 1 || !slices.Equal(crashes[0].Symbols, symbols) {
		t.Fatalf("reopened crashes = %#v, %v", crashes, err)
	}
	records, err := reopened.feedback()
	if err != nil || len(records) != len(feedback) {
		t.Fatalf("reopened feedback count = %d, %v, want %d", len(records), err, len(feedback))
	}
	for i, body := range feedback {
		if records[i].Body != string([]rune(body)) {
			t.Fatalf("feedback %d changed in storage", i)
		}
	}
}
