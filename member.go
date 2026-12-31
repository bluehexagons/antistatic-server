package main

import (
	"net/netip"
	"slices"
	"time"
)

// Endpoint is a single (IP, Port) pair observed for a member or matchmaking
// ticket. Each public family (v4 / v6) gets its own entry so peers can pick
// whichever family they can route on. The IP is whatever the server saw the
// PUT come from (X-Forwarded-For via the trusted proxy header, or the raw
// remote address otherwise); the port is the externally observed UDP port
// supplied by the client after running STUN over that family.
type Endpoint struct {
	IP   string `json:"ip"`
	Port int    `json:"port"`
}

type Member struct {
	// Endpoints lists every (IP, Port) the member has checked in from. The
	// first entry is the original / primary endpoint and remains stable across
	// refresh cycles. Additional entries are added when the member checks in
	// over a second address family.
	Endpoints        []Endpoint
	LocalIPs         []string
	LocalEndpoints   []Endpoint
	Token            string
	CheckedIn        time.Time
	endpointCheckIns endpointCheckIns
}

type endpointCheckIns [2]time.Time

func endpointFamilyIndex(ip string) int {
	if ipFamily(ip) == 6 {
		return 1
	}
	return 0
}

func (times *endpointCheckIns) merge(endpoints []Endpoint, ip string, port int, now time.Time) []Endpoint {
	family := endpointFamilyIndex(ip)
	times[family] = now
	for i, endpoint := range endpoints {
		if endpointFamilyIndex(endpoint.IP) == family {
			endpoints[i] = Endpoint{IP: ip, Port: port}
			return endpoints
		}
	}
	if len(endpoints) >= maxEndpointsPerMember {
		return endpoints
	}
	return append(endpoints, Endpoint{IP: ip, Port: port})
}

func (times endpointCheckIns) prune(endpoints []Endpoint, now time.Time, timeout time.Duration) []Endpoint {
	// The sole endpoint of a live member or waiting ticket is also its most recent check-in.
	if len(endpoints) < 2 {
		return endpoints
	}
	return slices.DeleteFunc(endpoints, func(endpoint Endpoint) bool {
		checkedIn := times[endpointFamilyIndex(endpoint.IP)]
		return !checkedIn.IsZero() && now.After(checkedIn.Add(timeout))
	})
}

// MemberView is the per-request projection of a Member. Endpoints lists
// every family the member is reachable on (always at least one entry).
// LocalIPs are only included for peers behind the same public IP as the
// requesting client.
type MemberView struct {
	Endpoints      []Endpoint `json:"endpoints"`
	LocalIPs       []string   `json:"local_ips,omitempty"`
	LocalEndpoints []Endpoint `json:"local_endpoints,omitempty"`
}

// maxLocalIPsPerMember caps how many LAN candidates a peer may publish; eight
// covers the common multi-NIC / docker / WSL setups without giving a hostile
// client room to flood the lobby with garbage.
const maxLocalIPsPerMember = 8

// maxLocalIPLength is a defensive cap on each entry; an IPv6 textual address
// with a zone identifier comfortably fits under this bound.
const maxLocalIPLength = 64

// maxEndpointsPerMember caps the per-family endpoint list. Two is sufficient
// (one IPv4 + one IPv6) but we leave a little headroom for clients that
// might publish multiple v6 sources (e.g. distinct prefixes) before the
// design needs to change.
const maxEndpointsPerMember = 4

// MatchesEndpoint reports whether the member already lists exactly this
// (ip, port). Used by lobby check-in to detect duplicate keepalives.
func (m *Member) MatchesEndpoint(ip string, port int) bool {
	for _, e := range m.Endpoints {
		if e.IP == ip && e.Port == port {
			return true
		}
	}
	return false
}

// View renders this member for a request from `requesterIP`. LAN addresses
// are only exposed to peers sharing any of this member's public IPs.
func (m *Member) View(requesterIP string) MemberView {
	v := MemberView{}
	if len(m.Endpoints) > 0 {
		v.Endpoints = append(v.Endpoints, m.Endpoints...)
	}
	if requesterIP != "" && (len(m.LocalIPs) > 0 || len(m.LocalEndpoints) > 0) {
		for _, e := range m.Endpoints {
			if e.IP == requesterIP {
				v.LocalIPs = append(v.LocalIPs, m.LocalIPs...)
				v.LocalEndpoints = append(v.LocalEndpoints, m.LocalEndpoints...)
				break
			}
		}
	}
	return v
}

// ipFamily returns 4 for IPv4 textual addresses, 6 for IPv6, and 0 for
// unparseable inputs. IPv4-mapped IPv6 ("::ffff:1.2.3.4") is reported as
// IPv4 since the server canonicalizes those before storage.
func ipFamily(ip string) int {
	addr, ok := parseCanonicalAddr(ip)
	if !ok {
		return 0
	}
	if addr.Is4() {
		return 4
	}
	return 6
}

// sanitizeLocalIPs filters a caller-supplied list down to syntactically valid,
// non-public IP literals: RFC 1918 IPv4, link-local IPv4, IPv4 loopback,
// unique-local IPv6 (fc00::/7), link-local IPv6, and IPv6 loopback. Anything
// else (public addresses, malformed entries, duplicates, oversized strings) is
// dropped silently. The list is also capped at maxLocalIPsPerMember.
func sanitizeLocalIPs(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(in), maxLocalIPsPerMember))
	for _, raw := range in {
		if len(raw) == 0 || len(raw) > maxLocalIPLength {
			continue
		}
		addr, err := netip.ParseAddr(raw)
		if err != nil || addr.Zone() != "" {
			continue
		}
		isV4 := addr.Is4()
		addr = addr.Unmap()
		if !isLocalScopeAddr(addr) {
			continue
		}
		canonical := raw
		if !isV4 {
			canonical = addr.String()
		}
		if slices.Contains(out, canonical) {
			continue
		}
		out = append(out, canonical)
		if len(out) >= maxLocalIPsPerMember {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeLocalEndpoints(in []Endpoint, localIPs []string) []Endpoint {
	if len(in) == 0 {
		return nil
	}
	out := make([]Endpoint, 0, min(len(in), maxLocalIPsPerMember))
	for _, raw := range in {
		if !validatePeerPort(raw.Port) || len(raw.IP) == 0 || len(raw.IP) > maxLocalIPLength {
			continue
		}
		addr, err := netip.ParseAddr(raw.IP)
		if err != nil || addr.Zone() != "" {
			continue
		}
		isV4 := addr.Is4()
		addr = addr.Unmap()
		if !isLocalScopeAddr(addr) {
			continue
		}
		canonical := raw.IP
		if !isV4 {
			canonical = addr.String()
		}
		if !addr.IsLoopback() && !slices.Contains(localIPs, canonical) {
			continue
		}
		ep := Endpoint{IP: canonical, Port: raw.Port}
		if slices.Contains(out, ep) {
			continue
		}
		out = append(out, ep)
		if len(out) >= maxLocalIPsPerMember {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// isLocalScopeAddr reports whether addr is in a non-globally-routable range that
// is meaningful to advertise to same-NAT peers for hole-punching fallback.
func isLocalScopeAddr(addr netip.Addr) bool {
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
}
