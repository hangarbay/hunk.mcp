package hunk

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/hangarbay/hunk.mcp/internal/store"
)

// CommandRunner runs a Hunk CLI command and returns its standard output.
// Implementations exist so tests can substitute a fake daemon.
type CommandRunner interface {
	Run(context.Context, string, ...string) ([]byte, error)
}

// ExecRunner runs commands with os/exec. The zero value runs the command it is
// given; an explicit Command overrides it for every call.
type ExecRunner struct {
	Command string
}

// Run executes command with args and returns its output. A failing command
// reports the executable, its arguments, and the underlying error.
func (r ExecRunner) Run(ctx context.Context, command string, args ...string) ([]byte, error) {
	if r.Command != "" {
		command = r.Command
	}
	output, err := exec.CommandContext(ctx, command, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("run %s %s: %w", command, strings.Join(args, " "), err)
	}
	return output, nil
}

// HunkPoller reads Hunk session state and queues new review comments as work
// items. Repositories selects the exact roots to poll, SessionID narrows polling
// to one session, and Store receives repository-scoped work.
type HunkPoller struct {
	Runner       CommandRunner
	Command      string
	Repository   string
	Repositories []string
	Store        *store.Store
	SessionID    string
	LastRevision string
	revisions    map[string]string
	mu           sync.Mutex
}

type HunkSessionSnapshot struct {
	LiveComments []HunkLiveComment `json:"liveComments"`
	ReviewNotes  []HunkReviewNote  `json:"reviewNotes"`
}

type HunkSession struct {
	SessionID string              `json:"sessionId"`
	RepoRoot  string              `json:"repoRoot"`
	Snapshot  HunkSessionSnapshot `json:"snapshot"`
}

type HunkSessionList struct {
	Sessions []HunkSession `json:"sessions"`
}

type HunkLiveComment struct {
	CommentID string `json:"commentId"`
	ParentID  string `json:"parentId"`
	FilePath  string `json:"filePath"`
	HunkIndex int    `json:"hunkIndex"`
	Side      string `json:"side"`
	Line      int    `json:"line"`
	Summary   string `json:"summary"`
	Rationale string `json:"rationale"`
	Author    string `json:"author"`
	CreatedAt string `json:"createdAt"`
}

type HunkReviewNote struct {
	NoteID    string `json:"noteId"`
	ParentID  string `json:"parentId"`
	Source    string `json:"source"`
	FilePath  string `json:"filePath"`
	HunkIndex *int   `json:"hunkIndex"`
	OldRange  [2]int `json:"oldRange"`
	NewRange  [2]int `json:"newRange"`
	Body      string `json:"body"`
	Title     string `json:"title"`
}

type hunkReview struct {
	Review struct {
		SessionID   string           `json:"sessionId"`
		Files       []HunkReviewFile `json:"files"`
		ReviewNotes []HunkReviewNote `json:"reviewNotes"`
	} `json:"review"`
}

type HunkReviewFile struct {
	Path  string `json:"path"`
	Patch string `json:"patch"`
}

// PollResult summarizes one poll: how many sessions were visible, how many
// matched this repository, how many comments were discovered, and which items
// were newly queued.
type PollResult struct {
	SessionsFound   int              `json:"sessions_found"`
	SessionsMatched int              `json:"sessions_matched"`
	Discovered      int              `json:"discovered"`
	Orphaned        int              `json:"orphaned"`
	Queued          []store.WorkItem `json:"queued"`
}

