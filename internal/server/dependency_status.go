package server

import (
	"sync"
	"zcode2api/internal/server/shared"
)

// Keep settings probes separate from the checks performed during installation.
// Serialize cache misses so opening several settings pages only probes once.
type dependencyStatusCache struct {
	mu      sync.Mutex
	entries map[string]shared.M
}

func (cache *dependencyStatusCache) load(key string, probe func() (shared.M, bool)) shared.M {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if result := cache.entries[key]; result != nil {
		return shared.Clone(result)
	}
	result, reusable := probe()
	if reusable {
		// Path fields can be edited freely; do not retain unlimited snapshots.
		if cache.entries == nil || len(cache.entries) >= 16 {
			cache.entries = make(map[string]shared.M)
		}
		cache.entries[key] = shared.Clone(result)
	}
	return result
}

func (cache *dependencyStatusCache) reset() {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.entries = nil
}
