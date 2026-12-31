package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"
)

func newBenchRequest(method, target string, body []byte, remoteAddr string, headers http.Header) *http.Request {
	u, err := url.ParseRequestURI(target)
	if err != nil {
		panic(err)
	}
	var r io.ReadCloser = http.NoBody
	if len(body) > 0 {
		r = io.NopCloser(bytes.NewReader(body))
	}
	return &http.Request{
		Method:        method,
		URL:           u,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        headers,
		Body:          r,
		ContentLength: int64(len(body)),
		Host:          "relay.example",
		RemoteAddr:    remoteAddr,
		RequestURI:    target,
	}
}

type benchResponseWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (w *benchResponseWriter) reset() {
	clear(w.header)
	w.code = 0
	w.body.Reset()
}

func (w *benchResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header, 16)
	}
	return w.header
}

func (w *benchResponseWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}

func (w *benchResponseWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.body.Write(p)
}

func setupBenchProxy(b *testing.B) {
	b.Helper()
	oldTrust, oldRanges := trustProxy, trustedProxyRanges
	trustProxy = true
	if err := setTrustedProxyCIDRs("127.0.0.1/32,::1/128"); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		trustProxy, trustedProxyRanges = oldTrust, oldRanges
	})
}

func newBenchHTTPStack(b *testing.B, store *reportStore) (http.Handler, *lobbyHandler) {
	b.Helper()
	cfg := DefaultConfig()
	lobby := newLobbyHandler(cfg)
	appCfg := applicationConfig{
		Store:         store,
		AdminUsername: "operator",
		AdminPassword: "password",
		Game:          cfg,
		Log:           &logHistory{},
	}
	app, err := newApplicationHandler(appCfg, lobby)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(app.Close)
	limiter := newRateLimiter(1_000_000_000, 1_000_000_000, time.Second)
	limiter.metrics = &lobby.Metrics
	b.Cleanup(limiter.Stop)
	return newHTTPHandler(app, limiter, &lobby.Metrics.traffic), lobby
}

func BenchmarkHTTPLobbyCheckIn(b *testing.B) {
	setupBenchProxy(b)
	for _, tc := range []struct {
		name string
		ip   string
	}{
		{"IPv4", "198.51.100.10"},
		{"IPv6", "2001:db8:abcd:1200::10"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			handler, _ := newBenchHTTPStack(b, nil)
			payload := []byte(`{"client_version":"0.11.0","compatibility_id":"antistatic-v1","port":45860,"local_ips":["192.168.1.2"],"local_endpoints":[{"ip":"192.168.1.2","port":45860}]}`)

			// Seed an 8-member lobby and keep one member's bearer token for steady-state refresh.
			var token string
			for i := range 8 {
				req := httptest.NewRequest(http.MethodPut, apiPrefix+"/lobbies/BENCH1", bytes.NewReader(payload))
				req.RemoteAddr = "127.0.0.1:40000"
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Forwarded-Proto", "https")
				if i == 0 {
					req.Header.Set("X-Forwarded-For", tc.ip)
				} else {
					req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", 20+i))
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("seed lobby status = %d: %s", rec.Code, rec.Body.String())
				}
				if i == 0 {
					var resp lobbyResponse
					if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
						b.Fatal(err)
					}
					token = resp.Token
				}
			}

			authHeader := "Bearer " + token
			headers := http.Header{
				"Content-Type":      {"application/json"},
				"Authorization":     {authHeader},
				"X-Forwarded-For":   {tc.ip},
				"X-Forwarded-Proto": {"https"},
			}
			var rw benchResponseWriter
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				rw.reset()
				req := newBenchRequest(http.MethodPut, apiPrefix+"/lobbies/BENCH1", payload, "127.0.0.1:40000", headers)
				handler.ServeHTTP(&rw, req)
				if rw.code != http.StatusOK {
					b.Fatalf("status = %d", rw.code)
				}
			}
		})
	}
}

