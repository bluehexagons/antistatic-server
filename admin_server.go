package main

import (
	"net/http"
	"slices"
	"strconv"
	"time"
)

var (
	adminTrafficTemplate = adminTemplate("admin/chart.gohtml", "admin/traffic.gohtml")
	adminErrorsTemplate  = adminTemplate("admin/listing.gohtml", "admin/errors.gohtml")
	adminMissingTemplate = adminTemplate("admin/listing.gohtml", "admin/missing.gohtml")
	adminRoutesTemplate  = adminTemplate("admin/listing.gohtml", "admin/routes.gohtml")
)

// adminWindow is a span of time that a page can show.
type adminWindow struct {
	Key, Name string
	Period    string
	layout    string
	group     int // Periods per column of a chart.
}

var adminWindows = []adminWindow{
	{Key: "1h", Name: "1 hour", Period: "Minute", layout: "15:04", group: 1},
	{Key: "24h", Name: "24 hours", Period: "Hour", layout: "15:04", group: 1},
	{Key: "14d", Name: "14 days", Period: "6 hours from", layout: "Jan 2 15:04", group: 6},
}

const adminDefaultWindow = "24h"

// PeriodStart labels a period in the window's own precision.
func (window adminWindow) PeriodStart(start time.Time) string {
	return start.UTC().Format(window.layout)
}

func adminWindowNamed(key string) adminWindow {
	return adminWindows[slices.IndexFunc(adminWindows, func(window adminWindow) bool { return window.Key == key })]
}

func chooseWindow(query *adminQuery, windows []adminWindow) (adminWindow, adminChoice) {
	options := make([]adminOption, len(windows))
	for i, window := range windows {
		options[i] = adminOption{window.Key, window.Name}
	}
	choice := query.choose("window", "Time window", adminDefaultWindow, options...)
	return adminWindowNamed(choice.Value), choice
}

// chooseView switches between charts and the same numbers in a table.
func chooseView(query *adminQuery) adminChoice {
	return query.choose("view", "View", "chart", adminOption{"chart", "Chart"}, adminOption{"table", "Table"})
}

// buckets gathers the traffic of a window into the periods that it shows.
func (window adminWindow) buckets(snapshot trafficSnapshot) (buckets []trafficBucket, total trafficBucket) {
	periods := snapshot.Hours
	switch window.Key {
	case "1h":
		periods = snapshot.Minutes
	case "24h":
		periods = periods[len(periods)-24:]
	}
	for group := range slices.Chunk(periods, window.group) {
		bucket := trafficBucket{Start: group[0].Start}
		for _, period := range group {
			bucket.add(period)
		}
		total.add(bucket)
		buckets = append(buckets, bucket)
	}
	return buckets, total
}

func trafficChart(title string, series []chartSeries, window adminWindow, buckets []trafficBucket, values func(trafficBucket) []int64) adminChart {
	columns := make([]chartColumn, len(buckets))
	for i, bucket := range buckets {
		columns[i] = chartColumn{Label: window.PeriodStart(bucket.Start), Values: values(bucket)}
	}
	return newAdminChart(title, series, columns)
}

var (
	clientErrorSeries = chartSeries{"client-errors", "Client errors (4xx)"}
	serverErrorSeries = chartSeries{"server-errors", "Server errors (5xx)"}
)

func (admin *adminServer) traffic(w http.ResponseWriter, _ *http.Request, page adminPageData) {
	window, windows := chooseWindow(page.Query, adminWindows)
	view := chooseView(page.Query)
	if page.Query.refused(w) {
		return
	}
	buckets, total := window.buckets(admin.lobby.Metrics.traffic.snapshot(page.Now))
	data := struct {
		adminPageData
		Windows, View    adminChoice
		Window           adminWindow
		Total            trafficBucket
		Buckets          []trafficBucket
		Requests, Errors adminChart
	}{adminPageData: page, Windows: windows, View: view, Window: window, Total: total, Buckets: buckets}
	data.Requests = trafficChart("Requests", []chartSeries{{"requests", "Requests"}}, window, buckets,
		func(bucket trafficBucket) []int64 { return []int64{bucket.Requests} })
	data.Errors = trafficChart("Error responses", []chartSeries{clientErrorSeries, serverErrorSeries}, window, buckets,
		func(bucket trafficBucket) []int64 { return []int64{bucket.ClientErrors, bucket.ServerErrors} })
	slices.Reverse(data.Buckets)
	writeHTML(w, adminTrafficTemplate, data)
}

