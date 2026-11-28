package db

import (
	"encoding/json"
	"time"
)

// LLM retry policy: the global "attempts + interval" configuration for the five-layer
// retry scheme — see docs/llm-retry-design.md. It lives as a single JSON value in the
// settings table — one set of runtime parameters for the whole process, not worth a
// table of its own. Reads fall back to the built-in defaults, so when the key is
// missing (fresh database, never configured) the behavior is exactly what it was back
// when these were hardcoded constants.

const settingLLMRetryPolicy = "llm_retry_policy"

// RetryRule is one layer's knob pair. The zero value means "unset":
//
//	Attempts   0 = use the built-in default count; -1 = disable retries for this layer; >0 = use this value
//	IntervalMS 0 = keep this layer's original interval policy (usually exponential backoff); >0 = switch to a fixed interval in ms
//
// -1 means "explicitly turned off" rather than "0 attempts", because 0 is already taken by "not configured".
type RetryRule struct {
	Attempts   int `json:"attempts"`
	IntervalMS int `json:"interval_ms"`
}

// Interval returns the configured fixed interval, or 0 when unset (caller keeps
// its own default ladder).
func (r RetryRule) Interval() time.Duration {
	if r.IntervalMS <= 0 {
		return 0
	}
	return time.Duration(r.IntervalMS) * time.Millisecond
}

// Or returns the rule with each unset field filled in from fallback. Used to
// layer a profile override on top of the global policy field by field, so a
// profile that only pins the interval still inherits the global count.
func (r RetryRule) Or(fallback RetryRule) RetryRule {
	if r.Attempts == 0 {
		r.Attempts = fallback.Attempts
	}
	if r.IntervalMS == 0 {
		r.IntervalMS = fallback.IntervalMS
	}
	return r
}

// retry knob bounds. A count above the cap turns a blip into a token bonfire;
// an interval above an hour outlives any transient failure worth waiting out.
const (
	maxRetryAttempts   = 20
	maxRetryIntervalMS = 3600_000 // 1h
)

// Clamped returns the rule with out-of-range values pulled back into the sane
// band (attempts within [-1, 20], interval within [0, 1h]).
func (r RetryRule) Clamped() RetryRule {
	if r.Attempts < -1 {
		r.Attempts = -1
	}
	if r.Attempts > maxRetryAttempts {
		r.Attempts = maxRetryAttempts
	}
	if r.IntervalMS < 0 {
		r.IntervalMS = 0
	}
	if r.IntervalMS > maxRetryIntervalMS {
		r.IntervalMS = maxRetryIntervalMS
	}
	return r
}

// Clamped bounds a profile's override the same way the global policy is bounded,
// so a hand-crafted API payload can't land a value the CHECK constraint rejects.
func (o RetryOverride) Clamped() RetryOverride {
	o.Connect, o.Empty, o.Stream = o.Connect.Clamped(), o.Empty.Clamped(), o.Stream.Clamped()
	return o
}

// LLMRetryPolicy holds the five-layer retry configuration. Connect/Empty/Stream are
// the per-request layers (a profile may override them, see LLMProfile.Retry);
// Breaker and Intent are process-wide by nature and live only here.
type LLMRetryPolicy struct {
	// Connect: SDK connect retries (connection resets / timeouts / 429 / 5xx, before the
	// stream starts). Default 3 attempts, exponential backoff.
	Connect RetryRule `json:"connect"`
	// Empty: SDK empty-response retries (completed but no content block, openai format
	// only). Default 2 attempts, exponential backoff.
	Empty RetryRule `json:"empty"`
	// Stream: safe-window retries on the same provider (replaying a dropped stream before
	// any output was delivered). Default 2 attempts, exponential starting at 0.5s (capped at 4s).
	Stream RetryRule `json:"stream"`
	// Breaker: polling circuit breaker. Attempts = how many consecutive transient failures
	// trip the breaker (default 3; -1 = never trip on transient failures, though hard
	// failures such as insufficient balance or an invalid key still trip it immediately);
	// IntervalMS = fixed cooldown length (0 = the default 1/5/30min ladder).
	Breaker RetryRule `json:"breaker"`
	// Intent: reruns the whole intent after a worker ends with model_error. Default 2
	// attempts, fixed 3s.
	Intent RetryRule `json:"intent"`
}

// Clamped returns the policy with every rule clamped.
func (p LLMRetryPolicy) Clamped() LLMRetryPolicy {
	p.Connect, p.Empty, p.Stream = p.Connect.Clamped(), p.Empty.Clamped(), p.Stream.Clamped()
	p.Breaker, p.Intent = p.Breaker.Clamped(), p.Intent.Clamped()
	return p
}

// LLMRetryPolicy reads the global retry policy. A missing or unparseable value
// yields the zero policy — i.e. every layer on its built-in default.
func (d *DB) LLMRetryPolicy() LLMRetryPolicy {
	var p LLMRetryPolicy
	if d == nil {
		return p
	}
	raw, ok, err := d.GetSetting(settingLLMRetryPolicy)
	if err != nil || !ok || raw == "" {
		return p
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return LLMRetryPolicy{}
	}
	return p.Clamped()
}

// SetLLMRetryPolicy persists the global retry policy (values are clamped first).
func (d *DB) SetLLMRetryPolicy(p LLMRetryPolicy) error {
	raw, err := json.Marshal(p.Clamped())
	if err != nil {
		return err
	}
	return d.SetSetting(settingLLMRetryPolicy, string(raw))
}