// Poll queries the Hunk CLI once and queues root comments and user review
// notes for configured repositories. Items whose diff revision changed are
// marked stale. Poll is safe for concurrent use.
func (p *HunkPoller) Poll(ctx context.Context) (PollResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Runner == nil || p.Store == nil || (p.Repository == "" && len(p.Repositories) == 0) {
		return PollResult{}, errors.New("Hunk poller requires a command runner, store, and repository")
	}
	repositories := p.Repositories
	if len(repositories) == 0 {
		repositories = []string{p.Repository}
	}
	roots := make(map[string]struct{}, len(repositories))
	for _, repository := range repositories {
		root, err := filepath.Abs(repository)
		if err != nil {
			return PollResult{}, err
		}
		roots[filepath.Clean(root)] = struct{}{}
	}
	command := p.Command
	if command == "" {
		command = "hunk"
	}
	listOutput, err := p.Runner.Run(ctx, command, "session", "list", "--json")
	if err != nil {
		return PollResult{}, err
	}
	var listing HunkSessionList
	if err := json.Unmarshal(listOutput, &listing); err != nil {
		return PollResult{}, fmt.Errorf("decode Hunk session list: %w", err)
	}
	result := PollResult{SessionsFound: len(listing.Sessions), Queued: make([]store.WorkItem, 0)}
	for _, session := range listing.Sessions {
		if session.SessionID == "" || (p.SessionID != "" && session.SessionID != p.SessionID) || !matchesRepository(session.RepoRoot, roots) {
			continue
		}
		result.SessionsMatched++
		reviewOutput, err := p.Runner.Run(ctx, command, "session", "review", "--include-patch", "--include-notes", "--json", session.SessionID)
		if err != nil {
			return result, err
		}
		var review hunkReview
		if err := json.Unmarshal(reviewOutput, &review); err != nil {
			return result, fmt.Errorf("decode Hunk review: %w", err)
		}
		if review.Review.SessionID != "" && review.Review.SessionID != session.SessionID {
			continue
		}
		patches := make(map[string]string, len(review.Review.Files))
		for _, file := range review.Review.Files {
			patches[filepath.ToSlash(file.Path)] = file.Patch
		}
		revision := diffRevision(session.SessionID, patches)
		matchedRepository := filepath.Clean(session.RepoRoot)
		revisionKey := matchedRepository + ":" + session.SessionID
		previousRevision := p.revisions[revisionKey]
		if previousRevision == "" && len(roots) == 1 {
			previousRevision = p.LastRevision
		}
		if previousRevision != "" && previousRevision != revision {
			p.markStale(matchedRepository, session.SessionID, revision)
		}
		if p.revisions == nil {
			p.revisions = make(map[string]string)
		}
		p.revisions[revisionKey] = revision
		p.LastRevision = revision
		commentOutput, err := p.Runner.Run(ctx, command, "session", "comment", "list", "--type", "live", "--json", session.SessionID)
		if err != nil {
			return result, err
		}
		var liveComments struct {
			Comments []HunkLiveComment `json:"comments"`
		}
		if err := json.Unmarshal(commentOutput, &liveComments); err != nil {
			return result, fmt.Errorf("decode Hunk comments: %w", err)
		}
		comments := liveComments.Comments
		for _, snapshotComment := range session.Snapshot.LiveComments {
			if !containsLiveComment(comments, snapshotComment.CommentID) {
				comments = append(comments, snapshotComment)
			}
		}
		for _, comment := range comments {
			if comment.ParentID != "" {
				continue
			}
			if err := p.queueComment(&result, matchedRepository, revision, session.SessionID, comment.CommentID, comment.FilePath, fmt.Sprintf("%s:%d", comment.FilePath, comment.HunkIndex), comment.Line, comment.Line, comment.Summary, comment.Rationale, ""); err != nil {
				return result, err
			}
		}
		noteOutput, err := p.Runner.Run(ctx, command, "session", "comment", "list", "--type", "user", "--json", session.SessionID)
		if err != nil {
			return result, err
		}
		var userNotes struct {
			Comments []HunkReviewNote `json:"comments"`
		}
		if err := json.Unmarshal(noteOutput, &userNotes); err != nil {
			return result, fmt.Errorf("decode Hunk user notes: %w", err)
		}
		notes := userNotes.Comments
		for _, reviewNote := range review.Review.ReviewNotes {
			if reviewNote.Source == "user" && !containsReviewNote(notes, reviewNote.NoteID) {
				notes = append(notes, reviewNote)
			}
		}
		for _, note := range notes {
			if note.Source != "user" {
				continue
			}
			start, end := noteRange(note)
			if err := p.queueComment(&result, matchedRepository, revision, session.SessionID, note.NoteID, note.FilePath, hunkIndexID(note.FilePath, note.HunkIndex), start, end, note.Body, "", note.Title); err != nil {
				return result, err
			}
		}
	}
	if result.SessionsMatched > 0 {
		result.Orphaned = p.markOrphaned(listing.Sessions)
	}
	return result, nil
}

// markOrphaned flags work items whose repository-qualified Hunk session is gone.
// Hunk keeps review notes in session state, so restarting Hunk drops them; those
// items can never be completed or replied to and become stale instead.
func (p *HunkPoller) markOrphaned(sessions []HunkSession) int {
	visible := make(map[string]struct{}, len(sessions))
	for _, session := range sessions {
		visible[filepath.Clean(session.RepoRoot)+":"+session.SessionID] = struct{}{}
	}
	orphaned := 0
	for _, item := range p.Store.List() {
		if item.Status == store.StatusStale {
			continue
		}
		if _, ok := visible[item.Repository+":"+item.ReviewID]; ok {
			continue
		}
		if _, err := p.Store.MarkStale(item.ID); err == nil {
			orphaned++
		}
	}
	return orphaned
}

