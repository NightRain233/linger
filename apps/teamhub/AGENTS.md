# TeamHub: Collaboration and persistence authority

Go service owning Human HTTP/SSE, Agent callbacks, and active product state.

## Common Commands

- `go test ./internal/<feature> -run <TestName>`: run one focused Go test from `apps/teamhub`.
- `make -C apps/teamhub check`: run formatting, unit, script, and contract checks
  (doc links run in the root `make check-docs`).
- Before opening a pull request, run `make -C apps/teamhub fmt-check` and
  `go test ./tests/integration/layout -count=1`.
- `make -C apps/teamhub test-integration`: run the default PostgreSQL integration
  suite with plain `go test`. `PARALLEL` overrides go test's `-parallel`
  (default GOMAXPROCS); CI does not run this suite.
- `make -C apps/teamhub test-integration-process` and
  `make -C apps/teamhub test-integration-migrations`: run the build-tagged
  process and fresh-install migration suites. CI runs neither suite; its
  `check (teamhub-migrations)` job runs only `TestFreshPostgresMigration`.
- `make -C apps/teamhub generate`: regenerate OpenAPI and sqlc outputs after source changes.

## Structure

- `internal/app`: routing, authentication, request decoding, response encoding,
  and error mapping. `app.go` and `feature*.go` build the domain services.
- Connector authorization defaults to the public Web callback. For a desktop
  request, pass only a validated one-time loopback address to Composio. For a
  paired phone session, omit loopback callbacks so Composio renders its own
  completion page instead of redirecting the phone to `localhost`. TeamHub
  verifies connection status independently under the signed-in Account.
- Google Calendar imports group events by their start day. A recurring
  instance without a current start uses its original start, including the
  date of an all-day occurrence.
- Feishu Mail is a connected app TeamHub runs itself
  (`internal/feishu`, `externalsource/feishu.go`): Composio has no Feishu
  toolkit. Every call runs through the owner's own lark-cli on the online
  Computer that runs their active Another Me
  (`store.GetFeishuMailComputerTarget`): TeamHub sends a `feishu_mail` Computer
  tool call through Node Services (`roomagent.CallLocalComputerToolResult`),
  and the Daemon runs lark-cli against the owner's mailbox API paths only.
  TeamHub keeps no Feishu credentials and needs no Feishu app of its own; the
  Feishu app behind lark-cli must enable the mail scopes the Daemon's
  `localtools.FeishuMailScopes` names. The Apps page never shows Feishu Mail,
  not even under Connected: a person shares it by asking their Another Me, whose
  `teamhub apps connect feishu_mail` posts the chat's `connection_auth` card,
  and the account then shows among Another Me's connectors. Connect checks the
  owner's lark-cli: one already logged in with every mail scope needs no page,
  and otherwise the Computer starts a device login named after the upstream and
  keeps its device code, whose Feishu page is the connect URL. The connection's
  pending checks wait on that login, then read the mailbox address as its
  identity. Without an online Computer, lark-cli, or a scope the app enables,
  connecting answers `FEISHU_COMPUTER_OFFLINE`, `LARK_CLI_NOT_INSTALLED`,
  `LARK_CLI_NOT_CONFIGURED` (installed but never set up with a Feishu app) or
  `FEISHU_SCOPES_NOT_ENABLED`, which the Web shows as steps the Human can
  follow. The install and setup commands live only in `internal/feishu`
  (`InstallCommand`, `SetupCommand`) and reach the Web as `command` error
  details. The connection card and the Feishu Mail management dialog check
  and recheck setup through the same account-scoped endpoint. The check neither
  starts a login nor creates a connection. Connect rechecks readiness before
  creating one. A lark-cli that is only logged out is ready to start OAuth. Any other Computer
  failure is logged with the status and detail the Computer sent. Disconnecting leaves the owner's lark-cli login
  alone. While the Computer is offline, polls, syncs and tool calls fail
  without changing the connection, and a listener catches up from its
  watermark later. An Agent tool call does not check the login first: the
  six-hourly reconcile does, and a call that finds it broken fails as not
  active. lark-cli acts as whoever is logged in to it now, so an identified
  connection is bound to its mailbox address: its first mail call of an
  operation reads the logged-in address, and another mailbox refuses every
  call (`feishu.ErrMailboxChanged`) before anything is read or sent and
  expires the connection at its next check. Its Agent tools (`FEISHU_MAIL_*`) run in
  `externalsource/feishu_mail_tools.go` behind
  `agentconnectedapps.WithNativeToolkits`, so admission, confirmation cards and
  operation IDs match Composio's tools; a confirmed send runs on the Computer
  when the card is approved. A Feishu Mail connection imports no mail from
  before it: its snapshot completes empty and the nightly sync reads the inbox
  and sent folders from the connection time on. Its listener polls the inbox
  against a received-time watermark; a backlog larger than one poll reads is
  read on from its page over the next polls, and the watermark moves past it
  only once all of it is read. Email canvases target `gmail`, `outlook` or
  `feishu_mail`. Gmail and Feishu take one RFC 5322 message; Outlook uses
  Graph JSON drafts with CID inline images and attachment upload sessions.
  Outlook updates replace all attachments and invalidate the old source binding
  before the first write, so partial uploads cannot use an old confirmation.
  Graph's empty 202 acknowledges sending without supplying a sent message ID;
  an uncertain send is never replayed automatically. All three share draft
  bindings and delivery receipts.
- Native Google OAuth and Google Calendar (`internal/googleauth`,
  `internal/googlecalendar`, `externalsource/google.go`,
  `externalsource/google_calendar_tools.go`) connect Google Calendar directly
  without Composio when `GOOGLE_OAUTH_CLIENT_ID`,
  `GOOGLE_OAUTH_CLIENT_SECRET`, and `TEAMHUB_SECRET_ENCRYPTION_KEY` are
  configured (missing the encryption key leaves native Google disabled).
  `googleauth.BYOSource` seals OAuth token payloads and PKCE verifiers with
  `secretbox` in `google_oauth_credentials` and `google_oauth_states`, stores
  only the SHA-256 hash of each one-time `state` token, and deduplicates
  concurrent refreshes per upstream. The unauthenticated public callback
  `GET /v0/oauth/google/callback` consumes the state, exchanges the code with
  PKCE, persists sealed credentials, wakes connection reconciliation, and
  redirects only to the configured `PublicWebURL` origin or a validated
  one-time desktop loopback callback (falling back to a static HTML page).
  Runtime operations (status, identity, revoke, calendar selection, Wiki
  import, listener polling, and `GOOGLECALENDAR_*` tools behind
  `agentconnectedapps.WithNativeToolkits`) route per upstream via
  `OwnsGoogleUpstream`, so native Google Calendar upstreams and legacy Composio
  `google_calendar` upstreams coexist in the same deployment.
