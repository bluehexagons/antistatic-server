package main

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMatchmakingSeparatesPeerVersions(t *testing.T) {
	const current = "0.10.22/menu-input-context-3/contacts-1"
	for _, tc := range []struct{ name, version, peer string }{
		{"prior revision", "0.10.22", "0.10.22/menu-input-context-3"},
		{"missing revision", "0.10.22", ""},
		{"different package", "0.10.21", current},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestLobbyHandler()
			put := func(id, version, peer, port, bearer string, status int) matchmakingResponse {
				t.Helper()
				body := matchmakingRequest{PeerVersion: peer, Metadata: matchmakingMetadata{Character: "Carbon"}, RegistrationToken: id + "-proof"}
				rec := serveMatchmakingRequestWithToken(h, http.MethodPut, "/"+version+"/matchmaking/default/"+id+"/"+port, "198.51.100.10:32000", body, bearer)
				if rec.Code != status {
					t.Fatalf("%s: got %d, want %d: %s", id, rec.Code, status, rec.Body)
				}
				if status != http.StatusOK {
					return matchmakingResponse{}
				}
				return decodeMatchmakingResponse(t, rec)
			}

			older := put("Older", tc.version, tc.peer, "45860", "", http.StatusOK)
			first := put("First", "0.10.22", current, "45861", "", http.StatusOK)
			if first.Status != "waiting" || first.Match != nil || first.Queue.PlayersWaiting != 1 || first.Queue.QueueAttemptCount != 1 {
				t.Fatalf("incompatible player affected the current pool: %#v", first)
			}
			// Neither a proof-only retry nor a bearer refresh may move a ticket.
			put("First", tc.version, tc.peer, "45861", "", http.StatusConflict)
			put("Older", "0.10.22", current, "45860", older.Token, http.StatusConflict)
			second := put("Second", "0.10.22", current, "45862", "", http.StatusOK)
			if second.Status != "matched" || second.Match.Peer.Endpoints[0].Port != 45861 || second.Queue.QueueAttemptCount != 2 {
				t.Fatalf("expected compatible assignment: %#v", second)
			}
			put("First", tc.version, tc.peer, "45861", first.Token, http.StatusConflict)
			recovered := put("First", "0.10.22", current, "45861", "", http.StatusOK)
			if recovered.Status != "matched" || recovered.Token != first.Token {
				t.Fatal("lost response did not recover the same compatible match")
			}
			remaining := put("Older", tc.version, tc.peer, "45860", older.Token, http.StatusOK)
			if remaining.Status != "waiting" || remaining.Queue.MatchCount != 0 || remaining.Queue.PlayersWaiting != 1 {
				t.Fatalf("match leaked into the older pool: %#v", remaining)
			}
		})
	}
}

func TestMatchmakingCodeOwnerCanUpgradeWithoutMixingRevisions(t *testing.T) {
	h := newTestLobbyHandler()
	put := func(ticket, port, self, peer, revision string) matchmakingResponse {
		t.Helper()
		body := matchmakingRequest{PeerVersion: revision, Metadata: matchmakingMetadata{Character: "Carbon"}}
		rec := serveMatchmakingRequestWithTokenAndTags(h, http.MethodPut, "/0.10.22/matchmaking/code/"+ticket+"/"+port, "198.51.100.10:32000", body, "", self, peer, self+"-secret")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d: %s", ticket, rec.Code, rec.Body)
		}
		return decodeMatchmakingResponse(t, rec)
	}
	older := put("Old", "45860", "ALPHA1", "BRAVO2", "0.10.22/old")
	first := put("First", "45861", "BRAVO2", "ALPHA1", "0.10.22/new")
	if first.Status != "waiting" || first.Match != nil || first.Queue.PlayersWaiting != 1 {
		t.Fatal("introduced reciprocal tags with incompatible versions")
	}
	updated := put("New", "45862", "ALPHA1", "BRAVO2", "0.10.22/new")
	if updated.Status != "matched" || updated.TagToken != older.TagToken || len(h.Waiting) != 0 {
		t.Fatal("code owner could not replace an incompatible search and match")
	}
}

func TestMatchmakingRejectsInvalidPeerVersions(t *testing.T) {
	h := newTestLobbyHandler()
	for _, version := range []string{"bad version", "a|b", strings.Repeat("x", 129)} {
		body := matchmakingRequest{PeerVersion: version, Metadata: matchmakingMetadata{Character: "Carbon"}}
		rec := serveMatchmakingRequest(h, http.MethodPut, "/0.10.22/matchmaking/default/Ticket/45860", "198.51.100.10:32000", body)
		if rec.Code != http.StatusBadRequest || len(h.Tickets) > 0 {
			t.Fatalf("accepted invalid peer version %q: %d", version, rec.Code)
		}
	}
}

