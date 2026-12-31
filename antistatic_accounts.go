package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"
)

const (
	accountMatchmakingQueue  = "account-quickplay"
	accountRedeemConcurrency = 8
	accountMatchConcurrency  = 8
	accountMaxReplyBytes     = 8 << 10
)

// An outage fails every search, so failures share one log message per interval.
const accountFailureLogInterval = time.Minute

func secureAccountRequest(r *http.Request, clientIP string) bool {
	if requestIsHTTPS(r) {
		return true
	}
	addr, ok := parseCanonicalAddr(clientIP)
	return ok && addr.IsLoopback()
}

var (
	accountGrantPattern      = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	accountRelayTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)
	accountBindingPattern    = regexp.MustCompile(`^qg_[a-f0-9]{32}$`)
	accountMatchIDPattern    = regexp.MustCompile(`^rm_[a-f0-9]{32}$`)
)

type accountAPI struct {
	origin         string
	token          string
	client         *http.Client
	redeemInflight chan struct{}
	matchInflight  chan struct{}
	logMu          sync.Mutex
	failures       int // Since the last message about them.
	nextFailureLog time.Time
}

func newAccountAPI(origin, token string) (*accountAPI, error) {
	if origin == "" && token == "" {
		return nil, nil
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil ||
		(parsed.EscapedPath() != "" && parsed.EscapedPath() != "/") ||
		parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.Scheme != "https" && !(parsed.Scheme == "http" && net.ParseIP(parsed.Hostname()).IsLoopback())) ||
		!accountRelayTokenPattern.MatchString(token) {
		return nil, errors.New("configure ANTISTATIC_ACCOUNT_API_ORIGIN as an HTTPS origin (HTTP only on loopback) and ANTISTATIC_RELAY_TOKEN as 32 to 128 base64url characters")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = accountRedeemConcurrency + accountMatchConcurrency
	return &accountAPI{
		origin: parsed.Scheme + "://" + parsed.Host, token: token,
		client: &http.Client{
			Timeout:       3 * time.Second,
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		redeemInflight: make(chan struct{}, accountRedeemConcurrency),
		matchInflight:  make(chan struct{}, accountMatchConcurrency),
	}, nil
}

func (a *accountAPI) Close() {
	if a != nil && a.client != nil {
		a.client.CloseIdleConnections()
	}
}

// accountReply is a successful response from the account service.
type accountReply interface {
	usable(now time.Time) bool
}

type accountBinding struct {
	ID        string    `json:"binding_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (b *accountBinding) usable(now time.Time) bool {
	return accountBindingPattern.MatchString(b.ID) && now.Before(b.ExpiresAt)
}

type accountConfirmation struct {
	MatchID   string    `json:"match_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (c *accountConfirmation) usable(now time.Time) bool {
	return accountMatchIDPattern.MatchString(c.MatchID) && now.Before(c.ExpiresAt)
}

type accountParticipant struct {
	BindingID string `json:"binding_id"`
	Character string `json:"character"`
}

type accountAssignment struct {
	ID              string             `json:"relay_match_id"`
	Queue           string             `json:"queue"`
	CompatibilityID string             `json:"compatibility_id"`
	Version         string             `json:"version"`
	Host            accountParticipant `json:"host"`
	Client          accountParticipant `json:"client"`
}

type accountPairing struct {
	assignment      accountAssignment
	bindingDeadline time.Time
	retryAt         time.Time
	registering     bool
	confirmation    accountConfirmation
}

func (pair *accountPairing) expired(now time.Time) bool {
	if pair.confirmation.MatchID != "" {
		return !now.Before(pair.confirmation.ExpiresAt)
	}
	// The account service can confirm a registration that began before the
	// binding deadline even if the reply arrives afterwards.
	return !pair.registering && !now.Before(pair.bindingDeadline)
}

// post calls the account service. It returns 200 with a usable reply, any other
// status with the delay that the service asked for, or 503 without an answer.
func (a *accountAPI) post(ctx context.Context, slots chan struct{}, path string, input any, reply accountReply) (int, time.Duration) {
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		a.logFailure(path, errors.New("too many calls in progress"))
		return http.StatusServiceUnavailable, 0
	}
	body, err := json.Marshal(input)
	if err != nil {
		return http.StatusServiceUnavailable, 0
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.origin+path, bytes.NewReader(body))
	if err != nil {
		return http.StatusServiceUnavailable, 0
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.token)
	resp, err := a.client.Do(req)
	if err != nil {
		a.logFailure(path, err)
		return http.StatusServiceUnavailable, 0
	}
	defer func() {
		// Drain short trailing bytes so HTTP keep-alive connections can be reused.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, accountMaxReplyBytes))
		_ = resp.Body.Close()
	}()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		if err := json.NewDecoder(io.LimitReader(resp.Body, accountMaxReplyBytes)).Decode(reply); err != nil {
			a.logFailure(path, fmt.Errorf("unreadable reply: %w", err))
			return http.StatusServiceUnavailable, 0
		}
		if !reply.usable(time.Now()) {
			a.logFailure(path, errors.New("reply is malformed, or expired by this server's clock"))
			return http.StatusServiceUnavailable, 0
		}
		return http.StatusOK, 0
	case http.StatusConflict:
		// An answer about these players rather than a failure.
	default:
		a.logFailure(path, fmt.Errorf("unexpected status %d", resp.StatusCode))
	}
	var retry time.Duration
	if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
		retry = time.Duration(min(seconds, 600)) * time.Second
	}
	return resp.StatusCode, retry
}

