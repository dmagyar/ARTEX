package agent

import (
	"strings"

	"github.com/Autumn-27/norma/harness"
)

// The wrap-up prompt (wrap-up / settlement prompt): when an agent is terminated for
// 【running out of steps (MaxTurns)】 or 【timing out (run_seconds/MaxDuration)】, the SDK's settlement phase injects
// this prompt so the agent first persists what it identified but hasn't written back, then outputs a one-line summary,
// avoiding an unfinished ending.
//
// Each agent's wrap-up prompt can be overridden in the admin backend as needed (stored in agents.wrapup_prompt);
// empty falls back to the built-in default here. Only 【the prompt body】 is editable — which tools get disabled and
// how many rounds of budget the wrap-up itself gets are fixed code-owned policy.

// WrapupOverride, if set, returns the stored wrap-up prompt for an agent key and
// whether a non-empty one exists. Wired by the server to the agents table (like
// PromptOverride for system prompts). nil / empty → the built-in default is used.
var WrapupOverride func(agentKey string) (string, bool)

// WrapupMaxTurnsOverride, if set, returns the admin-configured turn budget for the
// wrap-up phase of an agent and whether a positive one exists. Wired to the agents
// table. nil / ≤0 → the built-in per-agent default (wrapupTurnDefaults) is used.
var WrapupMaxTurnsOverride func(agentKey string) (int, bool)

// Built-in default wrap-up prompts, indexed by agent key. worker reuses the historically hardcoded
// settleWrapUpPrompt (defined in worker.go); planner/mainagent each have their own version; anything
// not matched (a custom agent) falls back to the generic one.
var wrapupDefaults = map[string]string{
	"worker":    settleWrapUpPrompt,
	"planner":   plannerWrapUpDefault,
	"mainagent": mainAgentWrapUpDefault,
}

// wrapupTurnDefaults: the built-in default round budget for 【the wrap-up phase itself】 of each agent
// (can be overridden by a positive value in the admin backend).
// All are set to 10 rounds so the wrap-up phase has enough steps to persist. Anything not matched uses genericWrapupTurns.
var wrapupTurnDefaults = map[string]int{
	"worker":    10,
	"planner":   10,
	"mainagent": 10,
}

const genericWrapupTurns = 10

const plannerWrapUpDefault = "Your planning steps for this round are nearly exhausted — note that only 【this round】 is ending; the system will still wake you up to keep planning as the situation changes, so this is not task termination and you don't need to wrap up all planning here. Land the conclusions you've already settled this round so the round isn't wasted, but 【don't pad intents just to wrap up】 (0 intents this round is still a perfectly normal outcome): (1) if you've identified exploration directions that 【should be dispatched now】, submit them in one batched add_intent call (don't hold back what you've already decided); (2) for goals already proven met by some finding/fact, call prove_goal to mark them met (don't miss any); (3) if you've identified a serial exploit chain that needs to go step by step, record it with TodoWrite so the next wake-up can continue dispatching. When done, just end this round — no summary text is needed."

const mainAgentWrapUpDefault = "Your steps are nearly exhausted and this interaction is about to end. Don't start any new exploration/operations. Please **summarize, in a single line of plain text on its own**, the current progress, the key conclusions, and the recommended next step for the user."

const genericWrapUpDefault = "You are about to be terminated for running out of budget. First write back the results you completed but haven't persisted, then **summarize, in a single line of plain text on its own**, what you did and which key conclusions you reached (this line is shown as the result of this run)."

// WrapupDefault returns the built-in default wrap-up prompt for an agent key —
// used by the admin UI as the "restore default" value and empty-field placeholder.
func WrapupDefault(agentKey string) string {
	if d, ok := wrapupDefaults[agentKey]; ok {
		return d
	}
	return genericWrapUpDefault
}

// WrapupTurnsDefault returns the built-in wrap-up turn budget for an agent key —
// used by the admin UI as the "0 = default N" hint.
func WrapupTurnsDefault(agentKey string) int {
	if n, ok := wrapupTurnDefaults[agentKey]; ok {
		return n
	}
	return genericWrapupTurns
}

// resolveWrapup returns the effective wrap-up prompt: the DB override (if set and
// non-empty) over the built-in default.
func resolveWrapup(agentKey string) string {
	if WrapupOverride != nil {
		if t, ok := WrapupOverride(agentKey); ok && strings.TrimSpace(t) != "" {
			return t
		}
	}
	return WrapupDefault(agentKey)
}

// resolveWrapupTurns returns the effective wrap-up turn budget: a positive DB
// override over the built-in per-agent default.
func resolveWrapupTurns(agentKey string) int {
	if WrapupMaxTurnsOverride != nil {
		if v, ok := WrapupMaxTurnsOverride(agentKey); ok && v > 0 {
			return v
		}
	}
	return WrapupTurnsDefault(agentKey)
}

