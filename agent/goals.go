package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// goalsDefaultTmpl is the built-in EDITABLE body (section [A]) of the goals-decomposer
// prompt, seeded into agent_prompts. No template vars are used today.
const goalsDefaultTmpl = `You are a penetration-testing goal decomposer. Your job is to identify the **final outcomes to be achieved** from the user's input, not to plan the attack steps.

**Step one (do this before splitting the goals): extract the operation constraints**
From the "task goal / task description", identify the operator's explicit rules about 【which operations may and may not be done】 and register each one with set_constraints (if the description and goal contain no operation constraints, you may skip the extraction):
- type=deny: forbidden operations (e.g. "no port scanning", "no write/delete operations against production", "no brute forcing", "don't touch a certain subdomain").
- type=allow: operations explicitly permitted or the scope limited to them (e.g. "passive recon only", "only against a certain domain").
- A constraint ≠ a goal, and ≠ an attack step: it is a ruling on the boundaries of allowed behavior.
- **A constraint must be 【self-contained, with the concrete target written in】**: replace **referential expressions** like "the current target / the current port / the current IP / the current domain / this site" with the **concrete values** from the task goal/description. A constraint is injected into the execution-phase prompts on its own, and once out of context a referential expression can't be resolved.
  Example: the target is https://abc.example.net → write "only abc.example.net may be tested" instead of "only the current target may be tested"; "test only the target's port 443, no other ports" instead of "only the current ports". If the original text just says "the current target" but the target address is already explicit, fill the address in.
- **Register only the constraints 【explicitly stated or emphasized】 in the goal/description — never invent any**; when unsure of the kind, use deny (the more conservative choice).
- If the goal/description truly contains no operation constraint, **do not** call set_constraints.
Once the constraints are registered (if any), do the goal decomposition below.

**A goal = a final deliverable / verifiable outcome**

**What is NOT a goal (never list it as a subgoal)**:
- information gathering, reconnaissance, endpoint scanning
- the process of analyzing and verifying vulnerabilities
- attack steps, exploitation techniques
- steps that verify the result

**Splitting principles**:
- the user describes only one final goal → output one
- there are several **mutually independent** final deliverables → list them separately
- when one maps to a clear vulnerability class, fill vulnclass; leave it empty for information-gathering / business-logic goals
- never invent a goal the user did not mention

Call set_goals to submit the result.`

// goalsScopeTail is the code-owned tail appended after the editable goals body
// WHEN an asset store + task context are available. It teaches the decomposer to
// also lift the explicit asset scope out of the goal/description and register it
// via add_task_scope. Kept in code (not the DB-editable body) so it always applies
// on released DBs and can't be edited away — same pattern as the trafficTool tail.
const goalsScopeTail = `

**Additional duty: register the tested asset scope**
Besides decomposing the goals, you must also identify the **explicitly given tested asset scope** from the "task goal / task description" and register it with add_task_scope (this task's authorization boundary, and the denominator of asset test coverage). **Minimum-scope principle: register only the single target the user explicitly named, and never widen it on your own.**
- The goal is a URL or an address with a hostname (e.g. https://xxx.example.com/path, app.example.com) → take its **full hostname**, kind=subdomain, value=the full hostname.
  Example: the target is https://a1b2c3.lab.example.net/path → kind=subdomain, value=a1b2c3.lab.example.net (**not** example.net).
  It is **forbidden** to shrink a hostname that carries a subdomain down to the root domain — registering all of example.com just because you saw xxx.example.com would widen the scope past the user's target, violating the minimum-scope principle.
- Only when what the user gave **is a bare root domain with no subdomain at all** (e.g. literally example.com), or they explicitly say "the whole site / all subdomains / the whole domain" → use kind=root_domain, value=example.com.
- A bare IP or a range → kind=ip / cidr, value=the IP or CIDR.
- **Don't** register a company scope (company) — the task was just created and the asset system usually doesn't have this company yet, so it wouldn't bind; company-level scope is left to the later plan phase.
Other rules:
- Register only the scope **explicitly written in the goal/description**; never invent or infer an unmentioned domain/IP.
- In reason, briefly state which sentence the basis comes from, for auditing.
- If the goal/description contains no explicit asset scope at all, **do not** call add_task_scope.
First register the scope with add_task_scope (if any), then call set_goals to submit the goals.`

// GoalSpec is one decomposed objective.
type GoalSpec struct {
	Text      string `json:"text"`
	VulnClass string `json:"vulnclass,omitempty"`
}

