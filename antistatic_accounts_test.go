package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestAccountMatchmakingWaitsForDurableAssignment(t *testing.T) {
	const serviceToken = "test_relay_credential_for_account_db"
	const matchID = "rm_00000000000000000000000000000001"
	firstGrant := strings.Repeat("A", 43)
	secondGrant := strings.Repeat("B", 43)
	firstProof := strings.Repeat("X", 43)
	secondProof := strings.Repeat("Y", 43)
	var recovering atomic.Bool
	var rateLimitAdmission atomic.Bool
	var mu sync.Mutex
	var registrations []accountAssignment
	var redeems = make(map[string]string)
	db := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+serviceToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		switch r.URL.Path {
		case "/v1/relay/queue-grants/redeem":
			if rateLimitAdmission.Swap(false) {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			var input struct {
				Grant           string `json:"grant"`
				TicketID        string `json:"ticket_id"`
				Queue           string `json:"queue"`
				CompatibilityID string `json:"compatibility_id"`
			}
			if err := d.Decode(&input); err != nil || input.Queue != accountMatchmakingQueue ||
				input.CompatibilityID != "antistatic-v1" || len(input.TicketID) != 64 {
				t.Error("invalid grant redemption payload")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			previous := redeems[input.Grant]
			if previous == "" {
				redeems[input.Grant] = input.TicketID
			}
			mu.Unlock()
			if previous != "" && previous != input.TicketID {
				w.WriteHeader(http.StatusConflict)
				return
			}
			id := "qg_00000000000000000000000000000001"
			if input.Grant == secondGrant {
				id = "qg_00000000000000000000000000000002"
			}
			_ = json.NewEncoder(w).Encode(accountBinding{ID: id, ExpiresAt: time.Now().Add(time.Minute)})
		case "/v1/relay/matches":
			var input accountAssignment
			if err := d.Decode(&input); err != nil || input.Queue != accountMatchmakingQueue ||
				input.CompatibilityID != "antistatic-v1" || input.Version != "0.11.0" ||
				input.Host.Character != "Carbon" || input.Client.Character != "Silicon" {
				t.Error("invalid match handoff payload")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			registrations = append(registrations, input)
			mu.Unlock()
			if !recovering.Load() {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"match_id": matchID, "expires_at": time.Now().Add(15 * time.Minute)})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(db.Close)

	h := newTestLobbyHandler()
	h.Config.Service.CompatibilityID = "antistatic-v1"
	if h.healthResponse().AccountMatchmakingQueue != "" {
		t.Fatal("disabled relay advertises the account queue")
	}
	var err error
	h.Accounts, err = newAccountAPI(db.URL, serviceToken)
	if err != nil {
		t.Fatal(err)
	}
	if h.healthResponse().AccountMatchmakingQueue != accountMatchmakingQueue {
		t.Fatal("configured relay did not advertise its account queue")
	}

	put := func(ticket, queue, proof, grant, token, ip, character string, status int) matchmakingResponse {
		t.Helper()
		payload, err := json.Marshal(map[string]any{
			"queue": queue, "registration_token": proof, "queue_grant": grant, "port": 45860,
			"client_version": "0.11.0", "compatibility_id": "antistatic-v1",
			"metadata": map[string]string{"character": character},
		})
		if err != nil {
			t.Fatal(err)
		}
		origin := "https://relay.example"
		if ticket == "Insecure" {
			origin = "http://relay.example"
		}
		req := httptest.NewRequest(http.MethodPut, origin+apiPrefix+"/matchmaking/"+ticket, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.RemoteAddr = ip
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("ticket %s status = %d, want %d: %s", ticket, w.Code, status, w.Body.String())
		}
		if status == http.StatusServiceUnavailable && w.Header().Get("Retry-After") != "2" {
			t.Fatalf("ticket %s did not receive the admission retry delay", ticket)
		}
		if status != http.StatusOK {
			return matchmakingResponse{}
		}
		return decodeMatchmakingResponse(t, w)
	}
	put("GuestWrongQueue", "default", firstProof, firstGrant, "", "198.51.100.11:1234", "Carbon", http.StatusBadRequest)
	put("Insecure", accountMatchmakingQueue, firstProof, firstGrant, "", "198.51.100.11:1234", "Carbon", http.StatusForbidden)
	put("MissingGrant", accountMatchmakingQueue, firstProof, "", "", "198.51.100.11:1234", "Carbon", http.StatusBadRequest)
	put("MissingProof", accountMatchmakingQueue, "", firstGrant, "", "198.51.100.11:1234", "Carbon", http.StatusBadRequest)
	rateLimitAdmission.Store(true)
	put("First", accountMatchmakingQueue, firstProof, firstGrant, "", "198.51.100.11:1234", "Carbon", http.StatusServiceUnavailable)
	first := put("First", accountMatchmakingQueue, firstProof, firstGrant, "", "198.51.100.11:1234", "Carbon", http.StatusOK)
	if first.Status != "waiting" {
		t.Fatalf("first account ticket = %s", first.Status)
	}
	put("Replay", accountMatchmakingQueue, secondProof, firstGrant, "", "198.51.100.12:1234", "Silicon", http.StatusConflict)
	second := put("Second", accountMatchmakingQueue, secondProof, secondGrant, "", "198.51.100.12:1234", "Silicon", http.StatusOK)
	recheck := put("First", accountMatchmakingQueue, "", "", first.Token, "198.51.100.11:1234", "Carbon", http.StatusOK)
	for _, pending := range []matchmakingResponse{second, recheck} {
		if pending.Status != "waiting" || pending.Match != nil {
			t.Fatal("relay published an unconfirmed account match")
		}
	}

	guestFirst := put("GuestFirst", "default", "", "", "", "198.51.100.21:1234", "Carbon", http.StatusOK)
	guestSecond := put("GuestSecond", "default", "", "", "", "198.51.100.22:1234", "Silicon", http.StatusOK)
	if guestFirst.Status != "waiting" || guestSecond.Match == nil || guestSecond.Match.AccountMatchID != "" {
		t.Fatal("guest matchmaking depended on the account API")
	}
	for _, match := range h.Matches {
		if match.account != nil {
			if time.Until(match.account.retryAt) < time.Second {
				t.Fatal("relay ignored Retry-After")
			}
			match.account.retryAt = time.Time{}
		}
	}
	recovering.Store(true)
	matched := put("First", accountMatchmakingQueue, "", "", first.Token, "198.51.100.11:1234", "Carbon", http.StatusOK)
	peer := put("Second", accountMatchmakingQueue, "", "", second.Token, "198.51.100.12:1234", "Silicon", http.StatusOK)
	if matched.Match == nil || peer.Match == nil || matched.Match.AccountMatchID != matchID ||
		peer.Match.AccountMatchID != matchID || matched.Match.Role != "host" || peer.Match.Role != "client" {
		t.Fatal("both players must receive the same durable match with complementary roles")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(registrations) != 2 || registrations[0] != registrations[1] {
		t.Fatal("assignment retry did not reuse the same payload")
	}
}

func TestAccountAPIOriginConfiguration(t *testing.T) {
	const token = "test_relay_credential_for_account_db"
	for _, invalid := range []string{"http://example.com", "https://name:secret@example.com", "https://example.com/v1", "https://example.com/?arg=1"} {
		if _, err := newAccountAPI(invalid, token); err == nil {
			t.Errorf("accepted invalid account API origin %q", invalid)
		}
	}
	if client, err := newAccountAPI("", ""); client != nil || err != nil {
		t.Fatal("omitting the configuration should disable account matchmaking")
	}
	if _, err := newAccountAPI("https://example.com", "invalid"); err == nil {
		t.Fatal("accepted an invalid relay token")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAccountGrantRedemptionCountsTowardLongPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTestLobbyHandler()
		h.Config.Service.CompatibilityID = "antistatic-v1"
		var err error
		h.Accounts, err = newAccountAPI("https://accounts.example", "test_relay_credential_for_account_db")
		if err != nil {
			t.Fatal(err)
		}
		var redemption time.Duration
		h.Accounts.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			time.Sleep(redemption)
			w := httptest.NewRecorder()
			err := json.NewEncoder(w).Encode(accountBinding{
				ID: "qg_00000000000000000000000000000001", ExpiresAt: time.Now().Add(time.Minute),
			})
			return w.Result(), err
		})
		for _, test := range []struct{ redemption, want time.Duration }{
			{300 * time.Millisecond, time.Second},
			{1100 * time.Millisecond, 1100 * time.Millisecond},
		} {
			redemption = test.redemption
			payload := `{"queue":"account-quickplay","port":45860,"client_version":"0.11.0",
				"compatibility_id":"antistatic-v1","metadata":{"character":"Carbon"},
				"registration_token":"XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX",
				"queue_grant":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`
			path := "https://relay.example" + apiPrefix + "/matchmaking/After" + redemption.String() + "?wait=1"
			req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = "198.51.100.11:1234"
			w := httptest.NewRecorder()
			started := time.Now()
			h.ServeHTTP(w, req)
			if elapsed := time.Since(started); elapsed != test.want {
				t.Errorf("one-second poll with a %v redemption took %v, want %v", redemption, elapsed, test.want)
			}
			if w.Code != http.StatusOK || decodeMatchmakingResponse(t, w).Status != "waiting" {
				t.Fatalf("ticket did not return waiting: %d %s", w.Code, w.Body.String())
			}
		}
	})
}

// Players see the same 503 whatever is wrong, so the log has to tell a wrong
// relay token from an outage without repeating itself for every search.
func TestAccountServiceFailuresAreExplained(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api, err := newAccountAPI("https://accounts.example", "test_relay_credential_for_account_db")
		if err != nil {
			t.Fatal(err)
		}
		reply := func(status int, body string) roundTripFunc {
			return func(*http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				w.WriteHeader(status)
				w.WriteString(body)
				return w.Result(), nil
			}
		}
		fail := func(err error) roundTripFunc {
			return func(*http.Request) (*http.Response, error) { return nil, err }
		}
		const id = `"binding_id":"qg_00000000000000000000000000000001"`
		logs := captureLog(t)
		for _, test := range []struct {
			name      string
			transport roundTripFunc
			want      int
			logged    string
		}{
			{"usable reply", reply(http.StatusOK, `{`+id+`,"expires_at":"2100-01-01T00:00:00Z"}`), http.StatusOK, ""},
			{"refused grant", reply(http.StatusConflict, ""), http.StatusConflict, ""},
			{"client left", fail(context.Canceled), http.StatusServiceUnavailable, ""},
			{"wrong relay token", reply(http.StatusUnauthorized, ""), http.StatusUnauthorized, "unexpected status 401"},
			{"no connection", fail(errors.New("connection refused")), http.StatusServiceUnavailable, "connection refused"},
			{"not JSON", reply(http.StatusOK, "<html>"), http.StatusServiceUnavailable, "unreadable reply"},
			{"slow account clock", reply(http.StatusOK, `{`+id+`,"expires_at":"1999-01-01T00:00:00Z"}`), http.StatusServiceUnavailable, "expired"},
		} {
			time.Sleep(accountFailureLogInterval)
			logs.records = nil
			api.client.Transport = test.transport
			for range 3 {
				if status, _ := api.post(t.Context(), api.redeemInflight, "/redeem", nil, &accountBinding{}); status != test.want {
					t.Errorf("%s returned %d, want %d", test.name, status, test.want)
				}
			}
			if test.logged == "" && len(logs.records) == 0 {
				continue
			}
			if len(logs.records) != 1 || logs.records[0].Level != "ERROR" || test.logged == "" || !strings.Contains(logs.records[0].Error, test.logged) {
				t.Errorf("%s logged %+v, want one error with %q", test.name, logs.records, test.logged)
			}
		}

		// The next message accounts for the ones that were left out.
		time.Sleep(accountFailureLogInterval)
		logs.records = nil
		api.post(t.Context(), api.redeemInflight, "/redeem", nil, &accountBinding{})
		if len(logs.records) != 1 || logs.records[0].Failures != 3 {
			t.Errorf("after two unlogged failures, the next logged %+v, want 3 failures", logs.records)
		}
	})
}