- `internal/urlpreview`: `GET /v0/url-preview/framing` reads a page's
  framing rules (`X-Frame-Options`, CSP `frame-ancestors`) for the Web link
  preview panel, which cannot read a cross-origin frame's headers. It sends
  a cookieless HEAD (GET only when the server refuses HEAD, which may spend
  a one-time link), follows up to five redirects itself and answers
  `allowed`, `refused` or `unknown` within five seconds. It requests only
  public addresses, checked at connection time, on ports 80 and 443, reads
  at most 64 KiB of headers and runs at most eight probes at once; others
  answer `unknown` at once. Through the environment's HTTP(S) proxy it checks
  every address the name resolves to before asking; the proxy resolves the
  name again, so only certificates guard https against a name that changes
  its answer in between.
- Slack imports with thread replies enabled expand history messages with
  replies when their thread ID is absent or matches their message ID.
- Composio requests preserve context cancellation when waiting for headers or
  reading a response body, so callers can distinguish stopped work from an
  upstream transport or response failure.
- `internal/<feature>`: business behavior, transactions and data access with
  package tests: `collaboration` (Human Rooms and Messages),
  `agentregistry` (Agents, starter Agents, Skill bindings, Another Me),
  `voice` (voice features), `imchannel` (network IM channel bindings, sealed
  credentials via `secretbox`, interactive pairing, and inbound/outbound Another
  Me routing), and the older feature packages.
- `internal/store/queries`: sqlc SQL sources; generated files live in `internal/store`.
- `internal/skill`: parses Skill Packages, resolves effective Skill sets, and
  reconciles the repository-level built-in Skill catalog into TeamHub.
- `migrations`: TeamHub-owned schema changes.
- `tests/integration/<feature>`: independent PostgreSQL business test packages.
- `tests/testsupport`: shared database lifecycle and pure harness utilities;
  business fixtures stay in their owning test package.

## Important Conventions

- `another_me_background_failures` counts an Another Me's background model
  calls that failed in a row, as the Agent Service reports them; a completed
  call, a change to the Another Me's Computer, workspace grant, Runtime, model,
  or reasoning effort, or a model-source reapply on its Computer deletes the
  row. `GET /v0/tenants/{tenantId}/another-me` carries `background_failure`
  from the third failure on. The `another-me` hint goes out when it appears,
  when its reason changes and when it clears; a higher count alone shows on the
  next fetch. Reason codes TeamHub does not know are stored as `unknown`.
- The Human's default Another Me Agent is named `Linger`. Changing the Human's
  name updates the delegate description, never the Agent's display name.
  A forward migration renames generated names; custom Agent names stay.
  The instruction template describes the delegate's role without overriding
  its display name. Template migrations preserve custom instructions and
  advance only the profile configuration revision.
- Starter Agents (`insertStarterAgent`) and General Agents spawned from Another
  Me or another follower (`CreateSponsorAgent`) set
  `agent_registrations.follows_another_me_runtime = true` while Web-created
  Agents default to `false`. An in-place Runtime update to Another Me
  (`ExecuteTenantAgentUpdate` on the same Computer and workspace grant) syncs
  its idle followers on that placement in the same transaction (skipping busy
  followers without failing Another Me's update, and keeping their follower
  flag so they catch up on a later update). A Computer-wide model-source switch
  (`SwitchComputerRuntime`) preserves the flag and locks Another Me before
  General Agents in `actor_id` order to match `ExecuteTenantAgentUpdate`. An
  explicit Runtime `PATCH` on a follower clears the flag; a stale runtime-only
  `PATCH` whose target Runtime already matches the synced row settles as a
  no-op so concurrent multi-Agent switches do not fail with a revision conflict.
- Gmail canvas drafts persist their source digest alongside the provider draft ID.
  Preparing and executing a send confirmation both check the current authorized
  canvas against that source; changed recipients, body, or attachments require a
  refreshed draft and a new confirmation. Delivery status and link bookkeeping
  do not change the source digest. Draft saves run one at a time per connection under a
  `gmail_canvas_draft_leases` lease that holds no database connection during
  the upload; a save whose lease expired leaves its draft unbound. A save
  waits at most 30 seconds for the lease, then fails as retryable; a lease a
  crashed process left blocks that connection's saves until it expires
  (10 minutes).
  Large MIME drafts use Gmail resumable uploads in bounded chunks through the
  authenticated proxy, avoiding its request-body limit. Each chunk must be fully
  acknowledged; transport failures do not replay a possibly completed write.
