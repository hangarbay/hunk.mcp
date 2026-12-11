// Package cli wires flags, the durable store, the Hunk CLI poller, and the
// MCP server together, and owns the process exit codes.
package cli

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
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
  -repo <path>            repository directory; repeat for each git work tree root
  -session <id>           poll only this Hunk session (single -repo only)
  -store <path>           work item store path (default <first-repo>/.hunk-mcp/work.json)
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
	var repoFlags stringListFlag
	flags.Var(&repoFlags, "repo", "repository directory; repeat for each git work tree root")
	storeFlag := flags.String("store", "", "work item store path")
	pollIntervalFlag := flags.Duration("poll-interval", 2*time.Second, "interval for checking Hunk comments and diff changes")
	hunkCommandFlag := flags.String("hunk-command", "hunk", "Hunk CLI executable")
	sessionFlag := flags.String("session", "", "Hunk session ID; only valid with one -repo")
	replyFlag := flags.Bool("reply-to-hunk", true, "post agent results as replies on the Hunk comment thread")
	if err := flags.Parse(args); err != nil {
		return exitFailure
	}

	if err := run(repoFlags, *storeFlag, *pollIntervalFlag, *hunkCommandFlag, *sessionFlag, *replyFlag); err != nil {
		fmt.Fprintf(stderr, "hunk-mcp: %v\n", err)
		return exitFailure
	}
	return exitClean
}

type stringListFlag []string

func (f *stringListFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *stringListFlag) Set(value string) error {
	*f = append(*f, value)
	return nil
}

func run(repoOptions stringListFlag, storeOption string, pollInterval time.Duration, hunkCommand, session string, replyOnResult bool) error {
	if len(repoOptions) == 0 {
		repoOptions = stringListFlag{"."}
	}
	if session != "" && len(repoOptions) > 1 {
		return fmt.Errorf("-session can only be used with one -repo")
	}
	roots := make([]string, 0, len(repoOptions))
	seenRoots := make(map[string]struct{}, len(repoOptions))
	for _, option := range repoOptions {
		root, err := hunk.ResolveRepository(option)
		if err != nil {
			return err
		}
		if _, exists := seenRoots[root]; !exists {
			roots = append(roots, root)
			seenRoots[root] = struct{}{}
		}
	}
	storePath := storeOption
	if storePath == "" {
		storePath = filepath.Join(roots[0], ".hunk-mcp", "work.json")
	} else if !filepath.IsAbs(storePath) {
		storePath = filepath.Join(roots[0], storePath)
	}
	workStore, err := store.Open(storePath)
	if err != nil {
		return err
	}
	poller := &hunk.HunkPoller{
		Runner:       hunk.ExecRunner{},
		Command:      hunkCommand,
		Repositories: roots,
		Store:        workStore,
		SessionID:    session,
	}
	mcpServer := bridge.NewServer(workStore, bridge.Options{
		Repositories:  roots,
		Poller:        poller,
		PollInterval:  pollInterval,
		ReplyOnResult: replyOnResult,
		Version:       version.Version,
	}).MCP()
	return mcpserver.ServeStdio(mcpServer)
}
