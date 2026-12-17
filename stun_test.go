package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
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

func TestStunIgnoresNonBindingPackets(t *testing.T) {
	srv, err := startStunServer("127.0.0.1", 0)
	if err != nil {
		t.Fatalf("startStunServer: %v", err)
	}
	defer srv.Close(context.Background())

	target := srv.localAddr().(*net.UDPAddr)

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer conn.Close()

	// Garbage / wrong-cookie packet should not get a reply.
	junk := []byte("not a stun packet at all here")
	if _, err := conn.WriteToUDP(junk, target); err != nil {
		t.Fatalf("write: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	buf := make([]byte, stunMaxPacketLength)
	if n, _, err := conn.ReadFromUDP(buf); err == nil {
		t.Fatalf("expected timeout, got %d bytes", n)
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
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			packet := make([]byte, stunHeaderLength, stunHeaderLength+len(tc.body))
			binary.BigEndian.PutUint16(packet[0:2], stunBindingRequestType)
			binary.BigEndian.PutUint16(packet[2:4], tc.declared)
			binary.BigEndian.PutUint32(packet[4:8], stunMagicCookie)
			packet = append(packet, tc.body...)
			if _, err := conn.WriteToUDP(packet, srv.localAddr().(*net.UDPAddr)); err != nil {
				t.Fatal(err)
			}
			if err := conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			_, _, err = conn.ReadFromUDP(make([]byte, stunMaxPacketLength))
			if tc.valid {
				if err != nil {
					t.Fatalf("valid request failed: %v", err)
				}
			} else if timeout, ok := err.(net.Error); !ok || !timeout.Timeout() {
				t.Fatalf("malformed request should time out, got %v", err)
			}
		})
	}
}

func TestStunRejectsInvalidPeerAddresses(t *testing.T) {
	txn := make([]byte, stunTransactionIDLength)
	for _, addr := range []*net.UDPAddr{
		nil,
		{Port: 1234},
		{IP: net.IPv4(127, 0, 0, 1), Port: 0},
		{IP: net.IPv4(127, 0, 0, 1), Port: 70000},
		{IP: net.IPv4zero, Port: 1234},
		{IP: net.IPv6unspecified, Port: 1234},
		{IP: net.IPv4(224, 0, 0, 1), Port: 1234},
		{IP: net.ParseIP("ff02::1"), Port: 1234},
	} {
		if _, ok := buildBindingSuccess(txn, addr); ok {
			t.Errorf("buildBindingSuccess(%v) succeeded, want false", addr)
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
