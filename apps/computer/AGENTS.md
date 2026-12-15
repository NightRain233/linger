# Local Computer Conventions

## Boundary

- This directory owns the resident Local Computer Daemon, its local control
  CLI, outbound Runner Gateway transport, workspace grants, provider process
  supervision, and Runtime execution.
- The Go implementation under `local-daemon/` is the only Local Computer
  Daemon and Runtime execution implementation, and `local-daemon/cmd/linger-computer`
  is the control CLI the release bundle ships as `cli/linger-computer`. The bundled Node runs only the `teamhub` CLI, the managed
  Computer tools, and the bundled Pi runtime.
- The Desktop app (`apps/desktop`) ships the same Daemon and runs it as its
  child. A `desktop` config section selects Desktop mode: no
  self-update, shutdown when stdin closes, status lines on stdout, and the
  app's TeamHub CLI directory.
- It consumes generated Runner Gateway contracts and shared Runtime packages.
  It must not import another `apps/*` source tree or own TeamHub records, Agent
  orchestration, model selection, or Room callback behavior.
- Provider activity Input publishes up to three display steps. Each structured
  `status_actions` entry identifies the action and optionally names a redacted
  target or a count. The Daemon also publishes the English `status_steps`
  used by older clients. These fields and explicit `status_title` are written
  before other Input fields within the existing 4,000-rune limit.
  A web search that learns its query or URL at completion publishes it from
  structured tool input. Successful search results stay out of public Activity.
- The provider projection owns the 1.5-second deadline for each unresolved
  reasoning title, including individual Codex summary parts. Only a redacted,
  capped title enters Room status. A streamed tool block opens a separate
  `phase-` activity until execution or abandonment. Only execution emits
  `tool.called` and classifies Room message delivery from complete arguments.
  Pi can bind a finalized tool call to a single unindexed, unidentified block
  when their known tool names agree.
- Visible answer chunks start a cancellable 400 ms Typing delay. Claude assistant frames own
  reply text and token accounting. Codex publishes text when its message item
  completes. Claude child streams can update their parent delegation and report
  separate usage.
  A Pi steer remains admissible until prompt settlement and requires its input echo.
- The operation projects provider waits, compaction, and remote permission and
  stop checks as paired activities. Local permission decisions skip review
  activities. A stopped Pi response closes its wait or typing phase with the
  response outcome and still reports usage. Pi tool progress leaves model
  timing anchored to the last tool result and first assistant delta.
  Run teardown closes phases with a delivered start and retries their undelivered finishes.
- A Run admitted with `prestart_runtime_stages` can publish queued model retry
  and context compaction stages before its native turn starts. Delivery to a
  connection without the feature uses working status at the retained sequence.
  An unsuccessful startup compaction retains its verdict until native handoff,
  where the Daemon publishes its recovery activity and outcome.
