package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func testPool(queue string) matchmakingPool {
	return matchmakingPool{CompatibilityID: "0.9.5", ClientVersion: "0.9.5", Queue: queue}
}

func serveMatchmakingRequest(h *lobbyHandler, method, target, remoteAddr string, body any) *httptest.ResponseRecorder {
	return serveMatchmakingRequestWithToken(h, method, target, remoteAddr, body, "")
}

func serveMatchmakingRequestWithToken(h *lobbyHandler, method, target, remoteAddr string, body any, token string) *httptest.ResponseRecorder {
	return serveMatchmakingRequestWithTokenAndTags(h, method, target, remoteAddr, body, token, "", "", "")
}

// This helper's target is a compact test tuple containing identity, queue,
// ticket, and port. It always emits the current /api/v1 JSON contract; the
// removed network routes are tested directly in TestLegacyProtocolRoutesAreRemoved.
func serveMatchmakingRequestWithTokenAndTags(h *lobbyHandler, method, target, remoteAddr string, body any, token, selfTag, peerTag, tagToken string) *httptest.ResponseRecorder {
	rawTarget, query, _ := strings.Cut(target, "?")
	parts := strings.Split(strings.Trim(rawTarget, "/"), "/")
	if len(parts) < 5 || parts[1] != "matchmaking" {
		panic("invalid matchmaking test target: " + target)
	}
	queue, ticket := parts[2], parts[3]
	port, _ := strconv.Atoi(parts[4])
	isReport := len(parts) == 6 && parts[5] == "report"
	target = apiPrefix + "/matchmaking/" + ticket
	if isReport {
		target += "/outcome"
	}
	if query != "" {
		target += "?" + query
	}
	identity := clientIdentity{ClientVersion: parts[0], CompatibilityID: h.Config.Service.CompatibilityID}
	tags := (*matchmakingTagPair)(nil)
	if selfTag != "" || peerTag != "" {
		tags = &matchmakingTagPair{Self: selfTag, Peer: peerTag, SelfToken: tagToken}
		queue = "code"
	} else if method != http.MethodPut {
		if parsed, ok := parseMatchCodeQueue(queue); ok {
			tags = &parsed
			queue = "code"
		}
	}
	switch request := body.(type) {
	case matchmakingRequest:
		request.clientIdentity = identity
		request.Queue = queue
		request.Port = port
		request.MatchCode = tags
		body = request
	case gameReportRequest:
		request.clientIdentity = identity
		request.Queue = queue
		request.MatchCode = tags
		body = request
	case nil:
		if method == http.MethodDelete {
			body = matchmakingCancelRequest{
				clientIdentity: identity,
				Queue:          queue,
				MatchCode:      tags,
			}
		} else {
			body = matchmakingRequest{
				clientIdentity: identity,
				Queue:          queue,
				Port:           port,
				MatchCode:      tags,
			}
		}
	}
	var reader *bytes.Reader
	if body != nil {
		data, ok := body.(json.RawMessage)
		if !ok {
			var err error
			data, err = json.Marshal(body)
			if err != nil {
				panic(err)
			}
		}
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}

	req := httptest.NewRequest(method, target, reader)
	req.RemoteAddr = remoteAddr
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	return rec
}

// parseMatchCodeQueue recovers the claim behind a canonical code queue so tests
// can address one by name.
func parseMatchCodeQueue(queue string) (matchmakingTagPair, bool) {
	lower := strings.ToLower(queue)
	if !strings.HasPrefix(lower, matchCodeQueuePrefix) {
		return matchmakingTagPair{}, false
	}
	parts := strings.Split(lower[len(matchCodeQueuePrefix):], "-")
	if len(parts) != 2 {
		return matchmakingTagPair{}, false
	}
	first := normalizeMatchmakingTag(parts[0])
	second := normalizeMatchmakingTag(parts[1])
	if !validateMatchmakingTag(first) || !validateMatchmakingTag(second) {
		return matchmakingTagPair{}, false
	}
	return matchmakingTagPair{Self: first, Peer: second}, true
}

func decodeReportID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var response reportResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("unable to decode report response: %v; body=%q", err, rec.Body.String())
	}
	return response.ReportID
}

func decodeMatchmakingResponse(t *testing.T, rec *httptest.ResponseRecorder) matchmakingResponse {
	t.Helper()

	var response matchmakingResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("unable to decode response: %v; body=%q", err, rec.Body.String())
	}

	return response
}

func TestMatchmakingMatchIDIsBoundedAndKeepsQueuePrefix(t *testing.T) {
	short := matchmakingMatchID("0.9.5", "default", MatchParticipant{TicketID: "TicketA"}, MatchParticipant{TicketID: "TicketB"})
	if short != "0.9.5|default|TicketA|TicketB" {
		t.Fatalf("short match ID = %q, want readable components", short)
	}

	version := strings.Repeat("v", 64)
	queue := strings.Repeat("q", 64)
	first := MatchParticipant{TicketID: strings.Repeat("a", 64)}
	second := MatchParticipant{TicketID: strings.Repeat("b", 64)}
	id := matchmakingMatchID(version, queue, first, second)
	if len(id) > maxMatchmakingMatchIDLength {
		t.Fatalf("long match ID length = %d, want at most %d", len(id), maxMatchmakingMatchIDLength)
	}
	if !strings.HasPrefix(id, version+"|"+queue+"|") || strings.Count(id, "|") != 2 {
		t.Fatalf("long match ID = %q, want version and queue followed by an opaque digest", id)
	}
	if again := matchmakingMatchID(version, queue, first, second); again != id {
		t.Fatalf("long match ID is not deterministic: %q != %q", again, id)
	}
	second.TicketID = strings.Repeat("c", 64)
	if changed := matchmakingMatchID(version, queue, first, second); changed == id {
		t.Fatal("long match ID did not change with its participant")
	}
}

