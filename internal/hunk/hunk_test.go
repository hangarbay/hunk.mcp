package hunk

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hangarbay/hunk.mcp/internal/store"
)

type fakeHunkRunner struct {
	listOutput   []byte
	reviewOutput []byte
	comments     []byte
	notes        []byte
	replyErr     error
	calls        [][]string
}

func (r *fakeHunkRunner) Run(_ context.Context, command string, args ...string) ([]byte, error) {
	if command != "hunk" {
		return nil, fmt.Errorf("unexpected executable %q", command)
	}
	r.calls = append(r.calls, append([]string(nil), args...))
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "session list"):
		return r.listOutput, nil
	case strings.Contains(joined, "session review"):
		if len(args) > 0 && args[len(args)-1] == "same-session" {
			return r.reviewOutput, nil
		}
		if len(args) == 0 || (args[len(args)-1] != "session-1" && args[len(args)-1] != "session-2" && args[len(args)-1] != "other") {
			return nil, fmt.Errorf("missing positional session id: %v", args)
		}
		if args[len(args)-1] == "session-2" {
			return []byte(`{"review":{"sessionId":"session-2","files":[],"reviewNotes":[]}}`), nil
		}
		return r.reviewOutput, nil
	case strings.Contains(joined, "session comment add"):
		return nil, r.replyErr
	case strings.Contains(joined, "session comment list"):
		if strings.Contains(joined, "user") {
			return r.notes, nil
		}
		return r.comments, nil
	default:
		return nil, nil
	}
}

func workItemTestID(repository, session, comment string) string {
	return filepath.Clean(repository) + ":" + session + ":" + comment
}

func TestHunkPollerFindsNewLiveCommentsAndNotes(t *testing.T) {
	repository := t.TempDir()
	workStore, err := store.Open(filepath.Join(t.TempDir(), "work.json"))
	if err != nil {
		t.Fatal(err)
	}
	comments := []byte(`{"comments":[{"commentId":"live-1","filePath":"pkg/a.go","hunkIndex":0,"side":"new","line":4,"summary":"Fix this","rationale":"Avoid nil"}]}`)
	notes := []byte(`{"comments":[{"noteId":"note-1","source":"user","filePath":"pkg/b.go","hunkIndex":1,"newRange":[8,2],"body":"Update this too"},{"noteId":"agent-note","source":"agent","filePath":"pkg/c.go","body":"Do not relay"}]}`)
	runner := &fakeHunkRunner{
		listOutput:   []byte(`{"sessions":[{"sessionId":"session-1","repoRoot":` + quoteJSON(t, repository) + `,"snapshot":{"state":{}}},{"sessionId":"session-2","repoRoot":` + quoteJSON(t, repository) + `,"snapshot":{"state":{}}},{"sessionId":"other","repoRoot":"/different/repo","snapshot":{"state":{}}}]}`),
		reviewOutput: []byte(`{"review":{"sessionId":"session-1","files":[{"path":"pkg/a.go","patch":"@@ change A"},{"path":"pkg/b.go","patch":"@@ change B"}],"reviewNotes":[]}}`),
		comments:     comments,
		notes:        notes,
	}
	poller := &HunkPoller{Runner: runner, Repository: repository, Store: workStore, Command: "hunk"}
	first, err := poller.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.SessionsFound != 3 || first.SessionsMatched != 2 || first.Discovered != 4 || len(first.Queued) != 4 {
		t.Fatalf("expected two newly queued Hunk comments, got %#v", first)
	}
	live, err := workStore.Get(workItemTestID(repository, "session-1", "live-1"))
	if err != nil || live.Comment != "Fix this\n\nAvoid nil" || live.StartLine != 4 || live.FilePath != "pkg/a.go" {
		t.Fatalf("unexpected imported live comment: %#v, %v", live, err)
	}
	note, err := workStore.Get(workItemTestID(repository, "session-1", "note-1"))
	if err != nil || note.StartLine != 8 || note.EndLine != 9 || note.FilePath != "pkg/b.go" {
		t.Fatalf("unexpected imported review note: %#v, %v", note, err)
	}
	if _, err := workStore.Get(workItemTestID(repository, "session-1", "agent-note")); err == nil {
		t.Fatal("agent-authored note was incorrectly relayed")
	}
	if _, err := json.Marshal(first); err != nil {
		t.Fatal(err)
	}

	second, err := poller.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second.SessionsFound != 3 || second.SessionsMatched != 2 || second.Discovered != 0 || len(second.Queued) != 0 || len(workStore.List()) != 4 {
		t.Fatalf("polling duplicated existing work: %#v", second)
	}
	runner.reviewOutput = []byte(`{"review":{"sessionId":"session-1","files":[{"path":"pkg/a.go","patch":"@@ changed A"},{"path":"pkg/b.go","patch":"@@ change B"}],"reviewNotes":[]}}`)
	if _, err := poller.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	stale, err := workStore.Get(workItemTestID(repository, "session-1", "live-1"))
	if err != nil || stale.Status != store.StatusStale {
		t.Fatalf("changed Hunk diff did not mark existing work stale: %#v, %v", stale, err)
	}
}

