package main

import (
	"container/list"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const maxMatchmakingTickets = 20000

// Preserve room for active searches while bounding tickets kept for reports.
// When full, new registrations evict the oldest report-only ticket.
const maxStoredMatchmakingTickets = 2 * maxMatchmakingTickets
const maxMatchmakingGenerations = 2 * maxStoredMatchmakingTickets
const maxMatchmakingMatches = 10000
const maxMatchmakingQueues = 10000
const maxMatchmakingTagLeases = maxMatchmakingTickets
const maxMatchmakingTagLeasesPerIP = 8
const maxMatchmakingMatchIDLength = 256
const matchCodeQueue = "code"
const matchCodeQueuePrefix = matchCodeQueue + "."
const matchmakingCapacitySweepInterval = time.Second

// Long-poll bound for PUT requests that opt in via the ?wait= query
// parameter. Clients use this to learn of a match without burning the
// full client-side polling interval.
const maxMatchmakingLongPoll = 10 * time.Second

type MatchmakingTicket struct {
	ID                    string              `json:"id"`
	Version               string              `json:"version"`
	ClientVersion         string              `json:"client_version"`
	PeerVersion           string              `json:"peer_version,omitempty"`
	Queue                 string              `json:"queue"`
	Endpoints             []Endpoint          `json:"endpoints"`
	Token                 string              `json:"-"`
	TagToken              string              `json:"-"`
	SelfTag               string              `json:"-"`
	PeerTag               string              `json:"-"`
	Metadata              matchmakingMetadata `json:"metadata"`
	LocalIPs              []string            `json:"local_ips,omitempty"`
	LocalEndpoints        []Endpoint          `json:"local_endpoints,omitempty"`
	CreatedAt             time.Time           `json:"created_at"`
	CheckedIn             time.Time           `json:"checked_in"`
	MatchedID             string              `json:"matched_id"`
	stateChanged          chan struct{}
	changeNotified        bool
	reportedEvents        uint8
	reportIDs             [len(gameReportEvents)]string
	codeOwnership         [sha256.Size]byte
	registrationOwnership [sha256.Size]byte
	generationKey         [sha256.Size]byte
	endpointCheckIns      endpointCheckIns
	account               accountBinding
	accountMatchPublished bool
	reportEntry           *list.Element
}

// Admission reserves a slot so cancellation never needs to evict another
// generation's replay protection. Code records follow the lease incarnation;
// ordinary records expire a report-retention window after retirement.
type matchmakingGeneration struct {
	Canceled  bool
	LeaseKey  string
	Lease     *MatchmakingTagLease
	ExpiresAt time.Time
}

type MatchmakingTagLease struct {
	Version   string
	Tag       string
	Token     string
	TicketKey string
	OwnerIP   string
	CheckedIn time.Time
}

func (l *MatchmakingTagLease) owns(ticket *MatchmakingTicket) bool {
	return l != nil && ticket != nil && l.Version == ticket.Version &&
		l.Tag == ticket.SelfTag && tokensEqual(l.Token, ticket.TagToken) &&
		l.TicketKey == matchmakingTicketKey(ticket.Version, ticket.Queue, ticket.ID)
}

type matchmakingTagPair struct {
	Self      string `json:"self_tag"`
	Peer      string `json:"peer_tag"`
	SelfToken string `json:"self_tag_token,omitempty"`
}

// sharesEndpoint reports whether the two tickets advertise overlapping
// (IP, Port) pairs on any family. Used by the matchmaker to avoid pairing
// a ticket with itself when a client is connected via more than one path.
func (t *MatchmakingTicket) sharesEndpoint(other *MatchmakingTicket) bool {
	for _, a := range t.Endpoints {
		for _, b := range other.Endpoints {
			if a.Port == b.Port && a.IP == b.IP {
				return true
			}
		}
	}
	return false
}

func (t *MatchmakingTicket) tagMatches(other *MatchmakingTicket) bool {
	if t.SelfTag == "" && t.PeerTag == "" && other.SelfTag == "" && other.PeerTag == "" {
		return true
	}
	return t.SelfTag != "" && t.PeerTag != "" && t.SelfTag == other.PeerTag && t.PeerTag == other.SelfTag
}

// notifyStateChangedLocked broadcasts a terminal state transition to every
// long-poll request waiting on this ticket. The handler lock must be held.
func (t *MatchmakingTicket) notifyStateChangedLocked() {
	if t.changeNotified {
		return
	}
	t.changeNotified = true
	if t.stateChanged != nil {
		close(t.stateChanged)
	}
}

// scrubForReportRetention drops player and endpoint metadata after the
// short-lived peer-introduction window while retaining the routing/lifecycle
// fields, bearer token, and deduplication state needed by the anonymous
// game-report endpoint. A digest also permits proof-only cancellation/recovery
// while the current code lease still points to this ticket.
func (t *MatchmakingTicket) scrubForReportRetention() {
	t.Endpoints = nil
	t.Metadata = matchmakingMetadata{}
	t.LocalIPs = nil
	t.LocalEndpoints = nil
	t.TagToken = ""
	t.SelfTag = ""
	t.PeerTag = ""
	t.stateChanged = nil
	t.account = accountBinding{}
}

type MatchParticipant struct {
	TicketID       string
	Endpoints      []Endpoint
	Metadata       matchmakingMetadata
	LocalIPs       []string
	LocalEndpoints []Endpoint
	Role           string
}

type Match struct {
	ID        string
	Version   string
	Queue     string
	CreatedAt time.Time
	Players   [2]MatchParticipant
	account   *accountPairing
}

type MatchmakingQueue struct {
	pool                  matchmakingPool
	orderEntry            *list.Element
	lastActive            time.Time
	Attempts              int64
	Matches               int64
	MatchWaitTotalMs      int64
	SuccessfulConnections int64
	FailedConnections     int64
	Cancellations         int64
	Expirations           int64
}

type matchmakingPeer struct {
	Endpoints      []Endpoint          `json:"endpoints"`
	Metadata       matchmakingMetadata `json:"metadata"`
	LocalIPs       []string            `json:"local_ips,omitempty"`
	LocalEndpoints []Endpoint          `json:"local_endpoints,omitempty"`
}

type matchmakingMatchResponse struct {
	ID   string          `json:"id"`
	Role string          `json:"role"`
	Peer matchmakingPeer `json:"peer"`
	Self matchmakingPeer `json:"self"`
	// MatchedAtMs is the server-clock Unix-millisecond timestamp at which
	// the match was registered. Both peers receive the same value so they
	// can anchor their first hole-punch probe to a shared instant rather
	// than to whenever their own poll happened to learn of the match.
	MatchedAtMs    int64  `json:"matched_at_ms,omitempty"`
	AccountMatchID string `json:"account_match_id,omitempty"`
}

type matchmakingQueueResponse struct {
	PlayersWaiting         int   `json:"players_waiting"`
	OwnWaitMs              int64 `json:"own_wait_ms,omitempty"`
	OldestWaitMs           int64 `json:"oldest_wait_ms,omitempty"`
	QueueAttemptCount      int64 `json:"queue_attempt_count,omitempty"`
	MatchCount             int64 `json:"match_count,omitempty"`
	AverageMatchWaitMs     int64 `json:"average_match_wait_ms,omitempty"`
	MatchSuccessCount      int64 `json:"match_connection_success_count,omitempty"`
	MatchFailureCount      int64 `json:"match_connection_failure_count,omitempty"`
	QueueCancellationCount int64 `json:"queue_cancellation_count,omitempty"`
	QueueExpirationCount   int64 `json:"queue_expiration_count,omitempty"`
	// Players this one could meet if their game versions matched, and how many
	// of those are on a later release. Clients choose the version they send, so
	// it is only counted here and never repeated to another player.
	OtherVersionPlayersWaiting int `json:"other_version_players_waiting,omitempty"`
	NewerVersionPlayersWaiting int `json:"newer_version_players_waiting,omitempty"`
}

type matchmakingResponse struct {
	Status    string                    `json:"status"`
	Ticket    string                    `json:"ticket"`
	Endpoints []Endpoint                `json:"endpoints"`
	Token     string                    `json:"token"`
	TagToken  string                    `json:"tag_token,omitempty"`
	Match     *matchmakingMatchResponse `json:"match,omitempty"`
	Queue     *matchmakingQueueResponse `json:"queue,omitempty"`
	Events    []recurringQueueEvent     `json:"events,omitempty"`
}

type matchmakingRequest struct {
	clientIdentity
	PeerVersion       string              `json:"peer_version,omitempty"`
	Queue             string              `json:"queue"`
	Port              int                 `json:"port"`
	Metadata          matchmakingMetadata `json:"metadata"`
	LocalIPs          []string            `json:"local_ips,omitempty"`
	LocalEndpoints    []Endpoint          `json:"local_endpoints,omitempty"`
	MatchCode         *matchmakingTagPair `json:"match_code,omitempty"`
	RegistrationToken string              `json:"registration_token,omitempty"`
	QueueGrant        string              `json:"queue_grant,omitempty"`
}

type matchmakingCancelRequest struct {
	clientIdentity
	Queue             string              `json:"queue"`
	MatchCode         *matchmakingTagPair `json:"match_code,omitempty"`
	RegistrationToken string              `json:"registration_token,omitempty"`
}

type gameReportRequest struct {
	clientIdentity
	Queue     string              `json:"queue"`
	MatchCode *matchmakingTagPair `json:"match_code,omitempty"`
	Event     string              `json:"event"`
}

func validGameReportEvent(event string) bool {
	return gameReportEventIndex(event) >= 0
}

// gameReportEvents are the reports that a client can send about a match. A
// ticket has one bit and one report ID for each.
var gameReportEvents = [...]string{
	"match_connected",
	"match_connect_failed",
	"match_handshake_failed",
	"match_runtime_error",
	"match_sim_desync",
	"match_rollback_refused",
	"match_peer_timeout",
}

func gameReportEventIndex(event string) int {
	return slices.Index(gameReportEvents[:], event)
}

func matchmakingTicketKey(version, queue, ticket string) string {
	return version + "|" + queue + "|" + ticket
}

func matchmakingTagLeaseKey(version, tag string) string {
	for i := range len(tag) {
		if tag[i] >= 'a' && tag[i] <= 'z' {
			return version + "|" + strings.ToUpper(tag)
		}
	}
	return version + "|" + tag
}

func normalizeMatchmakingTag(tag string) string {
	return strings.ToUpper(strings.TrimSpace(tag))
}

func canonicalMatchCodeQueue(selfTag, peerTag string) string {
	a := strings.ToLower(selfTag)
	b := strings.ToLower(peerTag)
	if b < a {
		a, b = b, a
	}
	return matchCodeQueuePrefix + a + "-" + b
}

func normalizeMatchmakingTags(tags *matchmakingTagPair, queue string) (*matchmakingTagPair, string, bool) {
	if tags == nil {
		// Without a claim, the code queue would be an ordinary one that pairs
		// strangers whose clients both left it out.
		if strings.EqualFold(queue, matchCodeQueue) || strings.HasPrefix(strings.ToLower(queue), matchCodeQueuePrefix) || !validateMatchmakingQueue(queue) {
			return nil, "", false
		}
		return nil, queue, true
	}
	if queue != matchCodeQueue {
		return nil, "", false
	}
	self := normalizeMatchmakingTag(tags.Self)
	peer := normalizeMatchmakingTag(tags.Peer)
	selfToken := strings.TrimSpace(tags.SelfToken)
	if !validateMatchmakingTag(self) || !validateMatchmakingTag(peer) || self == peer || len(selfToken) > maxBearerTokenLength {
		return nil, "", false
	}
	return &matchmakingTagPair{
		Self:      self,
		Peer:      peer,
		SelfToken: selfToken,
	}, canonicalMatchCodeQueue(self, peer), true
}

func matchmakingMatchID(version, queue string, first, second MatchParticipant) string {
	id := fmt.Sprintf("%s|%s|%s|%s", version, queue, first.TicketID, second.TicketID)
	if len(id) <= maxMatchmakingMatchIDLength {
		return id
	}
	digest := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%s|%s|%x", version, queue, digest)
}

func (t *MatchmakingTicket) waiting(now time.Time, timeout time.Duration) bool {
	return t.MatchedID == "" && now.Sub(t.CheckedIn) < timeout &&
		(t.account.ID == "" || now.Before(t.account.ExpiresAt))
}

// searching reports whether the player still has no opponent, which includes an
// account match that has not been confirmed.
func (t *MatchmakingTicket) searching() bool {
	return t.MatchedID == "" || (t.account.ID != "" && !t.accountMatchPublished)
}

func (m *Match) expired(now time.Time, timeout time.Duration) bool {
	return now.After(m.CreatedAt.Add(timeout))
}

func (m *Match) participant(ticketID string) (self MatchParticipant, peer MatchParticipant, ok bool) {
	switch {
	case m.Players[0].TicketID == ticketID:
		return m.Players[0], m.Players[1], true
	case m.Players[1].TicketID == ticketID:
		return m.Players[1], m.Players[0], true
	default:
		return MatchParticipant{}, MatchParticipant{}, false
	}
}

func (m *Match) responseFor(ticketID string) *matchmakingMatchResponse {
	self, peer, ok := m.participant(ticketID)
	if !ok {
		return nil
	}

	response := &matchmakingMatchResponse{
		ID:   m.ID,
		Role: self.Role,
		Self: matchmakingPeer{
			Endpoints: append([]Endpoint(nil), self.Endpoints...),
			Metadata:  self.Metadata,
		},
		Peer: matchmakingPeer{
			Endpoints: append([]Endpoint(nil), peer.Endpoints...),
			Metadata:  peer.Metadata,
		},
		MatchedAtMs: m.CreatedAt.UnixMilli(),
	}
	if m.account != nil {
		response.AccountMatchID = m.account.confirmation.MatchID
	}
	// LAN candidates are only safe to reveal to a peer that shares one of
	// our public IPs (i.e. is plausibly behind the same NAT). With two
	// families per side we check for any overlap; if at least one family
	// matches between self and peer they likely share at least that NAT
	// path.
	if endpointsShareAnyIP(self.Endpoints, peer.Endpoints) {
		if len(peer.LocalIPs) > 0 {
			response.Peer.LocalIPs = append(response.Peer.LocalIPs, peer.LocalIPs...)
		}
		if len(peer.LocalEndpoints) > 0 {
			response.Peer.LocalEndpoints = append(response.Peer.LocalEndpoints, peer.LocalEndpoints...)
		}
	}
	return response
}

func endpointsShareAnyIP(a, b []Endpoint) bool {
	for _, x := range a {
		if x.IP == "" {
			continue
		}
		for _, y := range b {
			if x.IP == y.IP {
				return true
			}
		}
	}
	return false
}

func shouldSweepMatchmakingAt(last, now time.Time) bool {
	return last.IsZero() || now.Before(last) || now.Sub(last) >= matchmakingCapacitySweepInterval
}

func (h *lobbyHandler) cleanupMatchmakingLocked(now time.Time) {
	h.lastMatchmakingSweep = now
	for matchID, match := range h.Matches {
		h.expireMatchLocked(matchID, match, now)
	}

	for _, ticket := range h.Tickets {
		if ticket.MatchedID != "" {
			if _, ok := h.Matches[ticket.MatchedID]; !ok {
				if now.After(ticket.CheckedIn.Add(h.Config.Timeouts.MatchmakingReportRetention.Duration())) {
					h.deleteTicketLocked(ticket.Version, ticket.Queue, ticket.ID, now)
				}
			}
			continue
		}

		if !ticket.waiting(now, h.Config.Timeouts.MatchmakingTicket.Duration()) {
			h.recordQueueExpirationLocked(ticket, now)
			h.deleteTicketLocked(ticket.Version, ticket.Queue, ticket.ID, now)
			continue
		}
		ticket.Endpoints = ticket.endpointCheckIns.prune(ticket.Endpoints, now, h.Config.Timeouts.MatchmakingTicket.Duration())
	}

	h.cleanupMatchmakingTagLeasesLocked(now)
	h.cleanupMatchmakingGenerationsLocked(now)
}

// expireTicketLocked applies the single-ticket expiry and endpoint-pruning rules
// in O(1) so hot-path requests avoid full-map sweeps under h.Mu.Lock().
func (h *lobbyHandler) expireTicketLocked(ticket *MatchmakingTicket, now time.Time) *MatchmakingTicket {
	if ticket == nil {
		return nil
	}
	if ticket.MatchedID != "" {
		if match, ok := h.Matches[ticket.MatchedID]; ok {
			h.expireMatchLocked(ticket.MatchedID, match, now)
		}
		if _, ok := h.Matches[ticket.MatchedID]; !ok {
			if now.After(ticket.CheckedIn.Add(h.Config.Timeouts.MatchmakingReportRetention.Duration())) {
				h.deleteTicketLocked(ticket.Version, ticket.Queue, ticket.ID, now)
				return nil
			}
		}
		return ticket
	}

	if ticket.SelfTag != "" {
		leaseKey := matchmakingTagLeaseKey(ticket.Version, ticket.SelfTag)
		if lease := h.TagLeases[leaseKey]; lease != nil && now.After(lease.CheckedIn.Add(h.Config.Timeouts.MatchmakingTagLease.Duration())) {
			ownsTicket := lease.owns(ticket)
			h.deleteTagLeaseLocked(leaseKey, lease, now)
			if ownsTicket {
				return nil
			}
		}
	}

	ticketTimeout := h.Config.Timeouts.MatchmakingTicket.Duration()
	if !ticket.waiting(now, ticketTimeout) {
		h.recordQueueExpirationLocked(ticket, now)
		h.deleteTicketLocked(ticket.Version, ticket.Queue, ticket.ID, now)
		return nil
	}
	ticket.Endpoints = ticket.endpointCheckIns.prune(ticket.Endpoints, now, ticketTimeout)
	return ticket
}

func (h *lobbyHandler) expireMatchLocked(matchID string, match *Match, now time.Time) bool {
	if match == nil {
		return false
	}
	accountExpired := match.account != nil && match.account.expired(now)
	if !accountExpired && !match.expired(now, h.Config.Timeouts.MatchmakingMatch.Duration()) {
		return false
	}
	h.retireMatchLocked(matchID, match)
	return true
}

func (h *lobbyHandler) retireMatchLocked(matchID string, match *Match) {
	for _, player := range match.Players {
		if ticket := h.Tickets[matchmakingTicketKey(match.Version, match.Queue, player.TicketID)]; ticket != nil {
			ticket.notifyStateChangedLocked()
			h.retainForReportsLocked(ticket)
		}
	}
	delete(h.Matches, matchID)
}

// retainForReportsLocked keeps a ticket only so its player can still report how
// the match went.
func (h *lobbyHandler) retainForReportsLocked(ticket *MatchmakingTicket) {
	ticket.scrubForReportRetention()
	if ticket.reportEntry == nil {
		ticket.reportEntry = h.reportTickets.PushBack(ticket)
	}
}

func (h *lobbyHandler) adjustTagLeaseCountKeyLocked(ownerKey string, delta int) {
	if ownerKey == "" || delta == 0 {
		return
	}
	next := h.tagLeaseCounts[ownerKey] + delta
	if next <= 0 {
		delete(h.tagLeaseCounts, ownerKey)
		return
	}
	h.tagLeaseCounts[ownerKey] = next
}

func (h *lobbyHandler) adjustTagLeaseCountLocked(ownerIP string, delta int) {
	if ownerIP == "" || delta == 0 {
		return
	}
	h.adjustTagLeaseCountKeyLocked(rateLimitKey(ownerIP), delta)
}

func (h *lobbyHandler) deleteTagLeaseLocked(key string, lease *MatchmakingTagLease, now time.Time) {
	if lease == nil {
		return
	}
	// A waiting search must not outlive ownership of its friendly tag.
	// This matters when the configured lease is shorter than the ticket
	// lifetime. Keep matched tickets for outcome-report retention.
	if ticket := h.Tickets[lease.TicketKey]; lease.owns(ticket) && ticket.MatchedID == "" {
		h.recordQueueExpirationLocked(ticket, now)
		h.deleteTicketLocked(ticket.Version, ticket.Queue, ticket.ID, now)
	}
	h.adjustTagLeaseCountLocked(lease.OwnerIP, -1)
	delete(h.TagLeases, key)
}

func (h *lobbyHandler) cleanupMatchmakingTagLeasesLocked(now time.Time) {
	h.lastTagLeaseSweep = now
	leaseTimeout := h.Config.Timeouts.MatchmakingTagLease.Duration()
	for key, lease := range h.TagLeases {
		if now.After(lease.CheckedIn.Add(leaseTimeout)) {
			h.deleteTagLeaseLocked(key, lease, now)
		}
	}
}

func (h *lobbyHandler) matchmakingTagLeaseCountForIPLocked(ownerIP string) int {
	if ownerIP == "" {
		return 0
	}
	return h.tagLeaseCounts[rateLimitKey(ownerIP)]
}

type waitingQueueSnapshot struct {
	scanned        bool
	playersWaiting int
	ownWaitMs      int64
	oldestWaitMs   int64
}

// otherVersionsWaitingLocked counts the players that only their game version
// keeps from being matched with a searching ticket.
func (h *lobbyHandler) otherVersionsWaitingLocked(ticket *MatchmakingTicket, now time.Time) (others, newer int) {
	if ticket.MatchedID != "" {
		return 0, 0
	}
	own := ticket.pool()
	timeout := h.Config.Timeouts.MatchmakingTicket.Duration()
	for pool := range h.waitingBuilds[own.search()] {
		if pool == own {
			continue
		}
		count := 0
		for _, other := range h.Waiting[pool] {
			if other.waiting(now, timeout) && !ticket.sharesEndpoint(other) && ticket.tagMatches(other) {
				count++
			}
		}
		others += count
		if newerClientVersion(pool.ClientVersion, own.ClientVersion) {
			newer += count
		}
	}
	return others, newer
}

func (h *lobbyHandler) matchmakingQueueResponseFromSnapshotLocked(ticket *MatchmakingTicket, snap waitingQueueSnapshot, now time.Time) *matchmakingQueueResponse {
	response := &matchmakingQueueResponse{
		PlayersWaiting: snap.playersWaiting,
		OwnWaitMs:      snap.ownWaitMs,
		OldestWaitMs:   snap.oldestWaitMs,
	}
	response.OtherVersionPlayersWaiting, response.NewerVersionPlayersWaiting = h.otherVersionsWaitingLocked(ticket, now)
	if stats := h.Queues[ticket.pool()]; stats != nil {
		response.QueueAttemptCount = stats.Attempts
		response.MatchCount = stats.Matches
		if stats.Matches > 0 {
			response.AverageMatchWaitMs = stats.MatchWaitTotalMs / stats.Matches
		}
		response.MatchSuccessCount = stats.SuccessfulConnections
		response.MatchFailureCount = stats.FailedConnections
		response.QueueCancellationCount = stats.Cancellations
		response.QueueExpirationCount = stats.Expirations
	}
	return response
}

func (h *lobbyHandler) matchmakingQueueResponseLocked(ticket *MatchmakingTicket, now time.Time) *matchmakingQueueResponse {
	queueKey := ticket.pool()
	snap := waitingQueueSnapshot{scanned: true}

	for _, other := range h.Waiting[queueKey] {
		if other.MatchedID != "" || h.expireTicketLocked(other, now) == nil {
			continue
		}
		snap.playersWaiting++
		waitMs := max(0, now.Sub(other.CreatedAt).Milliseconds())
		snap.oldestWaitMs = max(snap.oldestWaitMs, waitMs)
		if other == ticket {
			snap.ownWaitMs = waitMs
		}
	}

	return h.matchmakingQueueResponseFromSnapshotLocked(ticket, snap, now)
}

func (h *lobbyHandler) matchmakingTicketResponseWithQueueLocked(status string, ticket *MatchmakingTicket, queue *matchmakingQueueResponse, now time.Time) *matchmakingResponse {
	endpoints := make([]Endpoint, len(ticket.Endpoints))
	copy(endpoints, ticket.Endpoints)
	return &matchmakingResponse{
		Status:    status,
		Ticket:    ticket.ID,
		Endpoints: endpoints,
		Token:     ticket.Token,
		TagToken:  ticket.TagToken,
		Queue:     queue,
		Events:    h.recurringEvents(now),
	}
}

func (h *lobbyHandler) matchmakingTicketResponseLocked(status string, ticket *MatchmakingTicket, now time.Time) *matchmakingResponse {
	return h.matchmakingTicketResponseWithQueueLocked(status, ticket, h.matchmakingQueueResponseLocked(ticket, now), now)
}

// activeMatchmakingTicketCountLocked excludes tickets retained only for runtime
// reports after their match has expired. Those records still need storage, but
// must not consume capacity for new matchmaking sessions.
func (h *lobbyHandler) activeMatchmakingTicketCountLocked() int {
	return len(h.Tickets) - h.reportTickets.Len()
}

func (h *lobbyHandler) matchmakingAdmissionFullLocked(needsGeneration bool, now time.Time) bool {
	atCapacity := func() bool {
		return len(h.Matches) >= maxMatchmakingMatches ||
			(needsGeneration && len(h.Generations) >= maxMatchmakingGenerations) ||
			h.activeMatchmakingTicketCountLocked() >= maxMatchmakingTickets
	}
	if !atCapacity() {
		return false
	}
	if !shouldSweepMatchmakingAt(h.lastMatchmakingSweep, now) {
		return true
	}
	h.cleanupMatchmakingLocked(now)
	return atCapacity()
}

func (h *lobbyHandler) reserveMatchmakingTagLocked(version, tag, token, ticketKey, ownerIP string, now time.Time) (string, int) {
	if tag == "" {
		return "", http.StatusOK
	}
	leaseKey := matchmakingTagLeaseKey(version, tag)
	leaseTimeout := h.Config.Timeouts.MatchmakingTagLease.Duration()
	if existing := h.TagLeases[leaseKey]; existing != nil && now.After(existing.CheckedIn.Add(leaseTimeout)) {
		h.deleteTagLeaseLocked(leaseKey, existing, now)
	}
	ownerKey := rateLimitKey(ownerIP)
	if existing := h.TagLeases[leaseKey]; existing != nil {
		if !tokensEqual(existing.Token, token) {
			return "", http.StatusConflict
		}
		existingKey := rateLimitKey(existing.OwnerIP)
		if ownerKey != existingKey {
			if h.tagLeaseCounts[ownerKey] >= maxMatchmakingTagLeasesPerIP && shouldSweepMatchmakingAt(h.lastTagLeaseSweep, now) {
				h.cleanupMatchmakingTagLeasesLocked(now)
			}
			if h.tagLeaseCounts[ownerKey] >= maxMatchmakingTagLeasesPerIP {
				return "", http.StatusTooManyRequests
			}
		}
		if existing.TicketKey != "" && existing.TicketKey != ticketKey {
			if oldTicket := h.Tickets[existing.TicketKey]; existing.owns(oldTicket) && oldTicket.MatchedID == "" {
				if !oldTicket.waiting(now, h.Config.Timeouts.MatchmakingTicket.Duration()) {
					h.recordQueueExpirationLocked(oldTicket, now)
				}
				h.deleteTicketLocked(oldTicket.Version, oldTicket.Queue, oldTicket.ID, now)
			}
		}
		if ownerKey != existingKey {
			h.adjustTagLeaseCountKeyLocked(existingKey, -1)
			h.adjustTagLeaseCountKeyLocked(ownerKey, 1)
		}
		existing.TicketKey = ticketKey
		existing.OwnerIP = ownerIP
		existing.CheckedIn = now
		return existing.Token, http.StatusOK
	}
	if (len(h.TagLeases) >= maxMatchmakingTagLeases || h.tagLeaseCounts[ownerKey] >= maxMatchmakingTagLeasesPerIP) &&
		shouldSweepMatchmakingAt(h.lastTagLeaseSweep, now) {
		h.cleanupMatchmakingTagLeasesLocked(now)
	}
	if h.TagLeases[leaseKey] == nil && len(h.TagLeases) >= maxMatchmakingTagLeases {
		return "", http.StatusServiceUnavailable
	}
	if h.tagLeaseCounts[ownerKey] >= maxMatchmakingTagLeasesPerIP {
		return "", http.StatusTooManyRequests
	}
	// A client can persist this secret before its initial PUT, so losing the
	// response cannot strand tag ownership. Clients omitting it get a server
	// generated token as before.
	leaseToken := token
	if leaseToken == "" {
		var err error
		leaseToken, err = generateBearerToken()
		if err != nil {
			return "", http.StatusInternalServerError
		}
	}
	h.TagLeases[leaseKey] = &MatchmakingTagLease{
		Version:   version,
		Tag:       tag,
		Token:     leaseToken,
		TicketKey: ticketKey,
		OwnerIP:   ownerIP,
		CheckedIn: now,
	}
	h.adjustTagLeaseCountKeyLocked(ownerKey, 1)
	return leaseToken, http.StatusOK
}

func (h *lobbyHandler) refreshMatchmakingTagLeaseLocked(ticket *MatchmakingTicket, ownerIP string, now time.Time) int {
	if ticket.SelfTag == "" {
		return http.StatusOK
	}
	leaseKey := matchmakingTagLeaseKey(ticket.Version, ticket.SelfTag)
	if lease := h.TagLeases[leaseKey]; lease != nil {
		if now.After(lease.CheckedIn.Add(h.Config.Timeouts.MatchmakingTagLease.Duration())) {
			h.deleteTagLeaseLocked(leaseKey, lease, now)
		} else if lease.TicketKey != matchmakingTicketKey(ticket.Version, ticket.Queue, ticket.ID) && ticket.MatchedID != "" {
			return http.StatusConflict
		}
	}
	tagToken, status := h.reserveMatchmakingTagLocked(
		ticket.Version,
		ticket.SelfTag,
		ticket.TagToken,
		matchmakingTicketKey(ticket.Version, ticket.Queue, ticket.ID),
		ownerIP,
		now,
	)
	if status == http.StatusOK {
		ticket.TagToken = tagToken
		if generation := h.Generations[ticket.generationKey]; generation != nil {
			generation.Lease = h.TagLeases[leaseKey]
		}
	}
	return status
}

func (h *lobbyHandler) refreshOrCreateMatchmakingTicketLocked(ticketID string, pool matchmakingPool, ip string, port int, metadata matchmakingMetadata, token string, tags *matchmakingTagPair, localIPs []string, localEndpoints []Endpoint, registrationToken string, binding accountBinding, now time.Time) (*matchmakingResponse, int) {
	version, queue := pool.CompatibilityID, pool.Queue
	key := matchmakingTicketKey(version, queue, ticketID)
	generationKey := matchmakingGenerationKey(key, tags, registrationToken)
	if existing := h.expireTicketLocked(h.Tickets[key], now); existing != nil {
		if !tokensEqual(token, existing.Token) && !(token == "" && h.canRecoverMatchmakingTicketLocked(existing, tags, registrationToken, now)) {
			return nil, http.StatusForbidden
		}
		if existing.MatchedID == "" && existing.Metadata != metadata {
			return nil, http.StatusConflict
		}
		if existing.pool() != pool {
			return nil, http.StatusConflict
		}
		if existing.MatchedID != "" {
			if match, ok := h.Matches[existing.MatchedID]; ok {
				if h.expireMatchLocked(existing.MatchedID, match, now) {
					return h.matchmakingTicketResponseLocked("canceled", existing, now), http.StatusOK
				}
			} else {
				return h.matchmakingTicketResponseLocked("canceled", existing, now), http.StatusOK
			}
		}
		if tags != nil && (existing.SelfTag != tags.Self || existing.PeerTag != tags.Peer) {
			return nil, http.StatusConflict
		}
		if status := h.refreshMatchmakingTagLeaseLocked(existing, ip, now); status != http.StatusOK {
			return nil, status
		}

		existing.Endpoints = existing.endpointCheckIns.merge(existing.Endpoints, ip, port, now)
		existing.LocalIPs = localIPs
		existing.LocalEndpoints = localEndpoints
		if existing.MatchedID == "" {
			existing.CheckedIn = now
		}
		if existing.MatchedID != "" {
			if match, ok := h.Matches[existing.MatchedID]; ok {
				for i := range match.Players {
					if match.Players[i].TicketID == existing.ID {
						match.Players[i].Endpoints = append([]Endpoint(nil), existing.Endpoints...)
						match.Players[i].LocalIPs = append([]string(nil), existing.LocalIPs...)
						match.Players[i].LocalEndpoints = append([]Endpoint(nil), existing.LocalEndpoints...)
					}
				}
				return h.matchmakingPairResponseLocked(existing, match, now), http.StatusOK
			}
		}

		match, other, snap := h.findCompatibleMatchLocked(existing, now)
		if match != nil {
			h.registerMatchLocked(match, existing, other)
			return h.matchmakingPairResponseLocked(existing, match, now), http.StatusOK
		}
		if snap.scanned {
			return h.matchmakingTicketResponseWithQueueLocked(
				"waiting",
				existing,
				h.matchmakingQueueResponseFromSnapshotLocked(existing, snap, now),
				now,
			), http.StatusOK
		}

		return h.matchmakingTicketResponseLocked("waiting", existing, now), http.StatusOK
	}
	if token != "" {
		return nil, http.StatusNotFound
	}
	if queue == accountMatchmakingQueue && (binding.ID == "" || !now.Before(binding.ExpiresAt)) {
		return nil, http.StatusNotFound
	}
	if generation := h.expireGenerationLocked(generationKey, now); generation != nil && generation.Canceled {
		return nil, http.StatusConflict
	}

	if h.matchmakingAdmissionFullLocked(tags != nil || registrationToken != "", now) {
		return nil, http.StatusServiceUnavailable
	}

	ticketToken, err := generateBearerToken()
	if err != nil {
		return nil, http.StatusInternalServerError
	}
	if tags != nil {
		tagToken, status := h.reserveMatchmakingTagLocked(version, tags.Self, tags.SelfToken, key, ip, now)
		if status != http.StatusOK {
			return nil, status
		}
		tags.SelfToken = tagToken
	}
	h.makeRoomForMatchmakingTicketLocked(now)

	ticket := &MatchmakingTicket{
		ID:             ticketID,
		Version:        version,
		ClientVersion:  pool.ClientVersion,
		PeerVersion:    pool.PeerVersion,
		Queue:          queue,
		Token:          ticketToken,
		TagToken:       "",
		SelfTag:        "",
		PeerTag:        "",
		Metadata:       metadata,
		LocalIPs:       localIPs,
		LocalEndpoints: localEndpoints,
		CreatedAt:      now,
		CheckedIn:      now,
		stateChanged:   make(chan struct{}),
		account:        binding,
	}
	ticket.Endpoints = ticket.endpointCheckIns.merge(nil, ip, port, now)
	if tags != nil {
		ticket.TagToken = tags.SelfToken
		ticket.SelfTag = tags.Self
		ticket.PeerTag = tags.Peer
		ticket.codeOwnership = matchmakingCodeOwnership(tags)
	} else if registrationToken != "" {
		ticket.registrationOwnership = matchmakingRegistrationOwnership(key, registrationToken)
	}
	generationKey = matchmakingGenerationKey(key, tags, registrationToken)
	if generationKey != ([sha256.Size]byte{}) {
		ticket.generationKey = generationKey
		h.Generations[generationKey] = h.newMatchmakingGenerationLocked(version, tags, now)
	}

	match, other, snap := h.findCompatibleMatchLocked(ticket, now)
	if match != nil {
		h.Tickets[key] = ticket
		h.addWaitingTicketLocked(ticket)
		h.recordMatchmakingAttemptLocked(pool, now)
		h.registerMatchLocked(match, ticket, other)
		return h.matchmakingPairResponseLocked(ticket, match, now), http.StatusOK
	}

	h.Tickets[key] = ticket
	h.addWaitingTicketLocked(ticket)
	h.recordMatchmakingAttemptLocked(pool, now)
	if snap.scanned {
		snap.playersWaiting++
		return h.matchmakingTicketResponseWithQueueLocked(
			"waiting",
			ticket,
			h.matchmakingQueueResponseFromSnapshotLocked(ticket, snap, now),
			now,
		), http.StatusOK
	}
	return h.matchmakingTicketResponseLocked("waiting", ticket, now), http.StatusOK
}

func (h *lobbyHandler) findCompatibleMatchLocked(ticket *MatchmakingTicket, now time.Time) (*Match, *MatchmakingTicket, waitingQueueSnapshot) {
	// A refresh can pair two existing tickets, so admission of new tickets
	// alone cannot enforce the match limit.
	if len(h.Matches) >= maxMatchmakingMatches {
		if shouldSweepMatchmakingAt(h.lastMatchmakingSweep, now) {
			h.cleanupMatchmakingLocked(now)
		}
		if len(h.Matches) >= maxMatchmakingMatches {
			return nil, nil, waitingQueueSnapshot{}
		}
	}

	ticketTimeout := h.Config.Timeouts.MatchmakingTicket.Duration()
	var candidate *MatchmakingTicket
	snap := waitingQueueSnapshot{scanned: true}
	for _, other := range h.Waiting[ticket.pool()] {
		if other == ticket {
			snap.playersWaiting++
			waitMs := max(0, now.Sub(ticket.CreatedAt).Milliseconds())
			snap.ownWaitMs = waitMs
			snap.oldestWaitMs = max(snap.oldestWaitMs, waitMs)
			continue
		}
		if other.MatchedID != "" || h.expireTicketLocked(other, now) == nil {
			continue
		}
		snap.playersWaiting++
		waitMs := max(0, now.Sub(other.CreatedAt).Milliseconds())
		snap.oldestWaitMs = max(snap.oldestWaitMs, waitMs)
		if !ticketsCompatible(ticket, other, now, ticketTimeout) {
			continue
		}

		if candidate == nil || other.CreatedAt.Before(candidate.CreatedAt) || (other.CreatedAt.Equal(candidate.CreatedAt) && other.ID < candidate.ID) {
			candidate = other
		}
	}
	if candidate == nil {
		return nil, nil, snap
	}
	first, second := ticket, candidate
	if candidate.CreatedAt.Before(ticket.CreatedAt) || (candidate.CreatedAt.Equal(ticket.CreatedAt) && candidate.ID < ticket.ID) {
		first, second = candidate, ticket
	}
	// Stable host selection allows the same account pairing to be recovered
	// even if the relay restarted and the tickets were recreated out of order.
	if ticket.account.ID != "" && first.account.ID > second.account.ID {
		first, second = second, first
	}

	firstParticipant, secondParticipant := assignMatchParticipants(first, second)

	match := &Match{
		ID:        matchmakingMatchID(ticket.Version, ticket.Queue, firstParticipant, secondParticipant),
		Version:   ticket.Version,
		Queue:     ticket.Queue,
		CreatedAt: now,
		Players:   [2]MatchParticipant{firstParticipant, secondParticipant},
	}
	if ticket.account.ID != "" {
		match.account = newAccountPairing(first, second)
	}

	return match, candidate, snap
}

func (t *MatchmakingTicket) participantForMatch() MatchParticipant {
	return MatchParticipant{
		TicketID:       t.ID,
		Endpoints:      append([]Endpoint(nil), t.Endpoints...),
		Metadata:       t.Metadata,
		LocalIPs:       append([]string(nil), t.LocalIPs...),
		LocalEndpoints: append([]Endpoint(nil), t.LocalEndpoints...),
	}
}

func (h *lobbyHandler) registerMatchLocked(match *Match, first, second *MatchmakingTicket) {
	first.MatchedID = match.ID
	second.MatchedID = match.ID
	first.CheckedIn = match.CreatedAt
	second.CheckedIn = match.CreatedAt
	h.removeWaitingTicketLocked(first)
	h.removeWaitingTicketLocked(second)
	h.Matches[match.ID] = match
	if match.account == nil {
		h.publishMatchLocked(match, match.CreatedAt)
	}
}

func (h *lobbyHandler) publishMatchLocked(match *Match, now time.Time) {
	first := h.Tickets[matchmakingTicketKey(match.Version, match.Queue, match.Players[0].TicketID)]
	second := h.Tickets[matchmakingTicketKey(match.Version, match.Queue, match.Players[1].TicketID)]
	match.CreatedAt = now
	first.CheckedIn, second.CheckedIn = now, now
	if match.account != nil {
		first.accountMatchPublished, second.accountMatchPublished = true, true
	}
	waitMs := max(0, (match.CreatedAt.Sub(first.CreatedAt).Milliseconds()+match.CreatedAt.Sub(second.CreatedAt).Milliseconds())/2)
	// Rounding an average after each match eventually stops it changing.
	stats := h.queueStatsLocked(first.pool(), now)
	stats.Matches++
	stats.MatchWaitTotalMs += waitMs
	h.Metrics.recordMatchmakingMatch(now, time.Duration(waitMs)*time.Millisecond)
	h.Metrics.recordSearches(now, true, now.Sub(first.CreatedAt), now.Sub(second.CreatedAt))
	first.notifyStateChangedLocked()
	second.notifyStateChangedLocked()
	h.Metrics.recordSuccessfulMatch()
}

func (h *lobbyHandler) matchmakingPairResponseLocked(ticket *MatchmakingTicket, match *Match, now time.Time) *matchmakingResponse {
	if match.account != nil && match.account.confirmation.MatchID == "" {
		return h.matchmakingTicketResponseLocked("waiting", ticket, now)
	}
	resp := h.matchmakingTicketResponseLocked("matched", ticket, now)
	resp.Match = match.responseFor(ticket.ID)
	return resp
}

// queueStatsLocked returns a pool's statistics for recording an event. Every
// pair of friends and every game version adds a pool, so a full table makes
// room by forgetting the one that has gone longest without an event.
func (h *lobbyHandler) queueStatsLocked(pool matchmakingPool, now time.Time) *MatchmakingQueue {
	stats := h.Queues[pool]
	if stats == nil {
		if len(h.Queues) >= maxMatchmakingQueues {
			h.forgetIdlestQueueLocked()
		}
		stats = &MatchmakingQueue{pool: pool}
		h.Queues[pool] = stats
	}
	stats.lastActive = now
	h.recordQueueActivityLocked(stats)
	return stats
}

func (h *lobbyHandler) recordQueueActivityLocked(stats *MatchmakingQueue) {
	if stats.orderEntry == nil {
		back := h.queueOrder.Back()
		if back == nil || !stats.lastActive.Before(back.Value.(*MatchmakingQueue).lastActive) {
			stats.orderEntry = h.queueOrder.PushBack(stats)
			return
		}
		for el := back.Prev(); el != nil; el = el.Prev() {
			if !stats.lastActive.Before(el.Value.(*MatchmakingQueue).lastActive) {
				stats.orderEntry = h.queueOrder.InsertAfter(stats, el)
				return
			}
		}
		stats.orderEntry = h.queueOrder.PushFront(stats)
		return
	}
	back := h.queueOrder.Back()
	if stats.orderEntry == back {
		if prev := back.Prev(); prev == nil || !stats.lastActive.Before(prev.Value.(*MatchmakingQueue).lastActive) {
			return
		}
	} else if !stats.lastActive.Before(back.Value.(*MatchmakingQueue).lastActive) {
		h.queueOrder.MoveToBack(stats.orderEntry)
		return
	}
	for el := back; el != nil; el = el.Prev() {
		if el == stats.orderEntry {
			continue
		}
		if !stats.lastActive.Before(el.Value.(*MatchmakingQueue).lastActive) {
			h.queueOrder.MoveAfter(stats.orderEntry, el)
			return
		}
	}
	h.queueOrder.MoveToFront(stats.orderEntry)
}

func (h *lobbyHandler) forgetIdlestQueueLocked() {
	if h.queueOrder.Len() == len(h.Queues) && h.queueOrder.Len() > 0 {
		oldest := h.queueOrder.Remove(h.queueOrder.Front()).(*MatchmakingQueue)
		oldest.orderEntry = nil
		delete(h.Queues, oldest.pool)
		return
	}
	var idlest matchmakingPool
	var oldest *MatchmakingQueue
	for pool, stats := range h.Queues {
		if oldest == nil || stats.lastActive.Before(oldest.lastActive) {
			idlest, oldest = pool, stats
		}
	}
	if oldest != nil && oldest.orderEntry != nil {
		h.queueOrder.Remove(oldest.orderEntry)
		oldest.orderEntry = nil
	}
	delete(h.Queues, idlest)
}

func (h *lobbyHandler) recordMatchmakingAttemptLocked(pool matchmakingPool, now time.Time) {
	h.Metrics.recordMatchmakingAttempt(now)
	h.queueStatsLocked(pool, now).Attempts++
}

func (h *lobbyHandler) recordQueueCancellationLocked(ticket *MatchmakingTicket, now time.Time) {
	h.Metrics.recordQueueCancellation(now)
	if ticket.searching() {
		h.Metrics.recordSearches(now, false, now.Sub(ticket.CreatedAt))
	}
	h.queueStatsLocked(ticket.pool(), now).Cancellations++
}

func (h *lobbyHandler) recordQueueExpirationLocked(ticket *MatchmakingTicket, now time.Time) {
	h.Metrics.recordQueueExpiration(now)
	// The player left after the last check-in, not when the ticket expired.
	h.Metrics.recordSearches(now, false, ticket.CheckedIn.Sub(ticket.CreatedAt))
	h.queueStatsLocked(ticket.pool(), now).Expirations++
}

func (h *lobbyHandler) recordMatchmakingOutcomeLocked(ticket *MatchmakingTicket, event string, now time.Time) {
	h.Metrics.recordMatchmakingOutcome(now, event)
	stats := h.queueStatsLocked(ticket.pool(), now)
	switch event {
	case "match_connected":
		stats.SuccessfulConnections++
	case "match_connect_failed", "match_handshake_failed":
		stats.FailedConnections++
	}
}

func (h *lobbyHandler) refreshOrCreateMatchmakingTicket(ticketID string, pool matchmakingPool, ip, token string, tags *matchmakingTagPair, binding accountBinding, request matchmakingRequest) (*matchmakingResponse, int, <-chan struct{}) {
	h.Mu.Lock()
	defer h.Mu.Unlock()
	resp, status := h.refreshOrCreateMatchmakingTicketLocked(
		ticketID, pool, ip, request.Port, request.Metadata, token, tags,
		request.LocalIPs, request.LocalEndpoints, request.RegistrationToken, binding, time.Now(),
	)
	if resp == nil || resp.Status != "waiting" {
		return resp, status, nil
	}
	if t := h.Tickets[matchmakingTicketKey(pool.CompatibilityID, pool.Queue, ticketID)]; t != nil {
		return resp, status, t.stateChanged
	}
	return resp, status, nil
}

func (h *lobbyHandler) cancelMatchmaking(version, queue, ticketID, token string, tags *matchmakingTagPair, registrationToken string) (*matchmakingResponse, int) {
	h.Mu.Lock()
	defer h.Mu.Unlock()
	return h.cancelMatchmakingLocked(version, queue, ticketID, token, tags, registrationToken, time.Now())
}

// matchmakingState returns a ticket's authenticated state. While the ticket is
// waiting, the channel closes on its next terminal transition.
func (h *lobbyHandler) matchmakingState(version, queue, ticketID, token string) (*matchmakingResponse, int, <-chan struct{}) {
	h.Mu.Lock()
	defer h.Mu.Unlock()
	resp, status := h.matchmakingStateLocked(version, queue, ticketID, token, time.Now())
	if resp == nil || resp.Status != "waiting" {
		return resp, status, nil
	}
	return resp, status, h.Tickets[matchmakingTicketKey(version, queue, ticketID)].stateChanged
}

func (h *lobbyHandler) matchmakingStateLocked(version, queue, ticketID string, token string, now time.Time) (*matchmakingResponse, int) {
	key := matchmakingTicketKey(version, queue, ticketID)
	ticket, ok := h.Tickets[key]
	if !ok {
		return nil, http.StatusNotFound
	}
	if !tokensEqual(token, ticket.Token) {
		return nil, http.StatusForbidden
	}
	if h.expireTicketLocked(ticket, now) == nil {
		return nil, http.StatusNotFound
	}

	if ticket.MatchedID != "" {
		if match, ok := h.Matches[ticket.MatchedID]; ok {
			return h.matchmakingPairResponseLocked(ticket, match, now), http.StatusOK
		}
		return h.matchmakingTicketResponseLocked("canceled", ticket, now), http.StatusOK
	}

	return h.matchmakingTicketResponseLocked("waiting", ticket, now), http.StatusOK
}

func matchmakingCodeOwnership(tags *matchmakingTagPair) [sha256.Size]byte {
	// Tags are validated alphanumeric values, so the separators unambiguously
	// bind both their orientation and the secret, even after raw claims are scrubbed.
	var buf [128]byte
	b := append(buf[:0], tags.Self...)
	b = append(b, '|')
	b = append(b, tags.Peer...)
	b = append(b, '|')
	b = append(b, tags.SelfToken...)
	return sha256.Sum256(b)
}

func matchmakingRegistrationOwnership(ticketKey, proof string) [sha256.Size]byte {
	var buf [256]byte
	b := append(buf[:0], "ordinary-registration\x00"...)
	b = append(b, ticketKey...)
	b = append(b, 0)
	b = append(b, proof...)
	return sha256.Sum256(b)
}

func matchmakingGenerationKey(ticketKey string, tags *matchmakingTagPair, proof string) [sha256.Size]byte {
	var ownership [sha256.Size]byte
	if tags != nil && tags.SelfToken != "" {
		ownership = matchmakingCodeOwnership(tags)
	} else if tags == nil && proof != "" {
		ownership = matchmakingRegistrationOwnership(ticketKey, proof)
	} else {
		return ownership
	}
	var buf [256]byte
	b := append(buf[:0], "matchmaking-generation\x00"...)
	b = append(b, ticketKey...)
	b = append(b, 0)
	b = append(b, ownership[:]...)
	return sha256.Sum256(b)
}

func (h *lobbyHandler) newMatchmakingGenerationLocked(version string, tags *matchmakingTagPair, now time.Time) *matchmakingGeneration {
	generation := &matchmakingGeneration{}
	if tags != nil {
		generation.LeaseKey = matchmakingTagLeaseKey(version, tags.Self)
		lease := h.TagLeases[generation.LeaseKey]
		if lease != nil && tokensEqual(lease.Token, tags.SelfToken) && !now.After(lease.CheckedIn.Add(h.Config.Timeouts.MatchmakingTagLease.Duration())) {
			generation.Lease = lease
		} else {
			// DELETE may arrive before the first PUT (and hence before a lease).
			generation.ExpiresAt = now.Add(h.Config.Timeouts.MatchmakingTagLease.Duration())
		}
	}
	return generation
}

func (h *lobbyHandler) generationExpiredLocked(generation *matchmakingGeneration, now time.Time) bool {
	if generation == nil || !generation.Canceled {
		return false
	}
	if generation.Lease != nil {
		return h.TagLeases[generation.LeaseKey] != generation.Lease ||
			now.After(generation.Lease.CheckedIn.Add(h.Config.Timeouts.MatchmakingTagLease.Duration()))
	}
	return !generation.ExpiresAt.IsZero() && now.After(generation.ExpiresAt)
}

func (h *lobbyHandler) expireGenerationLocked(key [sha256.Size]byte, now time.Time) *matchmakingGeneration {
	if key == ([sha256.Size]byte{}) {
		return nil
	}
	generation := h.Generations[key]
	if h.generationExpiredLocked(generation, now) {
		delete(h.Generations, key)
		return nil
	}
	return generation
}

func (h *lobbyHandler) cleanupMatchmakingGenerationsLocked(now time.Time) {
	h.lastGenerationSweep = now
	for key, generation := range h.Generations {
		// A live ticket keeps its cancellation slot even if its lease expires.
		// A bearer check-in may renew that lease while the match is still live.
		if h.generationExpiredLocked(generation, now) {
			delete(h.Generations, key)
		}
	}
}

func (h *lobbyHandler) canRecoverMatchmakingTicketLocked(ticket *MatchmakingTicket, tags *matchmakingTagPair, registrationToken string, now time.Time) bool {
	if ticket != nil && ticket.codeOwnership == ([sha256.Size]byte{}) {
		return registrationToken != "" && digestsEqual(ticket.registrationOwnership, matchmakingRegistrationOwnership(matchmakingTicketKey(ticket.Version, ticket.Queue, ticket.ID), registrationToken))
	}
	if ticket == nil || tags == nil || tags.SelfToken == "" || !digestsEqual(ticket.codeOwnership, matchmakingCodeOwnership(tags)) {
		return false
	}
	lease := h.TagLeases[matchmakingTagLeaseKey(ticket.Version, tags.Self)]
	return lease != nil && tokensEqual(lease.Token, tags.SelfToken) &&
		!now.After(lease.CheckedIn.Add(h.Config.Timeouts.MatchmakingTagLease.Duration())) &&
		lease.TicketKey == matchmakingTicketKey(ticket.Version, ticket.Queue, ticket.ID)
}

func (h *lobbyHandler) makeRoomForMatchmakingTicketLocked(now time.Time) {
	if len(h.Tickets) >= maxStoredMatchmakingTickets && shouldSweepMatchmakingAt(h.lastMatchmakingSweep, now) {
		h.cleanupMatchmakingLocked(now)
	}
	for len(h.Tickets) >= maxStoredMatchmakingTickets {
		// Admission already checked the smaller active-ticket limit, so a
		// full store always contains a report-only ticket.
		oldest := h.reportTickets.Front()
		if oldest == nil {
			return
		}
		ticket := oldest.Value.(*MatchmakingTicket)
		h.deleteTicketLocked(ticket.Version, ticket.Queue, ticket.ID, now)
	}
}

func (h *lobbyHandler) cancelMatchmakingLocked(version, queue, ticketID string, token string, tags *matchmakingTagPair, registrationToken string, now time.Time) (*matchmakingResponse, int) {
	key := matchmakingTicketKey(version, queue, ticketID)
	// A late DELETE must see the same ticket and metrics whether or not
	// the periodic sweep already ran.
	ticket := h.expireTicketLocked(h.Tickets[key], now)
	if ticket == nil {
		leaseConflict := false
		if tags != nil {
			leaseKey := matchmakingTagLeaseKey(version, tags.Self)
			if lease := h.TagLeases[leaseKey]; lease != nil {
				if now.After(lease.CheckedIn.Add(h.Config.Timeouts.MatchmakingTagLease.Duration())) {
					h.deleteTagLeaseLocked(leaseKey, lease, now)
				} else if !tokensEqual(lease.Token, tags.SelfToken) {
					leaseConflict = true
				}
			}
		}
		generationKey := matchmakingGenerationKey(key, tags, registrationToken)
		if generationKey != ([sha256.Size]byte{}) && token == "" && !leaseConflict && h.expireGenerationLocked(generationKey, now) == nil {
			if len(h.Generations) >= maxMatchmakingGenerations && shouldSweepMatchmakingAt(h.lastGenerationSweep, now) {
				h.cleanupMatchmakingGenerationsLocked(now)
			}
			if len(h.Generations) >= maxMatchmakingGenerations {
				return nil, http.StatusServiceUnavailable
			}
			generation := h.newMatchmakingGenerationLocked(version, tags, now)
			generation.Canceled = true
			if tags == nil {
				generation.ExpiresAt = now.Add(h.Config.Timeouts.MatchmakingReportRetention.Duration())
			}
			h.Generations[generationKey] = generation
		}
		return nil, http.StatusNoContent
	}
	if !tokensEqual(token, ticket.Token) && !(token == "" && h.canRecoverMatchmakingTicketLocked(ticket, tags, registrationToken, now)) {
		return nil, http.StatusForbidden
	}
	h.recordQueueCancellationLocked(ticket, now)

	if match := h.Matches[ticket.MatchedID]; match != nil {
		resp := h.matchmakingTicketResponseLocked("canceled", ticket, now)
		h.retireMatchLocked(ticket.MatchedID, match)
		h.deleteTicketLocked(version, queue, ticketID, now)
		return resp, http.StatusOK
	}
	// Remove the departing player before reporting the remaining queue.
	h.deleteTicketLocked(version, queue, ticketID, now)
	return h.matchmakingTicketResponseLocked("canceled", ticket, now), http.StatusOK
}

func (h *lobbyHandler) addWaitingTicketLocked(ticket *MatchmakingTicket) {
	if ticket.MatchedID != "" {
		return
	}
	queueKey := ticket.pool()
	if h.Waiting[queueKey] == nil {
		h.Waiting[queueKey] = make(map[string]*MatchmakingTicket)
		search := queueKey.search()
		if h.waitingBuilds[search] == nil {
			h.waitingBuilds[search] = make(map[matchmakingPool]struct{})
		}
		h.waitingBuilds[search][queueKey] = struct{}{}
	}
	h.Waiting[queueKey][ticket.ID] = ticket
}

func (h *lobbyHandler) removeWaitingTicketLocked(ticket *MatchmakingTicket) {
	queueKey := ticket.pool()
	waiting := h.Waiting[queueKey]
	if waiting == nil {
		return
	}
	delete(waiting, ticket.ID)
	if len(waiting) == 0 {
		delete(h.Waiting, queueKey)
		search := queueKey.search()
		delete(h.waitingBuilds[search], queueKey)
		if len(h.waitingBuilds[search]) == 0 {
			delete(h.waitingBuilds, search)
		}
	}
}

func (h *lobbyHandler) deleteTicketLocked(version, queue, ticketID string, now time.Time) {
	key := matchmakingTicketKey(version, queue, ticketID)
	if ticket, ok := h.Tickets[key]; ok {
		if generation := h.Generations[ticket.generationKey]; generation != nil && !generation.Canceled {
			generation.Canceled = true
			if generation.Lease == nil {
				generation.ExpiresAt = now.Add(h.Config.Timeouts.MatchmakingReportRetention.Duration())
			}
		}
		if ticket.SelfTag != "" {
			if lease := h.TagLeases[matchmakingTagLeaseKey(version, ticket.SelfTag)]; lease.owns(ticket) {
				lease.TicketKey = ""
			}
		}
		h.removeWaitingTicketLocked(ticket)
		if ticket.reportEntry != nil {
			h.reportTickets.Remove(ticket.reportEntry)
			ticket.reportEntry = nil
		}
		ticket.notifyStateChangedLocked()
	}
	delete(h.Tickets, key)
}

// parseLongPollWait extracts the ?wait= duration (in seconds) from the
// request query, clamped to [0, maxMatchmakingLongPoll]. Malformed or
// missing values disable long-polling and return 0.
func parseLongPollWait(r *http.Request) time.Duration {
	rawQuery := r.URL.RawQuery
	if rawQuery == "" {
		return 0
	}
	var raw string
	if v, ok := strings.CutPrefix(rawQuery, "wait="); ok && !strings.ContainsAny(v, "&;=%+") {
		raw = v
	} else {
		raw = r.URL.Query().Get("wait")
	}
	if raw == "" {
		return 0
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || seconds <= 0 {
		return 0
	}
	// Clamp in seconds before converting to nanoseconds to avoid overflow.
	return time.Duration(min(seconds, int64(maxMatchmakingLongPoll/time.Second))) * time.Second
}

// waitForMatchmakingChange waits for a ticket state notification, the
// deadline, client disconnect, or server shutdown, which would otherwise wait
// for every parked poll before a replacement could start. The final
// authenticated state is rechecked under lock after a wakeup so cancellation,
// expiration, and endpoint refreshes are not hidden by the initial snapshot.
func (h *lobbyHandler) waitForMatchmakingChange(ctx context.Context, version, queue, ticketID, token string, wait time.Duration, stateChanged <-chan struct{}) (*matchmakingResponse, int) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-h.stopping:
	case <-timer.C:
	case <-stateChanged:
	}

	resp, status, _ := h.matchmakingState(version, queue, ticketID, token)
	return resp, status
}