func TestMatchmakingTicketCreatesWaitingResponse(t *testing.T) {
	h := newTestLobbyHandler()
	rec := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})

	if rec.Code != http.StatusOK {
		t.Fatalf("PUT returned status %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}

	response := decodeMatchmakingResponse(t, rec)
	if response.Status != "waiting" {
		t.Fatalf("status = %q, want waiting", response.Status)
	}
	if response.Ticket != "TicketA" || len(response.Endpoints) != 1 || response.Endpoints[0].IP != "198.51.100.10" || response.Endpoints[0].Port != 45860 {
		t.Fatalf("response = %#v, want ticket/IP/port preserved", response)
	}
	if response.Token == "" {
		t.Fatalf("response token was empty")
	}
	if response.Queue == nil || response.Queue.PlayersWaiting != 1 {
		t.Fatalf("queue stats = %#v, want one waiting player", response.Queue)
	}
	if len(h.Tickets) != 1 || len(h.Matches) != 0 {
		t.Fatalf("handler maps = tickets:%d matches:%d, want 1/0", len(h.Tickets), len(h.Matches))
	}
	if got := h.Metrics.successfulMatches.Load(); got != 0 {
		t.Fatalf("successful matches = %d, want 0", got)
	}
}

func TestMatchmakingClientGameReportIsAuthenticatedAndAggregated(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	firstResponse := decodeMatchmakingResponse(t, first)
	second := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketB/45861", "198.51.100.20:32001", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}})
	if second.Code != http.StatusOK || decodeMatchmakingResponse(t, second).Status != "matched" {
		t.Fatalf("second ticket did not match: status=%d body=%s", second.Code, second.Body.String())
	}

	target := "/0.9.5/matchmaking/default/TicketA/45860/report"
	rec := serveMatchmakingRequestWithToken(h, http.MethodPost, target, "198.51.100.10:32000", gameReportRequest{Event: "match_connect_failed"}, firstResponse.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("game report status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := h.Metrics.gameErrors.Load(); got != 1 {
		t.Fatalf("game error count = %d, want one report", got)
	}
	failureReportID := decodeReportID(t, rec)
	if failureReportID == "" {
		t.Fatal("game report should return a report ID")
	}
	_, gameErrors := h.Metrics.snapshotRecentErrors()
	if len(gameErrors) != 1 || gameErrors[0].ReportID != failureReportID {
		t.Fatalf("recent game errors = %#v, want report ID %q", gameErrors, failureReportID)
	}

	rec = serveMatchmakingRequestWithToken(h, http.MethodPost, target, "198.51.100.10:32000", gameReportRequest{Event: "match_connected"}, firstResponse.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("successful game report status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := h.Metrics.matchSuccesses.Load(); got != 1 {
		t.Fatalf("match connection success count = %d, want one report", got)
	}

	rec = serveMatchmakingRequestWithToken(h, http.MethodPost, target, "198.51.100.10:32000", gameReportRequest{Event: "match_connected"}, firstResponse.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("duplicate game report status = %d, want %d", rec.Code, http.StatusOK)
	}
	connectedReportID := decodeReportID(t, rec)
	if connectedReportID == "" {
		t.Fatal("duplicate game report should return its original report ID")
	}
	rec = serveMatchmakingRequestWithToken(h, http.MethodPost, target, "198.51.100.10:32000", gameReportRequest{Event: "match_connected"}, firstResponse.Token)
	if got := decodeReportID(t, rec); got != connectedReportID {
		t.Fatalf("duplicate report ID = %q, want stable %q", got, connectedReportID)
	}

	rec = serveMatchmakingRequestWithToken(h, http.MethodPost, target, "198.51.100.10:32000", gameReportRequest{Event: "match_sim_desync"}, firstResponse.Token)
	if rec.Code != http.StatusOK || decodeReportID(t, rec) == "" {
		t.Fatalf("sim-desync report status/body = %d/%q, want 200/report ID", rec.Code, rec.Body.String())
	}
	h.Mu.RLock()
	stats := h.Queues[testPool("default")]
	h.Mu.RUnlock()
	if stats == nil || stats.Attempts != 2 || stats.Matches != 1 || stats.FailedConnections != 1 || stats.SuccessfulConnections != 1 {
		t.Fatalf("queue stats = %#v, want attempts/match/outcomes", stats)
	}

	rec = serveMatchmakingRequestWithToken(h, http.MethodPost, target, "198.51.100.10:32000", gameReportRequest{Event: "not-a-real-error"}, firstResponse.Token)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid game report status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	rec = serveMatchmakingRequestWithToken(h, http.MethodPost, target, "198.51.100.10:32000", gameReportRequest{Event: "match_runtime_error"}, "wrong-token")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthorized game report status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if got := h.Metrics.gameErrors.Load(); got != 2 {
		t.Fatalf("authorized sim report plus invalid reports changed game error count to %d", got)
	}
}

func TestNetplayReportPersistenceAndFailureIsolation(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	h := newTestLobbyHandler()
	h.Store = store
	first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	firstResponse := decodeMatchmakingResponse(t, first)
	second := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketB/45861", "198.51.100.20:32001", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}})
	if second.Code != http.StatusOK || decodeMatchmakingResponse(t, second).Status != "matched" {
		t.Fatalf("second ticket did not match: %d %s", second.Code, second.Body.String())
	}
	target := "/0.9.5/matchmaking/default/TicketA/45860/report"
	openNormally := store.openAppend
	writeStarted := make(chan struct{})
	writeRelease := make(chan struct{})
	store.mu.Lock()
	store.openAppend = func(path string) (appendFile, error) {
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		return &faultAppendFile{File: file, write: func(payload []byte) (int, error) {
			close(writeStarted)
			<-writeRelease
			return file.Write(payload)
		}}, nil
	}
	store.mu.Unlock()
	recorder := serveMatchmakingRequestWithToken(h, http.MethodPost, target, "198.51.100.10:32000", gameReportRequest{Event: "match_connect_failed"}, firstResponse.Token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("persisted netplay report status = %d", recorder.Code)
	}
	select {
	case <-writeStarted:
	case <-time.After(time.Second):
		t.Fatal("netplay worker did not start blocked persistence")
	}
	close(writeRelease)
	waitForTestCondition(t, func() bool {
		records, err := store.netplay()
		return err == nil && len(records) == 1
	})
	store.mu.Lock()
	store.openAppend = openNormally
	store.mu.Unlock()
	records, err := store.netplay()
	if err != nil || records[0].ID != decodeReportID(t, recorder) || records[0].AppVersion != "0.9.5" || records[0].Event != "match_connect_failed" {
		t.Fatalf("persisted netplay records = %#v, %v", records, err)
	}

	store.mu.Lock()
	store.openAppend = func(path string) (appendFile, error) {
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		return &faultAppendFile{File: file, write: func([]byte) (int, error) {
			return 0, errors.New("injected netplay persistence failure")
		}}, nil
	}
	store.mu.Unlock()
	recorder = serveMatchmakingRequestWithToken(h, http.MethodPost, target, "198.51.100.10:32000", gameReportRequest{Event: "match_runtime_error"}, firstResponse.Token)
	if recorder.Code != http.StatusOK || decodeReportID(t, recorder) == "" {
		t.Fatalf("storage failure changed report response = %d / %q", recorder.Code, recorder.Body.String())
	}
	runtimeReportID := decodeReportID(t, recorder)
	waitForTestCondition(t, func() bool {
		store.netplayMu.Lock()
		defer store.netplayMu.Unlock()
		_, pending := store.netplayPending[runtimeReportID]
		return !pending
	})
	h.Mu.RLock()
	ticket := h.Tickets[matchmakingTicketKey("0.9.5", "default", "TicketA")]
	recorded := ticket != nil && ticket.reportedEvents&uint8(1<<gameReportEventIndex("match_runtime_error")) != 0
	h.Mu.RUnlock()
	if !recorded {
		t.Fatal("storage failure rolled back accepted netplay report state")
	}

	store.mu.Lock()
	store.openAppend = openNormally
	store.mu.Unlock()
	recorder = serveMatchmakingRequestWithToken(h, http.MethodPost, target, "198.51.100.10:32000", gameReportRequest{Event: "match_runtime_error"}, firstResponse.Token)
	if recorder.Code != http.StatusOK || decodeReportID(t, recorder) != runtimeReportID {
		t.Fatalf("duplicate retry response = %d / %q, want stable %q", recorder.Code, recorder.Body.String(), runtimeReportID)
	}
	waitForTestCondition(t, func() bool {
		records, err := store.netplay()
		return err == nil && len(records) == 2
	})
	recorder = serveMatchmakingRequestWithToken(h, http.MethodPost, target, "198.51.100.10:32000", gameReportRequest{Event: "match_runtime_error"}, firstResponse.Token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("persisted duplicate status = %d", recorder.Code)
	}
	records, err = store.netplay()
	if err != nil || len(records) != 2 {
		t.Fatalf("persisted duplicate created extra records: %#v, %v", records, err)
	}
}

func waitForTestCondition(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for asynchronous condition")
}

func TestMatchedTicketsAreScrubbedAndRetainedForRuntimeReports(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{
		Metadata:       matchmakingMetadata{Character: "Carbon"},
		LocalIPs:       []string{"192.168.1.10"},
		LocalEndpoints: []Endpoint{{IP: "192.168.1.10", Port: 45860}},
	})
	firstResponse := decodeMatchmakingResponse(t, first)
	second := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketB/45861", "198.51.100.20:32001", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}})
	if second.Code != http.StatusOK {
		t.Fatalf("second ticket did not match: status=%d body=%s", second.Code, second.Body.String())
	}

	now := time.Now()
	h.Mu.Lock()
	for _, match := range h.Matches {
		match.CreatedAt = now.Add(-defaultMatchmakingMatchTimeout - time.Second)
	}
	h.cleanupMatchmakingLocked(now)
	ticket := h.Tickets[matchmakingTicketKey("0.9.5", "default", "TicketA")]
	if len(h.Matches) != 0 || len(h.Tickets) != 2 {
		t.Fatalf("post-match cleanup retained matches/tickets = %d/%d, want 0/2", len(h.Matches), len(h.Tickets))
	}
	if ticket == nil || ticket.Metadata.Character != "" || len(ticket.Endpoints) != 0 || len(ticket.LocalIPs) != 0 || len(ticket.LocalEndpoints) != 0 {
		t.Fatalf("retained report ticket still contains matchmaking metadata: %#v", ticket)
	}
	h.Mu.Unlock()

	target := "/0.9.5/matchmaking/default/TicketA/45860/report"
	state := serveMatchmakingRequestWithToken(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}, firstResponse.Token)
	if state.Code != http.StatusOK || decodeMatchmakingResponse(t, state).Status != "canceled" {
		t.Fatalf("retained ticket poll = %d/%s, want canceled", state.Code, state.Body.String())
	}
	rec := serveMatchmakingRequestWithToken(h, http.MethodPost, target, "198.51.100.10:32000", gameReportRequest{Event: "match_runtime_error"}, firstResponse.Token)
	if rec.Code != http.StatusOK || decodeReportID(t, rec) == "" {
		t.Fatalf("retained runtime report status/body = %d/%q", rec.Code, rec.Body.String())
	}
	h.Mu.Lock()
	h.Tickets[matchmakingTicketKey("0.9.5", "default", "TicketA")].CheckedIn = now.Add(-defaultMatchmakingReportRetention - time.Second)
	h.Mu.Unlock()
	expired := serveMatchmakingRequestWithToken(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}, firstResponse.Token)
	if expired.Code != http.StatusNotFound {
		t.Fatalf("expired report poll returned %d, want %d", expired.Code, http.StatusNotFound)
	}

	h.Mu.Lock()
	for _, retained := range h.Tickets {
		retained.CheckedIn = now.Add(-defaultMatchmakingReportRetention - time.Second)
	}
	h.cleanupMatchmakingLocked(now)
	remaining := len(h.Tickets)
	h.Mu.Unlock()
	if remaining != 0 {
		t.Fatalf("report retention cleanup left %d tickets, want 0", remaining)
	}
}

func TestMatchedTicketRefreshDoesNotExtendReportRetention(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	firstResponse := decodeMatchmakingResponse(t, first)
	second := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketB/45861", "198.51.100.20:32001", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}})
	if second.Code != http.StatusOK {
		t.Fatalf("second ticket did not match: status=%d body=%s", second.Code, second.Body.String())
	}

	oldCheckIn := time.Now().Add(-defaultMatchmakingReportRetention - time.Second)
	h.Mu.Lock()
	key := matchmakingTicketKey("0.9.5", "default", "TicketA")
	h.Tickets[key].CheckedIn = oldCheckIn
	h.Mu.Unlock()

	refresh := serveMatchmakingRequestWithToken(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/default/TicketA/45860",
		"198.51.100.10:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
		firstResponse.Token,
	)
	if refresh.Code != http.StatusOK {
		t.Fatalf("matched refresh returned %d, want %d: %s", refresh.Code, http.StatusOK, refresh.Body.String())
	}

	h.Mu.RLock()
	checkIn := h.Tickets[key].CheckedIn
	h.Mu.RUnlock()
	if !checkIn.Equal(oldCheckIn) {
		t.Fatalf("matched refresh extended report retention: before=%v after=%v", oldCheckIn, checkIn)
	}
}

