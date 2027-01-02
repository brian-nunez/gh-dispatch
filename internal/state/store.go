// Package state persists ETag cursors, seen event IDs, and recent dispatch run records.
package state

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const (
	maxSeenPerRepo    = 500
	maxRunHistory     = 200
	dirPerm           = 0o750
	filePerm          = 0o600
	statusDryRun      = "dry_run"
	statusError       = "error"
	statusOK          = "ok"
	statusRunning     = "running"
	statusInterrupted = "interrupted"
	logsDirName       = "logs"
)

// RepoPollStat tracks polling volume and HTTP 304 cache hit counts for a repository.
type RepoPollStat struct {
	LastPollAt  time.Time `json:"last_poll_at,omitzero"`
	TotalPolls  int64     `json:"total_polls"`
	NotModified int64     `json:"not_modified"`
	Errors      int64     `json:"errors"`
}

// RunRecord captures the outcome of dispatching a single event to a harness.
type RunRecord struct {
	ID             string    `json:"id"`
	Rule           string    `json:"rule"`
	Repo           string    `json:"repo"`
	EventID        string    `json:"event_id"`
	EventType      string    `json:"event_type"`
	EventNumber    int       `json:"event_number,omitempty"`
	EventURL       string    `json:"event_url,omitempty"`
	HeadSHA        string    `json:"head_sha,omitempty"`
	Harness        string    `json:"harness"`
	SessionID      string    `json:"session_id,omitempty"`
	ResumeCmd      string    `json:"resume_cmd,omitempty"`
	WorkDir        string    `json:"work_dir,omitempty"`
	LogPath        string    `json:"log_path,omitempty"`
	Status         string    `json:"status"`
	Error          string    `json:"error,omitempty"`
	InputTokens    int64     `json:"input_tokens,omitempty"`
	OutputTokens   int64     `json:"output_tokens,omitempty"`
	CachedTokens   int64     `json:"cached_tokens,omitempty"`
	TotalTokens    int64     `json:"total_tokens,omitempty"`
	CostUSD        float64   `json:"cost_usd,omitempty"`
	Verdict        string    `json:"verdict,omitempty"`
	Blockers       int       `json:"blockers,omitempty"`
	Warnings       int       `json:"warnings,omitempty"`
	VerdictSummary string    `json:"verdict_summary,omitempty"`
	StartedAt      time.Time `json:"started_at"`
	DurationMs     int64     `json:"duration_ms"`
}

type persistedState struct {
	ETags           map[string]string       `json:"etags"`
	Initialized     map[string]bool         `json:"initialized"`
	Seen            map[string][]string     `json:"seen"`
	AcknowledgedPRs map[string]string       `json:"acknowledged_prs,omitempty"`
	PollStats       map[string]RepoPollStat `json:"poll_stats,omitempty"`
	Runs            []RunRecord             `json:"runs"`
	LastPollAt      time.Time               `json:"last_poll_at"`
}

// Store provides thread-safe, atomic JSON persistence for poller state.
type Store struct {
	mu   sync.Mutex
	path string
	data persistedState
}

// Open loads or initializes a state store inside stateDir.
func Open(stateDir string) (*Store, error) {
	if err := os.MkdirAll(stateDir, dirPerm); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", stateDir, err)
	}

	s := &Store{
		mu:   sync.Mutex{},
		path: filepath.Join(stateDir, "state.json"),
		data: persistedState{
			ETags:           map[string]string{},
			Initialized:     map[string]bool{},
			Seen:            map[string][]string{},
			AcknowledgedPRs: map[string]string{},
			PollStats:       map[string]RepoPollStat{},
			Runs:            nil,
			LastPollAt:      time.Time{},
		},
	}

	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}

		return nil, fmt.Errorf("read state %s: %w", s.path, err)
	}

	if len(raw) == 0 {
		return s, nil
	}

	if unmarshalErr := json.Unmarshal(raw, &s.data); unmarshalErr != nil {
		return nil, fmt.Errorf("parse state %s: %w", s.path, unmarshalErr)
	}

	s.ensureMaps()

	return s, nil
}

