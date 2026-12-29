// internal/engine/engine.go
package engine

import (
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lofoneh/kvlite/internal/analytics"
	"github.com/lofoneh/kvlite/internal/fsutil"
	"github.com/lofoneh/kvlite/internal/legacy"
	"github.com/lofoneh/kvlite/internal/record"
	"github.com/lofoneh/kvlite/internal/snapshot"
	"github.com/lofoneh/kvlite/internal/store"
	"github.com/lofoneh/kvlite/internal/ttl"
	"github.com/lofoneh/kvlite/internal/wal"
)

// Engine coordinates the in-memory store, WAL, snapshots, TTL, and analytics for persistence.
//
// Locking discipline:
//   - mu is held by every operation that changes data, from reading the current
//     state until the change is in both the WAL and the store. The order of WAL
//     records therefore always matches the order the store saw.
//   - Pure read paths (Get, Keys, Scan, ...) skip mu and rely on store.mu for safety.
//   - compactMu makes compactions run one at a time. It is taken before mu, and
//     mu is only held briefly during a compaction, not while writing to disk.
type Engine struct {
	store            *store.Store
	wal              *wal.WAL
	dir              string
	dirLock          io.Closer
	ttlManager       *ttl.Manager
	analytics        *analytics.Tracker
	scheduler        *analytics.SmartScheduler
	mu               sync.Mutex
	ops              []record.Op // reused by put
	compactMu        sync.Mutex
	compactionTicker *time.Ticker
	stopCompaction   chan struct{}
	compactionWG     sync.WaitGroup

	// Memory limit
	maxMemory  int64
	noEviction bool
	evicted    atomic.Int64 // number of keys removed to stay below the limit

	// Compaction thresholds
	maxWALEntries int64
	maxWALSize    int64

	// Analytics
	enableAnalytics bool
	requestCounter  atomic.Int64 // lock-free request counter for rate tracking
	lastRateCheckNs atomic.Int64 // last rate-check timestamp (UnixNano)
}

// Options for creating an Engine
type Options struct {
	WALPath            string        // Path for WAL files
	SyncMode           bool          // Sync to disk after every write
	MaxWALEntries      int64         // Trigger compaction after this many entries (default: 10000)
	MaxWALSize         int64         // Trigger compaction after this size in bytes (default: 10MB)
	CompactionInterval time.Duration // How often to check for compaction (default: 1 minute)
	TTLCheckInterval   time.Duration // How often to check for expired keys (default: 1 second)
	EnableAnalytics    bool          // Enable AI-powered analytics and smart scheduling
	MaxMemory          int64         // Most memory that keys and values may use, in bytes (0 = unlimited)
	NoEviction         bool          // At MaxMemory, refuse writes instead of removing the least recently used keys
}

// ErrOutOfMemory is returned by writes that need more memory than MaxMemory
var ErrOutOfMemory = errors.New("not enough memory")

// New creates a new Engine and recovers from snapshot + WAL if they exist.
// Data files of kvlite 0.5 and 0.6 are imported.
func New(opts Options) (*Engine, error) {
	if opts.WALPath == "" {
		opts.WALPath = "./data"
	}

	// Set defaults
	if opts.MaxWALEntries == 0 {
		opts.MaxWALEntries = 10000 // 10K entries
	}
	if opts.MaxWALSize == 0 {
		opts.MaxWALSize = 10 * 1024 * 1024 // 10MB
	}
	if opts.CompactionInterval == 0 {
		opts.CompactionInterval = 1 * time.Minute
	}
	if opts.TTLCheckInterval == 0 {
		opts.TTLCheckInterval = 1 * time.Second
	}

	// Create store
	st := store.New()

	// Create analytics if enabled
	var analyticsTracker *analytics.Tracker
	var smartScheduler *analytics.SmartScheduler
	if opts.EnableAnalytics {
		analyticsTracker = analytics.NewTracker()
		st.ExtraPerKey = analytics.BytesPerKey
		smartScheduler = analytics.NewSmartScheduler()
		log.Println("Analytics enabled")
	}

	if err := os.MkdirAll(opts.WALPath, 0700); err != nil {
		return nil, fmt.Errorf("failed to create data directory: %w", err)
	}
	lock, err := fsutil.LockDir(opts.WALPath)
	if err != nil {
		return nil, err
	}

	engine := &Engine{
		store:           st,
		dir:             opts.WALPath,
		dirLock:         lock,
		ttlManager:      ttl.NewManager(st, ttl.Options{CheckInterval: opts.TTLCheckInterval}),
		analytics:       analyticsTracker,
		scheduler:       smartScheduler,
		maxWALEntries:   opts.MaxWALEntries,
		maxWALSize:      opts.MaxWALSize,
		stopCompaction:  make(chan struct{}),
		enableAnalytics: opts.EnableAnalytics,
		maxMemory:       opts.MaxMemory,
		noEviction:      opts.NoEviction,
	}
	engine.lastRateCheckNs.Store(time.Now().UnixNano())

	if err := engine.recover(opts.SyncMode); err != nil {
		lock.Close()
		return nil, fmt.Errorf("failed to recover: %w", err)
	}

	// Start background processes
	engine.compactionTicker = time.NewTicker(opts.CompactionInterval)
	engine.compactionWG.Add(1)
	go engine.compactionLoop()

	engine.ttlManager.Start()

	return engine, nil
}

