package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type faultAppendFile struct {
	*os.File
	write    func([]byte) (int, error)
	sync     func() error
	truncate func(int64) error
}

func (f *faultAppendFile) Write(payload []byte) (int, error) {
	if f.write != nil {
		return f.write(payload)
	}
	return f.File.Write(payload)
}

func (f *faultAppendFile) Sync() error {
	if f.sync != nil {
		return f.sync()
	}
	return f.File.Sync()
}

func (f *faultAppendFile) Truncate(size int64) error {
	if f.truncate != nil {
		return f.truncate(size)
	}
	return f.File.Truncate(size)
}

func validCrashRequest(eventID string) crashRequest {
	return crashRequest{
		EventID: eventID, AppVersion: "1.2.3", Platform: "linux", Arch: "amd64", ReasonCode: "segfault",
		Symbols: []string{"game::update", "engine_main"},
	}
}

func TestReportStoreCreatesOnlyEnabledCollections(t *testing.T) {
	root := t.TempDir()
	features := FeatureConfig{FeedbackReports: true}
	store, err := newReportStoreForFeatures(root, features)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)

	for _, collection := range storeCollections {
		_, statErr := os.Stat(store.collectionPath(collection))
		if collection == feedbackCollection {
			if statErr != nil {
				t.Fatalf("enabled %s collection was not created: %v", collection, statErr)
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("disabled %s collection exists or returned unexpected error: %v", collection, statErr)
		}
	}

	if _, _, err := store.appendCrash(validCrashRequest("random-disabled-crash-0001")); !errors.Is(err, errCollectionDisabled) {
		t.Fatalf("append to disabled crash collection error = %v, want %v", err, errCollectionDisabled)
	}
	if _, _, err := store.appendFeedback(feedbackRequest{EventID: "random-enabled-feedback-0001"}, "1.0.0"); err != nil {
		t.Fatalf("append to enabled feedback collection: %v", err)
	}
	if err := store.Compact(time.Now()); err != nil {
		t.Fatalf("compact enabled collections: %v", err)
	}
}

func newReportStore(root string) (*reportStore, error) {
	return newReportStoreForFeatures(root, DefaultConfig().Features)
}

func TestReportStorePersistsDeduplicatesAndSecuresFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "reports")
	store, err := newReportStore(dir)
	if err != nil {
		t.Fatalf("newReportStore() error = %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("store directory mode = %v, want 0700", info.Mode().Perm())
	}
	for _, collection := range storeCollections {
		info, err := os.Stat(store.collectionPath(collection))
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("%s file mode = %v, want 0600", collection, info.Mode().Perm())
		}
	}

	request := validCrashRequest("random-event-id-0001")
	id, duplicate, err := store.appendCrash(request)
	if err != nil || duplicate || !reportIDPattern.MatchString(id) {
		t.Fatalf("appendCrash() = %q, %v, %v", id, duplicate, err)
	}
	duplicateID, duplicate, err := store.appendCrash(request)
	if err != nil || !duplicate || duplicateID != id {
		t.Fatalf("duplicate appendCrash() = %q, %v, %v, want %q, true, nil", duplicateID, duplicate, err, id)
	}

	reopened, err := newReportStore(dir)
	if err != nil {
		t.Fatalf("reopen report store: %v", err)
	}
	persistedID, duplicate, err := reopened.appendCrash(request)
	if err != nil || duplicate || persistedID == id {
		t.Fatalf("persisted dedupe = %q, %v, %v, want a new ID after restart", persistedID, duplicate, err)
	}
	records, err := reopened.crashes()
	if err != nil || len(records) != 2 || records[0].ID != id || records[1].ID != persistedID {
		t.Fatalf("persisted records = %#v, %v", records, err)
	}
	if !records[0].ServerTime.Equal(records[0].ServerTime.Truncate(storeTimePrecision)) {
		t.Fatalf("stored time %v was not rounded to %v", records[0].ServerTime, storeTimePrecision)
	}
}

