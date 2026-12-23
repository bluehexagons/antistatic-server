package main

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

func adminRequest(method, target, username, password string, secure bool) *http.Request {
	request := httptest.NewRequest(method, target, nil)
	request.RemoteAddr = "198.51.100.10:1234"
	if secure {
		request.TLS = &tls.ConnectionState{}
	}
	if username != "" || password != "" {
		request.SetBasicAuth(username, password)
	}
	return request
}

func newTestAdmin(store *reportStore, features FeatureConfig) http.Handler {
	config := applicationConfig{Store: store, AdminUsername: "operator", AdminPassword: "password", Game: DefaultConfig()}
	config.Game.Features = features
	return newAdminHandler(config, newLobbyHandler(config.Game))
}

// adminPage requests an admin page as the operator.
func adminPage(admin http.Handler, target string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	admin.ServeHTTP(recorder, adminRequest(http.MethodGet, target, "operator", "password", true))
	return recorder
}

func TestAdminRequiresTLSAndConstantTimeCredentials(t *testing.T) {
	admin := securityHeaders(newTestAdmin(nil, DefaultConfig().Features))
	recorder := httptest.NewRecorder()
	admin.ServeHTTP(recorder, adminRequest(http.MethodGet, "/admin/", "operator", "password", false))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("insecure admin status = %d, want 400", recorder.Code)
	}

	recorder = httptest.NewRecorder()
	admin.ServeHTTP(recorder, adminRequest(http.MethodGet, "/admin/", "operator", "wrong", true))
	if recorder.Code != http.StatusUnauthorized || recorder.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("bad auth response = %d, challenge %q", recorder.Code, recorder.Header().Get("WWW-Authenticate"))
	}
	if recorder.Header().Get("Cache-Control") != "no-store" || recorder.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("admin privacy headers = cache %q referrer %q", recorder.Header().Get("Cache-Control"), recorder.Header().Get("Referrer-Policy"))
	}
	if recorder.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("admin response has wildcard CORS: %q", recorder.Header().Get("Access-Control-Allow-Origin"))
	}
	if !strings.Contains(recorder.Header().Get("Content-Security-Policy"), "style-src 'self'") {
		t.Fatalf("admin CSP = %q", recorder.Header().Get("Content-Security-Policy"))
	}

	recorder = httptest.NewRecorder()
	admin.ServeHTTP(recorder, adminRequest(http.MethodGet, "/admin/", "operator", "password", true))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "storage is unavailable") {
		t.Fatalf("authenticated unavailable admin = %d: %s", recorder.Code, recorder.Body.String())
	}
	request := adminRequest(http.MethodGet, "/admin/", "operator", "password", true)
	request.Header.Add("Authorization", request.Header.Get("Authorization"))
	recorder = httptest.NewRecorder()
	admin.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("ambiguous admin authorization status = %d, want 401", recorder.Code)
	}

	recorder = httptest.NewRecorder()
	admin.ServeHTTP(recorder, adminRequest(http.MethodGet, "/admin/style.css", "", "", true))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated stylesheet status = %d, want 401", recorder.Code)
	}
}

func TestAdminRegistersOnlyEnabledReportSections(t *testing.T) {
	features := FeatureConfig{CrashReports: true}
	store, err := newReportStoreForFeatures(t.TempDir(), features)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	admin := newTestAdmin(store, features)

	overview := httptest.NewRecorder()
	admin.ServeHTTP(overview, adminRequest(http.MethodGet, "/admin/", "operator", "password", true))
	if overview.Code != http.StatusOK {
		t.Fatalf("overview status = %d: %s", overview.Code, overview.Body.String())
	}
	body := overview.Body.String()
	if !strings.Contains(body, "/admin/crash") || strings.Contains(body, "/admin/feedback") || strings.Contains(body, "/admin/gameplay") {
		t.Fatalf("overview did not match enabled report sections: %s", body)
	}

	disabled := httptest.NewRecorder()
	admin.ServeHTTP(disabled, adminRequest(http.MethodGet, "/admin/feedback", "operator", "password", true))
	if disabled.Code != http.StatusNotFound {
		t.Fatalf("disabled admin section status = %d, want 404", disabled.Code)
	}
}