// recover rebuilds the store from the snapshot and WAL, and opens the WAL
func (e *Engine) recover(syncMode bool) error {
	log.Println("Starting recovery...")

	snap, err := snapshot.Load(e.dir, e.apply)
	if err != nil {
		return err
	}
	firstSeq := uint64(1)
	if snap != nil {
		firstSeq = snap.WALSeq
		log.Printf("Snapshot loaded: %d keys from %s", snap.Keys, snap.CreatedAt.Format(time.RFC3339))
	} else {
		log.Println("No snapshot found")
	}

	if err := e.importLegacy(snap); err != nil {
		return err
	}

	e.wal, err = wal.Open(wal.Options{Dir: e.dir, FirstSeq: firstSeq, SyncMode: syncMode}, e.apply)
	if err != nil {
		return err
	}

	// Only now is it known which keys are really expired (see apply)
	expired := e.store.DeleteExpired()

	log.Printf("Recovery complete: %d keys in store (%d expired), %d WAL entries replayed",
		e.store.Len(), expired, e.wal.Records())
	return e.applyMemoryLimit()
}

// applyMemoryLimit removes keys after a start if there are more than fit into
// the memory limit, because it is lower than before.
func (e *Engine) applyMemoryLimit() error {
	excess := e.store.Memory() - e.maxMemory
	if e.maxMemory == 0 || excess <= 0 {
		return nil
	}
	if e.noEviction {
		log.Printf("WARNING: the data needs %d bytes more than the memory limit. Writes that add data will fail.", excess)
		return nil
	}
	for excess > 0 {
		evicted := e.store.Evict(min(excess, 16<<20)) // each record in the log has to fit into memory
		if err := e.put(evicted); err != nil {
			return err
		}
		excess = e.store.Memory() - e.maxMemory
	}
	return nil
}

// importLegacy converts data written by kvlite 0.5 or 0.6. The new snapshot is
// complete before the old files are touched, and the first WAL segment is only
// created after they are renamed. An interrupted import is therefore either
// repeated or finished on the next start.
func (e *Engine) importLegacy(snap *snapshot.Info) error {
	found, err := legacy.Exists(e.dir)
	if err != nil || !found {
		return err
	}
	hasWAL, err := wal.Exists(e.dir)
	if err != nil {
		return err
	}

	interrupted := snap != nil && snap.WALSeq == 1 && !hasWAL
	if !interrupted {
		if snap != nil || hasWAL {
			// Probably an older version was run on imported data
			return fmt.Errorf("%s has data from both this version (kvlite.snap, kvlite-*.wal) "+
				"and kvlite 0.6 or older (kvlite.snapshot, kvlite.wal); "+
				"move the files you don't want to another directory", e.dir)
		}
		log.Println("Importing data from an older kvlite version...")
		if err := legacy.Load(e.dir, e.apply); err != nil {
			return err
		}
		entries := e.store.Entries()
		if err := e.writeSnapshot(1, entries); err != nil {
			return err
		}
		log.Printf("Imported %d keys", len(entries))
	}
	return legacy.Archive(e.dir)
}

