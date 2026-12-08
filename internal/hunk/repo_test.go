package hunk

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestResolveRepositoryUsesGitWorkTreeRoot(t *testing.T) {
	repository := t.TempDir()
	runGitCommand(t, repository, "init", "-q")
	nested := filepath.Join(repository, "internal", "pkg")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	resolved, err := ResolveRepository(nested)
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(repository)
	if err != nil {
		t.Fatal(err)
	}
	got, err := filepath.EvalSymlinks(resolved)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("resolved %q to %q, want work tree root %q", nested, got, want)
	}
}

func TestResolveRepositoryFallsBackOutsideGit(t *testing.T) {
	directory := t.TempDir()
	resolved, err := ResolveRepository(directory)
	if err != nil {
		t.Fatal(err)
	}
	if resolved != directory {
		t.Fatalf("expected %q, got %q", directory, resolved)
	}
}

func TestResolveRepositoryRejectsMissingPath(t *testing.T) {
	if _, err := ResolveRepository(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected an error for a missing path")
	}
	file := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveRepository(file); err == nil {
		t.Fatal("expected an error for a file path")
	}
}

func runGitCommand(t *testing.T, directory string, args ...string) {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = directory
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}
