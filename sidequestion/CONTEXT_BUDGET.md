# Long side-question conversations and the context budget

Fixed 2026-09-11. The original implementation treated the character count of the request JSON directly as tokens and inherited the main task's 32K output reserve, so it would reject normal side questions prematurely when there was a lot of HTML, JS, or tool output.

## Open-source implementation check

- [Grok CLI side-question context](https://github.com/superagent-ai/grok-cli/blob/fb97af83f06dca873281d60168430f06c8de6324/src/agent/agent.ts#L739): extracts fragments from the most recent user/assistant text, with a character budget of about 2000 and at most 400 characters taken from each. It does not maintain a continuous side-question history along this path.
- [Grok CLI independent request](https://github.com/superagent-ai/grok-cli/blob/fb97af83f06dca873281d60168430f06c8de6324/src/utils/side-question.ts): an independent cancellation signal; a 2048-token output cap when the model supports it; no tools offered.
- [Grok CLI main-session compaction](https://github.com/superagent-ai/grok-cli/blob/fb97af83f06dca873281d60168430f06c8de6324/src/agent/compaction.ts): estimates tokens, keeps recent content, folds new content into the older summary, and handles cross-turn truncation.
- [OpenCode session compaction](https://github.com/anomalyco/opencode/blob/b3f1a96c6dd7adeb28b36dd11add1998fc84d67b/packages/core/src/session/compaction.ts): full-request estimation, output/buffer reserve, recent content plus a rolling summary, toolless summary requests; that implementation defaults to a recent budget of 8000 and a summary output cap of 4096 tokens.
- [OpenCode overflow recovery](https://github.com/anomalyco/opencode/blob/b3f1a96c6dd7adeb28b36dd11add1998fc84d67b/packages/core/src/session/runner/llm.ts): attempts overflow recovery only when the assistant has not begun outputting, and a recovered call does not re-enter the same overflow-recovery path.

BRTEX borrows the independent output budget, recent content plus rolling summary, and bounded recovery approaches. It keeps norma v0.3.6's structured messages and tool pairing, does not copy Grok's text extraction, and does not write OpenCode's main-session compaction events into BRTEX's main transcript.

## Request budget and execution

- Messages reuse norma's per-content-block UTF-8 byte estimate and 4/3 margin; the system prompt, tool schema, and message-envelope overhead are counted in as well. The estimate is not the model's exact token count.
- The side-question output defaults to at most 8192 tokens, and also never exceeds the output cap already set in the main config. The server environment variable `BRTEX_BTW_MAX_OUTPUT_TOKENS` sets a cap in the 256–32768 range; it never changes the product's default model or main-task parameters.
- The input budget is the context window minus the output cap and a safety margin; an unknown window uses the platform default of 200K. The safety margin is 5% of the window, minimum 128 and maximum 8192 tokens.
- Successful QA are loaded in ascending-ordinal batches of at most 20 groups. At most 20 groups of original text are kept, their token budget at most 1/4 of the input budget and no more than 16K.
- Excess QA are folded into a rolling summary. The summary carries its historical provenance and context time; historical assistant answers are not the same as new tool evidence, and on conflict the latest main snapshot takes precedence.
- When the main context is still too long, only the older messages in the summarized copy are condensed, keeping at most 8K tokens of recent content; the cut point never splits a tool call from its result. An oversized single group goes into the summary whole.
- Summary input is chunked UTF-8-safely according to the actual remaining window, with a 2048-token output cap; empty summaries, truncation, tool calls, or exceeding the summary budget are all not cached. A single side question makes at most 12 summary calls, all under the same 120-second timeout limit; reaching the cap fails explicitly rather than looping forever.
- If the model first returns a context overflow and has not yet output text or a tool call, it retries at most once after further reduction; if the estimated size has not decreased, recovery stops immediately. Other model errors and partial streaming output do not trigger this recovery.
- All usage obtained, including from summaries, failed attempts, and cancellations, accumulates onto the same side-question request. When the Provider returns no usage, only zero can be recorded — an estimate cannot be passed off as actual usage.

## Persistence and UI

`side_question_sessions.memory` stores the older QA summary, the covered ordinals, and a main-context summary cached by snapshot identity. `side_question_requests.context_info` stores the preparation stage, the number of groups actually replayed, summary usage, and the budget estimate.

A summary is saved only while the original request is still running and the clear version matches; clearing also clears the cache, and a late write will not restore cleared data. A new snapshot does not reuse an old snapshot's summary. The summary fields are saved with the v3 task archive; when restoring a missing field in an old v3, an empty object is filled in, and v1/v2 remain compatible.

POST accepts and returns the request first, running preparation and compaction in the background without holding an admission lock or a database transaction. SSE/history shows the preparation, QA-organizing, copy-compaction, and answering stages; a compaction failure is saved as a terminal failure of that side-question request. The frontend keeps the error and restores the draft of the failed question, without covering the input box with a floating notification; history polling no longer wipes the submission error.

## Validation record

- 19/20/21/50-group replay, keeping conclusions older than 20 groups, summary cache reuse across a restart: automated checks pass.
- Overly long Chinese answers and code context, chunked request budget, tool pairing, snapshot invariance, new-snapshot cache invalidation: automated checks pass.
- Summary failure/cancellation/truncation/oversize/tool-return, clear race, call cap, only-once overflow recovery and no retry on partial stream: automated checks pass.
- An independent PostgreSQL's pagination, restart, v1/v2/v3 archives, summary cache and budget-metadata archive restore, an old v3 missing the new field, and 20 parent sessions sharing four concurrent slots: pass.
- Go candidate service build, front-end TypeScript check, Biome check of the modified components, and a Next.js production build in an isolated directory: pass.
- The built-in browser used an isolated UI fixture and, at 1280×720 and 390×844, verified the organizing stage, the summary-scope hint, draft restoration after failure, no floating error notification, no horizontal overflow, and no console errors. The temporary fixture was removed.
- A read-only replay of this machine's existing Worker snapshots passed the new budget check; for example, Worker #3's 293085-character snapshot is no longer wrongly rejected by the local character count. This item made no external model call.
- This time, the real-conversation test that sends a private Worker snapshot to Grok was rejected by automated approval review, was not run, and is not counted as a pass.
- 2026-09-11 00:37: at the user's request, restarted the local backend, reusing the original database, data directory, and login config. The running file's SHA-256 matches the candidate binary; the backend and the front-end proxy's `/api/health` both return healthy.

Validation commands (using an isolated test database only):

```sh
go test -race ./sidequestion ./db ./server -run 'TestSide|TestCheckpoint|TestSnapshot|TestBuildRequest|TestService|TestMainSide|TestTaskArchive' -count=1
go build ./cmd/brtex
npx tsc --noEmit
npm run build -- --webpack
```

The front-end production build used an isolated copy to avoid overwriting the current preview's `.next`. The candidate service was at `/private/tmp/brtex-btw-budget-candidate`, copied to `/private/tmp/brtex-btw-preview/brtex` and started; the original binary was backed up as `brtex.before-context-budget` in the same directory.
