package main

import (
	"cmp"
	"net/http"
	"slices"
	"strings"
	"time"
)

var adminMatchmakingTemplate = adminTemplate("admin/chart.gohtml", "admin/matchmaking.gohtml")

const maxAdminQueues = 100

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
		return cmp.Or(b.Waiting-a.Waiting, b.lastActive.Compare(a.lastActive), strings.Compare(a.Name, b.Name))
	})
	return list
}

// LastActive is exported for the template.
func (q adminQueue) LastActive() time.Time {
	return q.lastActive
}

type adminMatchmakingData struct {
	adminPageData
	Searching, MatchCount int
	OldestWait            time.Duration
	Windows               []adminWindow
	Window                adminWindow
	Total                 adminActivity
	Periods               []adminActivity
	Searches              adminChart
	MatchedMedian         string
	MatchedP90            string
	UnmatchedMedian       string
	Waits                 []adminWait
	Reports               []adminReportCount
	Queues                []adminQueue
	HiddenQueues          int
	Hours                 []adminActivity
	Events                []recurringQueueEvent
	GameErrors            []recentGameError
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

func (admin *adminServer) matchmaking(w http.ResponseWriter, r *http.Request, page adminPageData) {
	// Activity is counted by the hour, which leaves out the shortest window.
	windows := adminWindows[1:]
	window, ok := adminWindowChoice(w, r, windows)
	if !ok {
		return
	}
	lobby := admin.lobby
	data := adminMatchmakingData{
		adminPageData: page, Windows: windows, Window: window,
		Queues: lobby.queueSummaries(page.Now), Events: lobby.recurringEvents(page.Now),
	}
	lobby.Mu.RLock()
	data.MatchCount = len(lobby.Matches)
	lobby.Mu.RUnlock()
	for _, queue := range data.Queues {
		data.Searching += queue.Waiting
		data.OldestWait = max(data.OldestWait, queue.OldestWait)
	}
	if len(data.Queues) > maxAdminQueues {
		data.HiddenQueues = len(data.Queues) - maxAdminQueues
		data.Queues = data.Queues[:maxAdminQueues]
	}

	activity := lobby.Metrics.recentActivity(page.Now)
	for hour, bucket := range activityByHour(activity) {
		bucket.Start = time.Date(1970, 1, 1, hour, 0, 0, 0, time.UTC)
		data.Hours = append(data.Hours, adminActivity{bucket})
	}
	if window.Key == "24h" {
		activity = activity[len(activity)-24:]
	}
	var searches []chartColumn
	for group := range slices.Chunk(activity, window.group) {
		period := adminActivity{activityBucket{Start: group[0].Start}}
		for _, bucket := range group {
			period.add(bucket)
		}
		data.Total.add(period.activityBucket)
		data.Periods = append(data.Periods, period)
		searches = append(searches, chartColumn{
			Label: window.PeriodStart(period.Start), Values: []int64{period.MatchedPlayers(), period.UnmatchedPlayers()},
		})
	}
	slices.Reverse(data.Periods)
	data.Searches = newAdminChart("Players by how their search ended", []chartSeries{
		{"matched", "Matched"}, {"unmatched", "Left without a match"},
	}, searches)
	matched, unmatched := data.Total.Matched, data.Total.Unmatched
	data.MatchedMedian = formatQuantile(queueWaitBounds[:], matched[:], 0.5)
	data.MatchedP90 = formatQuantile(queueWaitBounds[:], matched[:], 0.9)
	data.UnmatchedMedian = formatQuantile(queueWaitBounds[:], unmatched[:], 0.5)
	data.Waits = newAdminWaits(matched, unmatched)
	for i, event := range gameReportEvents {
		data.Reports = append(data.Reports, adminReportCount{event, data.Total.Reports[i]})
	}
	_, data.GameErrors = lobby.Metrics.snapshotRecentErrors()
	slices.Reverse(data.GameErrors)
	writeHTML(w, adminMatchmakingTemplate, data)
}
