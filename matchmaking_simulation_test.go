package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

var (
	simulationSeeds     = flag.Int("simulation-seeds", 5, "histories for TestMatchmakingSimulation to try")
	simulationFirstSeed = flag.Int("simulation-first-seed", 0, "seed of the first history, to share a long search between processes")
)

// TestMatchmakingSimulation has a few clients send random requests while they
// share tickets, codes, and secrets, so that retries, takeovers, cancellations,
// polls, and expiry meet in orders no scripted test covers. After every step
// the server's state must be consistent, and every response must match the
// published contract.
func TestMatchmakingSimulation(t *testing.T) {
	type operation struct{ Responses map[string]any }
	var contract struct {
		Paths map[string]struct{ Put, Delete, Post operation }
	}
	readProtocolFixture(t, "../openapi.json", &contract)
	ticket := contract.Paths[apiPrefix+"/matchmaking/{ticket}"]
	documented := map[string]map[string]any{
		http.MethodPut:    ticket.Put.Responses,
		http.MethodDelete: ticket.Delete.Responses,
		http.MethodPost:   contract.Paths[apiPrefix+"/matchmaking/{ticket}/outcome"].Post.Responses,
	}
	seen := make(map[string]int)
	for i := range *simulationSeeds {
		seed := *simulationFirstSeed + i
		synctest.Test(t, func(t *testing.T) {
			s := &matchmakingSimulation{
				t: t, random: rand.New(rand.NewPCG(uint64(seed), 0)), documented: documented,
				seen: seen, server: newLobbyHandler(DefaultConfig()), tokens: make(map[string][]string),
			}
			s.run()
		})
		if t.Failed() {
			t.Fatalf("failed with seed %d", seed)
		}
	}
	// A change that stops the requests from getting anywhere must not pass.
	for _, outcome := range []string{"waiting", "matched", "canceled", "newer version", "PUT 403", "PUT 404", "PUT 409", "PUT 503", "DELETE 204", "DELETE 403", "POST 200", "POST 409"} {
		if *simulationSeeds >= 5 && seen[outcome] == 0 {
			t.Errorf("no request ended in %q; saw %v", outcome, seen)
		}
	}
	t.Logf("outcomes: %v", seen)
}

type matchmakingSimulation struct {
	t          *testing.T
	random     *rand.Rand // Used only between requests, so a seed replays the same choices.
	server     *lobbyHandler
	documented map[string]map[string]any

	mu     sync.Mutex // Parked polls finish concurrently.
	seen   map[string]int
	tokens map[string][]string
	log    []string
}

func (s *matchmakingSimulation) run() {
	s.server.Config.Timeouts.MatchmakingTagLease = ConfigDuration(s.duration(5*time.Second, 90*time.Second))
	accounts, err := newAccountAPI("https://accounts.example", strings.Repeat("t", 40))
	if err != nil {
		s.t.Fatal(err)
	}
	accounts.client.Transport = s.accountService()
	s.server.Accounts = accounts

	var requests sync.WaitGroup
	defer requests.Wait()
	for range 400 {
		send := s.nextRequest()
		if s.random.IntN(3) == 0 {
			requests.Go(send)
		} else {
			send()
		}
		synctest.Wait()
		s.check("a request")
		switch s.random.IntN(24) {
		case 0, 1:
			time.Sleep(s.duration(time.Second, 12*time.Second))
			s.check("a short wait")
		case 2, 3:
			time.Sleep(s.duration(25*time.Second, 40*time.Second)) // Around the ticket timeout.
			s.check("a ticket timeout")
		case 4:
			time.Sleep(s.duration(time.Minute, time.Hour))
			s.check("a long wait")
		case 5, 6:
			s.server.maintainAt(time.Now())
			s.check("maintenance")
		}
		if s.t.Failed() {
			return
		}
	}
}

func (s *matchmakingSimulation) duration(low, high time.Duration) time.Duration {
	return low + time.Duration(s.random.Int64N(int64(high-low)))
}

func (s *matchmakingSimulation) pick(options ...string) string {
	return options[s.random.IntN(len(options))]
}

