package agent

import (
	"encoding/json"
	"fmt"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

const findingIDGuidance = "\n\n**Finding ID convention**: finding_id is the standalone finding record ID; finding_node_id is the exploration node ID. The id of list_findings / list_task_findings / node_detail / get_task_node_detail stays an exploration node ID — read the standalone number from the finding_id in the same response. get_finding_traffic / bind_finding_traffic use the standalone finding_id. The legacy update_finding_report still takes finding_node_id in its finding_id parameter. Don't use the number from report_finding's first line with the evidence tools, and don't guess at other numbers after an ID error."

// The server supplies the persisted setting. A missing setting/host is off.
// Consulted at assembly and again on writes so an already-running session
// cannot keep binding after the user switches the feature off.
var FindingTrafficBindingEnabled func() bool

func findingTrafficBindingEnabled() bool {
	return FindingTrafficBindingEnabled != nil && FindingTrafficBindingEnabled()
}

// Applied after ToolResolve: user descriptions and prompts remain intact, while
// all actual reporters (including Planner and custom chat agents) see the same
// API contract. Disabled/unbound tools are never reintroduced here.
func findingWorkflowTools(agentKey string, tools []actool.CoreTool) ([]actool.CoreTool, string) {
	if !findingTrafficBindingEnabled() {
		out := make([]actool.CoreTool, 0, len(tools))
		for _, tool := range tools {
			if tool.Name() == "bind_finding_traffic" {
				continue
			}
			if agentKey == "reporter" && (tool.Name() == "traffic_search" || tool.Name() == "traffic_get" || tool.Name() == "traffic_blob") {
				continue
			}
			switch tool.Name() {
			case "report_finding", "add_hint", "add_task_hint":
				// Work on a copy: toggling back on must restore the original schema.
				raw, _ := json.Marshal(tool.InputSchema())
				var schema map[string]any
				if json.Unmarshal(raw, &schema) == nil {
					stripTrafficParameters(schema)
					tool = DecorateTool(tool, tool.Description(), schema)
				}
			}
			out = append(out, tool)
		}
		return out, ""
	}
	out := append([]actool.CoreTool(nil), tools...)
	has := map[string]bool{}
	for i, tool := range out {
		has[tool.Name()] = true
		note := ""
		switch tool.Name() {
		case "report_finding":
			note = "\nBy default the reporter agent verifies and binds the traffic before writing the report. Whoever reports the finding keeps the verification command, the key output, and any real traffic IDs already held, with their purpose, in evidence, so the reporter agent can cross-check them against the execution record; there's no need to search packets just to bind. Explicit immediate binding remains supported: traffic_refs or evidence_hint_id may submit verified references, the latter reading the structured references of the given hint in this task; if any one of them is invalid, the whole report fails. TCP findings / findings without packets don't need these optional parameters. The returned finding_id and finding_node_id identify the standalone record and the exploration node respectively."
		case "add_hint", "add_task_hint":
			note = "\nWhen handing off a confirmed vulnerability, keep the verified traffic's IDs, roles, notes and ordering in that hint's traffic_refs (a single entry goes at the top level, a batch goes in the corresponding hints element), and state in text which specific vulnerability it proves. The caller must not hand off only the prose while discarding the traffic references it already holds. Unverified candidates cannot be passed along as evidence."
		case "get_finding_traffic", "bind_finding_traffic", "list_findings", "list_task_findings", "node_detail", "get_task_node_detail", "update_finding_report":
			note = findingIDGuidance
		}
		if note != "" {
			out[i] = DecorateTool(tool, tool.Description()+note, tool.InputSchema())
		}
	}
	guidance := ""
	if has["report_finding"] || has["add_task_hint"] || has["add_hint"] {
		guidance = "\n\n**Traffic evidence handoff (optional)**: automatic binding is by default done by the reporter agent after the vulnerability is stored and before the report is written. Whoever reports should keep the verification command, the key output, and the real traffic IDs already held, with their purpose, in evidence, and carry intent_id in the task, so the reporter agent can trace it back; there's no need to search packets just to bind. When Auto / Planner report on someone else's behalf, they must not discard the references the executor already holds. add_hint / add_task_hint can hand off via traffic_refs; explicit immediate binding remains supported through report_finding's traffic_refs / evidence_hint_id. TCP or packet-less findings are recorded normally — never guess an ID, and don't re-probe just to fill in a packet."
		if has["add_task_hint"] && !has["add_hint"] {
			guidance += "\nWhen a platform conversation has no task context, don't call report_finding directly; hand off via add_task_hint to an existing task that fits, let the task agent record it, and verify the result with list_task_findings."
		}
		if has["prove_goal"] || has["goal_met"] {
			guidance += "\nBefore judging a goal complete, finish reporting/handing off the evidence you already have from this run. Don't end the task or cancel a Worker just because a prose-only vulnerability was recorded while the evidence handoff is still unfinished; having no packets never means waiting or forcing a capture."
		}
	}
	if has["update_finding_report"] && has["bind_finding_traffic"] && has["get_finding_traffic"] {
		guidance += "\n\n**Automatic traffic association before the report (enabled)**: you are responsible for verifying and binding the traffic for the vulnerability that triggered this run, and only then writing the report. First get the explicit finding_id and finding_node_id from the report_finding response JSON or from get_task_node_detail / list_task_findings. Read the finding's detail, the execution record of the corresponding intent, and the existing evidence list, preferring the real IDs the reporter handed off. If this verification was HTTP and the traffic tools are available, use traffic_search to filter candidates, then use traffic_get to verify one by one that the request/response really supports the vulnerability; domain and time are only for filtering, they never prove ownership. Associate the confirmed evidence in reproduction order with bind_finding_traffic(finding_id, traffic_refs), choosing baseline / proof / verification / supporting and stating each purpose. Work only on this vulnerability; don't create a duplicate finding or re-probe the target. After a successful binding, call get_finding_traffic again to get the latest version, read the bodies you need, then pass the version you actually read as evidence_version to update_finding_report (its finding_id parameter still uses finding_node_id). Existing bindings need no re-adding. For TCP, nothing captured, an unavailable tool, or no exact match, skip automatic binding, write the report normally from the text/command evidence and explain why — never guess just to complete the traffic. On a binding failure, don't claim success; keep the existing evidence and state in the report why nothing was bound."
	}
	if guidance != "" || has["get_finding_traffic"] || has["update_finding_report"] {
		guidance += findingIDGuidance
	}
	return out, guidance
}

func stripTrafficParameters(schema map[string]any) {
	props, _ := schema["properties"].(map[string]any)
	delete(props, "traffic_refs")
	delete(props, "evidence_hint_id")
	if required, ok := schema["required"].([]any); ok {
		kept := required[:0]
		for _, key := range required {
			if key != "traffic_refs" && key != "evidence_hint_id" {
				kept = append(kept, key)
			}
		}
		schema["required"] = kept
	}
	if hints, ok := props["hints"].(map[string]any); ok {
		if items, ok := hints["items"].(map[string]any); ok {
			stripTrafficParameters(items)
		}
	}
}

// HintTrafficSchema is shared by the task-local and cross-task hint tools.
func HintTrafficSchema() map[string]any {
	return map[string]any{"type": "array", "description": "Optional: verified traffic references matching the specific vulnerability in this hint, order preserved; after the handoff, report_finding can pass evidence_hint_id to carry these references.", "items": obj(map[string]any{"traffic_id": str("the real traffic ID"), "role": str("baseline / proof / verification / supporting"), "note": str("which conclusion this traffic supports")}, "traffic_id")}
}

func (t *ToolSet) findingRefsFromHint(hintID int64, explicit []db.TrafficRef) ([]db.TrafficRef, error) {
	if hintID <= 0 {
		return db.NormalizeTrafficRefs(explicit)
	}
	n, err := t.ts.GetNode(hintID) // local store only: inherited hints cannot supply evidence
	if err != nil {
		return nil, err
	}
	if n == nil || n.Kind != db.KindHint {
		return nil, fmt.Errorf("evidence_hint_id=%d must be a hint node of this task (an inherited hint cannot be bound directly)", hintID)
	}
	var payload struct {
		Refs []db.TrafficRef `json:"traffic_refs"`
	}
	if err := json.Unmarshal(n.Payload, &payload); err != nil {
		return nil, err
	}
	return db.NormalizeTrafficRefs(append(append([]db.TrafficRef{}, explicit...), payload.Refs...))
}