- A Human sends a Gmail canvas from its chat card (`internal/mailcanvas`):
  editing only saves the Document; `POST /v0/documents/{id}/mail` carries the
  source digest of the email the card last showed and queues one River
  delivery that uploads the draft and sends it, refusing a canvas that changed
  since. Each canvas has one `mail_canvas_deliveries` row: a `failed` or
  `unknown` delivery may be sent again or declined (an unknown one only after
  the Human checked Gmail), while `declined` (Don't send) and `sent` are final.
  A rejected or interrupted upload is `failed` (it sent nothing); only an
  interrupted or unconfirmed send becomes `unknown`, which is never replayed
  on its own. Sending an `unknown` delivery again whose earlier Gmail draft
  is gone (404; Gmail deletes a draft once it is sent) fails with a
  may-have-been-sent message and starts a new draft next time; other upload
  errors keep the draft. A delivery that is in flight, `sent` or `unknown`
  blocks Voice Live and Agent sends of that canvas, and an Agent's confirmed
  send of a canvas-bound draft records a `sent` (or `unknown`) row, so the
  card cannot send it again. `GET` reports `sent` whenever the header says so, and
  `can_edit`; only editors may send or decline. While the latest content is
  still rendering these routes answer 503 with `Retry-After`.
- The live voice's About the User holds the Human's whole memory.md and the
  email addresses they use: their own (login, active Gmail connection,
  addresses in the current Profile) and up to ten recipients of Gmail canvases
  they sent, read from `document_texts`; all of it goes to the voice provider
  with the instructions. Live writes a recipient as heard and leaves matching
  it to TeamHub: before a canvas write, TeamHub compares each `to`/`cc`
  address not on that list with it, name before `@` and domain apart (edit
  distance, or a shared start with Jaro-Winkler): a close one holds the write
  as `needs_confirmation` with reason `check_recipient` and the suggested
  address (the known one, or the heard name at the known domain). The write
  goes ahead when the model writes the suggestion, or keeps its own with
  `confirmed` once the user stood by it (no recorded question is needed: the
  model may have suggested the known address itself, and sending asks again).
  It never replaces an address itself.
- Live whole-document rewrites preserve top-level image, file, audio and video
  blocks. The model keeps their exported `document-asset:` lines in order;
  missing, repeated or reordered markers are rejected before any write.
  Nested media requires targeted text edits. Text runs are edited from last
  to first with revision checks; a conflict stops the rewrite and reports
  whether earlier runs changed. Gmail canvases keep their separate header,
  body and attachment rules; an inline image still blocks a body rewrite.
- Live voice write tools that finish a send return a `next` asking the model
  to say it was sent; a result without one can leave the voice silent. Creating
  a Room or an Agent and adding members return `voicelive.DoneNext`, and an
  accepted Room handoff says it is under way, not done; each asks for one warm
  first-person line that does not repeat the acknowledgement spoken before the
  call. `needs_confirmation` asks the model to put the question in its own
  words, never reading the summary out, and asks for no progress line of its
  own when the yes comes: Voice Runtime's acknowledgement rule covers it.
- The live voice's persona is warm and lightly playful and says what it does
  in the first person; Voice Runtime's tone rules have each reply open with a
  brief reaction and keep it to two or three short sentences. Humor softens
  when the user is rushed or upset. Started work is not done; its
  acknowledgement must not repeat an already-spoken preamble. Change the
  persona here and the tone rules in Voice Runtime together.
- Live voice writes need the user's yes from a turn after the question
  (`voiceLiveConfirmed`), except `voicelive.DirectYesTools`: sending a Gmail
  canvas, which is open beside the chat, and handing a request off to a Room
  run when the user's own turn told the model to do it and that turn neither
  asked about it nor wrote, changed or attached to a canvas; otherwise the
  details are read back and the yes comes in the user's next turn. A handoff
  preview shows the Room and the first 120 characters of the instruction,
  while its confirmation binds the whole instruction.

- A Room permits 100 Routines: recurring ones count while they exist, and
  one-shot ones count until they fire. There is no separate one-shot limit.
  Interval Routines store `interval_minutes` (10 to 10080 in 10-minute
  increments), advance on a fixed `dueAt + k * interval` grid without drift or
  catch-up, and skip overlapping scheduled fires while an undelivered quiet
  wake or non-terminal trigger Message from the last 24 hours remains
  unfinished. Agent API, CLI, and Live Voice standardize on `every_n_minutes` +
  `interval_minutes` (and still accept `every_n_hours` + `interval_hours` on
  input for compatibility with older CLI/Desktop builds); Web API keeps
  `every_n_hours` + `interval_hours` for whole-hour intervals and uses
  `every_n_minutes` + `interval_minutes` for non-whole-hour intervals.
  Daily and weekly Routines retain their configured local clock when advancing
  to another date; normalization of a nonexistent clock on a daylight-saving
  transition day must not shift the scheduled hour or weekday on later dates.
  Daily Routines advance to a later occurrence even when a midnight gap
  normalizes the scheduled slot onto the preceding local date.

- Room input acceptance: Runtime State validates canonical
  conversation/targeted agent_runtime inputs atomically with Local Run and cursor.
  Document reads are live-latest and mutations retain CAS. CLI business
  operations use current Agent/resource authority, not Context/Run prerequisites.

- `teamhub task create --skill <name>` selects effective Skills by name.
  Delegation resolves the list under the Skill policy lock and freezes each
  selected manifest's identity, description, and effort in the Task
  generation's run spec. It also stores the highest selected effort there.
  `thinking-effort` takes precedence over `effort` when both are set.
  Uploads validate both fields and store canonical lowercase values with
  `off` stored as `none`. An AlterEgo reads the frozen selection with its
  Execution Context. Skill bindings still govern access to projected files.

- An Agent writes only in its Context Room. To act in another Room, an
  AnotherMe in its direct chat uses Room handoff (`internal/agentroomhandoff`,
  `teamhub room handoff`): TeamHub posts a hidden `agent_runtime` message,
  authored by the Human and mentioning the AnotherMe, in another live Room
  where both are members, and it wakes the AnotherMe's Context there, which
  then speaks for itself. `teamhub message read --list-inboxes` returns each
  authorized Room's display `name` alongside `inbox_id` so AnotherMe can
  resolve a natural-language Room name to `room:<room-id>` before handing off.
  Only a Run whose inputs carry a message the Human
  wrote, or a card they decided, in the direct chat may hand off
  (`X-TeamHub-Run-Id`); proactive wakes, Routines and Task callbacks may not,
  because they often carry outside content. A refusal names its reason in an
  error issue, which the CLI shows the Agent. The handoff body is hidden from the Web timeline but other
  Agents in that Room can read it. Results come back through
  `send_direct_message`. Live in the AnotherMe private chat uses the same
  handoff transaction once the user told it to or said yes, with its active session's
  identity and lease instead of a direct-chat Meta Run. Live-created Rooms
  include the call's Agent through ordinary member admission. Existing groups
  require both members before handoff; a missing Agent is invited explicitly.
  `room_handoffs` binds each request to its Human, AnotherMe, origin and target;
  `handoff_id` continues that request. Agent message history exposes the
  report's `room_handoff` routing metadata to its owning AnotherMe, so text
  follow-ups preserve the same target. Target-room `send_direct_message` reports
  carry `handoff_id` and `handoff_state` (`working`, `waiting_for_user`, or
  `completed`), remain visible in private chat after the call, and wake the
  existing Live task-update stream. Live reads only reports created during
  its private call, scoped to both identities and current target membership.
  `ack_room_reports` records completed speech for restart deduplication;
  interrupted or unspoken updates stay unacknowledged. The private Message is
  the durable fallback, not an audio-heard receipt. Task delegation still
  creates AlterEgo Tasks; it does not perform Room coordination. No additional
  network round trip or file walk is added before `provider_ready`.

- Go generates only types for the contracts TeamHub serves. Mount each
  operation in the caller's route table in `internal/app/routes_*.go`;
  `TestRoutesMountEveryContractOperationExactlyOnce` fails on a missing,
  extra, or wrongly bound route. Handlers are `App` methods that read bound
  query and header parameters with `contractParams[T]` and path parameters
  with `c.Param`.
- Text TeamHub writes for a person to read stays English and ships with the
  meaning the client words it from: a status or error with a stable code, a
  card with its kind and fields, catalog text with its id. Add the code (an
  enum in `contracts/openapi`) beside the English rather than wording it per
  language here; the client keeps the English for a code it does not know.
- `internal/app` opens no transaction and calls no store queries: handlers
  call a domain service and map its errors. `TestAppLayerHoldsNoTransactionsOrQueries`
  (`tests/integration/layout`) fails on a transaction, SQL, a `store.Queries` or
  `pgx.Tx` reference, or the pool outside `app.go` and `feature*.go`. The Task
  and Work Item handlers listed in that test are the only exception.
- New data access uses sqlc queries in `internal/store/queries`; do not add
  hand-written SQL.
- `app.New(ctx, cfg, deps)` builds the App from a complete Config and starts
  nothing; `App.StartWorkers(ctx, skip...)` starts background work. Tests use
  `config.ForTest(...)`, inject fakes through `app.Deps`, and skip the
  `app.Worker` parts they drive; do not add per-test options to `app` or
  default-filling to `New`.
- Call Agent management through one handwritten adapter over the generated Go client.
- Keep TeamHub as an independent Go module; do not introduce `go.work` without a
  second handwritten Go module. Use the repository-local `replace` for the
  generated contracts module.
- The generated contracts module ID is
  `github.com/simplexai-labs/linger/contracts-go`; it resolves only
  through that `replace`.
- Commit a persisted collaboration fact and its Room Event in the same transaction.
- Artifact uploads check cancellation after reading the source and before
  publishing the flushed object. A cancelled upload removes its staging file
  instead of returning an object; an already-blocked source read still has to
  return before cancellation can be observed.
- PostgreSQL is recovery authority; SSE is a low-latency wake signal.
- Realtime subscribers may close while a full queue disconnects them;
  concurrent shutdown must not block delivery to other Topics. The Done
  signal marks closure, while the Events channel stays open.
- PostgreSQL is also the recovery authority for Agent Runtime configuration,
  Execution Context, accepted input, Inbox cursor, Local Run, RuntimeSession,
  Runtime status coordination, and Local Computer state. Expose
  command-oriented generated APIs; never expose generic table CRUD to Agent
  Service.
- Never import another app's source or log Runtime secrets.
- Before opening or updating a long-lived branch with SQL migrations, fetch
  the current target branch, sync its migrations, and run
  `bash apps/teamhub/scripts/check-migration-history.sh <target-ref>` from the
  repository root; the script requires the target ref. The local check includes uncommitted and new SQL files.
  `00852_baseline.sql` is the schema baseline; nothing below it remains. It
  reuses the version of the last migration it replaced, so a database already
  at 852 skips it and an older one must be recreated.
  Target migration filenames, versions and SQL are immutable; add a
  forward migration above the target's latest version instead of rewriting or
  deleting an existing file. The only exceptions are a migration whose published
  body failed on every database (so no database recorded its version) or an
  idempotent repair migration whose schema is unchanged and whose in-place fix
  prevents a lossy data rewrite on databases that have not yet applied it;
  `corrected_migrations` in the checker pins the corrected bytes. Renumber only
  unpublished branch migrations and update their test fixtures and release
  references.
  Pull request validation checks changed SQL against the current remote target
  tip, not the older diff base. A missing upstream migration requires syncing
  the target; Git conflict resolution alone does not prove version uniqueness.
  The check compares Git trees, not deployment or Goose database state. If a
  deployment has already applied a branch's version, provide a new forward
  repair rather than editing its recorded history.
- The `check (teamhub-migrations)` CI job applies every migration to an empty
  PostgreSQL service container. It runs `TestFreshPostgresMigration` through
  `scripts/with-test-database.sh` with a caller-managed `TEST_DATABASE_URL`.
  It runs when `migrations/`, the migration runner, its test harness,
  `with-test-database.sh`, or `go.mod` change; `scripts/check-plan.mjs` holds
  the paths. Run the same test locally before pushing a migration:
  `./scripts/with-test-database.sh go test -tags=integration_migration_history ./tests/integration -count=1 -run '^TestFreshPostgresMigration$'`
  from `apps/teamhub`.
- Do not add an empty-database goose UpTo/DownTo integration test for every
  migration. Prove current behavior on the template clone. Fresh-install
  tests use `//go:build integration_migration_history` and stay off the
  default pull request suite. The baseline installs only into an empty database and
  refuses a database that already holds a TeamHub schema; databases created
  before the baseline are recreated, not upgraded. Later versions append
  normal forward migrations.
- Ordinary tests in the main integration package use `newIntegrationDatabase(t)`;
  independent business packages use `tests/testsupport/database.Suite` and call
  its `Run` from `TestMain`. Each test owns a private clone; never seed or migrate
  a caller-supplied database. Only
  `integration_migration_history` tests may use `newEmptyDatabase`
  or call goose `Up`, `UpTo`, or `DownTo` directly.
- Keep integration coverage for PostgreSQL transactions, locks, constraints,
  migrations, and HTTP boundaries. Test pure validation, normalization, state
  transitions, and stable ID generation in the owning package instead.
- A top-level `TestXxx` must not invoke another top-level `TestYyy`; extract a
  non-Test helper when scenarios share setup or assertions.
- Every default top-level `TestXxx` in `tests/integration` must start with exactly
  one marker: `allowParallelIntegrationTest(t)` (runs beside other tests under
  go test's `-parallel`) or
  `serialIntegrationTest(t, reason)`, where `reason` is one of the
  `serialIntegrationReason` constants (`processEnv`, `processLogger`,
  `suiteMeta`, `wallClockBound`, `subprocess`). The Go layout
  test (`tests/integration/layout`) enforces the marker, the reason set, and the
  forbidden body patterns; it caps neither the parallel count nor the test count
  and does not match test names.
- The suite is plain `go test`; there is no shard planner, timing file, test
  binary artifact, or database prefetch pipeline.
  The control connection pool is sized from the effective `-parallel` value + 2.
- A parallel test owns its database, HTTP server, temporary object storage, and
  provider fakes. Its object root comes from `integrationArtifactRoot(t)`, a
  per-test directory of hard links to the template Skill objects;
  `integrationSkillArtifactRoot()` is only the template source. A top-level test
  stays parallel unless it (1) mutates process-global state: environment
  variables, the default slog logger, `GOMAXPROCS`, or the integration
  database suite and its template inspection; (2) spawns subprocesses whose CPU load or shared resources matter; or (3) asserts a
  wall-clock upper bound that load can break. Criterion (3) keeps only the tests
  whose bound is the behavior under test, marked `wallClockBound`; a receive or
  poll used only as a hang guard uses a 30s window instead. Test names never
  decide concurrency. Lock and activity introspection (`pg_locks`,
  `pg_stat_activity`, `pg_blocking_pids`, `pg_terminate_backend`) is allowed in
  parallel tests only when scoped to the test's own database
  (`database = (SELECT oid FROM pg_database WHERE datname = current_database())`
  for `pg_locks`, `datname = current_database()` for `pg_stat_activity`) or to
  PIDs taken from the test's own pool. Raw `t.Parallel()` calls are forbidden.
- New asynchronous, retried, or periodic TeamHub work runs on River through
  `internal/jobs`. Enqueue with `jobs.InsertTx` in the transaction that commits
  the fact requiring the work, and use River periodic jobs for sweeps.
- Do not add tables or columns for job leases, attempts, retry schedules, or
  outbox delivery, and do not start new polling goroutines in `app.go`.
  Exceptions need sub-second latency or a long-lived connection (realtime/SSE,
  voice, presentation sequence pacing, the River due notifier);
  state the reason in the pull request. SQL that inserts River rows calls
  `notify_river_queue` so the job does not wait for the queue's poll. Such a
  loop is woken on commit and sleeps until its next due time, with a fallback
  of at least one minute; it never polls on a short fixed interval.
- Voice recording timestamps come from a recorder clock distinct from PostgreSQL.
  A recorder is bound to a persisted Capture epoch; normalize a reported start
  earlier than the Capture's clock to that clock before confirming its timeline.
  A missing start stays unconfirmed. Keep audio duration and transcript offsets
  on the confirmed timeline, and enqueue an already-requested Stop when the
  initial recorder becomes known, including after restart reconciliation.
  Every voice job retries a failing step, so give each wait that a person sees
  a terminal that outlasts a dependency outage. After Stop, a failed
  reconciliation of an epoch whose recorder sent its terminal receipt spends
  the epoch's `stop_reconcile_failures` budget with the shared `voiceRetryDelay`
  backoff; an exhausted budget fails the Capture with that epoch so its voice
  session can close. Never fail an epoch whose recorder recently reported active
  writing: it keeps its owed stop. A stopped Capture whose non-terminal recorder
  (`recorder_state IS NULL` or `'active'`) went silent past the silent drain TTL
  (5 minutes) falls back to failing only after normal `ObserveCapture`, HLS
  salvage, and recovery fail to settle (terminal `'available'`/`'failed'`
  recorders keep their settle retry budget so completed audio is never wiped);
  an unconfirmed zero-media `starting` Capture past its startup TTL (60 seconds)
  fails unconditionally, and late staging uploads to `'failed'`/`'available'`
  epochs are rejected. A shutdown or not-yet-due deferral spends nothing.
  Foreground login-session exclusivity (`voice_sessions_active_auth_session_idx`)
  covers only `provisioning`, `connected`, and `reconnecting`; entering
  `closing` releases the foreground slot immediately while keeping the LiveKit
  Room alive (human publisher removed) until any `finalizing` Capture leaves
  LiveKit-dependent drain. Recording lookup and policy queries exclude sessions
  owning a `finalizing` Capture, and `CreateVoiceSession` atomically closes a
  failed initial `provisioning` attempt and detaches a stale/reconnecting or
  finalizing-drain session (including same-Room `chat_live` retries) with no
  `starting`/`recording` Capture; idle `provisioning`/`reconnecting` sessions
  without active recording expire after 2 minutes regardless of failure code,
  and `closing` sessions force-close after 5 minutes measured after no
  `finalizing` Capture remains even if LiveKit remains unreachable.
- A stopped Capture whose recorder saved no audio is not failed outright: its
  epoch fails with `audio_unavailable` and materialization finalizes the
  Capture from its live transcript, without an audio Document, once that
  transcript has speech, kept its integrity and is covered up to its frozen
  end (Stop, or the earlier end of the input track). Completion then writes the
  transcript Document, the completion Message (transcript card only) and Quick
  Notes, and the Meeting Wiki picks it up as any finalized recording. The
  Meetings browser still lists only recordings with audio. Without speech,
  integrity or coverage within the transcript wait, the Capture fails.
- Voice: `TEAMHUB_VOICE_MEDIA` (`on` by default) builds the voice media plane
  over LiveKit; `off`, a missing `LINGER_SECRET_SEED`, or missing ffmpeg keep
  voice off (the last two log `voice.media_unavailable`) without stopping
  TeamHub. When `TEAMHUB_VOICE_TOOLS_BIN` names a pre-reserved absolute tools
  directory, `NewHLSMaterializerWithToolsBin` enables voice media before
  extraction completes and resolves `ffmpeg`/`ffprobe` lazily, preferring
  `TEAMHUB_VOICE_TOOLS_BIN` over system `PATH` (falling back to `PATH` without
  caching until the bundled binaries appear).
  `internal/voicekey` resolves the Soniox and xAI keys at each use, the
  environment key over one saved in the product (`voice_provider_keys`, sealed
  with `TEAMHUB_SECRET_ENCRYPTION_KEY`), so a save applies without a restart
  on every replica. A save wakes the Node Services voice workers best effort.
  Only a save checks a key with its provider, never a use. A Soniox key is
  also probed on the realtime stream (the start request, no audio, five
  seconds at most), and Soniox's HTTP status gives a refusal its code
  (`VOICE_KEY_REJECTED`, `VOICE_KEY_NO_BALANCE`,
  `VOICE_KEY_NO_REALTIME_PERMISSION`, else `VOICE_PROVIDER_UNAVAILABLE`).
  Per-account voice transcription and read-aloud preferences live in
  `voice_settings` (`GET/PUT /v0/tenants/{tenantId}/voice-settings`),
  per-Computer local speech snapshots live in `local_computer_speech_snapshots`
  (`GET/POST /v0/tenants/{tenantId}/local-computers/{computerId}/local-speech`,
  `POST .../local-speech/actions`, and internal
  `POST /v0/agent-runtime/local-computers/local-speech` publishing
  `local-speech` invalidations). Local Kokoro v1.1 selections migrate to v1.0 INT8
  with its default voice. Retired Kokoro v1.1 voices (numeric `zf_NNN`/`zm_NNN`,
  `af_maple`, `af_sol`, `bf_vale`), `zf_xiaoni`, MOSS `Studio-*`, and blocked
  `Trump` voice selections use the model's default even when no model ID was
  saved, while preserving speed, other preferences, and System speech voices.
  Per-Computer local TTS snapshots live in
  `local_computer_tts_snapshots`
  (`GET/POST /v0/tenants/{tenantId}/local-computers/{computerId}/local-tts`,
  `POST .../local-tts/actions`, `POST .../local-tts/synthesize`, and internal
  `POST /v0/agent-runtime/local-computers/local-tts` publishing `local-tts`
  invalidations). `voice_sessions.speech_config` persists the
  resolved `SpeechDispatchConfig` for a session so LiveKit dispatch metadata
  stays identical across reconnects and reconciles. Its `tts` part is set when
  the account's read-aloud engine is `local` and an online Computer
  reports a downloaded TTS model (the selected one, when a model is selected),
  enabling Cascaded Live (`cascaded_live_supported`) only for ready local TTS
  while keeping sessions without an eligible online target free of reply tracks
  or model warmups. Archive transcript
  recovery routes `provider: "local"` sessions back to local ASR (via Node
  Services `/internal/v1/voice/local-asr/transcribe` or `VOICE_LOCAL_ASR_URL`,
  serially on 25 s non-overlapping quiet-cut blocks without requiring a Soniox
  key, yielding 15 s without spending a failure attempt whenever the same
  Computer has a foreground local recording or connected dictation) while cloud
  sessions continue recovering through Soniox. `VoiceMediaPolicy` keeps
  `voice_media_supported` as the unified boolean while adding optional
  `active_speech_provider`, `speech_provider`, `local_speech_enabled`,
  `local_speech_available`, and `local_speech_ready`, and keeps `live_supported`
  and `live_enabled` false whenever local speech is the selected or active
  source so xAI Cloud Live never leaks past a local voice choice.
  `LINGER_LOCAL_SPEECH` (`on`/`off`, on by default) gates local speech: off,
  speech resolution reads
  no Computer and ignores `VOICE_LOCAL_ASR_URL`, a saved `local` preference
  resolves like `auto` (cloud Soniox when a key exists, else no
  transcription), the provider-keys answer carries no local ASR, a settings
  save does not wait on voice workers, the public local speech routes answer
  `LOCAL_SPEECH_SERVICE_UNAVAILABLE`, and the policy reports
  `local_speech_enabled: false` so clients hide every local speech entry.
- Web search: `internal/websearch` runs Agent searches and page reads through
  Tavily, Brave, Firecrawl and You.com with deployment-wide keys in
  `web_search_keys` (sealed with `TEAMHUB_SECRET_ENCRYPTION_KEY`, read at each
  call) and the chosen default in `web_search_settings`. TeamHub calls only the
  providers' fixed API hosts; the CLI reads `direct` pages itself. A search
  without a backend runs the chosen default as if it were named, even when its
  key stopped working; without one it uses the first backend with a usable key,
  else You.com's keyless MCP trial, which TeamHub does not count. A failed call
  never falls back to another backend. MCP calls send the protocol version
  even when the server creates no session, and complete when their matching
  response arrives instead of waiting for the event stream to close.
  `include_quota=false` lists the
  backends without calling any provider. A missing or refused key,
  or the end of the trial, posts a `search_key` card that stores the request.
  A key added from that card replays the request first: a provider 401/403
  leaves the key unsaved and the card open; any other outcome saves it and
  answers the card `configured` with the backend and the call's results or
  error code. Any save answers every other pending card `configured` with the
  saved backend, which the Agent reruns with; saves outside a card use the
  official check (Brave has none and stays unverified until its first call).
  Provider titles and snippets strip HTML with a tokenizer, preserving literal
  comparisons and quoted attribute boundaries. The formatter decodes entities
  once after tokenization and then applies the character limit.
- Local models: `local_computer_model_snapshots` keeps each Computer's latest
  model library snapshot and the last host any snapshot carried; removing the
  Computer deletes the row in the same transaction. Recording a snapshot
  publishes a `local-models` invalidation (id is the Computer ID) to the
  owner's Tenant. Any member of the Computer's Tenant reads the library;
  `used_by` lists active Agents on runtime `pi` on that Computer whose
  `runtime_model` equals the model's `pi_model` exactly (loaded or not), limited to the
  Agents the reader sees in the Agent directory. Only the owner acts
  (`LOCAL_MODEL_ACTION_FORBIDDEN`), and only while the Computer is online by
  the Computers page's 60-second rule (`LOCAL_COMPUTER_OFFLINE`). `POST .../local-models`
  (`refreshLocalComputerModels`) forwards an empty-model `refresh` command through
  the same owner/online gate, while `POST .../local-models/{modelId}/actions` acts on
  one model (`refresh` stays invalid there). A connected Computer that has not
  decided within the action's 30 seconds answers 504
  `LOCAL_MODEL_ACTION_UNCONFIRMED`: it may still act, and the snapshots show
  the outcome. The Computer's refusal codes map to `LocalModelsErrorCode` in
  `internal/app/handlers_local_models.go` (and `LOAD_NO_ROOM` / `MEMORY_INSUFFICIENT`
  map to `LOCAL_MODEL_NO_ROOM` and `BYOK_GATEWAY_FAILED` maps to HTTP 502
  `BYOK_GATEWAY_FAILED` with the Computer's diagnostic message and a `gateway`
  detail entry in `internal/app/handlers_model_source.go`).
- Decoupled localmodels kit updates: `local_computer_kit_update_snapshots`
  keeps each Computer's latest `LocalModelsKitUpdateStatus` (deleted in the
  same transaction when the Computer is removed). Recording a status update
  (`POST /v0/agent-runtime/local-computers/local-models-kit`) publishes a
  `local-models` invalidation with the Computer ID so existing clients refresh
  without new SSE hint kinds. `GET .../local-models/kit-update` returns
  `supported: false` until the Computer reports a status; `POST .../local-models/kit-update/actions`
  (`check`, `apply`, `rollback`, `dismiss`) enforces owner-only access and
  online freshness (`internal/app/handlers_local_models_kit.go`), forwarding
  through `roomagent.LocalModelsKitManagement`.
- Per-model in-place inference engine upgrades (`action: "upgrade_engine"` on
  `POST .../local-models/{modelId}/actions` in
  `internal/app/handlers_local_models.go`): for a loaded model, checks
  `agentregistry.BusyComputerModelAgents` for active Pi Runs targeting that
  model's `pi_model` and returns `409 AGENT_HAS_ACTIVE_RUNS` with busy Agent
  names unless `defer_until_idle: true` (forwarding to the Daemon to wait for
  idle) or `force_terminate: true` (terminating those Runs via
  `TerminateComputerModelWork` before forwarding). `sanitizeLocalModelsSnapshot`
  and `localModelsView` validate and scrub `engine_update` diagnostics and strip
  non-owner error details/paths.
- A Computer's model source lives on the Computer
  (`internal/app/handlers_model_source.go`); TeamHub never stores a BYOK key.
  On direct-Pi Computers (`ModelSourceStatus.direct_pi == true`), BYOK and
  local model switches target `pi` Agents plus any legacy BYOK sentinel Agents
  (`localmodels-byok` / `*/localmodels-byok`) via `OnlyRuntimeType: "pi"` in
  `agentregistry.SwitchComputerRuntime` and `BusyComputerAgents`, leaving
  external subscription Agents (`codex`, `claude`, `antigravity`) untouched
  even while they have running work; legacy Daemons without `direct_pi` retain
  previous unscoped switching semantics.
  A switch checks for running work on targeted Agents, runs `apply` on the
  Computer, then moves the owner's targeted Agents on it in one transaction
  (`agentregistry.SwitchComputerRuntime`). Both `apply` and the Agent switch run
  under a context detached from the HTTP client's cancellation (bounded by
  `modelSourceApplyLifetime`, 190 s) so navigating away mid-switch cannot leave
  the Computer switched while TeamHub Agents remain on the old Runtime model.
  TeamHub rejects invalid `apply` statuses (empty `runtime_model` or mismatched
  `mode`) before updating Agents. Work found before `apply` refuses the switch
  with `AGENT_HAS_ACTIVE_RUNS` unless the owner sent `force_terminate`; work
  that starts during `apply` keeps only its Agent behind, answered with the same
  code after the others moved. Allowlisted BYOK endpoint refusals and
  `BYOK_GATEWAY_FAILED` forward Computer messages scrubbed of credentials, URL
  query strings/userinfo, and user-home paths (`safeComputerMessage`), unmapped
  refusals return generic `MODEL_SOURCE_FAILED` (HTTP 502), and timeouts,
  `MODEL_SOURCE_EXPIRED`, or client disconnects return `MODEL_SOURCE_UNCONFIRMED`
  (HTTP 504).
