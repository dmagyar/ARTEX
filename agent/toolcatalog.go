package agent

import (
	"context"
	"encoding/json"

	actool "github.com/Autumn-27/norma/tool"
)

// This file turns the "built-in tools" from pure code into an enumerable catalog that the DB can override:
//   - BuiltinToolSeeds(): expands the built-in tool sets of the three executing agents into seed records (key +
//     description + parameter schema + the agents they are bound to by default), which the server seeds idempotently
//     into the tools table at startup.
//   - The ToolResolve hook: at runtime it applies the DB's tools rows to the assembled tools — "filter per agent +
//     override the description/schema + inject parameter defaults". The key/handler stay in the code layer; the DB
//     only changes "the prose and the defaults".
// The handler (the Call behavior) always comes from the code — the DB can't change it, only the description and the
// default input parameters the model sees.

// ToolSeed is the seedable snapshot of one built-in tool: the key is CoreTool.Name() (bound tight to the handler,
// read-only in the UI), Desc/Schema come from the tool definition in the code, and Agents lists the agents the code
// gives it by default.
type ToolSeed struct {
	Key    string         // = CoreTool.Name(), the primary key, immutable
	Desc   string         // the top-level description (overridable in the UI)
	Schema map[string]any // the parameter JSON-Schema (structure read-only; description/default editable in the UI)
	Agents []string       // the agent keys it is bound to by default (worker/planner/mainagent)
}

// builtinToolsByAgent builds each executing agent's domain tool set from a "read-only husk" ToolSet (nil stores).
// The tool constructors only stuff closures into the Spec and never dereference the store at construction time, so
// this is nil-safe — these tools are only used here to read Name()/Description()/InputSchema(), never Call.
//
// Deliberately 【excludes】 the SDK's generic tools actool.DefaultTools() (Read/Write/Edit/MultiEdit/LS/Glob/
// Grep/Bash): every agent owns them unconditionally, so there is no "bind it to whom" trade-off, and most of their
// documentation lives in Prompt() (this table only overrides Description(), which would give a misleading
// half-coverage). Not seeded → no DB row → ToolResolve passes them through untouched, behaving exactly as before.
// Only artex's own domain tools enter the table and become manageable.
func builtinToolsByAgent() map[string][]actool.CoreTool {
	ts := NewToolSet(nil, "")
	return map[string][]actool.CoreTool{
		"mainagent": ts.MainAgentTools(),
		"planner":   ts.PlannerTools(),
		"worker":    ts.WorkerTools(),
		// goals (the goal decomposer) binds set_goals + set_constraints by default: it relies on them to write the
		// decomposed goals and the extracted operation constraints into the store. It shares the same managed tools
		// with mainagent, so the web UI can change the description/schema and tick them per agent.
		"goals": {ts.setGoals(), ts.setConstraints()},
		// auto binds the vulnerability-reporting + asset-management tools by default; other domain tools can be
		// ticked on in the UI as needed.
		// A new database gets this from the seed; an old one is migrated by seedAutoDefaultBindings.
		"auto": {ts.addFinding(), ts.insertAssets(), ts.addCompanyScope(), ts.listAssets(), ts.listCompanies()},
		// pentest (the standalone pentest agent) binds by default: query assets / insert assets / report a finding /
		// list findings / query companies.
		// A new database gets this from the seed; an old one is migrated by seedPentestDefaultBindings.
		"pentest": {ts.listAssets(), ts.insertAssets(), ts.addFinding(), ts.listFindings(), ts.listCompanies()},
	}
}

// defaultUnbound: these system tools still enter the catalog as usual (visible in the web UI, manually tickable per
// agent), but by default they are 【bound to no agent】 — ToolResolve drops a tool with an empty binding for every
// agent, so it needs an explicit opt-in.
// They still stay in some agent's base tool set (e.g. goal_met in PlannerTools) for two reasons: so the seed can
// construct them and get their desc/schema, and so that once a user binds them back, the runtime base has them and
// ToolResolve can keep them.
//
// goal_met: bypasses per-goal prove_goal and declares 【the whole task complete】 straight from the global view — a
// heavy power with a real risk of misjudgment, and redundant with "prove_goal marks the last goal → auto-completion",
// so it is given to no agent by default and bound manually when needed.
var defaultUnbound = map[string]bool{"goal_met": true}