// wrapupSettlement builds the settlement config for an agent's run. Prompt and the
// turn budget are admin-editable per agent; disabled tools are code-owned policy so
// a user can't edit away the "stop probing" guardrail. Resolved fresh each run
// (reads DB live), so edits apply on the next run without a restart.
func wrapupSettlement(agentKey string, disabledTools []string) *harness.Settlement {
	return &harness.Settlement{
		Prompt:        resolveWrapup(agentKey),
		DisabledTools: disabledTools,
		MaxTurns:      resolveWrapupTurns(agentKey),
	}
}

// ---------- Task-level timeout wrap-up prompts (see docs/task-timeout-and-wrapup-design.md) ----------
//
// These are 【a separate set】 from the per-run wrap-up prompts: per-run means "your budget for this one run is used
// up"; task timeout means "the whole task has hit its deadline and is about to end". The meanings are often opposite
// (especially for the planner: per-run says "don't stop, keep planning", task timeout says "time's up, stop planning
// and make the final judgment"). Configured only for worker/planner.

// WrapupTaskTimeoutOverride / …TurnsOverride: DB overrides for the task-timeout wrap-up prompt and its round count
// (wired to agents.task_timeout_wrapup_prompt / _max_turns, worker/planner only).
var (
	WrapupTaskTimeoutOverride      func(agentKey string) (string, bool)
	WrapupTaskTimeoutTurnsOverride func(agentKey string) (int, bool)
)

var taskTimeoutWrapupDefaults = map[string]string{
	"worker":  workerTaskTimeoutDefault,
	"planner": plannerTaskTimeoutDefault,
}

const workerTaskTimeoutDefault = "**The whole task has reached its timeout limit and is about to end** (not your run's budget — the entire exploration has hit its point). This is the last chance: (1) persist 【everything】 you've identified but haven't written back — new assets via insert_assets, exploration conclusions/facts via record_fact, confirmed vulnerabilities via report_finding; (2) don't start any new command/probe; (3) **finally, in a single line of plain text on its own**, summarize your key conclusions on this intent."

const plannerTaskTimeoutDefault = "**The whole task has reached its timeout limit and is about to end** (not this round — the entire task is terminating). Based on 【all】 the current facts and findings, make one final goal judgment: for goals proven met by evidence, call prove_goal to mark them met (don't miss any). **Don't generate any new intents** (at this point a dispatched intent would never be executed anyway). Once judged, wrap up — no summary text is needed."

// TaskTimeoutWrapupDefault returns an agent's built-in default task-timeout wrap-up prompt (for the admin
// backend's placeholder / restore-default).
func TaskTimeoutWrapupDefault(agentKey string) string {
	return taskTimeoutWrapupDefaults[agentKey] // unconfigured (mainagent/chat) returns an empty string
}

// resolveTaskTimeoutWrapup: DB override (if non-empty) > built-in default. An empty string means this agent has no
// task-timeout prompt (not worker/planner); in that case the caller should fall back to the per-run prompt.
func resolveTaskTimeoutWrapup(agentKey string) string {
	if WrapupTaskTimeoutOverride != nil {
		if t, ok := WrapupTaskTimeoutOverride(agentKey); ok && strings.TrimSpace(t) != "" {
			return t
		}
	}
	return TaskTimeoutWrapupDefault(agentKey)
}

func resolveTaskTimeoutTurns(agentKey string) int {
	if WrapupTaskTimeoutTurnsOverride != nil {
		if v, ok := WrapupTaskTimeoutTurnsOverride(agentKey); ok && v > 0 {
			return v
		}
	}
	return resolveWrapupTurns(agentKey) // by default reuse the per-run round count
}

// wrapupSettlementForTask builds settlement for a worker/planner run that is aware
// of the task deadline. See §5 of the design doc:
//   - clamped=true  → this run is pressed by the task deadline: wrapping up due to Timeout = the task hit its
//     deadline → the task-timeout prompt; wrapping up due to MaxTurns = the steps within the clamped window ran out
//     first with a few minutes left on the task → fall back to the per-run prompt.
//   - clamped=false → the task is still far off: both reasons use the per-run prompt (i.e. it degrades to wrapupSettlement).
//
// The PromptByReason handed to the harness picks the prompt on the spot by the 【actual】 reason at wrap-up time, so
// there's no mismatch baked in at build time.
func wrapupSettlementForTask(agentKey string, disabledTools []string, clamped bool) *harness.Settlement {
	perRun := resolveWrapup(agentKey)
	st := &harness.Settlement{
		Prompt:        perRun, // backstop (also the value both reasons take when not clamped)
		DisabledTools: disabledTools,
		MaxTurns:      resolveWrapupTurns(agentKey),
	}
	if clamped {
		if tt := resolveTaskTimeoutWrapup(agentKey); tt != "" {
			st.PromptByReason = map[harness.TerminalReason]string{
				harness.ReasonTimeout:  tt,     // the task hit its deadline
				harness.ReasonMaxTurns: perRun, // steps ran out first, task still has time left
			}
			st.MaxTurns = resolveTaskTimeoutTurns(agentKey)
		}
	}
	return st
}
