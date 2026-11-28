package nltest

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// CacheEntry stores the last passing fingerprint for a rule.
type CacheEntry struct {
	Fingerprint string    `json:"fingerprint"`
	Status      Status    `json:"status"`
	Summary     string    `json:"summary,omitempty"`
	DurationMS  int64     `json:"duration_ms,omitempty"`
	PassedAt    time.Time `json:"passed_at"`
}

// Cache persists rule verification fingerprints on disk.
type Cache struct {
	mu      sync.Mutex
	path    string
	Entries map[string]CacheEntry `json:"entries"`
}

// LoadCache loads a cache file from path, returning an empty cache if absent.
func LoadCache(path string) (*Cache, error) {
	c := &Cache{
		path:    path,
		Entries: make(map[string]CacheEntry),
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return c, nil
	}
	if err := json.Unmarshal(data, &c.Entries); err != nil {
		// Backward/structured envelope support.
		var wrapped struct {
			Entries map[string]CacheEntry `json:"entries"`
		}
		if wrapErr := json.Unmarshal(data, &wrapped); wrapErr == nil && wrapped.Entries != nil {
			c.Entries = wrapped.Entries
			return c, nil
		}
		return nil, err
	}
	return c, nil
}

// Hit reports whether ruleID has a passing cache entry matching fingerprint.
func (c *Cache) Hit(ruleID, fingerprint string) (CacheEntry, bool) {
	if c == nil {
		return CacheEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.Entries[ruleID]
	if !ok || entry.Status != StatusPass || entry.Fingerprint != fingerprint {
		return CacheEntry{}, false
	}
	return entry, true
}

// Record stores a passing rule result in memory.
func (c *Cache) Record(ruleID string, entry CacheEntry) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Entries[ruleID] = entry
}

// Save writes the cache atomically to disk.
func (c *Cache) Save() error {
	if c == nil || c.path == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return err
	}
	payload := struct {
		Version int                   `json:"version"`
		Entries map[string]CacheEntry `json:"entries"`
	}{
		Version: 1,
		Entries: c.Entries,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.path), "cache-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, c.path)
}
