package main

import (
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPrimaryDeploymentOwnsSTUNAndChecksItself(t *testing.T) {
	raw, err := os.ReadFile("basaltwater.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Components []struct {
			Exec         string
			ReleaseCheck string `json:"release_check"`
			PublicUDP    []struct {
				Port     int
				Hostname string
			} `json:"public_udp"`
		}
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Components) != 1 || len(manifest.Components[0].PublicUDP) != 1 {
		t.Fatal("expected one server with one public UDP listener")
	}
	service := manifest.Components[0]
	udp := service.PublicUDP[0]
	args := strings.Fields(service.Exec)
	i := slices.Index(args, "-stun-port")
	if udp.Hostname != "stun.antistaticgame.com" || udp.Port != 3478 ||
		i < 0 || i+1 >= len(args) || args[i+1] != "{{udp_"+strconv.Itoa(udp.Port)+"}}" {
		t.Fatalf("STUN listener and firewall declaration disagree: %+v", service)
	}
	check := strings.Fields(service.ReleaseCheck)
	if len(check) != 3 || check[0] != args[0] || check[1] != "-check" || check[2] != "http://127.0.0.1:{{port}}" {
		t.Errorf("each release must check itself before it serves players: %q", service.ReleaseCheck)
	}
}

func TestListenerStartupFailures(t *testing.T) {
	oldHost, oldPort, oldSTUNHost, oldSTUNPort := host, port, stunHost, stunPort
	oldTLS, oldCert, oldNoHTTP := useTLS, tlsCert, noHTTP
	t.Cleanup(func() {
		host, port, stunHost, stunPort = oldHost, oldPort, oldSTUNHost, oldSTUNPort
		useTLS, tlsCert, noHTTP = oldTLS, oldCert, oldNoHTTP
	})
	host, stunHost = "127.0.0.1", "127.0.0.1"
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP(stunHost)})
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	check := func(want string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if err := serve(ctx, http.NotFoundHandler(), nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("serve returned %v, want %q", err, want)
		}
	}
	port = tcp.Addr().(*net.TCPAddr).Port
	check("HTTP listen")
	port = 0
	stunPort = udp.LocalAddr().(*net.UDPAddr).Port
	check("STUN listen")
	check("start the others with -stun-port 0")
	stunPort = 0
	useTLS, tlsCert = true, t.TempDir()+"/missing.crt"
	check("load TLS key pair")
	useTLS, noHTTP = false, true
	check("no listeners enabled")
}

type logRecord struct {
	Level, Msg, Addr, Error string
	Failures                int
}

// logSink collects the structured log in place of the process's logger.
type logSink struct {
	mu      sync.Mutex
	records []logRecord
}

func captureLog(t *testing.T) *logSink {
	t.Helper()
	logger, output, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(logger)
		log.SetOutput(output)
		log.SetFlags(flags)
	})
	sink := &logSink{}
	slog.SetDefault(slog.New(slog.NewJSONHandler(sink, nil)))
	return sink
}

func (s *logSink) Write(line []byte) (int, error) {
	var record logRecord
	if err := json.Unmarshal(line, &record); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, record)
	return len(line), nil
}

// await returns the first record whose message starts with prefix.
func (s *logSink) await(t *testing.T, prefix string) logRecord {
	t.Helper()
	var found logRecord
	waitForTestCondition(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		i := slices.IndexFunc(s.records, func(record logRecord) bool { return strings.HasPrefix(record.Msg, prefix) })
		if i >= 0 {
			found = s.records[i]
		}
		return i >= 0
	})
	return found
}

// startServer serves a handler over HTTP on a free port until ctx ends, then
// reports the result of serve.
func startServer(t *testing.T, ctx context.Context, handler http.Handler) (string, *logSink, <-chan error) {
	t.Helper()
	oldHost, oldPort := host, port
	host, port = "127.0.0.1", 0
	ctx, cancel := context.WithCancel(ctx)
	logs := captureLog(t)
	stopped := make(chan error, 1)
	var running sync.WaitGroup
	running.Go(func() { stopped <- serve(ctx, handler, nil) })
	t.Cleanup(func() {
		cancel()
		running.Wait()
		host, port = oldHost, oldPort
	})
	return "http://" + logs.await(t, "HTTP listening").Addr, logs, stopped
}

