package main

import (
	"net/http"
	"net/url"
	"slices"
	"time"
)

var (
	adminTrafficTemplate = adminTemplate("admin/chart.gohtml", "admin/urls.gohtml", "admin/traffic.gohtml")
	adminMissingTemplate = adminTemplate("admin/urls.gohtml", "admin/missing.gohtml")
)

const adminTopMissingURLs = 10

// adminWindow is a span of time that a page can show.
type adminWindow struct {
	Key, Name string
	Period    string
	layout    string
	group     int // Periods per column of a chart.
}

var adminWindows = []adminWindow{
	{Key: "1h", Name: "Last hour", Period: "Minute", layout: "15:04", group: 1},
	{Key: "24h", Name: "Last 24 hours", Period: "Hour", layout: "15:04", group: 1},
	{Key: "14d", Name: "Last 14 days", Period: "6 hours from", layout: "Jan 2 15:04", group: 6},
}

const adminDefaultWindow = "24h"

// adminChoice returns the one value of a query parameter, or the fallback
// without one. The boolean is false for anything but an allowed value.
func adminChoice(r *http.Request, name, fallback string, allowed ...string) (string, bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", false
	}
	values, ok := query[name]
	if !ok {
		return fallback, true
	}
	return values[0], len(values) == 1 && slices.Contains(allowed, values[0])
}

func adminWindowChoice(w http.ResponseWriter, r *http.Request, windows []adminWindow) (adminWindow, bool) {
	keys := make([]string, len(windows))
	for i, window := range windows {
		keys[i] = window.Key
	}
	key, ok := adminChoice(r, "window", adminDefaultWindow, keys...)
	if !ok {
		http.Error(w, "Invalid time window", http.StatusBadRequest)
		return adminWindow{}, false
	}
	return windows[slices.Index(keys, key)], true
}

type adminTrafficData struct {
	adminPageData
	Windows          []adminWindow
	Window           adminWindow
	Total            trafficBucket
	Buckets          []trafficBucket
	Requests, Errors adminChart
	Routes           []adminRoute
	Causes           []tallyEntry[errorCause]
	ForgottenCauses  int64
	Missing          []tallyEntry[missingURL]
	MissingCount     int
}

type adminRoute struct {
	routeSummary
	Median, P95 string
}

// PeriodStart labels a period in the window's own precision.
func (window adminWindow) PeriodStart(start time.Time) string {
	return start.UTC().Format(window.layout)
}

func (admin *adminServer) traffic(w http.ResponseWriter, r *http.Request, page adminPageData) {
	window, ok := adminWindowChoice(w, r, adminWindows)
	if !ok {
		return
	}
	snapshot := admin.lobby.Metrics.traffic.snapshot(page.Now)
	data := adminTrafficData{
		adminPageData: page, Windows: adminWindows, Window: window,
		Causes: snapshot.Causes, ForgottenCauses: snapshot.ForgottenCauses,
		MissingCount: len(snapshot.Missing),
		Missing:      mostRequested(snapshot.Missing)[:min(adminTopMissingURLs, len(snapshot.Missing))],
	}

	periods := snapshot.Hours
	switch window.Key {
	case "1h":
		periods = snapshot.Minutes
	case "24h":
		periods = periods[len(periods)-24:]
	}
	var requests, errors []chartColumn
	for group := range slices.Chunk(periods, window.group) {
		bucket := trafficBucket{Start: group[0].Start}
		for _, period := range group {
			bucket.add(period)
		}
		data.Total.add(bucket)
		data.Buckets = append(data.Buckets, bucket)
		label := window.PeriodStart(bucket.Start)
		requests = append(requests, chartColumn{Label: label, Values: []int64{bucket.Requests}})
		errors = append(errors, chartColumn{Label: label, Values: []int64{bucket.ClientErrors, bucket.ServerErrors}})
	}
	data.Requests = newAdminChart("Requests", []chartSeries{{"requests", "Requests"}}, requests)
	data.Errors = newAdminChart("Error responses", []chartSeries{
		{"client-errors", "Client errors (4xx)"}, {"server-errors", "Server errors (5xx)"},
	}, errors)
	slices.Reverse(data.Buckets)

	for _, route := range snapshot.Routes {
		data.Routes = append(data.Routes, adminRoute{
			routeSummary: route,
			Median:       formatQuantile(responseTimeBounds[:], route.Times[:], 0.5),
			P95:          formatQuantile(responseTimeBounds[:], route.Times[:], 0.95),
		})
	}
	writeHTML(w, adminTrafficTemplate, data)
}

// mostRequested sorts by count, leaving equal counts with the latest first.
func mostRequested(missing []tallyEntry[missingURL]) []tallyEntry[missingURL] {
	sorted := slices.Clone(missing)
	slices.SortStableFunc(sorted, func(a, b tallyEntry[missingURL]) int { return int(b.Count - a.Count) })
	return sorted
}

func (admin *adminServer) missing(w http.ResponseWriter, r *http.Request, page adminPageData) {
	order, ok := adminChoice(r, "sort", "count", "count", "recent")
	if !ok {
		http.Error(w, "Invalid sort order", http.StatusBadRequest)
		return
	}
	snapshot := admin.lobby.Metrics.traffic.snapshot(page.Now)
	data := struct {
		adminPageData
		Sort      string
		Missing   []tallyEntry[missingURL]
		Limit     int
		Forgotten int64
	}{page, order, snapshot.Missing, maxMissingURLs, snapshot.ForgottenMissing}
	if order == "count" {
		data.Missing = mostRequested(snapshot.Missing)
	}
	writeHTML(w, adminMissingTemplate, data)
}
