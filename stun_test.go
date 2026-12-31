package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
	"time"
)

func sendStunBindingRequest(t *testing.T, target *net.UDPAddr) (txn []byte, response []byte, srcPort int) {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("client listen: %v", err)
	}
	defer conn.Close()

	txn = make([]byte, stunTransactionIDLength)
	for i := range txn {
		txn[i] = byte(i*7 + 13)
	}
	req := make([]byte, stunHeaderLength)
	binary.BigEndian.PutUint16(req[0:2], stunBindingRequestType)
	binary.BigEndian.PutUint16(req[2:4], 0)
	binary.BigEndian.PutUint32(req[4:8], stunMagicCookie)
	copy(req[8:], txn)

	if _, err := conn.WriteToUDP(req, target); err != nil {
		t.Fatalf("client write: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, stunMaxPacketLength)
	n, _, err := conn.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("client read: %v", err)
	}
	return txn, buf[:n], conn.LocalAddr().(*net.UDPAddr).Port
}

func TestStunBindingResponse(t *testing.T) {
	srv, err := startStunServer("127.0.0.1", 0)
	if err != nil {
		t.Fatalf("startStunServer: %v", err)
	}
	defer srv.Close(context.Background())

	target := srv.localAddr().(*net.UDPAddr)

	txn, resp, srcPort := sendStunBindingRequest(t, target)

	if len(resp) < stunHeaderLength+12 {
		t.Fatalf("response too short: %d", len(resp))
	}
	if got := binary.BigEndian.Uint16(resp[0:2]); got != stunBindingSuccessType {
		t.Fatalf("type = %#x, want %#x", got, stunBindingSuccessType)
	}
	if got := binary.BigEndian.Uint32(resp[4:8]); got != stunMagicCookie {
		t.Fatalf("cookie = %#x, want %#x", got, stunMagicCookie)
	}
	if !bytes.Equal(resp[8:stunHeaderLength], txn) {
		t.Fatalf("transaction id mismatch: got %x want %x", resp[8:stunHeaderLength], txn)
	}
	if got := binary.BigEndian.Uint16(resp[stunHeaderLength : stunHeaderLength+2]); got != stunXorMappedAddrType {
		t.Fatalf("attr type = %#x, want XOR-MAPPED-ADDRESS", got)
	}
	body := resp[stunHeaderLength+4:]
	if body[1] != stunIPv4Family {
		t.Fatalf("family = %#x, want IPv4", body[1])
	}
	port := binary.BigEndian.Uint16(body[2:4]) ^ uint16(stunMagicCookie>>16)
	if int(port) != srcPort {
		t.Fatalf("port = %d, want %d (source port reflected)", port, srcPort)
	}
	addr := binary.BigEndian.Uint32(body[4:8]) ^ stunMagicCookie
	if addr != 0x7f000001 {
		t.Fatalf("addr = %#x, want 127.0.0.1", addr)
	}
}

// TestStunBindingResponseIPv6 exercises the v6 side of the dual-stack
// responder: bind on the IPv6 loopback, send a v6 binding request, and
// verify the XOR-MAPPED-ADDRESS reflects an IPv6 family back. Catches any
// future regressions around v4-only port collection logic.
func TestStunBindingResponseIPv6(t *testing.T) {
	srv, err := startStunServer("::1", 0)
	if err != nil {
		t.Fatalf("startStunServer v6: %v", err)
	}
	defer srv.Close(context.Background())

	target := srv.localAddr().(*net.UDPAddr)
	conn, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback, Port: 0})
	if err != nil {
		t.Fatalf("client listen v6: %v", err)
	}
	defer conn.Close()

	txn := make([]byte, stunTransactionIDLength)
	for i := range txn {
		txn[i] = byte(i*11 + 3)
	}
	req := make([]byte, stunHeaderLength)
	binary.BigEndian.PutUint16(req[0:2], stunBindingRequestType)
	binary.BigEndian.PutUint16(req[2:4], 0)
	binary.BigEndian.PutUint32(req[4:8], stunMagicCookie)
	copy(req[8:], txn)
	if _, err := conn.WriteToUDP(req, target); err != nil {
		t.Fatalf("client write v6: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, stunMaxPacketLength)
	n, _, err := conn.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("client read v6: %v", err)
	}
	resp := buf[:n]
	if got := binary.BigEndian.Uint16(resp[0:2]); got != stunBindingSuccessType {
		t.Fatalf("type = %#x, want %#x", got, stunBindingSuccessType)
	}
	body := resp[stunHeaderLength+4:]
	if body[1] != stunIPv6Family {
		t.Fatalf("family = %#x, want IPv6", body[1])
	}
}

// stunReplies reports whether the server answers a datagram. A valid request
// follows it from the same socket; the server handles both in order, so if that
// request's reply arrives first, there is none to wait for.
func stunReplies(t *testing.T, target *net.UDPAddr, datagram []byte) bool {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	followUp := make([]byte, stunHeaderLength)
	binary.BigEndian.PutUint16(followUp[0:2], stunBindingRequestType)
	binary.BigEndian.PutUint32(followUp[4:8], stunMagicCookie)
	copy(followUp[8:], "follow-up ID")
	for _, packet := range [][]byte{datagram, followUp} {
		if _, err := conn.WriteToUDP(packet, target); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, stunMaxPacketLength)
	n, _, err := conn.ReadFromUDP(reply)
	if err != nil || n < stunHeaderLength {
		t.Fatalf("follow-up request got %d bytes, %v", n, err)
	}
	return !bytes.Equal(reply[8:stunHeaderLength], followUp[8:])
}

