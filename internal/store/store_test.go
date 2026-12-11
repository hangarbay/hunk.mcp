package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDispatchIsDurableAndIdempotent(t *testing.T) {
	directory := t.TempDir()
	repository := filepath.Join(directory, "repo")
	if err := os.Mkdir(repository, 0700); err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(directory, "state", "work.json")
	store, err := Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	input := DispatchInput{ReviewID: "review", CommentID: "comment", FilePath: "pkg/file.go", StartLine: 1, EndLine: 2, Comment: "Please fix", DiffRevision: "rev1"}
	first, err := store.Dispatch(input, repository, "rev1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Dispatch(input, repository, "rev1")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || len(store.List()) != 1 {
		t.Fatalf("dispatch was not idempotent: %#v %#v", first, second)
	}
	reloaded, err := Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := reloaded.Get(first.ID)
	if err != nil || persisted.Status != StatusQueued {
		t.Fatalf("work item did not persist: %#v, %v", persisted, err)
	}
}

func TestDispatchSeparatesRepositoriesWithSameReviewAndCommentIDs(t *testing.T) {
	firstRepository := t.TempDir()
	secondRepository := t.TempDir()
	workStore, err := Open(filepath.Join(t.TempDir(), "work.json"))
	if err != nil {
		t.Fatal(err)
	}
	input := DispatchInput{ReviewID: "review", CommentID: "comment", FilePath: "file.go", Comment: "Fix this", DiffRevision: "rev"}
	first, err := workStore.Dispatch(input, firstRepository, "rev")
	if err != nil {
		t.Fatal(err)
	}
	second, err := workStore.Dispatch(input, secondRepository, "rev")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == second.ID || len(workStore.List()) != 2 || first.Repository == second.Repository {
		t.Fatalf("repository work items collided: %#v %#v", first, second)
	}
}

func TestWorkLifecycleAndStaleRevision(t *testing.T) {
	repository := t.TempDir()
	store, err := Open(filepath.Join(t.TempDir(), "work.json"))
	if err != nil {
		t.Fatal(err)
	}
	item, err := store.Dispatch(DispatchInput{ReviewID: "r", CommentID: "c", FilePath: "file.go", Comment: "fix", DiffRevision: "rev"}, repository, "rev")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Claim(item.ID, "agent"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Acknowledge(item.ID, "agent"); err != nil {
		t.Fatal(err)
	}
	completed, err := store.Complete(item.ID, "agent", repository, "rev", Result{Status: "implemented", Explanation: "Updated file", AffectedPaths: []string{"file.go"}})
	if err != nil || completed.Status != StatusReady {
		t.Fatalf("completion failed: %#v, %v", completed, err)
	}
	stale, err := store.Dispatch(DispatchInput{ReviewID: "r", CommentID: "stale", FilePath: "file.go", Comment: "old", DiffRevision: "old"}, repository, "rev")
	if !errors.Is(err, ErrStale) || stale.ID != "" {
		t.Fatalf("expected stale revision error, got %#v, %v", stale, err)
	}
}

func TestSafePathRejectsEscape(t *testing.T) {
	if _, err := safePath(t.TempDir(), "../outside"); err == nil {
		t.Fatal("expected traversal to be rejected")
	}
}