// writeSnapshot saves entries as the state before WAL segment seq. It clears
// each of them once it is saved. Keys that are deleted or replaced meanwhile
// would otherwise stay in memory until the whole snapshot is written.
func (e *Engine) writeSnapshot(seq uint64, entries []store.KeyEntry) error {
	info := snapshot.Info{WALSeq: seq, Keys: len(entries), CreatedAt: time.Now()}
	return snapshot.Write(e.dir, info, func(yield func(record.Op) bool) {
		for i := range entries {
			if !yield(setOp(entries[i])) {
				return
			}
			entries[i] = store.KeyEntry{}
		}
	})
}

func setOp(e store.KeyEntry) record.Op {
	return record.Op{Kind: record.Set, Key: e.Key, Value: e.Entry.Value, ExpiresAt: e.Entry.ExpiresAt}
}

// apply replays one recovered operation. It ignores whether keys have expired:
// a key that looks expired now may have been alive when a later record extended
// its TTL. Expired keys are removed once everything has been replayed.
func (e *Engine) apply(op record.Op) error {
	switch op.Kind {
	case record.Set:
		e.store.SetWithExpiry(op.Key, op.Value, op.ExpiresAt)
	case record.Delete:
		e.store.Delete(op.Key)
	case record.Clear:
		e.store.Clear()
	case record.Expire:
		e.store.SetExpiry(op.Key, op.ExpiresAt)
	default:
		return fmt.Errorf("unknown operation: %d", op.Kind)
	}
	return nil
}

// set stores a value, and removes other keys if there isn't enough memory.
// expiresAt is Unix nanoseconds, 0 means no TTL. The caller must hold e.mu.
func (e *Engine) set(key, value string, expiresAt int64) error {
	return e.setAll(store.KeyEntry{Key: key, Entry: &store.Entry{Value: value, ExpiresAt: expiresAt}})
}

// setAll stores several entries like set, either all of them or none
func (e *Engine) setAll(entries ...store.KeyEntry) error {
	var evicted []store.KeyEntry
	if e.maxMemory > 0 {
		var ok bool
		if evicted, ok = e.store.MakeRoom(entries, e.maxMemory, !e.noEviction); !ok {
			return ErrOutOfMemory
		}
	}
	if err := e.put(evicted, entries...); err != nil {
		return err
	}
	for _, entry := range entries {
		e.recordWrite(entry.Key)
	}
	return nil
}

// put logs the full state of some keys to the WAL, then applies it to the store.
// The caller must hold e.mu, so the two steps are atomic with respect to other
// writes and compaction.
//
// Keys that were evicted from the store to make room are deleted in the same
// record. Otherwise they would come back, with outdated values, after a restart.
func (e *Engine) put(evicted []store.KeyEntry, entries ...store.KeyEntry) error {
	ops := e.ops[:0]
	for _, entry := range evicted {
		ops = append(ops, record.Op{Kind: record.Delete, Key: entry.Key})
	}
	for _, entry := range entries {
		ops = append(ops, setOp(entry))
	}
	err := e.wal.Append(ops...)
	clear(ops) // don't keep the values in memory
	if cap(ops) <= maxRetainedOps {
		e.ops = ops
	}
	if err != nil {
		e.store.SetMany(evicted)
		return err
	}

	e.store.SetMany(entries)
	if len(evicted) > 0 {
		if e.evicted.Add(int64(len(evicted))) == int64(len(evicted)) {
			log.Printf("Memory limit of %d bytes reached. The least recently used keys are removed to make room.", e.maxMemory)
		}
		e.forget(evicted)
	}
	return nil
}

// maxRetainedOps is the capacity up to which Engine.ops is reused
const maxRetainedOps = 1024

// forget drops the access statistics of keys that were removed
func (e *Engine) forget(entries []store.KeyEntry) {
	if e.analytics != nil {
		for _, entry := range entries {
			e.analytics.RemoveKey(entry.Key)
		}
	}
}

// setExpiry logs and applies a new expiration for a key that was just read as
// entry. The caller must hold e.mu.
func (e *Engine) setExpiry(key string, entry *store.Entry, expiresAt int64) error {
	op := record.Op{Kind: record.Expire, Key: key, ExpiresAt: expiresAt}
	if err := e.wal.Append(op); err != nil {
		return err
	}
	// Store the value again rather than changing the expiry: the key may have
	// expired and been removed since it was read, but not on replay.
	e.store.SetWithExpiry(key, entry.Value, expiresAt)
	return nil
}

