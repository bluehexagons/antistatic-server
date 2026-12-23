package main

import (
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestQueueTimesCountHowSearchesEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newLobbyHandler(DefaultConfig())
		search := func(method, ticket, address, token string) string {
			var body any
			if method == http.MethodPut {
				body = matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}
			}
			rec := serveMatchmakingRequestWithToken(h, method, "/1.0.0/matchmaking/default/"+ticket+"/45860", address+":32000", body, token)
			return decodeMatchmakingResponse(t, rec).Token
		}
		// One player waits 12 seconds for an opponent and then leaves the match.
		token := search(http.MethodPut, "TicketA", "198.51.100.10", "")
		time.Sleep(12 * time.Second)
		search(http.MethodPut, "TicketB", "198.51.100.11", "")
		search(http.MethodDelete, "TicketA", "198.51.100.10", token)
		// Another cancels after 20 seconds.
		token = search(http.MethodPut, "TicketC", "198.51.100.12", "")
		time.Sleep(20 * time.Second)
		search(http.MethodDelete, "TicketC", "198.51.100.12", token)
		// The last one stops checking in after 40 seconds.
		token = search(http.MethodPut, "TicketD", "198.51.100.13", "")
		for range 4 {
			time.Sleep(10 * time.Second)
			search(http.MethodPut, "TicketD", "198.51.100.13", token)
		}
		time.Sleep(time.Hour - 80*time.Second)
		h.sweepExpired(time.Now())

		hours := h.Metrics.recentActivity(time.Now())
		var total activityBucket
		for _, hour := range hours[len(hours)-2:] {
			total.add(hour)
		}
		var matched, unmatched queueWaits
		matched[0], matched[2] = 1, 1
		unmatched[3], unmatched[5] = 1, 1
		if total.Matched != matched || total.Unmatched != unmatched {
			t.Errorf("matched %v and unmatched %v, want %v and %v", total.Matched, total.Unmatched, matched, unmatched)
		}
		if total.Attempts != 4 || total.Matches != 1 || total.QueueCancellations != 2 || total.QueueExpirations != 1 {
			t.Errorf("activity = %+v", total)
		}
	})
}

func TestUnconfirmedAccountMatchIsStillASearch(t *testing.T) {
	ticket := &MatchmakingTicket{MatchedID: "match", account: accountBinding{ID: "binding"}}
	if !ticket.searching() {
		t.Error("an unconfirmed match ended the search")
	}
	ticket.accountMatchPublished = true
	if ticket.searching() {
		t.Error("a confirmed match did not end the search")
	}
	ticket.accountMatchPublished = false
	ticket.scrubForReportRetention()
	if ticket.searching() {
		t.Error("a ticket kept for reports is searching")
	}
}

func TestAdminShowsMatchmaking(t *testing.T) {
	handler, lobby := newTestService(t)
	empty := adminPage(handler, "/admin/matchmaking").Body.String()
	for _, want := range []string{"Nobody has searched", "No search has ended", "None recorded", "Americas community queue"} {
		if !strings.Contains(empty, want) {
			t.Errorf("page without players is missing %q", want)
		}
	}

	body := matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}
	put := func(queue, ticket, address, self, peer string) matchmakingResponse {
		return decodeMatchmakingResponse(t, serveMatchmakingRequestWithTokenAndTags(lobby, http.MethodPut,
			"/1.2.3/matchmaking/"+queue+"/"+ticket+"/45860", address+":32000", body, "", self, peer, ""))
	}
	put("default", "SecretTicketA", "198.51.100.10", "", "")
	host := put("default", "SecretTicketB", "198.51.100.11", "", "")
	put("default", "SecretTicketC", "198.51.100.12", "", "")
	put("code", "SecretTicketD", "198.51.100.13", "ALPHA1", "BRAVO2")
	put("code", "SecretTicketE", "198.51.100.14", "GAMMA3", "DELTA4")
	reported := decodeReportID(t, serveMatchmakingRequestWithToken(lobby, http.MethodPost, "/1.2.3/matchmaking/default/SecretTicketB/45860/report",
		"198.51.100.11:32000", gameReportRequest{Event: "match_sim_desync"}, host.Token))

	for _, target := range []string{"/admin/matchmaking", "/admin/matchmaking?window=14d"} {
		page := adminPage(handler, target)
		shown := page.Body.String()
		if page.Code != http.StatusOK {
			t.Fatalf("%s = %d: %s", target, page.Code, shown)
		}
		for _, want := range []string{
			"<strong>Searching now</strong><span>3<", "<strong>Matches being introduced</strong><span>1<",
			"<strong>Searches started</strong><span>5<", "<strong>Players matched</strong><span>100%<",
			"<strong>90% matched within</strong><span>≤ 5 s<", "Matched: 2 · Left without a match: 0",
			`<code>match_sim_desync</code></td><td class="number">1<`, reported, "<td>default</td>", "<td>1.2.3</td>",
		} {
			if !strings.Contains(shown, want) {
				t.Errorf("%s is missing %q", target, want)
			}
		}
		if count := strings.Count(shown, "<td>Match by Code</td>"); count != 1 {
			t.Errorf("%s lists %d queues for friends, want 1", target, count)
		}
		for _, private := range []string{"SecretTicket", "alpha1", "ALPHA1", "198.51.100", host.Token} {
			if strings.Contains(shown, private) {
				t.Errorf("%s shows %q", target, private)
			}
		}
	}
	if got := adminPage(handler, "/admin/matchmaking?window=1h").Code; got != http.StatusBadRequest {
		t.Errorf("hourly activity for a single hour = %d, want 400", got)
	}
}
