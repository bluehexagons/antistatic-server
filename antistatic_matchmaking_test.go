package main

import (
	"net/http"
	"strings"
	"testing"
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
