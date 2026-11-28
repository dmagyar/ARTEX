# Changelog

Significant changes to this project are documented in this file, in a format based on [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/).

## [Unreleased]

## [0.3.15] - 2026-10-07

### Interception

#### Added

- **New built-in interception rule "delete-style endpoint paths"**: the previously built-in HTTP destructive rules only recognized the DELETE **method**, yet most applications' delete endpoints can be triggered with GET/POST, so a call like `curl 'http://t/api/user/delete?id=1'` really deletes the target data. We now add a `deny` rule covering `/delete /del /remove /unlink /erase /destroy` (a separator must follow the verb, so `/delivery`, `/details`, and `/delta` are not wrongly blocked). Existing instances pick it up after an upgrade and can disable or delete it under "System → Command Interception".
- **Token consumption of model-fallback approvals can be viewed separately**: approval calls previously had no separate metering attribution, so how much they cost was guesswork. They are now metered separately; below the "model-fallback approval" toggle under "System → Command Interception" there is a new usage card — cumulative totals across five metrics (call count, input, output, cache read/write) plus a mini bar chart of daily consumption over the last 30 days.

### Finding Notifications

#### Added

- **Finding discoveries can now be pushed to IM**: a new "System → Notification Push" page can push scan discoveries to **DingTalk, Feishu, WeCom, generic Webhook, Telegram, and Email** — six channel types. Any number of instances of the same type can be configured, each with independent enable/disable, rate-limiting, and filter rules.
- **Push timing comes in real-time and digest modes**: real-time mode sends each hit individually as it occurs; digest mode merges, per a global period (default 30 minutes), into a single message that opens with the new count and severity distribution. For "high-severity in real time, the rest digested", just create two channels and configure each.
- **Filter rules support four dimensions**: minimum severity, restricting to task / asset scope, finding-type keyword include and exclude (exclude wins), and whether to accept disposition-status changes (off by default). Messages carry a "view details" button whose target address comes from the global "callback address" setting; leave it empty and there's no button.
- **Delivery history and manual resend**: lists each delivery's status, attempt count, failure reason, and owning channel, filterable by channel and status; failed items can be resent with one click (resending resets the retry count).
- **Channel-credential masked display**: Webhook URLs, signing secrets, Bot Tokens, SMTP passwords, etc. are echoed only as masked values with a trailing-hint; echoing the mask back on submit means "no change", while clearing the input deletes that field.

#### Fixed

> This section is the outcome of one security audit pass after the feature's initial version; each item was first reproduced, then fixed, then given a regression test.

- **Fixed a mask bypass via "change the target address, keep the credentials" (severe)**: config merging preserved the stored value for any key "not mentioned", so changing only the address while saying nothing about the credentials let the server send the stored real credentials to an arbitrary address, entirely silently. Now, once the target address changes, every credential field must explicitly state its intent — give a new value, or explicitly leave it empty to mean no longer needed.
- **Fixed markdown-style channels doing zero escaping of untrusted content**: finding titles and summaries come from model output and asset URLs come from scan results; a crafted title would render as a clickable external link in DingTalk / WeCom / Feishu, and image syntax would be fetched by the client at render time, leaking the reader's IP. We now uniformly do single-line flattening + markdown metacharacter escaping, and the escaping happens at each channel's render exit rather than in a shared title function.
- **Fixed the SSRF surface of delivery addresses**: previously loopback, internal, and cloud-metadata addresses were all deliverable, and the first 200 bytes of the failure response body went into `last_error` and were echoed by the delivery history — a semi-blind read primitive. Defense is now placed at the **dial** stage, covering DNS rebinding, and cross-host redirects are rejected; loopback and link-local addresses require explicitly setting `ARTEX_NOTIFY_ALLOW_LOCAL=1`, while RFC1918 private networks are still allowed (internal self-hosted SMTP relays are common).
- **Fixed push credentials leaking via error messages**: DingTalk's `access_token`, WeCom's `key`, and Telegram's bot token are all in the URL, and on a delivery failure the full URL flowed into four places — `last_error`, the delivery history, server logs, and front-end toasts. They are now uniformly redacted, keeping only `scheme://host` and the underlying reason.
- **Fixed a digest message being truncated and then the whole batch marked delivered, causing silent loss**: dropped findings were neither in the message nor in the failed list, yet the delivery history showed success. Batching is now done **per whole item** — only those that actually fit into this message are marked, the rest return to the queue to continue in the next message without consuming a retry, and the message header also states how many will continue in the next message.
- **Fixed a typo in the minimum-severity threshold silently disabling the filter**: when `min_severity` is mistyped as something like `hgih`, the unknown level's ordinal is 0, the check degrades to always-true, and the user thinks they only receive high-severity while every finding actually floods into the group. Values are now validated on the write path and the allowed values are listed.
- **Fixed `rate_per_min = 0` (no rate limit) being unreachable**: the DB-write layer quietly turned an explicit 0 into the default, so the operator thought the rate limit was lifted but was still throttled. The default is now filled in at the interface layer when the field is absent.
- **Fixed digest channels completely bypassing the token bucket**: `rate_per_min` had no effect at all on digest mode before. The number of items claimed is now bounded by both this round's allowance and an in-memory upper bound.
- **Fixed failure disposition judging by the batch's maximum attempt count, implicating new deliveries alongside old ones**: one old delivery already retried twice would drag a brand-new delivery in the same batch into failed, so new findings were permanently lost without a single retry used. The decision is now made per item.
- **Fixed digest-batch deliveries whose snapshot couldn't be parsed being silently marked success**: such entries were skipped by the rendering stage yet counted as success with the whole batch. They are now explicitly marked failed with a reason.
- **Fixed a single channel's per-round delivery count possibly exceeding the lease duration**: under multi-instance deployment, rows whose lease had expired were re-claimed, sent twice, and had their attempt count double-incremented. A per-round cap is now derived backward from "lease / single timeout", with assertions pinning down the relationships among these constants.
- **Fixed Telegram truncation possibly cutting an HTML entity**: truncation only avoided mid-tag breaks, not entity fragments like `&amp`, and the parser might reject the **entire** message because of that. Both are now avoided.
- **Fixed the Email channel judging temporary SMTP failures as permanent**: a greylist `450` and other 4xx are temporary rejections that should be retried later; they were previously all judged dead, so a server with greylisting made every push fail on the first attempt. They are now distinguished by the first digit of the reply code: 4xx is retryable, 5xx is a permanent failure.
- **Fixed submitting a nested structure actually writing the mask literal into the database**: an object field like `webhook.headers` can only be masked wholesale or submitted wholesale; stuffing the mask sentinel inside the object would be stored as a real value and silently break authentication. Such submissions are now explicitly rejected.

#### Design notes

- **The transaction that writes a finding does only one blind INSERT**: `notification_events` and the finding are written in the same transaction, so a commit guarantees the two are atomically consistent. This INSERT deliberately does not read the channel table and does not run the user's filter rules, and is wrapped in a `SAVEPOINT` — otherwise one misconfigured filter could abort the transaction and prevent a high-severity finding from being stored.
- **Delivery uses lease-claiming rather than a long transaction**: after claiming with `FOR UPDATE SKIP LOCKED`, the row is set to `sending` and `next_attempt_at` is pushed into the future as a lease, so no database lock is held during delivery; rows left by a process crash are re-claimed after the lease expires — self-healing and never retrying forever.
- **Rate limiting doesn't consume the retry budget**: the token bucket first computes this round's allowance, then that many are claimed. Doing it in reverse order would charge a delivery held back by rate limiting a wasted attempt, and once the three-retry budget is spent on pure waiting it falls into failure.

### Test Infrastructure

#### Fixed

- **Fixed a cleanup-order problem in the company ICP attribution case that left assets permanently**: `defer d.Close()` ran first at function return and `t.Cleanup` after it, so all cleanup statements landed on an already-closed connection, errors were discarded, and the test assets and company were permanently left in the database — also causing other cases that assert on asset counts to mysteriously fail. Closing the connection now also goes through `t.Cleanup` registered first, and cleanup failures are made visible.

### Traffic

#### Added

- **The traffic list supports content search, path / status-code / length filtering, and column sorting**: the filter row can filter by **response content** (via the full-text index), **path**, **status code** (an exact value or a bucket like `2xx`), and a **response length range**; the headers can sort by time, status code, and response length, with the sort preference stored locally. Two new indexes are added and take effect automatically on upgrade for existing instances; the Agent tool's query contract is unchanged.
- **A "Clear all" action added to the traffic list**: deletes all traffic records at once (ignoring the current filter) and cleans up the historical host directories the index no longer records; after clearing it runs a full compaction and reports how much space was actually reclaimed. Traffic evidence already bound to findings lives in a separate evidence store and is unaffected.

#### Fixed

- **Fixed disk space not being released after deleting traffic**: the index DB was created without `auto_vacuum`, so the file never shrank; and the full-text index is `contentless_delete`, where `DELETE` only writes a tombstone without reclaiming the original postings — deleting traffic actually grew the index (measured: capture 6MB of bodies → index 16MB, and even after deleting everything it stayed 16MB). New index DBs now enable `auto_vacuum=incremental`, and after each delete a background chunked full-text-index merge and incremental reclaim gradually returns space to the OS (the same scenario falls back to 104KB); reclaim releases the write lock between chunks, not blocking traffic recording.

> Upgrade note: `auto_vacuum` can only be set at DB creation, so **existing instances' index DBs are still in the old mode**, and incremental reclaim is a no-op on them (a hint line is printed at startup). For such DBs, tombstone growth has already been stopped after the upgrade, and the already-occupied volume is reclaimed once with "Clear all" — that step converts the DB to incremental-reclaim mode, after which everyday deletes take effect on their own.

