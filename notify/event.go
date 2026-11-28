package notify

// Snapshot is the contract for the notification_events.snapshot JSONB column. The
// writer is the finding-persistence transaction in the db layer; the readers are the
// delivery engine and filter matching in the server layer. It's defined in this
// package because it is the "notification domain" payload: the db only handles
// serialization and doesn't understand the fields' meaning.
//
// Why the finding fields are stored redundantly rather than looked up at render time:
// a finding gets renamed, re-severitied and re-stated afterward, and the pushed
// content should reflect the conclusion **as it stood at the time** — a lookup would
// yield the misleading result of it "having been changed to low afterward". It also
// spares fan-out and rendering from JOINing the findings/tasks/assets tables.
type Snapshot struct {
	// Event type: finding_created / finding_status_changed
	Kind      string  `json:"kind"`
	FindingID int64   `json:"finding_id"`
	TaskID    int64   `json:"task_id"`
	VulnClass string  `json:"vulnclass"`
	Name      string  `json:"name"`
	Severity  string  `json:"severity"`
	Summary   string  `json:"summary"`
	AssetIDs  []int64 `json:"asset_ids"`
	// Non-empty only when kind=finding_status_changed.
	FromStatus string `json:"from_status,omitempty"`
	ToStatus   string `json:"to_status,omitempty"`
}

// Item is a finding pending push, rendered by the channels.
type Item struct {
	FindingID int64
	Name      string
	VulnClass string
	Severity  string
	Summary   string
	// Assets are the resolved asset display names (such as domain/IP). Populated by
	// the server layer — this package doesn't touch the database and can't get the
	// names.
	Assets []string
	// DetailURL is the back-link to the finding detail; empty means public_base_url
	// isn't configured, so it's omitted when rendering.
	DetailURL string
	// Status-change events only; when both are non-empty it renders as "Pending → Fixed".
	FromStatus string
	ToStatus   string
}

// IsStatusChange reports whether this item is a status-change event.
func (i Item) IsStatusChange() bool { return i.FromStatus != "" || i.ToStatus != "" }

// Title returns the item's display title: preferring the human-set name, falling back
// to the vuln type vulnclass, and using a placeholder when both are empty — it never
// emits an empty title.
func (i Item) Title() string {
	if i.Name != "" {
		return i.Name
	}
	if i.VulnClass != "" {
		return i.VulnClass
	}
	return "(unnamed finding)"
}

// Message is the full content of one channel send.
type Message struct {
	// Length 1 for a single push; a whole batch for a digest push. An empty slice is
	// illegal — the caller must guarantee at least one item.
	Items []Item
	// When Batch=true, render as a digest message (different title, with the time
	// window and count).
	Batch bool
	// WindowMinutes is the digest period (minutes), used only when Batch=true for the
	// "in the last N minutes" wording. Deliberately passed explicitly from config
	// rather than computed as time.Since at render time: keeping rendering
	// deterministic makes it testable.
	WindowMinutes int
	// HomeURL is the platform dashboard address (the global public_base_url); when
	// empty, no dashboard entry is included.
	HomeURL string
}