- Mobile Gateway (`internal/mobilegateway`) runs whenever `LINGER_SECRET_SEED`
  supplies a static key secret (without one, pairing and relay endpoints answer
  `503 MOBILE_UNAVAILABLE`). It keeps one Relay control link per
  enabled node in `mobile_relay_nodes` (`internal/mobilerelay`): the official
  nodes TeamHub adds at start, a node `TEAMHUB_MOBILE_RELAY_URL` adds, and
  custom nodes from `/v0/mobile/relays`, gated deployment-wide by the persisted
  `mobile_relay_settings.enabled` master switch (`PATCH /v0/mobile/relays`).
  After any list or master-switch change call `syncMobileRelays`, which hands
  the enabled nodes (or an empty list when the master switch is off) to
  `Gateway.SetRelays`; unchanged links stay up. `TEAMHUB_MOBILE_RELAY_URL` set
  empty keeps no Relay link. docs/mobile.md and docs/adr/0005 describe the
  protocol.
- Permission cards store the owner selected from the Computer's status before
  creation. Embedded Computer Use cards target Linger. Cards settle on grants
  for their stored subject. The request response returns the permission groups
  used to select that subject. CLI `--wait` checks the same Computer and
  subject throughout polling.
- Per-app macOS Computer Use runtime permission cards (`internal/permissionreview`,
  `internal/typedcard`) support three approval scopes: `once` (single-use per
  `ComputerActionDigest`), `task` (covers all Runs of an `alter_ego` Task, or in
  a Meta Room is atomically bound on first use to one Run via
  `ClaimRuntimeComputerTaskApproval` so an approval decided after the asking Run
  ends covers the resumed Run without leaking to later unrelated Runs), and
  `always` (persisted in `local_computer_app_grants` after verifying Computer
  ownership in `local_computers`). Computer owners inspect and revoke active
  persistent app grants via
  `GET /v0/tenants/{tenantId}/local-computers/{computerId}/app-grants` and
  `DELETE /v0/tenants/{tenantId}/local-computers/{computerId}/app-grants/{grantId}`
  (`internal/app/handlers_local_computer_app_grants.go`,
  `internal/typedcard/local_computer_app_grants.go`).
