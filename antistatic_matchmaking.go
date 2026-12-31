package main

import (
	"strconv"
	"strings"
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

// matchmakingSearch is a queue across all game builds. Its players would meet if
// they had the same one.
type matchmakingSearch struct {
	CompatibilityID string
	Queue           string
}

func (p matchmakingPool) search() matchmakingSearch {
	return matchmakingSearch{p.CompatibilityID, p.Queue}
}

// newerClientVersion compares released versions such as 0.11.3. Anything else,
// such as a development build, is neither newer nor older.
func newerClientVersion(version, than string) bool {
	a, ok := parseReleaseVersion(version)
	b, comparable := parseReleaseVersion(than)
	if !ok || !comparable {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func parseReleaseVersion(version string) (parts [3]uint64, ok bool) {
	fields := strings.Split(version, ".")
	if len(fields) != len(parts) {
		return parts, false
	}
	for i, field := range fields {
		part, err := strconv.ParseUint(field, 10, 32)
		if err != nil {
			return parts, false
		}
		parts[i] = part
	}
	return parts, true
}

// ticketsCompatible contains the game-facing compatibility policy. Keeping it
// separate makes alternative queue, version, or metadata rules inexpensive to
// maintain in a fork.
func ticketsCompatible(first, second *MatchmakingTicket, now time.Time, timeout time.Duration) bool {
	return first != second &&
		second.MatchedID == "" &&
		!first.sharesEndpoint(second) &&
		first.tagMatches(second) &&
		first.pool() == second.pool() &&
		second.waiting(now, timeout)
}

// assignMatchParticipants contains the bundled Antistatic host/client policy.
func assignMatchParticipants(first, second *MatchmakingTicket) (MatchParticipant, MatchParticipant) {
	host := first.participantForMatch()
	host.Role = "host"
	client := second.participantForMatch()
	client.Role = "client"
	return host, client
}
