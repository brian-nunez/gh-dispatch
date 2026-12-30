// Package state persists ETag cursors, seen event IDs, and recent dispatch run records.
package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const (
	maxSeenPerRepo = 500
	maxRunHistory  = 200
	dirPerm        = 0o750
	filePerm       = 0o600
)

// RunRecord captures the outcome of dispatching a single event to a harness.
type RunRecord struct {
	ID          string    `json:"id"`
	Rule        string    `json:"rule"`
	Repo        string    `json:"repo"`
	EventID     string    `json:"event_id"`
	EventType   string    `json:"event_type"`
	EventNumber int       `json:"event_number,omitempty"`
	EventURL    string    `json:"event_url,omitempty"`
	HeadSHA     string    `json:"head_sha,omitempty"`
	Harness     string    `json:"harness"`
	SessionID   string    `json:"session_id,omitempty"`
	ResumeCmd   string    `json:"resume_cmd,omitempty"`
	WorkDir     string    `json:"work_dir,omitempty"`
	Status      string    `json:"status"`
	Error       string    `json:"error,omitempty"`
	StartedAt   time.Time `json:"started_at"`
	DurationMs  int64     `json:"duration_ms"`
}

type persistedState struct {
	ETags           map[string]string   `json:"etags"`
	Initialized     map[string]bool     `json:"initialized"`
	Seen            map[string][]string `json:"seen"`
	AcknowledgedPRs map[string]string   `json:"acknowledged_prs,omitempty"`
	Runs            []RunRecord         `json:"runs"`
	LastPollAt      time.Time           `json:"last_poll_at"`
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

// RecordRun appends a dispatch run record to the bounded run history.
func (s *Store) RecordRun(rec RunRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if rec.Repo != "" && rec.EventNumber > 0 {
		delete(s.data.AcknowledgedPRs, PRKey(rec.Repo, rec.EventNumber))
	}

	s.data.Runs = append(s.data.Runs, rec)
	if len(s.data.Runs) > maxRunHistory {
		s.data.Runs = s.data.Runs[len(s.data.Runs)-maxRunHistory:]
	}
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