func BenchmarkHTTPMatchmakingRefresh(b *testing.B) {
	setupBenchProxy(b)
	for _, tc := range []struct {
		name string
		ip   string
	}{
		{"IPv4", "198.51.100.10"},
		{"IPv6", "2001:db8:abcd:1200::10"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			handler, lobby := newBenchHTTPStack(b, nil)
			// Put 50 waiting players in the pool with mismatched tags/same IP so our ticket refreshes without pairing.
			now := time.Now()
			pool := matchmakingPool{"antistatic-v1", "0.11.0", "0.11.0/r1", "default"}
			for i := range 50 {
				id := fmt.Sprintf("Waiter%03d", i)
				tkt := &MatchmakingTicket{
					ID:            id,
					Version:       pool.CompatibilityID,
					ClientVersion: pool.ClientVersion,
					PeerVersion:   pool.PeerVersion,
					Queue:         pool.Queue,
					Endpoints:     []Endpoint{{IP: tc.ip, Port: 45860}},
					Token:         fmt.Sprintf("tok-%03d", i),
					Metadata:      matchmakingMetadata{Character: "Carbon"},
					CreatedAt:     now.Add(-time.Second),
					CheckedIn:     now.Add(time.Hour),
					stateChanged:  make(chan struct{}),
				}
				lobby.Tickets[matchmakingTicketKey(pool.CompatibilityID, pool.Queue, id)] = tkt
				lobby.addWaitingTicketLocked(tkt)
			}

			payload := []byte(`{"client_version":"0.11.0","peer_version":"0.11.0/r1","compatibility_id":"antistatic-v1","queue":"default","port":45860,"metadata":{"character":"Carbon"},"local_ips":["192.168.1.2"]}`)
			initReq := httptest.NewRequest(http.MethodPut, apiPrefix+"/matchmaking/BenchTicket", bytes.NewReader(payload))
			initReq.RemoteAddr = "127.0.0.1:40000"
			initReq.Header.Set("Content-Type", "application/json")
			initReq.Header.Set("X-Forwarded-For", tc.ip)
			initReq.Header.Set("X-Forwarded-Proto", "https")
			initRec := httptest.NewRecorder()
			handler.ServeHTTP(initRec, initReq)
			if initRec.Code != http.StatusOK {
				b.Fatalf("init status = %d: %s", initRec.Code, initRec.Body.String())
			}
			var initResp matchmakingResponse
			if err := json.Unmarshal(initRec.Body.Bytes(), &initResp); err != nil {
				b.Fatal(err)
			}
			authHeader := "Bearer " + initResp.Token
			headers := http.Header{
				"Content-Type":      {"application/json"},
				"Authorization":     {authHeader},
				"X-Forwarded-For":   {tc.ip},
				"X-Forwarded-Proto": {"https"},
			}
			var rw benchResponseWriter

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				rw.reset()
				req := newBenchRequest(http.MethodPut, apiPrefix+"/matchmaking/BenchTicket", payload, "127.0.0.1:40000", headers)
				handler.ServeHTTP(&rw, req)
				if rw.code != http.StatusOK {
					b.Fatalf("status = %d", rw.code)
				}
			}
		})
	}
}

func BenchmarkMatchmakingPair(b *testing.B) {
	setupBenchProxy(b)
	handler, lobby := newBenchHTTPStack(b, nil)
	payload := []byte(`{"client_version":"0.11.0","compatibility_id":"antistatic-v1","queue":"default","port":45860,"metadata":{"character":"Carbon"}}`)

	headersA := http.Header{"Content-Type": {"application/json"}, "X-Forwarded-For": {"198.51.100.10"}}
	headersB := http.Header{"Content-Type": {"application/json"}, "X-Forwarded-For": {"198.51.100.11"}}
	var rwA, rwB benchResponseWriter

	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		idA := "PairA" + strconv.Itoa(i)
		idB := "PairB" + strconv.Itoa(i)
		i++

		rwA.reset()
		reqA := newBenchRequest(http.MethodPut, apiPrefix+"/matchmaking/"+idA, payload, "127.0.0.1:40000", headersA)
		handler.ServeHTTP(&rwA, reqA)

		rwB.reset()
		reqB := newBenchRequest(http.MethodPut, apiPrefix+"/matchmaking/"+idB, payload, "127.0.0.1:40000", headersB)
		handler.ServeHTTP(&rwB, reqB)

		if rwA.code != http.StatusOK || rwB.code != http.StatusOK {
			b.Fatalf("pair statuses = %d / %d", rwA.code, rwB.code)
		}
		// Keep tables bounded during long benchmark runs.
		if i%2000 == 0 {
			b.StopTimer()
			lobby.Mu.Lock()
			clear(lobby.Tickets)
			clear(lobby.Matches)
			clear(lobby.Waiting)
			lobby.reportTickets.Init()
			lobby.Mu.Unlock()
			b.StartTimer()
		}
	}
}

