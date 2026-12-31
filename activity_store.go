package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	activityFileName          = "activity.json"
	maxActivityFileBytes      = 1 << 20
	activitySaveRetryInterval = 5 * time.Minute
)

// storedActivity is the matchmaking activity in the data directory, so that
// updating the server does not erase the history the admin pages show. Like the
// totals in memory, it says nothing about any player or queue.
type storedActivity struct {
	WaitBoundsMs []int64              `json:"wait_bounds_ms"`
	Hours        []storedActivityHour `json:"hours"`
}

type storedActivityHour struct {
	Start              time.Time        `json:"start"`
	Attempts           int64            `json:"attempts,omitempty"`
	Matches            int64            `json:"matches,omitempty"`
	MatchWaitTotalMs   int64            `json:"match_wait_total_ms,omitempty"`
	MatchSuccesses     int64            `json:"match_successes,omitempty"`
	MatchFailures      int64            `json:"match_failures,omitempty"`
	QueueCancellations int64            `json:"queue_cancellations,omitempty"`
	QueueExpirations   int64            `json:"queue_expirations,omitempty"`
	MatchedWaits       []int64          `json:"matched_waits"`
	UnmatchedWaits     []int64          `json:"unmatched_waits"`
	Reports            map[string]int64 `json:"reports,omitempty"`
}

func queueWaitBoundsMs() []int64 {
	bounds := make([]int64, len(queueWaitBounds))
	for i, bound := range queueWaitBounds {
		bounds[i] = bound.Milliseconds()
	}
	return bounds
}

func (b *activityBucket) stored() storedActivityHour {
	hour := storedActivityHour{
		Start: b.Start, Attempts: b.Attempts, Matches: b.Matches, MatchWaitTotalMs: b.MatchWaitTotal,
		MatchSuccesses: b.MatchSuccesses, MatchFailures: b.MatchFailures,
		QueueCancellations: b.QueueCancellations, QueueExpirations: b.QueueExpirations,
		MatchedWaits: slices.Clone(b.Matched[:]), UnmatchedWaits: slices.Clone(b.Unmatched[:]),
		Reports: make(map[string]int64),
	}
	for i, count := range b.Reports {
		if count > 0 {
			hour.Reports[gameReportEvents[i]] = count
		}
	}
	return hour
}

// bucket reverses stored. Queue times that another version sorted into different
// ranges are left out, as are reports that this version does not know.
func (hour *storedActivityHour) bucket(sameBounds bool) (activityBucket, error) {
	b := activityBucket{
		Start: hour.Start.UTC(), Attempts: hour.Attempts, Matches: hour.Matches, MatchWaitTotal: hour.MatchWaitTotalMs,
		MatchSuccesses: hour.MatchSuccesses, MatchFailures: hour.MatchFailures,
		QueueCancellations: hour.QueueCancellations, QueueExpirations: hour.QueueExpirations,
	}
	if sameBounds {
		if len(hour.MatchedWaits) != len(b.Matched) || len(hour.UnmatchedWaits) != len(b.Unmatched) {
			return b, errors.New("queue times do not fit their ranges")
		}
		copy(b.Matched[:], hour.MatchedWaits)
		copy(b.Unmatched[:], hour.UnmatchedWaits)
	}
	for event, count := range hour.Reports {
		if index := gameReportEventIndex(event); index >= 0 {
			b.Reports[index] = count
		}
	}
	counts := slices.Concat([]int64{
		b.Attempts, b.Matches, b.MatchWaitTotal, b.MatchSuccesses, b.MatchFailures, b.QueueCancellations, b.QueueExpirations,
	}, b.Matched[:], b.Unmatched[:], b.Reports[:])
	if b.Start.IsZero() || !b.Start.Equal(b.Start.Truncate(activityBucketDuration)) || slices.Min(counts) < 0 {
		return b, errors.New("not an hour of activity")
	}
	return b, nil
}

func (s *reportStore) activityPath() string { return filepath.Join(s.root, activityFileName) }

// loadActivity restores the activity that saveActivity left. It must run before
// the server counts anything. Hours too old to show are never read back out.
func (s *reportStore) loadActivity(metrics *serverMetrics) error {
	file, err := os.Open(s.activityPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxActivityFileBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxActivityFileBytes {
		return fmt.Errorf("%s is larger than %d bytes", activityFileName, maxActivityFileBytes)
	}
	var stored storedActivity
	if err := json.Unmarshal(data, &stored); err != nil {
		return fmt.Errorf("decode %s: %w", activityFileName, err)
	}
	sameBounds := slices.Equal(stored.WaitBoundsMs, queueWaitBoundsMs())
	buckets := make([]activityBucket, len(stored.Hours))
	for i := range stored.Hours {
		if buckets[i], err = stored.Hours[i].bucket(sameBounds); err != nil {
			return fmt.Errorf("decode %s: hour %d: %w", activityFileName, i, err)
		}
	}
	metrics.activityMu.Lock()
	defer metrics.activityMu.Unlock()
	for _, bucket := range buckets {
		metrics.activity[metrics.activityIndex(bucket.Start)] = bucket
	}
	return nil
}

// saveActivity replaces the stored activity if anything was counted since the
// last time.
func (s *reportStore) saveActivity(metrics *serverMetrics, now time.Time) error {
	metrics.activityMu.Lock()
	if !metrics.activityUnsaved {
		metrics.activityMu.Unlock()
		return nil
	}
	metrics.activityUnsaved = false
	stored := storedActivity{WaitBoundsMs: queueWaitBoundsMs(), Hours: []storedActivityHour{}}
	oldest := now.UTC().Truncate(activityBucketDuration).Add(-(activityBucketCount - 1) * activityBucketDuration)
	for i := range metrics.activity {
		// Hours ahead of the clock stay: it may have been set back.
		if bucket := &metrics.activity[i]; !bucket.Start.IsZero() && !bucket.Start.Before(oldest) {
			stored.Hours = append(stored.Hours, bucket.stored())
		}
	}
	metrics.activityMu.Unlock()

	slices.SortFunc(stored.Hours, func(a, b storedActivityHour) int { return a.Start.Compare(b.Start) })
	data, err := json.Marshal(stored)
	if err == nil {
		err = replaceStoreFile(s.activityPath(), append(data, '\n'))
	}
	if err != nil {
		metrics.activityMu.Lock()
		metrics.activityUnsaved = true
		metrics.activityMu.Unlock()
	}
	return err
}

// maintainActivity saves the activity, waiting longer after a failure so that a
// full disk does not fill the log.
func (s *reportStore) maintainActivity(metrics *serverMetrics, now time.Time) {
	if now.Before(s.nextActivity) {
		return
	}
	if err := s.saveActivity(metrics, now); err != nil {
		slog.Error("Matchmaking activity could not be saved", "error", err)
		s.nextActivity = now.Add(activitySaveRetryInterval)
	}
}

// replaceStoreFile writes a file so that a crash leaves either the old contents
// or the new.
func replaceStoreFile(path string, data []byte) error {
	temp, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = errors.Join(temp.Chmod(0o600), writeAndSync(temp, data), temp.Close())
	if err == nil {
		err = os.Rename(temp.Name(), path)
	}
	if err != nil {
		os.Remove(temp.Name())
		return err
	}
	return syncParentDirectory(path)
}

func writeAndSync(file *os.File, data []byte) error {
	if _, err := file.Write(data); err != nil {
		return err
	}
	return file.Sync()
}