- It executes the local-model library actions a Computer owner chose
  (download, cancel, load, unload, remove, refresh) through the installer's
  `localmodels` tool, and is the sole owner of localmodels stop and startup
  restore (`internal/localmodels/lifecycle_stop.go`,
  `internal/localmodels/lifecycle_restore.go`):
  - On stop (`Library.StopAll`, exposed via owner-only `POST /localmodels/stop`,
    optional `{"stop_localmodels": true}` on `POST /shutdown`, and stateless
    `linger-computer-daemon localmodels stop`), the Daemon records active LLM
    models into `<home>/runtime/localmodels/resume-models.json` atomically,
    stops Speech and TTS sidecars via direct loopback HTTP `POST /v1/{speech,tts}/shutdown`
    when runtime metadata exists, prefers `stack down --all --json` /
    `library unload --all --json` with automatic fallback on older kits, and
    clears in-memory snapshots.
  - Headless `linger-computer daemon stop` and self-updates default to
    `stop_localmodels: false` (keeping loaded models warm); pass `--stop-models`
    to unload them. Desktop `before-quit` explicitly stops local models before
    terminating the Daemon.
  - On startup (`Library.StartStartupRestore`), the Daemon waits read-only for
    any existing legacy `operation.sqlite` (`installer_lock.go`, never creating
    it), reuses already-healthy engines without reloading, restores models from
    `resume-models.json` or stale on-disk `loaded` records while respecting an
    explicit empty `resume-models.json` (Standby), clears `resume-models.json`
    atomically, and republishes snapshots and Pi catalog in-place with zero
    Daemon restart.
  - `linger-computer-daemon model-source apply` is the sole atomic writer of
    `model-source.json`, accepting `--claude-path`, `--codex-path`, `--pi-path`,
    `--antigravity-path`, and `--bundled-pi-path` to filter and persist
    non-harness `runtime_paths`.
    Explicit BYOK `concurrency` (`1..32`) and private llama.cpp `/props`
    `probed_slots` (`1..32`) are persisted in `byok.json`, reported on
    `ByokSummary` (manual `concurrency` only) and Pi `RuntimeModel`
    (effective manual or probed slot count) when `runner.welcome`'s
    `service_features` declares `byok_concurrency`, and stripped from
    `runner.hello` and for older Agent Services that do not advertise the
    feature.
  - Loaded PolyStrata models get their serving concurrency on the same status
    refresh from loopback `GET /v1/status`, with `GET /props` as a fallback
    within the same 300 ms HTTP budget. The Daemon uses the deployment's
    bearer key when present and caches the lookup for the loaded endpoint and
    configuration. A valid slot count takes precedence over the discrete GPU
    cap and effective posture. Unavailable slot metadata falls back to the
    hardware cap, effective posture, and generation probe rules. Only a
    pending generation probe overlays the loaded row as `loading` with
    `concurrency_probing: true`.
  - Signed `localmodels` kit resolution and component updater
    (`internal/localmodels/kit_manifest.go`, `kit_active.go`, `tool_handle.go`,
    `kit_unpack.go`, `kit_smoke.go`, `kit_updater.go`): on startup (and in
    stateless `localmodels`, `model-source`, and `setup-*` CLI paths), the
    Daemon verifies any `<toolsRoot>/active.json` record
    (`linger.localmodels-active/v1`) fail-closed against the pinned Ed25519
    `keyId` registry, Schema v2 compatibility gates (`cliContract` major `3` or
    `4`, `archiveLayout` `npm-package-v1` or dual-layer `npm-package-v2` with
    content-addressed shared Python runtime under `<toolsRoot>/python/<sha256>`,
    `LINGER_APP_VERSION` vs `min/maxLingerVersion`,
    `minDaemonVersion`, `maxCatalogModels`, required disk/HTTP contracts,
    managed runtime baselines), and non-symlink `<toolsRoot>/<sha256>/tool.json`
    (plus `<toolsRoot>/python/<runtimeSha256>/runtime.json` for v2)
    integrity, activating it when newer than the bundled baseline and retiring
    stale or incompatible records on startup while leaving
    `LINGER_LOCALMODELS_DEV_*` untouched. `Library`, `ModelSource`,
    `SpeechLibrary`, and `TtsLibrary` share one lock-free atomic `ToolHandle` so
    in-process kit swaps bump the tool generation, automatically invalidate
    cached Speech/TTS support probes and TTS voice lists, and asynchronously
    refresh wired `SpeechLibrary`/`TtsLibrary` publishers without restarting the
    Daemon. `KitUpdater` performs silent background metadata-only checks (90 s
    initial delay plus bounded jitter, 6 h interval; disabled under
    `LINGER_LOCALMODELS_DEV_*`) against signed channel feeds (probing
    `channels/v4/<ch>/` first, falling back to root `channels/<ch>/` only when
    v4 is absent or ineligible for non-kill-switch reasons such as partial
    rollout exclusion or a higher version floor — never bypassing an explicit
    `rollout.percent == 0` kill-switch or a locally rejected version in
    `rejected.json` — and going straight to region-ordered npm dist-tag
    fallback on transport/5xx errors; optional `LINGER_LOCALMODELS_KIT_FEED_URL`
    overrides
    the default feed URL), never auto-downloading or auto-applying without an
    explicit trigger. On apply, it reuses any already-verified shared Python
    runtime for `npm-package-v2` kits (downloading only the thin kit on cache
    hit) or downloads via region-ordered mirrors over
    `netguard`-hardened HTTPS with exact SHA-256 verification, unpacks safely
    with POSIX `0700`/`0600` permissions (Windows owner-only private ACLs) and
    PEP 552 `.pyc` source mtime preservation, runs isolated pre-activation smoke
    checks (`capabilities --json`, `library status --json` validated through
    `mapStatusWithSpecs` with non-nil host metadata and rejection of total
    model-row wipeouts, plus `speech status --json` / `tts status --json` when
    declared in `capabilities`), waits only for
    active CLI download/load/unload jobs (`ActiveJobCount`) without disturbing
    active LLM inference leases, persists the verified bundled baseline in
    `<toolsRoot>/bundled.json` (`linger.localmodels-bundled/v1`) before the
    first bundled-to-active swap so restarts, rollbacks, incompatible/corrupt
    `active.json` retirements, and kit GC never lose the baseline, atomically
    updates `active.json` and `computer.json`
    (`computerconfig.UpdateLocalModelsTool`), runs
    `kit migrate --base-dir <dir> --json` against the candidate kit before
    exposing it on `ToolHandle`, and validates a single live `library status`
    under `Library.refreshMu` before swapping `ToolHandle` and committing Pi
    state (so total row-mapping failures, literal empty catalogs on previously
    populated libraries, or concurrent refreshes never mutate Pi `models.json`
    or `pi-catalog.json` or spawn duplicate status calls inside the verify
    timeout) — rolling back automatically to the prior kit and recording
    `<version>:<sha256>` in `rejected.json` on confirmed `kit migrate` failure
    (non-zero exit, timeout, `ok: false`, or non-empty `errors`) or live
    verification failure (including a previously populated library silently
    dropping to 0 models or a cold library dropping all raw model rows), while
    preserving active LLM inference leases and
    aborting/restoring cleanly without blacklisting when `StopAll` or
    cancellation interrupts activation. The
    owner-only control socket exposes `GET /localmodels/kit-update` and
    `POST /localmodels/kit-update` (`check`, `apply`, `rollback`, `dismiss`),
    and `linger-computer-daemon localmodels update` delegates to a live Daemon
    when reachable or runs standalone when offline. Over the Runner Gateway
    (`internal/daemon/local_models_kit.go`), the Daemon publishes sanitized
    `runner.local_models_kit` status frames (on welcome, immediately on state
    changes, and throttled every 1.5s while downloading) and handles
    owner-verified `execute` `local_models_kit` commands only after
    `runner.welcome.service_features` names `local_models_kit_update`, and
    includes installed per-engine runtime versions (`current_engines`, read
    from verified `active.json` manifest engines or passively from
    `<moduleDir>/localmodels/engine-families.json` / `catalog.json` +
    `engines*.json` locks via `kit_engines.go`) only when
    `local_models_kit_current_engines` is advertised.
  - In-place inference engine upgrades (`internal/localmodels/library_engine_upgrade.go`,
    `status.go`, `tool_version.go`): parses optional per-model `installed_engine`,
    `target_engine`, and `engine_update` drift fields from `library status --json`
    (stripping `engine_update` and downgrading `ENGINE_UPGRADE_UNSUPPORTED` /
    `MODEL_BUSY` refusals unless `runner.welcome.service_features` names
    `local_models_engine_upgrade`), gates `ActionUpgradeEngine` on kit capability
    (`engineUpgrade` in `tool.json` / `compatibility.json` or `cliContract >= 3.2`,
    refusing older kits with `ENGINE_UPGRADE_UNSUPPORTED`), runs two-phase
    `localmodels library upgrade --model <id> --stage-only` followed by an atomic
    `activeLeases` re-check before swapping loaded models (or single-phase swap
    for `idle` models and `force_terminate: true`), overlays live `staging` /
    `waiting_for_idle` / `restarting` state while advancing `observed_at` and
    preserving `model.State = "loaded"`, defers loaded-model swaps when
    `activeLeases > 0` either initially (`defer_until_idle`) or if a Run arrives
    during staging (launching automatically when the final `AcquireUse` lease
    releases, and allowing `cancel` to clear a queued deferral), holds
    `EnsureLoaded` during the `restarting` swap phase, invalidates
    `concurrency_probe` and `prefix_warmup` caches, unconditionally calls
    `Refresh` and `runtimeChanged()` on completion, and preserves
    `model.State = "loaded"` with `upgrade_state = "rolled_back"` on automatic
    rollback (clearing stale notices whenever `engine_update` is absent or no
    longer available).
  - Stateless `linger-computer-daemon localmodels setup-inspect`,
    `setup-check`, and `prepare` serve pre-enrollment setup. `setup-inspect`
    prefers one `setup inspect --include-models` fork and falls back to
    `setup inspect` plus `library status` plus `stack hardware` on older kits.
    `prepare` downloads and loads under the offline lifecycle lock, waits
    read-only on a pre-existing `operation.sqlite`, never creates that file,
    and refuses with `DAEMON_OWNS_STATE` when `GET /localmodels/owner` reports
    that a live Daemon owns the same state directory. Model-source writes stay
    on `model-source apply`.
  - Otherwise it never chooses a model on its own: it loads only the downloaded
    model a Run names, never downloads a model, and never unloads another one to
    make room. Fit, placement and recommendation come from `localmodels`.
