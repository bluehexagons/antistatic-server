package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

const (
	storeTimePrecision = 15 * time.Minute
	maxStoreLineBytes  = 32 << 10
	netplayQueueSize   = 64
	netplayMaxAttempts = 2
	netplayRetryDelay  = 10 * time.Millisecond

	storeCompactionInterval      = 24 * time.Hour
	storeCompactionRetryInterval = 5 * time.Minute
)

// storeLimits bounds a collection. Reaching either limit drops the oldest
// records, so a full collection still accepts new ones.
type storeLimits struct {
	records int
	bytes   int64
}

var defaultStoreLimits = storeLimits{records: 10000, bytes: 64 << 20}

// trimmed is what a full collection is cut down to. The tenth it frees keeps
// the next appends from each having to rewrite the file.
func (l storeLimits) trimmed() storeLimits {
	return storeLimits{records: l.records - l.records/10, bytes: l.bytes - l.bytes/10}
}

const (
	crashRetention    = 90 * 24 * time.Hour
	feedbackRetention = 365 * 24 * time.Hour
	metricsRetention  = 30 * 24 * time.Hour
	netplayRetention  = 90 * 24 * time.Hour
)

var errCollectionDisabled = errors.New("report collection is disabled")

type storeCollection string

const (
	crashCollection       storeCollection = "crash"
	feedbackCollection    storeCollection = "feedback"
	gameplayCollection    storeCollection = "gameplay"
	performanceCollection storeCollection = "performance"
	netplayCollection     storeCollection = "netplay"
)

var storeCollections = []storeCollection{
	crashCollection,
	feedbackCollection,
	gameplayCollection,
	performanceCollection,
	netplayCollection,
}

func reportCollections(features FeatureConfig) []storeCollection {
	collections := make([]storeCollection, 0, len(storeCollections))
	if features.CrashReports {
		collections = append(collections, crashCollection)
	}
	if features.FeedbackReports {
		collections = append(collections, feedbackCollection)
	}
	if features.GameplayMetrics {
		collections = append(collections, gameplayCollection)
	}
	if features.PerformanceMetrics {
		collections = append(collections, performanceCollection)
	}
	if features.MatchmakingReports {
		collections = append(collections, netplayCollection)
	}
	return collections
}

func collectionRetention(collection storeCollection) time.Duration {
	switch collection {
	case crashCollection:
		return crashRetention
	case feedbackCollection:
		return feedbackRetention
	case gameplayCollection, performanceCollection:
		return metricsRetention
	case netplayCollection:
		return netplayRetention
	default:
		return 0
	}
}

var storeReaderPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, maxStoreLineBytes+1)
	},
}

// recordHeader holds the fields the store itself relies on. Records without
// an event ID are not deduplicated by one.
type recordHeader struct {
	ID         string    `json:"id"`
	ServerTime time.Time `json:"server_time"`
	AppVersion string    `json:"app_version"`
	EventID    string    `json:"event_id,omitempty"`
}

func (h *recordHeader) header() *recordHeader { return h }

func (h *recordHeader) serverTime() time.Time { return h.ServerTime }

func (h *recordHeader) restoreEventID(digests map[string]string) {
	if eventID, ok := digests[h.EventID]; ok {
		h.EventID = eventID
	}
}

// recordTimestamp decodes only the server timestamp while still validating the
// entire JSON line, avoiding string allocations during count scans.
type recordTimestamp struct {
	ServerTime time.Time `json:"server_time"`
}

func (t *recordTimestamp) serverTime() time.Time { return t.ServerTime }

func (*recordTimestamp) restoreEventID(map[string]string) {}

// scannableRecord lets scanRecordsLocked inspect timestamps without allocating
// unneeded fields when counting records.
type scannableRecord[T any] interface {
	*T
	serverTime() time.Time
	restoreEventID(digests map[string]string)
}

// recordPointer lets generic code reach the header embedded in a record type.
type recordPointer[T any] interface {
	scannableRecord[T]
	header() *recordHeader
}

