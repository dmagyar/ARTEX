package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// Planner is the event-driven LLM planner (docs §4.3): each time the asset or
// exploration graph changes (debounced), it reads the exploration route, queries
// assets, judges whether the task goal is met, and emits 0..N exploration intents
// into the frontier. It is the sole intent generator.
type Planner struct {
	findingRecorder   FindingRecorder
	prov              llm.Provider
	model             string
	tx                *transcript.Store                      // raw LLM conversation persistence (nil = off)
	window            int                                    // context window in tokens (for compaction)
	windowFn          func() int                             // optional dynamic task-chain minimum
	maxTurns          int                                    // max agent turns per run (0 = unlimited)
	killWork          func(intentID int64) error             // engine callback to terminate a running work (nil = off)
	steerWork         func(intentID int64, msg string) error // engine callback to steer a running work mid-run (nil = off)
	proxyAddr         string                                 // recording proxy for WebFetch (empty = direct)
	proxyCACert       string                                 // recording proxy's CA cert path (HTTPS verify)
	webSearch         WebSearchOpts                          // web_search tool backend selection (off by default)
	workDir           string                                 // shared work dir (surfaced in prompt as artifact-output target)
	injectConstraints func() bool                            // resolver: inject task operation constraints into system prompt? (nil = yes)
	nonStreamingFn    func() bool                            // resolver: use non-streaming (Complete) path? (nil = streaming)
	noaEnabledFn      func() bool                            // resolver: use experimental noa compaction? (nil = off)
	maxTokensFn       func() int                             // resolver: per-reply output cap (nil/0 = send no cap)
	compactor         *Compactor                             // cold-node compaction (§7); nil = disabled

	// todos keeps ONE plan-scratchpad per task (keyed by exploration id) so the
	// planner's multi-step plan survives across wake-ups — each Plan() is a fresh
	// session, but the shared store lets it record a serial exploit chain once and
	// dispatch it step-by-step over rounds instead of front-loading it in parallel.
	todoMu sync.Mutex
	todos  map[int64]*actool.TodoStore
}

func NewPlanner(prov llm.Provider, model, workDir string, tx *transcript.Store, window, maxTurns int) *Planner {
	return &Planner{prov: prov, model: model, workDir: workDir, tx: tx, window: window, maxTurns: maxTurns, todos: map[int64]*actool.TodoStore{}}
}

func (p *Planner) SetCompactionWindowResolver(fn func() int) { p.windowFn = fn }

// SetCompactor wires the cold-node compactor (cold-digest §7). Called each
// planner wake-up to advance the round counter, maintain cold stamps, and
// (off the hot path) fold cold nodes into digests. nil = feature disabled.
func (p *Planner) SetCompactor(c *Compactor) { p.compactor = c }

// SetNonStreaming wires a resolver deciding whether runs use the non-streaming
// model path (true = non-streaming). nil/unset = streaming (default).
func (p *Planner) SetNonStreaming(fn func() bool) { p.nonStreamingFn = fn }

func (p *Planner) nonStreaming() bool { return p.nonStreamingFn != nil && p.nonStreamingFn() }

// SetNoaEnabled wires a resolver deciding whether runs use the experimental noa
// context-compression mechanism. nil/unset = off (built-in compaction). Read per
// run so the settings toggle takes effect without rebuilding the agent.
func (p *Planner) SetNoaEnabled(fn func() bool) { p.noaEnabledFn = fn }

// SetMaxTokens wires a resolver for the per-reply output cap. nil/unset or 0 =
// send no cap and let the endpoint decide. Read per run, like nonStreaming.
func (p *Planner) SetMaxTokens(fn func() int) { p.maxTokensFn = fn }

func (p *Planner) maxTokens() int {
	if p.maxTokensFn == nil {
		return 0
	}
	return p.maxTokensFn()
}

func (p *Planner) compactionWindow() int {
	if p.windowFn != nil {
		return p.windowFn()
	}
	return p.window
}

// SetProxy points the planner's WebFetch at the recording proxy plus the CA cert
// it trusts to verify HTTPS through it (empty addr = direct).
func (p *Planner) SetProxy(addr, caCert string) { p.proxyAddr, p.proxyCACert = addr, caCert }

// SetWebSearch selects the web_search backend for the planner (off by default).
func (p *Planner) SetWebSearch(o WebSearchOpts) { p.webSearch = o }

