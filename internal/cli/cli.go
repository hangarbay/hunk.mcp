// Package cli wires flags, the durable store, the Hunk CLI poller, and the
// MCP server together, and owns the process exit codes.
package cli

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/hangarbay/hunk.mcp/internal/bridge"
	"github.com/hangarbay/hunk.mcp/internal/hunk"
	"github.com/hangarbay/hunk.mcp/internal/store"
	"github.com/hangarbay/hunk.mcp/internal/version"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

const (
	exitClean   = 0
	exitFailure = 1
)

const usage = `hunk-mcp polls Hunk's local session daemon for review comments and relays
them to coding agents over MCP.

Usage:
  hunk-mcp [options]

Options:
  -repo <path>            repository directory; resolved to its git work tree root
  -session <id>           poll only this Hunk session
  -store <path>           work item store path (default <repo>/.hunk-mcp/work.json)
  -poll-interval <dur>    background poll cadence (default 2s)
  -hunk-command <cmd>     Hunk CLI executable (default "hunk")
  -reply-to-hunk          post agent results on the Hunk thread (default true)
  -h, -help               print this help
      --version           print the version
`

// Run parses args, builds the bridge, and serves MCP over stdio. It returns a
// process exit code; the MCP session ends when stdin closes.
func Run(args []string, stdout, stderr io.Writer) int {
	for _, arg := range args {
		switch arg {
		case "-h", "-help", "--help":
			fmt.Fprint(stdout, usage)
			return exitClean
		case "--version", "-v":
			fmt.Fprintf(stdout, "hunk-mcp %s\n", version.Version)
			return exitClean
		}
	}

	flags := flag.NewFlagSet("hunk-mcp", flag.ContinueOnError)
	flags.SetOutput(stderr)
	repoFlag := flags.String("repo", ".", "repository directory; resolved to its git work tree root")
	storeFlag := flags.String("store", "", "work item store path")
	pollIntervalFlag := flags.Duration("poll-interval", 2*time.Second, "interval for checking Hunk comments and diff changes")
	hunkCommandFlag := flags.String("hunk-command", "hunk", "Hunk CLI executable")
	sessionFlag := flags.String("session", "", "Hunk session ID; defaults to every session matching the repository")
	replyFlag := flags.Bool("reply-to-hunk", true, "post agent results as replies on the Hunk comment thread")
	if err := flags.Parse(args); err != nil {
		return exitFailure
	}

	if err := run(*repoFlag, *storeFlag, *pollIntervalFlag, *hunkCommandFlag, *sessionFlag, *replyFlag); err != nil {
		fmt.Fprintf(stderr, "hunk-mcp: %v\n", err)
		return exitFailure
	}
	return exitClean
}

func run(repoOption, storeOption string, pollInterval time.Duration, hunkCommand, session string, replyOnResult bool) error {
	root, err := hunk.ResolveRepository(repoOption)
	if err != nil {
		return err
	}
	storePath := storeOption
	if storePath == "" {
		storePath = filepath.Join(root, ".hunk-mcp", "work.json")
	} else if !filepath.IsAbs(storePath) {
		storePath = filepath.Join(root, storePath)
	}
	workStore, err := store.Open(storePath)
	if err != nil {
		return err
	}
	poller := &hunk.HunkPoller{
		Runner:     hunk.ExecRunner{},
		Command:    hunkCommand,
		Repository: root,
		Store:      workStore,
		SessionID:  session,
	}
	mcpServer := bridge.NewServer(workStore, bridge.Options{
		Repository:    root,
		Poller:        poller,
		PollInterval:  pollInterval,
		ReplyOnResult: replyOnResult,
		Version:       version.Version,
	}).MCP()
	return mcpserver.ServeStdio(mcpServer)
}