type crashRecord struct {
	recordHeader
	Platform   string   `json:"platform"`
	Arch       string   `json:"arch"`
	ReasonCode string   `json:"reason_code"`
	Symbols    []string `json:"symbols,omitempty"`
}

type feedbackRecord struct {
	recordHeader
	Category        string `json:"category"`
	Subject         string `json:"subject"`
	Body            string `json:"body"`
	RelatedReportID string `json:"related_report_id,omitempty"`
}

type gameplayRecord struct {
	recordHeader
	Mode              string `json:"mode"`
	Stage             string `json:"stage"`
	Character         string `json:"character"`
	OpponentCharacter string `json:"opponent_character"`
	Online            bool   `json:"online"`
	Completed         bool   `json:"completed"`
	DurationFrames    int    `json:"duration_frames"`
	LocalPlayers      int    `json:"local_players"`
	CPUPlayers        int    `json:"cpu_players"`
	Result            string `json:"result"`
}

type performanceRecord struct {
	recordHeader
	Platform         string  `json:"platform"`
	Arch             string  `json:"arch"`
	RendererFamily   string  `json:"renderer_family"`
	GPUVendor        string  `json:"gpu_vendor"`
	MemoryGiBBucket  string  `json:"memory_gib_bucket"`
	CPUCoresBucket   string  `json:"cpu_cores_bucket"`
	ResolutionBucket string  `json:"resolution_bucket"`
	SampleFrames     int     `json:"sample_frames"`
	FrameMsAvg       float64 `json:"frame_ms_avg"`
	FrameMsP95       float64 `json:"frame_ms_p95"`
}

type netplayRecord struct {
	recordHeader
	Event string `json:"event"`
}

type dedupeEntry struct {
	ID   string
	Time time.Time
}

type appendFile interface {
	Write([]byte) (int, error)
	Sync() error
	Truncate(int64) error
	Close() error
}