func TestReplyToCommentUsesTheWorkItemRepository(t *testing.T) {
	repository := t.TempDir()
	runner := &fakeHunkRunner{}
	poller := &HunkPoller{Runner: runner}
	if err := poller.ReplyToComment(context.Background(), repository, "session-1", "comment-1", "Fixed", "agent"); err != nil {
		t.Fatal(err)
	}
	call := strings.Join(runner.calls[0], " ")
	if !strings.Contains(call, "--repo "+repository) || !strings.Contains(call, "session-1 --repo "+repository+" --reply-to comment-1") {
		t.Fatalf("reply did not target its repository and thread: %s", call)
	}
}

func TestHunkPollerQueuesUserRepliesButNotAgentOnes(t *testing.T) {
	repository := t.TempDir()
	workStore, err := store.Open(filepath.Join(t.TempDir(), "work.json"))
	if err != nil {
		t.Fatal(err)
	}
	comments := []byte(`{"comments":[
		{"commentId":"root-1","filePath":"pkg/a.go","hunkIndex":0,"side":"new","line":4,"summary":"Fix this"},
		{"commentId":"agent-reply-1","parentId":"root-1","filePath":"pkg/a.go","hunkIndex":0,"side":"new","line":4,"summary":"Agent answer"}]}`)
	notes := []byte(`{"comments":[
		{"noteId":"user-note-1","source":"user","filePath":"pkg/b.go","hunkIndex":1,"newRange":[8,2],"body":"Root note"},
		{"noteId":"user-reply-1","parentId":"user-note-1","source":"user","filePath":"pkg/b.go","hunkIndex":1,"newRange":[8,2],"body":"Follow-up reply"},
		{"noteId":"agent-note-reply","parentId":"user-note-1","source":"agent","filePath":"pkg/c.go","body":"Agent reply note"}]}`)
	runner := &fakeHunkRunner{
		listOutput:   []byte(`{"sessions":[{"sessionId":"session-1","repoRoot":` + quoteJSON(t, repository) + `,"snapshot":{"state":{}}}]}`),
		reviewOutput: []byte(`{"review":{"sessionId":"session-1","files":[{"path":"pkg/a.go","patch":"@@ patch"}],"reviewNotes":[]}}`),
		comments:     comments,
		notes:        notes,
	}
	poller := &HunkPoller{Runner: runner, Repository: repository, Store: workStore, Command: "hunk"}
	first, err := poller.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Discovered != 3 || len(first.Queued) != 3 {
		t.Fatalf("expected the root comments plus the user reply to queue, got %#v", first)
	}
	reply, err := workStore.Get(workItemTestID(repository, "session-1", "user-reply-1"))
	if err != nil || reply.Comment != "Follow-up reply" {
		t.Fatalf("user follow-up reply was not queued: %#v, %v", reply, err)
	}
	if _, err := workStore.Get(workItemTestID(repository, "session-1", "agent-note-reply")); err == nil {
		t.Fatal("agent-authored reply was queued as new work")
	}
}

