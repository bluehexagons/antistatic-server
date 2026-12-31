package main

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"
)

// Minimal RFC 5389 STUN responder. The lobby server speaks just enough STUN
// to let clients discover their externally observed UDP (ip, port) without
// going through a third-party STUN service. We handle Binding Request and
// reply with a Binding Success containing only the XOR-MAPPED-ADDRESS
// attribute, which is all the antistatic client needs (see
// readStunMappedAddress in app/src/engine/networking.ts).
const (
	stunMagicCookie         uint32 = 0x2112a442
	stunBindingRequestType  uint16 = 0x0001
	stunBindingSuccessType  uint16 = 0x0101
	stunHeaderLength               = 20
	stunTransactionIDLength        = 12
	stunXorMappedAddrType   uint16 = 0x0020
	stunIPv4Family          byte   = 0x01
	stunIPv6Family          byte   = 0x02
	stunMaxResponseLength          = stunHeaderLength + 4 + 20
	stunMaxPacketLength            = 1500
	stunRateLimitPerMinute         = 300
	stunRateLimitBurst             = 120
)

type stunServer struct {
	conn      *net.UDPConn
	limiter   *rateLimiter
	wg        sync.WaitGroup
	closeOnce sync.Once
}

func startStunServer(host string, port int) (*stunServer, error) {
	if port < 0 || port > 65535 {
		return nil, errors.New("invalid STUN port")
	}
	addr := &net.UDPAddr{Port: port}
	if host != "" {
		ip := net.ParseIP(host)
		if ip == nil {
			return nil, errors.New("invalid STUN host")
		}
		addr.IP = ip
	}
	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return nil, err
	}
	s := &stunServer{
		conn:    conn,
		limiter: newRateLimiter(stunRateLimitPerMinute, stunRateLimitBurst, time.Minute),
	}
	s.wg.Go(s.serve)
	return s, nil
}

func (s *stunServer) localAddr() net.Addr {
	if s == nil || s.conn == nil {
		return nil
	}
	return s.conn.LocalAddr()
}

func (s *stunServer) serve() {
	// An extra byte distinguishes a complete maximum-sized datagram from an
	// oversized datagram whose truncated prefix happens to be valid STUN.
	buf := make([]byte, stunMaxPacketLength+1)
	var respBuf [stunMaxResponseLength]byte
	for {
		n, raddr, err := s.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// Transient errors (e.g. ICMP-induced ECONNREFUSED on Linux UDP)
			// should not stop the server; just keep reading.
			slog.Debug("STUN read error", "error", err)
			continue
		}
		if n <= stunMaxPacketLength {
			s.handlePacketAddrPort(buf[:n], raddr, respBuf[:])
		}
	}
}

func validStunBindingRequest(b []byte) bool {
	if len(b) < stunHeaderLength || len(b) > stunMaxPacketLength {
		return false
	}
	if binary.BigEndian.Uint16(b[0:2]) != stunBindingRequestType {
		return false
	}
	if binary.BigEndian.Uint32(b[4:8]) != stunMagicCookie {
		return false
	}
	bodyLength := int(binary.BigEndian.Uint16(b[2:4]))
	if bodyLength%4 != 0 || bodyLength != len(b)-stunHeaderLength {
		return false
	}
	for offset := stunHeaderLength; offset < len(b); {
		if len(b)-offset < 4 {
			return false
		}
		length := int(binary.BigEndian.Uint16(b[offset+2 : offset+4]))
		offset += 4 + (length+3)&^3
		if offset > len(b) {
			return false
		}
	}
	return true
}

func (s *stunServer) handlePacketAddrPort(b []byte, raddr netip.AddrPort, respBuf []byte) {
	if !validStunBindingRequest(b) {
		return
	}
	if !raddr.IsValid() || (s.limiter != nil && !s.limiter.allowAddr(raddr.Addr())) {
		return
	}
	txn := b[8:stunHeaderLength]
	resp, ok := writeBindingSuccessAddrPort(respBuf, txn, raddr)
	if !ok {
		return
	}
	if _, err := s.conn.WriteToUDPAddrPort(resp, raddr); err != nil {
		slog.Debug("STUN write error", "error", err)
	}
}