func TestReportStoreSkipsMalformedTail(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.appendCrash(validCrashRequest("random-event-id-0002")); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(store.collectionPath(crashCollection), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"id":"incomplete"` + strings.Repeat("x", maxStoreLineBytes)); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := newReportStore(store.root)
	if err != nil {
		t.Fatalf("malformed tail prevented reopen: %v", err)
	}
	records, err := reopened.crashes()
	if err != nil || len(records) != 1 || len(records[0].EventID) != 64 {
		t.Fatalf("records after malformed tail = %#v, %v", records, err)
	}
}

// A full collection drops its oldest records, whichever limit it reached: one
// that refused new reports would stay refused until its records expire.
func TestFullCollectionsDropTheirOldestRecords(t *testing.T) {
	const line = 220 // A crash record from validCrashRequest is a little shorter.
	for name, limits := range map[string]storeLimits{
		"record count": {records: 40, bytes: 1 << 20},
		"file size":    {records: 1 << 20, bytes: 40 * line},
	} {
		t.Run(name, func(t *testing.T) {
			store, err := newReportStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			store.limits = limits
			logs := captureLog(t)
			rewrites, previous := 0, 0
			for i := range 100 {
				id, _, err := store.appendCrash(validCrashRequest(fmt.Sprintf("random-event-%04d", i)))
				if err != nil {
					t.Fatalf("report %d was refused: %v", i, err)
				}
				records, err := store.crashes()
				if err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(store.collectionPath(crashCollection))
				if err != nil {
					t.Fatal(err)
				}
				if len(records) > limits.records || info.Size() > limits.bytes {
					t.Fatalf("collection grew to %d records in %d bytes, past %+v", len(records), info.Size(), limits)
				}
				if len(records) != previous+1 {
					rewrites++
				}
				previous = len(records)
				if records[len(records)-1].ID != id {
					t.Fatalf("report %d was not the latest record", i)
				}
				for j, record := range records {
					if want := fmt.Sprintf("random-event-%04d", i-len(records)+1+j); record.EventID != want {
						t.Fatalf("record %d of %d = %s, want the unbroken latest run at %s", j, len(records), record.EventID, want)
					}
				}
				if count, _, err := store.count(crashCollection, time.Time{}); err != nil || count != len(records) || store.counts[crashCollection] != count || len(store.dedupe[crashCollection]) != count {
					t.Fatalf("store tracks %d records and %d retries, %v, for %d on disk", store.counts[crashCollection], len(store.dedupe[crashCollection]), err, len(records))
				}
			}
			if rewrites == 0 || rewrites > 25 {
				t.Fatalf("100 reports caused %d rewrites; want the room each frees to last several", rewrites)
			}
			if record := logs.await(t, "Report collection reached its limit"); record.Level != "WARN" || len(logs.records) != rewrites {
				t.Fatalf("%d rewrites logged %d messages like %+v", rewrites, len(logs.records), record)
			}
			if _, duplicate, err := store.appendCrash(validCrashRequest("random-event-0099")); err != nil || !duplicate {
				t.Fatalf("retry of a retained report = %v, %v, want a duplicate", duplicate, err)
			}
			if _, duplicate, err := store.appendCrash(validCrashRequest("random-event-0000")); err != nil || duplicate {
				t.Fatalf("retry of a dropped report = %v, %v, want it stored again", duplicate, err)
			}
		})
	}
}

func TestCompactContinuesPastAFailedCollection(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.collectionPath(netplayCollection), []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(store.collectionPath(crashCollection)); err != nil {
		t.Fatal(err)
	}
	if err := store.Compact(time.Now()); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "compact crash collection") {
		t.Fatalf("Compact() = %v, want the crash collection reported missing", err)
	}
	if info, err := os.Stat(store.collectionPath(netplayCollection)); err != nil || info.Size() != 0 {
		t.Fatalf("netplay collection was not compacted: %v, %v", info, err)
	}
}

func TestReportStoreCompactionAppliesRetention(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(storeTimePrecision)
	old := recordHeader{ID: "cr-0000000000000001", ServerTime: now.Add(-crashRetention - time.Hour), EventID: "random-event-id-old1"}
	current := recordHeader{ID: "cr-0000000000000002", ServerTime: now, EventID: "random-event-id-new1"}
	contents := strings.Join([]string{
		`{"id":"` + old.ID + `","server_time":"` + old.ServerTime.Format(time.RFC3339) + `","app_version":"1.0","event_id":"` + old.EventID + `","platform":"linux","arch":"amd64","reason_code":"old"}`,
		`not-json`,
		`{"id":"` + current.ID + `","server_time":"` + current.ServerTime.Format(time.RFC3339) + `","app_version":"1.0","event_id":"` + current.EventID + `","platform":"linux","arch":"amd64","reason_code":"new"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(store.collectionPath(crashCollection), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Compact(now); err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	records, err := store.crashes()
	if err != nil || len(records) != 1 || records[0].ID != current.ID {
		t.Fatalf("compacted records = %#v, %v", records, err)
	}
	data, err := os.ReadFile(store.collectionPath(crashCollection))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), old.ID) || strings.Contains(string(data), "not-json") {
		t.Fatalf("compacted file retained expired/malformed data: %s", data)
	}
	if strings.Contains(string(data), current.EventID) {
		t.Fatalf("compacted file persisted raw event ID: %s", data)
	}
}

// The store compacts at startup, when the clock of a machine that has just
// booted may still be hours or decades slow.
func TestCompactionKeepsRecordsWhileTheClockIsSlow(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	clock := roundedStoreTime(time.Now())
	store.now = func() time.Time { return clock }
	appendCrash := func(eventID string) {
		t.Helper()
		if _, _, err := store.appendCrash(validCrashRequest(eventID)); err != nil {
			t.Fatal(err)
		}
	}
	compactAt := func(now time.Time, want ...string) {
		t.Helper()
		clock = now
		if err := store.Compact(now); err != nil {
			t.Fatal(err)
		}
		records, err := store.crashes()
		if err != nil {
			t.Fatal(err)
		}
		var kept []string
		for _, record := range records {
			kept = append(kept, record.EventID)
		}
		if !slices.Equal(kept, want) {
			t.Fatalf("compacting at %v kept %q, want %q", now, kept, want)
		}
	}

	stored := []string{"random-event-first", "random-event-second", "random-event-third"}
	for _, eventID := range stored {
		appendCrash(eventID)
		clock = clock.Add(24 * time.Hour)
	}
	correct := clock
	for _, slow := range []time.Duration{time.Hour, 30 * time.Hour, 365 * 24 * time.Hour, 50 * 365 * 24 * time.Hour} {
		compactAt(correct.Add(-slow), stored...)
	}
	// Reports keep arriving before the clock is corrected.
	appendCrash("random-event-misdated")
	compactAt(clock, append(slices.Clone(stored), "random-event-misdated")...)
	compactAt(correct, stored...)
}

// A record stamped by a clock that ran fast must not outlive its retention.
func TestCompactionExpiresRecordsDatedInTheFuture(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := roundedStoreTime(time.Now())
	clock := now.Add(10 * 365 * 24 * time.Hour)
	store.now = func() time.Time { return clock }
	for _, eventID := range []string{"random-event-fast-clock", "random-event-corrected"} {
		if _, _, err := store.appendCrash(validCrashRequest(eventID)); err != nil {
			t.Fatal(err)
		}
		clock = now
	}
	for _, test := range []struct {
		age  time.Duration
		want int
	}{{0, 2}, {crashRetention, 2}, {crashRetention + time.Hour, 0}} {
		clock = now.Add(test.age)
		if err := store.Compact(clock); err != nil {
			t.Fatal(err)
		}
		if count, _, err := store.count(crashCollection, time.Time{}); err != nil || count != test.want {
			t.Fatalf("%d records left after %v, %v, want %d", count, test.age, err, test.want)
		}
	}
}

func TestReportStoreCompactionKeepsEventIDsOpaqueAndDropsExpiredMappings(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := roundedStoreTime(time.Now())
	store.now = func() time.Time { return now }
	eventID := "random-event-id-compaction"
	if _, _, err := store.appendCrash(validCrashRequest(eventID)); err != nil {
		t.Fatal(err)
	}
	if err := store.Compact(now); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(store.collectionPath(crashCollection))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), eventID) {
		t.Fatalf("compacted file persisted raw event ID: %s", data)
	}
	records, err := store.crashes()
	if err != nil || len(records) != 1 || records[0].EventID != eventID {
		t.Fatalf("records after compaction = %#v, %v, want restored event ID", records, err)
	}
	if got := len(store.eventDigests[crashCollection]); got != 1 {
		t.Fatalf("event digest mappings after compaction = %d, want 1", got)
	}

	expiredAt := now.Add(crashRetention + storeTimePrecision)
	store.now = func() time.Time { return expiredAt }
	if err := store.Compact(expiredAt); err != nil {
		t.Fatal(err)
	}
	if got := len(store.eventDigests[crashCollection]); got != 0 {
		t.Fatalf("event digest mappings after expiration = %d, want 0", got)
	}
}

