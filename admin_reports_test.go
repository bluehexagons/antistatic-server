package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// newTestReports is an admin UI over the given records, which are stored as
// they are.
func newTestReports[T any](t *testing.T, collection storeCollection, records ...T) http.Handler {
	t.Helper()
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	var lines []byte
	for _, record := range records {
		line, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(append(lines, line...), '\n')
	}
	if err := os.WriteFile(store.collectionPath(collection), lines, 0o600); err != nil {
		t.Fatal(err)
	}
	return newTestAdmin(store, DefaultConfig().Features)
}

func testHeader(n int, age time.Duration, version string) recordHeader {
	return recordHeader{ID: fmt.Sprintf("report-%d", n), ServerTime: time.Now().Add(-age), AppVersion: version}
}

func TestAdminSummarizesReports(t *testing.T) {
	const day = 24 * time.Hour
	admin := newTestReports(t, crashCollection,
		crashRecord{testHeader(1, 80*day, "0.9.0"), "linux", "x64", "segfault", []string{"Vector<int, 4>::at", "main"}},
		crashRecord{testHeader(2, 3*day, "1.0.0"), "windows", "x64", "segfault", []string{"Vector<int, 4>::at"}},
		crashRecord{testHeader(3, time.Hour, "1.0.0"), "windows", "arm64", "segfault_in_driver", nil},
	)
	body := adminPage(admin, "/admin/crash").Body.String()
	for _, want := range []string{
		"<dt>Reports</dt><dd>3<", "<dt>Last 24 hours</dt><dd>1<", "<dt>Last 7 days</dt><dd>2<",
		`href="/admin/crash?q=reason%3Asegfault">segfault</a>`, `href="/admin/crash?q=platform%3Awindows">windows</a>`,
		`href="/admin/crash?q=frame%3A%22Vector%3Cint%2C&#43;4%3E%3A%3Aat%22">Vector&lt;int, 4&gt;::at</a>`,
		`href="/admin/crash?q=frame%3A%28none%29">(none)</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("summary is missing %q", want)
		}
	}
	if strings.Contains(body, "report-3") {
		t.Error("summary lists single reports")
	}

	for filter, want := range map[string]int{
		"reason:segfault":                         2, // Unlike the text, which is in all of them.
		"segfault":                                3,
		"REASON:Segfault version:1.0.0":           1,
		`frame:"vector<int, 4>::at"`:              2,
		`"int, 4"`:                                2,
		" \u3000version:1.0.0\u3000 segfault\t":   2, // Any kind of space separates.
		"frame:(none)":                            1,
		"reason:":                                 3, // A field without a value asks for nothing yet.
		"Vector<int, 4>::at":                      2, // Not a field, for all its colons.
		"platform:windows platform:linux":         0,
		`frame:"unfinished quote does not matter`: 0,
	} {
		body := adminPage(admin, "/admin/crash?q="+url.QueryEscape(filter)).Body.String()
		if shown := strings.Contains(body, fmt.Sprintf("<dt>Matching reports</dt><dd>%d<", want)); shown != (want > 0) {
			t.Errorf("%q does not match %d reports: %s", filter, want, body)
		}
		list := adminPage(admin, "/admin/crash?view=list&q="+url.QueryEscape(filter)).Body.String()
		if rows := max(0, strings.Count(list, "<tr>")-1); rows != want {
			t.Errorf("%q lists %d reports, want %d", filter, rows, want)
		}
	}

	// A chosen value stays, and others are added to it.
	body = adminPage(admin, "/admin/crash?q=platform:windows").Body.String()
	for _, want := range []string{"<b>windows</b>", `href="/admin/crash?q=platform%3Awindows&#43;arch%3Aarm64"`, `href="/admin/crash?q=platform%3Awindows&amp;view=list"`} {
		if !strings.Contains(body, want) {
			t.Errorf("filtered summary is missing %q: %s", want, body)
		}
	}
}