// The deployment starts a replacement only after this process exits, so a
// parked long poll must not hold up shutdown.
func TestServeShutdownReleasesParkedPolls(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	limiter := newRateLimiter(1000, 1000, time.Minute)
	defer limiter.Stop()
	lobby := newLobbyHandler(DefaultConfig())
	lobby.stopping = ctx.Done()
	origin, _, stopped := startServer(t, ctx, newHTTPHandler(lobby, limiter, &lobby.Metrics.traffic))

	type result struct {
		status string
		err    error
	}
	polled := make(chan result, 1)
	go func() {
		const body = `{"client_version":"1.0.0","compatibility_id":"antistatic-v1","queue":"default","port":45860,"metadata":{"character":"Carbon"}}`
		request, _ := http.NewRequest(http.MethodPut, origin+apiPrefix+"/matchmaking/TicketA?wait=10", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			polled <- result{err: err}
			return
		}
		defer response.Body.Close()
		var ticket matchmakingResponse
		err = json.NewDecoder(response.Body).Decode(&ticket)
		polled <- result{ticket.Status, err}
	}()
	waitForTestCondition(t, func() bool { return lobby.healthResponse().TicketCount == 1 })

	cancel()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown waited for a parked long poll")
	}
	if got := <-polled; got.err != nil || got.status != "waiting" {
		t.Fatalf("parked poll ended with %q, %v; want its waiting ticket", got.status, got.err)
	}
}

func TestServeBoundsRequestHeaders(t *testing.T) {
	// Shutdown would otherwise wait out net/http's pause after it sends a 431.
	oldTimeout := shutdownTimeout
	t.Cleanup(func() { shutdownTimeout = oldTimeout })
	shutdownTimeout = 0
	origin, _, _ := startServer(t, t.Context(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for size, want := range map[int]int{
		maxHeaderBytes / 2: http.StatusNoContent,
		maxHeaderBytes * 2: http.StatusRequestHeaderFieldsTooLarge,
	} {
		request, err := http.NewRequest(http.MethodGet, origin, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("X-Padding", strings.Repeat("a", size))
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != want {
			t.Errorf("%d-byte header returned %d, want %d", size, response.StatusCode, want)
		}
	}
}

func TestServerLogOmitsPeerAddresses(t *testing.T) {
	origin, logs, _ := startServer(t, t.Context(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("handler failed")
	}))
	if response, err := http.Get(origin); err == nil {
		response.Body.Close()
		t.Fatalf("panicking handler returned %d", response.StatusCode)
	}
	record := logs.await(t, "http: panic serving")
	if want := "http: panic serving [address]: handler failed"; record.Level != "ERROR" || !strings.HasPrefix(record.Msg, want) {
		t.Errorf("panic logged at %s as %q, want ERROR %q", record.Level, record.Msg, want)
	}

	logger := log.New(httpErrorLog{}, "", 0)
	for message, want := range map[string]string{
		"http: TLS handshake error from 203.0.113.7:51514: EOF":                                                       "http: TLS handshake error from [address]: EOF",
		"http2: server connection error from [2001:db8::7]:443: read tcp [::1]:443->[2001:db8::7]:51514: i/o timeout": "http2: server connection error from [address]: read tcp [address]->[address]: i/o timeout",
		"http2: panic serving [fe80::7%eth0]:51514: boom":                                                             "http2: panic serving [address]: boom",
		"http: Accept error: accept tcp [::]:80: too many open files; retrying in 5ms":                                "http: Accept error: accept tcp [address]: too many open files; retrying in 5ms",
	} {
		logger.Print(message)
		logs.await(t, want)
	}
}