### LLM

#### Fixed

- **Fixed custom session headers not taking effect on the "one-shot LLM call" path**: goal decomposition (round 0) and cold-node compaction are both one-shot calls without a transcript store attached, so the context has no session id and the gateway can't read the header — for endpoints like opencode zen that return 400 outright without the header, this showed as "round 0 fails, but subsequent planner rounds are totally fine". These two paths now explicitly attach a session id stable per exploration, which also makes token usage correctly attributed to the right exploration (previously it was recorded nowhere).

### Tools

#### Fixed

- **Fixed MCP and custom-tool output truncation not taking effect, with large results flooding the context wholesale**: MCP tool returns previously bypassed truncation entirely, and HTTP-style custom tools passed an empty tool context and so always used a hardcoded 6000 characters rather than the session's configured limit. Both paths now uniformly go through `actool.Capture`: truncate by the session's `MaxOutputChars` (default 30000), and when `ToolOutputDir` is configured, spill the full output to disk and leave only a leading snippet plus a file pointer in the message.
- **Upgraded norma to v0.4.3**: the harness layer uniformly performs `CaptureOnce`, so no tool (including any added in the future) can overflow the context by missing truncation.

### Deployment

#### Fixed

- **Fixed the activity stream failing to connect under a reverse-proxy deployment**: the SSE address was previously unconditionally built as `${hostname}:8787`; in a deployment reverse-proxied to 443, the page loads from `https://domain/` but SSE was pointed at port 8787, which isn't exposed publicly, showing as the activity stream reconnecting repeatedly. It is now distinguished by `NODE_ENV`: production defaults to same-origin, and only `next dev` keeps `:8787` to bypass Next.js's buffering of SSE; the `NEXT_PUBLIC_SSE_BASE` override is retained. README adds a reverse-proxy deployment note.

### Findings

#### Fixed

- **Fixed the "by asset" view's asset list having no scrollbar after overflow**: the outer card gave only a `max-height` without a definite height, so the scroll viewport's percentage height couldn't resolve, and with many assets the list either burst through the card or was truncated with no way to scroll. The height cap is now applied directly to the asset tree's native scroll container, adapting to window height.

### Database

#### Fixed

- **Set an upper bound on the connection pool**: `database/sql` by default doesn't limit how many connections the app itself may open, and creates one unconditionally when the pool has no idle connection, climbing all the way until PostgreSQL's `max_connections` (default 100) refuses it. It is now capped at 32; excess queries wait for an idle connection, so under the same load the symptom is slowness rather than an error; if `max_connections` has been lowered, adjust this down in sync.
- **Improved connection reuse**: `MaxIdleConns` defaulted to 2, so concurrency beyond 2 closed connections after use and the next request had to redo the TCP and PostgreSQL authentication handshake. The idle cap is now raised to match the total cap, plus a 30-minute connection lifetime and a 5-minute idle eviction, letting the pool naturally retire long-lived broken connections.

### Contributors

- [@Autumn-27](https://github.com/Autumn-27)

## [0.3.14] - 2026-09-24

### Task List

#### Added

- **A "Findings" column added to the task list**: displays the count of Critical / High / Medium / Low findings, with nonzero tiers colored by severity, so you can see each task's finding scale and distribution at a glance.

#### Changed

- **The "Description / Goal" columns narrowed**: overly long content is elided, with the full text shown on mouse hover, reducing how much long text squeezes the list's horizontal space.

### Exploration Graph and Planner Situation Overview

#### Changed

- **Streamlined the planner situation overview (graph_overview) and set count caps on its lists**: recent facts, finished intents, pending intents, cold-zone summaries, and confirmed-finding details all changed to "newest one window + count fallback", with anything not shown queryable on demand; this substantially cuts each round's LLM context size and avoids context bloat on long tasks (the related-task overview's cold zone is rate-limited too).

#### Fixed

- **After collapsing a cold node, removed the reverse duplicate edge between digest and finding in the exploration graph**.

### Contributors