- When `runner.welcome`'s `service_features` includes `local_voice_asr` (the
  Agent Service names it only while `LINGER_LOCAL_SPEECH` is on), it
  runs the parallel `localmodels speech` catalog and sidecar bridge
  (`internal/localmodels/speech.go`, `internal/daemon/local_speech.go`):
  reporting sanitized `runner.local_speech` snapshots (never sending `base_url`
  or `key_file` over the wire), handling `execute:local_speech_action`, and
  relaying `execute:local_asr_transcribe` to the local loopback speech sidecar.
  A download or load is answered once the kit prints its first line; one that
  misses the answer deadline keeps running and is still supervised by tailing
  its JSONL event file directly into the cached snapshot (throttled updates
  with zero mid-flight `status` polls, followed by one final reconciliation
  `Refresh` on process exit). Download progress across LLM, Speech, TTS, and
  engine-upgrade staging is merged monotonically in the Daemon (holding
  high-water bytes and download source across multi-file verification steps,
  throttling mid-download step flips, propagating `bytes_per_second: 0` once
  done bytes stop advancing for the stall grace window so stalls reach TeamHub
  and Web, preserving byte-bearing future progress phases under wire step
  `"download"`, capturing non-JSON job stderr lines in a bounded redacted ring
  buffer with rate-limited `local_models.job_stderr` logs, and preserving active
  supervised download progress across concurrent `Refresh` and `phaseStarted`
  snapshots). `Tool`
  invocations strip inherited `SIMPLEX_REGION` and `SIMPLEX_REGION_FILE` and
  pass only `SIMPLEX_REGION` (`cn` or `global` for an explicit env or a
  `method: "user"` preference in Linger's private `<home>/installer/region.json`
  or legacy `<home>/runtime/region.json`, otherwise `"auto"`), never setting
  `SIMPLEX_REGION_FILE` so `localmodels` exclusively owns
  `$LOCALMODELS_STATE/region.json`. `KitUpdater`, `SearchCustomHub`, and
  `download_source` commands read Linger's private `<home>/installer/region.json`
  (`linger.installer-region/v1` / `simplex.region/v1`; `user` does not expire,
  `probe` lasts 6 hours and `fallback` 1 hour) plus legacy
  `<home>/runtime/region.json` only for `method: "user"` (cleared on `set` /
  `auto` convergence) and never mutate `$LOCALMODELS_STATE/region.json`. All
  `internal/localmodels` decoders (CLI JSON/JSONL, `runtime-index.json`,
  `library/models/*.json`, `{library,speech,tts}/jobs/*.json`,
  `{speech,tts}/runtime.json`, `tool.json`, and `region.json`) enforce 2×2
  version-skew compatibility (`Old Linger + New kit` and `New Linger + Old kit`):
  single-writer ownership (no shared multi-writer files with `localmodels`),
  additive-only schemas that accept minimal older payloads missing optional
  fields and newer payloads with extra unknown fields, and fail-closed read-only
  disk fast paths that fall back to authoritative Python CLI `Refresh` on
  unknown schema versions or parse errors. `SpeechLibrary` serializes `load`,
  `unload`,
  `configure`, and sidecar startup (`ensureSidecar`), terminates any superseded
  in-flight `load` subprocess, and unloads a previously loaded distinct model
  before loading the next one so switching speech models does not spawn
  duplicate sidecars. When a live Speech or TTS sidecar is reachable over direct
  loopback HTTP (`sidecar_http.go`, discovered from
  `$LOCALMODELS_STATE/runtime-index.json` with fallback to
  `<state>/{speech,tts}/runtime.json` and owner-only `api-key`, enforcing
  fail-closed loopback-only URL validation, `Proxy: nil`, redirect refusal, and
  Bearer auth), `configure`, `unload`, `ShutdownSidecar`, live runtime
  refreshes, and adopted `loading` polls talk directly to the sidecar's
  `/health` and `/v1/{speech,tts}/{status,config,unload,shutdown}` endpoints
  with zero Python forks while preserving full catalog rows and TTS
  `voicesCache`, falling back transparently to the Python CLI when the sidecar
  is stopped, unreachable, or returns an unsupported status code
  (`404`/`405`/`501`/non-JSON). Adopted Speech and TTS downloads read
  `$LOCALMODELS_STATE/{speech,tts}/jobs/*.json` with OS PID identity
  verification (`job_disk.go`) at zero Python forks until the job finishes or
  exits, then run one authoritative `Refresh`.
  A runtime in state `error` has its detail (the kit's `runtime.error`, else a
  generic `RUNTIME_ERROR`) copied onto the active or configured model's
  `error` without changing that model's state, and the first sidecar
  transcription failure of a streak (start failure or 5xx) and the next
  success each publish a fresh snapshot, so Settings shows the failure within
  seconds. If the installed `localmodels` build does not yet support `speech`, it
  reports `available: false` (`SPEECH_UNSUPPORTED`) without affecting LLM
  `local_models`. On Windows it runs `localmodels speech` commands with
  temporary-file output and a private `speech-preload/sitecustomize.py` (plus a
  venv `.pth` when `frontends/speech-sv` exists) so Electron's inherited
  `PreferSystem32Images` policy does not load the older inbox
  `System32\onnxruntime.dll` ahead of `sherpa-onnx`, and sends loopback
  sidecar HTTP requests directly without any ambient proxy.
