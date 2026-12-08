package store

import "time"

// Status is the lifecycle stage of a work item: queued, delivered to an agent,
// being worked on, ready for review, blocked, or stale.
type Status string

// Work item statuses. A stale item can no longer be claimed, completed, or
// replied to because its Hunk session or diff revision is gone.
const (
	StatusQueued    Status = "queued"
	StatusDelivered Status = "delivered"
	StatusWorking   Status = "working"
	StatusReady     Status = "ready for review"
	StatusBlocked   Status = "blocked"
	StatusStale     Status = "stale"
)

// WorkItem is one Hunk review comment queued for an agent, with the delivery
// and result state tracked alongside the comment anchor.
type WorkItem struct {
	ID             string    `json:"id"`
	ReviewID       string    `json:"review_id"`
	CommentID      string    `json:"comment_id"`
	HunkID         string    `json:"hunk_id"`
	Repository     string    `json:"repository"`
	FilePath       string    `json:"file_path"`
	StartLine      int       `json:"start_line"`
	EndLine        int       `json:"end_line"`
	AnchorContext  string    `json:"anchor_context"`
	Comment        string    `json:"comment"`
	DiffRevision   string    `json:"diff_revision"`
	Status         Status    `json:"status"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	ClaimedBy      string    `json:"claimed_by,omitempty"`
	AcknowledgedAt time.Time `json:"acknowledged_at,omitempty"`
	Result         *Result   `json:"result,omitempty"`
}

// Result is an agent's answer to a work item. Recording a result never
// resolves the Hunk review thread.
type Result struct {
	Status        string   `json:"status"`
	Explanation   string   `json:"explanation"`
	AffectedPaths []string `json:"affected_paths"`
	DiffRevision  string   `json:"diff_revision"`
}

// DispatchInput carries a review comment discovered outside automatic polling.
type DispatchInput struct {
	ReviewID      string `json:"review_id"`
	CommentID     string `json:"comment_id"`
	HunkID        string `json:"hunk_id"`
	FilePath      string `json:"file_path"`
	StartLine     int    `json:"start_line"`
	EndLine       int    `json:"end_line"`
	AnchorContext string `json:"anchor_context"`
	Comment       string `json:"comment"`
	DiffRevision  string `json:"diff_revision"`
}