func (admin *adminServer) errors(w http.ResponseWriter, r *http.Request, page adminPageData) {
	status := page.Query.choose("status", "Status", "all", adminOption{"all", "All"}, adminOption{"4xx", "Client (4xx)"}, adminOption{"5xx", "Server (5xx)"})
	snapshot := admin.lobby.Metrics.traffic.snapshot(page.Now)
	causes := slices.DeleteFunc(snapshot.Causes, func(cause tallyEntry[errorCause]) bool {
		return status.Value != "all" && (status.Value == "5xx") != (cause.Key.Status >= 500)
	})
	list, ok := listPage(w, r, page.Query, causes, func(cause tallyEntry[errorCause]) []string {
		return []string{strconv.Itoa(cause.Key.Status), cause.Key.Message, cause.Key.Method + " " + cause.Key.Route}
	})
	if !ok {
		return
	}
	writeHTML(w, adminErrorsTemplate, struct {
		adminPageData
		Status    adminChoice
		List      adminRows[tallyEntry[errorCause]]
		Forgotten int64
	}{page, status, list, snapshot.ForgottenCauses})
}

// mostRequested sorts by count, leaving equal counts with the latest first.
func mostRequested(missing []tallyEntry[missingURL]) []tallyEntry[missingURL] {
	sorted := slices.Clone(missing)
	slices.SortStableFunc(sorted, func(a, b tallyEntry[missingURL]) int { return int(b.Count - a.Count) })
	return sorted
}

func (admin *adminServer) missing(w http.ResponseWriter, r *http.Request, page adminPageData) {
	order := page.Query.choose("sort", "Order", "count", adminOption{"count", "Most requested"}, adminOption{"recent", "Most recent"})
	snapshot := admin.lobby.Metrics.traffic.snapshot(page.Now)
	missing := snapshot.Missing
	if order.Value == "count" {
		missing = mostRequested(missing)
	}
	list, ok := listPage(w, r, page.Query, missing, func(entry tallyEntry[missingURL]) []string {
		return []string{entry.Key.Method, entry.Key.URL}
	})
	if !ok {
		return
	}
	writeHTML(w, adminMissingTemplate, struct {
		adminPageData
		Order     adminChoice
		List      adminRows[tallyEntry[missingURL]]
		Forgotten int64
	}{page, order, list, snapshot.ForgottenMissing})
}

type adminRoute struct {
	routeSummary
	Median, P95 string
}

func (admin *adminServer) routes(w http.ResponseWriter, r *http.Request, page adminPageData) {
	order := page.Query.choose("sort", "Order", "requests", adminOption{"requests", "Most requests"}, adminOption{"errors", "Most errors"})
	var routes []adminRoute
	for _, route := range admin.lobby.Metrics.traffic.snapshot(page.Now).Routes {
		routes = append(routes, adminRoute{
			routeSummary: route,
			Median:       formatQuantile(responseTimeBounds[:], route.Times[:], 0.5),
			P95:          formatQuantile(responseTimeBounds[:], route.Times[:], 0.95),
		})
	}
	if order.Value == "errors" {
		slices.SortStableFunc(routes, func(a, b adminRoute) int { return int(b.Errors() - a.Errors()) })
	}
	list, ok := listPage(w, r, page.Query, routes, func(route adminRoute) []string {
		return []string{route.Method + " " + route.Route}
	})
	if !ok {
		return
	}
	writeHTML(w, adminRoutesTemplate, struct {
		adminPageData
		Order adminChoice
		List  adminRows[adminRoute]
	}{page, order, list})
}