- When `runner.welcome`'s `service_features` includes `local_voice_tts` (named
  only for Daemons `>= 0.73.0` while `LINGER_LOCAL_SPEECH` is on), it runs the
  parallel `localmodels tts` catalog and loopback synthesis bridge
  (`internal/localmodels/tts.go`, `internal/daemon/local_tts.go`): reporting
  sanitized `runner.local_tts` snapshots (never sending `base_url` or
  `key_file`), handling `execute:local_tts_action`, relaying
  `execute:local_tts_synthesize` (batch WAV), and (from 0.74.0, the first
  release that decodes them) streaming raw mono PCM16 chunks over
  `execute:local_tts_stream` / `local_tts.stream_chunk` /
  `cancel:local_tts_stream` to the loopback `/v1/audio/speech` sidecar
  without logging synthesis input text or instructions. Older `localmodels`
  kits lacking the `tts` subcommand degrade gracefully to `TTS_UNSUPPORTED`.

## Structure

- `local-daemon/` is a Go module. Its `internal/daemon` owns the daemon
  lifecycle; `internal/process`, `internal/provider`, and `internal/workspace`
  contain local execution mechanics; `internal/linger` contains Linger
  transport, identity, process-instance lease, Registration, Context, Local MCP
  Relay, and Local Skill adapters.
- `internal/computercli` implements the control commands over
  `internal/computerconfig` (the config parser and process environment shared
  with the Daemon), `internal/platform/privatefs`, `internal/provider`
  discovery, and `internal/linger/control` (control client and the Daemon
  owner record). It never re-implements a Daemon mechanism.
- `runtime login <type>` opens an installed Runtime on the caller's terminal so
  the user can sign in to it. It reuses the Daemon's discovery, Runtime
  environment and launcher handling, so the user signs in to the process the
  Daemon starts; only `process.PrepareForeground` skips the hidden window.
- Native provider clients live in `internal/provider/native`; process-tree
  helpers live in `internal/process`; runtime-home helpers live in
  `internal/workspace`. Keep tests next to their implementation.
- Context refresh publishes validated input files atomically into a stable
  workspace and never deletes local writable output or a running provider's cwd.
  Every Ensure also creates whichever files of the Context's own `agent/`
  package project (`pyproject.toml` for uv, `package.json` for npm) are
  missing and never replaces one the Agent changed.

- `cmd/linger-computer-launcher` is the stable Windows command: as
  `linger-computer-<environment>.exe` it runs the active bundle's CLI, and as
  `cli/teamhub.exe` the bundled Node TeamHub CLI. `cmd/linger-pi-launcher` is
  the minimal Windows native launcher shipped as `cli/computer-tools/bin/pi.exe`
  that starts the bundled Pi runtime on the sibling bundled Node inside a
  kill-on-close Job Object. `cmd/linger-teamhub-launcher` is the Windows native
  launcher Desktop ships as `dist/teamhub-cli/teamhub.exe`; it runs `teamhub.js`
  on the Desktop bundled Node (or `Linger.exe` with `ELECTRON_RUN_AS_NODE=1`,
  falling back to `LINGER_NODE` or `node` on `PATH` from source) inside a
  kill-on-close Job Object without routing arguments through `cmd.exe`. Both
  `cmd/linger-computer-launcher` and `cmd/linger-teamhub-launcher` also expose
  an internal `--linger-internal-protect-windows-dirs` mode (stdin/stdout JSON
  protocol `linger-win-private-v1`) that delegates directly to
  `internal/platform/privatefs.ValidateOrRepair` so `apps/teamhub-cli` can
  protect Windows private directories without spawning PowerShell. The
  Daemon's Windows-only `platform` subcommand (including persistent NDJSON
  `platform --worker` mode) serves the Windows installer helper (owner-only
  files, `validate-private-path`, `process-snapshot`, process identity, and
  owned-process cleanup) and `apps/teamhub-cli`'s secondary `validate-private-path`
  fallback when `LINGER_COMPUTER_DAEMON` is configured; its Windows-only
  `apply-windows-update <config-json>`
  subcommand (`internal/platform/winupdate`) serves Desktop background
  self-updates by moving its cwd to the config file's folder (Windows
  refuses to rename a directory that is any process's cwd), waiting for the
  exiting Desktop PID, preserving
  `Uninstall Linger.exe` and `resources\stops-services`, swapping `installDir`
  atomically with bounded retries and rollback, updating HKCU `DisplayVersion`
  when `InstallLocation` matches, removing the empty `.Linger-update-*`
  wrapper, and relaunching `Linger.exe` detached with that same folder as
  its cwd; nothing else calls either.
