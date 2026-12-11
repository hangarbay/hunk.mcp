package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/hangarbay/hunk.mcp/internal/version"
)

func TestRunVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"--version"}, &stdout, &stderr); code != exitClean {
		t.Fatalf("Run returned %d, want %d: %s", code, exitClean, stderr.String())
	}
	if !strings.Contains(stdout.String(), "hunk-mcp "+version.Version) {
		t.Fatalf("version output = %q", stdout.String())
	}
}

func TestRunHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"-help"}, &stdout, &stderr); code != exitClean {
		t.Fatalf("Run returned %d, want %d: %s", code, exitClean, stderr.String())
	}
	if !strings.Contains(stdout.String(), "hunk-mcp [options]") {
		t.Fatalf("help output missing usage: %q", stdout.String())
	}
}

func TestRunRejectsSessionWithMultipleRepositories(t *testing.T) {
	firstRepository := t.TempDir()
	secondRepository := t.TempDir()
	err := run(stringListFlag{firstRepository, secondRepository}, "", 0, "hunk", "session-1", true)
	if err == nil || !strings.Contains(err.Error(), "-session can only be used with one -repo") {
		t.Fatalf("expected multiple-repository session selector error, got %v", err)
	}
}

func TestRunInvalidArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"-unknown"}, &stdout, &stderr); code != exitFailure {
		t.Fatalf("Run returned %d, want %d", code, exitFailure)
	}
}