- Delegated Connected App grants (`external_connection_agent_grants.write_policy`)
  enforce a 3-tier confirmation model (`internal/agentconnectedapps/access.go`):
  known reads (`readTools`, Composio `readOnlyHint` without destructive
  hints/verbs, and read-only Linear GraphQL queries) run immediately, and safe
  preparatory writes (`directWriteTools`) run unless `write_policy` is
  `always_ask`; rememberable workspace writes (`workspaceWriteTools`) follow
  `write_policy` (`auto` posts a card with `can_remember: true`, `always_allow`
  runs immediately, `always_ask` posts without remember); strict actions
  (`strictConfirmTools`, destructive hints/verbs, and all unlisted tools) always
  require confirmation with `can_remember: false`. Approving a rememberable
  `connector_write` card with `remember: true` updates `write_policy` to
  `always_allow` atomically via `SetAgentConnectionWritePolicyInTx`.
- Do not add write-only audit, event, or provenance tables. A new audit table
  needs a named product or compliance reader in the same pull request.
- V2 upgrade write fence: when `TEAMHUB_WRITE_FENCE_FILE` is configured and the
  file exists on disk, TeamHub rejects non-health mutating HTTP requests with
  `503 Service Unavailable`, error code `service_upgrading`, and a `Retry-After`
  header, and defers River background workers until the fence file is cleared so
  pre-commit rollbacks can restore a consistent database snapshot with zero
  lost writes.