func TestMatchmakingCountsPlayersOnOtherVersions(t *testing.T) {
	h := newTestLobbyHandler()
	port := 45000
	search := func(id, version, peer string) *matchmakingQueueResponse {
		t.Helper()
		port++
		body := matchmakingRequest{PeerVersion: peer, Metadata: matchmakingMetadata{Character: "Carbon"}}
		target := "/" + version + "/matchmaking/default/" + id + "/" + strconv.Itoa(port)
		return decodeMatchmakingResponse(t, serveMatchmakingRequest(h, http.MethodPut, target, "198.51.100.10:32000", body)).Queue
	}
	expect := func(name string, queue *matchmakingQueueResponse, others, newer int) {
		t.Helper()
		if queue.PlayersWaiting != 1 || queue.OtherVersionPlayersWaiting != others || queue.NewerVersionPlayersWaiting != newer {
			t.Errorf("%s: %+v, want %d on other versions and %d newer", name, queue, others, newer)
		}
	}
	expect("alone", search("Old", "0.11.9", "0.11.9/a"), 0, 0)
	expect("newest", search("New", "0.11.10", "0.11.10/a"), 1, 0)
	expect("same release, other rules", search("Rules", "0.11.10", "0.11.10/b"), 2, 0)
	expect("development build", search("Dev", "0.12.0-dev", "0.12.0-dev/a"), 3, 0)
	expect("oldest", search("Oldest", "0.10.30", "0.10.30/a"), 4, 3)

	// A refresh and a poll that times out report the same.
	ticket := h.Tickets[matchmakingTicketKey("0.9.5", "default", "Old")]
	h.Mu.Lock()
	defer h.Mu.Unlock()
	now := time.Now()
	state, _ := h.matchmakingStateLocked("0.9.5", "default", "Old", ticket.Token, now)
	expect("polled", state.Queue, 4, 2)
	// Players who left do not linger until the next sweep.
	timeout := h.Config.Timeouts.MatchmakingTicket.Duration()
	for _, other := range h.Tickets {
		if other != ticket {
			other.CheckedIn = now.Add(-timeout)
		}
	}
	state, _ = h.matchmakingStateLocked("0.9.5", "default", "Old", ticket.Token, now)
	expect("after the others left", state.Queue, 0, 0)
}

func TestMatchByCodeCountsOnlyTheFriendOnAnotherVersion(t *testing.T) {
	h := newTestLobbyHandler()
	put := func(ticket, address, self, peer, version string) matchmakingResponse {
		t.Helper()
		body := matchmakingRequest{PeerVersion: version + "/a", Metadata: matchmakingMetadata{Character: "Carbon"}}
		return decodeMatchmakingResponse(t, serveMatchmakingRequestWithTokenAndTags(
			h, http.MethodPut, "/"+version+"/matchmaking/code/"+ticket+"/45860", address, body, "", self, peer, self+"-secret"))
	}
	put("Friend", "198.51.100.10:32000", "ALPHA1", "BRAVO2", "0.11.3")
	put("Stranger", "198.51.100.11:32000", "CHARL3", "ALPHA1", "0.11.3")
	waiting := put("Mine", "198.51.100.12:32000", "BRAVO2", "ALPHA1", "0.11.2")
	if waiting.Queue.OtherVersionPlayersWaiting != 1 || waiting.Queue.NewerVersionPlayersWaiting != 1 {
		t.Fatalf("friend on a newer version was not counted alone: %+v", waiting.Queue)
	}
	updated := put("Updated", "198.51.100.12:32000", "BRAVO2", "ALPHA1", "0.11.3")
	if updated.Status != "matched" || updated.Queue.OtherVersionPlayersWaiting != 0 {
		t.Fatalf("updating did not match the friend: %+v", updated)
	}
}

func TestNewerClientVersion(t *testing.T) {
	for _, tc := range []struct {
		version, than string
		newer         bool
	}{
		{"0.11.10", "0.11.9", true}, {"0.11.9", "0.11.10", false}, {"1.0.0", "0.99.99", true},
		{"0.12.0", "0.11.7", true}, {"0.11.3", "0.11.3", false}, {"0.12.0-dev", "0.11.3", false},
		{"0.12.0", "0.11.3-dev", false}, {"0.12", "0.11.3", false}, {"", "0.11.3", false},
		{"0.11.99999999999999999999", "0.11.3", false}, {"-1.0.0", "0.0.0", false},
	} {
		if got := newerClientVersion(tc.version, tc.than); got != tc.newer {
			t.Errorf("newerClientVersion(%q, %q) = %v, want %v", tc.version, tc.than, got, tc.newer)
		}
	}
}
