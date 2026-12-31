package main

import (
	"cmp"
	"net/http"
	"slices"
	"strings"
	"time"
)

var (
	adminQueueTimesTemplate   = adminTemplate("admin/chart.gohtml", "admin/queue_times.gohtml")
	adminQueuesTemplate       = adminTemplate("admin/listing.gohtml", "admin/queues.gohtml")
	adminMatchResultsTemplate = adminTemplate("admin/match_results.gohtml")
	adminHoursTemplate        = adminTemplate("admin/chart.gohtml", "admin/hours.gohtml")
)

// adminQueue is what the operator sees of a queue. All pairs of friends share
// one, because the name of theirs contains both of their codes.
type adminQueue struct {
	adminQueueKey
	MatchmakingQueue
	Waiting    int
	OldestWait time.Duration
}

type adminQueueKey struct {
	Name, ClientVersion, PeerVersion string
}

func newAdminQueueKey(pool matchmakingPool) adminQueueKey {
	key := adminQueueKey{pool.Queue, pool.ClientVersion, pool.PeerVersion}
	if strings.HasPrefix(pool.Queue, matchCodeQueuePrefix) {
		key.Name = "Match by Code"
	}
	return key
}

func (q adminQueue) AverageWait() string {
	if q.Matches == 0 {
		return "–"
	}
	return formatDuration(time.Duration(q.MatchWaitTotalMs/q.Matches) * time.Millisecond)
}

// queueSummaries lists the queues with someone waiting first, then the ones
// used last.
func (h *lobbyHandler) queueSummaries(now time.Time) []adminQueue {
	queues := make(map[adminQueueKey]*adminQueue)
	find := func(pool matchmakingPool) *adminQueue {
		key := newAdminQueueKey(pool)
		if queues[key] == nil {
			queues[key] = &adminQueue{adminQueueKey: key}
		}
		return queues[key]
	}
	h.Mu.RLock()
	for pool, stats := range h.Queues {
		queue := find(pool)
		if stats.lastActive.After(queue.lastActive) {
			queue.lastActive = stats.lastActive
		}
		queue.Attempts += stats.Attempts
		queue.Matches += stats.Matches
		queue.MatchWaitTotalMs += stats.MatchWaitTotalMs
		queue.SuccessfulConnections += stats.SuccessfulConnections
		queue.FailedConnections += stats.FailedConnections
		queue.Cancellations += stats.Cancellations
		queue.Expirations += stats.Expirations
	}
	timeout := h.Config.Timeouts.MatchmakingTicket.Duration()
	for pool, tickets := range h.Waiting {
		for _, ticket := range tickets {
			if ticket.waiting(now, timeout) {
				queue := find(pool)
				queue.Waiting++
				queue.OldestWait = max(queue.OldestWait, now.Sub(ticket.CreatedAt))
			}
		}
	}
	h.Mu.RUnlock()

	list := make([]adminQueue, 0, len(queues))
	for _, queue := range queues {
		list = append(list, *queue)
	}
	slices.SortFunc(list, func(a, b adminQueue) int {
		return cmp.Or(
			cmp.Compare(b.Waiting, a.Waiting),
			b.lastActive.Compare(a.lastActive),
			cmp.Compare(a.Name, b.Name),
			cmp.Compare(a.ClientVersion, b.ClientVersion),
			cmp.Compare(a.PeerVersion, b.PeerVersion),
		)
	})
	return list
}

// LastActive is exported for the template.
func (q adminQueue) LastActive() time.Time {
	return q.lastActive
}

type adminActivity struct {
	activityBucket
}

func (a adminActivity) MatchedPlayers() int64    { return a.Matched.total() }
func (a adminActivity) UnmatchedPlayers() int64  { return a.Unmatched.total() }
func (a adminActivity) SearchesEnded() int64     { return a.MatchedPlayers() + a.UnmatchedPlayers() }
func (a adminActivity) ConnectionReports() int64 { return a.MatchSuccesses + a.MatchFailures }

func (a adminActivity) AverageWait() string {
	return adminQueue{MatchmakingQueue: MatchmakingQueue{Matches: a.Matches, MatchWaitTotalMs: a.MatchWaitTotal}}.AverageWait()
}

// adminWait is a row of the queue time histogram, with its bars in percent of
// the longest one.
type adminWait struct {
	Range                        string
	Matched, Unmatched           int64
	MatchedWidth, UnmatchedWidth float64
}

type adminReportCount struct {
	Event string
	Count int64
	Width float64 // In percent of the highest count.
}

func newAdminWaits(matched, unmatched queueWaits) []adminWait {
	var longest int64
	for i := range matched {
		longest = max(longest, matched[i]+unmatched[i])
	}
	if longest == 0 {
		return nil
	}
	waits := make([]adminWait, len(matched))
	for i := range waits {
		row := adminWait{Matched: matched[i], Unmatched: unmatched[i]}
		row.MatchedWidth = 100 * float64(row.Matched) / float64(longest)
		row.UnmatchedWidth = 100 * float64(row.Unmatched) / float64(longest)
		switch {
		case i == 0:
			row.Range = "Up to " + formatDuration(queueWaitBounds[0])
		case i == len(queueWaitBounds):
			row.Range = "Over " + formatDuration(queueWaitBounds[i-1])
		default:
			row.Range = formatDuration(queueWaitBounds[i-1]) + " to " + formatDuration(queueWaitBounds[i])
		}
		waits[i] = row
	}
	return waits
}