// writeBindingSuccessAddrPort writes a STUN Binding Success response into dst,
// returning the populated slice. dst must be at least stunMaxResponseLength bytes.
func writeBindingSuccessAddrPort(dst []byte, txn []byte, raddr netip.AddrPort) ([]byte, bool) {
	if len(txn) != stunTransactionIDLength || !raddr.IsValid() || raddr.Port() == 0 {
		return nil, false
	}
	addr := raddr.Addr().Unmap()
	if !addr.IsValid() || addr.IsUnspecified() || addr.IsMulticast() {
		return nil, false
	}
	isV4 := addr.Is4()
	addrLen := 4
	family := stunIPv4Family
	if !isV4 {
		addrLen = 16
		family = stunIPv6Family
	}

	// Attribute body = 1 byte reserved + 1 byte family + 2 bytes XOR'd port +
	// addrLen bytes XOR'd address.
	attrBodyLen := 4 + addrLen
	totalLen := stunHeaderLength + 4 + attrBodyLen
	out := dst[:totalLen]

	binary.BigEndian.PutUint16(out[0:2], stunBindingSuccessType)
	binary.BigEndian.PutUint16(out[2:4], uint16(4+attrBodyLen))
	binary.BigEndian.PutUint32(out[4:8], stunMagicCookie)
	copy(out[8:stunHeaderLength], txn)

	binary.BigEndian.PutUint16(out[stunHeaderLength:stunHeaderLength+2], stunXorMappedAddrType)
	binary.BigEndian.PutUint16(out[stunHeaderLength+2:stunHeaderLength+4], uint16(attrBodyLen))

	body := out[stunHeaderLength+4:]
	body[0] = 0
	body[1] = family
	port := raddr.Port() ^ uint16(stunMagicCookie>>16)
	binary.BigEndian.PutUint16(body[2:4], port)

	if isV4 {
		v4 := addr.As4()
		v4u := binary.BigEndian.Uint32(v4[:]) ^ stunMagicCookie
		binary.BigEndian.PutUint32(body[4:8], v4u)
	} else {
		ip6 := addr.As16()
		// First 4 bytes XOR with magic cookie, remaining 12 bytes XOR with
		// the transaction ID.
		body[4] = ip6[0] ^ byte((stunMagicCookie>>24)&0xff)
		body[5] = ip6[1] ^ byte((stunMagicCookie>>16)&0xff)
		body[6] = ip6[2] ^ byte((stunMagicCookie>>8)&0xff)
		body[7] = ip6[3] ^ byte(stunMagicCookie&0xff)
		for i := range 12 {
			body[8+i] = ip6[4+i] ^ txn[i]
		}
	}
	return out, true
}

// buildBindingSuccess constructs a STUN Binding Success response containing a
// single XOR-MAPPED-ADDRESS attribute that reflects raddr back to the caller
// (per RFC 5389 §15.2).
func buildBindingSuccess(txn []byte, raddr *net.UDPAddr) ([]byte, bool) {
	if raddr == nil || raddr.IP == nil || raddr.Port <= 0 || raddr.Port > 65535 {
		return nil, false
	}
	addr, ok := netip.AddrFromSlice(raddr.IP)
	if !ok {
		return nil, false
	}
	var buf [stunMaxResponseLength]byte
	resp, ok := writeBindingSuccessAddrPort(buf[:], txn, netip.AddrPortFrom(addr, uint16(raddr.Port)))
	if !ok {
		return nil, false
	}
	out := make([]byte, len(resp))
	copy(out, resp)
	return out, true
}

func (s *stunServer) Close(ctx context.Context) {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		_ = s.conn.Close()
		done := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
		}
		if s.limiter != nil {
			s.limiter.Stop()
		}
	})
}