- Temporary legacy Personal Profile timeline backfill
  (`internal/personalprofile/timeline_backfill.go`) runs a 10-minute sweep over
  online Another Me owners whose current revision has untyped timeline entries
  (excluding human-edited `human-edit-v1` revisions), classifies each entry by
  immutable input index (`keep`/`remove`/`defer`), reconstructs kept entries
  verbatim in Go, and publishes via revision CAS without enqueueing a new
  `personal_profile.memory_sync` job.
- Dual-channel Personal Profile activity sync
  (`internal/personalprofile/activity_sync.go`) runs a 10-minute sweep over
  online Another Me owners (including chat-only owners who have no Profile
  Revision yet once they have at least one `daily`/`weekly`/`rollback`
  `user_memory_revisions` row) with either unsynced `user_memory_revisions`
  (computing the exact net non-profile diff between
  `personal_profile_activity_sync_state.synced_memory_version` and the latest
  `sections` snapshot while subtracting intervening `source = 'profile'`
  transitions so large revisions never drop tail edits, unrelated profile
  syncs preserve pending daily edits, and partial/cross-page rollbacks stay
  accurate) or, for owners with an existing Profile Revision, accumulated
  substantive Human-authored `public.messages` (trimmed UTF-8 length `>= 24`
  bytes, routine threshold `>= 25` messages and `>= 2400` capped bytes, or
  weekly floor `>= 10` messages and `>= 1200` bytes in `(synced_style_at,
newest_at]`, sampled newest first up to `600` bytes/message and `16 KiB`
  total). It merges incremental changes via `KindProfile` structured output
  with deterministic Go preservation guards (preserving `name`, `background`,
  and `preferences` on style-only runs, preserving `writing_style` when no
  Human messages were sampled, and rejecting compaction that drops verified
  `background.timeline` entries without correction evidence) and a compaction
  budget (`target_bytes` `10 KiB`, `max_bytes` `12 KiB`, `<= 3` points per
  non-background module, and empty `background.points`; existing larger
  manual/imported Profiles may shrink or stay within their baseline size). It
  allows partial Profiles (at least one non-empty module; empty modules are
  omitted in rendered Markdown and on the Web Profile page, while the Agent
  full-replace JSON API still requires all five module keys explicitly),
  publishes with `ActivitySyncPromptVersion` (`activity-sync-v1`) and
  `syncMemory = false`, persists durable watermarks in
  `personal_profile_activity_sync_state` even on cold-start `changed = false`
  or name-only seed runs, and advances
  `user_memory_revisions.base_profile_revision_id` under CAS when `memory.md`
  either already points at `baseRevisionID` or lags behind only via earlier
  `activity-sync-v1` revisions (never swallowing pending human edits or Profile
  generations).
- Runtime presentation event reads include the Room ID of a bound output
  Message. An Agent can publish into the Run's Room, its parent, or a Thread
  in the same collaboration Room.
- Same-Run duplicate visible message guard (`internal/messagecreation/duplicate.go`):
  for an Agent send whose `X-TeamHub-Run-Id` resolves to an active `running`
  Local Run in the target collaboration Room (`POST /api/agent/v1/messages/commit`,
  `/api/agent/v1/direct-messages`, and `/api/agent/v1/presentation-sequences`),
  TeamHub acquires a per-`(run_id, room_id)` advisory transaction lock
  (`LockRunMessageDedup`) at transaction start before any `FOR SHARE`/`FOR UPDATE`
  row locks, then after exact idempotency replay checks rejects a new
  invocation whose normalized visible text, mentions, card metadata, and
  resource fingerprints (including native-imported Markdown source versions)
  match an earlier visible conversation Message or pending presentation bubble
  in that same Run and Inbox (including Thread vs parent Room separation) with
  `409 Conflict`, code `duplicate_message`, and optional
  `details.existing_message_id`. Different Runs, different Rooms/Inboxes,
  distinct reply targets, distinct text, or attachment/document/fragment
  differences are not rejected.
