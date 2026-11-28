package server

import (
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// Server-side resolution of the retry policy — see docs/llm-retry-design.md. Of the five layers:
//   - Connect / empty response / same-provider safe window follow the endpoint: each LLM
//     config can override the global default (a blank field on a profile inherits the global
//     one, and if nothing is set globally either, the built-in default applies);
//   - Circuit breaker / intent replay are process-wide, with just one global copy.
//
// The global policy reads one settings row once, and every call site is on a low-frequency
// path (building a provider, finalizing a work, saving config), so another cache layer isn't
// worth it. The circuit-breaker params are the exception — they're read on every failure path,
// so applyRetryPolicy pushes them into the Registry to keep.

// retryPolicy reads the global policy; a nil DB yields the zero policy (all
// layers on their built-in defaults).
func (s *Server) retryPolicy() db.LLMRetryPolicy {
	if s.m == nil || s.m.pg == nil {
		return db.LLMRetryPolicy{}
	}
	return s.m.pg.LLMRetryPolicy()
}

// resolveRetry layers one profile's override on top of the global policy and
// converts the result into the form agent.Config carries. Rules combine field by
// field, so a profile that only pins an interval still inherits the global count.
func resolveRetry(o db.RetryOverride, pol db.LLMRetryPolicy) agent.RetryConfig {
	connect := o.Connect.Or(pol.Connect)
	empty := o.Empty.Or(pol.Empty)
	stream := o.Stream.Or(pol.Stream)
	return agent.RetryConfig{
		// Counts keep their raw "0 = default / negative = off" semantics here: the SDK's
		// MaxRetries / EmptyResponseRetries are structured exactly the same way, so just let it parse them.
		ConnectAttempts: connect.Attempts, ConnectInterval: connect.Interval(),
		EmptyAttempts: empty.Attempts, EmptyInterval: empty.Interval(),
		StreamAttempts: stream.Attempts, StreamInterval: stream.Interval(),
	}
}

// applyProfileRetry fills cfg.Retry for a profile read from the DB.
func (s *Server) applyProfileRetry(cfg *agent.Config, p *db.LLMProfile) {
	if p == nil {
		return
	}
	cfg.Retry = resolveRetry(p.Retry, s.retryPolicy())
}

// Defaults for the circuit breaker (round-robin cooldown), matching llmpool's built-ins —
// they're only overridden here once the user has configured a value.
// For the intent-replay defaults see modelErrorRetries / modelErrorRetryBackoff in engine.go.

// applyRetryPolicy pushes the process-wide layers of the policy into the objects
// that consume them on a hot path: the circuit-breaker registry. Called at
// startup and whenever the policy is saved.
func (s *Server) applyRetryPolicy() {
	pol := s.retryPolicy()
	if s.llmHealth != nil {
		s.llmHealth.SetPolicy(pol.Breaker.Attempts, pol.Breaker.Interval())
	}
}

// modelErrorRetryPolicy resolves the intent-level replay knobs (layer ⑤): how
// many times a model_error work is re-run and how long to back off between runs.
func (e *Engine) modelErrorRetryPolicy() (retries int, backoff time.Duration) {
	retries, backoff = modelErrorRetries, modelErrorRetryBackoff
	if e == nil || e.m == nil || e.m.pg == nil {
		return retries, backoff
	}
	rule := e.m.pg.LLMRetryPolicy().Intent
	if rule.Attempts != 0 {
		retries = max(rule.Attempts, 0)
	}
	if d := rule.Interval(); d > 0 {
		backoff = d
	}
	return retries, backoff
}

// emptyTurnNudgeLimit resolves how many empty-turn continuations one work may
// inject (see steerHooks.Stop). It deliberately reuses layer ②'s knob — the "empty response
// retry count" — because the two are different means to the same end. The SDK layer handles "not
// a single content block" by resending the same request verbatim; this one handles "thinking
// only, neither text nor tools" by appending an instruction so the model carries on with the
// thinking it already has (resending verbatim is pointless for a stall dictated by the shape of
// the context). The emptiness criteria differ because the SDK goes by "did it yield any event",
// and thinking deltas are themselves events — but when a user sets "how many empty-response
// retries", what they mean is "try again whenever the model produced no real content", and only
// sharing one count across the two layers matches that mental model.
//
// Reads the global policy rather than some profile's override: a run may switch profiles
// mid-flight through failover, and this is the overall gate for the whole intent, so it shouldn't
// change with the endpoint. The semantics mirror the SDK's emptyRetries():
// 0 = default (defaultEmptyTurnNudges); -1 (negative) = turn off empty-turn continuation; >0 = use that value.
func (e *Engine) emptyTurnNudgeLimit() int {
	if e == nil || e.m == nil || e.m.pg == nil {
		return defaultEmptyTurnNudges
	}
	switch n := e.m.pg.LLMRetryPolicy().Empty.Attempts; {
	case n == 0:
		return defaultEmptyTurnNudges
	case n < 0:
		return 0
	default:
		return n
	}
}