func openReportAppend(path string) (*os.File, error) {
	// Windows opens O_APPEND handles with append-only access, which prevents
	// truncating a failed write. The store mutex serializes seeks and writes.
	file, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := file.Seek(0, io.SeekEnd); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

type reportStore struct {
	root           string
	limits         storeLimits
	collections    []storeCollection
	enabled        map[storeCollection]bool
	mu             sync.Mutex
	dedupe         map[storeCollection]map[string]dedupeEntry
	counts         map[storeCollection]int
	needsSeparator map[storeCollection]bool
	rollbackSize   map[storeCollection]int64
	netplayMu      sync.Mutex
	netplayIDs     map[string]struct{}
	netplayPending map[string]struct{}
	netplayQueue   chan netplayRecord
	netplayClosed  bool
	netplayWorker  sync.Once
	netplayWG      sync.WaitGroup
	closeOnce      sync.Once
	openAppend     func(string) (appendFile, error)
	eventDigestKey [32]byte
	eventDigests   map[storeCollection]map[string]string
	nextCompaction time.Time // Only used by maintain.
	nextActivity   time.Time // Only used by maintainActivity.
	now            func() time.Time
}

func newReportStoreForFeatures(root string, features FeatureConfig) (*reportStore, error) {
	if root == "" {
		return nil, errors.New("report store directory is empty")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create report store: %w", err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		return nil, fmt.Errorf("secure report store directory: %w", err)
	}

	store := &reportStore{
		root:           root,
		limits:         defaultStoreLimits,
		collections:    reportCollections(features),
		enabled:        make(map[storeCollection]bool),
		dedupe:         make(map[storeCollection]map[string]dedupeEntry),
		counts:         make(map[storeCollection]int),
		needsSeparator: make(map[storeCollection]bool),
		rollbackSize:   make(map[storeCollection]int64),
		netplayIDs:     make(map[string]struct{}),
		netplayPending: make(map[string]struct{}),
		netplayQueue:   make(chan netplayRecord, netplayQueueSize),
		openAppend: func(path string) (appendFile, error) {
			return openReportAppend(path)
		},
		eventDigests: make(map[storeCollection]map[string]string),
		now:          time.Now,
	}
	if _, err := rand.Read(store.eventDigestKey[:]); err != nil {
		return nil, fmt.Errorf("generate event digest key: %w", err)
	}
	for _, collection := range storeCollections {
		store.dedupe[collection] = make(map[string]dedupeEntry)
		store.eventDigests[collection] = make(map[string]string)
	}
	for _, collection := range store.collections {
		store.enabled[collection] = true
		file, err := os.OpenFile(store.collectionPath(collection), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, fmt.Errorf("create %s collection: %w", collection, err)
		}
		if err := file.Chmod(0o600); err != nil {
			file.Close()
			return nil, fmt.Errorf("secure %s collection: %w", collection, err)
		}
		if err := file.Close(); err != nil {
			return nil, fmt.Errorf("close %s collection: %w", collection, err)
		}
	}
	store.maintain(time.Now())
	return store, nil
}

func (s *reportStore) collectionPath(collection storeCollection) string {
	return filepath.Join(s.root, string(collection)+".jsonl")
}

func roundedStoreTime(now time.Time) time.Time {
	return now.UTC().Truncate(storeTimePrecision)
}

func generateStoredID(prefix string) (string, error) {
	var value [8]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(value[:]), nil
}

func (s *reportStore) deduplicatedLocked(collection storeCollection, eventID string, now time.Time) (string, bool) {
	entry, ok := s.dedupe[collection][eventID]
	if !ok {
		return "", false
	}
	if entry.Time.Before(now.Add(-collectionRetention(collection))) {
		delete(s.dedupe[collection], eventID)
		return "", false
	}
	return entry.ID, true
}

func (s *reportStore) eventDigest(collection storeCollection, eventID string) string {
	value := sha256.Sum256(append(append([]byte(string(collection)), s.eventDigestKey[:]...), []byte(eventID)...))
	return hex.EncodeToString(value[:])
}

// newStoreEncoder writes one record per line. Records are only read back as
// JSON, so skip HTML escaping: it turns every <, > and & into six bytes, which
// could push an accepted report past maxStoreLineBytes.
func newStoreEncoder(w io.Writer) *json.Encoder {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	return encoder
}

// encodeRecord writes a record as one line. A digest stands in for its event
// ID, and digests lets this process, but nobody reading the file, map it back.
func encodeRecord[T any, P recordPointer[T]](s *reportStore, encoder *json.Encoder, collection storeCollection, record T, digests map[string]string) error {
	if header := P(&record).header(); header.EventID != "" {
		digest := s.eventDigest(collection, header.EventID)
		digests[digest] = header.EventID
		header.EventID = digest
	}
	return encoder.Encode(record)
}

func appendRecordLocked[T any, P recordPointer[T]](s *reportStore, collection storeCollection, record T) error {
	if !s.enabled[collection] {
		return errCollectionDisabled
	}
	if _, ready := s.counts[collection]; !ready {
		return errors.New("report collection could not be read at startup")
	}
	digests := make(map[string]string, 1)
	var line bytes.Buffer
	if err := encodeRecord[T, P](s, newStoreEncoder(&line), collection, record, digests); err != nil {
		return err
	}
	if line.Len() > maxStoreLineBytes {
		return errors.New("stored record is too large")
	}
	if err := s.finishAppendRollbackLocked(collection); err != nil {
		return err
	}
	path := s.collectionPath(collection)
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	size := int64(line.Len())
	if s.needsSeparator[collection] {
		size++
	}
	if s.counts[collection] >= s.limits.records || info.Size()+size > s.limits.bytes {
		stored := s.counts[collection]
		if err := rewriteRecordsLocked[T, P](s, collection, s.now(), s.limits.trimmed()); err != nil {
			return err
		}
		slog.Warn("Report collection reached its limit; dropped its oldest records",
			"collection", collection, "dropped", stored-s.counts[collection])
		info, err = os.Stat(path)
		if err != nil {
			return err
		}
	}

	originalSize := info.Size()
	file, err := s.openAppend(path)
	if err != nil {
		return err
	}
	defer file.Close()
	payload := line.Bytes()
	if s.needsSeparator[collection] {
		// Include the separator in the same write and rollback as the report.
		payload = append([]byte{'\n'}, payload...)
	}
	written, err := file.Write(payload)
	if err == nil && written != len(payload) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = file.Sync()
	}
	if err != nil {
		rollbackErr := rollbackAppend(file, originalSize)
		if rollbackErr != nil {
			s.rollbackSize[collection] = originalSize
		}
		return errors.Join(err, rollbackErr)
	}
	delete(s.needsSeparator, collection)
	maps.Copy(s.eventDigests[collection], digests)
	s.counts[collection]++
	return nil
}