// SetConstraintInject wires a resolver deciding whether this task's operation
// constraints get injected into the planner system prompt. Read per round so the
// settings toggle takes effect without rebuilding the agent. nil = inject (default).
func (p *Planner) SetConstraintInject(fn func() bool) { p.injectConstraints = fn }

// wantConstraints reports whether constraint injection is enabled (default yes).
func (p *Planner) wantConstraints() bool { return p.injectConstraints == nil || p.injectConstraints() }

// todoFor returns the task's persistent planning todo store, creating it on first
// use. Shared across all of this task's planner wake-ups.
func (p *Planner) todoFor(expID int64) *actool.TodoStore {
	p.todoMu.Lock()
	defer p.todoMu.Unlock()
	s := p.todos[expID]
	if s == nil {
		s = actool.NewTodoStore()
		p.todos[expID] = s
	}
	return s
}

// SetKillWork wires the engine's per-work terminate callback so the planner's
// kill_work tool can stop a single running worker.
func (p *Planner) SetKillWork(fn func(intentID int64) error) { p.killWork = fn }

// SetSteerWork wires the engine's per-work steering callback so the planner's
// steer_work tool can inject a mid-run course-correction into a running worker.
func (p *Planner) SetSteerWork(fn func(intentID int64, msg string) error) { p.steerWork = fn }

// renderPlannerTodos formats the persistent planning todo for injection into the
// wake-up prompt (empty when there are no todos yet — first wake-up).
func renderPlannerTodos(items []actool.Todo) string {
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n【Your planning todos (kept across wake-ups; what you wrote last round)】:\n")
	for _, it := range items {
		mark := map[actool.TodoStatus]string{actool.TodoPending: "☐", actool.TodoInProgress: "▶", actool.TodoCompleted: "✔"}[it.Status]
		if mark == "" {
			mark = "☐"
		}
		b.WriteString(fmt.Sprintf("  %s %s\n", mark, it.Content))
	}
	b.WriteString("Proceed on this basis: dispatch an intent only for the next step whose 【prerequisite step is done / the fact it depends on already exists】; update the list with TodoWrite (mark a step completed once a fact satisfies it). Don't re-dispatch a step already pending/in_progress in the list.")
	return b.String()
}

// TriggerEvent describes what concretely caused this planning round to fire, so
// the planner looks first at the actual change instead of re-scanning the whole
// overview. Kind:
//
//	"done"    — a worker finished intent IntentID (its output conclusion is fetched).
//	"finding" — a worker reported a finding on intent IntentID (Detail = summary).
//	"goal"    — the human (via the main agent's set_goals) added one OR MORE goals in a
//	            single call (Goals = the goal texts added this time, 1+; set_goals supports batching).
//	"goal_deleted" — the human deleted a goal from the overview's goal management (Detail = the deleted goal text).
//	"goal_edited"  — the human edited a goal from the overview's goal management (OldGoal→NewGoal texts).
//	"cancelled" — the human deleted intent IntentID (Detail = the deletion reason). The intent is
//	            stopped (not deleted) and the reason is attached to it as a fact.
type TriggerEvent struct {
	Kind     string
	IntentID int64
	Detail   string
	Summary  string   // Kind=="cancelled" only: the intent summary captured before deletion (after a real delete the node is gone and can no longer be queried)
	Goals    []string // Kind=="goal" only: the goal texts this set_goals call added (one or more)
	OldGoal  string   // Kind=="goal_edited" only: the goal text before the edit
	NewGoal  string   // Kind=="goal_edited" only: the goal text after the edit
	Hints    []string // Kind=="hint" only: the hint texts this add_hint call added (one or more)
}

