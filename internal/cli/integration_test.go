//go:build integration

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hangarbay/hunk.mcp/internal/bridge"
	"github.com/hangarbay/hunk.mcp/internal/hunk"
	"github.com/hangarbay/hunk.mcp/internal/store"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

const toolCount = 8

// quietPipeReader reports a closed pipe as EOF, which is what the MCP client
// expects during shutdown.
type quietPipeReader struct {
	reader *io.PipeReader
}

func (r quietPipeReader) Read(buffer []byte) (int, error) {
	count, err := r.reader.Read(buffer)
	if errors.Is(err, io.ErrClosedPipe) {
		return count, io.EOF
	}
	return count, err
}

func (r quietPipeReader) Close() error { return r.reader.Close() }

type harness struct {
	ctx        context.Context
	cancel     context.CancelFunc
	client     *client.Client
	stdio      *transport.Stdio
	initialize *mcp.InitializeResult
	serverDone chan struct{}
	input      *io.PipeWriter
	output     *io.PipeWriter
	pipes      []io.Closer
}

func startServer(t *testing.T, workStore *store.Store, options bridge.Options) *harness {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	serverInput, clientOutput := io.Pipe()
	clientInput, serverOutput := io.Pipe()
	clientLog, serverLog := io.Pipe()
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		_ = mcpserver.NewStdioServer(bridge.NewServer(workStore, options).MCP()).Listen(ctx, serverInput, serverOutput)
		_ = serverLog.Close()
	}()
	stdio := transport.NewIO(quietPipeReader{reader: clientInput}, clientOutput, clientLog)
	if err := stdio.Start(ctx); err != nil {
		cancel()
		t.Fatalf("start MCP transport: %v", err)
	}
	instance := &harness{ctx: ctx, cancel: cancel, stdio: stdio, client: client.NewClient(stdio), serverDone: serverDone, input: clientOutput, output: serverOutput, pipes: []io.Closer{clientInput, clientLog, serverInput, serverOutput, clientOutput, serverLog}}
	var initialize mcp.InitializeRequest
	initialize.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	result, err := instance.client.Initialize(ctx, initialize)
	if err != nil {
		instance.close()
		t.Fatalf("initialize MCP client: %v", err)
	}
	instance.initialize = result
	t.Cleanup(instance.close)
	return instance
}

func (h *harness) close() {
	_ = h.input.Close()
	select {
	case <-h.serverDone:
	case <-time.After(time.Second):
		h.cancel()
		<-h.serverDone
	}
	_ = h.output.Close()
	h.cancel()
	_ = h.stdio.Close()
	for _, pipe := range h.pipes {
		_ = pipe.Close()
	}
}

// fakeHunkRunner stands in for the Hunk CLI so tests control sessions, diffs,
// and comments deterministically.
type fakeHunkRunner struct {
	mu       sync.Mutex
	listRaw  []byte
	repo     string
	sessions []string
	patches  map[string]string
	comments map[string][]hunk.HunkLiveComment
	notes    map[string][]hunk.HunkReviewNote
	replyErr error
	calls    [][]string
}

func newFakeRunner(t *testing.T, repository string, sessions ...string) *fakeHunkRunner {
	t.Helper()
	runner := &fakeHunkRunner{repo: repository, sessions: sessions, patches: map[string]string{}, comments: map[string][]hunk.HunkLiveComment{}, notes: map[string][]hunk.HunkReviewNote{}}
	return runner
}

