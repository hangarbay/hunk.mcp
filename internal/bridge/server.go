package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hangarbay/hunk.mcp/internal/hunk"
	"github.com/hangarbay/hunk.mcp/internal/store"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// PollStatus is the outcome of the most recent poll, including why a poll saw
// no matching sessions.
type PollStatus struct {
	LastPollAt      time.Time `json:"last_poll_at,omitempty"`
	SessionsFound   int       `json:"sessions_found"`
	SessionsMatched int       `json:"sessions_matched"`
	Discovered      int       `json:"discovered"`
	Queued          int       `json:"queued"`
	Orphaned        int       `json:"orphaned"`
	Error           string    `json:"error,omitempty"`
}

// CompleteResponse reports a submitted result plus whether the bridge posted
// the result back onto the Hunk comment thread.
type CompleteResponse struct {
	store.WorkItem
	Replied    bool   `json:"replied"`
	ReplyError string `json:"reply_error,omitempty"`
}

// Server exposes the bridge as MCP tools over stdio and pushes newly queued
// work to connected agents through notifications/claude/channel.
type Server struct {
	store         *store.Store
	repository    string
	repositories  []string
	version       string
	poller        *hunk.HunkPoller
	interval      time.Duration
	replyOnResult bool
	mu            sync.RWMutex
	clients       map[string]server.ClientSession
	mcp           *server.MCPServer
	pollOnce      sync.Once
	statusMu      sync.RWMutex
	lastPoll      PollStatus
}

// Options configures a Server. Repository scopes polling and result validation,
// PollInterval bounds both the background ticker and each poll, and
// ReplyOnResult posts agent results back on the Hunk thread.
type Options struct {
	Repository    string
	Repositories  []string
	Version       string
	Poller        *hunk.HunkPoller
	PollInterval  time.Duration
	ReplyOnResult bool
}

// NewServer returns a Server for store. A non-positive PollInterval falls back
// to two seconds.
func NewServer(store *store.Store, options Options) *Server {
	interval := options.PollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	repositories := append([]string(nil), options.Repositories...)
	if len(repositories) == 0 && options.Repository != "" {
		repositories = []string{options.Repository}
	}
	repository := options.Repository
	if repository == "" && len(repositories) > 0 {
		repository = repositories[0]
	}
	return &Server{
		store:         store,
		repository:    repository,
		repositories:  repositories,
		version:       options.Version,
		poller:        options.Poller,
		interval:      interval,
		replyOnResult: options.ReplyOnResult,
		clients:       make(map[string]server.ClientSession),
	}
}

// MCP builds the MCP server, registering the bridge tools and the hooks that
// track clients and advertise the experimental channel capability. Background
// polling starts once the first client reports initialized.
func (s *Server) MCP() *server.MCPServer {
	hooks := &server.Hooks{}
	hooks.AddAfterInitialize(func(_ context.Context, _ any, _ *mcp.InitializeRequest, result *mcp.InitializeResult) {
		if result.Capabilities.Experimental == nil {
			result.Capabilities.Experimental = make(map[string]any)
		}
		result.Capabilities.Experimental["claude/channel"] = map[string]any{}
	})
	hooks.AddOnRegisterSession(func(_ context.Context, session server.ClientSession) {
		s.mu.Lock()
		s.clients[session.SessionID()] = session
		s.mu.Unlock()
	})
	hooks.AddOnUnregisterSession(func(_ context.Context, session server.ClientSession) {
		s.mu.Lock()
		delete(s.clients, session.SessionID())
		s.mu.Unlock()
	})
	mcpServer := server.NewMCPServer("hunk-mcp", s.version, server.WithToolCapabilities(false), server.WithHooks(hooks))
	mcpServer.AddNotificationHandler("notifications/initialized", func(_ context.Context, _ mcp.JSONRPCNotification) {
		if s.poller != nil {
			s.pollOnce.Do(func() { go s.pollLoop(context.Background()) })
		}
	})

	s.mcp = mcpServer
	mcpServer.AddTool(mcp.NewTool("dispatch_review_comment", mcp.WithDescription("Manually queue a Hunk-anchored comment when automatic CLI polling is unavailable."), mcp.WithString("repository", mcp.Required()), mcp.WithString("review_id", mcp.Required()), mcp.WithString("comment_id", mcp.Required()), mcp.WithString("hunk_id"), mcp.WithString("file_path", mcp.Required()), mcp.WithNumber("start_line"), mcp.WithNumber("end_line"), mcp.WithString("anchor_context"), mcp.WithString("comment", mcp.Required()), mcp.WithString("diff_revision", mcp.Required())), s.dispatch)
	mcpServer.AddTool(mcp.NewTool("poll_hunk", mcp.WithDescription("Poll Hunk's local session daemon for new inline comments and review notes; returns visible/matched session counts, discoveries, and any error.")), s.poll)
	mcpServer.AddTool(mcp.NewTool("get_poll_status", mcp.WithDescription("Show the latest background Hunk poll counts and error.")), s.pollStatus)
	mcpServer.AddTool(mcp.NewTool("list_work_items", mcp.WithDescription("List discovered work items and delivery status.")), s.list)
	mcpServer.AddTool(mcp.NewTool("get_work_item", mcp.WithDescription("Get a discovered work item by stable ID."), mcp.WithString("id", mcp.Required())), s.get)
	mcpServer.AddTool(mcp.NewTool("claim_work_item", mcp.WithDescription("Claim a discovered work item. Repeated claims by the same agent are safe."), mcp.WithString("id", mcp.Required()), mcp.WithString("agent", mcp.Required())), s.claim)
	mcpServer.AddTool(mcp.NewTool("acknowledge_work_item", mcp.WithDescription("Acknowledge a claimed item and mark it working."), mcp.WithString("id", mcp.Required()), mcp.WithString("agent", mcp.Required())), s.acknowledge)
	mcpServer.AddTool(mcp.NewTool("submit_work_result", mcp.WithDescription("Submit an agent result. This does not resolve the Hunk comment."), mcp.WithString("id", mcp.Required()), mcp.WithString("agent", mcp.Required()), mcp.WithString("status", mcp.Required()), mcp.WithString("explanation", mcp.Required()), mcp.WithArray("affected_paths", mcp.Items(map[string]any{"type": "string"})), mcp.WithString("diff_revision", mcp.Required())), s.complete)
	return mcpServer
}

