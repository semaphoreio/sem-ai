package testrun

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Reuse and retention windows for the local run cache (contract §3.5).
const (
	ReuseWindow  = 24 * time.Hour
	cacheMaxAge  = 7 * 24 * time.Hour
	cacheMaxRuns = 200
)

// CachedRun is one run this checkout started, kept so a repeated call can
// return it (Phase 1 idempotency) and `test status` can show its inputs.
type CachedRun struct {
	RunID     string            `json:"run_id"`
	Key       string            `json:"key"`
	ProjectID string            `json:"project_id"`
	Project   string            `json:"project"`
	Branch    string            `json:"branch"`
	SHA       string            `json:"sha"`
	URL       string            `json:"url"`
	CreatedAt time.Time         `json:"created_at"`
	Tests     []string          `json:"tests,omitempty"`
	Include   []string          `json:"include,omitempty"`
	Plan      []PlanTarget      `json:"plan"`
	Selection string            `json:"selection,omitempty"`
	Inputs    []InputResolution `json:"inputs"`
	Status    string            `json:"status,omitempty"`
	Outcome   string            `json:"outcome,omitempty"`
}

// Cache is the local run cache at <git common dir>/sem-ai/test-runs.json.
// Failing to read or write it never fails a run.
type Cache struct {
	path string
	Runs []CachedRun `json:"runs"`
}

// CachePath is the cache file for a git common dir.
func CachePath(gitCommonDir string) string {
	return filepath.Join(gitCommonDir, "sem-ai", "test-runs.json")
}

// LoadCache reads the cache, returning an empty one when it's missing or
// unreadable.
func LoadCache(path string) *Cache {
	c := &Cache{path: path}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, c)
	}
	return c
}

// Lookup returns the newest run with the key created within the reuse
// window.
func (c *Cache) Lookup(key string, now time.Time) *CachedRun {
	if c == nil {
		return nil
	}
	var best *CachedRun
	for i := range c.Runs {
		r := &c.Runs[i]
		if r.Key != key || now.Sub(r.CreatedAt) > ReuseWindow {
			continue
		}
		if best == nil || r.CreatedAt.After(best.CreatedAt) {
			best = r
		}
	}
	return best
}

// Find returns the cached run with the id, or nil.
func (c *Cache) Find(runID string) *CachedRun {
	if c == nil {
		return nil
	}
	for i := range c.Runs {
		if c.Runs[i].RunID == runID {
			return &c.Runs[i]
		}
	}
	return nil
}

// NewerOnBranch returns the newest run started after r on the same project
// and branch, or nil.
func (c *Cache) NewerOnBranch(r *CachedRun) *CachedRun {
	if c == nil || r == nil {
		return nil
	}
	var best *CachedRun
	for i := range c.Runs {
		o := &c.Runs[i]
		if o.RunID == r.RunID || o.ProjectID != r.ProjectID || o.Branch != r.Branch || !o.CreatedAt.After(r.CreatedAt) {
			continue
		}
		if best == nil || o.CreatedAt.After(best.CreatedAt) {
			best = o
		}
	}
	return best
}

// Record adds or replaces a run and saves the cache.
func (c *Cache) Record(r CachedRun, now time.Time) {
	if c == nil {
		return
	}
	replaced := false
	for i := range c.Runs {
		if c.Runs[i].RunID == r.RunID {
			c.Runs[i] = r
			replaced = true
		}
	}
	if !replaced {
		c.Runs = append(c.Runs, r)
	}
	c.save(now)
}

// SetResult stores a run's latest status and outcome.
func (c *Cache) SetResult(runID, status, outcome string, now time.Time) {
	r := c.Find(runID)
	if r == nil || (r.Status == status && r.Outcome == outcome) {
		return
	}
	r.Status, r.Outcome = status, outcome
	c.save(now)
}

func (c *Cache) save(now time.Time) {
	if c.path == "" {
		return
	}
	kept := c.Runs[:0]
	for _, r := range c.Runs {
		if now.Sub(r.CreatedAt) <= cacheMaxAge {
			kept = append(kept, r)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].CreatedAt.Before(kept[j].CreatedAt) })
	if len(kept) > cacheMaxRuns {
		kept = kept[len(kept)-cacheMaxRuns:]
	}
	c.Runs = kept

	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.path), ".test-runs-*.json")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return
	}
	if err := os.Rename(tmp.Name(), c.path); err != nil {
		os.Remove(tmp.Name())
	}
}

// Reusable reports whether a finished or unfinished run may be returned
// instead of scheduling a new one (contract §3.5).
func Reusable(status, outcome string) bool {
	if status != StatusDone {
		return true
	}
	switch outcome {
	case OutcomePassed, OutcomeTestsFailed, OutcomeJobFailed:
		return true
	}
	return false
}
