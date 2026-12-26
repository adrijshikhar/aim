package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aim-cli/aim/internal/logger"
	"github.com/aim-cli/aim/internal/merge"
	"github.com/aim-cli/aim/internal/oauth"
)

type diskCacheData struct {
	Version   string            `json:"version"`
	UpdatedAt time.Time         `json:"updated_at"`
	Reports   map[string]Report `json:"reports"`
}

const DefaultTTL = 15 * time.Minute

type CacheStore struct {
	mu           sync.RWMutex
	filePath     string
	ttl          time.Duration
	reports      map[string]Report
	refusalStore *oauth.RefusalStore
}

func NewCacheStore(baseDir string, ttl time.Duration) *CacheStore {
	filePath := filepath.Join(baseDir, "cache", "usage.json")
	store := &CacheStore{
		filePath:     filePath,
		ttl:          ttl,
		reports:      make(map[string]Report),
		refusalStore: oauth.NewRefusalStore(baseDir),
	}
	store.load()
	return store
}

// RefusalStore returns the configured OAuth refusal store, or nil if none set.
func (c *CacheStore) RefusalStore() *oauth.RefusalStore {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.refusalStore
}

// SetRefusalStore sets the OAuth refusal store used for 24h backoff checks.
func (c *CacheStore) SetRefusalStore(s *oauth.RefusalStore) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refusalStore = s
}

func key(agent, profile string) string {
	return agent + ":" + profile
}

func (c *CacheStore) load() {
	c.mu.Lock()
	defer c.mu.Unlock()

	data, err := os.ReadFile(c.filePath)
	if err != nil {
		return
	}

	var d diskCacheData
	if err := json.Unmarshal(data, &d); err != nil {
		return
	}
	if d.Reports != nil {
		c.reports = d.Reports
	}
}

func (c *CacheStore) Get(agent, profile string) (Report, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	rep, ok := c.reports[key(agent, profile)]
	if !ok {
		return Report{}, false
	}

	if time.Since(rep.FetchedAt) > c.ttl {
		return Report{}, false
	}

	// Deep-copy Windows to avoid mutating shared slice backing array under RLock
	if len(rep.Windows) > 0 {
		windows := make([]LimitWindow, len(rep.Windows))
		copy(windows, rep.Windows)
		for i := range windows {
			if !windows[i].ResetsAt.IsZero() {
				rem := time.Until(windows[i].ResetsAt)
				if rem < 0 {
					rem = 0
				}
				windows[i].ResetsIn = rem
			}
		}
		rep.Windows = windows
	}
	rep.FromCache = true
	return rep, true
}

// GetStale returns the cached report for the given agent and profile even if it has exceeded
// its TTL. This implements stale-while-revalidate for instantaneous UI rendering on launch.
func (c *CacheStore) GetStale(agent, profile string) (Report, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	rep, ok := c.reports[key(agent, profile)]
	if !ok {
		return Report{}, false
	}

	// Deep-copy Windows to avoid mutating shared slice backing array under RLock
	if len(rep.Windows) > 0 {
		windows := make([]LimitWindow, len(rep.Windows))
		copy(windows, rep.Windows)
		for i := range windows {
			if !windows[i].ResetsAt.IsZero() {
				rem := time.Until(windows[i].ResetsAt)
				if rem < 0 {
					rem = 0
				}
				windows[i].ResetsIn = rem
			}
		}
		rep.Windows = windows
	}
	rep.FromCache = true
	return rep, true
}

func (c *CacheStore) Put(report Report) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if report.FetchedAt.IsZero() {
		report.FetchedAt = time.Now()
	}
	report.FromCache = false

	if len(report.Windows) > 0 {
		windows := make([]LimitWindow, len(report.Windows))
		copy(windows, report.Windows)
		report.Windows = windows
	}

	if c.reports == nil {
		c.reports = make(map[string]Report)
	}
	c.reports[key(report.Agent, report.Profile)] = report

	return c.saveAtomic()
}

func (c *CacheStore) Flush(agent string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if agent == "" {
		c.reports = make(map[string]Report)
	} else {
		prefix := agent + ":"
		for k := range c.reports {
			if strings.HasPrefix(k, prefix) {
				delete(c.reports, k)
			}
		}
	}
	if err := c.saveAtomic(); err != nil {
		logger.Debug("[usage] Failed to persist cache after Flush: %v", err)
	}
}

// Delete removes a specific profile report from the cache.
func (c *CacheStore) Delete(agent, profile string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.reports != nil {
		delete(c.reports, key(agent, profile))
	}
	if err := c.saveAtomic(); err != nil {
		logger.Debug("[usage] Failed to persist cache after Delete: %v", err)
	}
}

// Rename updates all cached reports for oldProfile to newProfile.
func (c *CacheStore) Rename(oldProfile, newProfile string) {
	c.RenameAgent("", oldProfile, newProfile)
}

// RenameAgent renames cached usage entries for oldProfile to newProfile. When agent
// is non-empty, only that agent's cache entry is renamed; otherwise all agents move.
func (c *CacheStore) RenameAgent(agent, oldProfile, newProfile string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.reports == nil {
		return
	}
	for k, rep := range c.reports {
		parts := strings.SplitN(k, ":", 2)
		if len(parts) == 2 && parts[1] == oldProfile && (agent == "" || parts[0] == agent) {
			delete(c.reports, k)
			rep.Profile = newProfile
			c.reports[key(parts[0], newProfile)] = rep
		}
	}
	if err := c.saveAtomic(); err != nil {
		logger.Debug("[usage] Failed to persist cache after RenameAgent: %v", err)
	}
}

func (c *CacheStore) saveAtomic() error {
	d := diskCacheData{
		Version:   "1",
		UpdatedAt: time.Now(),
		Reports:   c.reports,
	}

	data, err := json.Marshal(d)
	if err != nil {
		return err
	}

	return merge.AtomicWrite(c.filePath, data, 0o600)
}

// IsStale returns true if the cached report for agent:profile is missing or older than maxAge.
func (c *CacheStore) IsStale(agent, profile string, maxAge time.Duration) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	rep, ok := c.reports[key(agent, profile)]
	if !ok {
		return true
	}
	return time.Since(rep.FetchedAt) > maxAge
}

// CanPrewarm checks whether a background prewarm should be permitted based on a cooldown lock.
// It checks <baseDir>/cache/.prewarm.lock. If the lock was updated within cooldown, it returns false.
// Otherwise, it updates the lock file timestamp and returns true.
func CanPrewarm(baseDir string, cooldown time.Duration) bool {
	lockFile := filepath.Join(baseDir, "cache", ".prewarm.lock")

	if cooldown > 0 {
		fi, err := os.Stat(lockFile)
		if err == nil {
			if time.Since(fi.ModTime()) < cooldown {
				return false
			}
		}
	}

	dir := filepath.Dir(lockFile)
	_ = os.MkdirAll(dir, 0700)

	// Touch/update lock file
	now := time.Now()
	if err := os.WriteFile(lockFile, []byte(now.Format(time.RFC3339)), 0600); err != nil {
		return false
	}
	_ = os.Chtimes(lockFile, now, now)
	return true
}
