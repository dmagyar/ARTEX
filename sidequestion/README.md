# ARTEX `/btw`

Normal chat, a task's MainAgent, and the task's own Workers all support independent side questions. Type `/btw <question>` in the main input box to submit; an empty `/btw` or the "Side question" button opens the history. Desktop uses a resizable sidebar, mobile uses a Drawer.

Side-question answers are generated from the Agent's context snapshot at submission time, and support streaming display, follow-up questions, stopping, and clearing. Closing the panel, refreshing the page, or disconnecting SSE never cancels the model request. Stopping affects only the current side question; clearing cancels the side question and deletes the side-question history while keeping the main context snapshot.

## Implementation boundaries

Reuses Go, norma v0.3.7, Next.js, and the existing Markdown / ResizablePanel / Drawer / AlertDialog components; the norma source was not modified and no dependency was added for the side question. Planner, Workers inherited from other tasks, and upgrading tool-type subtasks are out of scope for this change.

```mermaid
flowchart LR
    A[Main Agent QueryDeps] --> B[Actual Provider binding]
    B --> C[Immutable structured snapshot]
    B --> D[Main Agent normal tool loop]
    C --> E[(PostgreSQL latest snapshot)]
    E --> F[Snapshot + recent successful side-question QA + question]
    F --> G[SideQuestionService single Provider request]
    G --> H[(Independent side-question history and usage)]
    H --> I[Cumulative answer SSE / side-question panel]
```

- `capture.go` marks a main-loop request only at `Options.Deps.CallModel / CallModelSync`. The Provider decorator sits inside the concrete model, after the routing pool has made its outer selection, so it records the model actually chosen; compaction and summarization requests do not overwrite the snapshot.
- A snapshot is published at request start, at a complete model reply, and at a run's terminal state. A half-generated reply is not published; tool calls keep their pairing through norma's `MessagesForAPI`, and tool results enter the snapshot at the next main-model request or at the run's terminal state. A streaming abort keeps the last valid boundary.
- The snapshot preserves structured messages, system prompt, tool definitions, and generation parameters via a deep JSON copy. Model inference holds neither the snapshot lock nor a database transaction.
- `SideQuestionService` calls the concrete Provider; when necessary it first generates a side-question summary, and the final answer is allowed one reduced retry only on the first context-overflow and only before any text/tool call is output. It creates no agent session, does not hook into the tool executor, the main transcript, the activity stream, or the task graph, and does not go through the task's model-switch chain. The answer keeps tool definitions for compatibility with the existing structured tool context; summarization requests are given no tools. Newly returned tool calls have no execution path.
- One running request per parent session, at most four per service process, with a 120-second per-request timeout. The side question uses an independent cancellation context under the service's lifecycle.
- The side-question request keeps a reference to the model config and a non-sensitive identity summary; at request time it obtains credentials from the existing config. If the config is deleted, or an identity field such as model, protocol, or address changes, the main Agent must first run to update the snapshot. Tests never change the product's default model.

## Persistence and recovery

`db/schema.sql` automatically creates `side_question_sessions` and `side_question_requests`. The former stores the parent resource, the latest snapshot, the run number, the version, and the clear version; the latter stores the question, the cumulative answer, the status, the model, the snapshot time, usage, the event sequence, and the paging sequence.

The parent session key uses the conversation ID, or task ID + exploration ID + intent ID. Workers do not use reusable execution-slot naming.

Snapshots are merged and written per parent session, flushed once every 250 ms; the database compares `(run_id, version)` to prevent an older version from overwriting a newer one. The selected snapshot is saved again just before a side-question submission. After a successful save the large in-memory snapshot is released; on failure the pending version is kept. A cumulative answer is written at most once every 250 ms as streaming events arrive, is saved immediately at the terminal state, and retries a bounded number of times on database errors.

On service start, leftover `running` requests are marked `interrupted`, keeping the partial answer and usage already persisted, without auto-replaying the request. The most recently saved context can be used directly for the next question. When an old session has no snapshot, it requires the main Agent to run first, and does not rebuild context from UI activity records.

A clear operation increments the clear version and deletes the requests; a conditional update stops a late callback from writing back. Physical parent-resource deletion relies on foreign-key cascade; a Worker's logical deletion removes the side-question data in the same transaction and rejects later late snapshots. Task archiving first blocks new requests, waits for the main flow to stop, then cancels and waits for the side question to persist; the archive format is v3, while remaining compatible with v1/v2 that contain no side-question tables.

History is stored in full and returns at most 20 items per page by an ordinal cursor. A model request replays at most the last 20 successful QA groups in full, while also limiting replay volume by a token budget; older QA maintains an independent rolling summary. When the main context exceeds its budget, only the older part of the side-question copy is summarized, keeping the recent structured tool calls and results. Summarization, preparation progress, and usage are all covered together by the side question's concurrency limit, cancellation, and 120-second timeout. See [Context budget and open-source references](CONTEXT_BUDGET.md) for details.

## HTTP contract

The following paths serve as `{parent}`, reusing existing authentication and resource validation:

- `/api/conversations/{id}`
- `/api/tasks/{id}/chat`
- `/api/tasks/{id}/intents/{iid}`

| Request | Return and behavior |
| --- | --- |
| `GET {parent}/side-questions?before={ordinal}` | `items` ordered newest to oldest, an independent `current` run status, `snapshot` metadata, `next_cursor`; a cursor of 0 means the newest page / no next page |
| `POST {parent}/side-questions` | JSON `{ "question": "…", "client_request_id": "UUID" }`; a new request returns 202 with the request object; the same ID and question return the existing object with 200 |
| `DELETE {parent}/side-questions` | Cancel and clear the current parent session's side questions |
| `GET /api/side-questions/{requestID}/events` | A `snapshot` SSE event, where `id` is an incrementing ordinal and `data` is the full cumulative request object; on clear it sends `cleared` |
| `POST /api/side-questions/{requestID}/cancel` | Explicit cancellation; the terminal state can be read from history or SSE |

A question is capped at 4000 characters. No snapshot, a changed model config, a busy parent session, or an idempotency ID collision returns 409; the global concurrency limit returns 429. Every SSE connection first sends the cumulative state and does not rely on text fragments the client received earlier. The frontend merges by request ID + ordinal, and discards old callbacks when switching parent sessions or clearing.

## Validation and references

For automated checks, actual model usage, and known limitations, see [VALIDATION.md](VALIDATION.md).

The independent-request reference is [Grok CLI side-question.ts (pinned commit)](https://github.com/superagent-ai/grok-cli/blob/fb97af83f06dca873281d60168430f06c8de6324/src/utils/side-question.ts); the run-isolation reference is [OpenCode (pinned commit)](https://github.com/anomalyco/opencode/tree/b3f1a96c6dd7adeb28b36dd11add1998fc84d67b). ARTEX's context uses norma's structured messages and does not adopt the approach of stitching text together from front-end logs.
