package main

import (
	"log/slog"
	"net/http"
	"slices"
	"time"
)

var (
	adminOverviewTemplate = adminTemplate("admin/chart.gohtml", "admin/overview.gohtml")
	adminHealthTemplate   = adminTemplate("admin/health.gohtml")
	adminLogTemplate      = adminTemplate("admin/listing.gohtml", "admin/log.gohtml")
)

const (
	adminRecentProblems = 5
	adminCapacityNotice = 80 // Percent of a limit at which the overview mentions it.
)

// adminCapacity is how much of a fixed limit is in use. The server refuses new
// lobbies and searches when one that they need runs out.
type adminCapacity struct {
	Name        string
	Used, Limit int
}

func (c adminCapacity) Share() float64 {
	return 100 * float64(c.Used) / float64(c.Limit)
}

func (h *lobbyHandler) capacity(now time.Time) (limits []adminCapacity, lobbyPlayers, searching int) {
	h.Mu.RLock()
	defer h.Mu.RUnlock()
	for _, lobby := range h.Lobbies {
		lobby.Mu.RLock()
		lobbyPlayers += len(lobby.Members)
		lobby.Mu.RUnlock()
	}
	timeout := h.Config.Timeouts.MatchmakingTicket.Duration()
	for _, tickets := range h.Waiting {
		for _, ticket := range tickets {
			if ticket.waiting(now, timeout) {
				searching++
			}
		}
	}
	return []adminCapacity{
		{"Lobbies", len(h.Lobbies), maxLobbies},
		{"Active matchmaking tickets", h.activeMatchmakingTicketCountLocked(), maxMatchmakingTickets},
		{"Tickets, including those kept for match reports", len(h.Tickets), maxStoredMatchmakingTickets},
		{"Matches being introduced", len(h.Matches), maxMatchmakingMatches},
		{"Match by Code leases", len(h.TagLeases), maxMatchmakingTagLeases},
		{"Registrations protected against replay", len(h.Generations), maxMatchmakingGenerations},
		{"Queues with statistics", len(h.Queues), maxMatchmakingQueues},
	}, lobbyPlayers, searching
}

// adminNotice is something that the overview brings up before anything else.
type adminNotice struct {
	Text       string
	Path, Link string
}

type adminOverviewData struct {
	adminPageData
	Version        string
	Uptime         time.Duration
	Notices        []adminNotice
	CapacityNotice int
	Searching      int
	LobbyPlayers   int
	Hour           trafficBucket
	Day            adminActivity
	MatchedP90     string
	Traffic        adminChart
	Searches       adminChart
	Problems       []logEntry
}

func (admin *adminServer) overview(w http.ResponseWriter, _ *http.Request, page adminPageData) {
	lobby := admin.lobby
	data := adminOverviewData{
		adminPageData: page, Version: serverVersion, Uptime: page.Now.Sub(page.StartTime),
		CapacityNotice: adminCapacityNotice, Problems: admin.log.latest(true),
	}
	data.Problems = data.Problems[:min(adminRecentProblems, len(data.Problems))]

	day := adminWindowNamed("24h")
	minutes, hours := lobby.Metrics.traffic.overviewBuckets(page.Now)
	for _, bucket := range minutes {
		data.Hour.add(bucket)
	}
	data.Traffic = trafficChart("Requests, last 24 hours", []chartSeries{{"requests", "Successful"}, clientErrorSeries, serverErrorSeries}, day, hours,
		func(bucket trafficBucket) []int64 {
			return []int64{bucket.Requests - bucket.Errors(), bucket.ClientErrors, bucket.ServerErrors}
		})
	data.Traffic.Link = "/admin/traffic"
	periods, total := day.activity(lobby.Metrics.recentActivityHours(page.Now, 24))
	data.Day = total
	data.Searches = searchChart("Players searching, last 24 hours", day, periods)
	data.Searches.Link = "/admin/matchmaking"
	data.MatchedP90 = formatQuantile(queueWaitBounds[:], total.Matched[:], 0.9)

	if count := data.Hour.ServerErrors; count > 0 {
		text := formatCount(count) + " server errors in the last hour."
		if count == 1 {
			text = "A server error in the last hour."
		}
		data.Notices = append(data.Notices, adminNotice{text, "/admin/errors?status=5xx", "See what failed"})
	}
	capacity, lobbyPlayers, searching := lobby.capacity(page.Now)
	data.LobbyPlayers = lobbyPlayers
	data.Searching = searching
	for _, limit := range capacity {
		if limit.Share() >= adminCapacityNotice {
			text := limit.Name + ": " + formatCount(limit.Used) + " of " + formatCount(limit.Limit) + " in use."
			data.Notices = append(data.Notices, adminNotice{text, "/admin/health", "See all limits"})
		}
	}
	if admin.store != nil {
		// The state of the server matters most when something else is broken, so
		// unreadable reports only affect their own rows.
		data.Sections = slices.Clone(admin.sections)
		for i := range data.Sections {
			section := &data.Sections[i]
			var err error
			if section.Count, section.Recent, err = admin.store.count(section.collection, page.Now.Add(-24*time.Hour)); err != nil {
				slog.Error("Stored reports could not be read", "error", err)
				section.Unreadable = true
				data.Notices = append(data.Notices, adminNotice{section.Name + " can't be read.", "/admin/log?level=problems", "See the log"})
			}
		}
	}
	writeHTML(w, adminOverviewTemplate, data)
}

func (admin *adminServer) health(w http.ResponseWriter, _ *http.Request, page adminPageData) {
	capacity, _, _ := admin.lobby.capacity(page.Now)
	writeHTML(w, adminHealthTemplate, struct {
		adminPageData
		Health   healthResponse
		Uptime   time.Duration
		Capacity []adminCapacity
	}{page, admin.lobby.healthResponse(), page.Now.Sub(page.StartTime), capacity})
}

func (admin *adminServer) serverLog(w http.ResponseWriter, r *http.Request, page adminPageData) {
	level := page.Query.choose("level", "Level", "all", adminOption{"all", "All"}, adminOption{"problems", "Warnings and errors"})
	list, ok := listPage(w, r, page, admin.log.latest(level.Value == "problems"), func(entry logEntry) []string {
		text := []string{entry.Level.String(), entry.Message}
		for _, detail := range entry.Details {
			text = append(text, detail.Name+" "+detail.Value)
		}
		return text
	})
	if !ok {
		return
	}
	writeHTML(w, adminLogTemplate, struct {
		adminPageData
		Level adminChoice
		List  adminRows[logEntry]
		Limit int
	}{page, level, list, maxLogEntries})
}