- Chrome invokes `linger-computer-daemon native-messaging` (or the sibling
  `linger-computer native-messaging` launcher) as the Native Messaging host
  `com.heylinger.computer`. Each running Daemon registers its control socket
  and computer identity under `~/.linger/browser-native-hosts/` (using
  `USERPROFILE` on Windows) and writes Chrome's `NativeMessagingHosts`
  manifest (and HKCU registry key on Windows) so multiple local Daemons share
  one Native Messaging host registration.
- `scripts/` builds the development bundle, and `tests/` holds the Vitest
  checks of the bundle tools and the Runner Gateway wire against the Go
  Daemon. Do not add a second Runtime detector, Runtime executor, Gateway
  client, operation ledger, or daemon entrypoint outside `local-daemon/`.
- Add grant, runner-supervision, and other CLI feature directories only when
  their behavior and colocated tests are implemented.
- Keep process entrypoints thin over owning modules. Do not add nested
  export-only barrels.
- Do not use `host`, `runtime host`, or `local host` as names for the Go
  process; use `local-daemon` or Local Computer Daemon.

## Runtime And Safety

- Antigravity publishes non-terminal tool updates as redacted progress on the
  open activity. The adapter caps detail at 200 Unicode characters and skips
  empty and repeated detail. Terminal updates finish the activity once.
  While streaming, Antigravity retries native turn linking when the transcript
  size changes and checks again at completion. Antigravity and Pi parse only
  entries appended since the turn began when writing these links.
- On Windows an npm-launched Runtime starts on the Node the bundle ships in
  `runtime/bin`, so an engine requirement a Runtime declares is independent of
  the Node installed on the machine; the machine's `PATH` stays the user's.
- Background model calls (`execute` `model_invoke`) follow the same model as
  Agent Runs when the Agent Service supplies `model` (Computer `0.62.0` or
  later), passing it explicitly to Codex (`-m` / `--config model=...` and
  resident `CodexModelSessions` reuse), Claude (`--model`, `--system-prompt-file`
  for non-workspace calls, and resident headless `ClaudeModelSessions` reuse for
  streaming/multi-turn `SessionKey` calls),
  Pi (`--model`, keeping `--system-prompt` purely static, injecting
  `response_format: json_schema` via `before_provider_request` for managed local
  `llama.cpp` models, managed local `PolyStrata` deployments whose cached
  `/v1/status` advertises `structured_output.constrained_decoding: true`
  (requiring `stream_buffered: false` when `stream_deltas: true`, failing closed
  when omitted or unprobed), and probed `openai-chat` BYOK endpoints (including
  private `PolyStrata` endpoints synced bidirectionally from `/v1/status`) that
  enforce it — restricting streaming `stream_deltas: true` calls to endpoints
  verified as non-buffered (`supported_streaming` or `stream_buffered: false`)
  so buffered servers keep low-TTFT token streaming, promoting
  `reasoning_effort: "none"` to `"low"` on streaming `stream_deltas: true`
  `openai-chat` BYOK endpoints verified as `reasoning_effort_none` so compact
  reasoning stays out of visible content and preserves silent tool-chaining
  rules, disabling thinking (`"none"`) on non-streaming `structured` calls where
  native `json_schema` is active against probed llama.cpp or `PolyStrata`
  thinking endpoints (`reasoning_effort_none` or `qwen_chat_template`, gated on
  `"off"`/`"none"` being permitted in `Efforts` for managed local models;
  `PolyStrata` specs derive `ThinkingControl` from `/v1/status` with a
  `reasoning_effort_none` fallback rather than probing `/props`) while leaving
  cloud BYOK endpoints untouched, and falling back once to stateless
  prompt-level schema instructions (`PiNativeJSONSchema: false`, cleared
  `SessionKey`) if a non-streaming call or a Turn-1 (`ExpectedSessionInstanceID == ""`)
  streaming call fails before emitting any delta (never retrying after a delta
  is emitted or on delta turns bound to an existing resident session) —
  keeping prompt-level schema instructions for unprobed/non-constrained
  `PolyStrata`, `mlx`, non-schema, and streaming-buffered calls, and resident
  `PiModelSessions` reuse over `pi --mode rpc --no-session --no-tools` for
  streaming/multi-turn `SessionKey`-scoped calls), and
  Antigravity (isolated headless `agy`
  `--input-format text|stream-json --output-format stream-json` with native
  `--json-schema`, `--gemini_dir`, a `PreToolUse` hook denying all tools except
  `finish`, and resident `AntigravityModelSessions` reuse for streaming/multi-turn
  `SessionKey`-scoped structured or text calls), normalizing reasoning effort against that model,
  sharing a stable empty working directory across non-workspace calls, and
  calling `ensureLocalModel` for Pi library models on demand.
- For legacy callers that omit `model`, a Pi background model call runs on
  whatever model Pi's profile selects by default (refused when no library model
  is loaded), and a Codex call runs the model its `config.toml` selects or the
  signed-in account's catalog default when `config.toml` names none. A call the
  provider rejects with `model_not_found` is reported as
  `runtime_incompatible`, not as a transient failure.
- Codex turn cleanup keeps receiving a process's notifications after its
  Operation detaches, so a retried stop sees the turn complete. After an
  invalid-request interrupt rejection the Daemon also accepts an idle status on
  the same thread. Terminal cleanup and process exit checks still apply.