// expiryAfter converts a TTL to an absolute expiration; ttl <= 0 means no TTL.
func expiryAfter(ttl time.Duration) int64 {
	if ttl <= 0 {
		return 0
	}
	return time.Now().Add(ttl).UnixNano()
}

// Set stores a key-value pair and writes to WAL. Any existing TTL is removed.
func (e *Engine) Set(key, value string) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.set(key, value, 0)
}

// Get retrieves a value by key
func (e *Engine) Get(key string) (string, bool) {
	value, ok := e.store.Get(key) // Store handles lazy expiration

	if e.enableAnalytics && e.analytics != nil {
		// Per-key stats are kept for existing keys only. Otherwise requests
		// for random missing keys would grow memory without limit.
		if ok {
			e.analytics.RecordRead(key)
		} else {
			e.analytics.RecordMiss()
		}
		e.trackRequestRate()
	}

	return value, ok
}

// GetMany returns the entries of several keys at the same moment. They are nil
// for keys that don't exist.
func (e *Engine) GetMany(keys []string) []*store.Entry {
	entries := e.store.GetMany(keys)
	if e.AnalyticsEnabled() {
		for i, entry := range entries {
			if entry != nil {
				e.analytics.RecordRead(keys[i])
			} else {
				e.analytics.RecordMiss()
			}
			e.trackRequestRate()
		}
	}
	return entries
}

// SetWithTTL stores a key-value pair with TTL and writes to WAL.
// The TTL is encoded into the WAL record so it survives restarts and compaction.
func (e *Engine) SetWithTTL(key, value string, ttl time.Duration) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.set(key, value, expiryAfter(ttl))
}

// SetMany stores the pairs key, value, key, value, ... without TTL. Others see
// either all of the changes or none, also after a crash.
func (e *Engine) SetMany(pairs []string) error {
	entries := make([]store.KeyEntry, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		entries = append(entries, store.KeyEntry{Key: pairs[i], Entry: store.NewEntry(pairs[i+1])})
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	return e.setAll(entries...)
}

// Condition decides whether a change is made, given the current entry of the
// key, or nil if there is none.
type Condition func(current *store.Entry) bool

// Conditions
func IfMissing(current *store.Entry) bool { return current == nil }
func IfExists(current *store.Entry) bool  { return current != nil }
func IfValue(value string) Condition {
	return func(current *store.Entry) bool { return current != nil && current.Value == value }
}
func IfNotValue(value string) Condition {
	return func(current *store.Entry) bool { return current == nil || current.Value != value }
}

// SetOptions are the options of SetIf
type SetOptions struct {
	If        Condition // nil means always
	ExpiresAt int64     // Unix nanoseconds, 0 means never
	KeepTTL   bool      // keep the expiration of the current entry instead
}

// SetIf stores a value if a condition is met. Nothing can change the key in
// between. It returns the entry before the change, or nil if there was none.
func (e *Engine) SetIf(key, value string, opts SetOptions) (old *store.Entry, stored bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	old, _ = e.store.GetEntry(key)
	if opts.If != nil && !opts.If(old) {
		return old, false, nil
	}
	expiresAt := opts.ExpiresAt
	if opts.KeepTTL && old != nil {
		expiresAt = old.ExpiresAt
	}
	if err := e.set(key, value, expiresAt); err != nil {
		return old, false, err
	}
	return old, true, nil
}

// Expire sets the TTL of an existing key and writes to WAL.
// Returns false if the key doesn't exist.
func (e *Engine) Expire(key string, ttl time.Duration) (bool, error) {
	return e.ExpireAt(key, expiryAfter(ttl))
}

// ExpireAt sets when an existing key expires (Unix nanoseconds, 0 means never).
// A key whose time has passed is deleted. Returns false if there is no such key.
func (e *Engine) ExpireAt(key string, expiresAt int64) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	entry, ok := e.store.GetEntry(key)
	if !ok {
		return false, nil
	}
	if expiresAt != 0 && expiresAt <= time.Now().UnixNano() {
		return true, e.remove(key)
	}
	return true, e.setExpiry(key, entry, expiresAt)
}

