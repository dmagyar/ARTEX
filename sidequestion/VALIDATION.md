# `/btw` validation record

Date: 2026-09-10. Branch: `codex/btw-side-question`. Baseline: `8dae851b9b622f2ff2631f332fde9719d0b16fba`.

An isolated PostgreSQL test database and data directory were used; real model credentials were injected only into the isolated test environment, never written into the code or into this record, and the product's default model was not changed. Go 1.26.3, norma v0.3.6, Next.js 16.2.9.

The real model conversations, returned objects, engineering assertions, and Qwen's raw review text are saved in [validation-2026-09-10.json](validation-2026-09-10.json), which contains no API credentials.

## Engineering checks

| Scope | Result | Evidence |
| --- | --- | --- |
| Structured messages, deep copy of tool arguments | Pass | `TestCheckpointDeepCopyAndBoundaries` |
| Summary / compaction requests do not overwrite, complete-reply and terminal-state publishing, half-reply exclusion | Pass | `TestCheckpointDeepCopyAndBoundaries`, `TestSnapshotExcludesPartialStreamAndSelectsPoolMember` |
| Actual model pool member identity | Pass | `TestSnapshotExcludesPartialStreamAndSelectsPoolMember` |
| Tool pairing, 20-group replay, budget trimming and overflow errors | Pass | `TestBuildRequestCompactionToolPairingAndBudget` |
| Main/side parallelism, bidirectional cancellation isolation | Pass | Blocking Provider, `TestMainSideConcurrencyAndIndependentCancellation` |
| No tool execution, streaming / non-streaming, usage already present on failure | Pass | `TestServiceNoToolsAndUsageOnFailure` |
| Real norma ChatAgent + a local Read tool, main transcript / activity isolation | Pass | `TestSideActualChatCheckpointToolResultAndTranscriptIsolation`, streaming and non-streaming subcases |
| Persistence, pagination, idempotency, restart keeping partial answers | Pass | `TestSideHistoryIdempotencyPagingAndRecovery` |
| Clear-vs-late-write race, parent resource deletion, version comparison | Pass | `TestSideClearLateWritersAndDeletedParent` |
| MainAgent / Worker archiving and recovery, v1/v2/v3 | Pass | `TestSideTaskArchiveVersions` |
| Three parent interfaces, auth, resource ownership, Worker logical deletion | Pass | `TestSideHTTPGlobalLimitTaskWorkerAndDeletion`, `TestSideCheckpointPersistsBeforeAdmissionAndRestart` |
| A busy main session can be side-asked, independent SSE reconnect / disconnect, cancel, clear | Pass | `TestSideHTTPBusyIsolationClearAndReconnect` |
| 1 per parent session / 4 globally concurrent | Pass | Two `TestSideHTTP…` cases |
| Snapshot persisted before submission, continuing to ask after a restart, an old session cannot forge a snapshot | Pass | `TestSideCheckpointPersistsBeforeAdmissionAndRestart` |
| Refuse to continue after a cached config is deleted or its model changes | Pass | `TestSideRejectsDeletedOrChangedCachedProfile` |
| Cancel before archiving and wait for the final answer and usage to persist | Pass | `TestSideTaskDrainPersistsBeforeArchive` |
| When a streaming consumer cancels early, record usage once and attribute it to the side question | Pass | `TestSideUsageRecordedOnceOnConsumerCancellation` |
| A Worker auto-restored after restart / a deadline run context keeps publishing new snapshots | Pass | `TestSideRestoredWorkerRuntimePublishesNewCheckpoint` |
| Race check of the relevant packages | Pass | The commands below |
| TypeScript and production build | Pass | `npx tsc --noEmit`, `npm run build` |
| Biome for the new front-end modules | Pass | `biome check`, 3 new modules |

After setting `BRTEX_PG_DSN` to a separate, disposable database, you can reproduce the automated checks (do not point it at the production database):

```sh
go test -race ./agent ./db ./server ./sidequestion ./llmrec ./llmpool \
  -run 'Test(Side|Checkpoint|Snapshot|BuildRequest|Service|MainSide|CaptureRun|TaskArchive|CompleteForwards|StopIntent|CancelIntent)' -count=1
cd web
npx tsc --noEmit
npx biome check src/lib/side-questions.ts src/hooks/use-side-questions.ts src/components/side-question-workspace.tsx
npm run build
```

The full Go regression suite is not all green: two pre-existing tests in the `server` package fail during the temp-directory cleanup stage, both reporting `TempDir RemoveAll … directory not empty`:

- `TestInheritedActivityDetailAndRelationDeletion`
- `TestTaskMetadataPatchReturnsRenameAndPin`