// serveGameReport accepts only a small, authenticated vocabulary of client
// game failures. The event code is aggregated in memory by hour; the ticket,
// address, character, queue, and any client-supplied message are discarded.
func (h *lobbyHandler) serveGameReport(w http.ResponseWriter, r *http.Request, ticketID string) {
	if !validateMatchmakingTicket(ticketID) {
		h.respondError(w, "Invalid matchmaking ticket", http.StatusBadRequest)
		return
	}
	var report gameReportRequest
	if !h.decodeRequest(w, r, &report) || !h.admitClient(w, report.clientIdentity) {
		return
	}
	_, queue, ok := normalizeMatchmakingTags(report.MatchCode, report.Queue)
	if !ok || !validGameReportEvent(report.Event) {
		h.respondError(w, "Invalid game report", http.StatusBadRequest)
		return
	}
	if queue == accountMatchmakingQueue && !secureAccountRequest(r, getClientIP(r)) {
		h.respondError(w, "Account queue requires HTTPS", http.StatusForbidden)
		return
	}

	token, validAuthorization := bearerToken(r)
	if !validAuthorization {
		h.respondError(w, "Invalid authorization", http.StatusBadRequest)
		return
	}
	key := matchmakingTicketKey(report.CompatibilityID, queue, ticketID)
	reportID, recorded, status := h.recordGameReport(key, token, report.Event)
	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		h.respondError(w, "Matchmaking ticket not found", status)
		return
	case http.StatusForbidden:
		h.respondError(w, "Invalid matchmaking ticket token", status)
		return
	default:
		h.respondError(w, "Matchmaking ticket is not matched", status)
		return
	}

	if h.Store != nil {
		h.Store.enqueueNetplay(reportID, report.ClientVersion, report.Event)
	}
	if recorded && report.Event != "match_connected" {
		h.Metrics.recordGameErrorWithReportID(report.Event, reportID)
	}
	_ = writeJSONResponse(w, http.StatusOK, headerJSONUTF8, reportResponse{ReportID: reportID}, false)
}