func (r *fakeHunkRunner) Run(_ context.Context, command string, args ...string) ([]byte, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string(nil), args...))
	defer r.mu.Unlock()
	if command != "hunk" {
		return nil, fmt.Errorf("unexpected Hunk executable %q", command)
	}
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "session list"):
		if r.listRaw != nil {
			return r.listRaw, nil
		}
		sessions := make([]map[string]any, 0, len(r.sessions))
		for _, id := range r.sessions {
			sessions = append(sessions, map[string]any{"sessionId": id, "repoRoot": r.repo, "snapshot": map[string]any{"state": map[string]any{}}})
		}
		return json.Marshal(map[string]any{"sessions": sessions})
	case strings.Contains(joined, "session review"):
		reviewSessionID := args[len(args)-1]
		if len(args) > 0 {
			for _, candidate := range []string{"api-session", "web-session"} {
				if args[len(args)-1] == candidate {
					reviewSessionID = candidate
				}
			}
		}
		files := []map[string]any{}
		if patch, ok := r.patches[reviewSessionID]; ok {
			files = append(files, map[string]any{"path": "pkg/service.go", "patch": patch})
		}
		return json.Marshal(map[string]any{"review": map[string]any{"sessionId": reviewSessionID, "files": files, "reviewNotes": r.notes[reviewSessionID]}})
	case strings.Contains(joined, "session comment list"):
		commentSessionID := args[len(args)-1]
		if r.listRaw != nil && strings.Contains(joined, "--type user") {
			for _, candidate := range []string{"api-session", "web-session"} {
				if strings.HasSuffix(joined, candidate) {
					commentSessionID = candidate
				}
			}
		}
		if strings.Contains(joined, "--type user") {
			return json.Marshal(map[string]any{"comments": r.notes[commentSessionID]})
		}
		return json.Marshal(map[string]any{"comments": r.comments[commentSessionID]})
	case strings.Contains(joined, "session comment add"):
		return nil, r.replyErr
	default:
		return nil, fmt.Errorf("unexpected Hunk command %q", joined)
	}
}

func (r *fakeHunkRunner) addComment(sessionID string, comment hunk.HunkLiveComment) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.comments[sessionID] = append(r.comments[sessionID], comment)
}

func (r *fakeHunkRunner) lastCalls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]string(nil), r.calls...)
}

func (r *fakeHunkRunner) findReply(commentID string) []string {
	for _, call := range r.lastCalls() {
		joined := strings.Join(call, " ")
		if strings.Contains(joined, "session comment add") && strings.Contains(joined, "--reply-to "+commentID) {
			return call
		}
	}
	return nil
}