func rollbackAppend(file appendFile, originalSize int64) error {
	if err := file.Truncate(originalSize); err != nil {
		return err
	}
	return file.Sync()
}

// finishAppendRollbackLocked restores the file before an append or rewrite
// can commit anything after a failed write.
func (s *reportStore) finishAppendRollbackLocked(collection storeCollection) error {
	size, pending := s.rollbackSize[collection]
	if !pending {
		return nil
	}
	file, err := s.openAppend(s.collectionPath(collection))
	if err != nil {
		return err
	}
	defer file.Close()
	if err := rollbackAppend(file, size); err != nil {
		return err
	}
	delete(s.rollbackSize, collection)
	return nil
}

// appendReport stores a client's report, or finds the one already stored for
// the same event ID, and returns the ID of the stored report.
func appendReport[T any, P recordPointer[T]](s *reportStore, collection storeCollection, idPrefix string, record T) (id string, duplicate bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	header := P(&record).header()
	now := roundedStoreTime(s.now())
	if id, ok := s.deduplicatedLocked(collection, header.EventID, now); ok {
		return id, true, nil
	}
	id, err = generateStoredID(idPrefix)
	if err != nil {
		return "", false, err
	}
	header.ID, header.ServerTime = id, now
	if err := appendRecordLocked[T, P](s, collection, record); err != nil {
		return "", false, err
	}
	s.dedupe[collection][header.EventID] = dedupeEntry{ID: id, Time: now}
	return id, false, nil
}

func (s *reportStore) appendCrash(request crashRequest) (string, bool, error) {
	return appendReport(s, crashCollection, "cr", crashRecord{
		recordHeader: recordHeader{AppVersion: request.AppVersion, EventID: request.EventID},
		Platform:     request.Platform, Arch: request.Arch, ReasonCode: request.ReasonCode,
		Symbols: request.Symbols,
	})
}

func (s *reportStore) appendFeedback(request feedbackRequest, version string) (string, bool, error) {
	return appendReport(s, feedbackCollection, "fb", feedbackRecord{
		recordHeader: recordHeader{AppVersion: version, EventID: request.EventID},
		Category:     request.Category, Subject: request.Subject, Body: request.Body,
		RelatedReportID: request.RelatedReportID,
	})
}

func (s *reportStore) appendGameplay(request gameplayRequest, version string) (bool, error) {
	_, duplicate, err := appendReport(s, gameplayCollection, "gm", gameplayRecord{
		recordHeader: recordHeader{AppVersion: version, EventID: request.EventID},
		Mode:         request.Mode, Stage: request.Stage, Character: request.Character,
		OpponentCharacter: request.OpponentCharacter, Online: *request.Online,
		Completed: *request.Completed, DurationFrames: request.DurationFrames,
		LocalPlayers: request.LocalPlayers, CPUPlayers: request.CPUPlayers, Result: request.Result,
	})
	return duplicate, err
}

func (s *reportStore) appendPerformance(request performanceRequest, version string) (bool, error) {
	_, duplicate, err := appendReport(s, performanceCollection, "pm", performanceRecord{
		recordHeader: recordHeader{AppVersion: version, EventID: request.EventID},
		Platform:     request.Platform, Arch: request.Arch, RendererFamily: request.RendererFamily,
		GPUVendor: request.GPUVendor, MemoryGiBBucket: request.MemoryGiBBucket,
		CPUCoresBucket: request.CPUCoresBucket, ResolutionBucket: request.ResolutionBucket,
		SampleFrames: request.SampleFrames, FrameMsAvg: request.FrameMsAvg, FrameMsP95: request.FrameMsP95,
	})
	return duplicate, err
}