func TestMatchmakingCapacityIgnoresExpiredMatchReportTickets(t *testing.T) {
	h := newTestLobbyHandler()
	now := time.Now()
	h.Mu.Lock()
	for i := range maxMatchmakingTickets {
		ticket := &MatchmakingTicket{
			ID:        fmt.Sprintf("Report%d", i),
			Version:   "0.9.5",
			Queue:     "default",
			Token:     fmt.Sprintf("token-%d", i),
			MatchedID: "expired-match",
			CreatedAt: now,
			CheckedIn: now,
		}
		h.Tickets[matchmakingTicketKey(ticket.Version, ticket.Queue, ticket.ID)] = ticket
		h.retainForReportsLocked(ticket)
	}
	h.Mu.Unlock()

	rec := serveMatchmakingRequest(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/default/ActiveTicket/45860",
		"198.51.100.10:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
	)
	if rec.Code != http.StatusOK {
		t.Fatalf("active ticket rejected with report-retained capacity full: %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMatchmakingWaitingResponseIncludesQueueWaits(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	token := decodeMatchmakingResponse(t, first).Token

	h.Mu.Lock()
	ticket := h.Tickets[matchmakingTicketKey("0.9.5", "default", "TicketA")]
	ticket.CreatedAt = time.Now().Add(-12 * time.Second)
	h.Mu.Unlock()

	rec := serveMatchmakingRequestWithToken(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET returned status %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	response := decodeMatchmakingResponse(t, rec)
	if response.Queue == nil {
		t.Fatalf("queue stats missing from waiting response")
	}
	if response.Queue.PlayersWaiting != 1 {
		t.Fatalf("players waiting = %d, want 1", response.Queue.PlayersWaiting)
	}
	if response.Queue.OwnWaitMs < 11000 || response.Queue.OldestWaitMs < response.Queue.OwnWaitMs {
		t.Fatalf("queue waits = %#v, want own wait around 12s and oldest at least own wait", response.Queue)
	}
}

func TestQueueStatisticsFollowActivePoolsAtCapacity(t *testing.T) {
	h := newTestLobbyHandler()
	now := time.Now()
	busy, idle := testPool("busy"), testPool("idle")
	h.recordMatchmakingAttemptLocked(busy, now)
	h.recordMatchmakingAttemptLocked(idle, now.Add(time.Millisecond))
	for i := range maxMatchmakingQueues - 2 {
		h.recordMatchmakingAttemptLocked(testPool(strconv.Itoa(i)), now.Add(time.Second))
	}
	h.recordMatchmakingAttemptLocked(busy, now.Add(time.Minute))

	body := matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}
	response := decodeMatchmakingResponse(t, serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", body))
	if response.Queue == nil || response.Queue.QueueAttemptCount != 1 {
		t.Fatalf("new pool statistics = %#v, want its first attempt counted", response.Queue)
	}
	if len(h.Queues) != maxMatchmakingQueues || h.Queues[idle] != nil || h.Queues[busy] == nil || h.Queues[busy].Attempts != 2 {
		t.Fatalf("full table kept %d pools, idle=%v busy=%v; want only the idlest forgotten", len(h.Queues), h.Queues[idle], h.Queues[busy])
	}
}

func TestMatchmakingRefreshPreservesTicketAndUpdatesCheckIn(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	token := decodeMatchmakingResponse(t, first).Token

	key := matchmakingTicketKey("0.9.5", "default", "TicketA")
	h.Mu.Lock()
	h.Tickets[key].CheckedIn = time.Now().Add(-defaultMatchmakingTicketTimeout / 2)
	before := h.Tickets[key].CheckedIn
	h.Mu.Unlock()

	rec := serveMatchmakingRequestWithToken(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh returned status %d, want %d", rec.Code, http.StatusOK)
	}

	h.Mu.RLock()
	updated := h.Tickets[key].CheckedIn
	updatedEndpoints := append([]Endpoint(nil), h.Tickets[key].Endpoints...)
	h.Mu.RUnlock()
	if !updated.After(before) {
		t.Fatalf("checked-in time was not refreshed: before=%v after=%v", before, updated)
	}
	if len(updatedEndpoints) != 1 || updatedEndpoints[0].Port != 45860 {
		t.Fatalf("ticket endpoints = %#v, want one entry on port 45860", updatedEndpoints)
	}

	conflict := serveMatchmakingRequestWithToken(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}}, token)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("metadata conflict status = %d, want %d", conflict.Code, http.StatusConflict)
	}
	if contentType := conflict.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/plain") {
		t.Fatalf("metadata conflict content type = %q, want text/plain", contentType)
	}
}

func TestMatchmakingRefreshUpdatesEndpoint(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	token := decodeMatchmakingResponse(t, first).Token

	rec := serveMatchmakingRequestWithToken(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/default/TicketA/45861",
		"198.51.100.11:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
		token,
	)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh returned status %d, want %d", rec.Code, http.StatusOK)
	}

	h.Mu.RLock()
	ticket := h.Tickets[matchmakingTicketKey("0.9.5", "default", "TicketA")]
	h.Mu.RUnlock()
	if len(ticket.Endpoints) != 1 || ticket.Endpoints[0].IP != "198.51.100.11" || ticket.Endpoints[0].Port != 45861 {
		t.Fatalf("ticket endpoints = %#v, want single replacement 198.51.100.11:45861", ticket.Endpoints)
	}
}

func TestMatchmakingRefreshRejectsWrongToken(t *testing.T) {
	h := newTestLobbyHandler()
	_ = serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})

	rec := serveMatchmakingRequestWithToken(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/default/TicketA/45861",
		"198.51.100.11:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
		"wrong-token",
	)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("refresh with wrong token returned status %d, want %d", rec.Code, http.StatusForbidden)
	}

	h.Mu.RLock()
	ticket := h.Tickets[matchmakingTicketKey("0.9.5", "default", "TicketA")]
	h.Mu.RUnlock()
	if len(ticket.Endpoints) != 1 || ticket.Endpoints[0].IP != "198.51.100.10" || ticket.Endpoints[0].Port != 45860 {
		t.Fatalf("ticket endpoints = %#v after wrong-token refresh, want unchanged 198.51.100.10:45860", ticket.Endpoints)
	}
}

func TestMatchmakingOldTokenCannotRecreateDeletedTicket(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	token := decodeMatchmakingResponse(t, first).Token
	_ = serveMatchmakingRequestWithToken(h, http.MethodDelete, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", nil, token)

	rec := serveMatchmakingRequestWithToken(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}, token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("old-token PUT returned %d, want %d", rec.Code, http.StatusNotFound)
	}
	h.Mu.RLock()
	defer h.Mu.RUnlock()
	if len(h.Tickets) != 0 {
		t.Fatalf("old-token PUT recreated %d ticket(s)", len(h.Tickets))
	}
}

func TestMatchmakingExpiredTicketCannotRefresh(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	token := decodeMatchmakingResponse(t, first).Token
	key := matchmakingTicketKey("0.9.5", "default", "TicketA")
	h.Mu.Lock()
	h.Tickets[key].CheckedIn = time.Now().Add(-defaultMatchmakingTicketTimeout - time.Second)
	h.Mu.Unlock()

	rec := serveMatchmakingRequestWithToken(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45861", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}, token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expired refresh returned %d, want %d", rec.Code, http.StatusNotFound)
	}
	h.Mu.RLock()
	defer h.Mu.RUnlock()
	if len(h.Tickets) != 0 {
		t.Fatalf("expired refresh left %d ticket(s)", len(h.Tickets))
	}
}

func TestMatchmakingMatchesCompatibleTicketsFIFO(t *testing.T) {
	h := newTestLobbyHandler()

	first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	if first.Code != http.StatusOK {
		t.Fatalf("first PUT returned %d", first.Code)
	}

	second := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketB/45861", "198.51.100.20:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}})
	if second.Code != http.StatusOK {
		t.Fatalf("second PUT returned %d", second.Code)
	}

	response := decodeMatchmakingResponse(t, second)
	if response.Status != "matched" || response.Match == nil {
		t.Fatalf("response = %#v, want matched with peer data", response)
	}
	if response.Match.Role != "client" {
		t.Fatalf("second ticket role = %q, want client", response.Match.Role)
	}
	if response.Match.Peer.Metadata.Character != "Carbon" || response.Match.Self.Metadata.Character != "Silicon" {
		t.Fatalf("match characters = %#v, want Carbon vs Silicon", response.Match)
	}
	if response.Queue == nil || response.Queue.MatchCount != 1 || response.Queue.AverageMatchWaitMs < 0 {
		t.Fatalf("queue stats after match = %#v, want recorded match stats", response.Queue)
	}

	h.Mu.RLock()
	defer h.Mu.RUnlock()
	if len(h.Matches) != 1 {
		t.Fatalf("match count = %d, want 1", len(h.Matches))
	}
	if got := h.Metrics.successfulMatches.Load(); got != 1 {
		t.Fatalf("successful matches = %d, want 1", got)
	}
	for _, ticket := range h.Tickets {
		if ticket.MatchedID == "" {
			t.Fatalf("waiting ticket remained after match: %#v", ticket)
		}
	}
}