// IncrBy atomically adjusts the integer value of key by delta and returns the
// new value. Missing keys are treated as 0. Non-integer values return an error.
// An existing TTL is kept.
func (e *Engine) IncrBy(key string, delta int64) (int64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	current, expiresAt := int64(0), int64(0)
	if entry, ok := e.store.GetEntry(key); ok {
		parsed, err := strconv.ParseInt(entry.Value, 10, 64)
		if err != nil {
			return 0, errors.New("value is not an integer or out of range")
		}
		current, expiresAt = parsed, entry.ExpiresAt
	}
	newVal := current + delta
	if delta > 0 && newVal < current || delta < 0 && newVal > current {
		return 0, errors.New("increment or decrement would overflow")
	}

	if err := e.set(key, strconv.FormatInt(newVal, 10), expiresAt); err != nil {
		return 0, err
	}
	return newVal, nil
}

// Append atomically appends suffix to the value at key and returns the new
// total length. Missing keys start from "". An existing TTL is kept.
func (e *Engine) Append(key, suffix string) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	current, expiresAt := "", int64(0)
	if entry, ok := e.store.GetEntry(key); ok {
		current, expiresAt = entry.Value, entry.ExpiresAt
	}
	newVal := current + suffix

	if err := e.set(key, newVal, expiresAt); err != nil {
		return 0, err
	}
	return len(newVal), nil
}

// Persist removes the TTL of a key and writes to WAL.
// Returns false if the key doesn't exist or has no TTL.
func (e *Engine) Persist(key string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	entry, ok := e.store.GetEntry(key)
	if !ok || entry.ExpiresAt == 0 {
		return false, nil
	}
	if err := e.setExpiry(key, entry, 0); err != nil {
		return false, err
	}
	return true, nil
}

// TTL returns the remaining time to live for a key
func (e *Engine) TTL(key string) time.Duration {
	return e.store.TTL(key)
}

// ExpiresAt returns when a key expires (Unix nanoseconds, 0 means never), and
// whether it exists. Unlike Get, it doesn't count as an access.
func (e *Engine) ExpiresAt(key string) (int64, bool) {
	entry, ok := e.store.GetEntry(key)
	if !ok {
		return 0, false
	}
	return entry.ExpiresAt, true
}

// Keys returns all keys matching the pattern
func (e *Engine) Keys(pattern string) []string {
	return e.store.Keys(pattern)
}

// Scan returns some of the keys matching pattern, and the cursor for the next
// call. See store.Scan.
func (e *Engine) Scan(cursor int, pattern string, count int) (int, []string) {
	return e.store.Scan(cursor, pattern, count)
}

// remove logs and applies the deletion of keys. The caller must hold e.mu.
func (e *Engine) remove(keys ...string) error {
	ops := make([]record.Op, len(keys))
	for i, key := range keys {
		ops[i] = record.Op{Kind: record.Delete, Key: key}
	}
	if err := e.wal.Append(ops...); err != nil {
		return err
	}
	e.store.DeleteMany(keys)
	if e.analytics != nil {
		for _, key := range keys {
			e.analytics.RemoveKey(key)
		}
	}
	return nil
}

// Delete removes a key-value pair and writes to WAL
func (e *Engine) Delete(key string) (bool, error) {
	old, err := e.DeleteIf(key, nil)
	return old != nil && err == nil, err
}

// DeleteIf removes a key if a condition is met, or always if it is nil. Nothing
// can change the key in between. It returns the deleted entry, or nil if
// nothing was deleted.
func (e *Engine) DeleteIf(key string, cond Condition) (*store.Entry, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	entry, ok := e.store.GetEntry(key)
	if !ok || cond != nil && !cond(entry) {
		return nil, nil
	}
	if err := e.remove(key); err != nil {
		return nil, err
	}
	return entry, nil
}

// DeleteMany removes several keys and returns how many of them existed. Others
// see either all of the changes or none, also after a crash.
func (e *Engine) DeleteMany(keys []string) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	found := make(map[string]struct{}, len(keys)) // a key can be given twice
	for _, key := range keys {
		if _, ok := e.store.GetEntry(key); ok {
			found[key] = struct{}{}
		}
	}
	if len(found) == 0 {
		return 0, nil
	}
	return len(found), e.remove(slices.Collect(maps.Keys(found))...)
}

// Clear removes all keys and writes to WAL
func (e *Engine) Clear() error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if err := e.wal.Append(record.Op{Kind: record.Clear}); err != nil {
		return err
	}
	e.store.Clear()
	if e.analytics != nil {
		e.analytics.RetainKeys(func(string) bool { return false })
	}
	return nil
}