func TestAdminSummaryMeasuresReports(t *testing.T) {
	performance := func(n int, platform string, frame float64) performanceRecord {
		return performanceRecord{recordHeader: testHeader(n, time.Hour, "1.0.0"), Platform: platform, FrameMsAvg: frame, FrameMsP95: 2 * frame}
	}
	body := adminPage(newTestReports(t, performanceCollection,
		performance(1, "linux", 9), performance(2, "linux", 30), performance(3, "linux", 10), performance(4, "windows", 11),
	), "/admin/performance").Body.String()
	for _, want := range []string{"<dt>Median frame</dt><dd>10.5 ms<", "<span>3</span>\n    <span>10.0 ms</span>", "<span>1</span>\n    <span>11.0 ms</span>"} {
		if !strings.Contains(body, want) {
			t.Errorf("performance is missing %q: %s", want, body)
		}
	}

	gameplay := func(n int, character, result string) gameplayRecord {
		return gameplayRecord{recordHeader: testHeader(n, time.Hour, "1.0.0"), Character: character, Result: result}
	}
	body = adminPage(newTestReports(t, gameplayCollection,
		gameplay(1, "carbon", "win"), gameplay(2, "carbon", "loss"), gameplay(3, "carbon", "quit"), gameplay(4, "silicon", "quit"),
	), "/admin/gameplay").Body.String()
	for _, want := range []string{"<dt>Won</dt><dd>50%<", "<span>3</span>\n    <span>50%</span>", "<span>1</span>\n    <span>–</span>"} {
		if !strings.Contains(body, want) {
			t.Errorf("gameplay is missing %q: %s", want, body)
		}
	}
}

func TestAdminSummaryBoundsItsValues(t *testing.T) {
	var records []crashRecord
	for i := range maxAdminRows + 7 {
		records = append(records, crashRecord{testHeader(i, time.Hour, "1.0.0"), "linux", "x64", fmt.Sprintf("reason-%03d", i), nil})
	}
	body := adminPage(newTestReports(t, crashCollection, records...), "/admin/crash").Body.String()
	if shown := strings.Count(body, ">reason-"); shown != maxAdminRows {
		t.Errorf("summary shows %d values, want %d", shown, maxAdminRows)
	}
	for _, want := range []string{fmt.Sprintf("<summary>%d more</summary>", maxAdminRows-adminBreakdownRows), "7 rarer values are left out"} {
		if !strings.Contains(body, want) {
			t.Errorf("summary is missing %q", want)
		}
	}
	long := adminPage(newTestReports(t, crashCollection, records...), "/admin/crash?q="+strings.Repeat("reason-+", maxAdminFilterLength/8))
	if long.Code != http.StatusOK || strings.Contains(long.Body.String(), `">reason-000</a>`) {
		t.Errorf("a value is a link that would be refused as too long: %d", long.Code)
	}
}

func TestReportChartCoversTheRetention(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Date(2026, 3, 1, 0, 30, 0, 0, time.UTC)
	for _, test := range []struct {
		retention time.Duration
		columns   int
		last      string
	}{{30 * day, 31, "Mar 1"}, {90 * day, 91, "Mar 1"}, {365 * day, 53, "Feb 23"}} {
		chart := reportChart(now, test.retention, []time.Time{
			now.Add(-test.retention), now.Add(-31 * time.Minute), now, now.Add(time.Hour), now.Add(48 * time.Hour),
		})
		var counts []int64
		for _, column := range chart.Columns {
			counts = append(counts, column.Values[0])
		}
		if len(counts) != test.columns || chart.To != test.last {
			t.Fatalf("%v has %d columns up to %s, want %d up to %s", test.retention, len(counts), chart.To, test.columns, test.last)
		}
		// Yesterday is a column of its own, unless it is in the same week.
		want := []int64{1, 3}
		if test.retention > 100*day {
			want = []int64{0, 4}
		}
		if got := counts[len(counts)-2:]; !slices.Equal(got, want) || counts[0]+counts[1] != 1 {
			t.Errorf("%v counts %v at the end and %v at the start", test.retention, got, counts[:2])
		}
	}
}

func TestFilterRowsHandlesUnicodeAndQuotedNewlines(t *testing.T) {
	type row struct {
		cat   string
		lines []string
	}
	rows := []row{
		{cat: "CAFÉ", lines: []string{"Alpha", "Beta"}},
		{cat: "bug", lines: []string{"Résumé crash", "main"}},
		{cat: "other", lines: []string{"Kelvin \u212A", "tail"}},
	}
	fields := []adminField[row]{
		{Key: "cat", Name: "Cat", Value: func(r row) string { return r.cat }},
	}
	text := func(r row) []string {
		return append([]string{r.cat}, r.lines...)
	}

	for _, tc := range []struct {
		filter string
		want   int
	}{
		{"cat:café", 1},
		{"résumé", 1},
		{"kelvin k", 1},
		{"\"alpha\nbeta\"", 1},
		{"cat:bug main", 1},
		{"cat:bug alpha", 0},
	} {
		got := filterRows(slices.Clone(rows), tc.filter, text, fields)
		if len(got) != tc.want {
			t.Errorf("filterRows(%q) = %d rows, want %d", tc.filter, len(got), tc.want)
		}
	}
}