// Matchmaking activity is counted by the hour, which leaves out the shortest
// window.
var adminActivityWindows = adminWindows[1:]

// activity gathers the matchmaking of a window into the periods that it shows.
func (window adminWindow) activity(hours []activityBucket) (periods []adminActivity, total adminActivity) {
	if window.Key == "24h" && len(hours) > 24 {
		hours = hours[len(hours)-24:]
	}
	for group := range slices.Chunk(hours, window.group) {
		period := adminActivity{activityBucket{Start: group[0].Start}}
		for _, hour := range group {
			period.add(hour)
		}
		total.add(period.activityBucket)
		periods = append(periods, period)
	}
	return periods, total
}

func (window adminWindow) recentActivity(metrics *serverMetrics, now time.Time) (periods []adminActivity, total adminActivity) {
	if window.Key == "24h" {
		return window.activity(metrics.recentActivityHours(now, 24))
	}
	return window.activity(metrics.recentActivity(now))
}

func searchChart(title string, window adminWindow, periods []adminActivity) adminChart {
	columns := make([]chartColumn, len(periods))
	for i, period := range periods {
		columns[i] = chartColumn{Label: window.PeriodStart(period.Start), Values: []int64{period.MatchedPlayers(), period.UnmatchedPlayers()}}
	}
	return newAdminChart(title, []chartSeries{{"matched", "Matched"}, {"unmatched", "Left without a match"}}, columns)
}

func (admin *adminServer) queueTimes(w http.ResponseWriter, _ *http.Request, page adminPageData) {
	window, windows := chooseWindow(page.Query, adminActivityWindows)
	view := chooseView(page.Query)
	if page.refused(w) {
		return
	}
	periods, total := window.recentActivity(&admin.lobby.Metrics, page.Now)
	chart := searchChart("Players by how their search ended", window, periods)
	slices.Reverse(periods)
	writeHTML(w, adminQueueTimesTemplate, struct {
		adminPageData
		Windows, View   adminChoice
		Window          adminWindow
		Total           adminActivity
		Periods         []adminActivity
		Searches        adminChart
		MatchedMedian   string
		MatchedP90      string
		UnmatchedMedian string
		Waits           []adminWait
	}{
		adminPageData: page, Windows: windows, View: view, Window: window, Total: total, Periods: periods, Searches: chart,
		MatchedMedian:   formatQuantile(queueWaitBounds[:], total.Matched[:], 0.5),
		MatchedP90:      formatQuantile(queueWaitBounds[:], total.Matched[:], 0.9),
		UnmatchedMedian: formatQuantile(queueWaitBounds[:], total.Unmatched[:], 0.5),
		Waits:           newAdminWaits(total.Matched, total.Unmatched),
	})
}

func (admin *adminServer) queues(w http.ResponseWriter, r *http.Request, page adminPageData) {
	data := struct {
		adminPageData
		Searching, MatchCount int
		OldestWait            time.Duration
		List                  adminRows[adminQueue]
	}{adminPageData: page}
	queues := admin.lobby.queueSummaries(page.Now)
	for _, queue := range queues {
		data.Searching += queue.Waiting
		data.OldestWait = max(data.OldestWait, queue.OldestWait)
	}
	admin.lobby.Mu.RLock()
	data.MatchCount = len(admin.lobby.Matches)
	admin.lobby.Mu.RUnlock()
	var ok bool
	data.List, ok = listPage(w, r, page, queues, func(queue adminQueue) []string {
		return []string{queue.Name, queue.ClientVersion, queue.PeerVersion}
	})
	if !ok {
		return
	}
	writeHTML(w, adminQueuesTemplate, data)
}

func (admin *adminServer) matchResults(w http.ResponseWriter, _ *http.Request, page adminPageData) {
	window, windows := chooseWindow(page.Query, adminActivityWindows)
	if page.refused(w) {
		return
	}
	_, total := window.recentActivity(&admin.lobby.Metrics, page.Now)
	data := struct {
		adminPageData
		Windows    adminChoice
		Total      adminActivity
		Reports    []adminReportCount
		GameErrors []recentGameError
	}{adminPageData: page, Windows: windows, Total: total}
	highest := max(1, slices.Max(total.Reports[:]))
	for i, event := range gameReportEvents {
		data.Reports = append(data.Reports, adminReportCount{event, total.Reports[i], 100 * float64(total.Reports[i]) / float64(highest)})
	}
	_, data.GameErrors = admin.lobby.Metrics.snapshotRecentErrors()
	slices.Reverse(data.GameErrors)
	writeHTML(w, adminMatchResultsTemplate, data)
}

func (admin *adminServer) hours(w http.ResponseWriter, _ *http.Request, page adminPageData) {
	view := chooseView(page.Query)
	if page.refused(w) {
		return
	}
	var hours []adminActivity
	for hour, bucket := range activityByHour(admin.lobby.Metrics.recentActivity(page.Now)) {
		bucket.Start = time.Date(1970, 1, 1, hour, 0, 0, 0, time.UTC)
		hours = append(hours, adminActivity{bucket})
	}
	writeHTML(w, adminHoursTemplate, struct {
		adminPageData
		View     adminChoice
		Hours    []adminActivity
		Searches adminChart
		Events   []recurringQueueEvent
	}{page, view, hours, searchChart("Players by UTC hour", adminWindowNamed("24h"), hours), admin.lobby.recurringEvents(page.Now)})
}