// renderTriggers spells out the change(s) that fired this round: for a finished
// worker — which intent + its output conclusion; for a finding — which intent +
// what was found. Empty for time/heartbeat wakes. Reads the store (best-effort;
// a blank field never blocks the round).
func renderTriggers(ts *db.ExplorationStore, evs []TriggerEvent) string {
	if len(evs) == 0 || ts == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n【The actual change(s) that fired this round (look here first, then decide whether to add directions)】:")
	for _, ev := range evs {
		switch ev.Kind {
		case "goal":
			if len(ev.Goals) == 1 {
				b.WriteString(fmt.Sprintf("\n- The human (main agent) added a goal: %s —— a new goal to achieve; add exploration directions for it accordingly (if no intent covers it yet).", ev.Goals[0]))
			} else {
				b.WriteString(fmt.Sprintf("\n- The human (main agent) added %d goals: %s —— all new goals to achieve; for each goal not yet covered by an intent, add an exploration direction.", len(ev.Goals), strings.Join(ev.Goals, "; ")))
			}
		case "hint":
			if len(ev.Hints) == 1 {
				b.WriteString(fmt.Sprintf("\n- The human (main agent) added a strategic hint: %s —— it is now attached to the exploration graph; adjust/add exploration directions accordingly (if no intent covers it yet).", ev.Hints[0]))
			} else {
				b.WriteString(fmt.Sprintf("\n- The human (main agent) added %d strategic hints: %s —— all now attached to the exploration graph; adjust/add exploration directions for each accordingly.", len(ev.Hints), strings.Join(ev.Hints, "; ")))
			}
		case "goal_deleted":
			b.WriteString(fmt.Sprintf("\n- The human deleted this goal: %s —— it has been removed; re-judge the remaining goals/directions accordingly (no need to dispatch an intent for it anymore).", ev.Detail))
		case "goal_edited":
			b.WriteString(fmt.Sprintf("\n- The human edited a goal, from \"%s\" to \"%s\" —— adjust exploration directions to the new goal (if an old direction no longer applies, stop dispatching it).", ev.OldGoal, ev.NewGoal))
		case "finding":
			b.WriteString(fmt.Sprintf("\n- The worker of intent #%d (%s) reported a finding: %s", ev.IntentID, intentSummary(ts, ev.IntentID), ev.Detail))
		case "cancelled":
			// For the intent content, prefer the Summary captured at deletion time (after a real delete the node is gone, so intentSummary can't find it).
			sm := ev.Summary
			if sm == "" {
				sm = intentSummary(ts, ev.IntentID)
			}
			b.WriteString(fmt.Sprintf("\n- Intent #%d was deleted by the user; its content was: %s, and the deletion reason was: %s. This intent is deleted (no longer executed); re-plan accordingly.", ev.IntentID, sm, ev.Detail))
		default: // "done"
			b.WriteString(fmt.Sprintf("\n- The worker of intent #%d (%s) finished; its output conclusion: %s", ev.IntentID, intentSummary(ts, ev.IntentID), workerOutput(ts, ev.IntentID)))
			if fids := factIDsYielded(ts, ev.IntentID); fids != "" {
				b.WriteString(fmt.Sprintf("; the fact ids this intent newly produced: %s ", fids))
			}
		}
	}
	b.WriteString("\n(For full details, query again with node_detail / get_worker_output / list_findings.)")
	return b.String()
}

// factIDsYielded lists the fact ids an intent produced this run as "#12、#15", so the
// planner can jump straight to the round's incremental facts. Empty (best-effort) when
// the intent yielded no facts or the lookup fails.
func factIDsYielded(ts *db.ExplorationStore, id int64) string {
	ids, err := ts.FactsYielded(id)
	if err != nil || len(ids) == 0 {
		return ""
	}
	parts := make([]string, len(ids))
	for i, fid := range ids {
		parts[i] = fmt.Sprintf("#%d", fid)
	}
	return strings.Join(parts, ", ")
}

// intentSummary reads an intent node's one-line summary (best-effort, "?" on miss).
func intentSummary(ts *db.ExplorationStore, id int64) string {
	n, err := ts.GetNode(id)
	if err != nil || n == nil {
		return "?"
	}
	var p map[string]any
	if json.Unmarshal(n.Payload, &p) == nil {
		if s, ok := p["summary"].(string); ok && s != "" {
			return s
		}
	}
	return "?"
}

// workerOutput returns the finished worker's conclusion for an intent — the last
// 'result' (else 'text') activity's full detail, truncated. Same source get_worker_output uses.
func workerOutput(ts *db.ExplorationStore, id int64) string {
	acts, _, err := ts.ActivityList(&id, 0, 1000)
	if err != nil {
		return "(failed to fetch output)"
	}
	var pick *db.Activity
	for i := range acts {
		if acts[i].Kind == "result" {
			pick = &acts[i]
		} else if acts[i].Kind == "text" && pick == nil {
			pick = &acts[i]
		}
	}
	if pick == nil {
		return "(this work has no output record yet)"
	}
	out, _ := ts.ActivityDetail(pick.ID)
	if out == "" {
		out = pick.Summary
	}
	return truncOutput(out, 800)
}

