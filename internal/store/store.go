package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Sentinel errors returned by Store operations. ErrNotFound means no item
// carries that ID; ErrStale means the item no longer matches the review.
var (
	ErrNotFound = errors.New("work item not found")
	ErrStale    = errors.New("work item is stale")
)

// Store is a durable, mutex-guarded work item store. Every mutation is
// written atomically to the file at path, so restarts keep queued and
// completed work.
type Store struct {
	mu    sync.Mutex
	path  string
	items map[string]WorkItem
}

// Open loads the work store at path, creating the file on the first write. A
// missing file starts an empty store.
func Open(path string) (*Store, error) {
	store := &Store{path: path, items: make(map[string]WorkItem)}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read work store: %w", err)
	}
	if err == nil {
		if err := json.Unmarshal(data, &store.items); err != nil {
			return nil, fmt.Errorf("decode work store: %w", err)
		}
	}
	return store, nil
}

// Dispatch queues a comment and returns the stored item. Dispatching the same
// repository, review, and comment twice is idempotent and returns the existing item.
func (s *Store) Dispatch(input DispatchInput, repository, revision string) (WorkItem, error) {
	item, _, err := s.DispatchNew(input, repository, revision)
	return item, err
}

// DispatchNew is Dispatch plus the created flag, which reports whether the
// item was newly queued. It returns ErrStale when the revision does not match
// the review's current revision.
func (s *Store) DispatchNew(input DispatchInput, repository, revision string) (WorkItem, bool, error) {
	if input.ReviewID == "" || input.CommentID == "" || input.Comment == "" || input.DiffRevision == "" {
		return WorkItem{}, false, errors.New("review_id, comment_id, comment, and diff_revision are required")
	}
	if input.StartLine < 0 || input.EndLine < input.StartLine {
		return WorkItem{}, false, errors.New("invalid line range")
	}
	path, err := safePath(repository, input.FilePath)
	if err != nil {
		return WorkItem{}, false, err
	}
	if input.DiffRevision != revision {
		return WorkItem{}, false, ErrStale
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := workItemID(repository, input.ReviewID, input.CommentID)
	if existing, ok := s.items[id]; ok {
		return existing, false, nil
	}
	now := time.Now().UTC()
	item := WorkItem{ID: id, ReviewID: input.ReviewID, CommentID: input.CommentID, HunkID: input.HunkID, Repository: repository, FilePath: path, StartLine: input.StartLine, EndLine: input.EndLine, AnchorContext: input.AnchorContext, Comment: input.Comment, DiffRevision: input.DiffRevision, Status: StatusQueued, CreatedAt: now, UpdatedAt: now}
	s.items[id] = item
	if err := s.persist(); err != nil {
		delete(s.items, id)
		return WorkItem{}, false, err
	}
	return item, true, nil
}

// Has reports whether an item with this ID is already queued.
func (s *Store) Has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.items[id]
	return ok
}

// List returns every work item. The order is unspecified because items are
// collected from a map.
func (s *Store) List() []WorkItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := make([]WorkItem, 0, len(s.items))
	for _, item := range s.items {
		items = append(items, item)
	}
	return items
}

// Get returns the item with this ID, or ErrNotFound.
func (s *Store) Get(id string) (WorkItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.items[id]
	if !ok {
		return WorkItem{}, ErrNotFound
	}
	return item, nil
}

// Claim marks an item delivered to agent. Repeating the claim as the same
// agent is safe; another agent cannot take over a claimed item.
func (s *Store) Claim(id, agent string) (WorkItem, error) {
	if strings.TrimSpace(agent) == "" {
		return WorkItem{}, errors.New("agent is required")
	}
	return s.update(id, func(item *WorkItem) error {
		if item.Status == StatusStale {
			return ErrStale
		}
		if item.ClaimedBy != "" && item.ClaimedBy != agent {
			return errors.New("work item already claimed")
		}
		item.ClaimedBy = agent
		item.Status = StatusDelivered
		return nil
	})
}

// Acknowledge marks a claimed item as working. The agent must be the one that
// claimed the item.
func (s *Store) Acknowledge(id, agent string) (WorkItem, error) {
	return s.update(id, func(item *WorkItem) error {
		if item.Status == StatusStale {
			return ErrStale
		}
		if item.ClaimedBy != agent || agent == "" {
			return errors.New("work item must be claimed by this agent")
		}
		item.Status = StatusWorking
		item.AcknowledgedAt = time.Now().UTC()
		return nil
	})
}

// MarkStale records that an item can no longer be acted on, usually because
// its Hunk session disappeared or its diff revision changed.
func (s *Store) MarkStale(id string) (WorkItem, error) {
	return s.update(id, func(item *WorkItem) error {
		item.Status = StatusStale
		return nil
	})
}

// Complete records an agent result and moves the item to StatusReady. A
// revision or repository mismatch marks the item stale instead. Affected paths
// must stay inside the repository.
func (s *Store) Complete(id, agent, repository, revision string, result Result) (WorkItem, error) {
	for _, changed := range result.AffectedPaths {
		if _, err := safePath(repository, changed); err != nil {
			return WorkItem{}, err
		}
	}
	return s.update(id, func(item *WorkItem) error {
		if item.Status == StatusStale || item.DiffRevision != revision || item.Repository != repository {
			item.Status = StatusStale
			return ErrStale
		}
		if item.ClaimedBy != agent || agent == "" {
			return errors.New("work item must be claimed by this agent")
		}
		if result.Status == "" || result.Explanation == "" {
			return errors.New("result status and explanation are required")
		}
		result.DiffRevision = revision
		item.Result = &result
		item.Status = StatusReady
		return nil
	})
}

func (s *Store) update(id string, change func(*WorkItem) error) (WorkItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.items[id]
	if !ok {
		return WorkItem{}, ErrNotFound
	}
	previous := item
	if err := change(&item); err != nil {
		if item.Status != previous.Status {
			item.UpdatedAt = time.Now().UTC()
			s.items[id] = item
			if persistErr := s.persist(); persistErr != nil {
				return WorkItem{}, persistErr
			}
		}
		return WorkItem{}, err
	}
	item.UpdatedAt = time.Now().UTC()
	s.items[id] = item
	if err := s.persist(); err != nil {
		s.items[id] = previous
		return WorkItem{}, err
	}
	return item, nil
}

func (s *Store) persist() error {
	data, err := json.MarshalIndent(s.items, "", "  ")
	if err != nil {
		return fmt.Errorf("encode work store: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return fmt.Errorf("create work store directory: %w", err)
	}
	temp, err := os.CreateTemp(filepath.Dir(s.path), ".hunk-bridge-*.tmp")
	if err != nil {
		return fmt.Errorf("create work store temp file: %w", err)
	}
	name := temp.Name()
	defer os.Remove(name)
	if err := temp.Chmod(0600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, s.path); err != nil {
		return fmt.Errorf("replace work store: %w", err)
	}
	return nil
}

func workItemID(repository, reviewID, commentID string) string {
	root, err := filepath.Abs(repository)
	if err != nil || root == "" {
		return reviewID + ":" + commentID
	}
	return root + ":" + reviewID + ":" + commentID
}

func safePath(repository, path string) (string, error) {
	if filepath.IsAbs(path) || path == "" {
		return "", errors.New("file path must be repository-relative")
	}
	root, err := filepath.Abs(repository)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.Abs(filepath.Join(root, filepath.Clean(path)))
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("file path escapes repository")
	}
	return relative, nil
}
