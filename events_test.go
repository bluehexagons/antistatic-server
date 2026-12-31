package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

func TestRecurringQueueEventsUseStableUTCSchedule(t *testing.T) {
	now := time.Date(2026, time.July, 18, 21, 30, 0, 0, time.UTC) // Saturday
	events := recurringQueueEvents(DefaultConfig().Events, now)
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2", len(events))
	}
	if !events[0].Active || !events[0].StartsAtUTC.Equal(time.Date(2026, time.July, 18, 21, 0, 0, 0, time.UTC)) {
		t.Fatalf("Americas event = %#v, want active Saturday 21:00 UTC", events[0])
	}
	if events[1].Active || !events[1].StartsAtUTC.Equal(time.Date(2026, time.July, 19, 18, 0, 0, 0, time.UTC)) {
		t.Fatalf("Eurasia event = %#v, want next Sunday 18:00 UTC", events[1])
	}

	after := recurringQueueEvents(DefaultConfig().Events, time.Date(2026, time.July, 18, 22, 0, 0, 0, time.UTC))
	if after[0].Active || !after[0].StartsAtUTC.Equal(time.Date(2026, time.July, 25, 21, 0, 0, 0, time.UTC)) {
		t.Fatalf("event after end = %#v, want next Saturday", after[0])
	}
}

func TestRecurringQueueEventRemainsActiveAcrossUTCMidnight(t *testing.T) {
	definition := QueueEventConfig{
		ID: "late-saturday", Name: "Late Saturday", Region: "global",
		Weekday: ConfigWeekday(time.Saturday), StartHourUTC: 23, StartMinuteUTC: 30,
		Duration: ConfigDuration(2 * time.Hour),
	}
	now := time.Date(2026, time.July, 19, 0, 30, 0, 0, time.UTC) // Sunday

	event := nextRecurringEvent(definition, now)
	wantStart := time.Date(2026, time.July, 18, 23, 30, 0, 0, time.UTC)
	if !event.Active || !event.StartsAtUTC.Equal(wantStart) || !event.EndsAtUTC.Equal(wantStart.Add(2*time.Hour)) {
		t.Fatalf("cross-midnight event = %#v, want active occurrence starting %v", event, wantStart)
	}
}

func TestEventsHandler(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/events", nil)
	eventsHandler(DefaultConfig().Events)(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("events response = status %d, want 200", rec.Code)
	}
	var response eventsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode events response: %v", err)
	}
	if len(response.Events) != 2 {
		t.Fatalf("events response = %#v, want two events", response.Events)
	}
}

func TestEventsCacheExpiresAtTransition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		start := now.Truncate(time.Minute).Add(time.Minute)
		event := QueueEventConfig{
			Weekday: ConfigWeekday(start.Weekday()), StartHourUTC: start.Hour(),
			StartMinuteUTC: start.Minute(), Duration: ConfigDuration(time.Minute),
		}
		handler := eventsHandler([]QueueEventConfig{event})
		check := func(want string) {
			t.Helper()
			rec := httptest.NewRecorder()
			handler(rec, httptest.NewRequest(http.MethodGet, "/events", nil))
			if got := rec.Header().Get("Cache-Control"); got != want {
				t.Errorf("Cache-Control at %v = %q, want %q", time.Now(), got, want)
			}
		}
		time.Sleep(start.Sub(now) - 500*time.Millisecond)
		check("public, max-age=0")
		time.Sleep(500 * time.Millisecond)
		check("public, max-age=60")
		time.Sleep(time.Minute)
		check("public, max-age=300")
	})
}

func TestNextRecurringEventMatchesCalendarScan(t *testing.T) {
	reference := func(def QueueEventConfig, now time.Time) recurringQueueEvent {
		now = now.UTC()
		date := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		duration := def.Duration.Duration()
		var start time.Time
		for offset := -1; offset <= 7; offset++ {
			candidateDate := date.AddDate(0, 0, offset)
			if candidateDate.Weekday() != def.Weekday.Weekday() {
				continue
			}
			candidate := time.Date(candidateDate.Year(), candidateDate.Month(), candidateDate.Day(), def.StartHourUTC, def.StartMinuteUTC, 0, 0, time.UTC)
			end := candidate.Add(duration)
			if !now.Before(candidate) && now.Before(end) {
				start = candidate
				break
			}
			if candidate.After(now) {
				start = candidate
				break
			}
		}
		return recurringQueueEvent{
			ID: def.ID, Name: def.Name, Region: def.Region,
			Weekday: def.Weekday.Weekday().String(), StartHourUTC: def.StartHourUTC,
			StartMinuteUTC: def.StartMinuteUTC, DurationMinutes: int(duration / time.Minute),
			Active:      !now.Before(start) && now.Before(start.Add(duration)),
			StartsAtUTC: start, EndsAtUTC: start.Add(duration),
		}
	}

	anchors := []time.Time{
		time.Date(2024, time.February, 28, 0, 0, 0, 0, time.UTC), // Leap day boundary.
		time.Date(2026, time.December, 30, 0, 0, 0, 0, time.UTC), // Year boundary.
	}
	for _, anchor := range anchors {
		for weekday := time.Sunday; weekday <= time.Saturday; weekday++ {
			for _, startHour := range []int{0, 12, 23} {
				for _, dur := range []time.Duration{time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour} {
					def := QueueEventConfig{
						ID: "ev", Name: "Ev", Region: "R",
						Weekday: ConfigWeekday(weekday), StartHourUTC: startHour, StartMinuteUTC: 30,
						Duration: ConfigDuration(dur),
					}
					if startHour == 0 {
						def.StartMinuteUTC = 0
					}
					for dayOffset := range 7 {
						for _, hour := range []int{0, 1, 12, 22, 23} {
							now := anchor.AddDate(0, 0, dayOffset).Add(time.Duration(hour)*time.Hour + 30*time.Minute)
							got := nextRecurringEvent(def, now)
							want := reference(def, now)
							if got != want {
								t.Fatalf("def=%+v now=%v: got=%+v want=%+v", def, now, got, want)
							}
						}
					}
				}
			}
		}
	}
}

func TestEventsCacheHandlesBoundariesAndPastTimestamps(t *testing.T) {
	var cache eventsCache
	defs := DefaultConfig().Events
	before := time.Date(2026, time.July, 18, 20, 59, 59, 0, time.UTC)
	atStart := time.Date(2026, time.July, 18, 21, 0, 0, 0, time.UTC)
	atEnd := time.Date(2026, time.July, 18, 22, 0, 0, 0, time.UTC)

	if ev := cache.get(defs, before); ev[0].Active {
		t.Fatalf("before start = %+v, want inactive", ev[0])
	}
	if ev := cache.get(defs, atStart); !ev[0].Active {
		t.Fatalf("at start = %+v, want active", ev[0])
	}
	if ev := cache.get(defs, before); ev[0].Active {
		t.Fatalf("past timestamp = %+v, want inactive", ev[0])
	}
	if ev := cache.get(defs, atEnd); ev[0].Active {
		t.Fatalf("at end = %+v, want inactive", ev[0])
	}

	// Verify monotonic clock is stripped when caching: validFrom must have no
	// monotonic reading so wall-clock steps backward invalidate the cache.
	live := time.Now()
	_ = cache.get(defs, live)
	if stored := cache.entry.Load(); stored == nil || stored.validFrom.String() != live.UTC().Round(0).String() {
		t.Fatalf("cached validFrom retained monotonic reading or wrong time: %+v", stored)
	}
}