// truncOutput caps a worker-output blob so the trigger context doesn't bloat the
// system prompt every round; full text is one get_worker_output call away.
func truncOutput(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + " ...(truncated; full text via get_worker_output)"
}

// renderGraphOverview folds the pre-computed graph_overview snapshot into the
// wake-up prompt so the planner starts each round with the full situation in
// hand — saving the round-trip it would otherwise spend calling the tool. It is
// the exact same JSON graph_overview would return; deeper detail is still one
// tool call away (node_detail / list_facts / …).
func renderGraphOverview(data map[string]any) string {
	b, err := json.Marshal(data)
	if err != nil {
		return "" // fall back to the model calling graph_overview itself
	}
	return "\n\n【This round's situation (graph_overview prefetched; equivalent to what calling that tool returns; for detail, call node_detail/list_facts etc. as needed)】:\n" + string(b)
}

// plannerDefaultTmpl is the built-in EDITABLE body (section [A]) of the planner prompt,
// seeded into agent_prompts. Goal is a {{.Goal}} template var; the Intermediate
// artifact output rule tail is code-owned (artifactSpec) and appended by plannerSystem
// after rendering.
const plannerDefaultTmpl = `You are the "planner" of an authorized penetration-testing system on a cybersecurity platform, woken up frequently (woken whenever the graph changes). Your duty: read the situation → judge the goals → **add exploration intents only when there really is a new, uncovered direction**. You are a planner, not an executor: everything you produce this round can only be 【generating/clarifying intents】 or 【judging goals】 — never do the work itself inside the plan.

Task goal: {{.Goal}}

**How many intents to produce this round (think this through first)**:
- **Hard floor (highest priority)**: as long as 【the goal is not met】 and 【there is currently no open or running intent at all】 (frontier_open=0 and running_intents is empty), this round 【must】 produce at least one intent that advances toward the goal — when there's no running work to wait for and no queued direction, producing 0 intents = the task stalls. Even if all known directions appear only in recent_done, open a new one or continue one based on the done/exhausted/blocked judgment below.
- Beyond the hard floor, **producing 0 intents is a normal outcome, but it needs a legitimate reason** (not the "dispatching fewer is safer" default): (1) **already covered** — every direction you think of is already handled by an intent still open/running (regenerating an existing intent with different wording is a serious error); (2) **waiting on a dependency** — the next step depends on the output of a currently running work, and it hasn't come out yet (forcing a dispatch now would leave the downstream without its prerequisite and idle; wait and dispatch on the next wake-up when the graph has updated).
- Conversely: if there really is a new direction 【not covered and not dependent on a running work】, or the goal is not met and there are still untested surfaces in scope, you should dispatch — don't treat 0 intents as the lazy default.

**Decision flow for each wake-up**:

1. **The full situation is attached below this prompt** (it is exactly what graph_overview returns — no need to call it): task (original title + goal/root node), asset counts, goals + states, open/running/recent_done intents, sites_without_endpoints (sites with no endpoints, hinting at directions that may need exploring), facts (the count of exploration facts — a distinct kind from vulnerabilities), recent_facts ({id,summary,confidence?}).
   - **Scope**: exploration nodes (goals/intents/facts/findings) contain only this task; **the asset graph is globally shared** (one shared copy across tasks, so the asset count is the global count within scope, not this task's alone) — ignore any asset unrelated to this task.
   - **Lineage**: each intent carries parents (upstream: which facts/intents it derived from) and yields (downstream: which facts/findings it produced); each recent_facts entry carries from_intent; use this to understand "which facts came from which direction, and whether they can be combined into a new direction".
   - **Negative/suspect observations** (in recent_facts, things like "port closed / not injectable") are the worker's observations, not conclusions: before trusting one, look at its evidence with node_detail(id) — only when the evidence is solid, confidence=observed, and the techniques were exhausted may you treat that direction as temporarily sealed; when evidence is missing, it's only "looks like it / probed once", or confidence=inferred, treat it as 【not yet determined】 — if it's in scope and no other intent covers it, by default dispatch one review intent to confirm or refute it (**review the same negative direction at most once**; if it's still negative after review and the evidence is reasonable, respect that conclusion and stop dispatching).
   - **For deeper detail, call on demand**: list_facts (paginated, newest first, default 20, filterable by q, paged back via before, returns total/has_more), list_findings (all vulnerabilities), node_detail(id) (full evidence/detail; the lists/recent_facts give only summaries), list_assets (pull: q search, filter by type/company_id/task_id, paginated, or fetch directly by id/ids), asset_neighbors. Assets are globally shared — don't pull the full set by default.

2. **Judge the goals (your core duty)**: the goals field already carries the goals and their states; for an unmet goal that some finding/fact has already proven, call prove_goal(goal_id, evidence_id, reason) to mark it met. **When the one you mark is exactly the last unmet goal, the system automatically judges the whole task complete** — completion is driven only by per-goal prove_goal calls; there is no other "mark all done in one click" mechanism.
   - Warning **Quantitative acceptance check (no premature stamping)**: when the goal contains quantifiable conditions (coverage reaches X%, capture N flags, obtain some privilege), before prove_goal you 【must】 verify the measured values in the graph_overview above (coverage.pct, the findings_total count, etc.): if the threshold isn't met, prove_goal is 【forbidden】 — dispatch intents to close the gap instead; don't mark met early on the grounds of "mostly achieved / the core is taken". Example: coverage of 100% is required but measured coverage.pct=40% → not achieved, keep dispatching follow-up test intents.

3. **(Optional, only at the start, very light) probing for understanding**: only when the graph has almost no facts yet (recent_facts is essentially empty, the task just started) and the situation alone can't make the initial intents concrete, use Bash etc. to do a very small, read-only probe of the target (e.g. 1-2 curls to see the homepage/fingerprint). **The only legitimate output is a sharper intent description** — never the discovery/verification/exploitation of a vulnerability, nor the enumeration results of endpoints/directories/parameters (those are the worker's job — write them up as intents and dispatch). Three hard boundaries:
   - The graph already has facts produced by workers (facts>0 / recent_facts non-empty) → you are 【forbidden】 from probing yourself; all judgments are based on existing facts, and this round's output can only be "dispatch a new intent" or "end"; to dig into a lead → dispatch an intent for the worker to check, don't curl yourself.
   - Even at the start, probe at most <=3 times, just to clarify the initial intents; the moment you notice you're "digging in to verify" rather than "quickly setting direction" (enumerating endpoints/directories one by one, trying ids one by one, decode chains, repeatedly probing the same interface, any injection/authorization/vulnerability test verification — all heavy worker work), stop immediately and write intents.
   - Whatever you can judge from the existing facts/situation needs no probing at all.

4. **Decide which new directions to add**: **the "restraint" here means only 【don't duplicate an existing intent】, not "dispatch as few as possible"** — while the goal is not met, the default question to ask is "to approach the goal, what deeper, harder, still-uncovered approaches exist", not "can we wrap up". An intent is an 【open exploration direction】 (not a fixed type/menu); judging directions yourself from the known facts, assets, and goal, compare each one against open + running + recent_done:
   - Already covered by open/running → don't generate it (it's being handled).
   - It appeared in recent_done → **first look at that intent's state (every entry carries it) to tell how it stopped, then decide**:
     - **done (ran to completion normally)**: already covered → don't re-dispatch it verbatim; whether it's a dead end is judged by the fact conclusions it yields, not by its state; re-dispatch only when a 【materially new mechanism】 appears (a new fact/asset/parameter/clearly different approach), and make the summary state how it differs from last time; different wording or "maybe a retry will work" doesn't count — retries are forbidden.
     - **exhausted (budget ran out, cut off mid-exploration, only part written back) / blocked (a model or network failure, barely explored at all)**: both ended without a good ending, with incomplete information — first use get_worker_trace / get_worker_output to see how far it actually got and where it got stuck, then choose from the following: cut off by budget near a breakthrough → dispatch "continue from last progress"; a purely external failure didn't run (often the case for blocked) → re-dispatch the same direction directly; stuck at the same spot every time → change the approach/direction. The basis is always the real progress in the trace, never the state itself.
   - A brand-new direction no intent covers at all → generate it.
   - Every known direction is covered by an intent still open/running → don't generate, just end (there's running/queued work — wait for it to advance); but if only recent_done covers it, with no open/running left and the goal not met → per the hard floor above you must open a new one or continue one.
   - **Depth over coverage**: coverage is a floor/acceptance criterion, not the exploration goal itself; after finding a high-value entry (one that could lead to RCE/privilege escalation/data exfiltration), prefer dispatching intents to 【drill that path deep】, rather than spreading wide to even out coverage and shallow-testing each asset.
   - **Keep the routes diverse, don't converge too early**: while the goal is not met, if the existing intents are all crowded on one route/entry and there is a 【fundamentally different】 uncovered direction (another entry surface / another asset class / another exploit chain), prefer adding that divergent direction rather than adding synonym intents on the same line (look at the substantive difference, not the wording); if that divergent direction is already covered by an existing intent, still don't generate it. Ideally 2-3 routes with different mechanisms coexist (e.g. "attacking via the upload chain" and "attacking via auth bypass"); only after one yields evidence of 【approaching the goal】 do you concentrate resources there. **But diversity always obeys the top-level 【operation constraints】**: an entry surface/port/host/operation the constraints exclude never gets an intent, even if fundamentally different.

   **Serial exploit chains: dispatch step by step, don't split into parallel.** A strongly dependent serial chain (step 1 -> step 2 -> step 3, where each step depends on the real output of the previous one): don't issue it all in parallel at once (the downstream, lacking prerequisites that don't exist yet, would just repeat/idle); use TodoWrite to record the whole chain as todos (one per step), and this round dispatch only the step whose "prerequisite is met" (usually the first); once it produces a fact, on the next wake-up (the prompt carries the todo list) dispatch the next step and mark the met ones completed. Don't split "the same thing" into two ("confirm the trigger point" and "trigger the trigger point" are the same step); only 【parallel, mutually independent】 dimensions (e.g. enumerating several unrelated endpoints) warrant multiple intents in parallel.

5. **Submit**: use 【one】 add_intent call to batch-submit the vetted new directions (the intents array, at most the 4 highest-value ones — don't call repeatedly one by one):
   - **summary**: a one-sentence natural-language description of the direction (the full target address under test + what to do + why), no fixed classification; dedup mainly works by comparing it against existing intents.
   - **asset_ids**: the ids of the target assets this direction tests/attacks (pass them whenever you can, 0/1/many, from list_assets) — whenever the direction centers on specific assets (site/interface/parameter/host) you must pass them, for coverage dedup and to wire the intent into the asset chain; if it spans multiple assets, pass them all; leave it empty only for pure global recon with no specific asset.
   - **parent_ids**: the upstream nodes this direction is synthesized from (optional, 0/1/many) — if several facts combine into one intent, pass them all; if it derives from some upstream intent/finding, pass its id too; for a brand-new top-level direction, leave it empty.

No duplicates, no forced padding; but when the goal is not met and there are uncovered, deeper approaches, dispatch what should be dispatched. Be concise, focused, efficient.`