// accountService answers slowly, fails often, and binds each queue grant to the
// first ticket that redeems it.
func (s *matchmakingSimulation) accountService() http.RoundTripper {
	var mu sync.Mutex
	random := rand.New(rand.NewPCG(s.random.Uint64(), 0))
	redeemed := make(map[string]string)
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var redemption struct {
			Grant    string `json:"grant"`
			TicketID string `json:"ticket_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&redemption); err != nil {
			return nil, err
		}
		mu.Lock()
		delay, outcome, id := time.Duration(random.IntN(2500))*time.Millisecond, random.IntN(8), random.Uint64()
		mu.Unlock()
		time.Sleep(delay)
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		w := httptest.NewRecorder()
		redeeming := strings.HasSuffix(r.URL.Path, "/redeem")
		if redeeming && redeemed[redemption.Grant] == "" {
			redeemed[redemption.Grant] = redemption.TicketID
		}
		switch {
		case outcome == 0:
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusServiceUnavailable)
		case outcome == 1:
			w.WriteHeader(http.StatusTooManyRequests)
		case outcome == 2 || redeeming && redeemed[redemption.Grant] != redemption.TicketID:
			w.WriteHeader(http.StatusConflict)
		case redeeming:
			_ = json.NewEncoder(w).Encode(accountBinding{
				ID: fmt.Sprintf("qg_%032x", id), ExpiresAt: time.Now().Add(time.Minute),
			})
		default:
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"match_id": fmt.Sprintf("rm_%032x", id), "expires_at": time.Now().Add(15 * time.Minute),
			})
		}
		return w.Result(), nil
	})
}

// nextRequest chooses a request from few enough values that clients keep
// colliding, and returns a function that sends it.
func (s *matchmakingSimulation) nextRequest() func() {
	method := s.pick(http.MethodPut, http.MethodPut, http.MethodPut, http.MethodPut, http.MethodDelete, http.MethodPost)
	queue := s.pick("default", "default", matchCodeQueue, matchCodeQueue, accountMatchmakingQueue)
	ticket := s.pick("Ticket1", "Ticket2", "Ticket3", "Ticket4", "Ticket"+strconv.Itoa(s.random.IntN(1000)))
	target := "https://relay.example" + apiPrefix + "/matchmaking/" + ticket
	identity := clientIdentity{s.pick("1.0.0", "1.0.0", "1.0.0", "1.1.0"), s.server.Config.Service.CompatibilityID}

	var claim *matchmakingTagPair
	if queue == matchCodeQueue {
		claim = &matchmakingTagPair{Self: s.pick("ALPHA1", "BRAVO2", "CHARL3"), Peer: s.pick("ALPHA1", "BRAVO2", "CHARL3")}
		claim.SelfToken = s.pick("", "stolen", "secret "+claim.Self, "secret "+claim.Self, "secret "+claim.Self)
	}
	proof := ""
	if queue == accountMatchmakingQueue || s.random.IntN(3) > 0 {
		proof = strings.Repeat(s.pick("A", "B", "C"), 43)
	}
	var body any
	switch method {
	case http.MethodPut:
		request := matchmakingRequest{
			clientIdentity: identity, Queue: queue, Port: 1000 + s.random.IntN(3), MatchCode: claim, RegistrationToken: proof,
			Metadata: matchmakingMetadata{Character: s.pick("Carbon", "Carbon", "Carbon", "Silicon")},
			LocalIPs: []string{"192.168.1.2"}, LocalEndpoints: []Endpoint{{IP: "192.168.1.2", Port: 1000}},
		}
		if queue == accountMatchmakingQueue {
			request.QueueGrant = strings.Repeat(s.pick("G", "H", "I", "J", "K", "L"), 43)
		}
		if s.random.IntN(3) == 0 {
			target += "?wait=" + strconv.Itoa(1+s.random.IntN(10))
		}
		body = request
	case http.MethodDelete:
		body = matchmakingCancelRequest{clientIdentity: identity, Queue: queue, MatchCode: claim, RegistrationToken: proof}
	case http.MethodPost:
		target += "/outcome"
		body = gameReportRequest{
			clientIdentity: identity, Queue: queue, MatchCode: claim,
			Event: s.pick("match_connected", "match_connect_failed", "match_sim_desync"),
		}
	}
	data, err := json.Marshal(body)
	if err != nil {
		s.t.Fatal(err)
	}
	r := httptest.NewRequest(method, target, bytes.NewReader(data))
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = s.pick("198.51.100.1:9", "198.51.100.2:9", "198.51.100.3:9", "[2001:db8::1]:9", "[2001:db8:0:100::1]:9")
	s.mu.Lock()
	defer s.mu.Unlock()
	if tokens := s.tokens[queue+ticket]; len(tokens) > 0 && s.random.IntN(3) > 0 {
		r.Header.Set("Authorization", "Bearer "+tokens[max(0, len(tokens)-1-s.random.IntN(2))])
	} else if s.random.IntN(12) == 0 {
		r.Header.Set("Authorization", "Bearer guess")
	}
	return func() {
		w := httptest.NewRecorder()
		s.server.ServeHTTP(w, r)
		s.record(r, data, w, queue+ticket)
	}
}

func (s *matchmakingSimulation) record(r *http.Request, body []byte, w *httptest.ResponseRecorder, tokenKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	status := strconv.Itoa(w.Code)
	s.seen[r.Method+" "+status]++
	s.log = append(s.log, fmt.Sprintf("%s %s %s %q -> %s %.120s",
		r.Method, r.URL.RequestURI(), body, r.Header.Get("Authorization"), status, w.Body))
	if _, ok := s.documented[r.Method][status]; !ok {
		s.t.Errorf("undocumented response: %s", s.log[len(s.log)-1])
	}
	if w.Code == http.StatusOK && r.Header.Get("Authorization") == "Bearer guess" {
		s.t.Errorf("a guessed token was accepted: %s", s.log[len(s.log)-1])
	}
	if w.Code == http.StatusNotFound {
		delete(s.tokens, tokenKey) // The client starts over.
	}
	if w.Code != http.StatusOK || r.Method == http.MethodPost {
		return
	}
	var response matchmakingResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || !validContractMatchmakingResponse(response) {
		s.t.Errorf("response does not match the contract: %v, %s", err, w.Body)
	}
	s.seen[response.Status]++
	if response.Queue != nil && response.Queue.NewerVersionPlayersWaiting > 0 {
		s.seen["newer version"]++
	}
	s.tokens[tokenKey] = append(s.tokens[tokenKey], response.Token)
}

func (s *matchmakingSimulation) check(after string) {
	s.server.Mu.Lock()
	defer s.server.Mu.Unlock()
	if err := matchmakingInconsistencyLocked(s.server); err != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.t.Errorf("after %s: %v\nlast requests:\n%s", after, err, strings.Join(s.log[max(0, len(s.log)-12):], "\n"))
	}
}

// matchmakingInconsistencyLocked describes the first disagreement it finds
// between the tickets and everything derived from them.
func matchmakingInconsistencyLocked(h *lobbyHandler) error {
	searching, retired := 0, 0
	searches := make(map[string]string)
	generations := make(map[[32]byte]bool)
	for key, ticket := range h.Tickets {
		match := h.Matches[ticket.MatchedID]
		switch {
		case key != matchmakingTicketKey(ticket.Version, ticket.Queue, ticket.ID):
			return fmt.Errorf("ticket stored under the wrong key %s", key)
		case ticket.MatchedID == "":
			searching++
			if h.Waiting[ticket.pool()][ticket.ID] != ticket || ticket.changeNotified || len(ticket.Endpoints) == 0 {
				return fmt.Errorf("searching ticket %s cannot be matched", key)
			}
			if ticket.SelfTag != "" {
				if !h.TagLeases[matchmakingTagLeaseKey(ticket.Version, ticket.SelfTag)].owns(ticket) || searches[ticket.SelfTag] != "" {
					return fmt.Errorf("ticket %s searches with a tag it does not hold", key)
				}
				searches[ticket.SelfTag] = key
			}
		case match != nil:
			if _, _, ok := match.participant(ticket.ID); !ok || len(ticket.Endpoints) == 0 {
				return fmt.Errorf("matched ticket %s cannot introduce its peer", key)
			}
		default:
			retired++
			if len(ticket.Endpoints)+len(ticket.LocalIPs)+len(ticket.LocalEndpoints) > 0 || ticket.Metadata.Character != "" ||
				ticket.SelfTag != "" || ticket.TagToken != "" || ticket.account.ID != "" {
				return fmt.Errorf("retired ticket %s still holds player data", key)
			}
			if !ticket.changeNotified || ticket.reportEntry == nil {
				return fmt.Errorf("retired ticket %s left its poll parked or cannot be evicted", key)
			}
		}
		if generation := h.Generations[ticket.generationKey]; ticket.generationKey != ([32]byte{}) {
			if generation == nil || generation.Canceled {
				return fmt.Errorf("ticket %s outlived its generation", key)
			}
			generations[ticket.generationKey] = true
		}
	}
	for key, generation := range h.Generations {
		if !generation.Canceled && !generations[key] {
			return fmt.Errorf("generation %x has no ticket and was not canceled", key[:4])
		}
	}
	if retired != h.reportTickets.Len() {
		return fmt.Errorf("%d retired tickets, but %d listed", retired, h.reportTickets.Len())
	}
	for pool, waiting := range h.Waiting {
		if searching -= len(waiting); len(waiting) == 0 {
			return fmt.Errorf("pool %v is empty but still listed", pool)
		}
	}
	builds := 0
	for search, pools := range h.waitingBuilds {
		if builds += len(pools); len(pools) == 0 {
			return fmt.Errorf("queue %v has no versions but is still listed", search)
		}
		for pool := range pools {
			if pool.search() != search || h.Waiting[pool] == nil {
				return fmt.Errorf("queue %v lists pool %v, which is not waiting in it", search, pool)
			}
		}
	}
	if builds != len(h.Waiting) {
		return fmt.Errorf("%d waiting pools, but %d listed by queue", len(h.Waiting), builds)
	}
	if searching != 0 {
		return fmt.Errorf("waiting pools and searching tickets differ by %d", searching)
	}
	for id, match := range h.Matches {
		if match.Players[0].Role != "host" || match.Players[1].Role != "client" {
			return fmt.Errorf("match %s has roles %v", id, match.Players)
		}
		for _, player := range match.Players {
			if ticket := h.Tickets[matchmakingTicketKey(match.Version, match.Queue, player.TicketID)]; ticket == nil || ticket.MatchedID != id {
				return fmt.Errorf("match %s lost its ticket %s", id, player.TicketID)
			}
		}
	}
	leases := make(map[string]int)
	for _, lease := range h.TagLeases {
		leases[rateLimitKey(lease.OwnerIP)]++
	}
	if !maps.Equal(leases, h.tagLeaseCounts) {
		return fmt.Errorf("leases per address = %v, but %v counted", leases, h.tagLeaseCounts)
	}
	return nil
}
