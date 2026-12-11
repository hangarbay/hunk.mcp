package bridge

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hangarbay/hunk.mcp/internal/store"
)

// Crush decodes notifications/claude/channel params into a struct with
// Meta map[string]string and DisallowUnknownFields, so any numeric or
// unexpected field makes the payload malformed and it is dropped.
func TestChannelParamsMatchClientValidation(t *testing.T) {
	item := store.WorkItem{
		ID:            "/repo:session-1:comment-1",
		ReviewID:      "session-1",
		CommentID:     "comment-1",
		Repository:    "/repo",
		HunkID:        "pkg/file.go:2",
		FilePath:      "pkg/file.go",
		StartLine:     10,
		EndLine:       12,
		AnchorContext: "func existing()",
		Comment:       "Handle the edge case",
		DiffRevision:  "revision-1",
	}
	raw, err := json.Marshal(channelParams(item))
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
	if payload.Content != item.Comment {
		t.Fatalf("content = %q, want %q", payload.Content, item.Comment)
	}
	want := map[string]string{
		"work_item_id":   item.ID,
		"review_id":      item.ReviewID,
		"comment_id":     item.CommentID,
		"hunk_id":        item.HunkID,
		"file_path":      item.FilePath,
		"start_line":     "10",
		"end_line":       "12",
		"anchor_context": item.AnchorContext,
		"diff_revision":  item.DiffRevision,
	}
	for key, value := range want {
		if payload.Meta[key] != value {
			t.Fatalf("meta[%q] = %q, want %q", key, payload.Meta[key], value)
		}
	}
	if len(payload.Meta) != len(want) {
		t.Fatalf("unexpected meta entries: %#v", payload.Meta)
	}
}
