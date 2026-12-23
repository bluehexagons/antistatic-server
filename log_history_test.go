package main

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestLogHistoryKeepsProblemsThroughNoise(t *testing.T) {
	history := &logHistory{}
	logger := slog.New(slog.NewJSONHandler(history, nil))
	logger.Error("Storage failed", "error", errors.New("disk full"), "attempts", 2)
	logger.Error("http: panic serving [address]: boom\ngoroutine 7 [running]:\nmain.go:1")
	for range maxLogEntries * 2 {
		logger.Info("http: TLS handshake error from [address]: EOF")
	}
	logger.Info(strings.Repeat("é", maxLogTextLength))
	if n, err := history.Write([]byte("not JSON\n")); n != 9 || err != nil {
		t.Errorf("unreadable line = %d, %v; it must not stop the real log", n, err)
	}

	all, problems := history.latest(false), history.latest(true)
	if len(all) != maxLogEntries+2 || len(problems) != 2 {
		t.Fatalf("kept %d entries and %d problems, want %d and 2", len(all), len(problems), maxLogEntries+2)
	}
	if newest := all[0].Message; len(newest) > maxLogTextLength+len("…") || !strings.HasSuffix(newest, "é…") {
		t.Errorf("long message kept %d bytes ending in %q", len(newest), newest[len(newest)-6:])
	}
	if panicked := problems[0]; panicked.Summary() != "http: panic serving [address]: boom" || !strings.HasPrefix(panicked.Trace(), "goroutine 7") {
		t.Errorf("latest problem = %+v", panicked)
	}
	first := problems[1]
	if first.Message != "Storage failed" || first.Level != slog.LevelError || time.Since(first.Time) > time.Minute ||
		len(first.Details) != 2 || first.Details[0] != (logDetail{"attempts", "2"}) || first.Details[1] != (logDetail{"error", "disk full"}) {
		t.Errorf("first problem = %+v", first)
	}
}

func TestAdminShowsLogAndOverview(t *testing.T) {
	history := &logHistory{}
	logger := slog.New(slog.NewJSONHandler(history, nil))
	logger.Info("HTTP listening", "addr", "[::]:80")
	logger.Warn("Reports <dropped>", "count", 3)
	config := applicationConfig{AdminUsername: "operator", AdminPassword: "password", Game: DefaultConfig(), Log: history}
	lobby := newLobbyHandler(config.Game)
	if _, err := lobby.checkInToLobby("SECRETKEY", "198.51.100.10", "", lobbyCheckInBody{Port: 45860}); err != nil {
		t.Fatal(err)
	}
	admin := newAdminHandler(config, lobby)

	for target, texts := range map[string]struct{ want, hidden []string }{
		"/admin/": {
			[]string{"Version " + serverVersion, "Players in lobbies</a></dt><dd>1<", "Reports &lt;dropped&gt;", "storage is unavailable"},
			[]string{"HTTP listening", "SECRETKEY", "198.51.100.10", "<dropped>"},
		},
		"/admin/health":             {[]string{"Version " + serverVersion, "<td>Lobbies</td>", "10,000"}, []string{"SECRETKEY"}},
		"/admin/log":                {[]string{"HTTP listening", "<span>addr</span> [::]:80", `<span class="tag warn">WARN</span>`, "<span>count</span> 3"}, []string{"<dropped>"}},
		"/admin/log?q=warn+count+3": {[]string{"Reports &lt;dropped&gt;", "1 entry matching"}, []string{"HTTP listening"}},
		"/admin/log?level=problems": {[]string{"Reports &lt;dropped&gt;"}, []string{"HTTP listening"}},
	} {
		page := adminPage(admin, target)
		body := page.Body.String()
		if page.Code != http.StatusOK {
			t.Fatalf("%s = %d: %s", target, page.Code, body)
		}
		for _, text := range texts.want {
			if !strings.Contains(body, text) {
				t.Errorf("%s is missing %q", target, text)
			}
		}
		for _, text := range texts.hidden {
			if strings.Contains(body, text) {
				t.Errorf("%s shows %q", target, text)
			}
		}
	}
	if got := adminPage(admin, "/admin/log?level=debug").Code; got != http.StatusBadRequest {
		t.Errorf("unknown level = %d, want 400", got)
	}
}