func (s *Server) pollLoop(ctx context.Context) {
	s.pollOnceNow(ctx)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.pollOnceNow(ctx)
		}
	}
}

func (s *Server) pollOnceNow(ctx context.Context) {
	pollCtx, cancel := context.WithTimeout(ctx, s.interval)
	defer cancel()
	polled, err := s.PollAndNotify(pollCtx)
	s.statusMu.Lock()
	s.lastPoll = s.pollStatusFor(polled, err)
	s.statusMu.Unlock()
}

func (s *Server) pollStatusFor(polled hunk.PollResult, err error) PollStatus {
	status := PollStatus{LastPollAt: time.Now().UTC(), SessionsFound: polled.SessionsFound, SessionsMatched: polled.SessionsMatched, Discovered: polled.Discovered, Orphaned: polled.Orphaned, Queued: len(polled.Queued)}
	if err != nil {
		status.Error = err.Error()
	} else if polled.SessionsFound == 0 {
		status.Error = "no Hunk sessions visible to this Hunk CLI process"
	} else if polled.SessionsMatched == 0 {
		status.Error = fmt.Sprintf("found %d Hunk sessions, but none matched configured repositories %s", polled.SessionsFound, strings.Join(s.repositories, ", "))
	}
	return status
}

func (s *Server) pollStatus(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	s.statusMu.RLock()
	status := s.lastPoll
	s.statusMu.RUnlock()
	return result(status, nil)
}

// PollAndNotify polls Hunk once and forwards newly queued items to every
// initialized client. The latest status is recorded for get_poll_status.
func (s *Server) PollAndNotify(ctx context.Context) (hunk.PollResult, error) {
	if s.poller == nil {
		return hunk.PollResult{}, errors.New("hunk polling is not configured")
	}
	polled, err := s.poller.Poll(ctx)
	if err != nil {
		return polled, err
	}
	if polled.SessionsMatched == 0 {
		return polled, nil
	}
	for _, item := range polled.Queued {
		params := channelParams(item)
		s.mu.RLock()
		clients := make([]server.ClientSession, 0, len(s.clients))
		for _, session := range s.clients {
			clients = append(clients, session)
		}
		s.mu.RUnlock()
		for _, session := range clients {
			if !session.Initialized() {
				continue
			}
			_ = s.mcp.SendNotificationToSpecificClient(session.SessionID(), "notifications/claude/channel", params)
		}
	}
	return polled, nil
}