func TestMatchmakingCodeQueueRequiresValidJSONClaim(t *testing.T) {
	h := newTestLobbyHandler()
	body := matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}

	for _, queue := range []string{"code", "CODE", "code.alpha1-bravo2"} {
		for _, target := range []string{"/0.9.5/matchmaking/" + queue + "/TicketA/45860", "/0.9.5/matchmaking/" + queue + "/TicketB/45861"} {
			if rec := serveMatchmakingRequest(h, http.MethodPut, target, "198.51.100.10:32000", body); rec.Code != http.StatusBadRequest {
				t.Fatalf("%s without a claim returned %d, want %d", target, rec.Code, http.StatusBadRequest)
			}
		}
	}

	rec := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-charl3/TicketA/45860",
		"198.51.100.10:32000",
		body,
		"",
		"ALPHA1",
		"BRAVO2",
		"",
	)
	if rec.Code != http.StatusOK {
		t.Fatalf("JSON match-code claim returned %d, want %d", rec.Code, http.StatusOK)
	}

	rec = serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-alpha1/TicketA/45860",
		"198.51.100.10:32000",
		body,
		"",
		"ALPHA1",
		"ALPHA1",
		"",
	)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("same self/peer tag headers returned %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestMatchmakingCodeQueueLeasesTagsAndMatchesReciprocalSearch(t *testing.T) {
	h := newTestLobbyHandler()

	first := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/CODE.BRAVO2-ALPHA1/TicketA/45860",
		"198.51.100.10:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
		"",
		"alpha1",
		"bravo2",
		"",
	)
	if first.Code != http.StatusOK {
		t.Fatalf("first code PUT returned %d: %s", first.Code, first.Body.String())
	}
	firstResp := decodeMatchmakingResponse(t, first)
	if firstResp.Status != "waiting" || firstResp.Token == "" || firstResp.TagToken == "" {
		t.Fatalf("first code response = %#v, want waiting with ticket and tag tokens", firstResp)
	}

	h.Mu.RLock()
	_, ticketStored := h.Tickets[matchmakingTicketKey("0.9.5", "code.alpha1-bravo2", "TicketA")]
	leaseCount := len(h.TagLeases)
	h.Mu.RUnlock()
	if !ticketStored || leaseCount != 1 {
		t.Fatalf("after first PUT ticketStored=%v leases=%d, want true/1", ticketStored, leaseCount)
	}

	second := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-bravo2/TicketB/45861",
		"198.51.100.20:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}},
		"",
		"BRAVO2",
		"ALPHA1",
		"",
	)
	if second.Code != http.StatusOK {
		t.Fatalf("second code PUT returned %d: %s", second.Code, second.Body.String())
	}
	secondResp := decodeMatchmakingResponse(t, second)
	if secondResp.Status != "matched" || secondResp.Match == nil {
		t.Fatalf("second code response = %#v, want matched", secondResp)
	}
	if secondResp.Match.Role != "client" || secondResp.Match.Peer.Metadata.Character != "Carbon" || secondResp.Match.Self.Metadata.Character != "Silicon" {
		t.Fatalf("code match = %#v, want reciprocal Carbon/Silicon match", secondResp.Match)
	}

	h.Mu.RLock()
	defer h.Mu.RUnlock()
	if len(h.TagLeases) != 2 {
		t.Fatalf("tag leases = %d after match, want both player codes leased", len(h.TagLeases))
	}
}

func TestMatchmakingCodeTagLeaseRejectsDifferentToken(t *testing.T) {
	h := newTestLobbyHandler()

	first := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-bravo2/TicketA/45860",
		"198.51.100.10:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
		"",
		"ALPHA1",
		"BRAVO2",
		"",
	)
	if first.Code != http.StatusOK {
		t.Fatalf("first code PUT returned %d: %s", first.Code, first.Body.String())
	}

	conflict := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-bravo2/TicketB/45861",
		"198.51.100.20:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}},
		"",
		"ALPHA1",
		"BRAVO2",
		"",
	)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("duplicate self tag returned %d, want %d", conflict.Code, http.StatusConflict)
	}
	if contentType := conflict.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/plain") {
		t.Fatalf("duplicate self tag content type = %q, want text/plain", contentType)
	}

	h.Mu.RLock()
	defer h.Mu.RUnlock()
	if len(h.Tickets) != 1 || len(h.TagLeases) != 1 || len(h.Matches) != 0 {
		t.Fatalf("state after duplicate tag: tickets=%d leases=%d matches=%d, want 1/1/0", len(h.Tickets), len(h.TagLeases), len(h.Matches))
	}
}

func TestMatchmakingCodeTagLeasePersistsAfterDeleteForSameToken(t *testing.T) {
	h := newTestLobbyHandler()

	first := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-bravo2/TicketA/45860",
		"198.51.100.10:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
		"",
		"ALPHA1",
		"BRAVO2",
		"",
	)
	if first.Code != http.StatusOK {
		t.Fatalf("first code PUT returned %d: %s", first.Code, first.Body.String())
	}
	firstResp := decodeMatchmakingResponse(t, first)
	token := firstResp.Token
	tagToken := firstResp.TagToken
	if tagToken == "" {
		t.Fatalf("first response tag token was empty")
	}

	deleted := serveMatchmakingRequestWithToken(h, http.MethodDelete, "/0.9.5/matchmaking/code.alpha1-bravo2/TicketA/45860", "198.51.100.10:32000", nil, token)
	if deleted.Code != http.StatusOK {
		t.Fatalf("delete returned %d, want %d: %s", deleted.Code, http.StatusOK, deleted.Body.String())
	}

	conflict := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-bravo2/TicketB/45861",
		"198.51.100.20:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}},
		"",
		"ALPHA1",
		"BRAVO2",
		"",
	)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("second lease without tag token returned %d, want %d", conflict.Code, http.StatusConflict)
	}
	if contentType := conflict.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/plain") {
		t.Fatalf("lease conflict content type = %q, want text/plain", contentType)
	}

	second := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-bravo2/TicketB/45861",
		"198.51.100.20:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}},
		"",
		"ALPHA1",
		"BRAVO2",
		tagToken,
	)
	if second.Code != http.StatusOK {
		t.Fatalf("second lease with tag token returned %d, want %d: %s", second.Code, http.StatusOK, second.Body.String())
	}
}

func TestMatchmakingCodeTagLeaseExpiresAfterTimeout(t *testing.T) {
	h := newTestLobbyHandler()

	first := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-bravo2/TicketA/45860",
		"198.51.100.10:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
		"",
		"ALPHA1",
		"BRAVO2",
		"",
	)
	if first.Code != http.StatusOK {
		t.Fatalf("first code PUT returned %d: %s", first.Code, first.Body.String())
	}

	h.Mu.Lock()
	for _, lease := range h.TagLeases {
		lease.CheckedIn = time.Now().Add(-defaultMatchmakingTagLeaseTimeout - time.Second)
	}
	h.Mu.Unlock()

	second := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-bravo2/TicketB/45861",
		"198.51.100.20:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}},
		"",
		"ALPHA1",
		"BRAVO2",
		"",
	)
	if second.Code != http.StatusOK {
		t.Fatalf("second lease after expiry returned %d, want %d: %s", second.Code, http.StatusOK, second.Body.String())
	}

	peer := serveMatchmakingRequestWithTokenAndTags(h, http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-bravo2/TicketC/45862", "198.51.100.30:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Iron"}}, "", "BRAVO2", "ALPHA1", "")
	if peer.Code != http.StatusOK {
		t.Fatalf("peer returned %d: %s", peer.Code, peer.Body.String())
	}
	result := decodeMatchmakingResponse(t, peer)
	if result.Match == nil || result.Match.Peer.Metadata.Character != "Silicon" {
		t.Fatalf("peer matched %#v, want the new tag owner Silicon", result.Match)
	}
}

func TestMatchmakingCodeTagLeaseRefreshExtendsExpiry(t *testing.T) {
	h := newTestLobbyHandler()

	first := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-bravo2/TicketA/45860",
		"198.51.100.10:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
		"",
		"ALPHA1",
		"BRAVO2",
		"",
	)
	if first.Code != http.StatusOK {
		t.Fatalf("first code PUT returned %d: %s", first.Code, first.Body.String())
	}
	firstResp := decodeMatchmakingResponse(t, first)

	h.Mu.Lock()
	lease := h.TagLeases[matchmakingTagLeaseKey("0.9.5", "ALPHA1")]
	lease.CheckedIn = time.Now().Add(-defaultMatchmakingTagLeaseTimeout / 2)
	before := lease.CheckedIn
	h.Mu.Unlock()

	refresh := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-bravo2/TicketA/45860",
		"198.51.100.10:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
		firstResp.Token,
		"ALPHA1",
		"BRAVO2",
		firstResp.TagToken,
	)
	if refresh.Code != http.StatusOK {
		t.Fatalf("refresh returned %d, want %d: %s", refresh.Code, http.StatusOK, refresh.Body.String())
	}

	h.Mu.RLock()
	after := h.TagLeases[matchmakingTagLeaseKey("0.9.5", "ALPHA1")].CheckedIn
	h.Mu.RUnlock()
	if !after.After(before) {
		t.Fatalf("lease CheckedIn did not refresh: before=%v after=%v", before, after)
	}
}

func TestMatchmakingCodeTagLeaseCapsLeasesPerIP(t *testing.T) {
	h := newTestLobbyHandler()

	for i := range maxMatchmakingTagLeasesPerIP {
		selfTag := fmt.Sprintf("A%03d", i)
		peerTag := fmt.Sprintf("Z%03d", i)
		rec := serveMatchmakingRequestWithTokenAndTags(
			h,
			http.MethodPut,
			fmt.Sprintf("/0.9.5/matchmaking/code.%s-%s/Ticket%d/45860", strings.ToLower(selfTag), strings.ToLower(peerTag), i),
			"198.51.100.10:32000",
			matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
			"",
			selfTag,
			peerTag,
			"",
		)
		if rec.Code != http.StatusOK {
			t.Fatalf("lease %d returned %d, want %d: %s", i, rec.Code, http.StatusOK, rec.Body.String())
		}
	}

	rec := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.a999-z999/Ticket9/45860",
		"198.51.100.10:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
		"",
		"A999",
		"Z999",
		"",
	)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("extra lease returned %d, want %d", rec.Code, http.StatusTooManyRequests)
	}
}