func TestAccountPrepareSkipsRedeemWhenCanceledAndSeparatesInflight(t *testing.T) {
	var redeemCalls atomic.Int32
	var matchCalls atomic.Int32
	db := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/relay/queue-grants/redeem":
			redeemCalls.Add(1)
			_ = json.NewEncoder(w).Encode(accountBinding{ID: "qg_00000000000000000000000000000001", ExpiresAt: time.Now().Add(time.Minute)})
		case "/v1/relay/matches":
			matchCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"match_id": "rm_00000000000000000000000000000001", "expires_at": time.Now().Add(time.Minute)})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(db.Close)

	h := newTestLobbyHandler()
	h.Config.Service.CompatibilityID = "antistatic-v1"
	api, err := newAccountAPI(db.URL, "test_relay_credential_for_account_db")
	if err != nil {
		t.Fatal(err)
	}
	h.Accounts = api

	proof := strings.Repeat("Z", 43)
	grant := strings.Repeat("G", 43)
	h.Mu.Lock()
	h.cancelMatchmakingLocked("antistatic-v1", accountMatchmakingQueue, "Canceled", "", nil, proof, time.Now())
	h.Mu.Unlock()

	_, status, _ := h.prepareAccountTicket(t.Context(), "Canceled", "", matchmakingRequest{
		Queue:             accountMatchmakingQueue,
		CompatibilityID:   "antistatic-v1",
		RegistrationToken: proof,
		QueueGrant:        grant,
	})
	if status != http.StatusConflict || redeemCalls.Load() != 0 {
		t.Fatalf("canceled ticket status=%d redeemCalls=%d, want 409 and 0", status, redeemCalls.Load())
	}

	now := time.Now()
	_, status = h.refreshOrCreateMatchmakingTicketLocked("Expired",
		matchmakingPool{CompatibilityID: "antistatic-v1", Queue: accountMatchmakingQueue}, "198.51.100.10", 45860,
		matchmakingMetadata{Character: "Carbon"}, "", nil, nil, nil, proof,
		accountBinding{ID: "qg_00000000000000000000000000000002", ExpiresAt: now.Add(time.Minute)},
		now.Add(-h.Config.Timeouts.MatchmakingTicket.Duration()-time.Second))
	if status != http.StatusOK {
		t.Fatalf("expired-ticket setup returned %d", status)
	}
	_, status, _ = h.prepareAccountTicket(t.Context(), "Expired", "", matchmakingRequest{
		Queue:             accountMatchmakingQueue,
		CompatibilityID:   "antistatic-v1",
		RegistrationToken: proof,
		QueueGrant:        grant,
	})
	if status != http.StatusConflict || redeemCalls.Load() != 0 {
		t.Fatalf("expired ticket status=%d redeemCalls=%d, want 409 and 0", status, redeemCalls.Load())
	}

	for range cap(api.redeemInflight) {
		api.redeemInflight <- struct{}{}
	}
	defer func() {
		for range cap(api.redeemInflight) {
			<-api.redeemInflight
		}
	}()
	if _, status, _ := h.prepareAccountTicket(t.Context(), "Blocked", "", matchmakingRequest{
		Queue:             accountMatchmakingQueue,
		CompatibilityID:   "antistatic-v1",
		RegistrationToken: proof,
		QueueGrant:        grant,
	}); status != http.StatusServiceUnavailable {
		t.Fatalf("saturated redeem semaphore status=%d, want 503", status)
	}
	var out accountConfirmation
	if code, _ := api.post(t.Context(), api.matchInflight, "/v1/relay/matches", map[string]string{}, &out); code != http.StatusOK || matchCalls.Load() != 1 {
		t.Fatalf("saturated redeem semaphore blocked match confirmation: code=%d calls=%d", code, matchCalls.Load())
	}
}