func TestHunkCommentToAgentChannelIntegration(t *testing.T) {
	repository, diff := prepareRepository(t)
	runner := newFakeRunner(t, repository, "live-session", "idle-session")
	runner.patches["live-session"] = diff
	runner.addComment("live-session", hunk.HunkLiveComment{CommentID: "comment-admin-check", FilePath: "pkg/service.go", HunkIndex: 0, Side: "new", Line: 4, Summary: "Reject admin as a valid value"})

	workStore, err := store.Open(filepath.Join(t.TempDir(), "work.json"))
	if err != nil {
		t.Fatal(err)
	}
	poller := &hunk.HunkPoller{Runner: runner, Repository: repository, Store: workStore, Command: "hunk"}
	instance := start(t, workStore, bridge.Options{Repository: repository, Poller: poller, PollInterval: time.Hour, ReplyOnResult: true})

	if instance.initialize.Capabilities.Experimental["claude/channel"] == nil {
		t.Fatal("server did not advertise the agent channel capability")
	}
	tools, err := instance.client.ListTools(instance.ctx, mcp.ListToolsRequest{})
	if err != nil || len(tools.Tools) != toolCount {
		t.Fatalf("unexpected MCP tools: %d, %v", len(tools.Tools), err)
	}

	polled := invokeTool(t, instance, "poll_hunk", nil)
	var pollResult hunk.PollResult
	decodeInto(t, polled, &pollResult)
	if pollResult.SessionsFound != 2 || pollResult.SessionsMatched != 2 {
		t.Fatalf("expected both sessions to poll: %#v", pollResult)
	}
	item, err := workStore.Get(filepath.Clean(repository) + ":live-session:comment-admin-check")
	if err != nil || item.Comment != "Reject admin as a valid value" || item.FilePath != "pkg/service.go" {
		t.Fatalf("unexpected imported item: %#v, %v", item, err)
	}

	notification := make(chan mcp.JSONRPCNotification, 16)
	instance.stdio.SetNotificationHandler(func(value mcp.JSONRPCNotification) {
		if value.Method == "notifications/claude/channel" {
			notification <- value
		}
	})
	runner.addComment("live-session", hunk.HunkLiveComment{CommentID: "comment-followup", FilePath: "pkg/service.go", HunkIndex: 0, Side: "new", Line: 5, Summary: "Check the next line"})
	invokeTool(t, instance, "poll_hunk", nil)
	select {
	case value := <-notification:
		assertChannelPayload(t, value)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the channel notification")
	}

	status := invokeTool(t, instance, "get_poll_status", nil)
	var pollStatus bridge.PollStatus
	decodeInto(t, status, &pollStatus)
	if pollStatus.SessionsMatched != 2 || pollStatus.Error != "" {
		t.Fatalf("unexpected poll status: %#v", pollStatus)
	}

	claimed := parseItem(t, invokeTool(t, instance, "claim_work_item", map[string]any{"id": filepath.Clean(repository) + ":live-session:comment-followup", "agent": "integration-agent"}))
	if claimed.Comment != "Check the next line" || claimed.Status != store.StatusDelivered {
		t.Fatalf("agent could not claim the polled comment: %#v", claimed)
	}

	runner.patches["live-session"] = diff + "\n@@ revision two"
	invokeTool(t, instance, "poll_hunk", nil)
	stale, err := workStore.Get(filepath.Clean(repository) + ":live-session:comment-followup")
	if err != nil || stale.Status != store.StatusStale {
		t.Fatalf("changed diff did not stale the claimed item: %#v, %v", stale, err)
	}

	runner.sessions = []string{"restarted-session"}
	invokeTool(t, instance, "poll_hunk", nil)
	orphan, err := workStore.Get(filepath.Clean(repository) + ":live-session:comment-admin-check")
	if err != nil || orphan.Status != store.StatusStale {
		t.Fatalf("Hunk restart did not orphan the original session's items: %#v, %v", orphan, err)
	}
}

func TestMCPMultiRepositoryPollingAndWorkRoutingIntegration(t *testing.T) {
	firstRepository, firstDiff := prepareRepository(t)
	secondRepository, secondDiff := prepareRepository(t)
	runner := newFakeRunner(t, "")
	firstRepoJSON, err := json.Marshal(firstRepository)
	if err != nil {
		t.Fatal(err)
	}
	secondRepoJSON, err := json.Marshal(secondRepository)
	if err != nil {
		t.Fatal(err)
	}
	runner.listRaw = []byte(`{"sessions":[{"sessionId":"api-session","repoRoot":` + string(firstRepoJSON) + `,"snapshot":{"state":{}}},{"sessionId":"web-session","repoRoot":` + string(secondRepoJSON) + `,"snapshot":{"state":{}}}]}`)
	runner.patches["api-session"] = firstDiff
	runner.patches["web-session"] = secondDiff
	runner.addComment("api-session", hunk.HunkLiveComment{CommentID: "same-comment", FilePath: "pkg/service.go", Line: 3, Summary: "Fix API"})
	runner.addComment("web-session", hunk.HunkLiveComment{CommentID: "same-comment", FilePath: "pkg/service.go", Line: 3, Summary: "Fix web"})
	workStore, err := store.Open(filepath.Join(t.TempDir(), "work.json"))
	if err != nil {
		t.Fatal(err)
	}
	poller := &hunk.HunkPoller{Runner: runner, Repositories: []string{firstRepository, secondRepository}, Store: workStore, Command: "hunk"}
	instance := start(t, workStore, bridge.Options{Repositories: []string{firstRepository, secondRepository}, Poller: poller, PollInterval: time.Hour, ReplyOnResult: true})

	response := invokeTool(t, instance, "poll_hunk", nil)
	var polled hunk.PollResult
	decodeInto(t, response, &polled)
	if polled.SessionsMatched != 2 {
		t.Fatalf("expected sessions from both configured repositories, got %#v", polled)
	}
	items := workStore.List()
	if len(items) != 2 || items[0].ID == items[1].ID {
		t.Fatalf("same comment IDs in separate repositories collided: %#v", items)
	}

	assertToolError(t, invokeTool(t, instance, "dispatch_review_comment", map[string]any{"review_id": "manual", "comment_id": "no-repo", "file_path": "pkg/service.go", "comment": "Needs a repository", "diff_revision": "rev"}), "repository is required")
	item := items[0]
	item = parseItem(t, invokeTool(t, instance, "claim_work_item", map[string]any{"id": item.ID, "agent": "integration-agent"}))
	item = parseItem(t, invokeTool(t, instance, "acknowledge_work_item", map[string]any{"id": item.ID, "agent": "integration-agent"}))
	completedResult := invokeTool(t, instance, "submit_work_result", map[string]any{"id": item.ID, "agent": "integration-agent", "status": "implemented", "explanation": "Fixed in the selected child", "affected_paths": []string{"pkg/service.go"}, "diff_revision": item.DiffRevision})
	var completed bridge.CompleteResponse
	decodeInto(t, completedResult, &completed)
	if !completed.Replied || completed.Repository != item.Repository {
		t.Fatalf("result was not scoped back to its originating repository: %#v", completed)
	}
	reply := runner.findReply(item.CommentID)
	if reply == nil || !strings.Contains(strings.Join(reply, " "), "--repo "+item.Repository) {
		t.Fatalf("Hunk reply did not target originating repository %s: %#v", item.Repository, runner.lastCalls())
	}
}