// Len returns the number of keys in the store
func (e *Engine) Len() int {
	return e.store.Len()
}

// MemoryStats describes the memory of keys and values
type MemoryStats struct {
	Used    int64 // estimate, in bytes
	Limit   int64 // 0 means unlimited
	Evicted int64 // keys removed since the start to stay below the limit
}

// Memory returns how much memory keys and values use
func (e *Engine) Memory() MemoryStats {
	return MemoryStats{Used: e.store.Memory(), Limit: e.maxMemory, Evicted: e.evicted.Load()}
}

// Sync forces a sync of the WAL to disk
func (e *Engine) Sync() error {
	return e.wal.Sync()
}

// Close stops background work, flushes the WAL to disk and closes it.
// Waits for any in-flight compaction to finish first.
func (e *Engine) Close() error {
	log.Println("Closing engine...")

	if e.ttlManager != nil {
		e.ttlManager.Stop()
	}

	close(e.stopCompaction)
	if e.compactionTicker != nil {
		e.compactionTicker.Stop()
	}
	e.compactionWG.Wait()

	err := e.wal.Close()
	if lerr := e.dirLock.Close(); err == nil {
		err = lerr
	}
	if err != nil {
		return fmt.Errorf("failed to close engine: %w", err)
	}
	log.Println("Engine closed")
	return nil
}

// WALSize returns the current size of the WAL in bytes, and an error if the
// WAL has stopped accepting writes.
func (e *Engine) WALSize() (int64, error) {
	return e.wal.Size(), e.wal.Err()
}

// compactionLoop runs in the background and triggers compaction when needed
func (e *Engine) compactionLoop() {
	defer e.compactionWG.Done()
	for {
		select {
		case <-e.compactionTicker.C:
			if e.needsCompaction() {
				log.Println("Compaction triggered by background checker")
				if err := e.Compact(); err != nil {
					log.Printf("Compaction failed: %v", err)
				}
			}
		case <-e.stopCompaction:
			return
		}
	}
}

// needsCompaction checks if compaction should be triggered
func (e *Engine) needsCompaction() bool {
	entries, size := e.wal.Records(), e.wal.Size()

	// Check hard limits first
	if entries >= e.maxWALEntries || size >= e.maxWALSize {
		return true
	}

	// If analytics enabled, use smart scheduling: compact early if this is a
	// good time and we're approaching the limits
	if e.enableAnalytics && e.scheduler != nil && e.scheduler.ShouldCompactNow() > 0.7 {
		return entries >= e.maxWALEntries/2 || size >= e.maxWALSize/2
	}

	return false
}

// Compact writes a snapshot and removes the WAL records it replaces.
//
// Writes are only paused while switching to a new WAL segment and copying
// pointers to the current entries. The snapshot is written without holding any
// lock. If anything fails or the process stops, the old snapshot and all WAL
// segments are still there, so nothing is lost.
func (e *Engine) Compact() error {
	e.compactMu.Lock()
	defer e.compactMu.Unlock()

	log.Println("Starting compaction...")
	start := time.Now()
	walSizeBefore := e.wal.Size()

	// Flush most of the log while writes continue, so that Rotate, which
	// flushes the rest, doesn't pause them for long
	if err := e.wal.Sync(); err != nil {
		return err
	}

	e.mu.Lock()
	pauseStart := time.Now()
	seq, err := e.wal.Rotate()
	if err != nil {
		e.mu.Unlock()
		return err
	}
	entries := e.store.Entries()
	pause := time.Since(pauseStart)
	e.mu.Unlock()

	if err := e.writeSnapshot(seq, entries); err != nil {
		return err
	}
	if err := e.wal.RemoveBefore(seq); err != nil {
		return err
	}

	// Drop stats for keys that have expired. A tracked key was written at some
	// point, so between compactions leftovers are limited by the WAL length.
	if e.analytics != nil {
		e.analytics.RetainKeys(func(key string) bool {
			_, live := e.store.GetEntry(key)
			return live
		})
	}

	elapsed := time.Since(start)
	log.Printf("Compaction complete: %d keys in %v (writes paused for %v)", len(entries), elapsed, pause)

	// Record compaction event for analytics
	if e.enableAnalytics && e.scheduler != nil {
		e.scheduler.RecordCompaction(analytics.CompactionEvent{
			Timestamp:    start,
			Hour:         start.Hour(),
			DayOfWeek:    int(start.Weekday()),
			RequestRate:  0, // Would need to track this
			Duration:     elapsed,
			KeyCount:     len(entries),
			WALSize:      walSizeBefore,
			UserImpact:   pause.Seconds() * 1000, // ms
			WasAutomatic: true,
		})
	}

	return nil
}