func TestMaintenanceCompactionRemovesExpiredDiskRecords(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := roundedStoreTime(time.Now())
	expired := crashRecord{
		recordHeader: recordHeader{
			ID: "cr-0000000000000003", ServerTime: now.Add(-crashRetention - time.Hour), AppVersion: "1.0",
			EventID: "random-event-expired",
		},
		Platform: "linux", Arch: "amd64", ReasonCode: "expired",
	}
	file, err := os.OpenFile(store.collectionPath(crashCollection), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(file).Encode(expired); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	handler := newTestLobbyHandler()
	handler.Store = store
	store.nextCompaction = now.Add(tickInterval)
	handler.maintainAt(now)
	data, err := os.ReadFile(store.collectionPath(crashCollection))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), expired.ID) {
		t.Fatal("maintenance compacted before the daily interval elapsed")
	}

	now = now.Add(tickInterval)
	handler.maintainAt(now)
	if want := now.Add(storeCompactionInterval); !store.nextCompaction.Equal(want) {
		t.Fatalf("next compaction = %v, want %v", store.nextCompaction, want)
	}
	data, err = os.ReadFile(store.collectionPath(crashCollection))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), expired.ID) {
		t.Fatalf("daily maintenance retained expired disk record: %s", data)
	}
}

// A full disk is the likeliest reason for a failure, and matchmaking does not
// need one that has room.
func TestStoreOpensWhenItCannotCompact(t *testing.T) {
	root := t.TempDir()
	store, err := newReportStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.appendCrash(validCrashRequest("random-event-before")); err != nil {
		t.Fatal(err)
	}
	blocked := store.collectionPath(crashCollection) + ".tmp"
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}

	logs := captureLog(t)
	store, err = newReportStore(root)
	if err != nil {
		t.Fatalf("a store that cannot be compacted was refused: %v", err)
	}
	if record := logs.await(t, "Report compaction failed"); record.Level != "ERROR" {
		t.Fatalf("failed compaction logged %+v, want an error", record)
	}
	if _, _, err := store.appendCrash(validCrashRequest("random-event-after")); err != nil {
		t.Fatal(err)
	}

	handler := newTestLobbyHandler()
	handler.Store = store
	retryAt := store.nextCompaction
	if wait := time.Until(retryAt); wait <= 0 || wait > storeCompactionRetryInterval {
		t.Fatalf("next compaction is in %v, want a retry within %v", wait, storeCompactionRetryInterval)
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	// Sweeps continue in the meantime without rewriting a possibly full disk.
	handler.maintainAt(retryAt.Add(-time.Second))
	if !store.nextCompaction.Equal(retryAt) {
		t.Fatalf("compaction was retried early; next = %v", store.nextCompaction)
	}
	handler.maintainAt(retryAt)
	if want := retryAt.Add(storeCompactionInterval); !store.nextCompaction.Equal(want) {
		t.Fatalf("next compaction after the retry = %v, want %v", store.nextCompaction, want)
	}
	if records, err := store.crashes(); err != nil || len(records) != 2 || store.counts[crashCollection] != 2 {
		t.Fatalf("the retry kept %d records, %v, and counts %d, want 2", len(records), err, store.counts[crashCollection])
	}
}