func (s *Store) ensureMaps() {
	if s.data.ETags == nil {
		s.data.ETags = map[string]string{}
	}

	if s.data.Initialized == nil {
		s.data.Initialized = map[string]bool{}
	}

	if s.data.Seen == nil {
		s.data.Seen = map[string][]string{}
	}

	if s.data.AcknowledgedPRs == nil {
		s.data.AcknowledgedPRs = map[string]string{}
	}

	if s.data.PollStats == nil {
		s.data.PollStats = map[string]RepoPollStat{}
	}
}

// ETag returns the stored ETag for key.
func (s *Store) ETag(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.data.ETags[key]
}

// SetETag updates the stored ETag for key when non-empty.
func (s *Store) SetETag(key, etag string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if etag != "" {
		s.data.ETags[key] = etag
	}
}

// IsInitialized reports whether the initial baseline poll completed for repo.
func (s *Store) IsInitialized(repo string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.data.Initialized[repo]
}

// MarkInitialized marks repo as having completed its initial baseline poll.
func (s *Store) MarkInitialized(repo string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.data.Initialized[repo] = true
}

// HasSeen reports whether eventID has already been processed for repo.
func (s *Store) HasSeen(repo, eventID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Contains(s.data.Seen[repo], eventID)
}

// MarkSeen records eventID as processed for repo.
func (s *Store) MarkSeen(repo, eventID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	list := s.data.Seen[repo]
	if slices.Contains(list, eventID) {
		return
	}

	list = append(list, eventID)
	if len(list) > maxSeenPerRepo {
		list = list[len(list)-maxSeenPerRepo:]
	}

	s.data.Seen[repo] = list
}

// RecordRun appends or updates a dispatch run record in the bounded run history.
func (s *Store) RecordRun(rec RunRecord) {
	s.UpsertRun(rec)
}

// UpsertRun updates an existing run record with the same ID, or appends it to the bounded history.
func (s *Store) UpsertRun(rec RunRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if rec.Repo != "" && rec.EventNumber > 0 && rec.Status != statusDryRun {
		delete(s.data.AcknowledgedPRs, PRKey(rec.Repo, rec.EventNumber))
	}

	if rec.ID != "" {
		for i := len(s.data.Runs) - 1; i >= 0; i-- {
			if s.data.Runs[i].ID == rec.ID {
				s.data.Runs[i] = rec

				return
			}
		}
	}

	s.data.Runs = append(s.data.Runs, rec)
	if len(s.data.Runs) > maxRunHistory {
		s.data.Runs = s.data.Runs[len(s.data.Runs)-maxRunHistory:]
	}
}

// ReconcileStaleRunning marks any leftover "running" records as "error" with reason
// and returns the number of reconciled records.
func (s *Store) ReconcileStaleRunning(reason string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	reconciled := 0

	for i := range s.data.Runs {
		if s.data.Runs[i].Status != statusRunning {
			continue
		}

		s.data.Runs[i].Status = statusError
		if s.data.Runs[i].Error == "" {
			s.data.Runs[i].Error = reason
		}

		reconciled++
	}

	return reconciled
}

