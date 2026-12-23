package main

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAdminShowsTraffic(t *testing.T) {
	handler, _ := newTestService(t)
	for range 3 {
		request(handler, http.MethodGet, "/wp-login.php?user=visitor")
	}
	request(handler, http.MethodGet, "/%3Cscript%3E")
	request(handler, http.MethodGet, "/events")

	for target, wanted := range map[string][]string{
		"/admin/traffic":                      {"<dt>Not found</dt><dd>4<", "Client errors (4xx): 4", `href="/admin/traffic?window=1h"`},
		"/admin/traffic?window=1h":            {"<dt>Not found</dt><dd>4<", "Client errors (4xx): 4"},
		"/admin/traffic?window=14d":           {"<dt>Not found</dt><dd>4<", "Client errors (4xx): 4", `href="/admin/traffic?view=table&amp;window=14d"`},
		"/admin/traffic?window=1h&view=table": {"<dt>Not found</dt><dd>4<", "Requests over time"},
		"/admin/errors":                       {"Invalid path", ">404<"},
		"/admin/errors?status=4xx":            {"Invalid path"},
		"/admin/errors?status=5xx":            {"No error responses."},
		"/admin/missing":                      {"/wp-login.php", "/%3Cscript%3E"},
		"/admin/missing?q=LOGIN":              {"/wp-login.php"},
		"/admin/routes":                       {"GET /events"},
		"/admin/routes?sort=errors":           {"GET /events"},
	} {
		page := adminPage(handler, target)
		body := page.Body.String()
		if page.Code != http.StatusOK {
			t.Fatalf("%s = %d: %s", target, page.Code, body)
		}
		for _, want := range wanted {
			if !strings.Contains(body, want) {
				t.Errorf("%s is missing %q", target, want)
			}
		}
		if strings.Contains(body, "user=visitor") {
			t.Errorf("%s shows a query string", target)
		}
	}

	// Admin pages have a mux of their own, whose patterns include the method.
	adminPage(handler, "/admin/crash/unknown")
	if body := adminPage(handler, "/admin/routes").Body.String(); !strings.Contains(body, "<code>GET /admin/traffic</code>") ||
		!strings.Contains(body, "/admin/crash/{id}") {
		t.Errorf("admin routes are not named: %s", body)
	}

	byCount, byTime := adminPage(handler, "/admin/missing").Body.String(), adminPage(handler, "/admin/missing?sort=recent").Body.String()
	if popular, latest := "/wp-login.php", "/%3Cscript%3E"; strings.Index(byCount, popular) > strings.Index(byCount, latest) ||
		strings.Index(byTime, popular) < strings.Index(byTime, latest) {
		t.Error("missing URLs are not in the requested order")
	}
	for _, target := range []string{
		"/admin/traffic?window=1y", "/admin/traffic?window=", "/admin/traffic?window=1h&window=24h", "/admin/traffic?%zz", "/admin/missing?sort=name",
		"/admin/traffic?view=list", "/admin/errors?status=404", "/admin/log?level=info", "/admin/routes?sort=", "/admin/hours?view=",
	} {
		if got := adminPage(handler, target).Code; got != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", target, got)
		}
	}
}

func TestAdminPagesWorkWithoutData(t *testing.T) {
	handler, _ := newTestService(t)
	home := adminPage(handler, "/admin/").Body.String()
	links := regexp.MustCompile(`<li><a href="(/admin/[a-z]*)"`).FindAllStringSubmatch(home, -1)
	if len(links) != 16 {
		t.Fatalf("navigation has %d pages, want 16: %s", len(links), home)
	}
	for _, link := range links {
		for _, target := range []string{link[1], link[1] + "?view=table"} {
			page := adminPage(handler, target)
			body := page.Body.String()
			if page.Code != http.StatusOK || !strings.Contains(body, `href="`+link[1]+`" aria-current="page"`) || strings.Count(body, "<h1>") != 1 {
				t.Errorf("%s = %d: %s", target, page.Code, body)
			}
			// The policy of these pages blocks both.
			if regexp.MustCompile(`<script|\sstyle=`).MatchString(body) {
				t.Errorf("%s has a script or an inline style", target)
			}
		}
	}
}

