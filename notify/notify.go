// Package notify implements the IM / email push channel adapter layer for finding
// discovery.
//
// Layering: this package is a **leaf package**, depending only on the standard library.
// It doesn't know the database and doesn't know server. Channel config is passed in as
// a map[string]any (corresponding to the notification_channels.config JSONB column),
// and the content to be pushed is passed in as a Message. The benefit of splitting it
// this way is that the genuinely error-prone parts — signature computation, UTF-8
// truncation, filter matching — can be unit-tested without PostgreSQL, and the host
// only needs to do orchestration on the server side.
//
// Concurrency contract: a Channel implementation must be **stateless**. The same Channel
// instance is reused concurrently across multiple channel configurations (even multiple
// robot instances of the same channel); all credentials are passed in via the cfg
// parameter, and caching things like the webhook URL into the implementation's own
// fields is not allowed.
package notify

// Channel type identifiers. The values are also the legal set for
// notification_channels.kind, whitelist-validated on the server side (same rationale as
// findings.status — no DB CHECK, to make adding channels easier later).
const (
	KindDingTalk = "dingtalk" // DingTalk custom robot
	KindFeishu   = "feishu"   // Feishu (including Lark) custom robot
	KindWeCom    = "wecom"    // WeCom group robot
	KindWebhook  = "webhook"  // General Webhook: custom method/headers/JSON template
	KindTelegram = "telegram" // Telegram Bot API
	KindEmail    = "email"    // SMTP email
)

// Event types, corresponding to notification_events.kind.
const (
	EventFindingCreated       = "finding_created"
	EventFindingStatusChanged = "finding_status_changed"
)

// InitKind is the fallback value for an empty kind in the config.
const InitKind = KindDingTalk

// severityRank maps finding severities to comparable ordinals. Unknown severities
// return 0, so any min_severity setting will exclude an unknown severity — when in
// doubt, don't push, to avoid a false-positive flood.
var severityRank = map[string]int{
	"low":      1,
	"medium":   2,
	"high":     3,
	"critical": 4,
}

// SeverityRank returns the ordinal for a severity; unknown severities return 0.
func SeverityRank(severity string) int { return severityRank[severity] }

// SeverityLabel returns the emoji-prefixed severity label, used for message titles and
// card colors. Unknown severities are echoed back as-is, never invented.
func SeverityLabel(severity string) string {
	switch severity {
	case "critical":
		return "🔴 Critical"
	case "high":
		return "🟠 High"
	case "medium":
		return "🟡 Medium"
	case "low":
		return "🔵 Low"
	default:
		return severity
	}
}

// StatusLabel translates a handling status into a human-readable label, used in
// status-change messages.
func StatusLabel(status string) string {
	switch status {
	case "pending":
		return "Pending"
	case "in_progress":
		return "In progress"
	case "confirmed":
		return "Confirmed"
	case "resolved":
		return "Handled"
	case "fixed":
		return "Fixed"
	case "false_positive":
		return "False positive"
	case "ignored":
		return "Ignored"
	case "duplicate":
		return "Duplicate"
	case "risk_accepted":
		return "Risk accepted"
	default:
		return status
	}
}

// AtLeast decides whether severity reaches the min threshold. An empty min means no
// threshold and everything passes. Note that an unknown severity has ordinal 0 and is
// rejected by any non-empty min (see the severityRank comment).
func AtLeast(severity, min string) bool {
	if min == "" {
		return true
	}
	return SeverityRank(severity) >= SeverityRank(min)
}