func TestAccountMatchHonorsBothDeadlines(t *testing.T) {
	for _, test := range []struct {
		name       string
		introTTL   time.Duration
		assignment time.Duration
		replyDelay time.Duration
	}{
		{name: "assignment expires first", introTTL: time.Minute, assignment: time.Second},
		{name: "introduction expires during registration", introTTL: time.Second, assignment: time.Minute, replyDelay: 2 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				h := newTestLobbyHandler()
				h.Config.Timeouts.MatchmakingMatch = ConfigDuration(test.introTTL)
				accounts, err := newAccountAPI("https://accounts.example", "test_relay_credential_for_account_db")
				if err != nil {
					t.Fatal(err)
				}
				h.Accounts = accounts
				h.Accounts.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
					time.Sleep(test.replyDelay)
					w := httptest.NewRecorder()
					err := json.NewEncoder(w).Encode(accountConfirmation{
						MatchID: "rm_00000000000000000000000000000001", ExpiresAt: now.Add(test.assignment),
					})
					return w.Result(), err
				})

				pool := testPool(accountMatchmakingQueue)
				register := func(id, ip, bindingID string) *matchmakingResponse {
					t.Helper()
					response, status := h.refreshOrCreateMatchmakingTicketLocked(id, pool, ip, 45860,
						matchmakingMetadata{Character: "Carbon"}, "", nil, nil, nil, "",
						accountBinding{ID: bindingID, ExpiresAt: now.Add(time.Minute)}, now)
					if status != http.StatusOK || response == nil || response.Status != "waiting" {
						t.Fatalf("initial ticket = %+v, %d, want waiting", response, status)
					}
					return response
				}
				first := register("First", "198.51.100.10", "qg_00000000000000000000000000000001")
				register("Second", "198.51.100.11", "qg_00000000000000000000000000000002")
				h.confirmAccountMatch(t.Context(), pool.CompatibilityID, "First", first.Token)
				if test.replyDelay == 0 {
					response, status, _ := h.matchmakingState(pool.CompatibilityID, pool.Queue, "First", first.Token)
					if status != http.StatusOK || response == nil || response.Match == nil || response.Match.AccountMatchID == "" {
						t.Fatalf("confirmed ticket = %+v, %d, want a match", response, status)
					}
					time.Sleep(test.assignment)
				}
				response, status, _ := h.matchmakingState(pool.CompatibilityID, pool.Queue, "First", first.Token)
				if status != http.StatusOK || response == nil || response.Status != "canceled" || response.Match != nil || len(response.Endpoints) != 0 {
					t.Fatalf("expired ticket = %+v, %d, want canceled and scrubbed", response, status)
				}
				wantPublished := int64(1)
				if test.replyDelay > 0 {
					wantPublished = 0
				}
				if published := h.Metrics.successfulMatches.Load(); published != wantPublished {
					t.Fatalf("published %d matches, want %d", published, wantPublished)
				}
			})
		})
	}
}

func TestAccountAPIReusesKeepAliveConnections(t *testing.T) {
	var newConns atomic.Int32
	db := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			// Trailing whitespace mirrors json.Encoder output, which stops
			// json.Decoder before EOF unless the body is drained.
			_, _ = w.Write([]byte(`{"binding_id":"qg_00000000000000000000000000000001","expires_at":"2100-01-01T00:00:00Z"}` + "\n"))
		case "/conflict":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"already_used"}` + "\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	db.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	db.Start()
	t.Cleanup(db.Close)

	api, err := newAccountAPI(db.URL, "test_relay_credential_for_account_db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)

	for range 4 {
		var binding accountBinding
		if status, _ := api.post(t.Context(), api.redeemInflight, "/ok", map[string]string{"x": "1"}, &binding); status != http.StatusOK {
			t.Fatalf("/ok status = %d, want 200", status)
		}
		if status, _ := api.post(t.Context(), api.redeemInflight, "/conflict", map[string]string{"x": "1"}, &binding); status != http.StatusConflict {
			t.Fatalf("/conflict status = %d, want 409", status)
		}
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("opened %d TCP connections across 8 serial account calls, want 1 reused keep-alive connection", got)
	}
}