func TestHunkPollerMarksItemsStaleWhenSessionDisappears(t *testing.T) {
	repository := t.TempDir()
	workStore, err := store.Open(filepath.Join(t.TempDir(), "work.json"))
	if err != nil {
		t.Fatal(err)
	}
	comments := []byte(`{"comments":[{"commentId":"live-1","filePath":"pkg/a.go","hunkIndex":0,"side":"new","line":4,"summary":"Fix this"}]}`)
	runner := &fakeHunkRunner{
		listOutput:   []byte(`{"sessions":[{"sessionId":"session-1","repoRoot":` + quoteJSON(t, repository) + `,"snapshot":{"state":{}}}]}`),
		reviewOutput: []byte(`{"review":{"sessionId":"session-1","files":[{"path":"pkg/a.go","patch":"@@ patch"}],"reviewNotes":[]}}`),
		comments:     comments,
		notes:        []byte(`{"comments":[]}`),
	}
	poller := &HunkPoller{Runner: runner, Repository: repository, Store: workStore, Command: "hunk"}
	if _, err := poller.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	runner.listOutput = []byte(`{"sessions":[{"sessionId":"session-2","repoRoot":` + quoteJSON(t, repository) + `,"snapshot":{"state":{}}}]}`)
	runner.reviewOutput = []byte(`{"review":{"sessionId":"session-2","files":[{"path":"pkg/a.go","patch":"@@ patch"}],"reviewNotes":[]}}`)
	second, err := poller.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second.Orphaned != 1 {
		t.Fatalf("expected one item orphaned by the Hunk restart, got %#v", second)
	}
	orphan, err := workStore.Get(workItemTestID(repository, "session-1", "live-1"))
	if err != nil || orphan.Status != store.StatusStale {
		t.Fatalf("orphaned item was not marked stale: %#v, %v", orphan, err)
	}
	stopped := &fakeHunkRunner{listOutput: []byte(`{"sessions":[]}`)}
	poller.Runner = stopped
	third, err := poller.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if third.Orphaned != 0 {
		t.Fatalf("a stopped Hunk should not orphan more items: %#v", third)
	}
}

func TestHunkPollerMatchesMultipleRepositoriesAndSeparatesWork(t *testing.T) {
	firstRepository := t.TempDir()
	secondRepository := t.TempDir()
	workStore, err := store.Open(filepath.Join(t.TempDir(), "work.json"))
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeHunkRunner{
		listOutput:   []byte(`{"sessions":[{"sessionId":"same-session","repoRoot":` + quoteJSON(t, firstRepository) + `,"snapshot":{"state":{}}},{"sessionId":"same-session","repoRoot":` + quoteJSON(t, secondRepository) + `,"snapshot":{"state":{}}}]}`),
		reviewOutput: []byte(`{"review":{"files":[{"path":"pkg/a.go","patch":"@@ same"}],"reviewNotes":[]}}`),
		comments:     []byte(`{"comments":[{"commentId":"same-comment","filePath":"pkg/a.go","line":4,"summary":"Fix this"}]}`),
		notes:        []byte(`{"comments":[]}`),
	}
	poller := &HunkPoller{Runner: runner, Repositories: []string{firstRepository, secondRepository}, Store: workStore}
	polled, err := poller.Poll(context.Background())
	if err != nil || polled.SessionsMatched != 2 || len(polled.Queued) != 2 {
		t.Fatalf("expected both child repositories to be polled independently, got %#v, %v", polled, err)
	}
	if len(workStore.List()) != 2 || polled.Queued[0].Repository == polled.Queued[1].Repository {
		t.Fatalf("repository-specific comments collided: %#v", polled.Queued)
	}
}

func TestHunkPollerRejectsInvalidOutputAndCommandFailures(t *testing.T) {
	repository := t.TempDir()
	workStore, err := store.Open(filepath.Join(t.TempDir(), "work.json"))
	if err != nil {
		t.Fatal(err)
	}
	poller := &HunkPoller{Runner: &fakeHunkRunner{listOutput: []byte("not-json")}, Repository: repository, Store: workStore}
	if _, err := poller.Poll(context.Background()); err == nil || !strings.Contains(err.Error(), "decode Hunk session list") {
		t.Fatalf("expected malformed Hunk output error, got %v", err)
	}

	commandRunner := &fakeHunkRunner{listOutput: []byte(`{"sessions":[]}`)}
	poller.Runner = commandRunner
	if _, err := poller.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func quoteJSON(t *testing.T, value string) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
