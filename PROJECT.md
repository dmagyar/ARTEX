# BRTEX — Project Guide

A detailed, developer-oriented explanation of how BRTEX works: its architecture,
data model, autonomous agent loop, safety controls, and how to build, run, and
extend it. For install/upgrade quick-starts see [README.md](README.md); for
release history see [CHANGELOG.md](CHANGELOG.md).

> BRTEX is an **LLM-driven autonomous penetration-testing system**. It is a
> single Go binary (with the Next.js UI embedded) backed by PostgreSQL. Given a
> target and a goal, it plans and executes reconnaissance and exploitation on its
> own, records everything it does, and surfaces findings — with human-in-the-loop
> steering and layered safety controls.

---

## 1. What BRTEX does

You create a **task** ("get admin on `https://acme.example`", "capture the flag on
box X"). BRTEX then runs an autonomous loop that:

1. **Decomposes** the request into concrete, verifiable goals and extracts the
   authorized scope.
2. **Plans** exploration directions (intents) from the current situation.
3. **Executes** those intents with worker agents that run real tools (shell,
   HTTP, MCP tools, skills) inside a recorded environment.
4. **Writes back** what it learns as a provenance-linked graph of facts, assets,
   and confirmed findings.
5. **Judges** whether goals are met, and **reports**.

A human can observe the live activity stream, steer direction, inject intents,
ask isolated side-questions, approve/deny risky commands, and re-test findings —
all from the web UI.

---

## 2. High-level architecture

```
Browser (Next.js UI, embedded via go:embed)
        │  HTTP + SSE (same origin, JWT)
┌───────▼─────────────────────────────────────────────┐
│ Server (net/http): REST /api/*, auth, SSE, Manager   │
│   Manager → owns Task + Engine + DB store lifecycles  │
└───────┬───────────────────────────────┬──────────────┘
        │                               │
   Engine (per task)                Support subsystems
   plannerLoop + N workers          ├─ Traffic MITM proxy (+ CA)
        │                           ├─ Guard / Intercept (approval)
   Agents (norma SDK)               ├─ Enrich (async DNS/HTTP)
   Goals · Planner · Worker         ├─ MCP clients · Skills · Memory
   MainAgent · Reporter · Retester  └─ Report · Notify · Self-update
        │
   PostgreSQL (dual graph + config + history)
```

The backend is a **monolith**: one process serves the API, the SSE activity
stream, the task engine, and the traffic proxy. Agent capability (the agent loop,
tool dispatch, permission hooks, context/compaction, transcript) comes from the
external **`norma` SDK** — a separate, third-party Go module (see
[§17](#the-norma-dependency)).

---

## 3. The dual-graph data model (the core idea)

Everything BRTEX knows lives in two graphs in PostgreSQL. Understanding them is
the key to understanding the whole system.

### Asset graph (global, shared across tasks)
Nodes are the things under test, deduplicated and grouped by **company**:
`root_domain`, `subdomain`, `ip`, `service`, `app`, `endpoint`. Parent/child
relationships and dedup keys are computed automatically (e.g. `api.acme.com` is a
child of `acme.com`). Company **scope** (`company_scope`, `task_scope`) defines the
authorization boundary and the denominator for coverage. Because it is global,
the same asset discovered by two tasks is one node.

Tables: `assets`, `companies`, `company_scope`, `task_scope`, `task_asset_links`,
`asset_intercept_rules`.

### Exploration graph (per task)
Nodes capture reasoning and results: `goal`, `intent`, `fact`, `finding`, `hint`.
Edges form a **provenance chain**: `spawns`, `derived_from`, `yields`, `proves`.
This lets BRTEX answer "which fact spawned which intent, which intent produced
which finding" and lets the planner avoid re-doing covered directions.

Tables: `explorations`, `exploration_nodes`, `exploration_edges`,
`exploration_anchors`, `findings`, `finding_traffic_bindings`.

### Anchors
`exploration_anchors` link exploration nodes to specific assets, enabling forward
("what assets is this intent testing") and reverse ("what intents/facts touch
this asset") queries. This powers the **asset coverage map** and completeness
metrics in the UI.

The schema (`db/schema.sql`) is applied **idempotently on every start** — adding
columns and indexes `IF NOT EXISTS` — so upgrades migrate automatically and data
is never dropped.

---

## 4. The agents

BRTEX ships a fixed set of built-in agents (seeded into the `agents` table on
start, keyed by a stable English `key`; their prompts live in `agent_prompts` and
are user-editable in **Agent Management**). Each agent's prompt template is in
`agent/*.go`.

| Agent | Key | Role |
|---|---|---|
| **Goals** | `goals` | Decomposes the task into independent, verifiable goals; extracts operating constraints and the test scope. Runs once at task start. |
| **Planner** | `planner` | The "brain". Woken whenever the graph changes. Reads the situation, judges whether goals are met (`prove_goal`), and — only when there is a genuinely uncovered direction — emits new intents (`add_intent`). One planner loop per task. |
| **Worker** | `worker` | The "hands". Claims one intent and executes it with real tools, writing facts/assets/findings back, then stops. N workers run concurrently per task. |
| **MainAgent** | `mainagent` | Human interface. Observes progress and turns a human's chat into hints or high-priority intents; does not explore on its own. |
| **Reporter** | `reporter` | Auto-triggered when a finding is recorded: gathers evidence, binds supporting traffic, and writes the Markdown finding report. |
| **Retester** | `retester` | Launched manually to re-verify a finding in an isolated session; flips status to "Fixed" when confirmed. |

Agents, their prompts, bound tools, LLM profile, run budget, and triggers are all
configurable per agent.

---

## 5. The execution engine

`server`/`agent` implement a per-task event-driven loop (`Engine`):

- **plannerLoop**: wakes on graph changes (new fact/finding, human hint/goal,
  worker completion) and on a periodic heartbeat. It is woken, not polled.
- **Worker pool**: N goroutines (default **3**, configurable in System Settings)
  that claim `open` intents from the frontier and execute them.

### Intent lifecycle
An intent moves through states that the planner reads to decide what to do next:

- `open` → queued in the frontier, waiting to be claimed.
- `running` → a worker is executing it.
- `done` → finished normally.
- `exhausted` → hit the per-run step/time budget; partial results written back,
  planner may continue it.
- `blocked` → model/transport failure after retries; barely explored.
- `stopped` → cancelled on purpose (planner `kill_work`, goal met, task done).
- `paused` → user paused; re-runs from scratch on resume.

### Timeouts, pause, drain
Each task has an optional wall-clock deadline. On timeout the engine asks running
workers to **wind down gracefully** (a drain grace period), then hard-cancels;
intents are marked `exhausted` and any facts/assets already written are kept.
Pausing a task returns running intents to the frontier. Deleting a task installs
a **delete barrier** that cancels its planner/workers/main-agent and refuses new
operations. These cancellation reasons are named (`agent/cancelcause.go`) so the
UI can explain exactly why a run stopped.

### Scheduling & concurrency
A global concurrency limit queues tasks (FIFO) when the limit is reached or when
no runnable LLM profile is available; queued tasks auto-start when a slot or a
profile frees up. The orchestrator agent (`spawn_task`, `pause_task`, …) can run
tasks as sub-tasks with inheritance.

---

## 6. Tools exposed to the LLM

Agents act only through tools (dispatched via the norma `tool`/`permission`
layer). Major built-ins:

- **Graph**: `graph_overview`, `node_detail`, `list_findings`, `list_facts`,
  `list_assets`, `asset_neighbors`.
- **Write-back**: `insert_assets`, `record_fact`, `report_finding`,
  `add_task_scope`, `add_company_scope`.
- **Planning / steering**: `set_goals`, `prove_goal`, `add_intent`, `add_hint`,
  `kill_work`, `steer_work`, `set_constraints`.
- **Evidence**: `bind_finding_traffic`, `get_finding_traffic`,
  `update_finding_report`.
- **Traffic**: `traffic_search`, `traffic_get` (query what the proxy captured
  instead of re-issuing requests).
- **Execution**: `Bash` for one-shot commands and `shell_open`/`shell_close` for
  interactive sessions (REPLs, `msfconsole`, reverse shells). All command and
  HTTP traffic is routed through the recording proxy.
- **Orchestration**: `spawn_task`, `list_tasks`, `pause_task`, plus the
  per-task read tools (`get_task_graph`, `list_task_findings`, …).
- **MCP tools** and **skills** (see below) are surfaced as additional tools.

---

## 7. Safety controls

BRTEX is dual-use software; several layers gate what agents can actually do.

### Scope / whitelist
`add_task_scope` records the authorized boundary. Targets outside allowed scope
are recorded as out-of-scope facts and skipped. Asset intercept rules
(`asset_intercept_rules`) can hard-block testing of assets not on the whitelist.

### Operating constraints
The Goals agent extracts explicit allow/deny constraints ("passive recon only",
"no brute forcing") and `set_constraints` persists them. They are injected into
planner/worker prompts every round to bound behavior.

### Command interception (Guard / Intercept)
Before a tool runs, `guard`/`intercept` evaluate it:

1. **Rule match** (`intercept_rules`): built-in and user rules match on tool name
   or tool input (string or regex) with action `allow` / `deny` / `ask`. Built-in
   rules block destructive commands (`rm -rf /`, `mkfs`, `dd` to devices, fork
   bombs, shutdown, `DROP DATABASE`, `FLUSHALL`, HTTP `DELETE`, bulk clear/delete
   endpoints, suspected data-exfiltration pipelines, …).
2. **Model fallback judge** (optional): if no rule decides, a judge model can be
   asked to classify the call; its token usage is metered separately. Decisions
   are tagged with a source sentinel (`[模型]` = model-decided — kept verbatim
   because it is matched in SQL/Go and in existing rows).
3. **Human approval** (`ask`): the call is held as an `intercept_pending` record;
   the UI shows an approval card. On approve it runs; on deny or timeout it is
   handled per the configured fail/timeout policy.

### Authentication
Single admin account. First visit goes to `/setup` to set the password (stored as
a bcrypt hash, write-once at the DB constraint — an unauthenticated caller cannot
overwrite it even if a datastore read fails). Sessions are JWT; the signing key
lives in `data/jwt.key`, outside the browsable workspace.

---

## 8. Traffic recording, evidence, findings

A built-in **MITM proxy** (default `127.0.0.1:8788`, `traffic/`) sits in front of
agent HTTP traffic, generates a CA, and records full request/response exchanges.
Large bodies are stored as content-addressed blobs; an SQLite index supports
`traffic_search` (metadata + full-text) and `traffic_get` (raw exchange, paged).

When a worker reports a finding, the Reporter agent binds the real captured
exchanges as **evidence** (`finding_traffic_bindings`, with baseline / proof /
verification / supporting roles) and writes a Markdown report. Evidence snapshots
are hash-verified so a report can detect when its evidence changed.

---

## 9. Notifications

Findings can be pushed to **DingTalk, Feishu, WeCom, generic Webhook, Telegram,
and email** (`notify/`). Each channel has independent enable/rate-limit/filter
rules and a realtime vs. digest mode. The subsystem includes credential masking,
SSRF guards on delivery (loopback/link-local refused unless explicitly allowed,
cross-host redirects refused), markdown escaping of untrusted content, and a
delivery history with manual resend.

---

## 10. Human-in-the-loop

- **Conversations / chat**: talk to the MainAgent about a task; `@`-mention
  findings/assets/etc. to pull server-side records into context. Mention tokens
  use English kind labels (`@[Vulnerability#12 …]`) and still resolve legacy
  Chinese labels for old history.
- **Side-questions**: ask an isolated question about a running task. It answers
  from a bounded copy of the context, **cannot run tools**, and never writes to
  the main transcript (`sidequestion/`). Long contexts are compacted within a
  token budget with bounded recovery.
- **Manual re-test**: re-verify a finding from its detail page via the Retester
  agent.

---

## 11. LLM configuration & pooling

`llm_profiles` hold provider/model/format/key configs (Anthropic, OpenAI, and
OpenAI-compatible gateways; streaming or non-streaming; thinking on/off;
`max_tokens` vs `max_completion_tokens`). `llmpool` provides **failover polling**:
profiles form a chain with priority, a circuit breaker trips failing profiles and
cools them down, and quota-exhaustion errors (matched on provider text such as
`余额不足`) advance to the next profile. Token usage is metered per task, per
agent, and for the model-fallback judge. A proxy can be set globally for outbound
LLM and update traffic.

---

## 12. HTTP API, SSE, frontend

- REST under `/api/*` (tasks, exploration, agents, llm, intercept, skills,
  conversations, notify, workspace, traffic, tools, companies, sync, mcp,
  settings, auth, update, …). `GET /api/health` reports the build version.
- The live activity stream is **SSE on the same origin** (no separate base URL
  needed behind a reverse proxy; disable proxy buffering for SSE).
- The frontend is a Next.js static export embedded with `go:embed`
  (`server/webui/dist`, built with `-tags embedui`). Without that tag the binary
  serves no UI (dev uses `next dev` proxied to the backend).

---

## 13. Build, deploy, update

### Build
- Single binary: build the frontend static export, copy to `server/webui/dist`,
  then `CGO_ENABLED=0 go build -tags embedui -o brtex ./cmd/brtex`.
- `build.sh --release` produces stripped, cross-platform release zips.
- Go toolchain **1.26+**; Node **20+** for the frontend.

### Deploy
- **Docker Compose** (`docker-compose.yml`): pulls `dmagyar/brtex` + Postgres;
  `./skills` and `./data` are mounted for persistence; served on **:8787**.
- **Binary**: run via `start.sh` / `start.bat` (a supervising daemon — do **not**
  run `./brtex` directly; the start script interprets the exit code).

### Self-update protocol
The one-click update (`selfupdate/`, UI System Settings) downloads the current
platform's release from the **`dmagyar/BRTEX`** GitHub releases, verifies it
against `SHA256SUMS`, smoke-tests it, and stages it as `brtex.new`. The process
then exits with a dedicated **restart exit code (75)**; `start.sh` relaunches and
the bootstrap swaps the new binary in. If the new build fails to start three
times it rolls back to `brtex.old` (keeping `brtex.failed` for debugging). The
updater only talks to a fixed allow-list of GitHub hosts over verified TLS — the
release source is hard-coded (not configurable) because a settable update source
would be a remote-code-execution channel.

---

## 14. Repository layout

| Path | Contents |
|---|---|
| `cmd/brtex/` | `main` entrypoint; flags, banner, self-update bootstrap, server start |
| `agent/` | Agent prompts and the agent-facing tool implementations; cancel/terminal reasons; compaction |
| `server/` | HTTP routing, auth, SSE, Manager, Engine, per-feature API handlers |
| `db/` | PostgreSQL store, `schema.sql`, dual-graph and all table access |
| `traffic/` | MITM recording proxy, blob store, traffic search/get |
| `intercept/`, `guard/` | Command interception rules, model-judge, approval gate |
| `notify/` | IM / email / webhook notification channels |
| `llmpool/`, `llmrec/` | LLM failover pool; LLM request recording |
| `sidequestion/` | Isolated side-question Q&A and context compaction |
| `enrich/` | Async DNS/HTTP asset enrichment |
| `evidence/`, `report/` | Evidence snapshots; findings/report generation |
| `mcphttp/` | MCP (Model Context Protocol) HTTP/SSE client |
| `selfupdate/` | Download/verify/stage/rollback self-update |
| `config/` | Config file + env resolution, base/skill dirs |
| `skills/` | Bundled skills (`SKILL.md` + scripts), e.g. api-recon, scopesentry, playwright-cli |
| `web/` | Next.js frontend (embedded into the binary at build) |
| `docs/` | Design notes |

---

## 15. Configuration reference

**Database** — `config.json` `{ "database": { host, port, user, password, dbname,
sslmode } }`, or `BRTEX_PG_DSN=postgres://…`.

**LLM** — `ANTHROPIC_API_KEY` / `OPENAI_API_KEY`, or configure in the UI.
Optional: `BRTEX_LLM_PROVIDER`, `BRTEX_LLM_MODEL`, `BRTEX_LLM_BASE_URL`,
`BRTEX_LLM_PROXY`.

**Runtime flags** (passed through `start.sh`): `-addr :8787` (HTTP),
`-proxy 127.0.0.1:8788` (traffic proxy, empty to disable), `-data <dir>`.

**Notifications** — `BRTEX_NOTIFY_ALLOW_LOCAL=1` permits delivery to
loopback/link-local (e.g. a local SMTP relay).

Workers-per-task and other operational settings are editable in System Settings.

---

## 16. Development & testing

```bash
./dev.sh    # backend :8787 + traffic proxy :8788 + next dev :5173
go test ./...                 # needs PostgreSQL (BRTEX_PG_DSN); DB tests skip without it
cd web && NEXT_PUBLIC_MOCK=1 npm run dev   # UI-only preview, no backend
```

Most backend tests require a reachable PostgreSQL (they skip when none is
configured). A small number of server tests spin up the engine against a
`t.TempDir` data directory and can race the background workers during cleanup
(`TempDir RemoveAll … directory not empty`) — this is a pre-existing test-harness
timing issue, not a product fault; the test assertions themselves pass.

---

## 17. Fork notes

This repository is the **`dmagyar/BRTEX`** English build:

- The UI and backend strings are translated to English. A runtime language toggle
  (`web/src/lib/i18n/`) can overlay the original Chinese using a bundled
  dictionary.
- A handful of Chinese strings are kept **on purpose** because they are matched as
  data, not shown as prose: the `[模型]` intercept-source sentinel, ICP-filing
  (`备案`) scope matchers, provider quota-error phrases, and the legacy
  chat-mention prefixes.
- Identity is `dmagyar` throughout: the Go module path (`github.com/dmagyar/brtex`),
  the Docker image (`dmagyar/brtex`), the self-update source (`dmagyar/BRTEX`),
  and all repository URLs.

### The `norma` dependency
BRTEX's agent capabilities come from the external **`norma`** Go SDK
(`agentcore`, `tool`, `permission`, `harness`, `memory`, `transcript`,
`compaction`, `llm`). It is a separate, live third-party module and the one
import path the build requires that is outside this repository's control; it is
not part of this project's source. To build fully under your own namespace you
would fork that SDK and repoint its import path — otherwise it resolves and
builds as-is from its upstream module.

---

## License

AGPL-3.0 (see [LICENSE](LICENSE)). The author's additional usage terms and
disclaimer in the README apply: this is security software for authorized,
isolated, educational use only.