func TestMCPWorkItemLifecycleIntegration(t *testing.T) {
	repository := t.TempDir()
	storePath := filepath.Join(t.TempDir(), "work.json")
	workStore, err := store.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	instance := start(t, workStore, bridge.Options{Repository: repository, PollInterval: time.Hour})

	tools, err := instance.client.ListTools(instance.ctx, mcp.ListToolsRequest{})
	if err != nil || len(tools.Tools) != toolCount {
		t.Fatalf("unexpected MCP tools: %d, %v", len(tools.Tools), err)
	}
	if instance.initialize.Capabilities.Experimental["claude/channel"] == nil {
		t.Fatal("channel capability missing from the initialize result")
	}

	item := parseItem(t, invokeTool(t, instance, "dispatch_review_comment", map[string]any{"review_id": "review-1", "comment_id": "comment-1", "hunk_id": "pkg/file.go:1", "file_path": "pkg/file.go", "start_line": 10, "end_line": 12, "anchor_context": "func existing()", "comment": "Handle the edge case", "diff_revision": "revision-1"}))
	if item.Status != store.StatusQueued || item.StartLine != 10 || item.EndLine != 12 {
		t.Fatalf("unexpected dispatched item: %#v", item)
	}

	assertToolError(t, invokeTool(t, instance, "get_work_item", map[string]any{"id": "missing"}), "work item not found")
	assertToolError(t, invokeTool(t, instance, "claim_work_item", map[string]any{"id": "missing", "agent": "agent"}), "work item not found")
	assertToolError(t, invokeTool(t, instance, "acknowledge_work_item", map[string]any{"id": item.ID, "agent": "wrong"}), "must be claimed")
	assertToolError(t, invokeTool(t, instance, "claim_work_item", map[string]any{"id": item.ID, "agent": " "}), "agent is required")

	item = parseItem(t, invokeTool(t, instance, "claim_work_item", map[string]any{"id": item.ID, "agent": "agent"}))
	if item.Status != store.StatusDelivered {
		t.Fatalf("claim status = %q, want %q", item.Status, store.StatusDelivered)
	}
	assertToolError(t, invokeTool(t, instance, "claim_work_item", map[string]any{"id": item.ID, "agent": "other"}), "already claimed")
	assertToolError(t, invokeTool(t, instance, "submit_work_result", map[string]any{"id": item.ID, "agent": "agent", "status": "implemented", "explanation": "ok", "affected_paths": []string{"../outside"}, "diff_revision": "revision-1"}), "escapes repository")
	assertToolError(t, invokeTool(t, instance, "submit_work_result", map[string]any{"id": item.ID, "agent": "wrong", "status": "implemented", "explanation": "ok", "diff_revision": "revision-1"}), "must be claimed")

	item = parseItem(t, invokeTool(t, instance, "acknowledge_work_item", map[string]any{"id": item.ID, "agent": "agent"}))
	if item.Status != store.StatusWorking || item.AcknowledgedAt.IsZero() {
		t.Fatalf("unexpected acknowledged item: %#v", item)
	}
	item = parseItem(t, invokeTool(t, instance, "submit_work_result", map[string]any{"id": item.ID, "agent": "agent", "status": "implemented", "explanation": "Added validation", "affected_paths": []string{"pkg/file.go"}, "diff_revision": "revision-1"}))
	if item.Status != store.StatusReady || item.Result == nil || len(item.Result.AffectedPaths) != 1 {
		t.Fatalf("unexpected completed item: %#v", item)
	}

	listed := invokeTool(t, instance, "list_work_items", nil)
	var items []store.WorkItem
	decodeInto(t, listed, &items)
	if len(items) != 1 || items[0].Status != store.StatusReady {
		t.Fatalf("unexpected list result: %#v", items)
	}

	reloaded, err := store.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := reloaded.Get(item.ID)
	if err != nil || persisted.Status != store.StatusReady || persisted.Result == nil {
		t.Fatalf("item did not survive a store restart: %#v, %v", persisted, err)
	}
}

