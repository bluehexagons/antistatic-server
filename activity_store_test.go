package main

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func openActivityService(t *testing.T, root string) *lobbyHandler {
	t.Helper()
	store, err := newReportStoreForFeatures(root, DefaultConfig().Features)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	lobby := newLobbyHandler(DefaultConfig())
	app, err := newApplicationHandler(applicationConfig{Game: DefaultConfig(), Store: store}, lobby)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return lobby
}

func TestActivitySurvivesRestart(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	yesterday := now.Add(-24 * time.Hour)
	expired := now.Add(-(activityBucketCount + 1) * time.Hour)

	first := openActivityService(t, root)
	first.Metrics.recordMatchmakingAttempt(expired)
	first.Metrics.recordMatchmakingAttempt(yesterday)
	first.Metrics.recordMatchmakingMatch(yesterday, 1500*time.Millisecond)
	first.Metrics.recordSearches(yesterday, true, 3*time.Second, time.Hour)
	first.Metrics.recordSearches(yesterday, false, 20*time.Second)
	first.Metrics.recordMatchmakingOutcome(yesterday, "match_connected")
	first.Metrics.recordMatchmakingOutcome(yesterday, "match_connect_failed")
	first.Metrics.recordMatchmakingOutcome(yesterday, "match_sim_desync")
	first.Metrics.recordQueueCancellation(yesterday)
	first.Metrics.recordQueueExpiration(yesterday)
	first.maintainAt(now)
	// Shutting down saves what the last maintenance did not.
	first.Metrics.recordMatchmakingAttempt(now)
	first.Stop()

	second := openActivityService(t, root)
	want, got := first.Metrics.recentActivity(now), second.Metrics.recentActivity(now)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("activity after restart = %+v, want %+v", got, want)
	}
	data, err := os.ReadFile(second.Store.activityPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), expired.UTC().Truncate(time.Hour).Format(time.RFC3339)) {
		t.Fatalf("expired hour was stored: %s", data)
	}
	// Counting goes on within the hour that was interrupted.
	second.Metrics.recordMatchmakingAttempt(now)
	hours := second.Metrics.recentActivity(now)
	if attempts := hours[len(hours)-1].Attempts; attempts != 2 {
		t.Fatalf("attempts this hour = %d, want 2", attempts)
	}
}

func TestUnusableActivityDoesNotPreventStartup(t *testing.T) {
	hour := time.Now().UTC().Truncate(time.Hour).Format(time.RFC3339)
	for name, contents := range map[string]string{
		"truncated":     `{"hours":[{"start":`,
		"too large":     strings.Repeat(" ", maxActivityFileBytes+1),
		"partial hour":  `{"hours":[{"start":"2026-12-31T10:20:00Z","attempts":1}]}`,
		"negative":      `{"hours":[{"start":"` + hour + `","attempts":-1}]}`,
		"missing start": `{"hours":[{"attempts":1}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := (&reportStore{root: root}).activityPath()
			if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			lobby := openActivityService(t, root)
			if lobby.Store.loadActivity(&lobby.Metrics) == nil {
				t.Fatal("unusable activity was accepted")
			}
			now := time.Now()
			lobby.Metrics.recordMatchmakingAttempt(now)
			lobby.maintainAt(now)
			restored := openActivityService(t, root)
			hours := restored.Metrics.recentActivity(now)
			if attempts := hours[len(hours)-1].Attempts; attempts != 1 {
				t.Fatalf("attempts = %d, want the new count to be stored", attempts)
			}
		})
	}
}

func TestActivityFromOtherVersionKeepsWhatFits(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	hour := now.UTC().Truncate(time.Hour).Format(time.RFC3339)
	contents := `{"wait_bounds_ms":[1000],"hours":[{"start":"` + hour +
		`","attempts":4,"matched_waits":[1,2],"unmatched_waits":[3,4],"reports":{"match_connected":2,"retired_event":9}}]}`
	if err := os.WriteFile((&reportStore{root: root}).activityPath(), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	hours := openActivityService(t, root).Metrics.recentActivity(now)
	got := hours[len(hours)-1]
	if got.Attempts != 4 || got.Matched.total()+got.Unmatched.total() != 0 || got.Reports[gameReportEventIndex("match_connected")] != 2 {
		t.Fatalf("restored hour = %+v", got)
	}
}

func TestFailedActivitySaveIsRetried(t *testing.T) {
	lobby := openActivityService(t, t.TempDir())
	now := time.Now()
	path := lobby.Store.activityPath()
	if err := os.Mkdir(path+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	// Removing the directory on failure would hide the problem from this test.
	if err := os.WriteFile(path+".tmp/keep", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	lobby.Metrics.recordMatchmakingAttempt(now)
	lobby.maintainAt(now)
	if err := os.RemoveAll(path + ".tmp"); err != nil {
		t.Fatal(err)
	}
	lobby.maintainAt(now.Add(tickInterval))
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("activity was saved before the retry was due: %v", err)
	}
	lobby.maintainAt(now.Add(activitySaveRetryInterval))
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("activity was not saved after the failure ended: %v", err)
	}
}