// logFailure records why the account service was no use. Players only see that
// their search failed, and a wrong relay token looks the same as an outage.
func (a *accountAPI) logFailure(path string, err error) {
	if errors.Is(err, context.Canceled) {
		return // The player hung up.
	}
	a.logMu.Lock()
	defer a.logMu.Unlock()
	a.failures++
	now := time.Now()
	if now.Before(a.nextFailureLog) {
		return
	}
	slog.Error("Account service call failed", "path", path, "error", err, "failures", a.failures)
	a.failures, a.nextFailureLog = 0, now.Add(accountFailureLogInterval)
}

func (h *lobbyHandler) prepareAccountTicket(ctx context.Context, ticketID, token string, req matchmakingRequest) (accountBinding, int, time.Duration) {
	if h.Accounts == nil {
		return accountBinding{}, http.StatusServiceUnavailable, 0
	}
	if (token == "" && !accountGrantPattern.MatchString(req.RegistrationToken)) ||
		(req.QueueGrant != "" && !accountGrantPattern.MatchString(req.QueueGrant)) {
		return accountBinding{}, http.StatusBadRequest, 0
	}
	if token != "" {
		return accountBinding{}, http.StatusOK, 0
	}

	key := matchmakingTicketKey(req.CompatibilityID, req.Queue, ticketID)
	if admit, status := h.admitsAccountTicket(key, req.RegistrationToken); !admit {
		return accountBinding{}, status, 0
	}
	if req.QueueGrant == "" {
		return accountBinding{}, http.StatusBadRequest, 0
	}

	// The DB sees a proof-scoped digest. A retry can recover the binding
	// after a lost response or relay restart with the same ticket proof.
	bindingKey := fmt.Sprintf("%x", matchmakingRegistrationOwnership(key, req.RegistrationToken))
	var binding accountBinding
	status, retry := h.Accounts.post(ctx, h.Accounts.redeemInflight, "/v1/relay/queue-grants/redeem", map[string]string{
		"grant": req.QueueGrant, "ticket_id": bindingKey, "queue": req.Queue,
		"compatibility_id": req.CompatibilityID,
	}, &binding)
	if status == http.StatusConflict {
		return accountBinding{}, status, 0
	}
	if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		return accountBinding{}, http.StatusServiceUnavailable, retry
	}
	if status != http.StatusOK {
		return accountBinding{}, http.StatusServiceUnavailable, 0
	}
	return binding, http.StatusOK, 0
}

// admitsAccountTicket reports whether a registration would create a ticket, so
// that a grant is only redeemed for one. Otherwise the status is OK when the
// ticket already exists, or the reason to refuse it.
func (h *lobbyHandler) admitsAccountTicket(key, registrationToken string) (bool, int) {
	h.Mu.Lock()
	defer h.Mu.Unlock()
	now := time.Now()
	if h.expireTicketLocked(h.Tickets[key], now) != nil {
		return false, http.StatusOK
	}
	generationKey := matchmakingGenerationKey(key, nil, registrationToken)
	if generation := h.expireGenerationLocked(generationKey, now); generation != nil && generation.Canceled {
		return false, http.StatusConflict
	}
	if h.matchmakingAdmissionFullLocked(true, now) {
		return false, http.StatusServiceUnavailable
	}
	return true, http.StatusOK
}

func newAccountPairing(host, client *MatchmakingTicket) *accountPairing {
	digest := sha256.Sum256([]byte(host.account.ID + client.account.ID))
	return &accountPairing{
		assignment: accountAssignment{
			ID: fmt.Sprintf("%x", digest), Queue: host.Queue,
			CompatibilityID: host.Version, Version: host.ClientVersion,
			Host:   accountParticipant{BindingID: host.account.ID, Character: host.Metadata.Character},
			Client: accountParticipant{BindingID: client.account.ID, Character: client.Metadata.Character},
		},
		bindingDeadline: minTime(host.account.ExpiresAt, client.account.ExpiresAt),
	}
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// claimAccountRegistration returns the ticket's match when it is due to be
// registered with the account service. The claim keeps the other player's
// request from registering it at the same time.
func (h *lobbyHandler) claimAccountRegistration(version, ticketID, token string) *Match {
	h.Mu.Lock()
	defer h.Mu.Unlock()
	ticket := h.Tickets[matchmakingTicketKey(version, accountMatchmakingQueue, ticketID)]
	if ticket == nil || !tokensEqual(ticket.Token, token) {
		return nil
	}
	match := h.Matches[ticket.MatchedID]
	now := time.Now()
	if match == nil || match.account == nil || h.expireMatchLocked(match.ID, match, now) {
		return nil
	}
	pair := match.account
	if pair.confirmation.MatchID != "" || pair.registering || now.Before(pair.retryAt) {
		return nil
	}
	pair.registering = true
	return match
}

func (h *lobbyHandler) confirmAccountMatch(ctx context.Context, version, ticketID, token string) {
	if h.Accounts == nil {
		return
	}
	match := h.claimAccountRegistration(version, ticketID, token)
	if match == nil {
		return
	}
	pair := match.account

	var confirmation accountConfirmation
	status, retry := h.Accounts.post(ctx, h.Accounts.matchInflight, "/v1/relay/matches", pair.assignment, &confirmation)
	h.Mu.Lock()
	defer h.Mu.Unlock()
	now := time.Now()
	if h.Matches[match.ID] != match || h.expireMatchLocked(match.ID, match, now) {
		return
	}
	pair.registering = false
	if status == http.StatusConflict {
		h.retireMatchLocked(match.ID, match)
		return
	}
	if status != http.StatusOK {
		if !now.Before(pair.bindingDeadline) {
			h.retireMatchLocked(match.ID, match)
		} else {
			pair.retryAt = now.Add(max(time.Second, retry))
		}
		return
	}
	pair.confirmation = confirmation
	if pair.expired(now) {
		h.retireMatchLocked(match.ID, match)
		return
	}
	h.publishMatchLocked(match, now)
}