func TestMCPDispatchRejectsInvalidInputIntegration(t *testing.T) {
	repository := t.TempDir()
	workStore, err := store.Open(filepath.Join(t.TempDir(), "work.json"))
	if err != nil {
		t.Fatal(err)
	}
	runner := newFakeRunner(t, repository)
	runner.listRaw = []byte("not-json")
	instance := start(t, workStore, bridge.Options{Repository: repository, Poller: &hunk.HunkPoller{Runner: runner, Repository: repository, Store: workStore}, PollInterval: time.Hour})

	assertToolError(t, invokeTool(t, instance, "dispatch_review_comment", map[string]any{"review_id": "review", "comment_id": "missing-fields"}), "required")
	assertToolError(t, invokeTool(t, instance, "poll_hunk", nil), "decode Hunk session list")
	time.Sleep(10 * time.Millisecond)
	status := invokeTool(t, instance, "get_poll_status", nil)
	var pollStatus bridge.PollStatus
	decodeInto(t, status, &pollStatus)
	if !strings.Contains(pollStatus.Error, "decode Hunk session list") {
		t.Fatalf("poll error was not exposed: %#v", pollStatus)
	}
	assertToolError(t, invokeTool(t, instance, "dispatch_review_comment", map[string]any{"review_id": "review", "comment_id": "traversal", "file_path": "../outside", "comment": "bad", "diff_revision": "rev"}), "escapes repository")
	assertToolError(t, invokeTool(t, instance, "dispatch_review_comment", map[string]any{"review_id": "review", "comment_id": "absolute", "file_path": filepath.Join(repository, "file.go"), "comment": "bad", "diff_revision": "rev"}), "repository-relative")
	if len(workStore.List()) != 0 {
		t.Fatalf("invalid dispatches created work: %#v", workStore.List())
	}
}