// recordGameReport counts an event once per ticket. A repeated event returns
// its original report ID with recorded set to false.
func (h *lobbyHandler) recordGameReport(key, token, event string) (reportID string, recorded bool, status int) {
	h.Mu.Lock()
	defer h.Mu.Unlock()
	now := time.Now()
	t := h.expireTicketLocked(h.Tickets[key], now)
	if t == nil {
		return "", false, http.StatusNotFound
	}
	if !tokensEqual(token, t.Token) {
		return "", false, http.StatusForbidden
	}
	if t.MatchedID == "" || (t.Queue == accountMatchmakingQueue && !t.accountMatchPublished) {
		return "", false, http.StatusConflict
	}
	eventIndex := gameReportEventIndex(event)
	bit := uint8(1 << eventIndex)
	if t.reportedEvents&bit != 0 {
		return t.reportIDs[eventIndex], false, http.StatusOK
	}
	reportID = "nr-" + generateRequestID()
	t.reportedEvents |= bit
	t.reportIDs[eventIndex] = reportID
	h.recordMatchmakingOutcomeLocked(t, event, now)
	return reportID, true, http.StatusOK
}

func (h *lobbyHandler) serveMatchmaking(w http.ResponseWriter, r *http.Request, ip, ticket string) {
	if !validateMatchmakingTicket(ticket) {
		h.respondError(w, "Invalid matchmaking ticket", http.StatusBadRequest)
		return
	}

	var request matchmakingRequest
	var destination any = &request
	var cancel matchmakingCancelRequest
	if r.Method == http.MethodDelete {
		destination = &cancel
	}
	if !h.decodeRequest(w, r, destination) {
		return
	}
	if r.Method == http.MethodDelete {
		request.clientIdentity = cancel.clientIdentity
		request.Queue = cancel.Queue
		request.MatchCode = cancel.MatchCode
		request.RegistrationToken = cancel.RegistrationToken
	}
	if len(request.RegistrationToken) > 512 {
		h.respondError(w, "Invalid registration token", http.StatusBadRequest)
		return
	}
	if !h.admitClient(w, request.clientIdentity) {
		return
	}
	tags, queue, ok := normalizeMatchmakingTags(request.MatchCode, request.Queue)
	if !ok {
		h.respondError(w, "Invalid matchmaking queue", http.StatusBadRequest)
		return
	}
	if queue == accountMatchmakingQueue && !secureAccountRequest(r, ip) {
		h.respondError(w, "Account queue requires HTTPS", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodPut {
		if !validatePeerPort(request.Port) || !validateMatchmakingCharacter(request.Metadata.Character) || !validatePeerVersion(request.PeerVersion) {
			h.respondError(w, "Invalid matchmaking request", http.StatusBadRequest)
			return
		}
		request.LocalIPs = sanitizeLocalIPs(request.LocalIPs)
		request.LocalEndpoints = sanitizeLocalEndpoints(request.LocalEndpoints, request.LocalIPs)
	}

	token, validAuthorization := bearerToken(r)
	if !validAuthorization {
		h.respondError(w, "Invalid authorization", http.StatusBadRequest)
		return
	}
	version := request.CompatibilityID

	var binding accountBinding
	var pollDeadline time.Time
	if r.Method == http.MethodPut {
		pollDeadline = time.Now().Add(parseLongPollWait(r))
		if queue == accountMatchmakingQueue {
			var status int
			var retry time.Duration
			binding, status, retry = h.prepareAccountTicket(r.Context(), ticket, token, request)
			if status != http.StatusOK {
				if retry > 0 {
					w.Header().Set("Retry-After", strconv.FormatInt(int64(retry/time.Second), 10))
				}
				h.respondError(w, "Account queue admission failed", status)
				return
			}
		} else if request.QueueGrant != "" {
			h.respondError(w, "Queue grant requires the account queue", http.StatusBadRequest)
			return
		}
	}

	var resp *matchmakingResponse
	var status int
	var stateChanged <-chan struct{}
	if r.Method == http.MethodPut {
		pool := matchmakingPool{version, request.ClientVersion, request.PeerVersion, queue}
		resp, status, stateChanged = h.refreshOrCreateMatchmakingTicket(ticket, pool, ip, token, tags, binding, request)
	} else {
		resp, status = h.cancelMatchmaking(version, queue, ticket, token, tags, request.RegistrationToken)
	}

	if r.Method == http.MethodPut && queue == accountMatchmakingQueue && status == http.StatusOK && resp != nil && resp.Status == "waiting" {
		h.confirmAccountMatch(r.Context(), version, ticket, resp.Token)
		resp, status, stateChanged = h.matchmakingState(version, queue, ticket, resp.Token)
	}

	// Spend only the remaining poll budget after grant redemption or match
	// registration. Use the response token so the initial PUT can wait too.
	if r.Method == http.MethodPut && status == http.StatusOK && resp != nil && resp.Status == "waiting" {
		if wait := time.Until(pollDeadline); wait > 0 {
			resp, status = h.waitForMatchmakingChange(r.Context(), version, queue, ticket, resp.Token, wait, stateChanged)
		}
	}

	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	if resp == nil {
		if status == http.StatusNotFound {
			h.respondError(w, "Matchmaking ticket not found", status)
			return
		}
		if status == http.StatusServiceUnavailable {
			h.respondError(w, "Server busy", status)
			return
		}
		if status == http.StatusForbidden {
			h.respondError(w, "Invalid matchmaking ticket token", status)
			return
		}
		if status == http.StatusConflict {
			h.respondError(w, "Matchmaking ticket conflicts with existing state", status)
			return
		}
		if status == http.StatusTooManyRequests {
			h.respondError(w, "Too many active match code leases from this address", status)
			return
		}
		h.respondError(w, "Internal error", http.StatusInternalServerError)
		return
	}

	if err := writeJSONResponse(w, status, headerJSON, resp, true); err != nil {
		h.respondError(w, "Internal error", http.StatusInternalServerError)
	}
}