func BenchmarkMatchmakingLongPollImmediateWake(b *testing.B) {
	setupBenchProxy(b)
	handler, lobby := newBenchHTTPStack(b, nil)
	payload := []byte(`{"client_version":"0.11.0","compatibility_id":"antistatic-v1","queue":"default","port":45860,"metadata":{"character":"Carbon"}}`)

	headers := http.Header{"Content-Type": {"application/json"}, "X-Forwarded-For": {"198.51.100.10"}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Wake long-poll immediately so we measure the setup/recheck cost, not timer sleep.
	var rw benchResponseWriter

	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		id := "LP" + strconv.Itoa(i)
		i++
		rw.reset()
		req := newBenchRequest(http.MethodPut, apiPrefix+"/matchmaking/"+id+"?wait=5", payload, "127.0.0.1:40000", headers).WithContext(ctx)
		handler.ServeHTTP(&rw, req)
		if rw.code != http.StatusOK {
			b.Fatalf("status = %d", rw.code)
		}
		// Clean up so next ticket doesn't pair with previous waiting ticket.
		lobby.Mu.Lock()
		lobby.deleteTicketLocked("antistatic-v1", "default", id, time.Now())
		lobby.Mu.Unlock()
	}
}

func BenchmarkMatchmakingQueueStatsEviction(b *testing.B) {
	lobby := newLobbyHandler(DefaultConfig())
	now := time.Now()
	lobby.Mu.Lock()
	for i := range maxMatchmakingQueues {
		pool := matchmakingPool{"antistatic-v1", "0.11.0", "", fmt.Sprintf("code.a%03d-b%03d", i/100, i%100)}
		lobby.queueStatsLocked(pool, now.Add(time.Duration(i)*time.Millisecond))
	}
	lobby.Mu.Unlock()

	b.ReportAllocs()
	b.ResetTimer()
	i := maxMatchmakingQueues
	for b.Loop() {
		i++
		pool := matchmakingPool{"antistatic-v1", "0.11.0", "", "code.evict-" + strconv.Itoa(i)}
		lobby.Mu.Lock()
		lobby.queueStatsLocked(pool, now.Add(time.Duration(i)*time.Millisecond))
		lobby.Mu.Unlock()
	}
}

func BenchmarkSTUNHandlePacket(b *testing.B) {
	for _, tc := range []struct {
		name string
		addr netip.AddrPort
	}{
		{"IPv4", netip.MustParseAddrPort("198.51.100.10:45860")},
		{"IPv6", netip.MustParseAddrPort("[2001:db8:abcd:1200::10]:45860")},
	} {
		b.Run(tc.name, func(b *testing.B) {
			// Measure packet validation + rate limiting + response construction (excluding kernel UDP syscall noise).
			limiter := newRateLimiter(1_000_000_000, 1_000_000_000, time.Second)
			b.Cleanup(limiter.Stop)
			packet := make([]byte, stunHeaderLength)
			binary.BigEndian.PutUint16(packet[0:2], stunBindingRequestType)
			binary.BigEndian.PutUint32(packet[4:8], stunMagicCookie)
			copy(packet[8:], "0123456789ab")
			var respBuf [stunMaxResponseLength]byte

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if !limiter.allowAddr(tc.addr.Addr()) {
					b.Fatal("rate limited")
				}
				resp, ok := writeBindingSuccessAddrPort(respBuf[:], packet[8:stunHeaderLength], tc.addr)
				if !ok || len(resp) < stunHeaderLength {
					b.Fatal("failed")
				}
			}
		})
	}
}

func BenchmarkSTUNRoundTrip(b *testing.B) {
	srv, err := startStunServer("127.0.0.1", 0)
	if err != nil {
		b.Fatal(err)
	}
	srv.limiter.Stop()
	srv.limiter = newRateLimiter(1_000_000_000, 1_000_000_000, time.Second)
	b.Cleanup(func() { srv.Close(context.Background()) })

	target := srv.localAddr().(*net.UDPAddr)
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { conn.Close() })

	req := make([]byte, stunHeaderLength)
	binary.BigEndian.PutUint16(req[0:2], stunBindingRequestType)
	binary.BigEndian.PutUint32(req[4:8], stunMagicCookie)
	copy(req[8:], "bench-stun12")
	buf := make([]byte, stunMaxPacketLength)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := conn.WriteToUDP(req, target); err != nil {
			b.Fatal(err)
		}
		if _, _, err := conn.ReadFromUDP(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHealthEndpoint(b *testing.B) {
	setupBenchProxy(b)
	handler, lobby := newBenchHTTPStack(b, nil)
	now := time.Now()
	for i := range 24 {
		lobby.Metrics.recordMatchmakingAttempt(now.Add(-time.Duration(i) * time.Hour))
	}

	headers := http.Header{}
	var rw benchResponseWriter
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rw.reset()
		req := newBenchRequest(http.MethodGet, "/health", nil, "127.0.0.1:40000", headers)
		handler.ServeHTTP(&rw, req)
		if rw.code != http.StatusOK {
			b.Fatalf("status = %d", rw.code)
		}
	}
}