// HasRunForSHA reports whether rule already has a successful or in-progress run for repo#number at headSHA.
func (s *Store) HasRunForSHA(rule, repo string, number int, headSHA string) bool {
	if headSHA == "" || number <= 0 {
		return false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, r := range slices.Backward(s.data.Runs) {
		if r.Rule == rule &&
			r.Repo == repo &&
			r.EventNumber == number &&
			r.HeadSHA == headSHA &&
			(r.Status == statusOK || r.Status == statusRunning) {
			return true
		}
	}

	return false
}

// LastRunForTarget returns the most recent non-dry-run, non-error run for (rule, repo, number).
func (s *Store) LastRunForTarget(rule, repo string, number int) (RunRecord, bool) {
	var zero RunRecord
	if number <= 0 {
		return zero, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, r := range slices.Backward(s.data.Runs) {
		if r.Rule == rule &&
			r.Repo == repo &&
			r.EventNumber == number &&
			r.Status != statusDryRun &&
			r.Status != statusError &&
			r.Status != statusInterrupted {
			return r, true
		}
	}

	return zero, false
}

// FindRun looks up a run record by exact ID, or returns the latest run with a log if id is empty.
func (s *Store) FindRun(id string) (RunRecord, bool) {
	var zero RunRecord

	s.mu.Lock()
	defer s.mu.Unlock()

	if id == "" {
		for _, r := range slices.Backward(s.data.Runs) {
			if r.LogPath != "" {
				return r, true
			}
		}

		if len(s.data.Runs) > 0 {
			return s.data.Runs[len(s.data.Runs)-1], true
		}

		return zero, false
	}

	for _, r := range slices.Backward(s.data.Runs) {
		if r.ID == id {
			return r, true
		}
	}

	return zero, false
}

// WriteRunLog writes harness output to <stateDir>/logs/<runID>.log and returns its path.
func (s *Store) WriteRunLog(runID, content string) (string, error) {
	logsDir := filepath.Join(filepath.Dir(s.path), logsDirName)
	if err := os.MkdirAll(logsDir, dirPerm); err != nil {
		return "", fmt.Errorf("create logs dir %s: %w", logsDir, err)
	}

	logFile := filepath.Join(logsDir, filepath.Base(runID)+".log")
	if err := os.WriteFile(logFile, []byte(content+"\n"), filePerm); err != nil {
		return "", fmt.Errorf("write run log %s: %w", logFile, err)
	}

	return logFile, nil
}

// PRKey returns the canonical lookup key for a pull request ("owner/repo#N").
func PRKey(repo string, number int) string {
	return fmt.Sprintf("%s#%d", repo, number)
}

// IsPRAcknowledged reports whether a completed PR has already been reported and acknowledged.
func (s *Store) IsPRAcknowledged(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, ok := s.data.AcknowledgedPRs[key]

	return ok
}

// AcknowledgePR marks a merged or closed PR as reported so it is omitted from future review catchups.
func (s *Store) AcknowledgePR(key, prState string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.data.AcknowledgedPRs[key] = prState
}

// RecentRuns returns up to limit most recent runs in reverse chronological order.
func (s *Store) RecentRuns(limit int) []RunRecord {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := len(s.data.Runs)
	if limit <= 0 || limit > n {
		limit = n
	}

	out := make([]RunRecord, limit)
	for i := range limit {
		out[i] = s.data.Runs[n-1-i]
	}

	return out
}

// RecordPollResult updates poll count, 304 hit count, and error count for repo.
func (s *Store) RecordPollResult(repo string, notModified, hadError bool, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	stat := s.data.PollStats[repo]
	stat.LastPollAt = at
	stat.TotalPolls++

	if notModified {
		stat.NotModified++
	}

	if hadError {
		stat.Errors++
	}

	s.data.PollStats[repo] = stat
}

// PollStatsSnapshot returns a copy of all recorded per-repo poll metrics.
func (s *Store) PollStatsSnapshot() map[string]RepoPollStat {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[string]RepoPollStat, len(s.data.PollStats))
	maps.Copy(out, s.data.PollStats)

	return out
}

// ActiveWorkDirs returns the set of working directories currently used by in-progress runs.
func (s *Store) ActiveWorkDirs() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := map[string]bool{}

	for _, r := range s.data.Runs {
		if r.Status == statusRunning && r.WorkDir != "" {
			out[r.WorkDir] = true
		}
	}

	return out
}

