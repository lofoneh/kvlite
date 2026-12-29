// internal/analytics/analytics.go
package analytics

import (
	"sort"
	"sync"
	"time"
)

// KeyStats are the statistics of a single key
type KeyStats struct {
	Key        string
	Reads      int64
	Writes     int64
	LastAccess time.Time
	CreatedAt  time.Time
}

// counters is what the tracker keeps for each key. There can be millions, so
// it has to be small.
type counters struct {
	reads, writes         int64
	lastAccess, createdAt int64 // Unix nanoseconds
}

// BytesPerKey is roughly how much memory the tracker needs for each key: the
// counters and a slot in the map, which is about half empty when keys come and
// go. The key itself is shared with the store.
const BytesPerKey = 100

func (c *counters) stats(key string) *KeyStats {
	return &KeyStats{
		Key:        key,
		Reads:      c.reads,
		Writes:     c.writes,
		LastAccess: time.Unix(0, c.lastAccess),
		CreatedAt:  time.Unix(0, c.createdAt),
	}
}

// Tracker tracks access patterns for all keys
type Tracker struct {
	mu               sync.RWMutex
	keys             map[string]*counters
	totalReads       int64
	totalWrites      int64
	anomalyThreshold float64 // Threshold for anomaly detection
}

// NewTracker creates a new analytics tracker
func NewTracker() *Tracker {
	return &Tracker{
		keys:             make(map[string]*counters),
		anomalyThreshold: 3.0, // 3x standard deviation
	}
}

// recordAccess returns the counters of a key that is being accessed
func (t *Tracker) recordAccess(key string) *counters {
	now := time.Now().UnixNano()
	c, exists := t.keys[key]
	if !exists {
		c = &counters{createdAt: now}
		t.keys[key] = c
	}
	c.lastAccess = now
	return c
}

// RecordRead records a read operation
func (t *Tracker) RecordRead(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.recordAccess(key).reads++
	t.totalReads++
}

// RecordMiss counts a read of a key that doesn't exist, without tracking the key
func (t *Tracker) RecordMiss() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.totalReads++
}

// RecordWrite records a write operation
func (t *Tracker) RecordWrite(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.recordAccess(key)
	c.writes++
	// The store now has this copy of the key. Use the same one, so that the old
	// copy can be freed.
	t.keys[key] = c
	t.totalWrites++
}

// GetStats returns stats for a specific key
func (t *Tracker) GetStats(key string) *KeyStats {
	t.mu.RLock()
	defer t.mu.RUnlock()

	c, exists := t.keys[key]
	if !exists {
		return nil
	}
	return c.stats(key)
}

// GetHotKeys returns the N most accessed keys
func (t *Tracker) GetHotKeys(n int) []*KeyStats {
	t.mu.RLock()
	defer t.mu.RUnlock()

	type keyAccess struct {
		key         string
		totalAccess int64
	}

	accesses := make([]keyAccess, 0, len(t.keys))
	for key, c := range t.keys {
		accesses = append(accesses, keyAccess{key, c.reads + c.writes})
	}

	// Sort by total access count
	sort.Slice(accesses, func(i, j int) bool {
		return accesses[i].totalAccess > accesses[j].totalAccess
	})

	// Return top N
	result := make([]*KeyStats, min(n, len(accesses)))
	for i := range result {
		key := accesses[i].key
		result[i] = t.keys[key].stats(key)
	}
	return result
}

// GetColdKeys returns keys that haven't been accessed recently
func (t *Tracker) GetColdKeys(threshold time.Duration) []*KeyStats {
	t.mu.RLock()
	defer t.mu.RUnlock()

	cutoff := time.Now().Add(-threshold).UnixNano()
	result := make([]*KeyStats, 0)
	for key, c := range t.keys {
		if c.lastAccess < cutoff {
			result = append(result, c.stats(key))
		}
	}
	return result
}

// GetReadWriteRatio returns the read/write ratio for a key
// Returns: ratio (reads/writes), reads, writes
func (t *Tracker) GetReadWriteRatio(key string) (float64, int64, int64) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	c, exists := t.keys[key]
	if !exists {
		return 0, 0, 0
	}
	return float64(c.reads) / float64(max(c.writes, 1)), c.reads, c.writes
}

// SuggestTTL suggests a TTL based on access patterns
func (t *Tracker) SuggestTTL(key string) time.Duration {
	stats := t.GetStats(key)
	if stats == nil {
		return 0
	}

	// If accessed frequently, suggest longer TTL
	totalAccess := stats.Reads + stats.Writes
	age := time.Since(stats.CreatedAt)

	if age == 0 {
		return 1 * time.Hour // Default
	}

	accessRate := float64(totalAccess) / age.Seconds()

	// High access rate = longer TTL
	if accessRate > 1.0 { // More than 1 access/second
		return 24 * time.Hour
	} else if accessRate > 0.1 { // More than 1 access/10 seconds
		return 1 * time.Hour
	} else {
		return 10 * time.Minute
	}
}

// DetectAnomalies detects unusual access patterns
func (t *Tracker) DetectAnomalies() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()

	anomalies := make([]string, 0)

	if len(t.keys) == 0 {
		return anomalies
	}

	// Calculate average access rate
	var totalAccess int64
	for _, c := range t.keys {
		totalAccess += c.reads + c.writes
	}
	avgAccess := float64(totalAccess) / float64(len(t.keys))

	// Find keys with unusually high access
	for key, c := range t.keys {
		if float64(c.reads+c.writes) > avgAccess*t.anomalyThreshold {
			anomalies = append(anomalies, key)
		}
	}
	return anomalies
}

// GetGlobalStats returns overall statistics
func (t *Tracker) GetGlobalStats() map[string]any {
	t.mu.RLock()
	defer t.mu.RUnlock()

	readWriteRatio := 0.0
	if t.totalWrites > 0 {
		readWriteRatio = float64(t.totalReads) / float64(t.totalWrites)
	} else if t.totalReads > 0 {
		readWriteRatio = float64(t.totalReads)
	}

	return map[string]any{
		"total_keys":       len(t.keys),
		"total_reads":      t.totalReads,
		"total_writes":     t.totalWrites,
		"read_write_ratio": readWriteRatio,
	}
}

// Reset clears all statistics
func (t *Tracker) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.keys = make(map[string]*counters)
	t.totalReads = 0
	t.totalWrites = 0
}

// RemoveKey removes statistics for a key (called when key is deleted)
func (t *Tracker) RemoveKey(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	delete(t.keys, key)
}

// RetainKeys removes statistics for every key that keep returns false for.
// Global read and write totals are unaffected.
func (t *Tracker) RetainKeys(keep func(key string) bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for key := range t.keys {
		if !keep(key) {
			delete(t.keys, key)
		}
	}
}
