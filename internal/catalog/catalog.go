package catalog

import (
	"math/bits"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/k0stett/teleboyankeeper/internal/store"
)

type Catalog struct {
	mu      sync.RWMutex
	entries []store.Feature
	byID    map[int64]int
	exact   map[string]int64
	loaded  atomic.Bool
}

// Candidate is a catalog feature together with its distances from a query.
// Both hashes are 64-bit, so each distance is in the inclusive range 0..64.
type Candidate struct {
	Feature       store.Feature
	PHashDistance int
	DHashDistance int
}

// SearchStats describes the inexpensive hash-filter stage. It is returned so
// debug logs can distinguish a strict hash gate from a failed SSIM check.
type SearchStats struct {
	CatalogSize           int
	PHashCandidates       int
	DHashCandidates       int
	HashCandidates        int
	CandidateLimitReached bool
	Nearest               Candidate
	HasNearest            bool
}

func New() *Catalog {
	return &Catalog{byID: make(map[int64]int), exact: make(map[string]int64)}
}

func (c *Catalog) Replace(features []store.Feature) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make([]store.Feature, 0, len(features))
	c.byID = make(map[int64]int, len(features))
	c.exact = make(map[string]int64, len(features))
	for _, feature := range features {
		c.upsertLocked(feature)
	}
	c.loaded.Store(true)
}

func (c *Catalog) Upsert(feature store.Feature) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if feature.Deleted {
		c.deleteLocked(feature.MessageID)
		return
	}
	c.upsertLocked(feature)
}

func (c *Catalog) deleteLocked(messageID int64) {
	index, exists := c.byID[messageID]
	if !exists {
		return
	}
	last := len(c.entries) - 1
	if index != last {
		moved := c.entries[last]
		c.entries[index] = moved
		c.byID[moved.MessageID] = index
	}
	c.entries = c.entries[:last]
	delete(c.byID, messageID)
	c.rebuildExactLocked()
}

func (c *Catalog) upsertLocked(feature store.Feature) {
	if index, exists := c.byID[feature.MessageID]; exists {
		old := c.entries[index]
		c.entries[index] = feature
		if old.PixelHash != feature.PixelHash {
			c.rebuildExactLocked()
		} else {
			c.recordExactLocked(feature)
		}
		return
	}
	c.byID[feature.MessageID] = len(c.entries)
	c.entries = append(c.entries, feature)
	c.recordExactLocked(feature)
}

func (c *Catalog) recordExactLocked(feature store.Feature) {
	if feature.PixelHash == "" {
		return
	}
	current, exists := c.exact[feature.PixelHash]
	if !exists || feature.MessageID < current {
		c.exact[feature.PixelHash] = feature.MessageID
	}
}

func (c *Catalog) rebuildExactLocked() {
	c.exact = make(map[string]int64, len(c.entries))
	for _, feature := range c.entries {
		c.recordExactLocked(feature)
	}
}

func (c *Catalog) Loaded() bool { return c.loaded.Load() }

func (c *Catalog) Count() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}

func (c *Catalog) Exact(pixelHash string) (store.Feature, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	id, ok := c.exact[pixelHash]
	if !ok {
		return store.Feature{}, false
	}
	index, ok := c.byID[id]
	if !ok {
		return store.Feature{}, false
	}
	return c.entries[index], true
}

// Candidates performs a compact in-memory linear scan. XOR + POPCNT on the
// Intel N100 is cheap enough for hundreds of thousands of hashes and avoids
// Redis round-trips and a high-overhead secondary index.
func (c *Catalog) Candidates(pHash, dHash uint64, pThreshold, dThreshold, limit int) []store.Feature {
	candidates, _ := c.Search(pHash, dHash, pThreshold, dThreshold, limit)
	result := make([]store.Feature, len(candidates))
	for i := range candidates {
		result[i] = candidates[i].Feature
	}
	return result
}

// Search returns candidates which pass both inclusive hash thresholds,
// ordered by pHash distance, dHash distance, and oldest message ID. Stats also
// retain the closest catalog entry when no item passes both gates.
func (c *Catalog) Search(pHash, dHash uint64, pThreshold, dThreshold, limit int) ([]Candidate, SearchStats) {
	c.mu.RLock()
	stats := SearchStats{CatalogSize: len(c.entries)}
	items := make([]Candidate, 0, min(limit*2, len(c.entries)))
	for _, feature := range c.entries {
		pDistance := bits.OnesCount64(pHash ^ feature.PHash)
		dDistance := bits.OnesCount64(dHash ^ feature.DHash)
		candidate := Candidate{Feature: feature, PHashDistance: pDistance, DHashDistance: dDistance}
		if !stats.HasNearest || nearerToThreshold(candidate, stats.Nearest, pThreshold, dThreshold) {
			stats.Nearest = candidate
			stats.HasNearest = true
		}
		if pDistance <= pThreshold {
			stats.PHashCandidates++
		}
		if dDistance <= dThreshold {
			stats.DHashCandidates++
		}
		if pDistance > pThreshold || dDistance > dThreshold {
			continue
		}
		items = append(items, candidate)
	}
	c.mu.RUnlock()

	sort.Slice(items, func(i, j int) bool {
		if items[i].PHashDistance != items[j].PHashDistance {
			return items[i].PHashDistance < items[j].PHashDistance
		}
		if items[i].DHashDistance != items[j].DHashDistance {
			return items[i].DHashDistance < items[j].DHashDistance
		}
		return items[i].Feature.MessageID < items[j].Feature.MessageID
	})
	stats.HashCandidates = len(items)
	stats.CandidateLimitReached = len(items) > limit
	if len(items) > limit {
		items = items[:limit]
	}
	return items, stats
}

func nearerToThreshold(candidate, current Candidate, pThreshold, dThreshold int) bool {
	candidateExcess := max(0, candidate.PHashDistance-pThreshold) + max(0, candidate.DHashDistance-dThreshold)
	currentExcess := max(0, current.PHashDistance-pThreshold) + max(0, current.DHashDistance-dThreshold)
	if candidateExcess != currentExcess {
		return candidateExcess < currentExcess
	}
	candidateTotal := candidate.PHashDistance + candidate.DHashDistance
	currentTotal := current.PHashDistance + current.DHashDistance
	if candidateTotal != currentTotal {
		return candidateTotal < currentTotal
	}
	if candidate.PHashDistance != current.PHashDistance {
		return candidate.PHashDistance < current.PHashDistance
	}
	if candidate.DHashDistance != current.DHashDistance {
		return candidate.DHashDistance < current.DHashDistance
	}
	return candidate.Feature.MessageID < current.Feature.MessageID
}