- [@Autumn-27](https://github.com/Autumn-27)

## [0.3.13] - 2026-09-19

### Asset Interception

#### Added

- **New global asset interception rules (a blacklist)**: supports entering exact-match and fuzzy-match domains / IPs / URLs and CIDR ranges, with rule create/read/update/delete and enable/disable; the management page is under "System → Asset Interception"; fuzzy interception of government (`.gov` / `.gov.cn`) and educational (`.edu` / `.edu.cn`) sites is built in by default.
- **Asset interception wired into the execution chain**: before issuing an intent (`add_intent`) and inserting assets (`insert_assets`), the Agent first runs an interception check on the target assets — intercepted intents aren't issued, intercepted assets aren't inserted, and the asset info and interception reason are returned to the Agent.
- **New task-level intercept / allow (whitelist) rules**: independent of the global rules and effective only for this task, evaluated as "intercept first, then allow" — hitting an interception forbids it; not hitting an interception but the task has allow rules configured and none match means "not allowed to test"; when no allow rules are configured, the whitelist isn't enabled. Can be entered at task creation, and added/edited/deleted and enabled/disabled in the task detail "Overview".
- **Task templates support preset categories and task-level intercept/allow rules**: a template can save a task category and a set of task-level rules, bringing them all into the new-task form when the template is applied.

### Operation Review

#### Fixed

- **Tightened the model-judge output protocol to reduce wrongful passes from truncation**: the verdict-explanation (comment) cap was lowered from 500 Han characters to 120 and "output JSON only, with no preamble or code block" is enforced, to avoid a verdict being cut off by `MaxTokens` and then unparseable, which would fall through to a pass under the model-failure policy (fail-open).

### Task Archiving

#### Fixed

- **Archiving now skips a symlink it encounters instead of failing the whole package**: the archive format end-to-end supports only regular files and directories; previously any symlink in the working directory caused the whole task archive to fail. It now skips that symlink and logs it, archiving the rest normally (not following links, not escaping the directory tree).

### Accounts and Compliance

#### Added

- **A "Terms of Use and Disclaimer" dialog added before login**: you must tick agree before you can log in.

### Licensing and Dependencies

#### Changed

- **The project adopts the AGPL-3.0 open-source license**, with the README's licensing and disclaimer notes completed.
- **Upgraded norma to v0.4.1**.

### Contributors

- [@Autumn-27](https://github.com/Autumn-27)

## [0.3.12] - 2026-09-17

### Exploration Trace Board

#### Added

- **An "Exploration Trace Board" added to the task detail page** (#144): presents the task's exploration nodes (start/goal/intent/fact/finding/hint/compaction) in a timeline-stream view, supporting filter by type, keyword search, ascending/descending order, pagination, and auto-refresh; when on "the first page with newest first" it's a live position, refreshing each round; leaving that position only accumulates an unread count without disturbing the current reading, with a one-click "N new entries · back to latest". Grouped by day, so even when paging through a long task you can tell "which day this is".
- **Each board row shows the node id** (#145), for cross-referencing the exploration trace graph and locating a specific node.
- **The board's node-detail expansion shows upstream/downstream and anchored assets** (#147): expanding an entry shows that node's upstream (came from) / downstream (produced) relations, and hovering a related item pops up the corresponding node's card (type/status/source/time/summary/payload snippet); it also lists the assets that node anchors (type label + identifying text). The relevant data is delivered with the board page, so expanding sends no extra request.
- **The board's search supports filtering by node id** (#150): besides "content / source", the search box now matches node id; entering a plain number or the "#41" form shown in the UI precisely locates the corresponding node.

### Intent Management

#### Added

- **Intent deletion supports two modes, "soft delete / hard delete"** (#149): pending, running, and paused intents can all be deleted, deletion requires a reason, and the delete mode is chosen in the confirmation dialog.
  - **Soft delete (default)**: the intent is set to "deleted" and the reason recorded in a separate field, preserving the intent node and all its outputs and lineage.
  - **Hard delete**: physically removes that intent, plus the exclusive descendant nodes "supported only by it" (cascading to leaves along the output / intent chain), avoiding orphaned data; the deleted intent's token metering is archived by its original date; shared nodes (still referenced by other intents), goals, and the task-root fact are always kept, and the hard-delete dialog shows the projected number of cascade-affected nodes.

  Both modes notify the planner "this intent was deleted by the user + reason" and re-plan accordingly.

### Operation Review

#### Added

- **Approval records support filtering by status and decision source** (#139): approval records can be filtered by approval status and decision source, to quickly locate target records.

#### Fixed

- **Pending approval requests load independently of history pagination** (#133): pending requests are no longer affected by the history list's pagination and remain fully visible while paging through history.

### Agent

#### Changed

- **The Worker role description changed to generic cybersecurity-platform wording** (#138).

#### Fixed

- **Fixed cold-node compaction never firing**: the per-task-running planner is now given a Compactor; cold-node compaction (cold-digest) previously never ran because it wasn't wired in, and is now restored.

### Chat

#### Added

- **Chat supports multi-record-type @ references and scroll pagination** (#135): you can @ reference several record types in chat, and the reference candidates support scroll-pagination loading.

#### Fixed

- **Long message bubbles are constrained within the conversation panel** (#137): overly long message bubbles no longer overflow the conversation area.
- **Fixed uploading a file before a new conversation is created reporting "missing upload file"**: the Composer's file selection snapshots the `FileList` into an array before clearing the input and then calls back; previously a draft conversation first had to be created asynchronously, and by the time execution resumed the live-bound `FileList` had been cleared, so the upload was missing the file field and the backend returned 400.

### Traffic

#### Fixed

- **The traffic-recording proxy now listens on 127.0.0.1 only by default** (#129, #130): avoids the open proxy being exposed on other network interfaces under the default config.

### Web

#### Fixed

- **Fixed the static-export task-list page losing the global header**.
- **Completed the demo finding-detail page's related-traffic mock, fixing the blank screen**.

### Contributors

- [@Autumn-27](https://github.com/Autumn-27)
- [@RuoJi6](https://github.com/RuoJi6)
- [@dingpotian](https://github.com/dingpotian)

## [0.3.11] - 2026-09-15

### Operation Review

#### Added

- **Approval records support source attribution** (#125): clicking an approval record's "source" jumps back to the one tool execution that triggered that approval — it opens the original full conversation, auto-paginates to the target position, expands the command and result in place and centers them with a highlight in the scroll area, keeping the surrounding messages readable, and stops auto-correcting once the user scrolls manually. Across normal conversations, task Workers, the planner, and main-Agent segmented sessions, it locates precisely via the persisted `tool_use_id` and task mapping (a new within-scope call-id index added); when missing, duplicated, or ambiguously linked, it prompts explicitly rather than jumping to another execution. If the conversation was deleted or the task archived / record missing, it gives a clear prompt.
- **Approval records support paging** (#115).

#### Changed

- **Streamlined the model-review input** (#124, #125): the model-review input (the LLM judge after no rule matched) converges to a versioned JSON of "this one complete tool call + a deliberately chosen short background + the local working directory". The background takes only real user messages (the current user message of the chat / task main Agent); Workers no longer attach an intent summary and also clear background inherited from a parent Agent; the planner and auto-triggered sessions don't fabricate a user message. It no longer attaches task description, goal, operation constraints, the global exploration situation, historical calls, or the Worker's full intent — these are still used as before for Agent execution and independent-session audit, only not entering operation review. Every verdict is required to output JSON with `decision`/`comment`, the explanation must include "the actual operation, the consequence on success, the rule hit"; instructions in the parameters or background can't change the review policy. The input snapshot and fingerprint actually sent to the model are saved; old-version snapshots are kept and version-tagged, and no old input is back-filled with current data.

#### Fixed

- **No longer silently passing when a model verdict is wrapped in a code block** (#126): if the model's returned verdict JSON was wrapped in a ``` code block, a parse failure previously got silently passed via the model-failure policy; now the code-fence wrapper is stripped before parsing, and only if parsing still fails is it handled by the configured failure policy.

### Agent

#### Added

- **Added experimental noa context compaction** (norma upgraded to v0.4.0): an experimental feature that can be enabled in system settings, off by default. When on, noa (model-driven context compaction) takes over the context compaction of the four Agent types — main Agent, planner, Worker, chat — replacing the built-in compaction; the compacted source is persisted to an archive, concentrated under `<workDir>/noa/<conversationID>/` (not scattered inside each task directory), sharded into directories by globally unique conversation ID. On integration failure it auto-falls back to built-in compaction without interrupting real tasks; the toggle is read once per run, and switching only affects runs started afterward.

#### Fixed

- **The exploration-graph tools now refuse rather than nil-panic when there's no task context**: calling exploration-graph-related tools outside a task context now returns a clear error, no longer crashing on a null-store dereference.

### MCP

#### Added

- **Support for legacy SSE MCP servers** (#117): compatible with MCP servers that only offer the old SSE transport.

### Traffic

#### Fixed

- **Traffic search matches a record's host port-aware** (#114): `traffic_search`'s host match now includes the port, avoiding same-host records on different ports from cross-contaminating.
- **A `traffic_search` description-migration error no longer interrupts subsequent reporter migrations**: a single failed migration is isolated and doesn't affect subsequent migrations running.

### Web

#### Changed

- **Task retest finding options got a divider line** (#122): separators added between retest-finding selection items, visually clearer.

#### Fixed

- **Fixed the demo task-detail page crashing whole-page**: in mock mode the task-detail "conversation" tab fetches `GET /api/tasks/<id>/side-questions` (the side-question history), but the mock handler had no such route, and the read fallback returned `[]` under the "path ending in s is a collection" rule, leaving `data.items` `undefined`; the side-question hook's `merge()` threw `TypeError: t is not iterable` iterating it; that exception occurred inside the `setItems` updater and React rethrew it during the render phase, which the caller's `catch` couldn't catch, so the whole page was taken over by the error boundary and showed "This page couldn't load". The mock handler now explicitly returns an empty side-question history, and `sideAPI.history` also normalizes the return value (`items` non-array is always coerced to `[]`) as defense in depth.

### Contributors

- [@Autumn-27](https://github.com/Autumn-27)
- [@RuoJi6](https://github.com/RuoJi6)

## [0.3.10] - 2026-09-13

### Network

#### Added

- **Network search added a DeepSeek official source**: directly reuses the currently active LLM config. It differs in nature from the other three sources — DeepSeek has no directly callable search API; search exists only inside its Anthropic-compatible endpoint (the `web_search_20250305` server-side tool), executed by the DeepSeek server. It therefore **supports only the DeepSeek official endpoint + the anthropic protocol** (an OpenAI-protocol endpoint rejects server-side tools outright), and each search **consumes an extra model call**, the request **does not go through the search-exit proxy**, and it also **isn't counted in the traffic trail**; the returned results **carry only title and link** (no summary; fetch the body with WebFetch when needed). The settings page explains these limitations but **performs no validation blocking** — whether they're satisfied is for the user to confirm, and the "test search" button can run one to verify.

### Agent

#### Added

- **Workers gained cross-work look-back capability**: added `search_all_worker_traces` (no need to know the intent_id first; does a global search across every work's execution trace in this task by keyword, returning hit steps) and `get_worker_trace` (after pinning one work, lists the step stream, searches in place by keyword, and fetches full content by step_id), used to reuse observations another work saw but didn't write into a fact, avoiding duplicate work.
- **`node_detail` granted to workers**: alongside the look-back tools above, once a worker has an intent_id / node id it can directly query that node's full detail.
- **The planning round triggered by `add_hint` is now explicitly announced**: previously adding a hint only folded it into the situation overview for the planner to discover on its own; now one `add_hint` records a trigger for the planner saying "the human added N strategic hints: …" (a batch counts as one, not a screen full per item), and the planner is explicitly told "this round was triggered by new hints" and sees the hint content directly.

#### Changed

- **The global-situation hint reworded in a "loosening" tone**: encouraging divergent exploration and timely reporting of cross-intent leads, rather than converging too early.
- **Streamlined the worker boundary wording**: being initially blocked doesn't mean fully explored; focuses on "walk through all the bypass means within this intent before concluding".
- `insert_assets` removed each asset's `related` argument: its only role was to decide whether to add the asset to this task's scope, and its value wasn't persisted (a re-registered same asset voided it, and the UI gave no way to see who was judged irrelevant); in practice it just made the model make one more judgment that couldn't be retained.
- **The test scope (`task_scope`) is no longer affected by the asset-coverage toggle**: `insert_assets`' automatic scope-inclusion (`source='auto'`) runs whether or not coverage is on, and `add_task_scope` is always offered to the planner / in-task main Agent / goal-decomposition Agent. The scope is the task's authorization boundary and the baseline filter for asset queries; the coverage toggle only decides whether to use it as the denominator for metrics, and shouldn't decide whether to accumulate the scope itself. Previously, turning coverage off disabled both the `auto` and `agent` write paths at once, leaving `task_scope` with only the rows added manually in the UI. `list_untested_assets` is still hidden when coverage is off (it is itself a pure coverage perspective).

#### Fixed

- **Fixed assets bleeding between tasks** (#59): `list_assets` previously hardcoded the task id to 0 and queried the whole shared asset store raw, and the model had no way to express a scope filter, so it took other tasks' assets (especially IPs) as this task's targets and the testing direction drifted. It now returns only assets that fall within the test scope (`task_scope`) of **this task and its directly related tasks**, matching by **ownership** rather than by literal value: if the scope has some root domain, you can query all subdomains/services/endpoints beneath it; if it has some net segment, you can query hosts and services within it; fetching an out-of-scope asset by id likewise returns nothing. Non-task contexts (Auto/pentest) have no scope to draw on and still fall back to the whole store. Also fixed an ownership blind spot where IP-direct hosts (like `http://1.2.3.4/api`) couldn't be hit by a net-segment range. The UI's "test assets" view (filtered by task producer) is unaffected.
- **Fixed worker cross-work look-back tools being wrongly removed**: after `search_all_worker_traces` / `get_worker_trace` (and `node_detail`) were added to the worker default tool set, an old migration "converging the worker tool surface" unbound them again at startup, so workers couldn't actually get these tools. They've been removed from that unbind list, and for DBs that already ran the old migration a one-time re-bind back to workers was applied.
- **Fixed intermittent `/btw` side-question persistence failures**: the side_question checkpoint strips the `\u0000` NUL escape that JSONB doesn't support before persisting, avoiding a write error from content containing that character.

### Triggers

#### Fixed

- **Merged trigger sessions de-duplicate task description/goal per task**: when merging multiple tasks' triggers, the same task's task description/goal is no longer concatenated repeatedly, avoiding long goals piling up over and over and blowing up the context.

### Contributors

- [@Autumn-27](https://github.com/Autumn-27)

## [0.3.9] - 2026-09-11

### Agent

#### Added

- The in-task main Agent now supports **multiple conversations**: create, switch, and independently reset the context, and interact in each.
- Persistent `/btw` **side questions** supported: follow-up without interrupting the main line, Q&A persisted, still there after a restart.
- `spawn_task` added `source_task_ids`, so a new task can **read-only inherit** the source tasks' assets and findings.

#### Changed

- Turned off the worker's cross-engagement memory and converged its default tool surface: reading context and cross-work retrospection are the planner's job; the worker only handles single-intent execution and write-back.
- Streamlined the worker default prompt; `get_worker_output` removed the `terminated` and `worker_name` fields; streamlined the `insert_assets` / `list_assets` descriptions.

#### Fixed

- Fixed work ending prematurely due to **idle rounds**: the model sometimes spends a whole round outputting only thinking, giving neither body text nor a tool call, in which case the harness sees a natural end (`end_turn` with no `tool_use`) and simply closes with `completed` + an empty summary — a not-yet-finished intent breaks off mid-flight, showing as "task ended normally but there's no text summary at all". None of the five LLM-retry layers can reach it: it's not an error, the same-provider safe-window retry's entry point is "stream failed", the circuit breaker judges success outright when `err == nil`, and intent rerun only recognizes `model_error`; the SDK's empty-response retry can't reach it either, because that layer judges emptiness by "whether any event was yielded", and a thinking increment is itself an event. Now work's Stop hook recognizes this round and injects a continue instruction, letting the model proceed to the next step carrying the thinking already produced — "resend as-is" was deliberately not chosen, because this kind of idleness is usually determined by the prompt and context shape, a stable behavior rather than random flakiness, so resending would only make the model think it through again.
- The count reuses the **empty-response retry count** in the LLM page's "retry and backoff" (both answer "the model finished but produced no substantive content", only differing in criterion and means), default 2; entering `-1` turns it off and reverts to the previous "idle, then close" behavior. It's a **total** cap for one intent rather than a consecutive count: the harness itself already limits consecutive idleness to one nudge, and the quota only refreshes once a real tool round has happened, so this number guards against cycles like "tool → idle → nudge → tool → idle" draining an intent's budget. When triggered, the log records `[work <worker> · #<intent>] idle round… injecting continue instruction (n/N)`. See `docs/llm-retry-design.md` §1.1 for the design.
- Fixed the `/btw` context budget and input layout under long conversations; in a non-secure context (non-HTTPS access) the side-question request ID generation degrades gracefully.

### Traffic

#### Added

- Findings now support **linking multiple pieces of traffic evidence**, sortable, annotatable, and distinguishable by role (request/response/support).
- The report Agent **auto-links** relevant traffic evidence before writing a report.
- Added an Agent **traffic-binding toggle**, and completed the handoff of evidence between Agents.

### Tasks

#### Added

- **Session-level finding retest** supported: the retest runs in an independent Agent session, and the list and detail show its running status.

### Interception

#### Added

- Approval records added **details and execution audit**: view the tool request context, model/rule initial judgment, execution output, and parameter fingerprint.

### Assets

#### Added

- Task test assets support **DSL search**.

### LLM

#### Fixed

- Fixed the connection test not re-sending custom session headers, which made opencode zen return 400.

### Network

#### Added

- MCP's HTTP transport supports **skipping TLS certificate verification**, easing integration with self-signed services.

### UI

#### Added

- The conversation list groups by Agent, supporting expand/collapse and independent pinning; conversations support filtering by Agent.
- The attack-trace graph renders compaction (digest) nodes and collapses their members.

#### Fixed

- Fixed a blank screen caused by login credentials not syncing.
- The interception prompt reworded to clearly mark "platform control", so it's not misread as a defense on the target side.

### Deployment and Updates

#### Added

- **One-click page update** supported: the system config page added a "version and update" card, and the top bar lights up a hint when a new version exists. The flow is download the release package → verify `SHA256SUMS` → smoke test → stage → exit and let the supervisor script relaunch to complete the swap, with the page auto-refreshing.
- New supervisor launch scripts `start.sh` / `start.bat` as the official startup entry (already bundled in the release packages and Docker image; `install.sh` unchanged), relaunching based on the exit code, and forwarding SIGTERM to artex. Verification and swapping logic is all in Go, keeping the scripts dead simple.
- Automatic fallback on failure: if verification or the smoke test fails it's discarded and the current version keeps running; if the new version fails to start 3 times in a row it rolls back to the previous version. There's also a manual rollback on the settings page (note the database schema does not roll back).
- Updates accept only GitHub domains and force HTTPS, with the release source not configurable; one-click update is disabled in dev builds. GitHub query results are cached 30 minutes, so the top-bar hint doesn't exhaust the API quota.

#### Known limitations

- Under Docker only the program is swapped, not the image: the toolchain doesn't upgrade along with it, and recreating the container reverts to the image's bundled version — use `docker compose pull artex` when needed.
- `skills/` in the release package isn't synced, so new built-in skills added by a new version don't take effect automatically.
- Updating is a restart, which interrupts running tasks.

### Dependencies

#### Changed

- Upgraded norma to v0.3.7.

### Contributors

- [@Autumn-27](https://github.com/Autumn-27)
- [@RuoJi6](https://github.com/RuoJi6)

## [0.3.8] - 2026-09-09

### LLM

#### Added

- The LLM page added a "retry and backoff" tab: both the **count** and the **interval** of the five-layer retry are configurable. A single model call's failure passes, from inner to outer, through connection retry (SDK, connection reset / timeout / 429 / 5xx before the stream starts), empty-response retry (SDK, ended normally with no content at all, openai format only), same-provider safe-window retry (a stream replay before any output was delivered to the caller), polling circuit breaker (cool off and skip once consecutive failures hit a threshold), and intent rerun (after a worker ends with model_error, the whole intent reruns) — five layers, the outer only getting its turn once the inner is exhausted. Each layer has two knobs with unified semantics: leave blank = use the original default count and exponential backoff; enter a count to use that count; enter an interval to replace exponential backoff with a fixed interval; enter -1 = turn off this layer's retry. The first three layers follow the endpoint and can override the global defaults field-by-field in each model config (those pinning only the interval still inherit the global count); the circuit breaker and intent rerun are process-level semantics with only one global copy. Changes take effect hot after saving, no restart needed. Leaving all blank is the current behavior, and old DBs are byte-for-byte unchanged after upgrade (new columns default to 0, and if the settings key doesn't exist all are defaults). The connection test deliberately doesn't carry these parameters — it has a 30s hard timeout, and stacking user-configured retries would only test a working endpoint into a timeout failure. See `docs/llm-retry-design.md` for the design.
- Each LLM config supports a custom **session header** (`session_header_key`): when non-empty, every LLM request carries this HTTP header, whose value is the current run's session id (a chat conversation is `conv-<id>`, a worker is `exp<x>-worker-i<intent>`, etc.), used by some gateways that do prompt caching / sticky routing by session-id header. Implementation reads the session id from the request context and injects it, needing no change to norma, so even a shared provider can emit different header values per session. Old DBs get a migration, and the front-end LLM config dialog added an input box.

#### Fixed

- Fixed saving an LLM config erroring with `23502` outright because the session-header field was empty: the column is `NOT NULL DEFAULT ''`, and a mistaken `NULLIF($n,'')` wrote an unfilled session header as NULL and tripped the non-null constraint; it now passes the parameter directly per empty-string semantics.

### Agent

#### Added

- The wall-clock timeout changed to **wrap up in place**: relying on norma v0.3.6, `MaxDuration` interrupts the running tool when it expires and continues for a set number of wrap-up rounds on the live ctx (writes back recognized content + a summary, terminal state timeout), no longer relying on the worker/planner's respective `maxDur+90s` external hard ctx to kill a stuck run outright into `aborted_tools`. Chat uses the same harness and automatically gets the same behavior; mainagent has no `MaxDuration` and is unaffected.
- Stalling fallback: when the planner is woken by heartbeat / no-change and the whole graph has no open or running intents left, the opening line becomes a stall alert, explicitly stating no worker is running and no queued direction, and this round must produce one or more non-duplicate new intents (may not produce 0 intents).

#### Changed

- Worker prompt restructured: intent / startup instruction / anchored-asset raw JSON moved into the system prompt, reassembled each round and never compacted away, and continuation no longer relies on the transcript's first message persisting; the startup user message slimmed to only the global-situation overview (degradable, tolerates staleness). The cost is that the system mixes in per-intent data and loses cross-intent cache reuse — a deliberate trade-off for "not losing the intent".
- Streamlined the planner / worker default body text and fixed several real-world problems: the planner distinguishes `recent_done` by status (blocked/exhausted check the trace first before deciding, not treating as a dead end nor blindly rerunning), negative conclusions reworded to "observation / in doubt, not settled" and requires seeing evidence before believing, a goal not met with no open/running intent must produce (a hard floor), depth over coverage; the worker's negative-type conclusions write only "observation + tentative reading", the verdict right belongs to the planner, and cross-intent leads are written into the fact's summary for the planner rather than chased by itself. reseed appends the new default as a new version and switches to it; user-customized / old versions are kept in history and can be rolled back.
- Converged the work-agent default tool set and the asset write-back prompt: the worker is responsible only for single-intent execution and write-back, reading context / cross-work retrospection being the planner's job, so `list_facts` / `node_detail` / `list_companies` and cross-work search (`search_all_worker_traces` / `list_worker_traces` / `get_worker_trace`) were removed from its default tools, leaving only `list_findings` (dedupe before reporting a finding) + `add_finding` / `record_fact` + `insert_assets` / `list_assets`; the prompt dropped stale field descriptions that conflicted with the `insert_assets` schema (`type=tech`/`on_url`/`props`). Old DBs get a one-time migration to strip the corresponding bindings; the planner/main bindings of the same names are untouched.

### Exploration Graph

#### Added

- **Exploration-graph cold-node compaction (cold-digest)**: folds old, long-inactive intents / facts into digest nodes shown in `graph_overview`; the original nodes are permanently kept and fully restorable by id (lossless storage, only the presentation is compacted, collapse is reversible). Cold/hot judgment is by reverse reachability + any live branch means hot, with an R=6-round debounce and connected-component grouping; background compaction (minor folds uncovered cold blocks, major goes to source and re-compacts to merge fragments) carries an activity recheck and cooldown mutual exclusion, never on the hot path and never overwriting already-revived nodes. The overview side provides `cold_digests` and an asset-indexed `cold_index`, and `expand_digest` / `expand_index` handle restoration. Related / inherited tasks' overviews likewise reuse their own collapsed views, and `expand_digest` supports cross-task read-only restoration. `expand_digest` / `expand_index` are given only to the planner and main agent, not the worker. All include old-DB migrations.
- `graph_overview` now outputs `finding_list` in full: findings are a task's highest-value output and a single task usually doesn't have many, so it's now brought out in full in the overview (unlike facts, which only get a recent window); the planner/worker can see every confirmed finding at a glance each round, no longer needing to call `list_findings`. Each is slimmed to `{id, summary, evidence?, from_intent?, assets?}`, where affected assets are given as readable content (url / domain / ip:port) rather than bare ids.

#### Changed

- `graph_overview` no longer flattens `hosts`: the host list was removed from the coverage block (in large-scope tasks it carried up to 500 host strings per round, of limited value to planning decisions), keeping only `host_count`, with specific hosts queried on demand via `list_assets`. Added a top-level `done_intents_total` (total finished intents), parallel to the `recent_done_intents` truncated to ≤15, so the planner knows whether it was truncated when deduping.

### Tools

#### Changed

- `add_company_scope`'s default binding changed from worker to planner: defining a company's asset scope is the job of planning / the controller / Auto, while the worker only executes exploration. New DBs seed the default binding to mainagent/planner/auto; old DBs get a one-time migration.
- The planner is bound by default to `list_assets`: it now has both `list_assets` (DSL whole-store search) and `list_untested_assets` (untested within scope); old DBs get a one-time backfill that doesn't override user unbinds.

### Tasks

#### Added

- A "Running Workers" column added to the task list: counts that task's intent nodes with `state='running'`, with exactly the same definition as the task-detail-page overview's "Running Workers", showing 0 when none are running.

### Network

#### Added

- A **global egress proxy** config added: all target traffic can exit via a unified global proxy (http/https/socks5, supporting `user:pass`). When traffic capture is on, it acts as the upstream of the MITM recording proxy (traffic is recorded then exits via the proxy, and both the intercept and pass-through paths go through the upstream, not leaking the source IP); when capture is off, it's injected directly into the agent's bash environment and WebFetch (`proxyEnv` added `ALL_PROXY` support for socks5). The config is stored in the settings KV table (no migration), and the front-end system config page added a "global proxy" card, independent of the network-search proxy and LLM proxy.

### UI

#### Fixed

- Fixed the semantics error in the intent status labels: `exhausted` "exhausted" → "budget spent" (in reality it was cut off mid-way on reaching the step / time budget and wrote back only partial results, not that the direction is fully explored), `blocked` "intercepted" → "execution error" (in reality it was model / API / network failure with retries used up and the intent basically never really explored, not a goal / WAF interception), and added the previously missing `stopped` "stopped" (work the user manually stopped).

### Dependencies

#### Changed

- Upgraded norma to v0.3.4: MCP tool output gained truncation and disk-spill (see `651b961`); the later v0.3.6 supports wall-clock in-place wrap-up.

### Contributors

- [@Autumn-27](https://github.com/Autumn-27)

## [0.3.7] - 2026-08-31

### LLM

#### Added

- Model config added an "output cap", and you can choose which request field name the cap uses: the cap limits how many tokens a single reply may generate, sent with each request; 0 (default) = don't send that field and let the server default decide; it's a different thing from "context window" — the latter is the model's total capacity, used only locally to compute the compaction threshold and never appearing in a request. The field-name switch is only meaningful for the `openai` (Chat Completions) format: empty (default) sends `max_tokens`, which the vast majority of compatible gateways recognize; OpenAI's official reasoning models (o-series / GPT-5) conversely recognize only `max_completion_tokens` and report `unsupported_parameter` outright on `max_tokens`, so such endpoints need a manual switch to the new field. The other two formats each hardcode their field name (Anthropic uses `max_tokens`, the Responses API uses `max_output_tokens`), so for non-openai formats this switch is grayed out and cleared on save. Also connected up a chain that had never been wired: the planner / worker / chat / main Agent / goal-decomposition all five never set an output cap, the openai family simply didn't send it, and Anthropic went through the SDK's 8192 fallback; just adding the config item without wiring this line would leave an entered number without effect. The value is now resolved per round like "streaming output" does, and after a failover switch it takes effect the next round. Behavior after an old-DB upgrade is entirely unchanged (new columns default to 0 and empty field name).
- When you click "test" in the background, each HTTP attempt's status code and the gateway's raw response body are logged to the server (the body truncated to 4K), easing diagnosis of cases like 401, quota wording, empty frames, and returning an HTML page, instead of only seeing the ok / err folded up in the UI. This log doesn't depend on the "LLM records" toggle.

#### Changed

- The task LLM config chain changed to be editable in any state, no longer restricted to "running / paused / config-chain-exhausted": after a task ends (done / failed / timeout) the main Agent conversation still runs along this chain, and when a model on the chain broke there was previously no way to change it, so interaction couldn't continue either. Both the backend HTTP and DB-transaction terminal-state interceptions were removed, and the front-end dialog opens editing and saving for terminal-state tasks too. When saving a terminal-state task, quota-blocked intents are no longer reopened (those intents would be moved to open, with no worker executing them and no longer satisfying the "rerun intent" condition); to keep running, still rerun an intent / add a new goal, and they pull the task back to running.

### Agent

#### Changed

- "Messaging a running Worker to adjust direction" changed to reuse the existing pause / resume + transcript resume mechanism, behaving like the main Agent conversation: it previously used a bespoke intervention-persistence protocol touching the scheduling barrier, the recovery flow, and a dozen-plus activity-query filters. Now messages are injected via the next round's input, and the intent runs directly in its dedicated goroutine, not bound by the 3-slot worker pool, running as soon as sent; the front-end keeps the message box and restores the "just continue" button, and sending is carried by SSE. No DB schema change. Trade-off: messages are kept in memory only with no crash recovery, and while messaging, the task may transiently exceed concurrency by one worker (a low-frequency scenario, acceptable).

### Tasks

#### Fixed

- Fixed an out-of-memory (OOM) crash when archiving a large task: archiving is now written as a streamed snapshot instead of reading the whole task into memory at once; and the three recovery gaps on the cold-archive path were closed — a modern install keeps traffic only in SQLite, and previously a crash between the PostgreSQL commit and the SQLite commit would leave an archived task's traffic stranded in hot storage with no way to recover; it now writes a staging log whether or not there's a historical directory, and a missing `journal.json` is also treated as discardable.
- Fixed system lag when there are many tasks: loading conversations and loading the UI had noticeable delays. The task list, task context, and exploration-record queries were optimized together, and the front-end dashboard, conversation page, and task-detail page reduced duplicate requests in sync.

### Assets

#### Changed

- Removed the company asset scope's "at most 256 rules" limit: companies entering their scope IP by IP / domain by domain easily hit this ceiling, and once hit you could only split into multiple companies, while the scope isn't any slower for having more entries. All three limits — front-end, back-end, and demo mock — were removed; a single rule is still limited to 1024 characters, and the 2 MiB request-body limit is kept as a backstop (about forty-odd thousand rules).

### Skills

#### Fixed

- Fixed uploading a skill package reporting "upload failed: zip: unsupported compression": the Go standard library only embeds the Store / Deflate decompressors, and bzip2 or Zstandard packages written by archivers at a non-default level couldn't be opened at all. Those two decompressors are now added (pure Go, no new external dependency); for methods that genuinely can't be decompressed (Deflate64 / LZMA / XZ / PPMd, etc.) and for encrypted packages, it now reports a Chinese prompt before decompressing, naming exactly which file used which compression method and how to repackage it, instead of throwing the low-level English error at the user.
- Fixed skill filename validation judging Chinese filenames as invalid: path validation was originally an `[A-Za-z0-9-_./]` ASCII whitelist, so if a package contained a single Chinese-named file (like `reference/description.md`), the whole upload would fail as "package contains an illegal path". Changed to a Unicode blacklist: filenames in various languages and spaces are allowed, while control characters, invalid UTF-8, and zero-width and bidirectional control characters (RLO filename spoofing), `\ % # ? * : " < > |`, and `..` / absolute paths / empty path segments are still rejected, with the directory-traversal protection behavior unchanged. Skill names are likewise opened up — ASCII is still limited to lowercase letters, digits and hyphens (the agentskills.io spec), non-ASCII letters such as Chinese may be a skill name directly, but spaces, dots and path separators are not accepted.
- Fixed Chinese packages produced by Windows archivers coming out with garbled filenames after decompression or the whole package being rejected: these zips don't set the UTF-8 flag and write filenames in GBK, so it now falls back to a GBK decode before doing path validation. A quoted frontmatter like `name: "Chinese-skill"` now also correctly extracts the skill name.

### UI

#### Added

- The findings page added an "all findings" flat view, set as the default, switched from the original "grouped by task" view via a header Tab: the grouped view requires expanding task by task to see findings, so when you just want a cross-task glance at a list it's actually a detour. The flat view is one large cross-task table (10/20/50/100 rows per page) whose behavior is identical to the grouped view — check-to-export, inline expand to see evidence and the detailed report, inline edit name/category/severity, change disposition status, drill in, delete. The two views share the stat cards and the filter bar; switching doesn't lose the filter, and the current view plus filter selections are stored locally together; polling hits only the current view, and inline edits write both caches in sync so switching never shows stale data.
- The findings page added a "by asset" view: a left asset tree (company → root domain / IP → subdomain → service → endpoint; the company layer appears only when assets genuinely have ownership), and on the right the findings under the entire subtree of the selected node, sharing the same table and the same filter conditions as the other two views. The tree collects only assets that have findings, with ancestor chains filled in on demand (when a finding hangs only on the deepest endpoint, the layers above can still be assembled); a node's count is a subtree aggregate deduplicated by finding; findings whose asset was deleted or that never had an asset associated go into an "unlinked assets" bucket. Unlike the other two views, the asset view doesn't poll — it queries only on entering the view, changing a filter, adding/removing/editing a finding in the page, or clicking the tree's refresh button; the left tree is a navigation structure that doesn't need recomputing every 5 seconds. Each layer of the tree shows only the increment relative to the layer above (subdomains drop the root-domain suffix, services show `https :443`, endpoints show only the path); the full value is in the hover tooltip and the breadcrumb; when a layer has too many nodes, the whole endpoint/service layer is dropped with a hint, and the count still rolls up.

#### Fixed

- Fixed conversation records being squeezed and cut off in the mobile conversation detail: on narrow screens the conversation list is collapsed to give its width to the records themselves.

### Dependencies

#### Changed

- Upgraded norma v0.3.2 → v0.3.3: added `Config.MaxTokensField`, so the OpenAI Chat Completions output cap can be sent as `max_completion_tokens` instead (reasoning models recognize only this key). The two keys are mutually exclusive and only one is sent; the default is still `max_tokens`.
- Upgraded `golang.org/x/mod` v0.37.0 → v0.40.0, fixing two dependency security advisories.

### Contributors

- [@Autumn-27](https://github.com/Autumn-27)
- [@neouks](https://github.com/neouks)
- [@begininvoke](https://github.com/begininvoke)

## [0.3.6] - 2026-08-27

### LLM

#### Fixed

- Fixed the "non-streaming" toggle reverting to "streaming" after saving and reopening (#69): the config-list interface's DTO omitted the `streaming` field, so the response never returned it and the front-end, reading `undefined`, always fell back to the default streaming; the actual write and DB storage were fine all along, it just couldn't read back. The field was restored to the DTO (without `omitempty`; `false` must appear in the response too).
- The connection test changed to verify the model actually replies, and to test in that config's real send/receive mode (#65): it previously only checked whether HTTP succeeded, so a request that went through but the model replied zero (thinking burned the budget / body eaten by a security policy / the compat layer dropped `content`) also reported "connection successful", out of step with the "not responding" behavior in a conversation; and the test always ran streaming, so a non-streaming config was really being tested on a different channel. Now an empty reply is judged a failure outright, the model's reply is shown in the prompt on success, and the current streaming toggle is carried into the test, keeping "test passed" consistent with "conversation works".

### Agent

#### Changed

- `list_facts` changed to pagination + keyword filtering, to avoid one call blowing up the context when there are many facts (#74): returns the newest 20 by default, supporting `limit` (cap 100) / a `before` cursor / a `q` summary keyword, returning `{facts, total, has_more, next_before}`; an over-long per-item summary is truncated by character count (the full text still goes through `node_detail`). The worker / planner prompts were synced to paging semantics. Old DBs get a one-time migration to flush the new parameter schema into the tool-catalog table (`SeedTool` is first-insert-only; otherwise the tool management page shows "no parameters").

### Tools

#### Added

- The "tool execution" page added tool-call-count statistics (#72): a "stats" button on the toolbar opens a dialog showing, per tool, the call count, share, and failure count (descending by count); it reuses the list's task / keyword filters, counts the whole result set rather than the current page, and fetches only when the dialog opens.

### Dependencies

#### Changed

- Upgraded norma v0.3.1 → v0.3.2: fixed reasoning/refusal silently dropped in OpenAI-family responses (Responses gained `reasoning_text`), de-duplicated reasoning across three field names, bounded retry of empty responses (zero content blocks), and gateway 400s caused by a compaction boundary cutting a tool pair (also fixing existing orphans already baked into the transcript).

### Contributors

- [@Autumn-27](https://github.com/Autumn-27)

## [0.3.5] - 2026-08-25

### LLM

#### Added

- Each LLM config supports streaming/non-streaming toggle (default streaming): on runs streaming SSE; off runs true non-streaming (`stream:false`, returns the full JSON at once), which can sidestep some gateways' poor SSE implementations (empty frames, thinking-field frame loss), at the cost of losing real-time progress and live token counting during a run. worker / planner / mainagent / chat / goals all read the value dynamically from the currently active config; the `llmpool` / `llmrec` / task-runtime three-layer Provider wrappers are all compatible with non-streaming; `llm_profiles` added a `streaming` column and `ALTER`s old DBs (default `true`, old configs unaffected).
- Support for LLM configs in the OpenAI Responses API format: each config added a third format `openai-responses` (hits `POST /v1/responses`), alongside Chat Completions / Anthropic; `BaseURL` normalization, default model `gpt-5`; the `llm_profiles` `format` constraint added `openai-responses` and idempotently migrated old DBs; the front-end format dropdown added "OpenAI (Responses API)". Dependency upgraded to norma v0.3.1 (includes the `reasoning_content` return fix).
- Recorded LLM request/response raw HTTP: at the HTTP transport layer it captures the real wire body, preserving the tool schema, `tool_use` blocks, and raw SSE frames that the normalized view can't see; multiple attempts from norma's internal retries are each preserved; `llm_records` added `raw_request` / `raw_response` columns and `ALTER`s old DBs; the recording page's detail panel added a "raw" view toggle and request/response copy buttons (with an `execCommand` fallback for non-secure contexts).

### Conversations

#### Changed

- The conversation list's multi-select changed to a "multi-select" mode toggle: the default list no longer keeps a per-row checkbox resident (cleaner look), and the header changed to "N total + multi-select" buttons; clicking "multi-select" enters selection mode (checkboxes, select-all, batch delete), "done" exits and clears the selection, and after batch delete fully succeeds it auto-exits (if any failed it stays in selection mode for easy retry); single rename / pin / delete still go through each row's ⋯ menu.

### UI

#### Changed

- Task management, conversation operations, and traffic-viewing experience enhanced (#57): the task-list column-sort preference persists, inline rename now triggers directly via an icon (no longer via a menu), and the drawer (sheet) interaction and traffic-viewing details were optimized.

#### Fixed

- Worker asset tags now show only domains and IPs, and correctly handle the empty-tag scenario.

### Agent

#### Added

- The planner's goal judgment added "quantitative acceptance check": when a goal has quantifiable acceptance conditions (asset test coverage reaching X%, obtaining N flags, gaining some permission), `prove_goal` must first cross-check `graph_overview`'s measured values (`coverage.pct`, finding counts, etc.); if the measured value falls short, `prove_goal` is forbidden and it must instead dispatch intents to close the gap, and may not mark met prematurely on the grounds of "the main part done / mostly achieved". This fixed a case where the goal required 100% coverage, the measurement was only 40%, yet it was judged complete.

#### Changed

- Rewrote the planner prompt's basis for the "this round, 0 intents" judgment: the original text described 0 intents as "the most common, most important principle", which made the planner give up too early when the goal wasn't met and there were still untested faces in scope. It now says 0 intents should be produced only in two specific situations — ① every direction you can think of is already covered by open/running/recent_done intents; ② the next step depends on the output of currently-running work whose output hasn't appeared yet (should wait for it to finish, then plan at the next wake after the graph updates). And it adds the reverse constraint: when there really is an uncovered new direction that doesn't depend on running work, or the goal isn't met and there are still untested faces, don't give up just because "0 intents is common".
- Strengthened the worker prompt's "evidence bar for negative conclusions": for negative conclusions like "not injectable / port closed / no login entry" that could make the planner abandon a whole direction, it requires exhausting the reasonable means within that intent (switching encoding/params/paths/methods) before concluding; if the means aren't exhausted or the evidence is weak, always mark `confidence=inferred`, to avoid welding the whole route shut with a hasty `observed` negation (a wrong negation early in a task especially drifts the direction and is hard to self-heal).
- The above planner / worker default-prompt changes are appended as a new version and switched to as current via one-time migrations (`reseedPlannerPrompt` / `reseedWorkerPrompt`, each guarded by a settings flag); old versions are kept in the version history, and users who customized their prompt can restore it from the version record.

### Operations

#### Added

- Added `reset-password.sh` to reset the admin's (username fixed as `ARTEX`) password: supports the local / docker deployments, with connection info specifiable explicitly or auto-read from `--dsn`/`$ARTEX_PG_DSN`/`config.json`; it generates a backend-login-compatible bcrypt hash in-database with `pgcrypto` and writes it back to `settings.auth.password_hash`, with no service restart needed after reset. The password is passed via an environment variable, never entering the process argv, and is escaped to prevent injection.

### Contributors

- [@Autumn-27](https://github.com/Autumn-27)
- [@neouks](https://github.com/neouks)

## [0.3.4] - 2026-08-24

### UI

#### Added

- After checking multiple tasks in the task list, you can change their category in batch; the target category supports "Uncategorized" to move tasks out of the current category; the whole batch is written within one transaction, and failed items can only be tasks that had already been deleted after being checked.

#### Changed

- The new task's "task category" changed from a dropdown to a searchable input: typing filters existing categories immediately, and a name not in the store is created and selected instantly on Enter (or clicking "create" in the dropdown); selected items show as removable tags; still limited to a single category.

### Conversations

#### Fixed

- Fixed the case where a conversation had a selected LLM config but, with no globally active config, sending a message was blocked by "LLM not configured, cannot converse": the pre-send check originally looked only at the globally active config, while actual execution prefers the conversation's chosen config — the two resolution logics differed; now unified into one set (conversation/Agent binding first, global as the backstop).
- The cannot-converse prompt is now broken down by state: no config at all prompts "add a config", config present but not active prompts "activate one or assign a config to this conversation", no longer uniformly showing "not configured", easing diagnosis.

### Agent

#### Added

- For a task whose goals are all met, an intent issued by the main Agent via `add_intent` can be claimed and executed directly by a Worker and run to completion: the Planner doesn't run at this point (a task with no open goal doesn't enter planning), avoiding its re-judging the goal as met and cancelling the just-issued intent; once the frontier drains, the task returns to completed. Before the main Agent issues an intent it asks the user, based on the intent content, whether to register it as a formal goal; if registered, the task returns to regular autonomous planning.

#### Changed

- `get_worker_trace` / `get_task_worker_trace`'s `step_ids` no longer errors outright when exceeding one cap (5); it now returns the full content of the first 5 steps and, via `returned_step_ids` / `omitted_step_ids` / `notice`, reports which steps were taken and which weren't, hinting "if already enough, no need to fetch more". Duplicate and illegal ids passed in are first de-duplicated and removed before counting.

#### Fixed

- The task list changed to descending by task id (newest first), replacing the original sort by creation time. Multiple tasks created at the same instant have identical timestamps and an unstable sort, which, combined with 10-second polling and the random traversal order of an in-memory map, made them frequently swap positions in the list.

### Assets

#### Fixed

- Fixed company ownership recomputation being knocked over by a single dirty row: when `assets.ip` stored a hostname (written by the Agent or asset API), `a.ip::inet` threw `22P02`, causing company asset-scope add/edit and company deletion to all fail and roll back. Changed to a safe conversion `try_inet()`, skipping illegal values instead of aborting the whole statement.
- An unparseable `ip` is no longer silently skipped: after saving a company scope, it explicitly reports how many assets' `ip` values are not a legal IP (with specific ids and values), reminding that these assets won't be attributed by IP/CIDR rules; the same info is also written to the server log, covering paths with no front-end response (company deletion, scopesentry sync, Agent writes).
- The task test scope's IP/CIDR matching also switched to `try_inet()`, replacing the original regex guard that only checked the character set (all-hex-letter hostnames like `abc.def` previously still slipped through and triggered the same error).

#### Changed

- The `ip` field of `ip`, `service`, and `endpoint` assets no longer accepts a hostname: `insert_assets` and the asset API return per-item errors carrying an `index`, and directly give the fix (switch to `type=subdomain` with `domain`, or resolve the A/AAAA record first), so the Agent can fix and re-insert based on it. Other assets in the same batch are unaffected and enter the store as normal.

### Contributors

- [@neouks](https://github.com/neouks)

## [0.3.3] - 2026-08-23

### Worker

#### Added

- A running Worker supports per-item pause, resume, and cancel; pausing preserves the intent, facts, and findings, and cancelling transactionally cleans up the current intent and its direct outputs after the execution exits.
- Added a `paused` intent status, an execution barrier, and named termination reasons, to prevent late blackboard writes after a pause, cancel, or task deletion.
- Added an optional task-concurrency cap; new tasks, resumes, drill-ins, and queue refills all go through a persistent FIFO admission path.

#### Changed

- A Worker single-run wall-clock default was adjusted from 600 seconds to 1200 seconds; a timed-out task restarts its clock on the next real execution after revival.
- Worker, Planner, and main Agent real execution states now uniformly drive the task status badge, fixing the task still showing "idle" while a Worker was running.
- Worker conversations keep per-item controls and the current-conversation token summary; the model name moved to display to the right of the current-conversation title.

#### Removed

- Removed Worker multi-select, select-all, and batch pause/resume UI, and removed the Worker batch-control API and Mock contract.
- Removed the token badge and Tooltip from Worker list rows; the underlying full token ledger and task-aggregation interface continue to be kept.

### LLM

#### Added

- Tasks support an ordered LLM config chain; on clearly identifying a provider's insufficient quota it auto-switches to the next config, persisting the current config, the exhausted state, and an error summary.
- Running and paused tasks support editing the full config chain, adjusting order, and manually switching the current config, taking effect from the next LLM call.
- Auto-switch, manual switch, and whole-chain exhaustion write structured system activity, and pop a de-duplicatable reminder via the task activity stream.
- Added a task-role model resolution interface, uniformly resolving the config and model the Main Agent, Planner, and Worker will use on the next call.
- Added an optional global LLM Pool, supporting configurable call order, fallback on a named model's failure, health status, cooldown recovery, and manual reset.
- Added an always-on LLM usage ledger, aggregating input, output, and cache tokens by task, conversation, model, and config.

#### Changed

- Goal decomposition, Planner, Worker, and the main Agent share the task-level LLM runtime (see below for resolution priority).
- Failover responds only to clear quota, balance, or billing errors; ordinary rate limiting, authentication, network, server-side, and context errors don't switch wrongly.
- The LLM config page changed to a config-card list with a right drawer for editing, providing Pool polling order, priority, exclusions, health status, and recovery actions.
- Config-chain-exhaustion info supports wrapping on narrow screens; the current model changed from a conversation-list icon to a text label next to the current-conversation title plus a full Tooltip.
- The order in which the in-task roles resolve LLM adjusted to "Agent binding → task config chain → global": roles explicitly bound to a model always run on that model, and unbound roles only fall to the task chain, which only falls to global when empty.
- An empty egress proxy now means direct connection, no longer falling back to the `HTTP_PROXY`/`HTTPS_PROXY` environment variables (an explicit `ARTEX_LLM_PROXY` is unaffected); the proxy input supports `socks5://user:pass@host:port` with account and password.

#### Fixed

- Transient streaming failures before submission (before any output was produced) now back off and retry safely on the same provider, substantially reducing the "ran only one or two tools then interrupted, no summary, terminal `model_error`" cases; quota exhaustion, overly-long context, and 4xx deterministic errors don't retry and are still left to failover and compaction recovery respectively.

#### Removed

- Removed the LLM icon-style identifier from the conversation list, to avoid confusion with Worker status icons.

### UI

#### Added

- Tasks support creating, renaming, deleting, and filtering global categories; a new task can select a category directly.
- Added global task-template CRUD and a right management drawer; a new task can load a preset description and goal, or save the current content as a template.
- A new task can relate multiple source tasks and multiple company asset scopes; the company scope auto-detects domains, URLs, IPs, CIDRs, ICP numbers, and company keywords through a single multiline text box.
- Task test assets support real-time add and delete, recording the source such as manual, company, inherited, or Agent-discovered; next to the Worker conversation title it shows the current test assets and a source summary.
- The findings page groups by task with independent per-group pagination, supporting filling in a description for a finding and creating a high-priority drill-in intent.
- Conversations support rename, pin, unpin, and delete; the task list supports batch pause and resume of the current page.
- Traffic details and tool-execution details changed to a right drawer; HTTP messages fill in `Host` and highlight the request line, status code, Header, JSON, and markup-language body.
- A "details" and "pause/resume" button added to the task list's action column; the conversation send key is configurable in system settings (`Enter` / `Cmd+Enter`, etc.), and a proxy input added to the Web-search area.
- The badge to the right of the conversation title changed to show the LLM config name, with the model ID moved to a hover Tooltip; tasks can set an optional name, and the task list added a name column and search (falling back to the description when empty).
- The skills page added usage count, last-used time, and missing-dependency stats, easing locating skills that didn't take effect or weren't installed.

#### Changed

- Task titles changed to focusable detail links; task assets, company assets, finding task-groups, and within-group findings use real server-side pagination, stable sorting, and exact totals.
- Adding a company changed to a right drawer, with scope entry unified into a multiline text box providing real-time recognition, validation, and type preview.
- The main Agent input box supports auto-growth, `Enter` to send, `Shift+Enter` for a newline, and avoids a wrong send during Chinese IME composition.
- Agent preview, task report, and related details uniformly use a shared Markdown renderer; delete-confirmation, long-error, and mobile drawer width got unified fixes.
- The task-template selector displays and searches by template name and submits by template ID; the system's original font size restored, and the app version uniformly shown as `0.3.3`.
- Task totals and current-conversation tokens highlight only the input, cache-read, and output numbers; the send button uses a cleaner up-arrow icon.
- The task overview's test scope shows the company name rather than the ID.

#### Fixed

- Ordinary text containing a period is no longer misjudged as an ICP filing number.
- Fixed a variable-catalog name clash with global runtime variables (like `{{.Now}}`) that made the Agent editor's variable list render duplicate keys.

#### Removed

- Removed the task card's standalone "enter" button; clicking the task title uniformly enters the detail.
- Removed the dashboard's "new task" button, the add-company Logo URL input, and the finding-count Badge on the findings page top and in task groups.
- Reverted the global font-size +10% style, and removed the Worker selection box, model icon, and row-level token stats from the conversation list.

### Agent

#### Added

- A new task can directly relate multiple existing tasks, read-only inheriting in real time the direct source tasks' goals, facts, findings, completed intents, asset scopes, and blackboard context.
- Blackboard read tools support on-demand querying of source-task nodes, facts, findings, and execution traces; inherited nodes carry a source marker and all write tools refuse to modify them.
- Company-scope tools support domains, URLs, IPs, CIDRs, ICP numbers, and company keywords; keywords serve only as an Agent scope hint and don't participate in automatic asset attribution.
- A finding drill-in operation creates, in the original task, a high-priority manual Worker intent carrying an asset anchor and a `derived_from` edge.
- The overview added a "goal management" card, supporting manual viewing, adding, editing, and deleting goals; adding or editing notifies the Planner and revives the task, and deleting hard-deletes the goal node (cascade-deleting edges and anchors) but does not revive.
- The main Agent gains the `steer_work` tool by default, able to inject a steering instruction into a running Worker in real time without interrupting it or losing progress (still validating the intent belongs to this task).

#### Changed

- Source-task intents don't enter the new task's frontier; the new task continues to use an independent exploration, execution queue, working directory, and conversation history.
- Deleting a running intent no longer destroys the data: it's instead stopped to `stopped`, a delete reason is required, the reason is attached as a fact to that intent and written into the payload, and the planner's perception is triggered as `cancelled` (keeping the intent's content and reason).
- The main Agent conversation changed to be driven by a server-side activity stream, with recoverable input on send failure; opening a conversation auto-pins to the bottom and, after lazy-loading details, keeps the last reply visible.
- A task pause terminates the current Main Agent, Planner, and Worker calls, but doesn't stop the user from proactively starting a new main-Agent orchestration conversation during the pause.
- Cancel, close, and stream interruption uniformly keep the real termination reason, generated content, run rounds, elapsed time, tokens, and tool calls that never returned.

#### Removed

- Removed the main Agent's client optimistic-message echo, avoiding duplicate messages and cross-conversation stream mixing under pause, failure, or concurrent activity.

### Constraints

#### Added

- The goal-decomposition stage first extracts operation constraints (allow/deny) then decomposes goals, and the main Agent can supplement them at runtime; constraints are injected into the Planner and Worker system prompts at the highest priority, and after de-biasing, diversity and breadth-of-exploration explicitly obey the constraints.
- The overview added a "constraint management" card with add/edit/delete interfaces; the constraint injection scope can be toggled separately for the Planner / Worker (both on by default, read each round and effective immediately). The new table `task_constraints` uses `CREATE TABLE IF NOT EXISTS` and old DBs auto-create it.

### Interception

#### Added

- Command interception added model-fallback approval beyond regex/string rules: when no rule matches at all, the model makes an `ALLOW`/`ASK`/`DENY` semantic judgment; the fallback action on failure and the approval-timeout action are configurable; the interception page split into two Tabs, "interception rules / model config", and model decisions are marked with a `[模型]` prefix and a reason.

#### Fixed

- Hardened the judge's output parsing, to avoid a correct `DENY` decision being wrongly treated as a pass.

### Traffic

#### Changed

- Traffic recording changed to landing each whole exchange in SQLite (large bodies spill to a hash-deduplicated blob bucket), with a trigram full-text index on text bodies, supporting arbitrary substring and Chinese search; deletion degraded to a single SQL transaction, dropping from hours to milliseconds and no longer pausing recording during it. Added large-body streaming download and a `traffic_search` full-text parameter; old file-tree data needs no migration and is still readable, searchable, and deletable.

### Tasks and Assets

#### Added

- Task creation added an "asset coverage feature" toggle (on by default): when off, coverage isn't computed or shown, the situation graph shows only assets, `task_scope` isn't accumulated automatically, and the related tools are removed from the Planner / main Agent; company association is unaffected by this toggle.
- `insert_assets` added a per-asset `related` flag (default `true`): effective only when coverage is on; `false` only enters the shared asset store and doesn't count into this task's coverage (e.g. an incidental side-site or unrelated asset).
- Company scopes and task test assets uniformly support domain, URL, IP, CIDR, ICP, and keyword text recognition; domains/IPs can create or reuse global assets, while CIDR/ICP/keywords are kept as task-scope context.

### Build

- `build.sh --release` supports building Linux amd64/arm64, macOS amd64/arm64, and Windows amd64 at once, and generating a zip release package carrying `skills/`, a config example, and a README.
- Used the Go linker to strip debug info and generate the zip release package; UPX changed to explicitly optional, avoiding its self-extracting ELF segfaulting at startup on some Linux environments.
- The Release Workflow runs a startup smoke test on the Linux amd64 binary and provides `SHA256SUMS` alongside the release package.

### Contributors

- [@neouks](https://github.com/neouks)

## [0.3.2] - 2026-08-20

### Added

- A new task can relate multiple existing tasks, inheriting in real time, read-only, the direct source tasks' facts, findings, completed intents, asset scopes, and blackboard context; the new task still uses an independent execution queue, working directory, and conversation history.
- Tasks support an ordered LLM config chain. On clearly identifying a provider's insufficient quota it auto-switches to the next config, persisting the current config, the exhausted state, and structured audit activity.
- Running and paused tasks support editing the LLM config chain, adjusting order, and manually switching the current config; auto-switch, manual switch, and whole-chain exhaustion are shown on the task detail page.
- A running Worker supports pause, resume, and cancel. Pausing preserves blackboard data, and cancelling transactionally cleans up that intent and its direct output facts, findings, and execution records after the Worker stops writing.
- Deleting a task can optionally also clean up associated assets, traffic, findings, and task landing files, and added a deletion barrier, concurrency protection, and auditable deletion statistics.
- Added an optional task-concurrency cap; new tasks that reach the cap queue by FIFO and auto-start after a running slot is released.
- Added task-asset pagination, company-asset pagination, task-category statistics, and a paginated-intent Mock contract.
- Added the `build.sh` single-binary build script, supporting static frontend export, resource embedding, cross-platform targets, and build-version injection.

### Changed

- The task-level explicit LLM config chain coexists with the existing global LLM Pool; the explicit chain keeps strict quota-failover semantics, and with no explicit chain it keeps using the Agent binding and global config rules.
- The main Agent input box supports auto-growth multiline input, `Enter` to send, `Shift+Enter` for a newline, and avoids a wrong send during Chinese IME composition.
- The Planner, Worker, and main Agent share the task-level LLM runtime; the task chain uses the smallest context window among the candidate models as the safe compaction threshold.
- The task detail page shows running, idle, and paused status per the real LLM-call state; the source tasks' facts, findings, intents, asset references, and graph nodes are uniformly source-marked and kept read-only.
- Agent preview, task report, and related detail views uniformly use a shared Markdown renderer component.
- LLM model config adopts a card-and-drawer interaction, and the model list scrolls independently within the drawer.
- A task pause no longer blocks the main Agent conversation: the main Agent orchestration conversation is independent of the task pause and can keep sending new messages while paused (pausing only terminates the one round currently in progress).
- A Worker single run's wall-clock default was adjusted from 600 seconds to 1200 seconds.

### Fixed

- Removed the main Agent console's optimistic echo, changing to pure server-side-data rendering, fixing message disorder and content bleeding in from other conversations under pause or send-failure scenarios.
- Opening a main Agent conversation defaults to scrolling to the bottom and fully showing the last reply: the full content of the last reply lazy-expands and then auto-pins to the bottom, no longer pushed off-screen.
- Fixed the main Agent conversation still continuing to run after pausing a task, and the main Agent not being stopped in sync when the orchestration Agent paused the task.
- Fixed the task status badge and action-button state being out of sync when a task completed and the Planner, Worker, or main Agent actually ran.
- Fixed the possibility of late blackboard writes or leftover files between Worker cancel, task deletion, and concurrent writes.
- Fixed Markdown preview breaking, delete-confirmation long-text overflow, mobile width, and some task-detail buttons not aligning.
- Added named termination reasons to all Agent cancel paths; activity details can show the cancelling party, terminal state, run rounds, elapsed time, token usage, and tool calls that never returned.
- Fixed a race where the parent context could, on backend shutdown, preemptively overwrite the named `shutdown` reason, and Chinese activity summaries being byte-truncated into mojibake.
- Fixed cancel events with partial streaming output losing the real termination reason, while keeping the content already generated before cancellation.

### Contributors

- [@Autumn-27](https://github.com/Autumn-27)
- [@neouks](https://github.com/neouks)

[Unreleased]: https://github.com/Autumn-27/ARTEX/compare/v0.3.10...HEAD
[0.3.10]: https://github.com/Autumn-27/ARTEX/compare/v0.3.9...v0.3.10
[0.3.9]: https://github.com/Autumn-27/ARTEX/compare/v0.3.8...v0.3.9
[0.3.8]: https://github.com/Autumn-27/ARTEX/compare/v0.3.7...v0.3.8
[0.3.7]: https://github.com/Autumn-27/ARTEX/compare/v0.3.6...v0.3.7
[0.3.6]: https://github.com/Autumn-27/ARTEX/compare/v0.3.5...v0.3.6
[0.3.5]: https://github.com/Autumn-27/ARTEX/compare/v0.3.4...v0.3.5
[0.3.4]: https://github.com/Autumn-27/ARTEX/compare/v0.3.3...v0.3.4
[0.3.3]: https://github.com/Autumn-27/ARTEX/compare/v0.3.2...v0.3.2
[0.3.2]: https://github.com/Autumn-27/ARTEX/compare/v0.3.1...v0.3.2