func (s *reportStore) appendNetplay(record netplayRecord) error {
	s.netplayMu.Lock()
	_, exists := s.netplayIDs[record.ID]
	s.netplayMu.Unlock()
	if exists {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.netplayMu.Lock()
	_, exists = s.netplayIDs[record.ID]
	s.netplayMu.Unlock()
	if exists {
		return nil
	}
	if record.ServerTime.IsZero() {
		record.ServerTime = roundedStoreTime(s.now())
	}
	if err := appendRecordLocked(s, netplayCollection, record); err != nil {
		return err
	}
	s.netplayMu.Lock()
	s.netplayIDs[record.ID] = struct{}{}
	s.netplayMu.Unlock()
	return nil
}

func (s *reportStore) enqueueNetplay(reportID, version, event string) bool {
	record := netplayRecord{recordHeader: recordHeader{ID: reportID, AppVersion: version}, Event: event}
	s.netplayMu.Lock()
	defer s.netplayMu.Unlock()
	if _, ok := s.netplayIDs[reportID]; ok {
		return true
	}
	if _, ok := s.netplayPending[reportID]; ok {
		return true
	}
	if s.netplayClosed {
		return false
	}
	s.netplayPending[reportID] = struct{}{}
	s.startNetplayWorker()

	select {
	case s.netplayQueue <- record:
		return true
	default:
	}
	delete(s.netplayPending, reportID)
	return false
}

func (s *reportStore) startNetplayWorker() {
	s.netplayWorker.Do(func() {
		s.netplayWG.Go(func() {
			for record := range s.netplayQueue {
				var err error
				for attempt := range netplayMaxAttempts {
					if attempt > 0 {
						time.Sleep(netplayRetryDelay)
					}
					err = s.appendNetplay(record)
					if err == nil {
						break
					}
				}
				s.netplayMu.Lock()
				delete(s.netplayPending, record.ID)
				s.netplayMu.Unlock()
				if err != nil {
					slog.Error("Netplay report storage failed", "error", err, "reportID", record.ID)
				}
			}
		})
	})
}

func (s *reportStore) Close() {
	s.closeOnce.Do(func() {
		s.netplayMu.Lock()
		s.netplayClosed = true
		close(s.netplayQueue)
		s.netplayMu.Unlock()
		s.netplayWG.Wait()
	})
}

// readRecordsLocked returns the latest valid records that fit within limits,
// oldest first.
func readRecordsLocked[T any, P recordPointer[T]](s *reportStore, collection storeCollection, now time.Time, limits storeLimits) ([]T, error) {
	var records []T
	var sizes []int
	start := 0
	total := int64(0)
	var zero T
	err := scanRecordsLocked[T, P](s, collection, now, func(record T, size int) {
		records = append(records, record)
		sizes = append(sizes, size)
		total += int64(size)
		for len(records)-start > limits.records || total > limits.bytes {
			total -= int64(sizes[start])
			records[start] = zero
			start++
		}
		if start > 0 && start >= len(records)-start {
			n := copy(records, records[start:])
			clear(records[n:])
			records = records[:n]
			nSizes := copy(sizes, sizes[start:])
			sizes = sizes[:nSizes]
			start = 0
		}
	})
	if err != nil {
		return nil, err
	}
	if start > 0 {
		n := copy(records, records[start:])
		clear(records[n:])
		records = records[:n]
	}
	return records, nil
}

// scanRecordsLocked visits each valid, unexpired record and its size on disk,
// oldest first. The date of a record ahead of the clock cannot expire it: the
// clock was fast when it was written or is slow now, as it can be just after
// booting. It is at least as old as every later record, so it expires with one.
func scanRecordsLocked[T any, P scannableRecord[T]](s *reportStore, collection storeCollection, now time.Time, visit func(record T, size int)) error {
	if !s.enabled[collection] {
		return errCollectionDisabled
	}
	file, err := os.Open(s.collectionPath(collection))
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if committedSize, pending := s.rollbackSize[collection]; pending {
		size = min(size, committedSize)
	}
	// Include the byte before the window. If it is a newline, the first
	// record inside the window is complete and must survive compaction.
	offset := max(0, size-s.limits.bytes-1)
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return err
	}

	// One extra byte distinguishes a maximum-size final line without a
	// newline from an oversized record that fills the buffer.
	reader := storeReaderPool.Get().(*bufio.Reader)
	reader.Reset(io.LimitReader(file, size-offset))
	defer func() {
		reader.Reset(nil)
		storeReaderPool.Put(reader)
	}()
	if size > s.limits.bytes {
		if _, _, err := readStoreLine(reader); err != nil && err != io.EOF {
			return err
		}
	}
	type sizedRecord struct {
		record T
		size   int
	}
	var ahead []sizedRecord // Not visited until a later record shows their age.
	visitAhead := func() {
		for _, held := range ahead {
			visit(held.record, held.size)
		}
		ahead = nil
	}
	cutoff := now.Add(-collectionRetention(collection))
	futureCutoff := now.Add(storeTimePrecision)
	digests := s.eventDigests[collection]
	var record T
	var zero T
	for {
		line, oversized, readErr := readStoreLine(reader)
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		if !oversized && len(line) > 0 {
			record = zero
			if json.Unmarshal(line, &record) == nil {
				ptr := P(&record)
				ptr.restoreEventID(digests)
				switch recordedAt := ptr.serverTime(); {
				case recordedAt.IsZero(): // Every stored record has a date.
				case recordedAt.After(futureCutoff):
					ahead = append(ahead, sizedRecord{record, len(line)})
				case recordedAt.Before(cutoff):
					ahead = nil
				default:
					visitAhead()
					visit(record, len(line))
				}
			}
		}
		if readErr == io.EOF {
			visitAhead()
			return nil
		}
	}
}

