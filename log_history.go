package main

import (
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

const maxLogEntries = 250
const maxLogTextLength = 4 << 10

// logHistory keeps the end of the structured log for the admin pages. It is a
// writer that takes one JSON line at a time, as slog's handler sends them.
type logHistory struct {
	mu       sync.Mutex
	routine  []logEntry // Oldest first.
	problems []logEntry // Warnings and errors, kept apart from the noise of scanners.
}

type logEntry struct {
	Time    time.Time
	Level   slog.Level
	Message string
	Details []logDetail
}

type logDetail struct {
	Name, Value string
}

// Problem reports whether an entry is a warning or an error.
func (e logEntry) Problem() bool {
	return e.Level >= slog.LevelWarn
}

// Summary is the first line of the message. A panic has a stack trace after it.
func (e logEntry) Summary() string {
	summary, _, _ := strings.Cut(e.Message, "\n")
	return summary
}

func (e logEntry) Trace() string {
	_, trace, _ := strings.Cut(e.Message, "\n")
	return trace
}

func (h *logHistory) Write(line []byte) (int, error) {
	var record struct {
		Time  time.Time
		Level slog.Level
		Msg   string
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(line, &record) != nil || json.Unmarshal(line, &fields) != nil {
		return len(line), nil // The log itself matters more than this copy.
	}
	entry := logEntry{Time: record.Time, Level: record.Level, Message: boundedLogText(record.Msg)}
	for name, value := range fields {
		if name == slog.TimeKey || name == slog.LevelKey || name == slog.MessageKey {
			continue
		}
		var text string
		if json.Unmarshal(value, &text) != nil {
			text = string(value)
		}
		entry.Details = append(entry.Details, logDetail{name, boundedLogText(text)})
	}
	slices.SortFunc(entry.Details, func(a, b logDetail) int { return strings.Compare(a.Name, b.Name) })

	h.mu.Lock()
	defer h.mu.Unlock()
	entries := &h.routine
	if entry.Problem() {
		entries = &h.problems
	}
	if len(*entries) >= maxLogEntries {
		*entries = slices.Delete(*entries, 0, 1)
	}
	*entries = append(*entries, entry)
	return len(line), nil
}

func boundedLogText(text string) string {
	if len(text) <= maxLogTextLength {
		return text
	}
	return strings.ToValidUTF8(text[:maxLogTextLength], "") + "…"
}

// latest returns the kept entries, newest first.
func (h *logHistory) latest(problemsOnly bool) []logEntry {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	entries := slices.Clone(h.problems)
	if !problemsOnly {
		entries = append(entries, h.routine...)
	}
	h.mu.Unlock()
	slices.SortStableFunc(entries, func(a, b logEntry) int { return a.Time.Compare(b.Time) })
	slices.Reverse(entries)
	return entries
}