func TestMatchmakingCodeTagLeaseRefreshRespectsNewIPCap(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-bravo2/TicketA/45860",
		"198.51.100.10:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
		"",
		"ALPHA1",
		"BRAVO2",
		"",
	)
	if first.Code != http.StatusOK {
		t.Fatalf("source lease returned %d, want %d: %s", first.Code, http.StatusOK, first.Body.String())
	}
	firstResponse := decodeMatchmakingResponse(t, first)

	for i := range maxMatchmakingTagLeasesPerIP {
		selfTag := fmt.Sprintf("C%03d", i)
		peerTag := fmt.Sprintf("Y%03d", i)
		rec := serveMatchmakingRequestWithTokenAndTags(
			h,
			http.MethodPut,
			fmt.Sprintf("/0.9.5/matchmaking/code.%s-%s/Ticket%d/45860", strings.ToLower(selfTag), strings.ToLower(peerTag), i),
			"198.51.100.20:32000",
			matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
			"",
			selfTag,
			peerTag,
			"",
		)
		if rec.Code != http.StatusOK {
			t.Fatalf("target lease %d returned %d, want %d: %s", i, rec.Code, http.StatusOK, rec.Body.String())
		}
	}

	refresh := serveMatchmakingRequestWithTokenAndTags(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/code.alpha1-bravo2/TicketA/45860",
		"198.51.100.20:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
		firstResponse.Token,
		"ALPHA1",
		"BRAVO2",
		firstResponse.TagToken,
	)
	if refresh.Code != http.StatusTooManyRequests {
		t.Fatalf("lease transfer returned %d, want %d", refresh.Code, http.StatusTooManyRequests)
	}
	h.Mu.RLock()
	_, sourceTicketStillExists := h.Tickets[matchmakingTicketKey("0.9.5", "code.alpha1-bravo2", "TicketA")]
	h.Mu.RUnlock()
	if !sourceTicketStillExists {
		t.Fatal("rejected lease transfer deleted the source ticket")
	}
}

func TestMatchmakingExpiresEndpointFamiliesIndependently(t *testing.T) {
	h := newTestLobbyHandler()
	now := time.Unix(1000, 0)
	timeout := h.Config.Timeouts.MatchmakingTicket.Duration()
	checkIn := func(ip string, port int, token string, at time.Time) *matchmakingResponse {
		t.Helper()
		response, status := h.refreshOrCreateMatchmakingTicketLocked("TicketA", testPool("default"), ip, port,
			matchmakingMetadata{Character: "Silicon"}, token, nil, nil, nil, "", accountBinding{}, at)
		if status != http.StatusOK || response == nil || response.Status != "waiting" {
			t.Fatalf("check-in returned %d, %#v", status, response)
		}
		return response
	}
	token := checkIn("2001:db8::1", 45861, "", now).Token
	checkIn("198.51.100.10", 45860, token, now.Add(timeout/2))
	response := checkIn("198.51.100.10", 45862, token, now.Add(timeout+time.Second))
	if !reflect.DeepEqual(response.Endpoints, []Endpoint{{IP: "198.51.100.10", Port: 45862}}) {
		t.Fatalf("expected only the refreshed IPv4 route: %#v", response.Endpoints)
	}
	response = checkIn("2001:db8::1", 45863, token, now.Add(timeout+2*time.Second))
	if response.Token != token || len(response.Endpoints) != 2 || response.Endpoints[1].Port != 45863 {
		t.Fatalf("expected recovered IPv6 on the same ticket: %#v", response)
	}
}

func TestMatchmakingIgnoresExpiredEndpointWhenPairing(t *testing.T) {
	h := newTestLobbyHandler()
	now := time.Unix(1000, 0)
	timeout := h.Config.Timeouts.MatchmakingTicket.Duration()
	checkIn := func(id, ip, token string, at time.Time) *matchmakingResponse {
		t.Helper()
		response, status := h.refreshOrCreateMatchmakingTicketLocked(id, testPool("default"), ip, 45860,
			matchmakingMetadata{Character: "Silicon"}, token, nil, nil, nil, "", accountBinding{}, at)
		if status != http.StatusOK {
			t.Fatalf("%s check-in returned %d", id, status)
		}
		return response
	}
	first := checkIn("TicketA", "198.51.100.10", "", now)
	checkIn("TicketA", "2001:db8::1", first.Token, now.Add(timeout/2))
	second := checkIn("TicketB", "198.51.100.10", "", now.Add(timeout+time.Second))
	if second.Match == nil {
		t.Fatal("an expired IPv4 route blocked pairing with the live IPv6 route")
	}
	if got := second.Match.Peer.Endpoints; !reflect.DeepEqual(got, []Endpoint{{IP: "2001:db8::1", Port: 45860}}) {
		t.Fatalf("peer endpoints = %#v, want only the live IPv6 route", got)
	}
}

func TestMatchmakingRefreshRespectsMatchCapacity(t *testing.T) {
	h := newTestLobbyHandler()
	now := time.Unix(1000, 0)
	checkIn := func(id, ip, token string, at time.Time) *matchmakingResponse {
		t.Helper()
		response, status := h.refreshOrCreateMatchmakingTicketLocked(id, testPool("default"), ip, 45860,
			matchmakingMetadata{Character: "Silicon"}, token, nil, nil, nil, "", accountBinding{}, at)
		if status != http.StatusOK {
			t.Fatalf("%s check-in returned %d", id, status)
		}
		return response
	}
	checkIn("TicketA", "198.51.100.10", "", now)
	second := checkIn("TicketB", "198.51.100.10", "", now)
	for i := range maxMatchmakingMatches {
		id := fmt.Sprint(i)
		h.Matches[id] = &Match{ID: id, CreatedAt: now}
	}
	second = checkIn("TicketB", "198.51.100.20", second.Token, now)
	if second.Status != "waiting" || len(h.Matches) != maxMatchmakingMatches {
		t.Fatalf("refresh at capacity returned %s with %d matches", second.Status, len(h.Matches))
	}
	delete(h.Matches, "0")
	second = checkIn("TicketB", "198.51.100.20", second.Token, now)
	if second.Match == nil || len(h.Matches) != maxMatchmakingMatches {
		t.Fatalf("refresh with room returned %s with %d matches", second.Status, len(h.Matches))
	}
}

func TestMatchmakingPutLongPollWakesOnMatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTestLobbyHandler()

		first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
		if first.Code != http.StatusOK {
			t.Fatalf("initial PUT returned %d: %s", first.Code, first.Body.String())
		}
		tokenA := decodeMatchmakingResponse(t, first).Token

		done := make(chan *httptest.ResponseRecorder, 1)
		started := time.Now()
		go func() {
			done <- serveMatchmakingRequestWithToken(
				h,
				http.MethodPut,
				"/0.9.5/matchmaking/default/TicketA/45860?wait=2",
				"198.51.100.10:32000",
				matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
				tokenA,
			)
		}()

		const matchedAfter = 150 * time.Millisecond
		time.Sleep(matchedAfter)
		second := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketB/45861", "198.51.100.20:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}})
		if second.Code != http.StatusOK {
			t.Fatalf("second PUT returned %d: %s", second.Code, second.Body.String())
		}

		rec := <-done
		elapsed := time.Since(started)
		if elapsed != matchedAfter {
			t.Fatalf("long-poll took %v, want it to wake with the match after %v", elapsed, matchedAfter)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("long-poll PUT returned %d: %s", rec.Code, rec.Body.String())
		}
		resp := decodeMatchmakingResponse(t, rec)
		if resp.Status != "matched" || resp.Match == nil {
			t.Fatalf("long-poll response = %#v, want matched with peer data", resp)
		}
		if resp.Match.MatchedAtMs == 0 {
			t.Fatalf("MatchedAtMs was not populated in match response: %#v", resp.Match)
		}
	})
}

func TestMatchmakingInitialPutLongPollWakesOnMatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTestLobbyHandler()

		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- serveMatchmakingRequest(
				h,
				http.MethodPut,
				"/0.9.5/matchmaking/default/TicketA/45860?wait=2",
				"198.51.100.10:32000",
				matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
			)
		}()

		synctest.Wait()
		second := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketB/45861", "198.51.100.20:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}})
		if second.Code != http.StatusOK {
			t.Fatalf("second PUT returned %d: %s", second.Code, second.Body.String())
		}

		synctest.Wait()
		select {
		case rec := <-done:
			if rec.Code != http.StatusOK {
				t.Fatalf("initial long-poll PUT returned %d: %s", rec.Code, rec.Body.String())
			}
			resp := decodeMatchmakingResponse(t, rec)
			if resp.Status != "matched" || resp.Match == nil || resp.Token == "" {
				t.Fatalf("initial long-poll response = %#v, want matched response with token", resp)
			}
		default:
			t.Fatal("initial long-poll PUT did not wake with the match")
		}
	})
}

func TestMatchmakingPutLongPollBroadcastsMatchToConcurrentWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTestLobbyHandler()

		first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
		if first.Code != http.StatusOK {
			t.Fatalf("initial PUT returned %d: %s", first.Code, first.Body.String())
		}
		tokenA := decodeMatchmakingResponse(t, first).Token

		const waiterCount = 32
		done := make(chan *httptest.ResponseRecorder, waiterCount)
		for range waiterCount {
			go func() {
				done <- serveMatchmakingRequestWithToken(
					h,
					http.MethodPut,
					"/0.9.5/matchmaking/default/TicketA/45860?wait=2",
					"198.51.100.10:32000",
					matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
					tokenA,
				)
			}()
		}

		synctest.Wait()
		second := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketB/45861", "198.51.100.20:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}})
		if second.Code != http.StatusOK {
			t.Fatalf("second PUT returned %d: %s", second.Code, second.Body.String())
		}

		synctest.Wait()
		for i := range waiterCount {
			select {
			case rec := <-done:
				if rec.Code != http.StatusOK {
					t.Fatalf("waiter %d returned %d: %s", i, rec.Code, rec.Body.String())
				}
				resp := decodeMatchmakingResponse(t, rec)
				if resp.Status != "matched" || resp.Match == nil {
					t.Fatalf("waiter %d response = %#v, want matched", i, resp)
				}
			default:
				t.Fatalf("only %d/%d concurrent waiters woke with the match", i, waiterCount)
			}
		}
	})
}

func TestMatchmakingPutLongPollTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTestLobbyHandler()

		first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
		if first.Code != http.StatusOK {
			t.Fatalf("initial PUT returned %d: %s", first.Code, first.Body.String())
		}
		tokenA := decodeMatchmakingResponse(t, first).Token

		started := time.Now()
		rec := serveMatchmakingRequestWithToken(
			h,
			http.MethodPut,
			"/0.9.5/matchmaking/default/TicketA/45860?wait=1",
			"198.51.100.10:32000",
			matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
			tokenA,
		)
		elapsed := time.Since(started)
		if elapsed != time.Second {
			t.Fatalf("long-poll returned in %v, want the requested second", elapsed)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("long-poll PUT returned %d: %s", rec.Code, rec.Body.String())
		}
		resp := decodeMatchmakingResponse(t, rec)
		if resp.Status != "waiting" || resp.Match != nil {
			t.Fatalf("long-poll response = %#v, want still waiting", resp)
		}
	})
}

func TestMatchmakingPutLongPollReturnsDeletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTestLobbyHandler()
		first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
		token := decodeMatchmakingResponse(t, first).Token
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- serveMatchmakingRequestWithToken(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860?wait=2", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}, token)
		}()
		synctest.Wait()
		deleted := serveMatchmakingRequestWithToken(h, http.MethodDelete, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", nil, token)
		if deleted.Code != http.StatusOK {
			t.Fatalf("DELETE returned %d", deleted.Code)
		}
		rec := <-done
		if rec.Code != http.StatusNotFound {
			t.Fatalf("deleted long-poll returned %d, want %d", rec.Code, http.StatusNotFound)
		}
	})
}

func TestMatchmakingReflectsLocalIPsOnlyToSamePublicIP(t *testing.T) {
	h := newTestLobbyHandler()

	first := serveMatchmakingRequest(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/default/TicketA/45860",
		"203.0.113.5:32000",
		matchmakingRequest{
			Metadata: matchmakingMetadata{Character: "Carbon"},
			LocalIPs: []string{"8.8.8.8", "192.168.1.20"},
			LocalEndpoints: []Endpoint{
				{IP: "8.8.8.8", Port: 45860},
				{IP: "10.0.0.99", Port: 45860},
				{IP: "127.0.0.1", Port: 45860},
				{IP: "192.168.1.20", Port: 45860},
				{IP: "192.168.1.20", Port: 0},
			},
		},
	)
	if first.Code != http.StatusOK {
		t.Fatalf("first PUT returned %d", first.Code)
	}

	second := serveMatchmakingRequest(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/default/TicketB/45861",
		"203.0.113.5:32001",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}, LocalIPs: []string{"10.0.0.20"}},
	)
	response := decodeMatchmakingResponse(t, second)
	if response.Status != "matched" || response.Match == nil {
		t.Fatalf("response = %#v, want matched with peer data", response)
	}
	if !reflect.DeepEqual(response.Match.Peer.LocalIPs, []string{"192.168.1.20"}) {
		t.Fatalf("same-public-IP peer local_ips = %v, want sanitized LAN IP", response.Match.Peer.LocalIPs)
	}
	wantLocalEndpoints := []Endpoint{{IP: "127.0.0.1", Port: 45860}, {IP: "192.168.1.20", Port: 45860}}
	if !reflect.DeepEqual(response.Match.Peer.LocalEndpoints, wantLocalEndpoints) {
		t.Fatalf("same-public-IP peer local_endpoints = %v, want %v", response.Match.Peer.LocalEndpoints, wantLocalEndpoints)
	}

	third := serveMatchmakingRequest(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/default/TicketC/45862",
		"203.0.113.6:32002",
		matchmakingRequest{
			Metadata:       matchmakingMetadata{Character: "Carbon"},
			LocalIPs:       []string{"192.168.2.20"},
			LocalEndpoints: []Endpoint{{IP: "192.168.2.20", Port: 45862}},
		},
	)
	if third.Code != http.StatusOK {
		t.Fatalf("third PUT returned %d", third.Code)
	}

	fourth := serveMatchmakingRequest(
		h,
		http.MethodPut,
		"/0.9.5/matchmaking/default/TicketD/45863",
		"203.0.113.7:32003",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}, LocalIPs: []string{"192.168.3.20"}},
	)
	response = decodeMatchmakingResponse(t, fourth)
	if response.Status != "matched" || response.Match == nil {
		t.Fatalf("cross-public-IP response = %#v, want matched with peer data", response)
	}
	if response.Match.Peer.LocalIPs != nil {
		t.Fatalf("different-public-IP peer local_ips = %v, want nil", response.Match.Peer.LocalIPs)
	}
	if response.Match.Peer.LocalEndpoints != nil {
		t.Fatalf("different-public-IP peer local_endpoints = %v, want nil", response.Match.Peer.LocalEndpoints)
	}
}

func TestMatchmakingDoesNotMatchSameEndpoint(t *testing.T) {
	h := newTestLobbyHandler()
	_ = serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	rec := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketB/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}})

	if rec.Code != http.StatusOK {
		t.Fatalf("PUT returned %d", rec.Code)
	}

	response := decodeMatchmakingResponse(t, rec)
	if response.Status != "waiting" {
		t.Fatalf("same endpoint response = %#v, want waiting", response)
	}
	if response.Queue == nil || response.Queue.PlayersWaiting != 2 {
		t.Fatalf("same endpoint queue stats = %#v, want two waiting players", response.Queue)
	}
	if len(h.Matches) != 0 || len(h.Tickets) != 2 {
		t.Fatalf("maps = tickets:%d matches:%d, want 2/0", len(h.Tickets), len(h.Matches))
	}
}

func TestMatchmakingDeleteRemovesWaitingTicket(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	token := decodeMatchmakingResponse(t, first).Token
	rec := serveMatchmakingRequestWithToken(h, http.MethodDelete, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", nil, token)

	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE returned %d, want %d", rec.Code, http.StatusOK)
	}

	response := decodeMatchmakingResponse(t, rec)
	if response.Status != "canceled" {
		t.Fatalf("delete response = %#v, want canceled", response)
	}
	if response.Queue == nil || response.Queue.PlayersWaiting != 0 || response.Queue.QueueCancellationCount != 1 {
		t.Fatalf("canceled ticket still counted in queue: %+v", response.Queue)
	}

	h.Mu.RLock()
	defer h.Mu.RUnlock()
	if len(h.Tickets) != 0 || len(h.Matches) != 0 {
		t.Fatalf("maps not cleared after delete: tickets=%d matches=%d", len(h.Tickets), len(h.Matches))
	}
}

func TestMatchmakingDeleteMatchedTicketRetainsPeerReportState(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	firstResponse := decodeMatchmakingResponse(t, first)
	second := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketB/45861", "198.51.100.20:32001", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Silicon"}})
	secondResponse := decodeMatchmakingResponse(t, second)
	if secondResponse.Status != "matched" {
		t.Fatalf("second ticket = %#v, want matched", secondResponse)
	}

	rec := serveMatchmakingRequestWithToken(h, http.MethodDelete, "/0.9.5/matchmaking/default/TicketB/45861", "198.51.100.20:32001", nil, secondResponse.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("matched DELETE returned %d", rec.Code)
	}

	h.Mu.RLock()
	peer := h.Tickets[matchmakingTicketKey("0.9.5", "default", "TicketA")]
	matchCount := len(h.Matches)
	h.Mu.RUnlock()
	if peer == nil || matchCount != 0 {
		t.Fatalf("matched DELETE left peer/matches = %v/%d, want retained peer and no match", peer != nil, matchCount)
	}
	state := serveMatchmakingRequestWithToken(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}, firstResponse.Token)
	if state.Code != http.StatusOK || decodeMatchmakingResponse(t, state).Status != "canceled" {
		t.Fatalf("peer state after matched DELETE = %d/%s, want canceled", state.Code, state.Body.String())
	}
	report := serveMatchmakingRequestWithToken(h, http.MethodPost, "/0.9.5/matchmaking/default/TicketA/45860/report", "198.51.100.10:32000", gameReportRequest{Event: "match_runtime_error"}, firstResponse.Token)
	if report.Code != http.StatusOK {
		t.Fatalf("peer report after matched DELETE returned %d", report.Code)
	}
}

func TestMatchmakingDeleteRejectsWrongToken(t *testing.T) {
	h := newTestLobbyHandler()
	_ = serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	rec := serveMatchmakingRequestWithToken(h, http.MethodDelete, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", nil, "wrong-token")

	if rec.Code != http.StatusForbidden {
		t.Fatalf("DELETE with wrong token returned %d, want %d", rec.Code, http.StatusForbidden)
	}

	h.Mu.RLock()
	defer h.Mu.RUnlock()
	if len(h.Tickets) != 1 {
		t.Fatalf("ticket count = %d, want 1 after rejected delete", len(h.Tickets))
	}
}

func TestMatchmakingStateRejectsWrongToken(t *testing.T) {
	h := newTestLobbyHandler()
	first := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	token := decodeMatchmakingResponse(t, first).Token

	rec := serveMatchmakingRequestWithToken(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}, "wrong-token")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("GET with wrong token returned %d, want %d", rec.Code, http.StatusForbidden)
	}

	rec = serveMatchmakingRequestWithToken(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET with correct token returned %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestMatchmakingCleanupDropsStaleTickets(t *testing.T) {
	h := newTestLobbyHandler()
	_ = serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})

	h.Mu.Lock()
	for _, ticket := range h.Tickets {
		ticket.CheckedIn = time.Now().Add(-defaultMatchmakingTicketTimeout - time.Second)
	}
	h.cleanupMatchmakingLocked(time.Now())
	remainingTickets := len(h.Tickets)
	remainingMatches := len(h.Matches)
	h.Mu.Unlock()

	if remainingTickets != 0 || remainingMatches != 0 {
		t.Fatalf("cleanup left tickets=%d matches=%d, want 0/0", remainingTickets, remainingMatches)
	}
}