func (p *HunkPoller) queueComment(result *PollResult, repository, revision, sessionID, commentID, filePath, hunkID string, startLine, endLine int, comment, rationale, anchor string) error {
	if commentID == "" || comment == "" || p.Store.Has(repository+":"+sessionID+":"+commentID) {
		return nil
	}
	text := comment
	if rationale != "" {
		text += "\n\n" + rationale
	}
	input := store.DispatchInput{ReviewID: sessionID, CommentID: commentID, HunkID: hunkID, FilePath: filePath, StartLine: startLine, EndLine: endLine, AnchorContext: anchor, Comment: text, DiffRevision: revision}
	item, created, err := p.Store.DispatchNew(input, repository, revision)
	if err != nil {
		return fmt.Errorf("queue Hunk comment %s: %w", commentID, err)
	}
	result.Discovered++
	if created {
		result.Queued = append(result.Queued, item)
	}
	return nil
}

// ReplyToComment posts an agent response on the Hunk comment thread that
// produced the work item. The comment itself is never edited or deleted; the
// reviewer keeps control of the thread.
func (p *HunkPoller) ReplyToComment(ctx context.Context, repository, sessionID, commentID, summary, author string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Runner == nil {
		return errors.New("Hunk poller requires a command runner")
	}
	if sessionID == "" || commentID == "" || summary == "" {
		return errors.New("session, comment, and summary are required to reply")
	}
	command := p.Command
	if command == "" {
		command = "hunk"
	}
	args := []string{"session", "comment", "add", sessionID, "--repo", repository, "--reply-to", commentID, "--summary", summary}
	if author != "" {
		args = append(args, "--author", author)
	}
	if _, err := p.Runner.Run(ctx, command, args...); err != nil {
		return fmt.Errorf("reply to Hunk comment %s: %w", commentID, err)
	}
	return nil
}

func containsLiveComment(comments []HunkLiveComment, id string) bool {
	for _, comment := range comments {
		if comment.CommentID == id {
			return true
		}
	}
	return false
}

func containsReviewNote(notes []HunkReviewNote, id string) bool {
	for _, note := range notes {
		if note.NoteID == id {
			return true
		}
	}
	return false
}

func (p *HunkPoller) markStale(repository, sessionID, revision string) {
	for _, item := range p.Store.List() {
		if item.Repository == repository && item.ReviewID == sessionID && item.DiffRevision != revision && item.Status != store.StatusReady && item.Status != store.StatusStale {
			_, _ = p.Store.MarkStale(item.ID)
		}
	}
}

func diffRevision(sessionID string, patches map[string]string) string {
	paths := make([]string, 0, len(patches))
	for path := range patches {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	var content strings.Builder
	content.WriteString(sessionID)
	for _, path := range paths {
		content.WriteString("\x00")
		content.WriteString(path)
		content.WriteString("\x00")
		content.WriteString(patches[path])
	}
	sum := sha256.Sum256([]byte(content.String()))
	return hex.EncodeToString(sum[:])
}

func matchesRepository(path string, roots map[string]struct{}) bool {
	if path == "" {
		return false
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	_, matched := roots[filepath.Clean(absolute)]
	return matched
}

func samePath(left, right string) bool {
	if left == "" {
		return false
	}
	leftAbs, leftErr := filepath.Abs(left)
	rightAbs, rightErr := filepath.Abs(right)
	return leftErr == nil && rightErr == nil && filepath.Clean(leftAbs) == filepath.Clean(rightAbs)
}

func noteRange(note HunkReviewNote) (int, int) {
	if note.NewRange[0] > 0 {
		return note.NewRange[0], max(note.NewRange[0], note.NewRange[0]+note.NewRange[1]-1)
	}
	if note.OldRange[0] > 0 {
		return note.OldRange[0], max(note.OldRange[0], note.OldRange[0]+note.OldRange[1]-1)
	}
	return 0, 0
}

func hunkIndexID(path string, index *int) string {
	if index == nil {
		return path
	}
	return fmt.Sprintf("%s:%d", path, *index)
}
