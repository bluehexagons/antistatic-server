package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

type recurringQueueEvent struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Region          string    `json:"region"`
	Weekday         string    `json:"weekday"`
	StartHourUTC    int       `json:"start_hour_utc"`
	StartMinuteUTC  int       `json:"start_minute_utc"`
	DurationMinutes int       `json:"duration_minutes"`
	Active          bool      `json:"active"`
	StartsAtUTC     time.Time `json:"starts_at_utc"`
	EndsAtUTC       time.Time `json:"ends_at_utc"`
}

type eventsResponse struct {
	Events []recurringQueueEvent `json:"events"`
}

func eventStartOnDate(def QueueEventConfig, date time.Time) time.Time {
	return time.Date(date.Year(), date.Month(), date.Day(), def.StartHourUTC, def.StartMinuteUTC, 0, 0, time.UTC)
}

func nextRecurringEvent(def QueueEventConfig, now time.Time) recurringQueueEvent {
	now = now.UTC()
	date := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	duration := def.Duration.Duration()
	var start time.Time
	// A recurring event may start late on the previous UTC day and remain
	// active after midnight. Durations are capped at 24 hours, so looking back
	// one day is sufficient before searching for the next occurrence.
	for offset := -1; offset <= 7; offset++ {
		candidateDate := date.AddDate(0, 0, offset)
		if candidateDate.Weekday() != def.Weekday.Weekday() {
			continue
		}
		candidate := eventStartOnDate(def, candidateDate)
		end := candidate.Add(duration)
		if (now.Equal(candidate) || now.After(candidate)) && now.Before(end) {
			start = candidate
			break
		}
		if candidate.After(now) {
			start = candidate
			break
		}
	}
	if start.IsZero() {
		start = eventStartOnDate(def, date.AddDate(0, 0, 7))
	}
	return recurringQueueEvent{
		ID:              def.ID,
		Name:            def.Name,
		Region:          def.Region,
		Weekday:         def.Weekday.Weekday().String(),
		StartHourUTC:    def.StartHourUTC,
		StartMinuteUTC:  def.StartMinuteUTC,
		DurationMinutes: int(duration / time.Minute),
		Active:          !now.Before(start) && now.Before(start.Add(duration)),
		StartsAtUTC:     start,
		EndsAtUTC:       start.Add(duration),
	}
}

func recurringQueueEvents(definitions []QueueEventConfig, now time.Time) []recurringQueueEvent {
	events := make([]recurringQueueEvent, 0, len(definitions))
	for _, def := range definitions {
		events = append(events, nextRecurringEvent(def, now))
	}
	return events
}

func eventsHandler(definitions []QueueEventConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !publicReadMethod(w, r) {
			return
		}
		now := time.Now()
		events := recurringQueueEvents(definitions, now)
		// Never cache the active flag across a start or end boundary.
		maxAge := 5 * time.Minute
		for _, event := range events {
			change := event.StartsAtUTC
			if event.Active {
				change = event.EndsAtUTC
			}
			maxAge = min(maxAge, change.Sub(now))
		}
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", max(0, maxAge/time.Second)))
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(eventsResponse{Events: events})
	}
}