func BenchmarkEventsEndpoint(b *testing.B) {
	setupBenchProxy(b)
	handler, _ := newBenchHTTPStack(b, nil)
	headers := http.Header{"X-Forwarded-For": {"198.51.100.10"}}
	var rw benchResponseWriter

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rw.reset()
		req := newBenchRequest(http.MethodGet, "/events", nil, "127.0.0.1:40000", headers)
		handler.ServeHTTP(&rw, req)
		if rw.code != http.StatusOK {
			b.Fatalf("status = %d", rw.code)
		}
	}
}

func makeBenchCrashStore(b *testing.B, count int) *reportStore {
	b.Helper()
	store, err := newReportStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(store.Close)
	now := roundedStoreTime(time.Now())
	var buf bytes.Buffer
	enc := newStoreEncoder(&buf)
	platforms := []string{"linux", "windows", "macos", "steamdeck"}
	reasons := []string{"segfault", "oom", "shader_compile", "gpu_reset", "assert_failed"}
	for i := range count {
		rec := crashRecord{
			recordHeader: recordHeader{
				ID:         fmt.Sprintf("cr-%016x", i),
				ServerTime: now.Add(-time.Duration(i%72) * time.Hour),
				AppVersion: fmt.Sprintf("0.11.%d", i%4),
				EventID:    fmt.Sprintf("bench-event-id-%08d", i),
			},
			Platform:   platforms[i%len(platforms)],
			Arch:       "x86_64",
			ReasonCode: reasons[i%len(reasons)],
			Symbols:    []string{"Engine::Tick", "Physics::Step", "Render::DrawFrame", "main"},
		}
		if err := enc.Encode(rec); err != nil {
			b.Fatal(err)
		}
	}
	if err := os.WriteFile(store.collectionPath(crashCollection), buf.Bytes(), 0o600); err != nil {
		b.Fatal(err)
	}
	if err := store.Compact(time.Now()); err != nil {
		b.Fatal(err)
	}
	return store
}

func BenchmarkStoreCount(b *testing.B) {
	store := makeBenchCrashStore(b, 2000)
	since := time.Now().Add(-24 * time.Hour)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		total, _, err := store.count(crashCollection, since)
		if err != nil || total != 2000 {
			b.Fatalf("count = %d, %v", total, err)
		}
	}
}

func BenchmarkAdminOverview(b *testing.B) {
	store := makeBenchCrashStore(b, 1000)
	handler, lobby := newBenchHTTPStack(b, store)
	now := time.Now()
	lobby.Mu.Lock()
	for i := range 5000 {
		pool := matchmakingPool{"antistatic-v1", "0.11.0", "", "code.bench-" + strconv.Itoa(i)}
		lobby.queueStatsLocked(pool, now.Add(-time.Duration(i)*time.Second))
	}
	for i := range 50 {
		id := fmt.Sprintf("Waiter%03d", i)
		tkt := &MatchmakingTicket{
			ID: id, Version: "antistatic-v1", ClientVersion: "0.11.0", Queue: "default",
			CreatedAt: now, CheckedIn: now.Add(time.Hour), stateChanged: make(chan struct{}),
		}
		lobby.Tickets[matchmakingTicketKey("antistatic-v1", "default", id)] = tkt
		lobby.addWaitingTicketLocked(tkt)
	}
	lobby.Mu.Unlock()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/admin/", nil)
		req.RemoteAddr = "198.51.100.10:1234"
		req.TLS = &tls.ConnectionState{}
		req.SetBasicAuth("operator", "password")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status = %d", rec.Code)
		}
	}
}

