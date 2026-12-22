package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPrimaryDeploymentOwnsSTUN(t *testing.T) {
	raw, err := os.ReadFile("basaltwater.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Components []struct {
			Exec      string
			PublicUDP []struct {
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

// The deployment starts a replacement only after this process exits, so a
// parked long poll must not hold up shutdown.
func TestServeShutdownReleasesParkedPolls(t *testing.T) {
	oldHost, oldPort := host, port
	t.Cleanup(func() { host, port = oldHost, oldPort })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host, port = "127.0.0.1", listener.Addr().(*net.TCPAddr).Port
	origin := "http://" + listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	limiter := newRateLimiter(1000, 1000, time.Minute)
	defer limiter.Stop()
	lobby := newLobbyHandler(DefaultConfig())
	lobby.stopping = ctx.Done()
	stopped := make(chan error, 1)
	go func() { stopped <- serve(ctx, newHTTPHandler(lobby, limiter), nil) }()

	type result struct {
		status string
		err    error
	}
	polled := make(chan result, 1)
	go func() {
		const body = `{"client_version":"1.0.0","compatibility_id":"antistatic-v1","queue":"default","port":45860,"metadata":{"character":"Carbon"}}`
		for {
			request, _ := http.NewRequest(http.MethodPut, origin+apiPrefix+"/matchmaking/TicketA?wait=10", strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			response, err := http.DefaultClient.Do(request)
			if dial, ok := errors.AsType[*net.OpError](err); ok && dial.Op == "dial" && ctx.Err() == nil {
				time.Sleep(time.Millisecond) // The listener is not up yet.
				continue
			}
			if err != nil {
				polled <- result{err: err}
				return
			}
			defer response.Body.Close()
			var ticket matchmakingResponse
			err = json.NewDecoder(response.Body).Decode(&ticket)
			polled <- result{ticket.Status, err}
			return
		}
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