func TestAdminEscapesStoredFeedback(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	related, _, err := store.appendCrash(validCrashRequest("random-related-0001"))
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := store.appendFeedback(feedbackRequest{
		RelatedReportID: related,
		EventID:         "random-event-id-4001", Category: "feedback", Subject: `<script>alert("subject")</script>`, Body: `<img src=x onerror=alert("body")>`,
	}, "1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	admin := newTestAdmin(store, DefaultConfig().Features)
	recorder := httptest.NewRecorder()
	admin.ServeHTTP(recorder, adminRequest(http.MethodGet, "/admin/feedback/"+id, "operator", "password", true))
	if recorder.Code != http.StatusOK {
		t.Fatalf("feedback detail status = %d: %s", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if strings.Contains(body, "<script>") || strings.Contains(body, "<img src=x") {
		t.Fatalf("admin rendered unescaped feedback: %s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;") || !strings.Contains(body, "&lt;img") {
		t.Fatalf("admin did not render escaped feedback: %s", body)
	}
	if !strings.Contains(body, `href="/admin/crash/`+related+`"`) {
		t.Fatal("missing link to related crash")
	}
	for _, target := range []string{"/admin/feedback", "/admin/feedback/" + id} {
		admin := newTestAdmin(store, FeatureConfig{FeedbackReports: true})
		recorder := httptest.NewRecorder()
		admin.ServeHTTP(recorder, adminRequest(http.MethodGet, target, "operator", "password", true))
		body := recorder.Body.String()
		if recorder.Code != http.StatusOK || strings.Contains(body, "/admin/crash") || strings.Contains(body, "<script>") ||
			!strings.Contains(body, "&lt;script&gt;") || strings.Contains(body, "random-event-id-4001") {
			t.Errorf("%s did not isolate feedback: %d %s", target, recorder.Code, body)
		}
	}
}

func TestAdminAcceptsForwardedHTTPSOnlyFromTrustedProxy(t *testing.T) {
	previousTrustProxy := trustProxy
	previousRanges := trustedProxyRanges
	defer func() {
		trustProxy = previousTrustProxy
		trustedProxyRanges = previousRanges
	}()
	trustProxy = true
	if err := setTrustedProxyCIDRs("10.0.0.0/8"); err != nil {
		t.Fatal(err)
	}
	admin := newTestAdmin(nil, DefaultConfig().Features)
	for _, test := range []struct {
		remote string
		tls    bool
		proto  []string
		want   int
	}{
		{"10.1.2.3:1234", false, []string{"https"}, http.StatusOK},
		{"10.1.2.3:1234", false, []string{"https", "http"}, http.StatusBadRequest},
		{"10.1.2.3:1234", true, []string{"https"}, http.StatusOK},
		{"10.1.2.3:1234", true, []string{"http"}, http.StatusBadRequest},
		{"10.1.2.3:1234", true, nil, http.StatusBadRequest},
		{"10.1.2.3:1234", true, []string{"https, http"}, http.StatusBadRequest},
		{"198.51.100.10:1234", true, []string{"http"}, http.StatusOK},
		{"198.51.100.10:1234", false, []string{"https"}, http.StatusBadRequest},
	} {
		request := adminRequest(http.MethodGet, "/admin/", "operator", "password", test.tls)
		request.RemoteAddr = test.remote
		for _, proto := range test.proto {
			request.Header.Add("X-Forwarded-Proto", proto)
		}
		recorder := httptest.NewRecorder()
		admin.ServeHTTP(recorder, request)
		if recorder.Code != test.want {
			t.Fatalf("remote %s status = %d, want %d", test.remote, recorder.Code, test.want)
		}
	}
}

func TestAdminCategoryReadsAndStorageErrors(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	crashID, _, err := store.appendCrash(validCrashRequest("random-admin-crash-0001"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(store.collectionPath(feedbackCollection)); err != nil {
		t.Fatal(err)
	}
	admin := newTestAdmin(store, DefaultConfig().Features)
	for _, target := range []string{"/admin/crash", "/admin/crash/" + crashID} {
		recorder := httptest.NewRecorder()
		admin.ServeHTTP(recorder, adminRequest(http.MethodGet, target, "operator", "password", true))
		if recorder.Code != http.StatusOK {
			t.Fatalf("category-local read %s status = %d: %s", target, recorder.Code, recorder.Body.String())
		}
	}
	// The overview still shows the server's state and the other collections.
	for target, want := range map[string]struct {
		status int
		text   string
	}{
		"/admin/":         {http.StatusOK, "Feedback can&#39;t be read."},
		"/admin/feedback": {http.StatusServiceUnavailable, "storage unavailable"},
	} {
		logs := captureLog(t)
		recorder := adminPage(admin, target)
		if recorder.Code != want.status || !strings.Contains(recorder.Body.String(), want.text) {
			t.Fatalf("storage error %s response = %d: %s", target, recorder.Code, recorder.Body.String())
		}
		if len(logs.records) != 1 || logs.records[0].Level != "ERROR" || !strings.Contains(logs.records[0].Error, "feedback.jsonl") {
			t.Fatalf("storage error %s logged %+v, want the cause", target, logs.records)
		}
	}
}

func TestAdminBoundsRenderedRows(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	firstID := ""
	lastID := ""
	for i := range maxAdminRows + 1 {
		id, _, err := store.appendCrash(validCrashRequest(fmt.Sprintf("random-admin-event-%04d", i)))
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			firstID = id
		}
		lastID = id
	}
	admin := newTestAdmin(store, DefaultConfig().Features)
	recorder := httptest.NewRecorder()
	admin.ServeHTTP(recorder, adminRequest(http.MethodGet, "/admin/crash?view=list", "operator", "password", true))
	if recorder.Code != http.StatusOK {
		t.Fatalf("crash list status = %d: %s", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if strings.Contains(body, firstID) || !strings.Contains(body, lastID) {
		t.Fatalf("bounded crash list did not retain latest rows: first=%q last=%q", firstID, lastID)
	}
	if rows := strings.Count(body, "<tr>") - 1; rows != maxAdminRows {
		t.Fatalf("rendered crash rows = %d, want %d", rows, maxAdminRows)
	}
	if !strings.Contains(body, `rel="next" href="/admin/crash?page=2&amp;view=list"`) || !strings.Contains(body, fmt.Sprintf("1–%d of %d<", maxAdminRows, maxAdminRows+1)) {
		t.Error("first page does not lead to older records")
	}
	older := httptest.NewRecorder()
	admin.ServeHTTP(older, adminRequest(http.MethodGet, "/admin/crash?page=2&view=list", "operator", "password", true))
	body = older.Body.String()
	if older.Code != http.StatusOK || !strings.Contains(body, firstID) || strings.Contains(body, lastID) ||
		strings.Count(body, "<tr>") != 2 || !strings.Contains(body, `href="/admin/crash?page=1&amp;view=list"`) || strings.Contains(body, `rel="next"`) {
		t.Fatalf("unexpected last page: %d %s", older.Code, body)
	}
	detail := httptest.NewRecorder()
	admin.ServeHTTP(detail, adminRequest(http.MethodGet, "/admin/crash/"+firstID, "operator", "password", true))
	if detail.Code != http.StatusOK || !strings.Contains(detail.Body.String(), `href="/admin/crash?page=2&amp;view=list"`) {
		t.Fatalf("missing return link on detail page: %d %s", detail.Code, detail.Body.String())
	}
	overview := httptest.NewRecorder()
	admin.ServeHTTP(overview, adminRequest(http.MethodGet, "/admin/", "operator", "password", true))
	if overview.Code != http.StatusOK || !strings.Contains(overview.Body.String(), fmt.Sprintf(`Crash reports</a></td>
                <td class="number">%d</td><td class="number">%d<`, maxAdminRows+1, maxAdminRows+1)) {
		t.Fatalf("overview did not report full streaming count: %d %s", overview.Code, overview.Body.String())
	}
}

func TestAdminOverviewCountsEachCollection(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf(`{"id":"record","server_time":%q}`+"\n", roundedStoreTime(time.Now()).Format(time.RFC3339))
	for i, collection := range storeCollections {
		if err := os.WriteFile(store.collectionPath(collection), []byte(strings.Repeat(line, i+1)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	admin := newTestAdmin(store, DefaultConfig().Features)
	recorder := httptest.NewRecorder()
	admin.ServeHTTP(recorder, adminRequest(http.MethodGet, "/admin/", "operator", "password", true))
	for i, name := range []string{"Crash reports", "Feedback", "Gameplay samples", "Performance samples", "Netplay reports"} {
		if want := fmt.Sprintf(`%s</a></td>
                <td class="number">%d</td><td class="number">%d<`, name, i+1, i+1); !strings.Contains(recorder.Body.String(), want) {
			t.Errorf("overview is missing %q: %d %s", want, recorder.Code, recorder.Body.String())
		}
	}
}

func TestAdminRendersGameplayPerformanceAndNetplayRecords(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	online, completed := true, true
	if _, err := store.appendGameplay(gameplayRequest{
		EventID: "random-admin-gameplay-0001", Mode: "versus", Stage: "ruins",
		Character: "carbon", OpponentCharacter: "silicon", Online: &online,
		Completed: &completed, DurationFrames: 3600, LocalPlayers: 1, Result: "win",
	}, "1.2.3"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.appendPerformance(performanceRequest{
		EventID: "random-admin-performance-01", Platform: "linux", Arch: "x86_64",
		RendererFamily: "vulkan", GPUVendor: "amd", MemoryGiBBucket: "16-31",
		CPUCoresBucket: "5-8", ResolutionBucket: "1440p", SampleFrames: 600,
		FrameMsAvg: 8.2, FrameMsP95: 11.4,
	}, "1.2.3"); err != nil {
		t.Fatal(err)
	}
	if err := store.appendNetplay(netplayRecord{
		recordHeader: recordHeader{ID: "nr-0123456789abcdef", AppVersion: "1.2.3"}, Event: "match_connected",
	}); err != nil {
		t.Fatal(err)
	}

	admin := newTestAdmin(store, DefaultConfig().Features)
	for _, test := range []struct {
		target string
		want   string
	}{
		{target: "/admin/gameplay?view=list", want: "carbon / silicon"},
		{target: "/admin/performance?view=list", want: "vulkan / amd"},
		{target: "/admin/netplay", want: "match_connected"},
	} {
		recorder := httptest.NewRecorder()
		admin.ServeHTTP(recorder, adminRequest(http.MethodGet, test.target, "operator", "password", true))
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), test.want) {
			t.Fatalf("%s response = %d, missing %q: %s", test.target, recorder.Code, test.want, recorder.Body.String())
		}
	}
}

func TestAdminChallengeScopeAndResponsePolicy(t *testing.T) {
	app, err := newApplicationHandler(applicationConfig{AdminUsername: "operator", AdminPassword: "pass:word"}, newTestLobbyHandler())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	limiter := newRateLimiter(60, 120, time.Minute)
	t.Cleanup(limiter.Stop)
	handler := newHTTPHandler(app, limiter, &httpTraffic{})
	for _, test := range []struct {
		method, target string
		secure, auth   bool
		want           int
	}{
		{"GET", "/admin", false, false, 400},
		{"GET", "/admin?discard=yes", true, false, 308},
		{"HEAD", "/admin", true, true, 308},
		{"POST", "/admin", true, false, 405},
		{"GET", "/admin/", true, false, 401},
		{"GET", "/admin/", true, true, 200},
		{"GET", "/admin/style.css", true, true, 200},
		{"GET", "/admin/unknown", true, true, 404},
		{"OPTIONS", "/admin/%2e%2e/health", true, false, 401},
		{"GET", "/admin/%2e%2e/health", true, true, 404},
	} {
		req := adminRequest(test.method, test.target, "", "", test.secure)
		if test.auth {
			req.SetBasicAuth("operator", "pass:word")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		h := rec.Header()
		if rec.Code != test.want || (h.Get("WWW-Authenticate") != "") != (test.want == 401) {
			t.Errorf("%+v got %d, challenge %q", test, rec.Code, h.Get("WWW-Authenticate"))
		}
		if test.want == 308 && h.Get("Location") != "/admin/" {
			t.Errorf("%+v redirected to %q", test, h.Get("Location"))
		}
		if h.Get("Access-Control-Allow-Origin") != "" || h.Get("Cache-Control") != "no-store" ||
			h.Get("Cross-Origin-Resource-Policy") != "same-origin" || h.Get("Cross-Origin-Opener-Policy") != "same-origin" ||
			!strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'; style-src 'self'; img-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'") {
			t.Errorf("%+v unexpected headers %v", test, h)
		}
	}
}

func TestAdminRejectsInvalidBasicCredentialsAtStartup(t *testing.T) {
	for _, credentials := range []struct{ user, password string }{
		{"operator:name", "secret"},
		{"operator\t", "secret"},
		{"operator", "secret\n"},
		{"operator", "secret\x7f"},
	} {
		config := applicationConfig{AdminUsername: credentials.user, AdminPassword: credentials.password}
		if err := config.validateAdminCredentials(); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("expected a configuration error without credentials, got %v", err)
		}
	}
}

func TestAdminEmptyAndInvalidPages(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	admin := newTestAdmin(store, DefaultConfig().Features)
	for _, collection := range storeCollections {
		rec := httptest.NewRecorder()
		admin.ServeHTTP(rec, adminRequest(http.MethodGet, "/admin/"+string(collection), "operator", "password", true))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "No records retained") || strings.Contains(rec.Body.String(), "<table>") {
			t.Errorf("empty %s: %d %s", collection, rec.Code, rec.Body.String())
		}
	}
	for query, want := range map[string]int{
		"page=": 400, "page=0": 400, "page=-1": 400, "page=1&page=2": 400,
		"page=%zz": 400, "page=invalid": 400, "page=999999999999999999999": 400,
		"page=2": 303, "page=2147483647": 303, "q=1&q=2": 400, "q=" + strings.Repeat("x", maxAdminFilterLength+1): 400,
	} {
		rec := httptest.NewRecorder()
		admin.ServeHTTP(rec, adminRequest(http.MethodGet, "/admin/crash?view=list&"+query, "operator", "password", true))
		if rec.Code != want {
			t.Errorf("%s status = %d, want %d", query, rec.Code, want)
		}
		if location := rec.Header().Get("Location"); want == http.StatusSeeOther && location != "/admin/crash?page=1&view=list" {
			t.Errorf("%s leads to %q, want the last page", query, location)
		}
	}
}

func TestAdminFiltersReports(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	ids := map[string]string{}
	for i, subject := range []string{"Audio crackles", "Controller <b>stuck</b>", "Audio & controller"} {
		id, _, err := store.appendFeedback(feedbackRequest{
			EventID: fmt.Sprintf("random-filter-event-%04d", i), Category: "bug", Subject: subject, Body: "Since the update",
		}, "1.2.3")
		if err != nil {
			t.Fatal(err)
		}
		ids[subject] = id
	}
	admin := newTestAdmin(store, DefaultConfig().Features)
	for query, want := range map[string][]string{
		"":                       {"Audio crackles", "Controller <b>stuck</b>", "Audio & controller"},
		"q=+":                    {"Audio crackles", "Controller <b>stuck</b>", "Audio & controller"},
		"q=AUDIO":                {"Audio crackles", "Audio & controller"},
		"q=controller+update":    {"Controller <b>stuck</b>", "Audio & controller"},
		"q=audio+controller+bug": {"Audio & controller"},
		"q=random-filter-event":  {},
		"q=<script>":             {},
	} {
		recorder := adminPage(admin, "/admin/feedback?"+strings.NewReplacer("<", "%3C", ">", "%3E").Replace(query))
		body := recorder.Body.String()
		if recorder.Code != http.StatusOK || strings.Contains(body, "<script>") {
			t.Fatalf("%q = %d: %s", query, recorder.Code, body)
		}
		if shown := strings.Count(body, "<tr>") - 1; max(0, shown) != len(want) {
			t.Errorf("%q shows %d reports, want %d", query, shown, len(want))
		}
		for _, subject := range want {
			if !strings.Contains(body, ids[subject]) {
				t.Errorf("%q does not show %q", query, subject)
			}
		}
		if len(want) == 0 && !strings.Contains(body, "Nothing here matches") {
			t.Errorf("%q does not say that nothing matches", query)
		}
	}

	oldest, middle, newest := ids["Audio crackles"], ids["Controller <b>stuck</b>"], ids["Audio & controller"]
	for id, want := range map[string][2]string{
		oldest: {"<span>Older →</span>", `rel="prev" href="/admin/feedback/` + middle},
		middle: {`rel="next" href="/admin/feedback/` + oldest, `rel="prev" href="/admin/feedback/` + newest},
		newest: {"<span>← Newer</span>", `rel="next" href="/admin/feedback/` + middle},
	} {
		body := adminPage(admin, "/admin/feedback/"+id).Body.String()
		if !strings.Contains(body, want[0]) || !strings.Contains(body, want[1]) {
			t.Errorf("report does not lead to its neighbors %q: %s", want, body)
		}
	}
}

func TestAdminLinksKeepOtherChoices(t *testing.T) {
	handler, _ := newTestService(t)
	for i := range maxAdminRows + 1 {
		request(handler, http.MethodGet, fmt.Sprintf("/missing/%d", i))
	}
	body := adminPage(handler, "/admin/missing?q=missing&sort=recent&page=2").Body.String()
	for _, want := range []string{
		`href="/admin/missing?page=2&amp;q=missing&amp;sort=recent">Refresh`,
		`href="/admin/missing?page=1&amp;q=missing&amp;sort=recent"`,
		`href="/admin/missing?q=missing">Most requested`,
		`href="/admin/missing?sort=recent">Clear the filter`,
		`<input type="hidden" name="sort" value="recent">`,
		`value="missing"`,
		fmt.Sprintf("%d–%d of %d matching", maxAdminRows+1, maxAdminRows+1, maxAdminRows+1),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
	if strings.Contains(body, `rel="next"`) || strings.Contains(body, `name="page"`) {
		t.Error("the last page leads further, or a new filter keeps the page number")
	}
}

func TestAdminErrorsKeepTheNavigation(t *testing.T) {
	handler, lobby := newTestService(t)
	for target, want := range map[string]struct {
		status        int
		message, link string
	}{
		"/admin/unknown":                {http.StatusNotFound, "Page not found", `href="/admin/">Open the overview`},
		"/admin/crash/cr-expired":       {http.StatusNotFound, "Report not found", `href="/admin/crash?view=list">See the retained ones`},
		"/admin/errors?status=<b>":      {http.StatusBadRequest, "Invalid status", `href="/admin/errors">Open Errors from the start`},
		"/admin/crash?view=list&page=0": {http.StatusBadRequest, "Invalid page number", `href="/admin/crash">Open Crash reports from the start`},
		"/admin/traffic?refresh=0.1":    {http.StatusBadRequest, "Invalid refresh", `href="/admin/traffic">Open Requests from the start`},
	} {
		page := adminPage(handler, strings.NewReplacer("<", "%3C", ">", "%3E").Replace(target))
		body := page.Body.String()
		if page.Code != want.status || !strings.Contains(body, "<h1>"+want.message+"</h1>") || !strings.Contains(body, want.link) ||
			!strings.Contains(body, `<nav id="menu"`) || page.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s = %d: %s", target, page.Code, body)
		}
		// The traffic statistics have the message, not the start of the page.
		if cause := lobby.Metrics.traffic.snapshot(time.Now()).Causes[0].Key; cause.Status != want.status || cause.Message != want.message {
			t.Errorf("%s was counted as %+v", target, cause)
		}
	}
	// Only the errors count towards the rates.
	adminPage(handler, "/admin/")
	hours := lobby.Metrics.traffic.snapshot(time.Now()).Hours
	if hour := hours[len(hours)-1]; hour.Requests != 5 || hour.ClientErrors != 5 {
		t.Errorf("traffic this hour = %+v, want only the 5 errors", hour)
	}
}

func TestAdminStylesheetIsCachedByVersion(t *testing.T) {
	admin := newTestAdmin(nil, DefaultConfig().Features)
	link := regexp.MustCompile(`href="(/admin/style\.css\?v=[0-9a-f]{16})"`).FindStringSubmatch(adminPage(admin, "/admin/").Body.String())
	if link == nil {
		t.Fatal("the page does not link to a version of the stylesheet")
	}
	for target, want := range map[string]string{
		link[1]:                 "private, max-age=31536000, immutable",
		"/admin/style.css":      "no-store",
		"/admin/style.css?v=":   "no-store",
		"/admin/style.css?v=01": "no-store",
	} {
		page := adminPage(admin, target)
		if got := page.Header().Get("Cache-Control"); page.Code != http.StatusOK || got != want {
			t.Errorf("%s = %d with cache policy %q, want %q", target, page.Code, got, want)
		}
	}
}

func TestAdminRefreshesOnRequest(t *testing.T) {
	admin := newTestAdmin(nil, DefaultConfig().Features)
	const refresh = `<meta http-equiv="refresh" content="30">`
	if body := adminPage(admin, "/admin/errors?status=5xx").Body.String(); strings.Contains(body, refresh) ||
		!strings.Contains(body, `href="/admin/errors?refresh=30&amp;status=5xx"`) {
		t.Errorf("page refreshes unasked, or does not offer to: %s", body)
	}
	if body := adminPage(admin, "/admin/errors?status=5xx&refresh=30").Body.String(); !strings.Contains(body, refresh) ||
		!strings.Contains(body, `<input type="hidden" name="refresh" value="30">`) || !strings.Contains(body, "Stop updating") {
		t.Errorf("page does not refresh, or does not offer to stop: %s", body)
	}
}