// channelParams builds a notifications/claude/channel payload. Clients such as
// Crush decode meta as map[string]string and reject unknown or non-string
// fields, so every value is encoded as a string.
func channelParams(item store.WorkItem) map[string]any {
	return map[string]any{
		"content": item.Comment,
		"meta": map[string]string{
			"work_item_id":   item.ID,
			"review_id":      item.ReviewID,
			"comment_id":     item.CommentID,
			"hunk_id":        item.HunkID,
			"file_path":      item.FilePath,
			"start_line":     strconv.Itoa(item.StartLine),
			"end_line":       strconv.Itoa(item.EndLine),
			"anchor_context": item.AnchorContext,
			"diff_revision":  item.DiffRevision,
		},
	}
}

func (s *Server) dispatch(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	start, _ := request.RequireFloat("start_line")
	end, _ := request.RequireFloat("end_line")
	input := store.DispatchInput{ReviewID: request.GetString("review_id", ""), CommentID: request.GetString("comment_id", ""), HunkID: request.GetString("hunk_id", ""), FilePath: request.GetString("file_path", ""), StartLine: int(start), EndLine: int(end), AnchorContext: request.GetString("anchor_context", ""), Comment: request.GetString("comment", ""), DiffRevision: request.GetString("diff_revision", "")}
	repository := s.repository
	if len(s.repositories) > 1 || repository == "" {
		repository = request.GetString("repository", "")
	}
	if repository == "" {
		return mcp.NewToolResultError("repository is required when multiple repositories are configured"), nil
	}
	if !configuredRepository(s.repositories, repository) {
		return mcp.NewToolResultError("repository is not configured"), nil
	}
	item, err := s.store.Dispatch(input, repository, input.DiffRevision)
	return result(item, err)
}

func (s *Server) poll(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	pollCtx, cancel := context.WithTimeout(ctx, s.interval)
	defer cancel()
	polled, err := s.PollAndNotify(pollCtx)
	status := s.pollStatusFor(polled, err)
	s.statusMu.Lock()
	s.lastPoll = status
	s.statusMu.Unlock()
	return result(struct {
		hunk.PollResult
		Error string `json:"error,omitempty"`
	}{PollResult: polled, Error: status.Error}, err)
}

func (s *Server) list(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return result(s.store.List(), nil)
}

func (s *Server) get(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	item, err := s.store.Get(request.GetString("id", ""))
	return result(item, err)
}

func (s *Server) claim(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	item, err := s.store.Claim(request.GetString("id", ""), request.GetString("agent", ""))
	return result(item, err)
}

func (s *Server) acknowledge(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	item, err := s.store.Acknowledge(request.GetString("id", ""), request.GetString("agent", ""))
	return result(item, err)
}

func configuredRepository(repositories []string, repository string) bool {
	for _, configured := range repositories {
		if configured == repository {
			return true
		}
	}
	return false
}

func (s *Server) complete(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	itemID := request.GetString("id", "")
	item, itemErr := s.store.Get(itemID)
	if itemErr != nil {
		return result(store.WorkItem{}, itemErr)
	}
	var paths []string
	if raw, ok := request.GetArguments()["affected_paths"]; ok {
		data, err := json.Marshal(raw)
		if err != nil || json.Unmarshal(data, &paths) != nil {
			return mcp.NewToolResultError("affected_paths must be an array of strings"), nil
		}
	}
	workResult := store.Result{Status: request.GetString("status", ""), Explanation: request.GetString("explanation", ""), AffectedPaths: paths}
	output, err := s.store.Complete(itemID, request.GetString("agent", ""), item.Repository, request.GetString("diff_revision", ""), workResult)
	if err != nil {
		return result(output, err)
	}
	response := CompleteResponse{WorkItem: output}
	if s.replyOnResult && s.poller != nil {
		if replyErr := s.poller.ReplyToComment(ctx, output.Repository, output.ReviewID, output.CommentID, replySummary(output.Result), "hunk-mcp"); replyErr != nil {
			response.ReplyError = replyErr.Error()
		} else {
			response.Replied = true
		}
	}
	return result(response, nil)
}

// replySummary renders an agent result as a short Hunk review note.
func replySummary(result *store.Result) string {
	if result == nil {
		return "Agent reported a result"
	}
	summary := strings.TrimSpace(result.Status + ": " + result.Explanation)
	if len(result.AffectedPaths) > 0 {
		summary += "\n\nAffected paths: " + strings.Join(result.AffectedPaths, ", ")
	}
	return summary
}

func result(value any, err error) (*mcp.CallToolResult, error) {
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode tool result: %w", err)
	}
	return mcp.NewToolResultText(string(data)), nil
}