// ForceCompact manually triggers compaction
func (e *Engine) ForceCompact() error {
	return e.Compact()
}

// CompactionStats returns statistics about compaction state
func (e *Engine) CompactionStats() map[string]any {
	// Read immutable config fields without lock (set once during init, never change)
	enableAnalytics := e.enableAnalytics
	analyticsTracker := e.analytics
	scheduler := e.scheduler

	walEntryCount, walSize := e.wal.Records(), e.wal.Size()
	maxWALEntries, maxWALSize := e.maxWALEntries, e.maxWALSize
	ttlStats := e.ttlManager.Stats()

	stats := map[string]any{
		"wal_entries":       walEntryCount,
		"wal_size":          walSize,
		"max_wal_entries":   maxWALEntries,
		"max_wal_size":      maxWALSize,
		"needs_compaction":  walEntryCount >= maxWALEntries || walSize >= maxWALSize,
		"ttl_total_expired": ttlStats.TotalExpired,
		"ttl_last_check":    ttlStats.LastCheckTime,
		"ttl_checks":        ttlStats.ChecksPerformed,
	}

	// Add analytics stats if enabled
	if enableAnalytics && analyticsTracker != nil {
		globalStats := analyticsTracker.GetGlobalStats()
		stats["analytics_enabled"] = true
		stats["total_reads"] = globalStats["total_reads"]
		stats["total_writes"] = globalStats["total_writes"]
		stats["read_write_ratio"] = globalStats["read_write_ratio"]

		if scheduler != nil {
			stats["should_compact_score"] = scheduler.ShouldCompactNow()
		}
	}

	return stats
}

// recordWrite updates the access statistics
func (e *Engine) recordWrite(key string) {
	if e.AnalyticsEnabled() {
		e.analytics.RecordWrite(key)
		e.trackRequestRate()
	}
}

// trackRequestRate tracks request rate for smart scheduling.
// Lock-free so it can be called from inside Set/SetWithTTL without re-entering e.mu.
func (e *Engine) trackRequestRate() {
	if !e.enableAnalytics || e.scheduler == nil {
		return
	}

	count := e.requestCounter.Add(1)
	nowNs := time.Now().UnixNano()
	lastNs := e.lastRateCheckNs.Load()
	elapsedNs := nowNs - lastNs

	if elapsedNs < int64(time.Second) {
		return
	}

	// Only one goroutine wins the swap and records the rate; the rest skip.
	if !e.lastRateCheckNs.CompareAndSwap(lastNs, nowNs) {
		return
	}
	rate := float64(count) / (float64(elapsedNs) / float64(time.Second))
	e.scheduler.RecordRequestRate(rate)
	e.requestCounter.Store(0)
}

// AnalyticsEnabled reports whether access statistics are collected
func (e *Engine) AnalyticsEnabled() bool {
	return e.enableAnalytics && e.analytics != nil
}

// GetKeyStats returns analytics for a specific key
func (e *Engine) GetKeyStats(key string) *analytics.KeyStats {
	if !e.enableAnalytics || e.analytics == nil {
		return nil
	}
	return e.analytics.GetStats(key)
}

// GetHotKeys returns the N most accessed keys
func (e *Engine) GetHotKeys(n int) []*analytics.KeyStats {
	if !e.enableAnalytics || e.analytics == nil {
		return nil
	}
	return e.analytics.GetHotKeys(n)
}

// SuggestTTL suggests TTL for a key based on access patterns
func (e *Engine) SuggestTTL(key string) time.Duration {
	if !e.enableAnalytics || e.analytics == nil {
		return 0
	}
	return e.analytics.SuggestTTL(key)
}

// DetectAnomalies detects unusual access patterns
func (e *Engine) DetectAnomalies() []string {
	if !e.enableAnalytics || e.analytics == nil {
		return nil
	}
	return e.analytics.DetectAnomalies()
}