func TestReportStoreAppendRollsBackFailures(t *testing.T) {
	tests := []struct {
		name  string
		fault func(*os.File) appendFile
	}{
		{
			name: "short write",
			fault: func(file *os.File) appendFile {
				return &faultAppendFile{File: file, write: func(payload []byte) (int, error) {
					return file.Write(payload[:len(payload)/2])
				}}
			},
		},
		{
			name: "partial write error",
			fault: func(file *os.File) appendFile {
				return &faultAppendFile{File: file, write: func(payload []byte) (int, error) {
					written, _ := file.Write(payload[:len(payload)/2])
					return written, errors.New("injected write failure")
				}}
			},
		},
		{
			name: "sync error",
			fault: func(file *os.File) appendFile {
				first := true
				return &faultAppendFile{File: file, sync: func() error {
					if first {
						first = false
						return errors.New("injected sync failure")
					}
					return file.Sync()
				}}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, err := newReportStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			path := store.collectionPath(crashCollection)
			if _, _, err := store.appendCrash(validCrashRequest("random-event-existing")); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			openNormally := store.openAppend
			store.openAppend = func(path string) (appendFile, error) {
				file, err := openReportAppend(path)
				if err != nil {
					return nil, err
				}
				return test.fault(file), nil
			}
			if _, _, err := store.appendCrash(validCrashRequest("random-event-failed")); err == nil {
				t.Fatal("faulted append unexpectedly succeeded")
			}
			for _, eventID := range store.eventDigests[crashCollection] {
				if eventID == "random-event-failed" {
					t.Fatal("failed append retained a raw event ID mapping")
				}
			}
			after, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if after.Size() != before.Size() {
				t.Fatalf("file size after failed append = %d, want original %d", after.Size(), before.Size())
			}

			store.openAppend = openNormally
			if _, _, err := store.appendCrash(validCrashRequest("random-event-after-failure")); err != nil {
				t.Fatal(err)
			}
			records, err := store.crashes()
			if err != nil || len(records) != 2 || records[0].EventID != "random-event-existing" || records[1].EventID != "random-event-after-failure" {
				t.Fatalf("records after rollback and append = %#v, %v", records, err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(string(data), "\n") {
				t.Fatalf("record after rollback was concatenated with a fragment: %q", data)
			}
		})
	}
}

func TestReportStoreRetriesFailedRollbackBeforeChangingCollection(t *testing.T) {
	for _, test := range []struct {
		name         string
		completeLine bool
		compactFirst bool
	}{
		{name: "append after partial write"},
		{name: "compact after sync failure", completeLine: true, compactFirst: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, err := newReportStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(store.Close)
			originalID, _, err := store.appendCrash(validCrashRequest("random-event-original"))
			if err != nil {
				t.Fatal(err)
			}
			openNormally := store.openAppend
			writeFailed := errors.New("injected append failure")
			failNextAppend := true
			truncateFailed := errors.New("injected truncate failure")
			store.openAppend = func(path string) (appendFile, error) {
				file, err := openReportAppend(path)
				if err != nil {
					return nil, err
				}
				return &faultAppendFile{
					File: file,
					write: func(payload []byte) (int, error) {
						if failNextAppend && !test.completeLine {
							failNextAppend = false
							written, err := file.Write(payload[:len(payload)/2])
							return written, errors.Join(err, writeFailed)
						}
						return file.Write(payload)
					},
					sync: func() error {
						if failNextAppend {
							failNextAppend = false
							return writeFailed
						}
						return file.Sync()
					},
					truncate: func(int64) error { return truncateFailed },
				}, nil
			}
			if _, _, err := store.appendCrash(validCrashRequest("random-event-failed")); !errors.Is(err, writeFailed) || !errors.Is(err, truncateFailed) {
				t.Fatalf("failed append = %v, want write and truncate errors", err)
			}

			records, err := store.crashes()
			if err != nil || len(records) != 1 || records[0].ID != originalID {
				t.Fatalf("records before rollback = %+v, %v, want the original record", records, err)
			}

			// New writes and compaction must leave the collection alone while
			// the previous write still needs to be rolled back.
			path := store.collectionPath(crashCollection)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.appendCrash(validCrashRequest("random-event-blocked")); !errors.Is(err, truncateFailed) {
				t.Fatalf("append with an unfinished rollback = %v, want truncate error", err)
			}
			if err := store.Compact(time.Now()); !errors.Is(err, truncateFailed) {
				t.Fatalf("compaction with an unfinished rollback = %v, want truncate error", err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != string(before) {
				t.Fatalf("collection changed while rollback was failing, read error = %v", err)
			}

			store.openAppend = openNormally
			if test.compactFirst {
				if err := store.Compact(time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			nextID, _, err := store.appendCrash(validCrashRequest("random-event-next"))
			if err != nil {
				t.Fatal(err)
			}
			records, err = store.crashes()
			if err != nil || len(records) != 2 || records[0].ID != originalID || records[1].ID != nextID {
				t.Fatalf("records after retry = %+v, %v, want the two successful writes", records, err)
			}
		})
	}
}

func TestNetplayPersistenceQueueIsBounded(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeStarted := make(chan struct{})
	writeRelease := make(chan struct{})
	var startedOnce sync.Once
	var releaseOnce sync.Once
	defer func() {
		releaseOnce.Do(func() { close(writeRelease) })
		store.Close()
	}()
	store.openAppend = func(path string) (appendFile, error) {
		file, err := openReportAppend(path)
		if err != nil {
			return nil, err
		}
		return &faultAppendFile{File: file, write: func(payload []byte) (int, error) {
			startedOnce.Do(func() { close(writeStarted) })
			<-writeRelease
			return file.Write(payload)
		}}, nil
	}
	if !store.enqueueNetplay("nr-0000000000000000", "1.0", "match_runtime_error") {
		t.Fatal("initial netplay persistence was not queued")
	}
	select {
	case <-writeStarted:
	case <-time.After(time.Second):
		t.Fatal("netplay worker did not block in injected write")
	}
	for i := range netplayQueueSize {
		if !store.enqueueNetplay(fmt.Sprintf("nr-%016x", i+1), "1.0", "match_runtime_error") {
			t.Fatalf("queue rejected record %d before reaching capacity", i)
		}
	}
	if store.enqueueNetplay("nr-ffffffffffffffff", "1.0", "match_runtime_error") {
		t.Fatal("queue accepted a record beyond its fixed capacity")
	}
	releaseOnce.Do(func() { close(writeRelease) })
}

func TestNetplayPendingDuplicateReceivesBoundedRetry(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	firstWriteStarted := make(chan struct{})
	firstWriteRelease := make(chan struct{})
	attempts := 0
	store.openAppend = func(path string) (appendFile, error) {
		file, err := openReportAppend(path)
		if err != nil {
			return nil, err
		}
		attempts++
		if attempts == 1 {
			return &faultAppendFile{File: file, write: func([]byte) (int, error) {
				close(firstWriteStarted)
				<-firstWriteRelease
				return 0, errors.New("injected first attempt failure")
			}}, nil
		}
		return file, nil
	}
	reportID := "nr-1234567890abcdef"
	if !store.enqueueNetplay(reportID, "1.0", "match_runtime_error") {
		t.Fatal("initial report was not queued")
	}
	select {
	case <-firstWriteStarted:
	case <-time.After(time.Second):
		t.Fatal("first persistence attempt did not start")
	}
	if !store.enqueueNetplay(reportID, "1.0", "match_runtime_error") {
		t.Fatal("duplicate pending report was rejected")
	}
	close(firstWriteRelease)
	waitForTestCondition(t, func() bool {
		records, err := store.netplay()
		return err == nil && len(records) == 1 && records[0].ID == reportID
	})
	if attempts != netplayMaxAttempts {
		t.Fatalf("persistence attempts = %d, want bounded %d", attempts, netplayMaxAttempts)
	}
}

func TestReportStoreCloseDrainsNetplayQueue(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	firstWriteStarted := make(chan struct{})
	firstWriteRelease := make(chan struct{})
	var first sync.Once
	store.openAppend = func(path string) (appendFile, error) {
		file, err := openReportAppend(path)
		if err != nil {
			return nil, err
		}
		return &faultAppendFile{File: file, write: func(payload []byte) (int, error) {
			blocked := false
			first.Do(func() {
				blocked = true
				close(firstWriteStarted)
			})
			if blocked {
				<-firstWriteRelease
			}
			return file.Write(payload)
		}}, nil
	}
	if !store.enqueueNetplay("nr-0000000000000101", "1.0", "match_runtime_error") {
		t.Fatal("first report was not queued")
	}
	select {
	case <-firstWriteStarted:
	case <-time.After(time.Second):
		t.Fatal("first persistence attempt did not start")
	}
	if !store.enqueueNetplay("nr-0000000000000102", "1.0", "match_runtime_error") {
		t.Fatal("second report was not queued")
	}
	closed := make(chan struct{})
	go func() {
		store.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned before queued persistence was released")
	case <-time.After(25 * time.Millisecond):
	}
	close(firstWriteRelease)
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not finish after draining queued reports")
	}
	records, err := store.netplay()
	if err != nil || len(records) != 2 {
		t.Fatalf("drained netplay records = %#v, %v", records, err)
	}
}

func TestReportReaderLineBoundaries(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	line := func(id string, size int) string {
		record := fmt.Sprintf(`{"id":%q,"server_time":%q}`, id, roundedStoreTime(time.Now()).Format(time.RFC3339))
		return record + strings.Repeat(" ", size-len(record))
	}
	data := line("full", maxStoreLineBytes-1) + "\n" +
		line("over", maxStoreLineBytes) + "\n" +
		strings.Repeat("x", 2*(maxStoreLineBytes+1)) + line("suffix", 100) + "\n" +
		line("next", 100) + "\n" +
		line("last", maxStoreLineBytes)
	if err := os.WriteFile(store.collectionPath(crashCollection), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	records, err := store.crashes()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, record := range records {
		ids = append(ids, record.ID)
	}
	if !slices.Equal(ids, []string{"full", "next", "last"}) {
		t.Errorf("retained records = %v", ids)
	}
}

func TestReportCountBeforeCompactionAppliesRecordLimit(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	store.limits.records = 2
	line := fmt.Sprintf(`{"id":"record","server_time":%q}`+"\n", roundedStoreTime(time.Now()).Format(time.RFC3339))
	if err := os.WriteFile(store.collectionPath(crashCollection), []byte(strings.Repeat(line, 3)), 0o600); err != nil {
		t.Fatal(err)
	}
	if count, _, err := store.count(crashCollection, time.Time{}); err != nil || count != 2 {
		t.Fatalf("retained count = %d, %v, want 2", count, err)
	}
}

func TestFailedStartupCompactionPreservesAppendAndDeduplication(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "netplay.jsonl")
	first := netplayRecord{
		recordHeader: recordHeader{ID: "nr-0000000000000001", ServerTime: roundedStoreTime(time.Now())},
		Event:        "match_connected",
	}
	line, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(line, "\n{\"id\":"...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := newReportStore(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if got := store.counts[netplayCollection]; got != 1 {
		t.Errorf("startup count = %d, want 1", got)
	}
	second := first
	second.ID = "nr-0000000000000002"
	openNormally := store.openAppend
	store.openAppend = func(path string) (appendFile, error) {
		return nil, errors.New("injected open failure")
	}
	if err := store.appendNetplay(second); err == nil {
		t.Fatal("faulted append succeeded")
	}
	store.openAppend = openNormally
	for _, record := range []netplayRecord{second, first} {
		if err := store.appendNetplay(record); err != nil {
			t.Fatal(err)
		}
	}
	check := func() {
		t.Helper()
		records, err := store.netplay()
		if err != nil || len(records) != 2 || records[0].ID != first.ID || records[1].ID != second.ID {
			t.Errorf("netplay records = %+v, %v, want both reports once in order", records, err)
		}
	}
	check()
	if err := os.Remove(path + ".tmp"); err != nil {
		t.Fatal(err)
	}
	if err := store.Compact(time.Now()); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestReportStoreRetainsCompleteLinesAtReadLimit(t *testing.T) {
	store, err := newReportStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	line := fmt.Sprintf(`{"id":"latest","server_time":%q}`+"\n", roundedStoreTime(time.Now()).Format(time.RFC3339))
	path := store.collectionPath(crashCollection)
	store.limits.bytes = int64(len(line))
	for _, prefix := range []string{"\n", "older\n", "older"} {
		if err := os.WriteFile(path, []byte(prefix+line), 0o600); err != nil {
			t.Fatal(err)
		}
		records, err := store.crashes()
		want := 0
		if strings.HasSuffix(prefix, "\n") {
			want = 1
		}
		if err != nil || len(records) != want {
			t.Errorf("prefix %q: got %d records, %v, want %d", prefix, len(records), err, want)
		}
	}
}

var _ appendFile = (*faultAppendFile)(nil)