- On `thread/resume`, the Daemon compares the resumed thread's `modelProvider`
  (or the provider previously recorded for that thread in this Daemon process
  when an older Codex CLI omits `modelProvider`) against the active
  `model_provider` from `config/read` (default `"openai"`, honoring active
  profiles) and refuses a mismatch with `session_not_found` so Agent Service
  recovers in a fresh thread; declared `model_provider` and normalized launch
  config args also participate in resident mismatch checks and thread binding
  fingerprints. Retryable `error` notifications (`willRetry: true`) and input
  echoes (`userMessage`, `hookPrompt`) never reset the silence timer or disarm
  first-progress timeout; progress and retry timestamps are tracked
  synchronously in notification order. Item progress refreshes liveness only
  while that tool is open. The event backlog is limited to 8,192 queued events
  and 64 MiB of payload. Retry streaks after first progress are
  bounded by a dedicated retry timeout, structured `network_error` /
  `rate_limited` / `model_service_error` diagnostics carry through to timeouts
  and generic turn failures, and `recovery` activities (`model_retry`) carry
  only structured allowlisted metadata (never raw upstream error details) after
  `run.started` until real progress resumes or the Run ends.

- A Pi assistant message with `stopReason: "aborted"` interrupts the turn.
  A scheduler cancellation resumes the same Run only after the native turn
  stops for that cancellation and cleanup is confirmed. If Pi reports an abort
  while the cancellation RPC is pending, the Daemon gives Pi a bounded grace
  period to report whether the cancellation stopped that turn. An independent Pi
  abort ends the Run as interrupted, including when a yield arrives late, unless
  the managed extension previously reported an unexecutable pre-run or mid-run
  compaction with `abortRequested: true` via `linger.compaction_failure` (then
  the Daemon classifies the abort as `failed` with `context_too_long` /
  `contextWindowExceeded`, while caller/scheduler cancellation still takes
  precedence).
- For every completed Pi assistant turn with usage data, the managed extension
  (`tools/pi-mcp.mjs`) emits fire-and-forget `linger.kv_cache` status telemetry
  and the Daemon logs `pi.turn.kv_cache` (`operation_id`, 0-based `turn_index`,
  `provider`, `model`, `engine` distinguishing `polystrata`, `mlx`, `llama.cpp`, and
  cloud/provider IDs, `input_tokens`, `cache_read_tokens`, `cache_write_tokens`,
  `prompt_tokens`, `output_tokens`, `kv_hit_ratio`, and `deferred_tools_loaded`)
  without mutating prompts, tool declarations, or request routing.
- On Pi, managed loopback MCP servers (including `computer`, which exposes
  `ui_exec` with a compact OS-scoped static stub and `ui_reset`, injecting the
  full `ui_guide` playbook lazily on the first `ui_exec` call) default to
  `exposure: "direct"` and reorder lexicographically at the tail of `tools[]`
  (`applyOrderedActiveTools`), while `--tools` retains `tool_search,mcp__*` for
  deferred-server and rolling-upgrade compatibility and `pi-mcp.mjs` strips
  `tool_search` whenever no deferred server is configured so `WarmupPiPrefix`
  and every turn of a Run declare an identical static tool schema.

- Default tests use deterministic providers and real fixture child processes;
  they never call a live model.
- Process-test watchdogs are harness budgets for loaded developer machines, not
  product startup or shutdown SLAs. Do not add retries or weaken lifecycle,
  process-identity, or cleanup assertions to handle timing variance.
- A wire request never supplies a local path, executable, environment, or
  credential. Resolve canonical workspace grants before invoking an
  installed Runtime provider.
- The `feishu_mail` Computer tool (`localtools.FeishuMail`) runs the owner's
  own lark-cli for TeamHub's Feishu Mail. It finds lark-cli where Runtime
  discovery looks (`provider.ExecutableCandidates`: PATH, `~/.local/bin`,
  `~/.claude/local`, `~/.npm-global/bin`, and `%APPDATA%\npm` on Windows) or
  where its installers put it, and runs
  the native binary beside npm's Node launcher, so Node need not be on a
  short Daemon PATH. A request names only a
  method and an API path under `/open-apis/mail/v1/user_mailboxes/me`, never
  lark-cli's other Feishu scopes. A started login's device code stays in the
  Daemon's memory under the caller's login name, so a restart drops it and
  the owner connects again. Results carry lark-cli's error type, subtype,
  Feishu code, never a decision made from its message; a
  `config` error, a lark-cli never set up with a Feishu app, is
  `not_configured`.
- Do not commit runtime state, PID files, sockets, logs, credentials, or build
  output.
- On macOS, Computer Use enforces window-only per-app approval (`once`, `task`,
  or `always` scopes resolved by TeamHub; protected system privacy apps in
  `permission.ProtectedMacAppBundleIDs` are always denied). `localtools`
  resolves every app-targeted tool call, batch (`run_actions`), and script
  (`run_script`) to its macOS bundle ID (`internal/linger/localtools/cua_app_target.go`),
  fails closed on mixed-app or unresolved targets, and enforces an in-script
  allowlist in `cua_script.go`. Isolated anti-bot browser profiles share the
  virtual bundle ID `com.heylinger.isolated-antibot-browser` (kept in sync with
  `apps/teamhub/internal/permissionreview/card.go`), while everyday Chrome stays
  scoped to `com.google.Chrome` unless an isolated profile `Directory` is
  configured.