// BuiltinToolSeeds merges the per-agent built-in tool sets into a deduplicated seed list: tools with the same name
// (e.g. list_assets, which several agents all have) collapse into one entry with the union of their Agents; tools in
// defaultUnbound are forced to an empty binding.
func BuiltinToolSeeds() []ToolSeed {
	byAgent := builtinToolsByAgent()
	order := []string{"mainagent", "goals", "planner", "worker", "auto", "pentest"}

	type acc struct {
		tool   actool.CoreTool
		agents []string
	}
	m := map[string]*acc{}
	var keys []string
	for _, ak := range order {
		for _, t := range byAgent[ak] {
			a, ok := m[t.Name()]
			if !ok {
				a = &acc{tool: t}
				m[t.Name()] = a
				keys = append(keys, t.Name())
			}
			a.agents = append(a.agents, ak)
		}
	}

	out := make([]ToolSeed, 0, len(keys))
	for _, k := range keys {
		a := m[k]
		agents := a.agents
		if defaultUnbound[k] {
			agents = []string{} // in the catalog and manually bindable, but given to no agent by default (stored as [] rather than null, consistent with the other tools)
		}
		out = append(out, ToolSeed{
			Key:    k,
			Desc:   a.tool.Description(),
			Schema: a.tool.InputSchema(),
			Agents: agents,
		})
	}
	return out
}

// ToolResolve, if set, post-processes an agent's fully-assembled tool list against
// the DB tools table: it drops tools not bound to this agent (or globally disabled)
// and wraps the rest so the model sees the DB-overridden description/schema and
// default input parameters get injected. Tools with no matching DB row (MCP/skill/host tools like
// traffic) pass through untouched. nil = tools unchanged. Wired in server/assembly.go.
var ToolResolve func(ctx context.Context, agentKey string, tools []actool.CoreTool) []actool.CoreTool

// DecorateTool wraps t so Description()/InputSchema() report the DB overrides and
// Call() injects scalar parameter defaults (from schema's "default" props) whenever
// the model omitted them. Name/Prompt/permission/scheduler flags delegate to t, so
// the tool's identity and handler are unchanged. Empty desc/schema fall back to t's.
func DecorateTool(t actool.CoreTool, desc string, schema map[string]any) actool.CoreTool {
	if desc == "" {
		desc = t.Description()
	}
	if len(schema) == 0 {
		schema = t.InputSchema()
	}
	return &overriddenTool{CoreTool: t, desc: desc, schema: schema}
}

// overriddenTool is a CoreTool decorator: it embeds the original (so all behavioral
// methods — Prompt/IsReadOnly/IsConcurrencySafe/CheckPermissions/Name — delegate)
// and overrides only the model-facing description/schema plus default injection.
type overriddenTool struct {
	actool.CoreTool
	desc   string
	schema map[string]any
}

func (o *overriddenTool) Description() string         { return o.desc }
func (o *overriddenTool) InputSchema() map[string]any { return o.schema }

func (o *overriddenTool) Call(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	return o.CoreTool.Call(ctx, injectDefaults(in, o.schema), tc)
}

// injectDefaults fills scalar parameter defaults declared in the (possibly edited)
// schema into the input JSON whenever the model omitted the field or left it empty/
// null. Structure (names/types/required) is untouched — only the default values are merged in.
func injectDefaults(in json.RawMessage, schema map[string]any) json.RawMessage {
	defs := scalarDefaults(schema)
	if len(defs) == 0 {
		return in
	}
	m := map[string]json.RawMessage{}
	if len(in) > 0 {
		if err := json.Unmarshal(in, &m); err != nil {
			return in // non-object input: don't touch it
		}
	}
	changed := false
	for k, dv := range defs {
		if cur, ok := m[k]; !ok || isEmptyJSON(cur) {
			m[k] = dv
			changed = true
		}
	}
	if !changed {
		return in
	}
	b, err := json.Marshal(m)
	if err != nil {
		return in
	}
	return b
}

// scalarDefaults extracts properties[k]["default"] for scalar params (string/
// integer/number/boolean). Array/object defaults are skipped: merging them is
// ambiguous and not worth the surprise.
func scalarDefaults(schema map[string]any) map[string]json.RawMessage {
	props, _ := schema["properties"].(map[string]any)
	if len(props) == 0 {
		return nil
	}
	out := map[string]json.RawMessage{}
	for name, raw := range props {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		dv, ok := p["default"]
		if !ok || dv == nil {
			continue
		}
		switch p["type"] {
		case "string", "integer", "number", "boolean":
			if b, err := json.Marshal(dv); err == nil {
				out[name] = b
			}
		}
	}
	return out
}

func isEmptyJSON(raw json.RawMessage) bool {
	s := string(raw)
	return s == "null" || s == `""`
}