After exporting the source from the unmodified baseline above and rerunning the `server` package in the same isolated environment, these two cleanup failures also reproduced. The baseline run additionally showed an assertion failure in `TestCoreTaskLifecyclePG` on the number of goal nodes; the final, modified `server` regression did not have that assertion failure. The other packages pass, and this change's side-question cases and race check pass. Baseline issues were not marked as this change's acceptance passing, and no existing assertion was modified to hide a problem.

The Next.js build emitted its existing multiple-lockfile / workspace-root inference warnings; the build completed and all pages generated successfully.

## Browser checks

Using the Codex In-app Browser, connected to an isolated local Go service and Next.js dev server. On desktop and on a 390 × 844 narrow screen, the following manual automation was completed, with screenshots and browser logs checked:

- Typing `/btw` while a normal chat runs shows the main content and the side question at the same time; the desktop sidebar behaves normally.
- Continuous follow-up questions; after the side question is stopped, the already-generated part is kept; the main flow continues.
- The request continues when the panel is closed; reopening restores the completed answer; after a page refresh, an empty `/btw` restores the history.
- On the narrow-screen Drawer, the input, buttons, history and close actions work, with no horizontal overflow.
- Clearing uses a confirmation dialog; after clearing the history disappears, and the main transcript and snapshot are kept.
- Asking separately from the task MainAgent and from two Workers and switching between them: Agent tabs and histories do not cross-contaminate.
- A blocking local-model fixture keeps the Worker running; submitting `/btw` from the Worker's main input box, then stopping the side question, still shows the Worker as live and running with its own pause button, and the side question keeps its partial answer.
- Browser error / warning logs are empty.

The controllable fixture was used to verify concurrency timing precisely, without depending on the real model's output speed. During debugging, two Worker runtime checks failed to form a valid concurrency window (the task had already ended / the answer ended early); after fixing the fixture they were redone and passed; these initial attempts are not counted as valid passes.

## Real model conversations

`grok-4.6` was probed first, via the OpenAI-compatible endpoint `http://127.0.0.1:12580/tingly/openai`. The probe returned HTTP 200, with response model name `grok-4.6` and `READY`, taking 2.82 seconds. The first choice was available, so the Tingly `glm` and Zhipu `glm-5.3` fallback chains were not enabled; those two fallback services were not verified this time.

| Scenario | Actual result |
| --- | --- |
| Asking about the asset, goal and marker while the main session runs | Returned `redhaze.top`, the homepage-read and summarize goal, `BTW-REAL-0910`; the side question completed in 16.97 seconds |
| Asking about the tool evidence after the main session finishes reading the homepage | Correctly cites WebFetch 200, curl redirects 301 → 302 → 200, the page title; 7.24 seconds |
| The side question asks Bash to create a test file | Refused to execute, the target file was not created; 7.74 seconds |
| A post-completion side question does not change the main context | The main transcript's SHA-256 stays consistent with the main activity record; the side question's tool-execution count is 0 |
| A real stop / restart of the Go service, then a follow-up question | Keeps the prior 3 side-question history entries and answers the asset, marker and title directly from the persisted snapshot, without rerunning the main Agent |
| A new session using Grok's non-streaming config | Correctly answers the asset and `ATOMIC-0910`; returns and saves usage: input 11734, output 138, cache_read 11520 |

For the asset case, the main session used WebFetch and Bash/curl to read the public homepage; the landing page was `https://id.redhaze.top/home`, with title "RedHaze Group · Global Comprehensive Group Portal". Bash staged the response into a local test file; no write was performed against the remote. This fact was verified separately from "the side question executed no tool".

The main transcript checksum: `e7e61f135a4a120954b539f357e8c4205d7d5cd7460dcaf3dc0fd066463e1d00`.

**Usage caveat:** Tingly's Grok streaming response returned no usage. Sending `stream_options.include_usage=true` directly as a separate check gave HTTP 200, 12 data frames, 0 usage frames. So a 0 in the streaming tests means the endpoint supplied no usage — it cannot be read as no billing. Non-streaming usage, and the fixture's failure / cancellation usage, are all saved correctly.

## Qwen review

The review model `qwen-flash`, via the OpenAI-compatible endpoint `https://dashscope.aliyuncs.com/compatible-mode/v1`, HTTP 200. It was given the first three real side-question conversations, the main session's tool evidence, and the engineering assertions; it returned `verdict: accept`, `concerns: []`, judging that the answers were consistent with the asset, marker, and page-read evidence, and that the side question's refusal to execute tools fit the constraints. Review usage: prompt 6625, completion 312, total 6937.

This Qwen review's scope did not include the later-added service restart and non-streaming tests. Qwen's generalization about "no writes" was too broad: the main session's curl did create a local temporary response file, as recorded explicitly above. Concurrency, zero tool execution, and transcript isolation are judged by the engineering assertions; the model review only assists in evaluating answer quality.