- Active macOS Computer Use windows are registered with the bundled
  `LingerWindowShare.app` helper (`apps/desktop/packaging/mac/linger-window-share.swift`),
  supervised by `internal/linger/localtools/window_share_darwin.go` to hold
  native ScreenCaptureKit per-window capture streams (displaying macOS's
  system menu bar screen-sharing indicator with no custom border overlay),
  optionally render a same-process non-activating floating PiP preview panel
  (`--pip`, implemented in `apps/desktop/packaging/mac/FloatingPIP.swift` and
  controlled by the `pip` feature flag, with click ripples, auto-dodge away from
  target clicks, multi-window tabs, and lock-free tool-boundary pause/resume via
  `pauseGate` with timeout budget extension and snapshot revision invalidation),
  and report active apps and stop commands to the Desktop purple tray indicator
  (`apps/desktop/src/main/tray.ts`, `tray-icon.ts`, `tray-menu.ts`). The same
  helper binary also exposes a ScreenCaptureKit-free `--query-daemon` JSON-line
  mode used by `internal/linger/localtools/cua_mac_query_darwin.go` (mirrored in
  embedded `mac_cg_query_darwin.swift` for unbundled developer runs, with
  automatic fallback to `/usr/bin/osascript`).
- `LINGER_COMPUTER_UI_FEATURES` (parsed exclusively in
  `internal/computerconfig/ui_features.go` and forwarded as canonical JSON
  booleans to `extensions/pi-mcp.mjs` and its sibling modules
  `pi-ui-obs-meta.mjs` / `pi-ui-compaction.mjs` / `pi-local-compaction.mjs` /
  `pi-ui-masking.mjs` / `pi-think-gears.mjs`, default `"all"`) provides a
  unified runtime rollback switch across the 10 CUA/Browser-Use optimization
  flags (`guide_v2`, `settle_v2`, `save_v2`, `ax_boost`, `browser_fast`, `mask`,
  `think_gears`, `micro_prefix`, `app_hints`, `pip`). Prefix any flag with `-`
  to disable it individually (for example `"-pip,-think_gears"`), or set `"off"`
  to restore legacy pre-overhaul behavior across Daemon, QuickJS runtime, and Pi
  extension (note: `micro_prefix` reverts the Daemon's local Pi skill-index
  cutoff from 32K to 16K; Agent Service's server-side 32K minimal tier remains a
  static cross-service baseline).
- The bundled sculpted purple `cua-driver` cursor theme lives at
  `apps/computer/assets/cursor-themes/com.heylinger.cursor.purple.cua-theme`
  and is deterministically regenerated via
  `python3 apps/computer/scripts/build-linger-cursor-theme.py --cua-driver <path-to-cua-driver>`.

## Unified Runtime Setup

- Both Desktop Setup / Linger Installer (`linger-computer-daemon runtime-setup install|login --jsonl`)
  and Web Settings → Computers (`execute` `runtime_setup` over Runner Gateway)
  run through one Go engine: `internal/runtimesetup` (`Manager`, `oauth_flows.go`)
  and `internal/localmodels` (`Tool.InstallHarness`, `ResolveRuntimePathsWithBundled`).
- Managed installs use pinned binary packages via `localmodels harness plan/apply --jsonl`
  (real byte progress, SHA integrity verification, mirror fallback, cross-process
  `.install.lock`). Official vendor scripts (`runOfficialInstaller` / `agy update`)
  remain only as a fallback for standalone CLI Computers without a `localmodels`
  kit or during rolling upgrades with an older kit.
- Harness-installed binaries for all runtimes (`claude`, `codex`, `pi`,
  `antigravity`) live in the `ManagedPaths` discovery layer. Explicit
  `ConfiguredPaths` always win. Pi is strictly Linger-managed for Local Models
  and BYOK (`ConfiguredPaths -> ManagedPaths -> BundledPaths`, never user `PATH`
  or host app bundles, and never managed through `runtime-setup` or
  `available_version`). For subscription runtimes (`claude`, `codex`,
  `antigravity`), discovery compares compatible user `PATH`/app-bundle
  candidates against `ManagedPaths` and picks the higher semver (`PATH` wins
  ties), so user-upgraded newer `PATH` binaries automatically win and one-click
  `update` actions (`Tool.UpdateHarness`, which forces `action: "install"` on
  the locked version) immediately take effect without touching the user's global
  `PATH`.
- When the installed `localmodels` kit's `runtime-lock.json` ships a version
  strictly newer than an active subscription executable (`claude`, `codex`,
  `antigravity`) not pinned via `ConfiguredPaths`, discovery sets
  `available_version` on `RuntimeDiagnostic` (gated on `runner.welcome`'s
  `runtime_available_version` service feature so older Agent Services stay
  compatible) so Web Settings can offer an optional ready-state update. Similarly, `handleModelSourceCommand`
  gates `status.runtime: "antigravity"` (and `apply` with `runtime: "antigravity"`)
  on `runner.welcome`'s `antigravity_model_source` service feature, returning
  `MODEL_SOURCE_UNSUPPORTED` to older Agent Services instead of a runtime value
  they would reject.

### New Agent Runtime Sync Checklist

When adding a new Agent Runtime (keep `simplex-localmodels` and `linger` in sync so
Setup and Web Settings never diverge):

1. **`simplex-localmodels` (pinned harness package)**:
   - `localmodels/runtime-lock.json` (`versions`, `baselines`, platform `artifacts`)
   - `localmodels/runtime_releases.py` (upstream manifest/artifact fetcher)
   - `localmodels/runtime_install.py` (unpack/rename/permissions)
   - `localmodels/runtime_discovery.py` (command name, platform paths, `tools/<rt>/<ver>/`)
   - `localmodels/runtime_cli.py` & `localmodels/runtime_args.py` (`RUNTIMES`, auth, `loginCommand`)
   - `contracts/linger-installer/v1.schema.json`, `scripts/stack_release.py`, `scripts/runtime_lock_update.py`
