package main

import (
	"regexp"
	"time"
)

// matchmakingMetadata is the deliberately small game-specific part of the
// otherwise generic peer-introduction contract. Source-level adaptations can
// replace this typed struct and its validator without touching matchmaking,
// ownership, or NAT traversal code.
type matchmakingMetadata struct {
	Character string `json:"character"`
}

func validateMatchmakingCharacter(character string) bool {
	if len(character) == 0 || len(character) > 64 || !isASCIIAlphaNum(character[0]) {
		return false
	}
	for i := 1; i < len(character); i++ {
		c := character[i]
		if !isIdentifierByte(c) && c != ' ' {
			return false
		}
	}
	return true
}

// An omitted revision belongs to the legacy pool for that package version.
var validPeerVersion = regexp.MustCompile(`^[A-Za-z0-9_./-]{0,128}$`)

func validatePeerVersion(version string) bool {
	if len(version) > 128 {
		return false
	}
	for i := range len(version) {
		c := version[i]
		if !isIdentifierByte(c) && c != '/' {
			return false
		}
	}
	return true
}

// Only introductions and queue statistics are partitioned. Ticket ownership,
// replay protection and friendly code leases survive a change of game build.
type matchmakingPool struct {
	CompatibilityID string
	ClientVersion   string
	PeerVersion     string
	Queue           string
}

func (t *MatchmakingTicket) pool() matchmakingPool {
	return matchmakingPool{t.Version, t.ClientVersion, t.PeerVersion, t.Queue}
}

// ticketsCompatible contains the game-facing compatibility policy. Keeping it
// separate makes alternative queue, version, or metadata rules inexpensive to
// maintain in a fork.
func ticketsCompatible(first, second *MatchmakingTicket, now time.Time, timeout time.Duration) bool {
	return first != second &&
		first.pool() == second.pool() &&
		second.MatchedID == "" &&
		second.waiting(now, timeout) &&
		!first.sharesEndpoint(second) &&
		first.tagMatches(second)
}

// assignMatchParticipants contains the bundled Antistatic host/client policy.
func assignMatchParticipants(first, second *MatchmakingTicket) (MatchParticipant, MatchParticipant) {
	host := first.participantForMatch()
	host.Role = "host"
	client := second.participantForMatch()
	client.Role = "client"
	return host, client
}