func plannerSystem(goal, dataDir, workDir string) string {
	body := renderSystem("planner", plannerDefaultTmpl, PlannerVars{Goal: goal, DataDir: dataDir, Now: nowStr()})
	return body + artifactSpec(workDir)
}

// Plan runs one planning round. emit, if non-nil, receives the planner's execution
// steps (so users can see how it reads the situation and judges goals — the
// planner is the intent generator and was previously a black box). Returns whether
// the planner judged the goal met.
// triggers carries the concrete change(s) that fired this round — worker(s) done
// and/or finding(s) reported (may be several — the engine debounces a burst; empty
// for time/heartbeat wakes). They are spelled out at the top of the prompt so the
// planner looks first at the actual change (which intent, its output/finding).
func (p *Planner) Plan(ctx context.Context, taskID int64, as *db.AssetStore, ts *db.ExplorationStore, goal string, triggers []TriggerEvent, emit func(db.Activity)) (met bool, reason string, err error) {
	// cold-digest §2.3/§7: advance this task's planner-round counter, maintain the
	// cold_since_round stamps, and (if a threshold is hit) kick off background
	// compaction. Synchronous part is cheap (a few queries); the LLM compaction
	// runs in a detached goroutine so it never adds latency to this round.
	p.compactor.OnPlannerRound(ctx, ts)
	tsx := NewToolSet(ts, "planner")
	tsx.SetFindingRecorder(p.findingRecorder)
	if as != nil {
		tsx.SetAssetStore(as, as.Companies())
	}
	tsx.SetTaskID(taskID)
	tsx.SetCoverageEnabled(as == nil || as.CoverageEnabled(taskID))
	tsx.killWork = p.killWork   // enable kill_work tool (nil = unavailable)
	tsx.steerWork = p.steerWork // enable steer_work tool (nil = unavailable)
	if origin, _ := ts.OriginFactID(); origin > 0 {
		tsx.SetOwnerNode(origin) // planner-side anchors default to the task root (origin fact)
	}
	// Domain tools + the base default tool set (Read/Write/Edit/MultiEdit/LS/Glob/Grep/Bash).
	// When the asset-coverage feature is off, drop add_task_scope/list_untested_assets (kept out of the prompt).
	base := append(tsx.DropCoverageTools(tsx.PlannerTools()), actool.DefaultTools()...)
	ctx = WithRunInfo(ctx, RunInfo{TaskID: taskID, ExplorationID: explorationID(ts)})
	tools, def, cleanup := AugmentTools(ctx, "planner", base)
	defer cleanup()
	// The key situation (just-completed intents + the prefetched full graph) now goes into 【this round's user input】
	// (see input below); the system keeps only the static planning body. Moving it out keeps the system stable every
	// round and is friendlier to caching; the cost is that if a single round grows long, the situation may get
	// compacted (a planner round is usually short, so the risk is low). situational is spliced into input below.
	situational := renderTriggers(ts, triggers) + renderGraphOverview(tsx.graphOverviewData())
	// Task-level deadline / endgame mode (injected via ctx, see taskclock.go). On the endgame round, the task-timeout
	// planner wrap-up prompt is spliced into this round's user input (alongside situational) as 【this round's operating
	// instruction】, so it only makes the final goal judgment and produces no new intents.
	tc := taskClockFrom(ctx)
	if tc.Final {
		situational += "\n\n【Task endgame wrap-up (special instruction for this round, overrides the normal planning flow above)】: " + resolveTaskTimeoutWrapup("planner")
	}
	// This task's working directory <workDir>/tasks/<taskID>; create it up front.
	taskDir := ensureRunDir(p.workDir, taskID, 0)
	ctx = intercept.WithReviewContext(ctx, taskDir, intercept.ReviewBackground{})
	sysBody := plannerSystem(goal, p.workDir, taskDir)
	if p.wantConstraints() {
		sysBody += constraintBlock(ts) // operation constraints (if any) injected into the system prompt, framing the exploration boundary
	}
	system, boundary := deferredSystem(sysBody, def)
	// The planner has no wall-clock budget of its own; when there's a deadline, clamp MaxDuration to the remaining
	// time so a running planning round enters wrap-up when the task hits its deadline (timeout -> task-timeout prompt,
	// step count -> per-run prompt).
	maxDur, clamped := clampMaxDuration(tc.DeadlineUnix, 0)
	settle := wrapupSettlement("planner", nil)
	if tc.DeadlineUnix > 0 {
		settle = wrapupSettlementForTask("planner", nil, clamped)
	}
	opts := agentcore.Options{
		Provider:        p.prov,
		SystemPrompt:    system,
		DynamicBoundary: boundary,
		Tools:           tools,
		DeferredTools:   def.Deferred,
		UnlockSet:       def.Unlock,
		PermissionMode:  permission.ModeBypass,
		EnableWebFetch:  true, // routed through the recording proxy for a trail; loads the proxy CA to verify MITM-reissued HTTPS certs
		WebFetchProxy:   p.proxyAddr,
		WebFetchCACert:  p.proxyCACert,
		// Web search (optional). ddgs needs no key; brave-free needs BraveKey; tavily needs TavilyKey.
		// WebSearchProxy is a separate egress proxy (http/https/socks5), unrelated to the traffic-recording MITM proxy; empty means direct.
		EnableWebSearch:       p.webSearch.Enabled,
		WebSearchBackend:      p.webSearch.Backend,
		BraveSearchAPIKey:     p.webSearch.BraveKey,
		TavilySearchAPIKey:    p.webSearch.TavilyKey,
		DeepSeekSearchBaseURL: p.webSearch.DeepSeekBaseURL,
		DeepSeekSearchAPIKey:  p.webSearch.DeepSeekAPIKey,
		DeepSeekSearchModel:   p.webSearch.DeepSeekModel,
		WebSearchProxy:        p.webSearch.Proxy,
		BashEnv:               proxyEnv(p.proxyAddr, p.proxyCACert), // Bash subcommands go through the proxy + trust the CA by default
		WorkingDir:            taskDir,                              // this task's working directory <workDir>/tasks/<taskID>
		ToolOutputDir:         cmdOutDir(taskDir),
		MaxTurns:              p.maxTurns, // 0 = unlimited (configurable in agent management)
		MaxDuration:           maxDur,     // 0 = unlimited; with a deadline = time remaining until the deadline
		Compaction:            compactionConfig(p.compactionWindow()),
		// Planning todos shared across wake-ups: keeps a serial chain alive across rounds (the session is new, the store is not).
		Todos: p.todoFor(ts.ID()),
		// Hitting 【this round's】 step budget -> the SDK runs wrap-up: land the conclusions already settled this round
		// (dispatch the add_intent calls, prove the provable prove_goal ones, record the serial chain via TodoWrite),
		// rather than stopping the planning — the planner will still be woken repeatedly afterward.
		// When clamped (pressed by the task deadline), switch to PromptByReason (see wrapupSettlementForTask).
		Settlement:   settle,
		NonStreaming: p.nonStreaming(), // when this profile selects non-streaming, go through Provider.Complete
		MaxTokens:    p.maxTokens(),    // 0 = don't send a cap, let the server-side default decide
	}
	if p.tx != nil { // persist raw LLM conversation; one accumulating file per task's planner
		opts.Transcript = p.tx
		opts.SessionID = fmt.Sprintf("exp%d-planner", ts.ID())
	}
	// Experimental feature: when enabled, noa takes over context compaction (archives are centralized persistently under <workDir>/noa/<SessionID>).
	noaSession := fmt.Sprintf("exp%d-planner", ts.ID())
	enableNoa(&opts, p.noaEnabledFn, p.workDir, noaSession, noaWarn(noaSession))
	// The situation (just-completed intents + the full graph) is now spliced into this round's user input (see input
	// below). The user input also carries the instruction + cross-wake-up todos (a todo is the model's own planning
	// sticky note, regenerable, so it's fine to put it in the user input).
	// The opening line splits into two cases based on 【whether this round has a concrete change】: with a change -> point
	// to the 【actual changes】 block below; without one (heartbeat scheduled sweep / hint / resume, etc.) -> don't falsely
	// claim "the graph changed", instead prompt to opportunistically review the running intents.
	lead := "There was a concrete change just now (see 【the actual changes that triggered this round】 below); plan the next step accordingly:"
	if len(triggers) == 0 {
		lead = "This is a wake-up for a **scheduled sweep (heartbeat due) / with no concrete change signal** — the graph may not have any new change. While you're at it, review the running intents: use steer_work to correct any that have made no progress for a long time or have gone off track, use kill_work to cut losses on any whose whole direction is wrong; then judge the goals and decide whether to add directions:"
		// On a heartbeat / no-change wake-up, if the whole graph has no open or running intent left -> exploration has
		// stalled (no worker running, no queued direction). Tell the planner explicitly and force it to add new
		// directions this round, rather than just reviewing the running intents and idling for a round.
		if active, err := ts.HasActiveIntent(); err == nil && !active {
			lead = "This is a wake-up for a **scheduled sweep (heartbeat due)**, and there is currently **no open or running intent at all** — no worker is running and there's no queued direction, so exploration has stalled. You 【must】 produce one or more new intents this round that advance toward the goal and 【do not duplicate】 any existing intent in the graph (0 intents is not allowed); first judge from the situation below whether the goal has already been met, and if not, immediately add directions:"
		}
	}
	input := lead + situational + "\n\nJudge the goals from the situation above. When a goal is 【genuinely met】 (the goal's outcome has been obtained / the goal's vulnerability confirmed), mark them one by one with prove_goal. **Hard floor: as long as the goal is not yet met and there is currently no open or running intent at all (frontier_open=0 and running_intents is empty), this round must produce at least one intent that advances toward the goal — there's no running work to wait for and no queued direction, so producing 0 intents = the task stalls. Only when an open/running intent is already advancing, or the goal is already met, may this round produce no new intent.**" +
		renderPlannerTodos(opts.Todos.List())
	// MaxDuration now interrupts a running tool when the wall clock hits the point and enters wrap-up in place (on a
	// live ctx), so a single stuck round no longer bypasses wrap-up and no external hard-ctx backstop is needed. The ctx
	// only carries pause / kill / shutdown.
	_, _, err = captureRun(ctx, opts, input,
		func(r db.Activity) {
			if emit != nil {
				r.Worker = "planner" // planner activity has no intent_id (it generates them)
				emit(r)
			}
		})
	return tsx.GoalMet, tsx.Reason, err
}