func TestMCPCompletionWithChangedRevisionMarksItemStaleIntegration(t *testing.T) {
	repository := t.TempDir()
	workStore, err := store.Open(filepath.Join(t.TempDir(), "work.json"))
	if err != nil {
		t.Fatal(err)
	}
	instance := start(t, workStore, bridge.Options{Repository: repository, PollInterval: time.Hour})
	item := parseItem(t, invokeTool(t, instance, "dispatch_review_comment", map[string]any{"review_id": "review", "comment_id": "comment", "file_path": "file.go", "comment": "fix", "diff_revision": "revision-1"}))
	item = parseItem(t, invokeTool(t, instance, "claim_work_item", map[string]any{"id": item.ID, "agent": "agent"}))

	assertToolError(t, invokeTool(t, instance, "submit_work_result", map[string]any{"id": item.ID, "agent": "agent", "status": "implemented", "explanation": "changed", "diff_revision": "revision-2"}), "stale")
	persisted, err := workStore.Get(item.ID)
	if err != nil || persisted.Status != store.StatusStale || persisted.Result != nil {
		t.Fatalf("revision mismatch did not persist stale state: %#v, %v", persisted, err)
	}
	assertToolError(t, invokeTool(t, instance, "claim_work_item", map[string]any{"id": item.ID, "agent": "agent"}), "stale")
}

func TestMCPSubmitResultRepliesToHunkThreadIntegration(t *testing.T) {
	repository := t.TempDir()
	workStore, err := store.Open(filepath.Join(t.TempDir(), "work.json"))
	if err != nil {
		t.Fatal(err)
	}
	runner := newFakeRunner(t, repository)
	instance := start(t, workStore, bridge.Options{Repository: repository, Poller: &hunk.HunkPoller{Runner: runner, Repository: repository, Store: workStore}, PollInterval: time.Hour, ReplyOnResult: true})

	completed := completeWork(t, instance, "rev-1", "Fixed the edge case")
	if !completed.Replied {
		t.Fatalf("expected the bridge to reply on the Hunk thread: %#v", completed)
	}
	reply := runner.findReply(completed.CommentID)
	if reply == nil {
		t.Fatalf("expected a Hunk comment reply, got calls %#v", runner.lastCalls())
	}
	if !strings.Contains(strings.Join(reply, " "), "Fixed the edge case") {
		t.Fatalf("reply is missing the explanation: %#v", reply)
	}
	if completed.Status != store.StatusReady || completed.Result == nil {
		t.Fatalf("result was not recorded: %#v", completed.WorkItem)
	}
}

func TestMCPSubmitResultReportsReplyFailureIntegration(t *testing.T) {
	repository := t.TempDir()
	workStore, err := store.Open(filepath.Join(t.TempDir(), "work.json"))
	if err != nil {
		t.Fatal(err)
	}
	runner := newFakeRunner(t, repository)
	runner.replyErr = fmt.Errorf("hunk daemon unavailable")
	instance := start(t, workStore, bridge.Options{Repository: repository, Poller: &hunk.HunkPoller{Runner: runner, Repository: repository, Store: workStore}, PollInterval: time.Hour, ReplyOnResult: true})

	completed := completeWork(t, instance, "rev-2", "Patched it")
	if completed.Replied || !strings.Contains(completed.ReplyError, "hunk daemon unavailable") {
		t.Fatalf("reply failure was not reported: %#v", completed)
	}
	if completed.Status != store.StatusReady {
		t.Fatalf("reply failure discarded the recorded result: %#v", completed.WorkItem)
	}
}

func start(t *testing.T, workStore *store.Store, options bridge.Options) *harness {
	t.Helper()
	return startServer(t, workStore, options)
}

func completeWork(t *testing.T, instance *harness, revision, explanation string) bridge.CompleteResponse {
	t.Helper()
	item := parseItem(t, invokeTool(t, instance, "dispatch_review_comment", map[string]any{"review_id": "review-1", "comment_id": "comment-1", "file_path": "pkg/file.go", "start_line": 3, "end_line": 3, "comment": "Fix the edge case", "diff_revision": revision}))
	item = parseItem(t, invokeTool(t, instance, "claim_work_item", map[string]any{"id": item.ID, "agent": "agent"}))
	item = parseItem(t, invokeTool(t, instance, "acknowledge_work_item", map[string]any{"id": item.ID, "agent": "agent"}))
	response := invokeTool(t, instance, "submit_work_result", map[string]any{"id": item.ID, "agent": "agent", "status": "implemented", "explanation": explanation, "affected_paths": []string{"pkg/file.go"}, "diff_revision": revision})
	var completed bridge.CompleteResponse
	decodeInto(t, response, &completed)
	return completed
}