// readStoreLine borrows the reader's buffer until the next read. The buffer
// must be larger than maxStoreLineBytes so every valid line fits in one slice.
func readStoreLine(reader *bufio.Reader) ([]byte, bool, error) {
	line, err := reader.ReadSlice('\n')
	if err != bufio.ErrBufferFull {
		return line, len(line) > maxStoreLineBytes, err
	}
	// Discard the entire oversized line, even if its suffix looks like JSON.
	for err == bufio.ErrBufferFull {
		_, err = reader.ReadSlice('\n')
	}
	return nil, true, err
}

// rewriteRecordsLocked replaces a collection's file with the latest records
// that fit within limits, dropping expired and malformed ones, then rebuilds
// what the store remembers about them.
func rewriteRecordsLocked[T any, P recordPointer[T]](s *reportStore, collection storeCollection, now time.Time, limits storeLimits) error {
	if err := s.finishAppendRollbackLocked(collection); err != nil {
		return err
	}
	records, err := readRecordsLocked[T, P](s, collection, now, limits)
	if err != nil {
		return err
	}
	if err := writeRecordsLocked[T, P](s, collection, records); err != nil {
		// On startup there is no index yet. Even if a replacement file
		// cannot be written, the records we read still count toward limits
		// and must suppress netplay retries. A failed later trim, however,
		// leaves the existing file and its full index intact.
		if _, ready := s.counts[collection]; !ready {
			partial, tailErr := unterminatedStoreLine(s.collectionPath(collection))
			if tailErr != nil {
				return errors.Join(err, tailErr)
			}
			s.needsSeparator[collection] = partial
			indexRecordsLocked[T, P](s, collection, records)
		}
		return err
	}
	delete(s.needsSeparator, collection)
	indexRecordsLocked[T, P](s, collection, records)
	// Rename already changed the live file even if directory sync fails.
	return syncParentDirectory(s.collectionPath(collection))
}

func unterminatedStoreLine(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() == 0 {
		return false, err
	}
	var last [1]byte
	_, err = file.ReadAt(last[:], info.Size()-1)
	return last[0] != '\n', err
}