// ReferencedLogFiles returns the set of log filenames still referenced by run history.
func (s *Store) ReferencedLogFiles() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := map[string]bool{}

	for _, r := range s.data.Runs {
		if r.LogPath != "" {
			out[filepath.Base(r.LogPath)] = true
		}
	}

	return out
}

// ReconcileStaleRunningOlderThan marks in-progress runs older than maxAge as interrupted.
func (s *Store) ReconcileStaleRunningOlderThan(maxAge time.Duration, now time.Time) int {
	if maxAge <= 0 {
		return 0
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	reconciled := 0

	for i := range s.data.Runs {
		r := &s.data.Runs[i]
		if r.Status == statusRunning && !r.StartedAt.IsZero() && now.Sub(r.StartedAt) >= maxAge {
			r.Status = statusInterrupted
			if r.Error == "" {
				r.Error = "marked interrupted by gc"
			}

			reconciled++
		}
	}

	return reconciled
}

// ClearMissingLogPaths clears LogPath on run records whose log file no longer exists on disk.
func (s *Store) ClearMissingLogPaths() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	cleared := 0

	for i := range s.data.Runs {
		if s.data.Runs[i].LogPath == "" {
			continue
		}

		if _, err := os.Stat(s.data.Runs[i].LogPath); os.IsNotExist(err) {
			s.data.Runs[i].LogPath = ""
			cleared++
		}
	}

	return cleared
}

// CountStaleRepos returns how many ETag, seen, initialized, and poll stat entries
// belong to repos outside activeRepos without mutating the store.
func (s *Store) CountStaleRepos(activeRepos map[string]bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	count := 0

	for key := range s.data.ETags {
		if repo := extractRepoFromETagKey(key); repo != "" && !activeRepos[repo] {
			count++
		}
	}

	for repo := range s.data.Initialized {
		if !activeRepos[repo] {
			count++
		}
	}

	for repo := range s.data.Seen {
		if !activeRepos[repo] {
			count++
		}
	}

	for repo := range s.data.PollStats {
		if !activeRepos[repo] {
			count++
		}
	}

	return count
}

// PruneStaleRepos removes ETag, seen, initialized, and poll stat entries for unconfigured repos.
func (s *Store) PruneStaleRepos(activeRepos map[string]bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	pruned := 0

	for key := range s.data.ETags {
		repo := extractRepoFromETagKey(key)
		if repo != "" && !activeRepos[repo] {
			delete(s.data.ETags, key)

			pruned++
		}
	}

	for repo := range s.data.Initialized {
		if !activeRepos[repo] {
			delete(s.data.Initialized, repo)

			pruned++
		}
	}

	for repo := range s.data.Seen {
		if !activeRepos[repo] {
			delete(s.data.Seen, repo)

			pruned++
		}
	}

	for repo := range s.data.PollStats {
		if !activeRepos[repo] {
			delete(s.data.PollStats, repo)

			pruned++
		}
	}

	return pruned
}

func extractRepoFromETagKey(key string) string {
	for _, prefix := range []string{"events:", "workflow_runs:"} {
		if len(key) > len(prefix) && key[:len(prefix)] == prefix {
			return key[len(prefix):]
		}
	}

	return ""
}

// SetLastPoll updates the timestamp of the most recent poll pass.
func (s *Store) SetLastPoll(t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.data.LastPollAt = t
}

// LastPoll returns the timestamp of the most recent poll pass.
func (s *Store) LastPoll() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.data.LastPollAt
}

// Save atomically persists the current state to disk.
func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}

	tmp := s.path + ".tmp"
	if wrErr := os.WriteFile(tmp, raw, filePerm); wrErr != nil {
		return fmt.Errorf("write temp state %s: %w", tmp, wrErr)
	}

	if rnErr := os.Rename(tmp, s.path); rnErr != nil {
		return fmt.Errorf("replace state %s: %w", s.path, rnErr)
	}

	return nil
}
