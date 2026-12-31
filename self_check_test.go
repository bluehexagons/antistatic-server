package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSelfCheckPlaysOnARealServerAndLeavesNothingBehind(t *testing.T) {
	oldTrust, oldRanges := trustProxy, trustedProxyRanges
	t.Cleanup(func() { trustProxy, trustedProxyRanges = oldTrust, oldRanges })
	if err := setTrustedProxyCIDRs("127.0.0.1/32,::1/128"); err != nil {
		t.Fatal(err)
	}
	for _, trustProxy = range []bool{false, true} {
		handler, lobby := newTestService(t)
		server := httptest.NewServer(handler)
		defer server.Close()
		if err := checkServer(t.Context(), server.URL+"/", lobby.Config); err != nil {
			t.Fatalf("behind a trusted proxy %v: %v", trustProxy, err)
		}
		if len(lobby.Lobbies) != 0 || len(lobby.Tickets) != 0 {
			t.Errorf("left %d lobbies and %d tickets", len(lobby.Lobbies), len(lobby.Tickets))
		}
	}
}

func TestSelfCheckNamesWhatFailed(t *testing.T) {
	for _, test := range []struct{ name, path, body, want string }{
		{"lobbies", "/lobbies/", "", "lobby: PUT answered 503"},
		{"matchmaking", "/matchmaking/", "", "Quick Play: PUT answered 503"},
		{"no match", "/matchmaking/", `{"status":"waiting","token":"x"}`, "Quick Play: two players were waiting and waiting"},
		{"codes", `"queue":"code"`, "", "Match by Code: PUT answered 503"},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler, lobby := newTestService(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if !strings.Contains(r.URL.Path+string(body), test.path) {
					r.Body = io.NopCloser(strings.NewReader(string(body)))
					handler.ServeHTTP(w, r)
				} else if test.body == "" {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				} else {
					_, _ = io.WriteString(w, test.body)
				}
			}))
			defer server.Close()
			if err := checkServer(t.Context(), server.URL, lobby.Config); err == nil || !strings.HasPrefix(err.Error(), test.want) {
				t.Errorf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestSelfCheckRefusesOtherAddresses(t *testing.T) {
	for _, address := range []string{"", "127.0.0.1:8080", "ftp://127.0.0.1", "http://127.0.0.1/admin", "http://a:b@127.0.0.1"} {
		if err := checkServer(t.Context(), address, DefaultConfig()); err == nil || !strings.Contains(err.Error(), "-check needs") {
			t.Errorf("%q: %v", address, err)
		}
	}
}
