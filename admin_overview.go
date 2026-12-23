package main

import (
	"log/slog"
	"net/http"
	"slices"
	"time"
)

var (
	adminOverviewTemplate = adminTemplate("admin/entries.gohtml", "admin/overview.gohtml")
	adminLogTemplate      = adminTemplate("admin/entries.gohtml", "admin/log.gohtml")
)

const adminRecentProblems = 5

// adminCapacity is how much of a fixed limit is in use. The server refuses new
// lobbies and searches when one that they need runs out.
type adminCapacity struct {
	Name        string
	Used, Limit int
}

func (c adminCapacity) Share() float64 {
	return 100 * float64(c.Used) / float64(c.Limit)
}

func (h *lobbyHandler) capacity() (limits []adminCapacity, lobbyPlayers int) {
	h.Mu.RLock()
	defer h.Mu.RUnlock()
	for _, lobby := range h.Lobbies {
		lobby.Mu.RLock()
		lobbyPlayers += len(lobby.Members)
		lobby.Mu.RUnlock()
	}
	return []adminCapacity{
		{"Lobbies", len(h.Lobbies), maxLobbies},
		{"Active matchmaking tickets", h.activeMatchmakingTicketCountLocked(), maxMatchmakingTickets},
		{"Tickets, including those kept for match reports", len(h.Tickets), maxStoredMatchmakingTickets},
		{"Matches being introduced", len(h.Matches), maxMatchmakingMatches},
		{"Match by Code leases", len(h.TagLeases), maxMatchmakingTagLeases},
		{"Registrations protected against replay", len(h.Generations), maxMatchmakingGenerations},
		{"Queues with statistics", len(h.Queues), maxMatchmakingQueues},
	}, lobbyPlayers
}

type adminOverviewData struct {
	adminPageData
	Health       healthResponse
	Uptime       time.Duration
	Searching    int
	LobbyPlayers int
	Hour         trafficBucket
	Day          adminActivity
	MatchedP90   string
	Capacity     []adminCapacity
	Problems     []logEntry
}

func (admin *adminServer) overview(w http.ResponseWriter, _ *http.Request, page adminPageData) {
	lobby := admin.lobby
	data := adminOverviewData{
		adminPageData: page, Health: lobby.healthResponse(), Uptime: page.Now.Sub(page.StartTime),
		Problems: admin.log.latest(true),
	}
	data.Problems = data.Problems[:min(adminRecentProblems, len(data.Problems))]
	data.Capacity, data.LobbyPlayers = lobby.capacity()
	for _, queue := range lobby.queueSummaries(page.Now) {
		data.Searching += queue.Waiting
	}
	for _, minute := range lobby.Metrics.traffic.snapshot(page.Now).Minutes {
		data.Hour.add(minute)
	}
	activity := lobby.Metrics.recentActivity(page.Now)
	for _, hour := range activity[len(activity)-24:] {
		data.Day.add(hour)
	}
	data.MatchedP90 = formatQuantile(queueWaitBounds[:], data.Day.Matched[:], 0.9)

	if admin.store != nil {
		// The state of the server matters most when something else is broken, so
		// unreadable reports only affect their own cards.
		data.Sections = slices.Clone(admin.sections)
		for i := range data.Sections {
			section := &data.Sections[i]
			var err error
			if section.Count, err = admin.store.count(section.collection); err != nil {
				slog.Error("Stored reports could not be read", "error", err)
				section.Unreadable = true
			}
		}
	}
	writeHTML(w, adminOverviewTemplate, data)
}

func (admin *adminServer) serverLog(w http.ResponseWriter, r *http.Request, page adminPageData) {
	level, ok := adminChoice(r, "level", "all", "all", "problems")
	if !ok {
		http.Error(w, "Invalid log level", http.StatusBadRequest)
		return
	}
	writeHTML(w, adminLogTemplate, struct {
		adminPageData
		Level   string
		Entries []logEntry
		Limit   int
	}{page, level, admin.log.latest(level == "problems"), maxLogEntries})
}