2. **`linger` contracts**:
   - `contracts/openapi/components/runtime-setup.yaml` (`ManagedSetupRuntime`)
   - `contracts/openapi/linger-installer/openapi.yaml` (`SetupChoice`, `linkedRuntimes`, `preparation`, `action.runtime`)
   - `contracts/runner-gateway/envelope.schema.json` + regenerate (`pnpm contracts:generate && pnpm contracts:verify`)
3. **`linger` Local Computer Daemon (`apps/computer/local-daemon/`)**:
   - `internal/provider/native/version.go` (`MinimumVersions`), `internal/provider/discovery.go`
   - `internal/computerconfig/runtime_discovery.go` (`allRuntimeTypes`, `SelectedRuntimePath`) + `scripts/env-inventory.json` (`LINGER_<RT>_PATH`)
   - `internal/localmodels/source.go` (`managedRuntimeNames`, `runtimeBinaryName`, `harnessVersionExecutable`, `ReadOverlay`)
   - `internal/runtimesetup/oauth_flows.go` (`isSupportedRuntime`, `startOAuthFlow`, `validAuthURL`) & `manager.go`
   - `cmd/linger-computer-daemon/probe_runtimes.go` & `internal/computercli/`
4. **`linger` Setup & Installer**:
   - `packages/local-installation/src/` (`daemon-runtime-probe.ts`, `managed-runtimes.ts`, `dependencies.ts`, `setup-plan.ts`, `setup-selection.ts`, `localmodels-tool.ts`, `computer.ts`, `source-checkout.ts`)
   - `apps/linger-installer/src/` (`setup-commands.ts`, `runtime-login.ts`, `validation.ts`, `jobs.ts`, `SetupChoicePanel.tsx`, `RuntimeSignIn.tsx`)
   - `apps/desktop/src/` (`shared/setup.ts`, `main/setup-command.ts`, `main/setup-sources.ts`, `main/local-server.ts`, `main/config.ts`, `main/setup-window.ts`, `resources/harnesses/<rt>.svg`, `shell/setup.html`, `shell/setup.messages.ts`, `i18n/locales/*.json`)
5. **`linger` Web Settings & Services**:
   - `apps/web/src/features/local-computer/` (`computer-readiness.ts`, `computer-runtime-setup-api.ts`, `computer-app-brand-icon.tsx`, `local-runtime-commands.ts`)
   - `apps/node-services/src/agent/runner-gateway/local-computer-management.ts` & `apps/teamhub/internal/roomagent/runtime_setup.go`

### Locked Runtime Version Release Flow

To bump a pinned runtime version (e.g., Codex, Claude Code, or Antigravity):

1. In `simplex-localmodels`, run `python3 scripts/runtime_lock_update.py --runtime <name>`
   (refreshes `localmodels/runtime-lock.json` versions, URLs, SHA-256/SHA-512, and
   `maxBytes`) and publish a new `localmodels` release kit (updates `stack-release` manifest).
2. In `linger`, update the pinned `localmodels` kit commit/checksum (`runtimeBaselines`
   if the minimum compatible floor also changed) and `internal/provider/native/version.go`
   (`MinimumVersions`) when raising the minimum version floor.
3. Users with a compatible newer binary already on `PATH` automatically use it without
   waiting for a Linger kit bump; users without one receive the new pinned binary on
   their next install or update.

## Release Versioning

- A deployment ships the Computer built from its own commit inside the
  node-services image, and a Daemon upgrades whenever its bundle's
  `app-sha256` differs from the Agent's `target_release`. A Daemon
  change therefore needs no version bump to reach Computers.
- Bump `apps/computer/package.json` only when raising the version
  floor or when the Agent Service must tell a release that decodes a new
  optional `runner.welcome` field or a new Agent frame from one that rejects
  it (the Daemon decodes frames strictly and closes the connection on an
  unknown one), or when the Web must tell a release whose CLI has a new
  command from one that lacks it. The package version is the source for the
  bundled CLI and Go Daemon `ReleaseVersion`; it is used for display, the
  floor, those fields and frames, and those CLI commands, never to trigger or
  order upgrades.
- A Daemon can outlive its Agent Service release: a desktop upgrade replaces
  the Daemon while the installed services keep running until the owner
  updates them. A Daemon-to-Agent frame family added within protocol 2 is
  sent only when `runner.welcome`'s `service_features` names it.
- Before reporting a Daemon update as delivered, distinguish an image that
  carries the new build from an existing Computer that has actually upgraded
  (its active bundle's `app-sha256`).

## Verification

- During iteration, run the focused `@linger/computer` test. Before
  delivery, run `make check BASE=<target-branch>` from the repository root; it
  includes `check-computer`. Also run `make check-computer-release` for bundle
  source, package, shared Runtime, or generated Runner Gateway changes. Run `make check-scripts-heavy` only for installer,
  uninstaller, release generator, publish, or image paths;
  ordinary Computer tests, fixtures, documentation, and example configuration
  do not require the full installer lifecycle gate. CI runs
  `make check-computer-go` (the daemon's Go unit tests) when `local-daemon/`
  changes, and `check (computer-go-windows)` builds every daemon package for
  Windows and tests only `cmd/linger-computer-launcher`, `cmd/linger-pi-launcher`, `cmd/linger-teamhub-launcher`, `internal/computercli`,
  `internal/computerconfig`, `internal/localmodels`, and `internal/process`
  there; other packages (`internal/uiruntime`, `internal/provider/native`, and
  so on) are not tested on Windows in CI. The rest of `check-computer` stays
  local. CI does not replace the
  corresponding local verification.
- When installer or lifecycle behavior changes, verify it under a temporary
  HOME (`make check-scripts-heavy`). Preserve install, safety-failure, rollback, and release
  integrity coverage unless an explicit equivalent replacement is documented.
- Go checks for `local-daemon/` must run from that module with focused tests,
  then through `make check-computer`.