func TestStunIgnoresNonBindingPackets(t *testing.T) {
	srv, err := startStunServer("127.0.0.1", 0)
	if err != nil {
		t.Fatalf("startStunServer: %v", err)
	}
	defer srv.Close(context.Background())
	target := srv.localAddr().(*net.UDPAddr)

	header := func(messageType uint16, cookie uint32) []byte {
		packet := make([]byte, stunHeaderLength)
		binary.BigEndian.PutUint16(packet[0:2], messageType)
		binary.BigEndian.PutUint32(packet[4:8], cookie)
		return packet
	}
	if !stunReplies(t, target, header(stunBindingRequestType, stunMagicCookie)) {
		t.Fatal("binding request got no reply")
	}
	for name, packet := range map[string][]byte{
		"empty":            {},
		"short":            header(stunBindingRequestType, stunMagicCookie)[:stunHeaderLength-1],
		"garbage":          []byte("not a stun packet at all here"),
		"wrong cookie":     header(stunBindingRequestType, stunMagicCookie+1),
		"binding response": header(stunBindingSuccessType, stunMagicCookie),
	} {
		if stunReplies(t, target, packet) {
			t.Errorf("%s packet got a reply", name)
		}
	}
}

func TestStunValidatesMessageAndAttributeLengths(t *testing.T) {
	srv, err := startStunServer("127.0.0.1", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())
	for _, tc := range []struct {
		name     string
		declared uint16
		body     []byte
		valid    bool
	}{
		{"empty", 0, nil, true},
		{"padded attribute", 8, []byte{0x80, 0x22, 0, 1, 'x', 0, 0, 0}, true},
		{"maximum packet", stunMaxPacketLength - stunHeaderLength, make([]byte, stunMaxPacketLength-stunHeaderLength), true},
		{"oversized valid prefix", stunMaxPacketLength - stunHeaderLength, make([]byte, stunMaxPacketLength-stunHeaderLength+1), false},
		{"oversized datagram", stunMaxPacketLength - stunHeaderLength, make([]byte, 4096), false},
		{"missing body", 4, nil, false},
		{"trailing body", 0, []byte{0, 0, 0, 0}, false},
		{"unaligned body", 1, []byte{0}, false},
		{"truncated attribute", 4, []byte{0x80, 0x22, 0, 1}, false},
		{"oversized attribute", 4, []byte{0x80, 0x22, 0xff, 0xff}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			packet := make([]byte, stunHeaderLength, stunHeaderLength+len(tc.body))
			binary.BigEndian.PutUint16(packet[0:2], stunBindingRequestType)
			binary.BigEndian.PutUint16(packet[2:4], tc.declared)
			binary.BigEndian.PutUint32(packet[4:8], stunMagicCookie)
			packet = append(packet, tc.body...)
			if got := stunReplies(t, srv.localAddr().(*net.UDPAddr), packet); got != tc.valid {
				t.Fatalf("server replied = %v, want %v", got, tc.valid)
			}
		})
	}
}

func TestStunRejectsInvalidPeerAddresses(t *testing.T) {
	txn := make([]byte, stunTransactionIDLength)
	for _, addr := range []netip.AddrPort{
		{},
		netip.MustParseAddrPort("127.0.0.1:0"),
		netip.MustParseAddrPort("0.0.0.0:1234"),
		netip.MustParseAddrPort("[::ffff:0.0.0.0]:1234"),
		netip.MustParseAddrPort("[::]:1234"),
		netip.MustParseAddrPort("224.0.0.1:1234"),
		netip.MustParseAddrPort("[ff02::1]:1234"),
	} {
		var response [stunMaxResponseLength]byte
		if _, ok := writeBindingSuccessAddrPort(response[:], txn, addr); ok {
			t.Errorf("writeBindingSuccessAddrPort(%v) succeeded, want false", addr)
		}
	}
}

func TestStunRateLimitsPeer(t *testing.T) {
	serverConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	srv := &stunServer{
		conn:    serverConn,
		limiter: newRateLimiter(1, 1, time.Minute),
	}
	srv.wg.Go(srv.serve)
	defer srv.Close(context.Background())

	target := srv.localAddr().(*net.UDPAddr)

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	req := make([]byte, stunHeaderLength)
	binary.BigEndian.PutUint16(req[0:2], stunBindingRequestType)
	binary.BigEndian.PutUint32(req[4:8], stunMagicCookie)
	if _, err := conn.WriteToUDP(req, target); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := conn.ReadFromUDP(make([]byte, stunMaxPacketLength)); err != nil {
		t.Fatalf("first STUN request failed: %v", err)
	}
	if _, err := conn.WriteToUDP(req, target); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if _, _, err := conn.ReadFromUDP(make([]byte, stunMaxPacketLength)); err == nil {
		t.Fatal("second STUN request should have been rate limited")
	}
}
