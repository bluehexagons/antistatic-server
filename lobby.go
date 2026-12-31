package main

import (
	"errors"
	"slices"
	"sync"
	"time"
)

type Lobby struct {
	Key     string       `json:"key"`
	Mu      sync.RWMutex `json:"-"`
	Members []*Member    `json:"members"`
	retired bool
}

type LobbySnapshot struct {
	Key     string       `json:"key"`
	Members []MemberView `json:"members"`
}

const maxLobbyMembers = 128

var errLobbyMemberTokenMismatch = errors.New("lobby member token mismatch")
var errLobbyFull = errors.New("lobby full")
var errLobbyCapacity = errors.New("too many lobbies")

// SnapshotFor renders the lobby for a request originating from `requesterIP`.
// Member.LocalIPs are only revealed to peers that share the member's public
// IP, which keeps RFC 1918 / ULA addresses from leaking to unrelated WAN
// strangers while still letting same-NAT peers tunnel via the LAN.
func (l *Lobby) SnapshotFor(requesterIP string) *LobbySnapshot {
	l.Mu.RLock()
	defer l.Mu.RUnlock()
	return l.snapshotForLocked(requesterIP)
}

func (l *Lobby) snapshotForLocked(requesterIP string) *LobbySnapshot {
	views := make([]MemberView, len(l.Members))
	totalEndpoints := 0
	for _, m := range l.Members {
		totalEndpoints += len(m.Endpoints)
	}
	endpoints := make([]Endpoint, 0, totalEndpoints)
	for i, m := range l.Members {
		v := MemberView{}
		if len(m.Endpoints) > 0 {
			start := len(endpoints)
			endpoints = append(endpoints, m.Endpoints...)
			v.Endpoints = endpoints[start:len(endpoints):len(endpoints)]
		}
		if requesterIP != "" && (len(m.LocalIPs) > 0 || len(m.LocalEndpoints) > 0) {
			for _, e := range m.Endpoints {
				if e.IP == requesterIP {
					if len(m.LocalIPs) > 0 {
						v.LocalIPs = append([]string(nil), m.LocalIPs...)
					}
					if len(m.LocalEndpoints) > 0 {
						v.LocalEndpoints = append([]Endpoint(nil), m.LocalEndpoints...)
					}
					break
				}
			}
		}
		views[i] = v
	}

	return &LobbySnapshot{
		Key:     l.Key,
		Members: views,
	}
}

func (l *Lobby) Clean(now time.Time, memberTimeout time.Duration) {
	l.Mu.Lock()
	defer l.Mu.Unlock()
	l.cleanLocked(now, memberTimeout)
}

func (l *Lobby) cleanLocked(now time.Time, memberTimeout time.Duration) {
	l.Members = slices.DeleteFunc(l.Members, func(m *Member) bool {
		if now.Sub(m.CheckedIn) > memberTimeout {
			return true
		}
		m.Endpoints = m.endpointCheckIns.prune(m.Endpoints, now, memberTimeout)
		return false
	})
}

// CheckIn registers (or refreshes) a member endpoint. The two-family flow
// works by the client posting once over IPv4 and once over IPv6 with the
// same lobby key + token: the first PUT (token == "") creates the member
// and returns its bearer token; the second PUT (token from the first
// response) merges its source IP into the same member as an additional
// endpoint. Subsequent refresh PUTs re-merge by family — a port mapping
// shift on one family just updates that family's endpoint without
// disturbing the other.
func (l *Lobby) CheckIn(ip string, port int, token string, localIPs []string, localEndpoints []Endpoint, now time.Time) (string, error) {
	l.Mu.Lock()
	defer l.Mu.Unlock()
	return l.checkInLocked(ip, port, token, localIPs, localEndpoints, now)
}

func (l *Lobby) checkInLocked(ip string, port int, token string, localIPs []string, localEndpoints []Endpoint, now time.Time) (string, error) {
	// Check the whole lobby before moving a member to a new endpoint.
	// Two clients behind one NAT can otherwise publish the same mapping.
	var owner *Member
	for _, m := range l.Members {
		if tokensEqual(m.Token, token) {
			owner = m
		} else if m.MatchesEndpoint(ip, port) {
			return "", errLobbyMemberTokenMismatch
		}
	}
	if token != "" {
		if owner == nil {
			return "", errLobbyMemberTokenMismatch
		}
		owner.Endpoints = owner.endpointCheckIns.merge(owner.Endpoints, ip, port, now)
		owner.CheckedIn = now
		owner.LocalIPs = localIPs
		owner.LocalEndpoints = localEndpoints
		return owner.Token, nil
	}
	if len(l.Members) >= maxLobbyMembers {
		return "", errLobbyFull
	}
	memberToken, err := generateBearerToken()
	if err != nil {
		return "", err
	}
	member := &Member{
		LocalIPs:       localIPs,
		LocalEndpoints: localEndpoints,
		Token:          memberToken,
		CheckedIn:      now,
	}
	member.Endpoints = member.endpointCheckIns.merge(nil, ip, port, now)
	l.Members = append(l.Members, member)
	return memberToken, nil
}

// CheckOut removes the member that owns token. The token, rather than the
// request's current public endpoint, is authoritative: a dual-stack client may
// leave over a different address family than the one that created its member,
// and NAT mappings can change between check-in and checkout.
func (l *Lobby) CheckOut(token string) error {
	l.Mu.Lock()
	defer l.Mu.Unlock()
	return l.checkOutLocked(token)
}

func (l *Lobby) checkOutLocked(token string) error {
	if token == "" {
		return errLobbyMemberTokenMismatch
	}
	for k, m := range l.Members {
		if !tokensEqual(token, m.Token) {
			continue
		}
		if len(l.Members) > 1 {
			last := len(l.Members) - 1
			l.Members[k] = l.Members[last]
			l.Members[last] = nil
			l.Members = l.Members[:last]
		} else {
			l.Members = nil
		}
		return nil
	}
	return errLobbyMemberTokenMismatch
}