func indexRecordsLocked[T any, P recordPointer[T]](s *reportStore, collection storeCollection, records []T) {
	s.counts[collection] = len(records)
	s.netplayMu.Lock()
	defer s.netplayMu.Unlock()
	if collection == netplayCollection {
		clear(s.netplayIDs)
	}
	clear(s.dedupe[collection])
	for i := range records {
		header := P(&records[i]).header()
		if collection == netplayCollection {
			s.netplayIDs[header.ID] = struct{}{}
		} else {
			s.dedupe[collection][header.EventID] = dedupeEntry{ID: header.ID, Time: header.ServerTime}
		}
	}
}

func writeRecordsLocked[T any, P recordPointer[T]](s *reportStore, collection storeCollection, records []T) error {
	path := s.collectionPath(collection)
	temp, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		temp.Close()
		if !ok {
			os.Remove(temp.Name())
		}
	}()
	// A stale temporary file can predate the current permissions.
	if err := temp.Chmod(0o600); err != nil {
		return err
	}
	writer := bufio.NewWriter(temp)
	encoder := newStoreEncoder(writer)
	digests := make(map[string]string, len(records))
	for _, record := range records {
		if err := encodeRecord[T, P](s, encoder, collection, record, digests); err != nil {
			return err
		}
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return err
	}
	s.eventDigests[collection] = digests
	ok = true
	return nil
}

func syncParentDirectory(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func (s *reportStore) compactCollectionLocked(collection storeCollection, now time.Time) error {
	switch collection {
	case crashCollection:
		return rewriteRecordsLocked[crashRecord](s, collection, now, s.limits)
	case feedbackCollection:
		return rewriteRecordsLocked[feedbackRecord](s, collection, now, s.limits)
	case gameplayCollection:
		return rewriteRecordsLocked[gameplayRecord](s, collection, now, s.limits)
	case performanceCollection:
		return rewriteRecordsLocked[performanceRecord](s, collection, now, s.limits)
	case netplayCollection:
		return rewriteRecordsLocked[netplayRecord](s, collection, now, s.limits)
	default:
		return errors.New("unknown report collection")
	}
}

// maintain compacts the store when it is due. Compaction needs free disk space,
// and reports are a side job, so a failure is retried instead of being returned:
// it must not keep the server from starting.
func (s *reportStore) maintain(now time.Time) {
	if now.Before(s.nextCompaction) {
		return
	}
	s.nextCompaction = now.Add(storeCompactionInterval)
	if err := s.Compact(now); err != nil {
		slog.Error("Report compaction failed", "error", err)
		s.nextCompaction = now.Add(storeCompactionRetryInterval)
	}
}

// Compact rewrites every collection without its expired and malformed records.
// A collection that fails does not keep the others from being compacted.
func (s *reportStore) Compact(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var failures []error
	for _, collection := range s.collections {
		if err := s.compactCollectionLocked(collection, now); err != nil {
			failures = append(failures, fmt.Errorf("compact %s collection: %w", collection, err))
		}
	}
	return errors.Join(failures...)
}

func readRecords[T any, P recordPointer[T]](s *reportStore, collection storeCollection) ([]T, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return readRecordsLocked[T, P](s, collection, s.now(), s.limits)
}

func (s *reportStore) crashes() ([]crashRecord, error) {
	return readRecords[crashRecord](s, crashCollection)
}

func (s *reportStore) feedback() ([]feedbackRecord, error) {
	return readRecords[feedbackRecord](s, feedbackCollection)
}

func (s *reportStore) gameplay() ([]gameplayRecord, error) {
	return readRecords[gameplayRecord](s, gameplayCollection)
}

func (s *reportStore) performance() ([]performanceRecord, error) {
	return readRecords[performanceRecord](s, performanceCollection)
}

func (s *reportStore) netplay() ([]netplayRecord, error) {
	return readRecords[netplayRecord](s, netplayCollection)
}

// count returns how many records of a collection are retained, and how many of
// them are from since or later.
func (s *reportStore) count(collection storeCollection, since time.Time) (total, recent int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err = scanRecordsLocked(s, collection, s.now(), func(record recordTimestamp, _ int) {
		total++
		if !record.ServerTime.Before(since) {
			recent++
		}
	})
	// A restored file can exceed the record limit until compaction succeeds.
	// The overview must apply the same cap as readRecordsLocked.
	return min(total, s.limits.records), min(recent, s.limits.records), err
}