func TestAdminOverviewBringsUpProblems(t *testing.T) {
	handler, lobby := newTestService(t)
	if body := adminPage(handler, "/admin/").Body.String(); !strings.Contains(body, "No server errors in the last hour") {
		t.Errorf("a healthy server has notices: %s", body)
	}
	request := httptest.NewRequest(http.MethodGet, "/events", nil)
	lobby.Metrics.traffic.record(request, &observedResponse{status: http.StatusInternalServerError, route: "/events"}, time.Now(), 0)
	if body := adminPage(handler, "/admin/").Body.String(); !strings.Contains(body, "A server error in the last hour.") ||
		!strings.Contains(body, `href="/admin/errors?status=5xx"`) || strings.Contains(body, "No server errors") {
		t.Errorf("a server error is not brought up: %s", body)
	}
	lobby.Mu.Lock()
	for i := range maxMatchmakingQueues * adminCapacityNotice / 100 {
		lobby.Queues[matchmakingPool{Queue: strconv.Itoa(i)}] = &MatchmakingQueue{}
	}
	lobby.Mu.Unlock()
	if body := adminPage(handler, "/admin/").Body.String(); !strings.Contains(body, "Queues with statistics: 8,000 of 10,000 in use.") {
		t.Errorf("a nearly full limit is not brought up: %s", body)
	}
}

func TestAdminFormats(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567"} {
		if got := formatCount(n); got != want {
			t.Errorf("count %d = %q, want %q", n, got, want)
		}
	}
	for shares, want := range map[[2]int64]string{
		{0, 0}: "–", {0, 5}: "0%", {5, 5}: "100%", {1, 3}: "33.3%", {1, 5000}: "<0.1%", {4999, 5000}: ">99.9%",
	} {
		if got := formatPercent(shares[0], shares[1]); got != want {
			t.Errorf("percent %v = %q, want %q", shares, got, want)
		}
	}
	for d, want := range map[time.Duration]string{
		0: "0 s", 200 * time.Microsecond: "<1 ms", 12 * time.Millisecond: "12 ms", time.Second: "1 s", 2590 * time.Millisecond: "2.5 s",
		90 * time.Second: "90 s", 150 * time.Second: "2 min 30 s", 2 * time.Hour: "2 h", 27*time.Hour + 5*time.Minute: "27 h 5 min", 75 * time.Hour: "3 days 3 h",
	} {
		if got := formatDuration(d); got != want {
			t.Errorf("duration %v = %q, want %q", d, got, want)
		}
	}
}

func TestAdminChartFitsItsColumns(t *testing.T) {
	for highest, want := range map[int64]int64{0: 2, 1: 2, 3: 4, 10: 10, 11: 20, 601: 800} {
		if got := chartScale(highest); got != want {
			t.Errorf("scale for %d = %d, want %d", highest, got, want)
		}
	}
	chart := newAdminChart("Test", []chartSeries{{"a", "A"}, {"b", "B"}}, []chartColumn{
		{Label: "first", Values: []int64{0, 0}}, {Label: "second", Values: []int64{999, 1}}, {Label: "third", Values: []int64{1, 0}},
	})
	if len(chart.Columns[0].Bars) != 0 || len(chart.Columns[1].Bars) != 2 || len(chart.Columns[2].Bars) != 1 {
		t.Fatalf("columns = %+v", chart.Columns)
	}
	for _, column := range chart.Columns {
		for _, bar := range column.Bars {
			if bar.Y < 0 || bar.Height < chartSliver || bar.Y+bar.Height > 100 || bar.X < column.X || bar.X+bar.Width > column.X+column.Slot {
				t.Errorf("%s bar lies outside its column: %+v", column.Label, bar)
			}
		}
	}
	if lower, upper := chart.Columns[1].Bars[0], chart.Columns[1].Bars[1]; upper.Y+upper.Height > lower.Y {
		t.Errorf("stacked bars overlap: %+v %+v", lower, upper)
	}
}