func BenchmarkAdminReportFilterAndSummarize(b *testing.B) {
	now := time.Now()
	platforms := []string{"linux", "windows", "macos", "steamdeck"}
	reasons := []string{"segfault", "oom", "shader_compile", "gpu_reset", "assert_failed"}
	records := make([]crashRecord, 2000)
	for i := range records {
		records[i] = crashRecord{
			recordHeader: recordHeader{
				ID:         fmt.Sprintf("cr-%016x", i),
				ServerTime: now.Add(-time.Duration(i%72) * time.Hour),
				AppVersion: fmt.Sprintf("0.11.%d", i%4),
			},
			Platform:   platforms[i%len(platforms)],
			Arch:       "x86_64",
			ReasonCode: reasons[i%len(reasons)],
			Symbols:    []string{"Engine::Tick", "Physics::Step", "Render::DrawFrame", "Audio::Mix", "Net::Poll", "main"},
		}
	}
	fields := append([]adminField[crashRecord](nil), adminCrashes.fields...)
	fields = append(fields, adminField[crashRecord]{
		Key: "version", Name: "Version", Value: func(r crashRecord) string { return r.AppVersion },
	})
	text := func(r crashRecord) []string {
		all := []string{r.ID}
		for _, field := range fields {
			all = append(all, field.Value(r))
		}
		all = append(all, r.Symbols...)
		return all
	}

	b.Run("FieldFilter", func(b *testing.B) {
		scratch := make([]crashRecord, len(records))
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			copy(scratch, records)
			filtered := filterRows(scratch, "platform:linux reason:segfault", text, fields)
			if len(filtered) == 0 {
				b.Fatal("empty")
			}
		}
	})

	b.Run("MixedFilter", func(b *testing.B) {
		scratch := make([]crashRecord, len(records))
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			copy(scratch, records)
			filtered := filterRows(scratch, "platform:linux render", text, fields)
			if len(filtered) == 0 {
				b.Fatal("empty")
			}
		}
	})

	b.Run("Summarize", func(b *testing.B) {
		times := make([]time.Time, len(records))
		for i := range records {
			times[i] = records[i].ServerTime
		}
		req := httptest.NewRequest(http.MethodGet, "/admin/crash", nil)
		page := adminPageData{
			Section: adminSection{collection: crashCollection, Path: "/admin/crash"},
			Query:   newAdminQuery(req),
			Now:     now,
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			summary := summarize(page, records, times, fields, adminCrashes.measure)
			if summary.Total != len(records) {
				b.Fatal("wrong total")
			}
		}
	})
}

func BenchmarkConcurrentMixedTraffic(b *testing.B) {
	setupBenchProxy(b)
	handler, _ := newBenchHTTPStack(b, nil)
	lobbyPayload := []byte(`{"client_version":"0.11.0","compatibility_id":"antistatic-v1","port":45860,"local_ips":["192.168.1.2"]}`)

	// Pre-create 16 lobbies with one member each so concurrent goroutines refresh distinct lobbies + hit /health + /events.
	const numLobbies = 16
	tokens := make([]string, numLobbies)
	ips := make([]string, numLobbies)
	for i := range numLobbies {
		ips[i] = fmt.Sprintf("198.51.100.%d", 10+i)
		req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("%s/lobbies/PAR%02d", apiPrefix, i), bytes.NewReader(lobbyPayload))
		req.RemoteAddr = "127.0.0.1:40000"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", ips[i])
		req.Header.Set("X-Forwarded-Proto", "https")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("seed lobby %d status = %d", i, rec.Code)
		}
		var resp lobbyResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			b.Fatal(err)
		}
		tokens[i] = resp.Token
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var rw benchResponseWriter
		n := 0
		for pb.Next() {
			n++
			rw.reset()
			switch n % 10 {
			case 0:
				req := newBenchRequest(http.MethodGet, "/health", nil, "127.0.0.1:40000", http.Header{})
				handler.ServeHTTP(&rw, req)
			case 1:
				req := newBenchRequest(http.MethodGet, "/events", nil, "127.0.0.1:40000", http.Header{"X-Forwarded-For": {"198.51.100.200"}})
				handler.ServeHTTP(&rw, req)
			default:
				idx := n % numLobbies
				headers := http.Header{
					"Content-Type":      {"application/json"},
					"Authorization":     {"Bearer " + tokens[idx]},
					"X-Forwarded-For":   {ips[idx]},
					"X-Forwarded-Proto": {"https"},
				}
				req := newBenchRequest(http.MethodPut, fmt.Sprintf("%s/lobbies/PAR%02d", apiPrefix, idx), lobbyPayload, "127.0.0.1:40000", headers)
				handler.ServeHTTP(&rw, req)
			}
			if rw.code != http.StatusOK {
				b.Errorf("status = %d", rw.code)
				return
			}
		}
	})
}
