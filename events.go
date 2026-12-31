package main

import (
	"fmt"
	"net/http"
	"sync/atomic"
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

var emptyRecurringEvents = []recurringQueueEvent{}

type cachedRecurringEvents struct {
	defs       []QueueEventConfig
	validFrom  time.Time
	validUntil time.Time
	events     []recurringQueueEvent
}

// eventsCache reuses computed recurring-event slices until the next scheduled
// start or end boundary, avoiding per-request date arithmetic and allocations.
type eventsCache struct {
	entry atomic.Pointer[cachedRecurringEvents]
}

func (c *eventsCache) get(defs []QueueEventConfig, now time.Time) []recurringQueueEvent {
	if len(defs) == 0 {
		return emptyRecurringEvents
	}
	// Strip any monotonic clock reading so wall-clock steps (e.g. NTP) are
	// compared consistently against UTC schedule boundaries.
	nowUTC := now.UTC().Round(0)
	if cached := c.entry.Load(); cached != nil &&
		len(cached.defs) == len(defs) &&
		&cached.defs[0] == &defs[0] &&
		!nowUTC.Before(cached.validFrom) &&
		nowUTC.Before(cached.validUntil) {
		return cached.events
	}
	events := recurringQueueEvents(defs, nowUTC)
	var validUntil time.Time
	for _, event := range events {
		change := event.StartsAtUTC
		if event.Active {
			change = event.EndsAtUTC
		}
		if validUntil.IsZero() || change.Before(validUntil) {
			validUntil = change
		}
	}
	c.entry.Store(&cachedRecurringEvents{
		defs:       defs,
		validFrom:  nowUTC,
		validUntil: validUntil,
		events:     events,
	})
	return events
}

func nextRecurringEvent(def QueueEventConfig, now time.Time) recurringQueueEvent {
	now = now.UTC()
	date := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	duration := def.Duration.Duration()
	startOffset := time.Duration(def.StartHourUTC)*time.Hour + time.Duration(def.StartMinuteUTC)*time.Minute
	todayDay := int(date.Weekday())
	targetDay := int(def.Weekday.Weekday())

	// A recurring event may start late on the previous UTC day and remain
	// active after midnight. Durations are capped at 24 hours, so checking
	// yesterday (when its weekday matches) before today/next week is exact.
	var start time.Time
	if (todayDay+6)%7 == targetDay {
		candidate := date.Add(-24*time.Hour + startOffset)
		if !now.Before(candidate) && now.Before(candidate.Add(duration)) {
			start = candidate
		} else {
			start = candidate.Add(7 * 24 * time.Hour)
		}
	} else {
		daysAhead := (targetDay - todayDay + 7) % 7
		candidate := date.Add(time.Duration(daysAhead)*24*time.Hour + startOffset)
		if daysAhead == 0 && !now.Before(candidate.Add(duration)) {
			start = candidate.Add(7 * 24 * time.Hour)
		} else {
			start = candidate
		}
	}
	end := start.Add(duration)
	return recurringQueueEvent{
		ID:              def.ID,
		Name:            def.Name,
		Region:          def.Region,
		Weekday:         def.Weekday.Weekday().String(),
		StartHourUTC:    def.StartHourUTC,
		StartMinuteUTC:  def.StartMinuteUTC,
		DurationMinutes: int(duration / time.Minute),
		Active:          !now.Before(start) && now.Before(end),
		StartsAtUTC:     start,
		EndsAtUTC:       end,
	}
}

func recurringQueueEvents(definitions []QueueEventConfig, now time.Time) []recurringQueueEvent {
	events := make([]recurringQueueEvent, len(definitions))
	for i, def := range definitions {
		events[i] = nextRecurringEvent(def, now)
	}
	return events
}

func eventsHandler(definitions []QueueEventConfig) http.HandlerFunc {
	var cache eventsCache
	return func(w http.ResponseWriter, r *http.Request) {
		if !publicReadMethod(w, r) {
			return
		}
		now := time.Now()
		events := cache.get(definitions, now)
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
		_ = writeJSONResponse(w, http.StatusOK, headerJSONUTF8, eventsResponse{Events: events}, false)
	}
}