func invokeTool(t *testing.T, instance *harness, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	request := mcp.CallToolRequest{}
	request.Params.Name = name
	request.Params.Arguments = args
	response, err := instance.client.CallTool(instance.ctx, request)
	if err != nil {
		t.Fatalf("call MCP tool %q: %v", name, err)
	}
	return response
}

func parseItem(t *testing.T, response *mcp.CallToolResult) store.WorkItem {
	t.Helper()
	var item store.WorkItem
	decodeInto(t, response, &item)
	return item
}

func decodeInto(t *testing.T, response *mcp.CallToolResult, target any) {
	t.Helper()
	if response.IsError {
		t.Fatalf("MCP tool returned an error: %s", toolText(t, response))
	}
	if err := json.Unmarshal([]byte(toolText(t, response)), target); err != nil {
		t.Fatalf("decode MCP tool response: %v", err)
	}
}

func assertToolError(t *testing.T, response *mcp.CallToolResult, want string) {
	t.Helper()
	if !response.IsError {
		t.Fatalf("expected an MCP tool error containing %q, got success: %s", want, toolText(t, response))
	}
	if text := toolText(t, response); !strings.Contains(text, want) {
		t.Fatalf("error %q does not contain %q", text, want)
	}
}

func toolText(t *testing.T, response *mcp.CallToolResult) string {
	t.Helper()
	if len(response.Content) != 1 {
		t.Fatalf("expected one text block, got %d", len(response.Content))
	}
	text, ok := response.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("expected MCP text content, got %T", response.Content[0])
	}
	return text.Text
}

// assertChannelPayload mirrors Crush's validation: content plus a
// map[string]string meta with no unknown fields.
func assertChannelPayload(t *testing.T, notification mcp.JSONRPCNotification) {
	t.Helper()
	raw, err := json.Marshal(notification.Params.AdditionalFields)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	var payload struct {
		Content string            `json:"content"`
		Meta    map[string]string `json:"meta"`
	}
	if err := decoder.Decode(&payload); err != nil {
		t.Fatalf("channel payload rejected: %v (payload %s)", err, raw)
	}
	if payload.Content == "" || payload.Meta["work_item_id"] == "" {
		t.Fatalf("channel payload is missing content or identity: %#v", payload)
	}
}

func prepareRepository(t *testing.T) (string, string) {
	t.Helper()
	repository := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repository, 0700); err != nil {
		t.Fatal(err)
	}
	runGit(t, repository, "init", "-q")
	runGit(t, repository, "config", "user.email", "bridge-test@example.invalid")
	runGit(t, repository, "config", "user.name", "Bridge Integration")
	filePath := filepath.Join(repository, "pkg", "service.go")
	if err := os.MkdirAll(filepath.Dir(filePath), 0700); err != nil {
		t.Fatal(err)
	}
	before := "package pkg\n\nfunc Validate(value string) bool {\n\treturn value != \"\"\n}\n"
	if err := os.WriteFile(filePath, []byte(before), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repository, "add", "pkg/service.go")
	runGit(t, repository, "commit", "-qm", "initial")
	updated := "package pkg\n\nfunc Validate(value string) bool {\n\treturn value != \"\" && value != \"admin\"\n}\n"
	if err := os.WriteFile(filePath, []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}
	diff, err := gitOutput(repository, "diff", "--", "pkg/service.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "+\treturn value != \"\" && value != \"admin\"") {
		t.Fatalf("fixture diff is missing the update:\n%s", diff)
	}
	return repository, diff
}

func runGit(t *testing.T, directory string, args ...string) {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = directory
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
	}
}

func gitOutput(directory string, args ...string) (string, error) {
	command := exec.Command("git", args...)
	command.Dir = directory
	output, err := command.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}