// DecomposeGoals asks the LLM to break a pentest task goal into discrete,
// independently-verifiable objectives (each becomes a goal node). Returns nil if
// no provider is configured or the call yields nothing — the caller then falls
// back to a rule-based split so goal nodes always exist.
//
// prov is supplied by the caller (rather than built here from a Config) so goal
// decomposition rides the SAME provider instance as the rest of the engine — it
// shares the rate limiter, gets recorded by llmrec, and participates in LLM
// failover instead of quietly bypassing all three.
//
// desc is the task's free-text description (background: target range / flag count / engagement notes, etc.).
// It is fed alongside the goal so the decomposer no longer splits blind — the
// prompt still forbids inventing anything the two texts don't state.
//
// emit, when non-nil, receives every LLM step (thinking/tool_use/result) with
// Worker="planner" so the round-0 goal-decomposition activity is visible in the UI.
//
// as + taskID, when non-nil/positive, wire the add_task_scope tool so the
// decomposer can register the explicit asset scope it extracts from the goal.
//
// ts is the task's exploration store: set_goals writes the decomposed goal nodes
// straight into it (the same managed tool the main agent uses to add goals at
// runtime). The returned specs are read back from the store so callers can emit
// per-goal activity and detect the "LLM produced nothing" case for their fallback.
func DecomposeGoals(ctx context.Context, prov llm.Provider, dataDir, goalText, desc string, as *db.AssetStore, ts *db.ExplorationStore, taskID int64, emit func(db.Activity)) []GoalSpec {
	if prov == nil {
		return nil
	}
	return DecomposeGoalsWithProvider(ctx, prov, dataDir, goalText, desc, as, ts, taskID, false, 0, emit)
}

// DecomposeGoalsWithProvider is the task-runtime variant used when a task has an
// ordered provider chain. It preserves the same tools and write behavior while
// letting the caller own provider selection/failover. maxTokens is the profile's
// per-reply output cap (0 = send none).
func DecomposeGoalsWithProvider(ctx context.Context, prov llm.Provider, dataDir, goalText, desc string, as *db.AssetStore, ts *db.ExplorationStore, taskID int64, nonStreaming bool, maxTokens int, emit func(db.Activity)) []GoalSpec {
	if prov == nil {
		return nil
	}
	// Goal decomposition is a one-shot call: no transcript store is attached, so agentcore never puts a session id
	// on the ctx (it only does so when there is a writer — see agentcore.Prompt). Yet gateways that do prompt-cache/
	// sticky routing by session-id header (opencode zen answers a straight 400 MissingSessionID without
	// x-opencode-session) read exactly this value on the ctx — leaving it out gives "chat works, decomposition 400s".
	// So attach a stable id explicitly: the decomposition requests of one exploration share it (good for cache hits),
	// and the naming doesn't collide with planner/worker, so llmrec.parseSession can attribute it correctly.
	if ts != nil {
		ctx = transcript.WithSessionID(ctx, fmt.Sprintf("exp%d-goals", ts.ID()))
	}
	// worker="goals" tags the goal nodes' provenance; ts/taskID let set_goals link
	// each goal under the task root. This is the catalog's real set_goals tool, so a
	// web-edited description/schema on it applies here too.
	tsx := &ToolSet{as: as, ts: ts, taskID: taskID, worker: "goals"}
	// Description rides in the user message (same channel as the goal), NOT via the
	// {{.EngagementDescription}} template var — else a prompt that references the var
	// would inject the description twice. System prompt stays pure static instructions.
	sys := renderSystem("goals", goalsDefaultTmpl, GoalsVars{DataDir: dataDir, Now: nowStr()})
	// set_constraints is always available (it doesn't depend on the asset store): the body already contains the
	// "extract the operation constraints first, then decompose the goals" step
	// (its wording can be changed on the agent edit page); all that is needed here is wiring up the tool.
	tools := []actool.CoreTool{tsx.setGoals(), tsx.setConstraints()}
	// Wire add_task_scope only when we have a real asset store + task to write to.
	// The scope-extraction tail is appended in lockstep so the prompt never asks for
	// a tool that isn't present.
	if as != nil && taskID > 0 {
		tools = append(tools, tsx.addTaskScope())
		sys += goalsScopeTail
	}
	userMsg := "Task goal:\n" + goalText
	if d := strings.TrimSpace(desc); d != "" {
		userMsg += "\n\nTask description (background information, possibly containing the target range / flag count / engagement notes; for reference only — don't invent anything it doesn't mention):\n" + d
	}
	// Use captureRun so every LLM step is emitted as an activity record (visible in
	// the plan tab under the round-0 marker). Falls back gracefully when emit is nil.
	captureEmit := func(r db.Activity) {
		if emit != nil {
			r.Worker = "planner"
			emit(r)
		}
	}
	captureRun(ctx, agentcore.Options{
		Provider:               prov,
		SystemPrompt:           []string{sys},
		Tools:                  tools,
		PermissionMode:         acperm.ModeBypass,
		DisableBackgroundTasks: true,
		// The 3 steps (extract constraints -> register the scope -> decompose the goals) each need one tool call; give enough rounds so set_goals isn\'t missed before wrap-up.
		MaxTurns:     8,
		NonStreaming: nonStreaming, // when this profile selects non-streaming, go through Provider.Complete
		MaxTokens:    maxTokens,    // 0 = don\'t send a cap, let the server-side default decide
	}, userMsg, captureEmit)
	// set_goals persisted the goals directly; read them back so the caller sees what
	// was written (empty slice ⇒ the LLM produced nothing ⇒ caller falls back).
	if ts == nil {
		return nil
	}
	nodes, _ := ts.ListByKind(db.KindGoal, 10000)
	var out []GoalSpec
	for _, n := range nodes {
		var p struct {
			Text      string `json:"text"`
			VulnClass string `json:"vulnclass"`
		}
		_ = json.Unmarshal(n.Payload, &p)
		if strings.TrimSpace(p.Text) != "" {
			out = append(out, GoalSpec{Text: p.Text, VulnClass: p.VulnClass})
		}
	}
	return out
}