func TestMatchmakingRejectsInvalidValues(t *testing.T) {
	h := newTestLobbyHandler()
	rec := serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/0", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("zero-port status = %d, want %d", rec.Code, http.StatusBadRequest)
	}

	rec = serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/bad!queue/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid queue status = %d, want %d", rec.Code, http.StatusBadRequest)
	}

	rec = serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Bad;Character"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid character status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if got := h.Metrics.httpErrors.Load(); got == 0 {
		t.Fatalf("client error counter = %d, want > 0", got)
	}

	rec = serveMatchmakingRequest(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", json.RawMessage(`{"metadata":{"character":"Carbon"}} {}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON status = %d, want %d", rec.Code, http.StatusBadRequest)
	}

	rec = serveMatchmakingRequestWithToken(h, http.MethodPut, "/0.9.5/matchmaking/default/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}, strings.Repeat("a", maxBearerTokenLength+1))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized bearer status = %d, want %d", rec.Code, http.StatusBadRequest)
	}

	rec = serveMatchmakingRequestWithTokenAndTags(h, http.MethodPut, "/0.9.5/matchmaking/code/TicketA/45860", "198.51.100.10:32000", matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}, "", "ABCD", "EFGH", strings.Repeat("a", maxBearerTokenLength+1))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized tag token status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestMatchmakingCancelRejectsPutOnlyFields(t *testing.T) {
	h := newTestLobbyHandler()
	rec := serveMatchmakingRequestWithToken(
		h,
		http.MethodDelete,
		"/0.9.5/matchmaking/default/TicketA/45860",
		"198.51.100.10:32000",
		matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}},
		"owner-token",
	)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("DELETE with PUT fields status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestParseLongPollWaitBoundsBeforeDurationConversion(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"", 0}, {"invalid", 0}, {"-1", 0}, {"0", 0}, {"1", time.Second},
		{"10", maxMatchmakingLongPoll}, {"11", maxMatchmakingLongPoll},
		{"9223372037", maxMatchmakingLongPoll}, {"9223372036854775807", maxMatchmakingLongPoll},
	} {
		t.Run(tc.value, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPut, "/?wait="+tc.value, nil)
			if got := parseLongPollWait(r); got != tc.want {
				t.Fatalf("wait = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestExpiredTagLeaseCleansWaitingSearchButRetainsMatchedTicket(t *testing.T) {
	for _, matched := range []bool{false, true} {
		t.Run(fmt.Sprint(matched), func(t *testing.T) {
			h := newTestLobbyHandler()
			first := serveMatchmakingRequestWithTokenAndTags(h, http.MethodPut,
				"/0.9.5/matchmaking/code.alpha1-bravo2/TicketA/45860", "198.51.100.10:32000",
				matchmakingRequest{Metadata: matchmakingMetadata{Character: "Carbon"}}, "", "ALPHA1", "BRAVO2", "")
			if first.Code != http.StatusOK {
				t.Fatalf("registration returned %d", first.Code)
			}
			h.Mu.Lock()
			defer h.Mu.Unlock()
			key := matchmakingTicketKey("0.9.5", "code.alpha1-bravo2", "TicketA")
			ticket := h.Tickets[key]
			changed := ticket.stateChanged
			if matched {
				ticket.MatchedID = "retained-match"
			}
			lease := h.TagLeases[matchmakingTagLeaseKey("0.9.5", "ALPHA1")]
			lease.CheckedIn = time.Now().Add(-h.Config.Timeouts.MatchmakingTagLease.Duration() - time.Second)
			h.cleanupMatchmakingTagLeasesLocked(time.Now())
			if len(h.TagLeases) != 0 {
				t.Fatal("expired lease remains")
			}
			if matched {
				if h.Tickets[key] != ticket {
					t.Fatal("matched report ticket was deleted")
				}
			} else {
				if h.Tickets[key] != nil {
					t.Fatal("waiting search remains without tag ownership")
				}
				select {
				case <-changed:
				default:
					t.Fatal("waiting long polls were not notified")
				}
			}
		})
	}
}

func TestMatchmakingPollExpiresWaitingTicketWithItsTagLease(t *testing.T) {
	h := newTestLobbyHandler()
	now := time.Unix(1000, 0)
	h.Config.Timeouts.MatchmakingTagLease = ConfigDuration(time.Second)
	queue := "code.alpha1-bravo2"
	response, status := h.refreshOrCreateMatchmakingTicketLocked("TicketA", testPool(queue), "198.51.100.10", 45860,
		matchmakingMetadata{Character: "Carbon"}, "", &matchmakingTagPair{Self: "ALPHA1", Peer: "BRAVO2"}, nil, nil, "", accountBinding{}, now)
	if status != http.StatusOK {
		t.Fatalf("initial check-in returned %d", status)
	}
	key := matchmakingTicketKey("0.9.5", queue, "TicketA")
	changed := h.Tickets[key].stateChanged
	_, status = h.matchmakingStateLocked("0.9.5", queue, "TicketA", response.Token, now.Add(2*time.Second))
	if status != http.StatusNotFound || h.Tickets[key] != nil {
		t.Fatalf("poll returned %d, want 404 and removal of the expired ticket", status)
	}
	select {
	case <-changed:
	default:
		t.Fatal("other waiting polls were not notified")
	}
}

func TestMatchmakingHotPathSkipsGlobalSweepAndExpiresInline(t *testing.T) {
	h := newTestLobbyHandler()
	base := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	ticketTimeout := h.Config.Timeouts.MatchmakingTicket.Duration()

	// Seed an unrelated expired ticket in another queue.
	h.Mu.Lock()
	_, status := h.refreshOrCreateMatchmakingTicketLocked("Stale", testPool("other"), "198.51.100.1", 45860, matchmakingMetadata{Character: "Carbon"}, "", nil, nil, nil, "stale-proof", accountBinding{}, base)
	if status != http.StatusOK {
		h.Mu.Unlock()
		t.Fatalf("seed stale status = %d", status)
	}
	later := base.Add(ticketTimeout + time.Second)

	// Hot-path PUT in a different queue must not trigger a full sweep.
	active, status := h.refreshOrCreateMatchmakingTicketLocked("Fresh", testPool("default"), "198.51.100.2", 45860, matchmakingMetadata{Character: "Carbon"}, "", nil, nil, nil, "fresh-proof", accountBinding{}, later)
	if status != http.StatusOK {
		h.Mu.Unlock()
		t.Fatalf("fresh PUT status = %d", status)
	}
	if !h.lastMatchmakingSweep.IsZero() || !h.lastTagLeaseSweep.IsZero() || !h.lastGenerationSweep.IsZero() {
		h.Mu.Unlock()
		t.Fatalf("hot-path PUT triggered full sweep: mm=%v lease=%v gen=%v", h.lastMatchmakingSweep, h.lastTagLeaseSweep, h.lastGenerationSweep)
	}
	staleKey := matchmakingTicketKey("0.9.5", "other", "Stale")
	if h.Tickets[staleKey] == nil {
		h.Mu.Unlock()
		t.Fatal("unrelated stale ticket was swept synchronously on hot path")
	}

	// Touching the stale ticket directly expires it inline without a global sweep.
	if _, status := h.refreshOrCreateMatchmakingTicketLocked("Stale", testPool("other"), "198.51.100.1", 45860, matchmakingMetadata{Character: "Carbon"}, "wrong-or-old", nil, nil, nil, "", accountBinding{}, later); status != http.StatusNotFound {
		h.Mu.Unlock()
		t.Fatalf("stale ticket refresh status = %d, want %d", status, http.StatusNotFound)
	}
	if h.Tickets[staleKey] != nil {
		h.Mu.Unlock()
		t.Fatal("stale ticket was not expired inline")
	}
	if !h.lastMatchmakingSweep.IsZero() {
		h.Mu.Unlock()
		t.Fatal("inline ticket expiry triggered full sweep")
	}

	// Hot-path DELETE must not sweep all generations either.
	if _, status := h.cancelMatchmakingLocked("0.9.5", "default", "Fresh", active.Token, nil, "", later); status != http.StatusOK {
		h.Mu.Unlock()
		t.Fatalf("cancel status = %d, want %d", status, http.StatusOK)
	}
	if !h.lastGenerationSweep.IsZero() {
		h.Mu.Unlock()
		t.Fatal("hot-path cancel triggered full generation sweep")
	}
	h.Mu.Unlock()
}

func TestMatchmakingTagLeaseCountsStayAccurateAcrossExpiryAndMigration(t *testing.T) {
	h := newTestLobbyHandler()
	base := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	leaseTimeout := h.Config.Timeouts.MatchmakingTagLease.Duration()

	h.Mu.Lock()
	defer h.Mu.Unlock()

	var tokens []string
	for i := range maxMatchmakingTagLeasesPerIP {
		selfTag := fmt.Sprintf("L%03d", i)
		peerTag := fmt.Sprintf("P%03d", i)
		queue := fmt.Sprintf("code.%s-%s", strings.ToLower(selfTag), strings.ToLower(peerTag))
		resp, status := h.refreshOrCreateMatchmakingTicketLocked(
			fmt.Sprintf("T%d", i),
			testPool(queue),
			"198.51.100.10",
			45860,
			matchmakingMetadata{Character: "Carbon"},
			"",
			&matchmakingTagPair{Self: selfTag, Peer: peerTag},
			nil,
			nil,
			"",
			accountBinding{},
			base,
		)
		if status != http.StatusOK {
			t.Fatalf("lease %d status = %d", i, status)
		}
		tokens = append(tokens, resp.TagToken)
	}
	if got := h.matchmakingTagLeaseCountForIPLocked("198.51.100.10"); got != maxMatchmakingTagLeasesPerIP {
		t.Fatalf("lease count = %d, want %d", got, maxMatchmakingTagLeasesPerIP)
	}

	// Migrate lease 0 to a new IP and verify counts transfer cleanly.
	if _, status := h.reserveMatchmakingTagLocked("0.9.5", "L000", tokens[0], "0.9.5|code.l000-p000|T0", "198.51.100.20", base.Add(time.Second)); status != http.StatusOK {
		t.Fatalf("migrate status = %d", status)
	}
	if got := h.matchmakingTagLeaseCountForIPLocked("198.51.100.10"); got != maxMatchmakingTagLeasesPerIP-1 {
		t.Fatalf("old IP count after migrate = %d, want %d", got, maxMatchmakingTagLeasesPerIP-1)
	}
	if got := h.matchmakingTagLeaseCountForIPLocked("198.51.100.20"); got != 1 {
		t.Fatalf("new IP count after migrate = %d, want 1", got)
	}

	// Fill old IP back to cap, then let all its leases expire and verify capacity sweep reclaims them.
	if _, status := h.reserveMatchmakingTagLocked("0.9.5", "L999", "", "0.9.5|code.l999-p999|T999", "198.51.100.10", base.Add(time.Second)); status != http.StatusOK {
		t.Fatalf("refill status = %d", status)
	}
	afterExpiry := base.Add(leaseTimeout + 2*time.Second)
	if _, status := h.reserveMatchmakingTagLocked("0.9.5", "LNEW", "", "0.9.5|code.lnew-pnew|TNEW", "198.51.100.10", afterExpiry); status != http.StatusOK {
		t.Fatalf("post-expiry reservation status = %d, want %d", status, http.StatusOK)
	}
	if got := h.matchmakingTagLeaseCountForIPLocked("198.51.100.10"); got != 1 {
		t.Fatalf("count after capacity sweep = %d, want 1", got)
	}
	if h.lastTagLeaseSweep != afterExpiry {
		t.Fatalf("lastTagLeaseSweep = %v, want %v", h.lastTagLeaseSweep, afterExpiry)
	}
}

func TestLateCancelExpiresWaitingTicketBeforeCountingCancellation(t *testing.T) {
	for _, sweep := range []bool{false, true} {
		t.Run(fmt.Sprintf("sweep=%v", sweep), func(t *testing.T) {
			h := newTestLobbyHandler()
			now := time.Unix(1000, 0)
			pool := testPool("default")
			register := func(at time.Time) (*matchmakingResponse, int) {
				return h.refreshOrCreateMatchmakingTicketLocked("TicketA", pool, "198.51.100.10", 45860,
					matchmakingMetadata{Character: "Carbon"}, "", nil, nil, nil, "proof", accountBinding{}, at)
			}
			first, status := register(now)
			if status != http.StatusOK {
				t.Fatalf("initial registration returned %d", status)
			}
			later := now.Add(h.Config.Timeouts.MatchmakingTicket.Duration())
			if sweep {
				h.cleanupMatchmakingLocked(later)
			}
			resp, status := h.cancelMatchmakingLocked(pool.CompatibilityID, pool.Queue, "TicketA", first.Token, nil, "", later)
			if status != http.StatusNoContent || resp != nil {
				t.Fatalf("late DELETE returned %d, want 204 with no ticket details", status)
			}
			if _, status := register(later); status != http.StatusConflict {
				t.Fatalf("late registration retry returned %d, want 409", status)
			}
			if stats := h.Queues[pool]; stats.Expirations != 1 || stats.Cancellations != 0 {
				t.Fatalf("late DELETE counted as a cancellation: %+v", stats)
			}
		})
	}
}

func TestQueueWaitAverageIncludesSmallChanges(t *testing.T) {
	h := newTestLobbyHandler()
	now := time.Unix(1000, 0)
	pool := testPool("default")
	var response *matchmakingResponse
	for i, wait := range []time.Duration{0, time.Millisecond, 2 * time.Millisecond} {
		for j := range 2 {
			var status int
			response, status = h.refreshOrCreateMatchmakingTicketLocked(fmt.Sprintf("T%d%d", i, j), pool,
				"198.51.100.10", 45860+j, matchmakingMetadata{Character: "Carbon"}, "", nil, nil, nil, "", accountBinding{}, now)
			if status != http.StatusOK {
				t.Fatalf("registration = %d", status)
			}
			if j == 0 {
				now = now.Add(wait * 2)
			}
		}
	}
	if response.Queue.MatchCount != 3 || response.Queue.AverageMatchWaitMs != 1 {
		t.Fatalf("waits of 0, 1, 2 ms should average 1 ms, got %+v", response.Queue)
	}
}

func TestQueueSnapshotExpiresStaleCodeLease(t *testing.T) {
	h := newTestLobbyHandler()
	now := time.Unix(1000, 0)
	h.Config.Timeouts.MatchmakingTagLease = ConfigDuration(2 * time.Second)
	pool := testPool("code.alpha1-bravo2")
	register := func(id, self, peer string, at time.Time) *matchmakingResponse {
		t.Helper()
		// Sharing the same endpoint keeps both searches waiting.
		response, status := h.refreshOrCreateMatchmakingTicketLocked(id, pool, "198.51.100.10", 45860,
			matchmakingMetadata{Character: "Carbon"}, "", &matchmakingTagPair{Self: self, Peer: peer}, nil, nil, "", accountBinding{}, at)
		if status != http.StatusOK || response.Status != "waiting" {
			t.Fatalf("registration = %+v, %d, want waiting", response, status)
		}
		return response
	}
	register("Older", "ALPHA1", "BRAVO2", now)
	newer := register("Newer", "BRAVO2", "ALPHA1", now.Add(time.Second))
	if newer.Queue.PlayersWaiting != 2 {
		t.Fatalf("waiting players at registration = %d, want 2", newer.Queue.PlayersWaiting)
	}
	response, status := h.matchmakingStateLocked(pool.CompatibilityID, pool.Queue, "Newer", newer.Token, now.Add(2500*time.Millisecond))
	if status != http.StatusOK || response.Queue.PlayersWaiting != 1 || response.Queue.OldestWaitMs != 1500 ||
		response.Queue.QueueExpirationCount != 1 {
		t.Fatalf("queue after lease expiration = %+v, %d, want one player waiting for 1500 ms and one expiration", response.Queue, status)
	}
}

func TestMatchmakingQueueStatsLRUEvictionOrder(t *testing.T) {
	h := newTestLobbyHandler()
	base := time.Unix(10000, 0)
	h.Mu.Lock()
	defer h.Mu.Unlock()

	oldest := testPool("code.oldest-0000")
	refreshed := testPool("code.refreshed-0001")
	outOfOrder := testPool("code.early-0002")

	h.queueStatsLocked(refreshed, base)
	h.queueStatsLocked(oldest, base.Add(time.Second))
	for i := 2; i < maxMatchmakingQueues-1; i++ {
		h.queueStatsLocked(testPool(fmt.Sprintf("code.fill-%04d", i)), base.Add(time.Duration(i+2)*time.Second))
	}
	// Refresh the earliest entry and insert an out-of-order earlier entry.
	h.queueStatsLocked(refreshed, base.Add(time.Hour))
	h.queueStatsLocked(outOfOrder, base.Add(500*time.Millisecond))

	// Trigger two evictions: outOfOrder (500ms) first, then oldest (1s).
	h.queueStatsLocked(testPool("code.new-1"), base.Add(2*time.Hour))
	if h.Queues[outOfOrder] != nil || h.Queues[oldest] == nil || h.Queues[refreshed] == nil {
		t.Fatalf("first eviction picked wrong pool: outOfOrder=%v oldest=%v refreshed=%v",
			h.Queues[outOfOrder] != nil, h.Queues[oldest] != nil, h.Queues[refreshed] != nil)
	}
	h.queueStatsLocked(testPool("code.new-2"), base.Add(3*time.Hour))
	if h.Queues[oldest] != nil || h.Queues[refreshed] == nil || len(h.Queues) != maxMatchmakingQueues {
		t.Fatalf("second eviction picked wrong pool: oldest=%v refreshed=%v len=%d",
			h.Queues[oldest] != nil, h.Queues[refreshed] != nil, len(h.Queues))
	}

	// Updating either the tail or a middle entry backward in time must reorder it
	// ahead of older entries so eviction still picks the lowest lastActive.
	h2 := newTestLobbyHandler()
	h2.Mu.Lock()
	defer h2.Mu.Unlock()
	a, b, c := testPool("code.a"), testPool("code.b"), testPool("code.c")
	h2.queueStatsLocked(a, base.Add(10*time.Second))
	h2.queueStatsLocked(b, base.Add(20*time.Second))
	h2.queueStatsLocked(c, base.Add(30*time.Second))
	h2.queueStatsLocked(b, base.Add(5*time.Second)) // Strict middle moves backward before a.
	if got := h2.queueOrder.Front().Value.(*MatchmakingQueue).pool; got != b {
		t.Fatalf("middle backward update front = %v, want %v", got, b)
	}
	h2.queueStatsLocked(c, base.Add(1*time.Second)) // Tail moves backward before b.
	if got := h2.queueOrder.Front().Value.(*MatchmakingQueue).pool; got != c {
		t.Fatalf("tail backward update front = %v, want %v", got, c)
	}
	h2.queueStatsLocked(c, base.Add(15*time.Second)) // Front moves forward past a (b=5, a=10, c=15).
	if got := h2.queueOrder.Front().Value.(*MatchmakingQueue).pool; got != b {
		t.Fatalf("forward update front = %v, want %v", got, b)
	}
	if got := h2.queueOrder.Back().Value.(*MatchmakingQueue).pool; got != c {
		t.Fatalf("forward update back = %v, want %v", got, c)
	}
}
