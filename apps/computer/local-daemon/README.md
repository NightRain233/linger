# Local Computer Daemon

This Go module is the resident Local Computer Daemon.

It carries the frozen Linger execution implementation needed for local process,
provider, workspace, and daemon lifecycle behavior while adapting all product
control through Linger's Runner Gateway.

Each execution Context can run one Operation at a time. Different Contexts on
the same Computer can run concurrently, subject to their model endpoint's
queue. On upgrade, the Daemon removes the retired `max_concurrent_operations`
setting from existing Computer configuration on first load. Existing
`linger-computer login` scripts can still pass `--max-concurrent-runs` or
`--no-max-concurrent-runs`. The CLI prints a warning and ignores both options.

## Ownership

- `internal/daemon`: daemon lifecycle and local reconciliation loop.
- `internal/process`: process ownership, cancellation, and cleanup.
- `internal/provider`: Codex/Claude/Pi/Antigravity execution adapters.
- `internal/workspace`: local workspace and Runtime-home preparation.
- `internal/protocol`: the Daemon's routed command/event model. The wire shapes
  come from the generated `contracts/generated/go/runnergateway` module
  (Runner Gateway protocol 2).
- `internal/linger`: Linger Gateway, device identity, process-instance lease,
  Registration, Context, Local MCP Relay, and Local Skill catalog adapters.

The Go daemon must not own TeamHub records, Agent scheduling, Context authority,
MCP policy, or Artifact publication. Those remain in TeamHub and Agent Service.

## Control CLI

`linger-computer` (`cmd/linger-computer`, implemented in `internal/computercli`)
is the local control CLI: `login`, `auth status`, `daemon
start|stop|restart|status|logs|runners|service`, `runtime check`, `doctor`, and
`version`. It reads the config through `internal/computerconfig`, talks to the
Daemon through `internal/linger/control`, and diagnoses Runtimes with the same
`internal/provider` discovery the Daemon uses. It starts the Daemon found at
`../daemon/linger-computer-daemon` beside its own bundle directory, or at
`LINGER_GO_LOCAL_DAEMON_PATH` during source development.

When `login` switches the Computer to another account, it deletes the previous
enrollment's state except `state/workspaces`. On Windows, a program can keep a
file open inside a state directory, for example an editor that an Agent opened
in a Context workspace. Windows then refuses to delete or rename that
directory. `login` leaves that directory in place, warns with its path, and
completes enrollment. The state files the Daemon opens at startup must still
be removed. `doctor --prune` is an explicit request to delete everything, so it
stops and names the open file.

## Current entrypoint

`linger-computer-daemon --config <path>` reads the owner-only config emitted by
the `linger-computer login` flow. It discovers and version-gates the
configured Codex, Claude, Pi, and Antigravity installations.
Each Runtime kind has one minimum version (`native.MinimumVersions`, Codex
0.166.0); an older installation is reported as `RUNTIME_INCOMPATIBLE` and never
runs, so the adapters do not branch on a Runtime's version. The localmodels kit
that installs the managed Runtimes reuses an existing one only at or above its
own baseline, which must not sit below these minimums. The desktop
distributions record both from the kit's release (`runtimeVersions`,
`runtimeBaselines`), and a Go test fails when either is below a minimum. Raise a minimum only
after a kit that installs a release at or above it ships in the desktop
distribution pins (`apps/desktop/distribution/*.json`).
The canary workflows run the native compatibility tests daily, because a
user's own newer CLI reaches the Daemon before any kit locks it:
`.github/workflows/codex-canary.yml` against npm's newest stable Codex, and
`.github/workflows/claude-canary.yml` against the newest Claude Code on
Anthropic's stable channel. The required `check (computer-go)` runs the same tests
against the Codex and Claude Code the pinned kit installs (`runtimeVersions`
in `apps/desktop/distribution/linux-x64.json`), so a Daemon change or a kit
pin that breaks the managed Runtimes cannot land. The
localmodels kit opens a lock update merge request for each new stable Codex
or Claude Code at least seven days old; it should merge only after that
Runtime's canary passes on that version.
It performs bounded protocol and authentication probes across ordered,
deduplicated executable candidates (`ConfiguredPaths`, every matching
executable on `PATH` and standard install directories, desktop app bundles,
`ManagedPaths`, and `BundledPaths`). Pi is strictly Linger-managed for Local
Models and BYOK: Pi discovery walks only `ConfiguredPaths`, `ManagedPaths`, and
`BundledPaths` (never user `PATH` or `~/.pi/agent`), filters Pi's model catalog
to Linger-managed providers (`localmodels-byok`, `localmodels-lib-*`, and
legacy `localmodels` / `localmodels-library`) so ambient host cloud API keys
remain untouched for Pi's shell tools without polluting Pi's catalog, and
refuses explicit non-managed models on `Start` and `model_invoke`. An explicit
`ConfiguredPaths` override with no managed or bundled fallback remains exclusive
so discovery does not silently switch to `PATH`. When a candidate definitively
fails (the version command exits with an error, its version is unusable or too
old, or the protocol handshake fails, as with an incompatible shim) and more
candidates remain, discovery logs a redacted
`runner.runtime_discovery.candidate_skipped` warning and probes the next
candidate, preserving the highest-priority failure if all candidates fail. A
timeout or cancellation reports that candidate instead of falling through,
so a slow cold start does not pin a lower-priority copy. One deadline, a
single candidate's worst case (two version attempts plus the protocol and
catalog phases), bounds the whole walk.
A Pi Run that names a non-default model rejects non-managed providers immediately
and asks Pi to check that model's credentials before a new Pi process starts; a
Run that adopts an already-warm resident process skips the check. An answer
that is not a definitive missing-credential result never blocks the Run.
A protocol probe passes once the Runtime answers the handshake, however the
process exits after its input closes. When the handshake fails, the daemon log
records `runner.runtime_probe.handshake_failed` with the exit status and the
redacted end of stderr; the diagnostic sent to TeamHub stays categorical.
It periodically refreshes authentication and unavailable Runtimes without a
restart. The daemon pauses those refreshes in the `upgrade-required`,
`authentication-failed`, and `identity-conflict` Gateway states.
The Daemon skips Skill discovery and plugin cache links when preparing the
temporary `CODEX_HOME` for Codex probes.
The Claude check also probes idle Context homes, because each one can hold its
own refreshed login. It reconciles only the four most recently used homes and
runs `claude auth status` once per distinct credential, so its cost does not
grow with the number of Contexts. Only a definite logout in a Context home
changes the result. A slow or failed probe there, or a home the time budget
did not reach, leaves the Runtime ready; each Operation reconciles its own home
before Claude starts.

It opens owner-only local
identity/Registration/Assignment/Context/Operation stores, and connects only to
the configured Linger Runner Gateway. Runtime executable paths, process
environment, and physical workspace paths are resolved locally and never come
from an Operation wire request.

The Daemon pings the Runner Gateway connection every 10 seconds with WebSocket
control frames and drops it when no data or Pong arrives for 30 seconds, then
reconnects with the usual backoff, so a half-open connection never leaves Runs
waiting on TCP retransmission.

Opening the local Registration store deletes records of retired Runtimes such as
Hermes; connecting and reconnecting report Registration observations only for
Codex, Claude, Pi and Antigravity.

The owner-only control socket supports Runner inspection and local stop, plus
managed service start/list/stop. Managed services retain PID, process-group,
and start-token identity across daemon restarts, and stop succeeds only after
the recorded process group disappears.

`linger-computer-daemon probe-runtimes --json` (`cmd/linger-computer-daemon/probe_runtimes.go`)
provides a stateless, single-shot Runtime discovery, minimum-version check, and
authentication probe for Desktop setup and the local installer. It shares
`computerconfig.RuntimeDiscoveryOptions` (resolving explicit absolute
`--<runtime>-path` flags or `LINGER_<TYPE>_PATH` overrides and scrubbing
`LINGER_*`, `TEAMHUB_*`, `RUNNER_GATEWAY_*`, `MIRROR_*`, and `SERVICE_TOKEN`
via `computerconfig.RuntimeEnvironment`) and `provider.Discover` (with
`SkipModelCatalog: true`) with `linger-computer` and the resident Daemon.
It accepts repeatable `--runtime <codex|claude|pi|antigravity>` (defaulting to
`codex`, `claude`, and `pi`), optional `--include-bundled` (off by default so
setup inspection reports only host-installed subscription runtimes; enabled for
runtime reconciliation so bundled Pi is discovered directly), and
optional `--timeout-ms`, and emits a single `linger.daemon.runtime-probe/v1`
JSON object on stdout carrying per-runtime `type`, `status`, `installed`,
`authenticated`, redacted `version`, `required_version`, `executable`, and
optional `error`.

If `agy` is installed outside `PATH`, set `LINGER_ANTIGRAVITY_PATH` to its
absolute path before running `linger-computer runtime check antigravity` or
`linger-computer-daemon probe-runtimes --runtime antigravity`. An explicit
`--antigravity-path` takes precedence.

## One-shot model calls

The Daemon accepts `execute` (kind `model_invoke`). `internal/daemon/model_invoke.go`
handles admission, validates reasoning efforts `"none" | "low" | "medium" | "high"`,
enforces a concurrency limit of 3 (beyond it the reply is `busy`;
`priority` only orders the Agent side's queue, and the Daemon accepts it without
distinguishing), cancels on disconnect and drain, loads a named Pi library model
on demand through `ensureLocalModel` (matching `run.start`), and checks before sending that
the encoded `executed` (kind `model_invoke`) fits the 4 MiB frame limit (otherwise
it reports `failed`). `internal/provider/model_invoke.go` clamps Codex and Claude
against their installed model catalogs after effective model resolution, while
`internal/provider/pi_model_invoke.go` clamps live against Pi's `get_state` and
`internal/provider/antigravity_model_invoke.go` clamps against the Antigravity
catalog and headless `--effort` set; they
run one `codex exec`, `claude -p`, ephemeral `pi` RPC turn, or isolated tool-disabled headless `agy` turn
with a fixed private empty working directory (`model-invoke/work` under the state directory, or `<temp>/model-invoke-work`) for
non-workspace calls (to keep runtime `cwd` prefixes stable across calls) and a
per-call temporary directory for workspace calls and per-call scratch state,
passing the requested `model` explicitly when
supplied: the prompt goes through stdin or RPC, tools and user customization
are off, and it refuses workspace files at the root named `AGENTS.md`,
`AGENTS.override.md` or `CLAUDE.md` and anything under `.codex` or `.claude`
at any depth. `internal/workspace/codex_invoke_home.go` prepares a
temporary `CODEX_HOME` holding only an `auth.json` link, provider settings and
a seeded models cache (see below).
Claude uses the fixed `model-invoke/claude/.claude` under the state directory as
`CLAUDE_CONFIG_DIR`, so an OAuth login refreshed during a call is kept for the
next one. A model call does not enter the Operation ledger and takes no
execution slot.

A call that ends `failed` or `timed_out` is checked against the network its
model needs (`internal/daemon/model_network.go`), and reported `unavailable`
when this Computer cannot reach it, so the Agent side waits for the Computer as
it does for a disconnected one instead of spending attempts. The endpoints come
from the Runtime's own configuration (`internal/provider/model_endpoints.go`):
the active Codex custom provider's `base_url`, else Codex's `chatgpt.com` and
`api.openai.com` or the `chatgpt_base_url` and `openai_base_url` overriding
them; Claude's `ANTHROPIC_BASE_URL`, else `api.anthropic.com`; for Pi, the base
URL of the custom provider in `models.json` that its default model is on. The
call is unavailable only when none of them, nor the proxy `HTTPS_PROXY`,
`HTTP_PROXY` and `NO_PROXY` choose for each, accepts a TCP connection. For Pi,
`modelNetworkUnavailable` branches on the requested model prefix first: a local
library model (`localmodels-lib-*`, or legacy `localmodels/` /
`localmodels-library/`) needs nothing, while a BYOK model (`localmodels-byok/*`)
needs a route out of the machine. When the requested model is empty (or for
another Runtime whose endpoints are unknown, such as Pi on a built-in provider),
it falls back to the saved model source mode and tests for a route out of the
machine with UDP sockets connected to documentation addresses, which send
nothing. The check sends no data, waits
at most 3 s per connection, and never runs for a call that completed or failed
for another reason.

Codex's workspace mode turns off the shell and unified exec and keeps only the
code-mode host's `apply_patch`, with the working directory as the only writable
root. It therefore reads no files, and the Daemon appends the workspace files'
contents to the end of the prompt, because the `workspace-write` sandbox limits
writes but not reads. Codex feature disables use `-c`/`--config
features.<name>=false` rather than `--disable <name>` so a Codex release
ignores features it does not define instead of aborting on startup.

`go test -tags live_model_invoke ./internal/provider -run TestLiveCodex` runs one
structured call and one workspace call with the locally signed-in Codex (checking
that it writes the file and cannot read files outside the working directory). It
spends model quota and is not part of the default tests.

## Local models

The Daemon runs the stateless model library of the installer's `localmodels`
tool for the Local models page. The Computer config's `local_models` section
names the tool: `python`, `module_directory` (the sealed kit, used as
`PYTHONPATH` and working directory), `state_directory` (`LOCALMODELS_STATE`)
and `base_directory` (`--base-dir`). From `state_directory`, the Daemon derives
sibling `tools` (`LOCALMODELS_TOOLS_DIR`).

The Daemon clears inherited `LOCALMODELS_STATE`, `LOCALMODELS_TOOLS_DIR`,
`SIMPLEX_REGION`, and `SIMPLEX_REGION_FILE` values before setting per-home
isolated paths on tool calls. It passes `SIMPLEX_REGION` (`cn` or `global` only
for an explicit env or saved `method: "user"` preference, otherwise `"auto"`)
and never sets `SIMPLEX_REGION_FILE`, so `localmodels` exclusively owns
`$LOCALMODELS_STATE/region.json` while Linger owns `<home>/installer/region.json`
(used by `KitUpdater`, `SearchCustomHub`, and `download_source` commands;
legacy `<home>/runtime/region.json` is consulted only for `method: "user"` and
removed on convergence). When the installer
recorded a shared tools directory in the sibling `tools-dir` file (a home from
before per-home isolation), the Daemon reuses that directory as
`LOCALMODELS_TOOLS_DIR`. No Bifrost gateway or port allocation is used.

`packages/local-installation` writes the `local_models` config for the CLI
Computer. The Desktop app writes it for its own Computer. A Computer without
this config, or whose interpreter is gone, reports `available: false` with
`TOOL_NOT_INSTALLED` for the local-model library, while pure-Go model-source
management (`byok` and `subscription`) remains available using
`<state_directory>/model-source` by default. `internal/localmodels` owns the
tool calls; the Daemon only routes `execute` (kind `local_models`) to it and
sends what it publishes. The Daemon executes the actions the Computer owner
chose; it never picks a model. The only action it takes on its own is loading,
before a Run, the downloaded model that Run's Agent names.

- Answer. Every action is answered `accepted` or `refused` with a
  `LocalModelActionRefusal`. `localmodels` checks every precondition before
  it starts work, so a download or load runs as a child process whose first
  event line decides the answer: a progress or result line accepts it, and an
  error line before any progress refuses it with the tool's code (unknown
  future codes degrade to `UNKNOWN_ERROR` rather than failing the action as
  `TOOL_FAILED`) and its `pool`, `need_bytes` and `free_bytes` (`have_bytes`
  for download refusals). Extended refusal codes (`GPU_UNSUPPORTED`,
  `DRIVER_UPDATE_REQUIRED`, `RUNTIME_DEPENDENCY_MISSING`, `UNKNOWN_ERROR`)
  are downgraded to legacy codes unless `runner.welcome`'s `service_features`
  names `local_models_diagnostics`. A job that exits without an event is
  `TOOL_FAILED`. `unload`, `remove` and `cancel` are answered when the tool
  finishes; `refresh` after a status read. If the command's `expires_at`
  passes before the tool decides, the Daemon sends no answer (the Gateway,
  waiting for the same deadline, reports the action as unconfirmed) and the
  outcome reaches the owner only through snapshots: an accepted job publishes
  its progress, and a late refusal publishes a fresh status read. Command
  handling runs off the connection loop.
- Before a Run. A Pi Run whose model is a library row's `pi_model` reaches
  the Daemon because the Pi catalog lists every downloaded library model
  (Pi catalog below), and waits until that model is loaded. When
  `d.localModels.WillLoad(model)` reports that the model needs to load (or wait
  on an active load) and `runner.welcome`'s `service_features` names
  `local_model_loading_status`, the Daemon emits a pre-`run.started`
  `status.changed` event (`status: "queued", stage: "loading_local_model"`)
  before blocking in `EnsureLoaded`. Before `run.started`, the Daemon also emits
  queued `status.changed` events for `retrying_model` and `compacting_context`
  when `runner.welcome` advertises `prestart_runtime_stages`. Replay to an Agent
  Service without that feature sends `status: "working"` without a stage.
  A model no row of the last readable snapshot
  names (a BYOK or non-library model) costs no tool call and no wait; before the
  first snapshot completes, non-local selectors (`!IsLocalRuntimeModel`) also
  return immediately with zero Python calls. Once the installer lock wait below
  has ended, a cached loaded model whose loopback engine `/health` answers 200
  (300ms timeout, no proxy) returns immediately. On a cold cache
  (`l.current == nil`), an untrusted post-settle cache (`settleWaited == true`),
  or a non-loaded cached row, the Daemon reads on-disk runtime metadata directly
  in Go (`library_disk.go`, skipping symlinks, path traversal, corrupt JSON, and
  non-loopback endpoints): preferring `$LOCALMODELS_STATE/runtime-index.json`
  (`schema == "localmodels.runtime-index/v1"`, using its validated loopback
  `health_url` or deriving `/health` from `base_url`) and falling back seamlessly
  to scanning `$LOCALMODELS_STATE/library/models/*.json` when absent, malformed,
  or missing the target model (`<= 0.1.0.dev103`). A `loaded` record whose
  loopback `/health` answers 200 syncs
  `pi-home/.pi/agent/models.json` (preferring persisted `pi_spec`, else
  synthesizing from the record fields + `api_key_file`/`<deploy_dir>/api-key`),
  returns ready with zero
  Python forks, and schedules a coalesced async background `Refresh` off the
  critical path. A clean `idle` or non-`HEALTH_CHECK_FAILED` failed disk record
  with no active job file proceeds straight to `library load <model> --jsonl`
  without a pre-load `library status` fork; `loaded`/`starting` records whose
  300ms `/health` missed and `HEALTH_CHECK_FAILED` records fall through to
  `Refresh` so `library status` (2s probe) and `needsUnloadBeforeLoad` handle
  recovery authoritatively. A downloaded model that is `idle` or `failed` is loaded with
  `library load <model>` (resetting a `HEALTH_CHECK_FAILED` row with
  `library unload <model>` first, as `Act` also does for owner-initiated loads)
  and never `--unload`, so the Daemon does not evict
  a model to make room: a load that does not fit is refused, and the Run
  fails with `local_model_unavailable` when the Agent Service's welcome names
  that service feature, else with `model_unavailable` for an older service;
  neither adds the model to the models a Runtime's login refused. A `loading` model, or one whose load the Models page
  just started, is waited for without a second load. `pi_model` is present
  only while the model is on the Computer; a `failed` row whose download
  stopped (`DOWNLOAD_FAILED`, `NETWORK_UNAVAILABLE`, `DISK_INSUFFICIENT`) is
  never loaded, and nothing is ever downloaded. The wait is bounded at 10
  minutes. A Run cancelled while it waits leaves the load running, so the
  next Run finds the model loaded, and concurrent Runs for one model share
  one load; a load that ended in failure while a Run queued behind it gives
  that Run the same error, but a Run whose own budget ran out does not. A
  model that is not in the library, or a status read that fails, lets the
  Run start as before.
- Installer lock. A quit starts the installer's stop after the app is gone;
  it cancels and unloads the library's models while holding the installer's
  local-models lock, `operation.sqlite` beside the tool's state directory
  (the installer's `localModelsLockFile` names the same file),
  and the installer's resume reloads the saved `runtime_model` under the
  same lock. A relaunch inside either window would read the models as still
  loaded, or start a second load. So once per Daemon, started asynchronously
  at Daemon startup (`StartSettling`, or before the first Run decision for a
  library model if not yet finished), the Daemon takes and at once releases
  that lock (`BEGIN EXCLUSIVE` with no busy wait, then `ROLLBACK`), retrying
  every second while it is busy, for at most 3 minutes. Both `EnsureLoaded`
  and `Act` for `ActionLoad` wait for settling. When the probe found the lock
  busy and no post-settle status read has committed yet, they check on-disk
  `runtime-index.json` (falling back to `library/models/*.json`) + direct
  loopback `/health` first so an already-healthy
  engine avoids a 5-6s `library status` fork (and schedules an async background
  `Refresh`), falling back to a fresh status read otherwise to join an
  already-loaded or in-progress `loading` model started under the lock instead
  of launching a duplicate load. On Gateway connect and reconnect,
  `bootstrapLocalCapabilities` republishes recent cached snapshots for
  `LocalModels`, `LocalSpeech`, and `LocalTts` after zero-Python on-disk
  (`runtime-index.json` with `library/models/*.json` and `<subdir>/runtime.json`
  fallbacks) and
  loopback `/health` checks (and reads cached `tool.json` metadata before
  probing `speech`/`tts` support), running any remaining cold catalog refreshes
  sequentially and staggered rather than launching a 3-way parallel Python
  startup burst. A Run
  or preflight load that arrives during a restore therefore waits for it and
  joins its load. A missing lock file, or one that is not a regular file of the
  current user, is not waited for. A restore that takes the lock only after the
  probe is not ordered; its load still shows as `loading` once it starts.
- Pi catalog. localmodels registers a model with Pi only while it is
  loaded, so after a quit Pi lists none of them, and with no model at all
  Pi asks for a sign-in. When Pi runs on the managed local models source
  (no saved source, or `local`; never `subscription` or BYOK) and is `ready`
  or `authentication_required`, the Daemon adds to the Pi diagnostic it
  reports every library row with a `pi_model` that is loaded, loading, or
  downloaded and loadable (not an interrupted download). A model Pi listed
  while it was loaded keeps that entry (label, reasoning effort, context
  window), remembered in `state/local-models/pi-catalog.json`; one Pi never
  listed gets its name, its context size and no reasoning effort. Until the
  library has been read, and while a read fails, the remembered entries
  stand in, so the first discovery and the hello already list them. Pi's
  own entries and its default model stay as Pi reports them and come first
  within the catalog bound (models are dropped past it, IDs over the bound
  are skipped, labels are clipped). A Pi diagnostic that is
  `authentication_required` only because its own catalog was empty is
  reported `ready` once library models fill it; a model call (`model_invoke`)
  on such a Pi, which names no model and finds none loaded, ends
  `runtime_unavailable`. Remembered entries are learned only from Pi's own
  catalog, and one goes when its row leaves the library. The runtime
  monitor probes from Pi's own result and adds library models only to what
  it publishes, so an authentication refresh neither keeps a merged model
  nor undoes the `ready`; its retain rules treat a Pi published `ready` this way like a natively ready one, so a probe that times out during a load does not report it failed. A remembered entry the catalog schema would refuse is dropped, never sent. A status read whose set of such models differs
  from the last one, including the first read that finds any and the first
  after a failed read, asks for discovery again.
- Jobs. A download or load runs in its own process group and writes its event
  lines to a file under `state/local-models/jobs`, which the Daemon tails, so
  a Daemon restart neither signals the job nor breaks its output. `cancel` is
  `library cancel <model>`; the Daemon never signals a job. Calls that print
  one document also write to files and a timeout kills only the tool process:
  a call may start or restart a local model server, which must survive.
- Restart. `localmodels` keeps job records on disk
  (`$LOCALMODELS_STATE/{library,speech,tts}/jobs/<model>.json` with companion
  `.pid` and `.pid.identity.json` receipts). While an adopted download or load
  job is active on disk with a verified live OS process identity (`job_disk.go`,
  rejecting symlinks, path traversal, and reused PIDs), the 2-second poll loop
  reads progress directly from disk (including optional `source` updates on
  library, speech, and TTS download jobs) and publishes throttled snapshots
  with zero Python forks; once the job finishes, disappears, records an error,
  or its OS PID exits (or when on-disk job state is absent, malformed, or uses
  an unknown future schema), the Daemon runs one authoritative `Refresh` to
  reconcile terminal state. A failed status read
  (including the first one after connecting) is retried with backoff up to one
  minute until a read succeeds, so a transient failure never ends the watch.
- Snapshots. `runner.local_models` carries `library-status/v1` mapped to
  `LocalModelsSnapshot` (pools gain `kind` and `gpu_index`, and keep the
  tool's `external_holders`, the closeable desktop apps it found holding that
  pool's memory, without their PIDs; `[]` stays `[]` for "none found" and an
  omitted field stays omitted for "not reported"; sent only when
  `runner.welcome`'s `service_features` names
  `local_models_external_holders` and stripped otherwise; the Models page calls only those "Other
  apps" and shows the rest of `used_bytes` beyond `holders` neutrally, since
  an engine can hold more than its catalog estimate). `host.models_dir`,
  `host.models_dir_exists`, and per-model `storage` are decoded and sanitized
  from `localmodels`, with `host.models_dir` falling back to
  `<base_dir>/models` on older kits, and sent only when `runner.welcome`'s
  `service_features` names `local_models_storage`. Structural and
  security invariants (`id`, unique model IDs, `fit`, `state`, `pool`,
  `pi_model` length, non-negative speeds, HTTPS `source_url`) still fail
  closed as `TOOL_FAILED`, while extensible display and diagnostic enums
  degrade gracefully so newer `localmodels` releases do not break the Models
  page: unknown `family` becomes `other`, unknown `architecture` is omitted,
  unknown `capabilities` are dropped and deduplicated, unknown
  `availability.reason.code` becomes `UNAVAILABLE`, unknown `error.code`
  becomes `UNKNOWN_ERROR` (with `cause`/`path` cleared; unknown `error.cause`
  is cleared), unknown `note.code` is dropped, unknown `download.step`
  becomes `download`, and unknown `pool.holders[].kind` becomes `component`.
  Optional model-card strings (`publisher`, `parameters`, `active_parameters`,
  `license`) and diagnostic metadata are clipped to contract bounds. Extended
  diagnostics (`GPU_UNSUPPORTED`, `DRIVER_UPDATE_REQUIRED`,
  `RUNTIME_DEPENDENCY_MISSING`, `UNAVAILABLE`, `UNKNOWN_ERROR`, `memory_kind`,
  driver/runtime fields) and optional `debug` metadata are sent only when
  `runner.welcome`'s `service_features` names `local_models_diagnostics` and
  are downgraded otherwise. Per-model inference engine fields (`engine`,
  `engine_label`, `concurrency`, `host_ram_bytes`) are sanitized forward-
  compatibly (unknown `engine` or out-of-range `concurrency` is omitted,
  `engine_label` is clipped) and sent only when `runner.welcome`'s
  `service_features` names `local_models_engine` (Computer 0.61.0 or later).
  For a loaded PolyStrata model, the Daemon reads serving slots from loopback
  `GET /v1/status`, with `GET /props` as a fallback within the same 300 ms
  HTTP budget. It uses the deployment's bearer key when present, skips the
  fallback on dial failure, and caches the lookup for the loaded endpoint and
  configuration. A valid serving count sets `concurrency` on the same refresh
  and takes precedence over the hardware cap, effective posture, and generation
  probe.
  With no serving count, models on discrete GPUs with total VRAM `<= 8 GiB`
  report `concurrency: 1` and skip generation probing. For other loaded models,
  positive `effective_posture.slots` bounds configured concurrency. A
  single-slot posture reports `concurrency: 1` even if concurrency was unset
  and leaves cached multi-slot probe entries intact. If configured concurrency
  still exceeds one, the Daemon reuses a measured result or runs a one-time
  loopback generation probe
  (persisting only measured results atomically in `concurrency-probes.json`
  under the local models cache directory, keyed by model ID, engine, engine
  label, pool, effective context tokens, effective slots and KV-cache
  quantization when loaded, configured concurrency, tool version, and probe
  version; looking up deploy auth bearer tokens and endpoint model names in
  `<LOCALMODELS_STATE>/library/models/*.json` + `<deploy_dir>/api-key`). Only
  the generation probe overlays the loaded row as `state: "loading"` with
  `concurrency_probing: true` (sent only when `runner.welcome`'s
  `service_features` names `local_models_concurrency_probe`, Computer 0.64.0
  or later) and `EnsureLoaded` waits for probing to finish. A measured result
  sets `concurrency` (`1` or `2`); transient probe errors or timeouts are not
  cached, omit `concurrency` for that load so scheduling falls back to
  adaptive limits, and retry on the next load. Models with omitted or `<= 1`
  configured concurrency skip generation probing.
  After a PolyStrata model (`engine` `"polystrata"` or `"strata"`) reaches
  `loaded` and any concurrency probe completes, the Daemon runs an asynchronous
  prefix warm-up: it fetches `GET <contentURL>/static-prefixes/v1`, opens a
  temporary schema-only `computer` MCP server when computer UI tools are
  enabled, and runs one-shot `--no-session` Pi turns with `LINGER_PI_STRATA_PIN`
  to prefill and pin RAM-resident KV prefixes (`linger-meta` and
  `linger-alter-ego`, selecting minimal, compact, or full instructions from the
  model's effective `effective_posture.context_tokens` when loaded; roughly 0.5 GiB of host RAM per pinned prefix on typical
  4B-9B models). Warm-up leaves the model's snapshot `state` as `loaded`, skips
  non-PolyStrata engines, defers cleanly when runtime prerequisites
  (`contentURL` or Pi installation) are not ready yet, and marks completed, HTTP
  404 (unsupported), or failed warm-ups as settled so a failed attempt does not
  retry until the model unloads and reloads.
  Elastic admission metadata (`minimum_memory_bytes`, `degraded`,
  `requested_posture`, `effective_posture`, `degradation_reason`,
  `memory_pressure_warning`, `oom_retries`, `forced` on `LocalModel`, plus
  `pool`, `need_bytes`, `free_bytes`, `shortfall_bytes`, `can_force` on
  `LocalModelError` and `shortfall_bytes`, `can_force` on
  `LocalModelActionRefusal`) is sanitized forward-compatibly and sent only when
  `runner.welcome`'s `service_features` names `local_models_admission_v2`.
  Catalog v2 presentation metadata (`fits_now`, `group_id`, `display_name`,
  `suitability_rank`, `best_for_host`, `quant_method`, `bits_per_weight`,
  `quant_fidelity`, `engine_display_name`, `offload_mode`,
  `recommendation_reasons`, `baseline_comparison`, `quality_score`,
  `estimated_tokens_per_second` on `LocalModel`) is similarly sanitized
  forward-compatibly and sent only when `runner.welcome`'s `service_features`
  names `local_models_catalog_v2` (and stripped otherwise). The per-tier pick
  `best_for_tier` on `LocalModel` is sent only when `service_features` names
  `local_models_best_for_tier`: an Agent Service built before the field
  otherwise closes the connection on the unknown model property. Extended
  `LocalModel.engine` values (`mlx`) and catalogs above 256 rows (up to 1024)
  travel only when `service_features` names `local_models_forward_compat`
  (otherwise `mlx` is cleared while keeping `engine_label`/`engine_display_name`
  and rows are capped to 256 with installed and recommended rows kept first);
  non-legacy Speech engines and empty degraded `quality_rating` values travel
  only when `service_features` names `local_speech_forward_compat`. Per-row
  decoding in `mapStatusWithSpecs`, `mapSpeechStatus`, and `mapTtsStatus`
  isolates incompatible rows and unknown pools with structured warnings (while
  failing the status read if a non-empty raw `models` array drops 100% of rows
  during mapping so total schema drift surfaces as `TOOL_FAILED` instead of
  mutating Pi profiles or catalogs), honors
  optional `compat_state` fallbacks (also in direct sidecar HTTP responses),
  enforces wire contract bounds (model caps, deduplication, non-empty required
  strings, sample-rate/language/count limits), preserves structured refusal
  metadata on unknown `error.code` values, and reads optional `tool.json`
  `capabilities` before probing private Python filenames. When
  `state` is `"loaded"` with a positive `effective_posture.context_tokens`,
  `PiCatalog.Merge()`, `loadedKey` change detection, PolyStrata prefix warm-up,
  concurrency probe fingerprinting, and resident Pi `piShape` recycling (`context_window`)
  track that effective posture window and restore nominal `context_tokens` once
  the model leaves `"loaded"`. It
  is stripped otherwise. `load` commands may carry `force: true` (passed to
  `localmodels library load --force`).
  The snapshot is sent after
  every welcome, after every action or job end, and at most every 2 seconds
  for progress. When a job enters the `download` phase, the Daemon publishes
  that progress line onto the current snapshot right away so refreshes do not
  see the stale `absent` state while `library status` runs, then rereads the
  status and applies the line on top; entering `verify`, `load`, or `warm`
  rereads the status first so pool use, placement, and unloaded models appear
  atomically before publishing. Later lines of the phase update that snapshot
  without another read.
- Idle auto-unload and standby guards. `Library` disables automatic idle
  unload by default (`defaultIdleUnloadTTL = 0`) and starts the 30-second
  idle sweeper only when configured with a positive `Options.IdleUnloadTTL`.
  When enabled, it tracks active
  Run, `model_invoke`, and Pi session-compaction use leases (`AcquireUse`; a
  Pi call that names no model leases every loaded library model, since Pi
  answers it with whichever one is loaded) and
  `lastUsedAt` (updated on lease release, load completion, and startup `Refresh`
  of already loaded models), and unloads any idle loaded model (`ActionUnload`)
  after acquiring its per-model `ensure.turn`
  non-blockingly so it never races an incoming JIT `EnsureLoaded`. Regardless of
  idle auto-unload, `provider.prepare` returns `not_eligible`
  immediately for standby Pi local models instead of spawning Pi, and
  `model_invoke` with `wake_local_model: false` checks `IsLoadedHealthy` (which
  uses the same zero-Python `runtime-index.json` / `library/models/*.json` +
  loopback `/health` fast
  path when `l.current == nil`) and answers `unavailable` without waking a
  standby model.
- Error causes. `library status` keeps only a failed row's `code` and
  `detail`; the `cause` and `path` of a `GATEWAY_REGISTRATION_FAILED` reach
  the Daemon only on the job's error line (`GATEWAY_HOME_NOT_PRIVATE`: the
  gateway's private folder at `path` has another owner). The Daemon keeps them
  per model and puts them back on that row in every read while it still fails
  with that code; the model's next accepted job, or a row that moved on,
  drops them. They live in memory, so after a Daemon restart the row shows
  only its code.
- Pi. Local models connect directly from Linger's bundled Pi runtime to each
  loaded local model server's loopback URL (`http://127.0.0.1:<port>/v1`). On
  every `library status` refresh, and on the zero-Python disk fast path when
  `models.json` is missing or stale, the Daemon materializes
  `<state>/pi-home/.pi/agent/models.json` (`SyncLocalPiProfile` in
  `pi_profile.go`) with one provider entry (`localmodels-lib-<slug>`) per
  loaded model while preserving any configured `localmodels-byok` provider,
  setting `headers: {"Connection": "close"}`, setting
  `compat: {"supportsDeveloperRole": false}` on non-OpenAI/non-OpenRouter
  `openai-completions` models (both local and BYOK) so Pi sends `role: "system"`
  instead of `role: "developer"`, detecting llama.cpp-compatible `/props`
  `chat_template` thinking controls off the hot path (for BYOK endpoints,
  `reasoning_effort` -> `thinkingLevelMap.off = "none"`, and for both BYOK and
  local models, `enable_thinking` ->
  `compat: {"thinkingFormat": "qwen-chat-template", "supportsReasoningEffort": false}`)
  so `--thinking off` disables reasoning tokens where `"off"` is allowed, and
  escaping any API key literal
  (`$` -> `$$`, leading `!` -> `$!`) so Pi never interprets shell commands or
  env vars. Each model's `pi_model`
  (`localmodels-lib-<slug>/<model_id>`) is passed through as `localmodels`
  reports it; the endpoint keeps only the loaded engine's `base_url`.
  `SyncLocalPiProfile` maps `"none"` in `pi_spec.efforts` to
  `thinkingLevelMap["off"] = "none"` when declared (leaving `"off"` omitted when
  `qwen-chat-template` disables thinking via `chat_template_kwargs`), and writes
  `thinkingLevelMap["off"] = null` for thinking-capable local models whose
  `pi_spec.efforts` omits `"none"` (so Pi, catalog discovery, and live clamping
  disallow `"off"`/`"none"` instead of omitting `reasoning_effort`, while BYOK
  leaves `"off"` unmapped unless probed as `reasoning_effort` and non-thinking
  models keep `reasoning: false`). It
  also records each loaded model's resolved default effort in `settings.json`
  (`defaultThinkingLevel` and per-model `modelThinkingLevels`), repairing stale
  or unsupported saved levels and clamping equal-distance effort ties downward. Managed
  local models default `maxTokens` to `min(max(contextWindow/4, 8192), 32768)`
  clamped to `max(contextWindow/2, 1)` on small context windows (`16384` when
  unknown), upgrading legacy auto-generated defaults in place while preserving
  manual `maxTokens` overrides, provider `modelOverrides`, custom providers,
  and remote BYOK `maxTokens` (`min(max(contextWindow/4, 4096), 32768)`).

## Zero-Python engine telemetry and Hub search

`internal/localmodels/engine_telemetry.go` (`Library.ScrapeEngineTelemetry`)
reads loaded engine `/slots` and `/metrics` endpoints from
`$LOCALMODELS_STATE/runtime-index.json`. It reads `library/models/*.json` only
when that index is absent or invalid, and derives `/slots` and `/metrics` for
`llama.cpp` when an older kit omits them. Scrapes stay on loopback, disable proxies, bound each request,
and send a bearer token only when the configured key file is readable. Prompt and completion text from `/slots` is dropped. Engines that
do not expose the routes return a partial snapshot.

`internal/localmodels/hub_search.go` (`SearchCustomHub`) searches Hugging Face
and ModelScope in process. `hub=all` queries both with a short per-hub timeout
and returns the successful side plus `Warnings` when the other is unreachable.
Each search resolves its region once (`req.Region`, else `SIMPLEX_REGION`, else
Linger's `<home>/installer/region.json` derived only from an absolute
`LINGER_LOCALMODELS_STATE` plus legacy `runtime/region.json` `method: "user"`,
defaulting to `global`), and China-region searches try `hf-mirror.com` before
`huggingface.co`. Hub tokens stay in memory, are removed on cross-origin
redirects, and are scrubbed from errors. Repo probe, custom download, and
smoke-test stay on the Python CLI.

## 2×2 Version-Skew Compatibility (`linger` × `localmodels`)

Because `linger` and `simplex-localmodels` release independently (including
in-place `KitUpdater` swaps), every boundary contract must remain safe across
both `Old Linger + New kit` and `New Linger + Old kit`:

- **Single-writer file ownership**: Linger never writes or deletes files owned
  by `localmodels` (`$LOCALMODELS_STATE/region.json`, `runtime-index.json`,
  `library/models/*.json`, `{library,speech,tts}/jobs/*`,
  `{speech,tts}/runtime.json`); `localmodels` never writes Linger's private
  `<home>/installer/region.json`.
- **Additive-only decoders**: Go decoders for CLI JSON/JSONL and read-only disk
  fast paths accept minimal older payloads missing optional fields (such as
  omitted `source`, `sidecars`, or `capabilities`), ignore unknown
  extra fields from newer releases, degrade unknown extensible enums safely,
  and fall back to authoritative Python CLI `Refresh` on unknown future schema
  versions (enforced by `skew_compat_test.go`).

## Model source

`internal/localmodels/{source.go, byok_probe.go, byok_proxy.go, pi_profile.go}`
owns `model_source` commands (`status`, `test_byok`, `list_byok_models`,
`apply`) and the stateless `linger-computer-daemon model-source` CLI directly
in Go with zero Python and zero Bifrost on `subscription` and `byok` paths.
Commands run on their own goroutine so they never block Operation commands;
`apply` is serialized, maps timeouts to `MODEL_SOURCE_TIMEOUT`, scrubs
submitted BYOK API keys and recognizable credentials (`redact.Text`) before
errors leave the Computer, and logs structured refusal codes. Explicit `local`
model switches (`local_model_id` set) use the zero-Python disk + loopback
`/health` fast path (`EnsureLoadedByID`, `FastLoadedSpecsForApply`) when the
target model is already loaded and consistent with any cached snapshot,
refreshing catalog metadata asynchronously via `RefreshAsync()` (falling back
to synchronous `library status` when the cached snapshot is stale or
contradictory), and verify the resolved model without falling back to another
loaded model (logging redacted `model_source.target_mismatch` and refusing with
`MODEL_SOURCE_FAILED` on mismatch). `UnloadAllLoaded` similarly avoids
pre-unload and post-unload synchronous `library status` forks when on-disk
records cleanly identify loaded models (or prove none are loaded).

- **Subscription mode**: targets external official runtimes (`claude`, `codex`,
  `antigravity`) directly with empty managed profile environment overrides.
- **BYOK mode**: unified on Linger's bundled Pi (`runtime: "pi"`; legacy
  `claude`/`codex` BYOK requests and persisted state normalize transparently to
  `pi`). `byok_probe.go` validates URL/path/protocol/key, probes the configured
  endpoint (`check`, sending only protocol-required fields and surfacing
  sanitized upstream JSON error details on non-2xx responses), probes
  `openai-chat` endpoints for `/props` thinking-control metadata and streaming
  `response_format: json_schema` enforcement (`native_json_schema`:
  `supported_streaming` vs `supported_buffered` vs `unsupported`, so streaming
  `stream_deltas: true` voice calls only enable native `json_schema` when the
  endpoint emits incremental SSE chunks while non-streaming background calls
  enable it for both `supported_streaming` and `supported_buffered`; streaming
  `stream_deltas: true` calls requesting `reasoning_effort: "none"` on probed
  `reasoning_effort_none` BYOK endpoints promote to `"low"` so compact reasoning
  stays in `reasoning_content` instead of leaking into spoken content), lists
  `<baseUrl><path>/models` (`models`), and persists
  `<state>/byok.json` via `privatefs`. Standard OpenAI Chat Completions,
  OpenAI Responses, and Anthropic Messages (`/v1/messages`) endpoints wire
  directly into the unified `<state>/pi-home/.pi/agent/models.json` alongside
  any loaded local model providers (`localmodels-lib-*`) with zero proxy; only
  non-standard custom BYOK endpoint paths start a lightweight in-process Go
  loopback path-rewriter (`byok_proxy.go`, `127.0.0.1:0`, allowlisted paths,
  streaming flush). Saving BYOK does not unload loaded local models, and
  switching to local mode preserves the saved BYOK provider and any custom-path
  proxy so BYOK and local models coexist inside Pi. On startup,
  `ReconcileOnStartup` scrubs legacy Bifrost `CODEX_HOME`/`CLAUDE_CONFIG_DIR`
  and gateway fields from `model-source.json` in both BYOK and local modes,
  migrates Pi to `<state>/pi-home/.pi/agent`, performs one-time `/props`
  thinking-control and `response_format: json_schema` backfills for legacy
  private `openai-chat` `byok.json` files missing `thinking_control` or
  `native_json_schema`, and starts the custom-path proxy
  if the saved BYOK endpoint requires path rewriting.
- **Local mode**: unified on bundled Pi (`runtime: "pi"`), sharing
  `<state>/pi-home/.pi/agent` synchronized directly from `localmodels
library status`.

The BYOK summary carries `path` and `endpoint` only after a `runner.welcome`
that names the `byok_endpoint` service feature, and `ModelSourceStatus` sets
`direct_pi: true` only after a `runner.welcome` that names
`direct_pi_model_source` (so TeamHub and Web keep legacy Bifrost switching
semantics for older Daemons while enabling Pi-scoped BYOK/local switching and
cross-mode per-Agent assignment for direct-Pi Daemons). When `local_models` is
absent from the Computer config (pure-BYOK installs without the kit), the Daemon
prefers an absolute `LINGER_LOCALMODELS_STATE` before falling back to
`<state_directory>/model-source`. The Daemon re-reads `<state>/model-source.json` on every discovery tick to pin
`PI_CODING_AGENT_DIR` unconditionally to `<state>/pi-home/.pi/agent`
(`OverlayEnvironment` always keeps Pi isolated from `~/.pi/agent`, refuses
`mode: "subscription"` with `runtime: "pi"`, never injects `CODEX_HOME` or
`CLAUDE_CONFIG_DIR`, and always strips stale managed paths inherited from the
base environment so external subscription Runtimes stay unaffected) and
managed executable paths (`ResolveRuntimePathsWithBundled`, keeping bundled Pi
ready without harness provisioning and ignoring non-harness persisted Pi paths),
never falls back to cloud models in `local` mode (`agentRuntimeModel`), keeps
downloaded local models in Pi's catalog alongside any configured BYOK model
(`byokRuntimeCatalogs` and `PiCatalog.Merge`, both scoped strictly to `pi`;
whenever `localmodels-byok/*` appears in Pi's catalog, its display label is
applied and its reasoning efforts offer and default to `none` so no reasoning
effort reaches the endpoint until the owner picks a level), and never modifies
`codex` or `claude` catalogs. Before a Pi Run or model call,
`EnsureGateway` (`source_gateway.go`) verifies that any saved BYOK provider is
materialized in Pi's unified profile (and ensures the in-process custom-path
proxy is listening if that endpoint requires one), translating failures to
`network_error`, `byok_authentication_failed` (`authentication_required` for
older services), or `model_gateway_unavailable` (`execution_failed` for older
services). Pi Runs targeting a BYOK model (`localmodels-byok/*`, legacy
`localmodels/localmodels-byok`, or default model while BYOK is active) likewise
report upstream authentication failures (`authentication_required` / HTTP 401
or 403) as `byok_authentication_failed` (downgraded on the wire to
`authentication_required` for older Agent Services).

## Codex models cache

Signed in with ChatGPT, Codex blocks its first `thread/start` on a 4–5 s
download of the model catalog unless its `CODEX_HOME` holds a
`models_cache.json` fetched within five minutes. Every Context home, the model
session home (`model-invoke/codex-sessions/codex-home`), each one-shot call's
temporary home and the model-listing discovery probe's home are therefore
seeded by `internal/workspace/codex_models_cache.go`. It takes the newest
cache among the other Context homes, the model session home and the user's
source home that has the same `auth.json` account and the installed Codex
version, and writes it with `fetched_at` set to now. A home whose own cache is
still fresh is left alone. app-server refreshes the catalog online in the
background as soon as it starts, so the stamp only saves the blocking fetch.
API-key and signed-out homes have no account identity and are not seeded;
Codex does not fetch the catalog for them.

## Runtime system prompts

An Agent's instructions replace each Runtime's own system prompt, which would
otherwise tell the model it is a coding assistant and, for Claude, which Claude
model it is:

- Codex takes them as `baseInstructions`.
- Claude takes them as the initialize request's `systemPrompt`. Claude Code's
  own prompt lists Claude model IDs and names a Claude model, which a
  non-Claude model behind BYOK or a local model takes for its identity. Claude
  still sends its one-line Agent SDK preamble first. The Daemon ends the prompt
  with the working directory: Claude 2.1.322 also sends its environment
  (working directory, platform, date) as a separate system message, but an
  older supported release may put it only in its own prompt. The Claude
  settings also set an empty `attribution`, so Claude does not tell the model
  to sign commits and pull requests as Claude Code.
- Pi takes them as `--system-prompt`, which drops its built-in
  coding-assistant prompt, tool list and pointers to Pi's own docs.
- Antigravity appends them; see [Antigravity](#antigravity).

## Personal instructions

An Agent run follows only the instructions the Daemon gives it, never the
Computer user's own instruction files:

- Claude loads the Context's Skills through the `project` setting source,
  which would also load every `CLAUDE.md`, `AGENTS.md` and `.claude/rules`
  from the workspace up to the root, including the user's home. The Claude
  settings set `CLAUDE_CODE_DISABLE_CLAUDE_MDS`, so none is read.
- A Codex Context home takes the user's provider configuration but not their
  `AGENTS.md`, `AGENTS.override.md` or `instructions.md`; a copy an earlier
  projection left is removed. `instructions`, `developer_instructions`,
  `model_instructions_file` and `experimental_instructions_file` are dropped
  from the projected `config.toml` and its profiles.
- Pi runs with `--no-context-files`, and it always gets `--system-prompt` and
  `--append-system-prompt`, empty when there is nothing to pass, so it reads
  neither the user's `SYSTEM.md` nor their `APPEND_SYSTEM.md`.
- Antigravity runs each Context in an isolated Runtime home
  (`--gemini-dir <RuntimeHome>/gemini`, `--log-file <RuntimeHome>/acp.log`)
  seeded from the user's `antigravity-oauth-token` and `settings.json`, without
  personal `~/.gemini/config/mcp_config.json`, rules, or global skills copied
  into that home; workspace-level rules and skills still load normally.

The user's own Claude Skills and the Skills of plugins they installed are still
offered to Agents (`internal/workspace/claude_skills.go`).

## Shell text check

An Agent's shell rewrites text in double quotes, an unquoted heredoc, or a bare
word before a command reads it: `$1` to `$9` become empty and backquoted text
runs as a command, so `teamhub message send --content "$180"` sends `80`.
Before a shell command runs, the Daemon refuses a `teamhub` command whose
arguments, heredoc or here-string, or a pipeline stage that feeds it, hold such
text, and the refusal tells the Agent to pass the text on stdin with a quoted
heredoc (`internal/permission/shell_text.go`). Named variables such as `"$id"`,
`$(...)`, and the positional parameters of a shell function pass.

- Claude checks it in its tool policy, on both the PreToolUse hook and
  `can_use_tool`.
- Codex runs `linger-computer-daemon shell-text-hook` as a
  PreToolUse hook for every shell command. Codex on Windows runs PowerShell,
  so it gets no hook.
- Pi loads the managed extension (`extensions/pi-mcp.mjs`, alongside sibling
  modules including `pi-local-compaction.mjs`) for every Run. For Linger-managed
  local models, the Daemon computes a resident-shape-tracked local policy
  (`piLocalPolicy`) and injects `LINGER_PI_TOOL_OUTPUT_MAX_CHARS` (scaled from
  host RAM and context window, with encoded-blob spill guards, bounded
  `playground/.tool-output/*` read caps, and outline-preserving `SKILL.md`
  excerpts), `LINGER_PI_FAST_STOP=1` (terminating the Pi turn loop cleanly on a
  standalone successful final `teamhub message send` without `--continuing`),
  `LINGER_PI_SAFE_SEND_REWRITE=1` (allowing `shell-text-hook` to rewrite simple
  double-quoted `teamhub message send --content "..."` containing `$1`..`$9` or
  backticks into `--file - <<'LINGER_MSG_...'` via AST-verified
  `RewriteSimpleTeamHubSend`), and for compact local windows (`<= 64K`)
  `LINGER_PI_ZERO_LLM_COMPACTION=1` (deterministic zero-LLM fallback for
  automatic compactions); non-local models keep default behavior. While Pi
  streams `toolcall_delta` frames, the Daemon also emits throttled public-safe
  `activity.updated` progress (with redacted basenames for file edits) on the
  active composition activity. On
  POSIX, before a `bash` call runs, it runs the shell text check (for calls
  naming `teamhub` with `$` or a backquote) and permission review on the
  original (or safely rewritten) command, then prepends `pipefail` for bash and zsh (skipping
  unsupported POSIX `sh` fallbacks) only after the call is allowed. Under
  `pipefail`, a producer killed by `SIGPIPE` when a downstream reader closes
  early (such as `| head`, exit `141`) or a non-zero upstream stage (such as
  `grep` with no matches piped to `wc -l`) fails the pipeline; a command that
  wants to ignore upstream failures can run `set +o pipefail`. On Windows, when
  a non-WSL Git Bash runtime (bundled PortableGit or installed Git for Windows)
  is available and the connected Agent Service advertises `windows_git_bash` in
  `runner.welcome.service_features`, Pi exposes both `bash` (with `pipefail`,
  explicit `shellPath` via `LINGER_PI_GIT_BASH_PATH`, `MSYS_NO_PATHCONV=1`,
  `MSYS2_ARG_CONV_EXCL=*`, UTF-8 locale defaults, and `teamhub` → `teamhub.exe`
  dispatch) and `powershell` (overridden to set UTF-8 `$OutputEncoding` and
  console encodings); on bash-less hosts or older Agent Services, Windows Pi
  falls back to `powershell` only (skipping `pipefail`). Windows Pi also passes
  `LINGER_PI_SHELL_TEXT_HOOK` so the extension invokes
  `linger-computer-daemon shell-text-hook` for both `bash` and `powershell`
  calls (`powershell` passes `tool_name: "powershell"` and `powershell_51` for
  `teamhub` commands containing `"`, `<<`, or `$`), refusing
  POSIX heredocs (`<<'EOF'`), unescaped numeric dollar amounts (`$6` in
  `"$6.4M"`), and bash-escaped `\$` in double quotes, double-quoted
  here-strings (`@"..."@`), or bare words on all PowerShell versions, plus
  embedded double quotes in native `teamhub` arguments (outside PowerShell
  here-strings) on Windows PowerShell 5.1 (`powershell.exe`). Across `bash`, `powershell`, and
  `mcp__computer__ui_exec`, `pi-mcp.mjs` also runs a per-Run consecutive-failure
  loop guard (reset on `before_agent_start`, exempting `--help`/`-h`/`--schema`
  on shell tools and pure `ui.help(...)` on `ui_exec`, and never cleared by
  `mcp__computer__ui_reset`): shell tools warn on the 3rd consecutive failure
  and block after 5, while `ui_exec` warns on the 2nd identical failing script
  and blocks after 3 (`MCP_UI_IDENTICAL_WARN_THRESHOLD = 2`,
  `MCP_UI_IDENTICAL_BLOCK_THRESHOLD = 3`), warns on the 4th consecutive
  distinct `ui_exec` error and blocks after 6 (`MCP_UI_TOTAL_WARN_THRESHOLD = 4`,
  `MCP_UI_TOTAL_BLOCK_THRESHOLD = 6`), and blocks after 2 consecutive guard
  failures (`UI_NO_ACTION` / `UI_LOOP_GUARD`,
  `MCP_UI_GUARD_BLOCK_THRESHOLD = 2`) so repeated failing retries stop early.
  The same guard also stops a Run that keeps making the same calls of Pi's own
  tools and getting the same results, failing or not: when the last one, two or
  three calls (tool and input) have come round with identical results 3 times
  it adds one warning to the result, and after 5 rounds it blocks every call
  of that round until the Run does something else (`REPEAT_LOOP_WARN_THRESHOLD = 3`,
  `REPEAT_LOOP_BLOCK_THRESHOLD = 5`, `REPEAT_LOOP_MAX_PERIOD = 3`). A changed
  input or result ends the count. `mcp__*` calls are not counted and start the
  count over, since a UI or browser call can move something and still read the
  same; calls made by a script (`parentToolCallId`) are ignored.
  An automatic compaction (`threshold` or `overflow`) carries no instructions
  from Pi, so `pi-mcp.mjs` gives it the keep requirements an idle compaction
  gets from the Agent Service (`AUTO_COMPACTION_KEEP_INSTRUCTIONS`, the same
  text as `renderCompactInstructions()`; a node-services test holds the two
  equal), and the summary of a long Run keeps the latest requests, Task ids,
  produced files and the next step however the compaction started. A UI loop
  compacted without a model request (`buildZeroLlmUiCompaction`) asks for no
  summary and is left as it is.
  `pi-mcp.mjs` also guards automatic `session_before_compact` runs (leaving
  `reason: "manual"` on Pi's native path) with a 3-tier token admission check
  (`estimateCompactionTokens`), bounded 2-attempt compaction retries using soft
  and binary-search prefix clipping or bounded abortable backoff on transient
  transport/HTTP failures, carry-forward of `readFiles`/`modifiedFiles` across
  consecutive managed (`fromHook: true`) compactions, configured session
  timeout preservation with `maxRetries: 0`, transport-boundary `fetch`
  wrapping (skipped on SDKs that reject custom `fetch`) plus
  `onProviderStreamEvent` capture for real HTTP error status, `Retry-After`,
  pre-yield SSE error payloads, and socket/transport errors before SDKs flatten
  them, and Run-phase tracking across `session_start`, `before_agent_start`,
  `agent_start`, `agent_end`, and `agent_settled`. Unexecutable pre-run
  (`threshold` or `overflow`) compactions arm a one-shot `before_agent_start`
  abort and mid-run unexecutable compactions call `ctx.abort()` immediately,
  both emitting structured JSON on
  `ctx.ui.setStatus("linger.compaction_failure", ...)`
  (`{code: "context_too_long", status, reason, abortRequested: true, detail}`).
  Pre-run and mid-run transient compaction failures and post-run `threshold` or
  clean-reply `overflow` checks cancel cleanly without emitting a failure status
  or aborting, whereas post-run `overflow` failures after an error/`length`
  reply emit `linger.compaction_failure` with `abortRequested: false`. Across
  all Pi runs, `pi-mcp.mjs` (`registerKvCacheTelemetry`) also emits non-mutating
  per-turn KV prefix telemetry via `ctx.ui.setStatus("linger.kv_cache", ...)`
  (guarded against mid-stream `CacheWarmer` requests and falling back to SSE
  `timings.cache_n`/`timings.prompt_n` when `cached_tokens` is absent) so the
  Daemon logs structured `pi.turn.kv_cache` records distinguishing `polystrata`,
  `mlx`, `llama.cpp`, and BYOK/cloud providers. Outside
  prefix warm-up (`strataPinConfig`), `pi-mcp.mjs` also runs an
  incomplete-response guard (`registerIncompleteResponseGuard`) that tracks
  per-turn `before_provider_request` token limits (ignoring mid-stream
  background requests such as `CacheWarmer` while an assistant message is
  streaming) and converts `stopReason: "length"` output-cap truncations—and any
  `length`-truncated response containing tool calls—into a terminal
  non-retryable `stopReason: "error"` in `message_end` before Pi's tool loop
  can run or emit synthetic failed tool results, preserves `usage` and the raw
  transcript entry for diagnostics, and appends a `context_edit`
  (`replacement: null`) on `turn_end` so the truncated response is omitted from
  future model context and post-run overflow compaction/retry; non-tool-call
  context overflows remain `stopReason: "length"` for Pi's overflow compaction
  recovery. Daemon preserves abort-grace handling on `stopReason: "aborted"`,
  clears buffered assistant output and trailing text on failed or aborted
  messages while keeping `usage`, failure codes, and diagnostics, and only maps
  an aborted turn to `context_too_long` / `contextWindowExceeded` when
  `abortRequested: true` (while caller cancellation still takes precedence and
  clean replies are preserved).
- Antigravity runs the same `permission.ShellTextRewritten` check inside its
  managed `PreToolUse` hook for `run_command` (except on Windows, where shells
  are PowerShell), returning `{"decision":"deny","reason":...}` so the model
  reads the refusal directly and `{"decision":"allow"}` otherwise so ACP
  `session/request_permission` review still runs.

A hook that cannot run lets the command through.

## Runtime discovery

- Discovery searches the `PATH` the user's terminal has: `$SHELL -lic`
  prints it within two seconds. When that read fails or times out, the
  last `PATH` the same shell printed is used. With none, the user's own
  install folders come first. The common install folders are always
  searched too: Homebrew, `~/.local/bin`, `~/.claude/local`,
  `~/.npm-global/bin`, Volta, Bun, every nvm Node's `bin` (newest first),
  fnm's default Node, pnpm's global bin, and `%APPDATA%\npm` on Windows.
- When a CLI is not on `PATH` or in those install folders, discovery also
  checks platform desktop app bundles: on macOS, `Codex.app` and
  `ChatGPT.app` (`Contents/Resources/codex-cli/bin/codex`), `Claude.app`
  (`Contents/Resources/claude`), and Claude Desktop's versioned
  `~/Library/Application Support/Claude/claude-code/<version>/…` (newest
  semver first, preferring `.verified` bundles); on Windows, Claude Desktop's
  `%APPDATA%\Claude\claude-code\<version>\claude.exe`.
- Every 15 seconds the monitor rechecks sign-in. Every fourth tick it runs a
  full discovery, but not while an Operation runs.
- On every tick it also searches again for each Runtime that was not
  installed or too old. When an executable appears, or a new file replaces
  the old one, it runs discovery for those Runtimes alone at once, even
  while Operations run, because none can run on them. An install or upgrade
  therefore shows within one tick.

## Antigravity

Interactive Agent Runs use the Antigravity CLI (`agy`) through its Agent Client
Protocol (ACP) server, `agy acp`: JSON-RPC 2.0 over stdio, one object per line.
Background `model_invoke` calls run isolated headless `agy` processes
(`--input-format text|stream-json --output-format stream-json`, with native
`--json-schema` for structured outputs, stderr OAuth prompt circuit-breaking so
signed-out runs fail immediately instead of waiting for a browser login, and an
automatic retry with `--settings '{"modelProvider":"gemini"}'` when Google
sign-in is absent and `GEMINI_API_KEY` or `GOOGLE_API_KEY` is present).

- Discovery runs `agy --version`, then an ACP `initialize`, then an empty
  `session/new` in an isolated temporary directory seeded with the user's
  `antigravity-oauth-token` and `settings.json`. The resident Daemon (and the
  control CLI when a validated private state directory exists) allocates each
  probe directory under `<state>/operation-tmp` (falling back to the OS
  temporary directory when no private temp base is configured), and reports
  local probe environment preparation failures as `RUNTIME_DIAGNOSTIC_FAILED`
  (logging `runner.runtime_probe.prepare_failed`,
  `runner.runtime_auth.prepare_failed`, or
  `runner.runtime_models.prepare_failed`) rather than `RUNTIME_INCOMPATIBLE`.
  ACP's authentication-required error (`-32000`) on `session/new` means signed
  out. No prompt is sent, so a probe stores no conversation.
- When `session/new` needs authentication and the environment carries
  `GEMINI_API_KEY` or `GOOGLE_API_KEY`, the adapter selects the
  `gemini-api-key` method once and retries. A Google sign-in is never
  replaced by a key.
- The model catalog is the session's `model` config option: one model per
  family. A family's reasoning efforts are the levels its
  `<family>-<level>` entries in `availableModels` name, and each model's
  `ContextWindow` comes from explicit ACP `usage_update.size` notifications
  (switching families via `session/set_config_option` during discovery, then
  verifying deferred or deduplicated models on fresh sessions against an
  alternate-size anchor without timer-based carry-forward). A Run selects them
  with `session/set_config_option` (`model`, then `thought_level`).
- Each Antigravity Context gets an owner- and scope-isolated Runtime home under
  `<RuntimeHomeRoot>/antigravity/<hash>` (`--gemini-dir <home>/gemini`,
  `--log-file <home>/acp.log`), plus per-Agent redacted
  `runner-diagnostics.log`. `PrepareAntigravityRuntimeHome` seeds
  `antigravity-oauth-token` and `settings.json` from the user's
  `~/.gemini/antigravity-cli`, preserves in-home OAuth token refreshes while
  the user's source digest stays unchanged, and retires a parked resident for
  that home before mutating any seeded file.
- Turn outcomes report `Outcome.CompactionCount` by counting newly appended
  completed `CHECKPOINT` entries in the session's
  `<appDataDir>/brain/<sessionID>/.system_generated/logs/transcript.jsonl`
  (opened via `os.OpenRoot` without following symlinks). Terminal Run usage
  stores canonical providers in the local ledger, reports `reasoning` tokens,
  and uses `provider: "antigravity"` when `runner.welcome`'s `service_features`
  names `antigravity_usage_provider` (downgrading to `"unknown"` on outgoing
  delivery and replay for older Agent Services). Pi terminal Run usage likewise
  reports `provider: "pi"` when `pi_usage_provider` is welcomed, and both Pi
  and Claude report `reasoning` tokens on Run usage. `model_invoke` reports
  unified total `input_tokens` (including cached reads and cache writes) across
  all Runtimes, preserves `usage` on failed/timed-out/limited and
  oversized-frame outcomes, and gates optional `input_includes_cached`,
  `cache_write_input_tokens`, and `reasoning_tokens` behind
  `model_invoke_usage_details`; `session_compact` gates optional `model`,
  `usage`, and per-model `usage_entries` behind `session_compact_usage`.
- Residency-capable `agy acp` servers (those advertising both `session/list`
  and `session/resume` during `initialize`) park in `antigravityResidents`,
  keyed by Context. Room-presence `provider.prepare` runs `initialize` followed
  by `session/list` with zero MCP servers so both blank and historical rooms
  warm up without creating empty conversations; the first Run adopts the
  parked process and opens `session/new` or `session/resume` directly.
- Between turns, a cleanly completed resident keeps its `agy acp` process
  parked and routes HTTP MCP servers through a loopback `mcpFront` that
  answers 503 while parked and rebinds to each Run's upstream URLs on reuse.
  Changing `systemPrompt.append` hot-updates via `session/resume` with an empty
  `mcpServers` list so existing MCP connections are not duplicated; changing
  `model` or `thought_level` hot-updates via `session/set_config_option`.
- A parked Antigravity process is recycled on MCP server set changes, stdio
  MCP configurations, executable/working-directory/environment/skill/auth file
  changes, logout or re-login diagnostics transitions, Agent stop or removal,
  and Daemon shutdown. Cancelled, timed-out, failed, or background-continuation
  turns never park and confirm process-tree exit.
- Idle session compaction (`session_compact`, Computer 0.66.0 or later) takes a
  parked Antigravity process (never an unadopted pre-start), rejects every
  `session/request_permission` (and denies `run_command` via `PreToolUse` on
  POSIX) during the compaction turn, submits `/compact <instructions>` over ACP
  while its `mcpFront` stays unbound, and verifies compaction deterministically
  from `CHECKPOINT` entries appended to the session's JSONL transcript via
  symlink-safe `runtimehistory` openers (never from model prose). It records the
  first positive `usage_update` `used` value as `pre_tokens`, parks the process
  back only when the turn ends cleanly with no open tool calls and a valid
  release fence, and otherwise retires the process before returning.
- Managed Antigravity hooks (`--add-dir`) canonicalize their temp directory path
  via symlink resolution and keep the loopback callback URL unquoted on Windows
  (wrapping the full command in outer quotes only when the Daemon executable
  path contains `cmd /c` special characters `&<>()@^|`) so `cmd /c` preserves
  quotes around the executable path.
- Legacy `agy` installations that lack `session/list` or `session/resume`
  report `not_eligible` on `provider.prepare` and fall back to a one-shot
  process per Operation using `session/load` (dropping replayed history). An id
  Antigravity has not stored is not a usable session: `session/load` accepts it
  with zero replayed prompts and `session/resume` rejects it with a JSON-RPC
  error, so both return `session_not_found` and let Agent Service clear the
  persisted session and restart cleanly in a fresh native session with recent
  messages. A resumed Run still reports its turn-started event before session
  restore, and a Run yields to the scheduler only after native work.
- On a fresh `run.start` that names `previous_session` (wire field gated on
  Computer `0.63.0` or later; pre-numbered Daemon builds wrote
  `./playground/.previous-context.md`), the provider executor reads the
  superseded native session through `runtimehistory`, writes a bounded, redacted
  Markdown tail to `./playground/.previous-context/<idx>.md` (1-based numbered
  snapshots `1.md`, `2.md`, ... preserving prior snapshots across restarts and
  when no transcript is available), and appends the actual exported path to the
  turn's `<system-reminder>` only when the file was written.
- A tool call is named by Antigravity's own tool name, such as
  `run_command`; its title is the whole command line, which the call's
  redacted input already shows.
- `run_command` moves a command that outlasts its `WaitMsBeforeAsync` to the
  background and ends the turn with `end_turn`. Once the command finishes,
  Antigravity continues on its own with no new prompt. The process stops when
  the Run ends, which would kill the command and lose the reply. So a turn
  that ends with an open tool call keeps the Run open. The Run ends once no
  tool call is open and the session has sent nothing for 15 seconds. ACP has
  no event for the end of such a continuation. If `agy` exits during the wait,
  the Run fails. The wait ends after 30 minutes, because a backgrounded
  server never finishes and a Run has no time budget.
- The Run's reply is its last text message, even when tool calls follow it,
  because Agent Service reads the reply from the stream the same way.
- The Daemon's instructions go in `_meta.antigravity.systemPrompt.append`, and
  its MCP servers in the session's `mcpServers`.
- `session/request_permission` goes to the Run's permission review when the
  Context has one, with `execute` calls reviewed as shell commands from
  `rawInput.CommandLine`. A completed `run_command` whose `rawOutput.exit_code`
  is not zero finishes as failed. Otherwise
  the adapter selects the allow option, as the Runtime runs with the Agent's
  full local authority.
- Antigravity can report a model or preflight error (such as a rejected API key
  or unsupported region) as plain text and end the turn with `end_turn` without
  emitting model usage or any tool, thought, or plan activity. Because a normal
  model turn reports usage or activity, the adapter fails such a Run, retires
  the process instead of parking it, and surfaces the trimmed redacted notice in
  `failure.detail` when the Agent Service announces `runtime_failure_detail`.
- Managed Antigravity hooks (`PreInvocation`, `PreToolUse`, and `Stop`) bridge
  back to the Daemon over a loopback endpoint (`AntigravityHookTimeout` = 15s).
  Resident `hooks.json` scopes `PreToolUse` to `"matcher": "run_command"` on
  POSIX (enforcing `ShellTextHook` during normal turns and denying `run_command`
  during compaction) and omits resident `PreToolUse` on Windows where
  `ShellTextHook` is inactive. On an idle `Stop` (`fullyIdle` true/omitted, no
  error, and normal `NO_TOOL_CALL` termination), the turn invokes `StopHook`
  and answers `{"decision":"continue","reason":...}` on block, guarding against
  repeat blocking via `continuationActive || executionNum > 0 || stopHookBlocked`.
- Native history reads (`runtimehistory.InspectAntigravity`, Computer 0.67.0 or
  later) read bounded, symlink-checked `transcript.jsonl` files under
  `<RuntimeHome>/gemini/antigravity-cli/brain/<sessionID>/.system_generated/logs/`
  first and fall back to `~/.gemini/antigravity-cli` for pre-upgrade sessions
  (never falling back on symlink or invalid-session errors) for both
  `debug_history` and `.previous-context/<idx>.md` export, with `thinking` redacted as
  `reasoning_content`, and are served over `debug_history` only when
  `runner.welcome`'s `service_features` names `antigravity_history`.
  Because `agy`'s `transcript.jsonl` currently omits ACP `toolCallId` and
  `turn_id`, Antigravity native history serves Debug History, Agent Memory, and
  `.previous-context/<idx>.md` export (TeamHub per-Message/Run activity linking
  requires persisted turn or tool call IDs).
- Background model calls (`execute` `model_invoke`, Computer 0.67.0 or later)
  run isolated headless `agy` (`--input-format text|stream-json --output-format stream-json`,
  `--disable-slash-commands`, `--json-schema` for non-streaming structured outputs,
  and a sealed `PreToolUse` hook denying all tools or allowing only `finish` when
  `--json-schema` is active) inside an isolated `--gemini_dir` seeded with user OAuth
  token and settings while preserving `HOME`/`USERPROFILE` for OS keyring auth, leaving
  `~/.gemini/antigravity-cli` untouched. Streaming structured calls (`stream_deltas`,
  such as cascaded live voice) omit `--json-schema` and embed the JSON schema once in
  the cached instructions so `agy` streams `text_delta` incrementally instead of
  buffering behind an internal `finish` tool call and `PreToolUse` hook subprocess.
  Calls naming a `session_key` reuse resident processes in `AntigravityModelSessions`
  (`model-invoke/antigravity-sessions` under the state directory); workspace mode
  answers `unsupported`. Local Skill scans and local models do not support Antigravity.
- The Gateway hello leaves out the Antigravity diagnostic while `agy` is not
  installed, so such a Computer still connects to an Agent Service released
  before Antigravity support. When `agy` is installed later, the next
  diagnostics update reports it and the Gateway adds its Runtime
  Registration, so no restart is needed. Once `agy` is installed, the Agent
  Service must run this release first. The control API and `runtime check` keep reporting
  Antigravity as not installed.

## Frozen source

The daemon implementation is intentionally maintained as a frozen in-repository
snapshot. It does not implement automatic upstream updates; changes are reviewed
and versioned as part of the Linger Computer daemon.

## Windows host boundary

On Windows a named pipe private to the current user carries the same HTTP control
interface. The pipe name comes from the state directory's absolute path, with
forward slashes, as a lowercase SHA-256 digest. Private files are checked against
the current SID and ACL, not POSIX permission bits. Writing a separate credential
does not change the permissions of an existing parent directory.

Private targets themselves remain strictly owner-only (protected DACL granting
access only to the current user and `SYSTEM` on creation; validation accepts
the current user, `SYSTEM`, and `BUILTIN\Administrators`), reject reparse
points and multi-link files, and require the owner to be the current user or,
when that user is an administrator (via active or UAC-linked token),
`BUILTIN\Administrators`, which owns what an elevated process (Run as
administrator, the built-in Administrator) creates. Ancestor directories are
pinned open without `FILE_SHARE_DELETE` while opening the target to prevent
concurrent rename races and are checked only for links/reparse points and
directory type (plus rejecting UNC paths and NTFS alternate data streams),
without checking ancestor ownership or ACLs, so nested folders on Windows data
drives such as `D:\program\Linger` are accepted.

Process recovery uses the creation time and a held process handle, so a reused
process ID is never mistaken for the original. Ordinary tasks are held by a Job
Object; managed services are held by a separate supervisor process. An upgrade
must keep the old program directory that still hosts a supervisor.

`linger-computer-daemon.exe platform` reads one JSON request from standard input.
`action` selects a file-permission, process-recovery, service-cleanup or Runtime
diagnosis operation. Standard output returns only JSON; errors go to standard
error with a non-zero exit code. This entry does not start the Daemon, and
credentials never appear in command arguments.

Run native acceptance from the repository root with
`scripts/check-local-computer-windows.ps1`. Its fixtures cover ACLs, named pipes,
process trees, managed services and the three Runtime protocols. A cross build
only shows that the source compiles; it does not replace native Windows
acceptance. Multi-line arguments that the generic batch launcher cannot express
fail explicitly. The official npm launcher calls Node directly; prompts still go
through the standard-input protocol.

## Controlled desktop and browser tools

Each Operation with installed drivers exposes two Model Context Protocol (MCP)
tools, `computer.ui_exec` and `computer.ui_reset`. The Daemon keeps the native
desktop service and the Playwright browser service private. On Pi, `computer`
registers with `exposure: "direct"` alongside any other managed loopback MCP
servers and sorts lexicographically at the tail of `tools[]`, keeping tool
declarations identical across `WarmupPiPrefix` and every turn of a Run while
`ui_exec` carries a compact OS-scoped negative-routing stub and injects the full
`ui_guide` playbook lazily on the first call. Each nested action keeps its
original permission check, arguments, evidence collector, operation lease and
receipt.

`ui_exec` runs an async JavaScript function body. The bundled Node child hosts
QuickJS compiled to WebAssembly. A separate engine compiles the script. The
execution engine has no filesystem, network, process or module loader, and it
rejects dynamic code evaluation. The Daemon limits memory, runtime, call count
and output. Only the explicit `state` object is intended to persist between
calls within one Operation. Settled script errors (including `SyntaxError`s and
ordinary runtime throws with no unawaited calls or resource-limit breaches)
preserve the QuickJS guest VM, `state`, and window caches without bumping
`generation`; unsettled script errors (unawaited calls or call, sleep, output,
protocol-frame, or heap limits) reset `state` in-process by disposing and
recreating the guest VM (reusing the compiled WASM module and bumping
`generation`), while timeouts, cancellations, fatal errors, and RSS breaches
terminate and replace the Node child. `ui_reset` discards
`state` and image handles without clearing unknown action records, the
`UI_LOOP_GUARD` identical-failure streak (which warns on a second identical
failing script+error and blocks a third identical retry before dispatch), or the
zero-action streak (`UI_NO_ACTION` on a 2nd zero-action call before any driver
action or a 4th after one, escalating to `UI_LOOP_GUARD`/`stop` on the 3rd
before any driver action, the 5th after one, or a repeated identical zero-action
script; pure `ui.help(...)` calls remain exempt).
Applications and action records survive a reset. An unknown write outcome
blocks further writes to its driver in this Operation. Every `ui_exec` and
`ui_reset` result lists the Operation's unknown actions. Failed `ui_exec`
replies include a deterministic `escalation` field (`"retry"` when safe to
adjust and retry, `"use_different_tool"` when another tool or channel such as
`humanlike-browse` is required—including `UI_NO_ACTION`—, `"ask_user"` for
permissions, screen locks, user takeover, or browser connection prompts, and
`"stop"` when a write must not be replayed—including `UI_LOOP_GUARD`,
`COMPUTER_ACTION_UNKNOWN`, `COMPUTER_INPUT_PARTIAL`, `COMPUTER_POLICY_DENIED`,
`COMPUTER_INPUT_BUDGET`, and `COMPUTER_SITE_COOLDOWN`) alongside an optional
UPPER_SNAKE `error_code` when a driver or guard produced one. Before dispatching a
browser click, the patched Playwright driver verifies target freshness and runs a
hit-test occlusion check (piercing open Shadow DOM, honoring non-interactive
`<label>` associations with dispatch-time recipient verification, skipping
`pointer-events: none` layers, verifying parent-frame occlusion on transformed
iframes, and attempting a center scroll to escape sticky headers): detached or
hidden targets fail fast with `COMPUTER_STALE_SNAPSHOT`, while covered targets
refresh the ARIA snapshot before reporting `COMPUTER_TARGET_OCCLUDED`
(`escalation: "retry"`, `not_dispatched` receipt, redacted and allowlisted
structured `occluder` role/name/ref and overlay controls matching the attached
fresh snapshot while preserving QuickJS `state`; pass `{force: true}` when the
connected browser driver advertises `force` in `browser_click` to bypass).
Retained images share
a 12 MiB budget; once it is spent, an action returns a text note in place of
its image until `ui_reset`, so a completed action never reports an error.

Use `await ui.page(url)` for a managed browser, `await ui.app(nameOrBundle, opts?)`
for a high-level desktop app handle (reusing a running window matched by
`app_name`, caching the resolved `{pid, windowId}` across `ui_exec` turns with
automatic rediscovery on failure, launching by name or bundle ID when absent,
and following open modal dialogs via structured `_meta.modal_window_ids`
metadata), or `ui.window(pid, window_id)` for a specific macOS or Windows
window. Use `ui.computer.list_windows({app: appName})` to discover a named
window and check its title (on macOS, tiny `<=40px` helper overlays are stripped
alongside driver/ScreenCaptureKit helpers, and filtered `list_windows({pid|app})`
calls also include visible named layer-3 floating utility panels such as
`Adjust Color` while `ui.app()` keeps preferring ordinary layer-0 windows).
`await ui.page(url)` (and alias `await ui.page.open(url)`) navigates and returns
the observation itself directly from `browser_navigate`'s trailing `### Snapshot`
block without a second full-page `browser_snapshot` round trip (supporting
`text`, `url`, `title`, `observe()`, `snapshot()`,
`waitFor(targetOrPredicate, opts?)`, `expect(target, opts?)`, `click`, `type`, `select` accepting scalar
values or `string[]`, `fill`, and `screenshot()`), fast-failing immediately on
`[disabled]` targets or strictly non-editable `type` roles (`separator`/`img`/
`progressbar`) before calling Playwright, and performing a single event-aware
`<=200ms` settle wait after `combobox` actions when popup options or `[expanded]`
state have not yet rendered; `await ui.humanPage(homeURL, opts?)` provides an isomorphic
cross-OS zero-CDP entry for watched/signed-in sites (`humanlike-browse` `1.4.0`),
reusing the opened `{pid, window_id}` session across turns per origin
(preserving the active session across error-triggered runtime resets unless
cleared explicitly via `ui_reset` or the window disappears), routing macOS
everyday Chrome `type`/`setValue` directly through `set_value`, refusing
synthetic keys on everyday Chrome with `COMPUTER_KEYS_REFUSED`, supporting
Windows background UIA and Linux active-window `click_element`/`set_value`/`scroll`,
exposing `reportBlocker(kind, url?)` on both `ui.page` and `ui.humanPage` views,
and pre-validating non-empty input before submit in `fillAndSubmit(...)`;
`await ui.window(pid, window_id).observe(opts?)`
and `await view.observe(opts?)` return the visible text and actions (`text`,
`observe(opts?)`, `waitFor(targetOrPredicate, opts?)`, `expect(target, opts?)`, `click`, `clickAt`, `clickMany`, `type`, `setValue`, `paste`, `press`,
`hotkey`, `scroll`, and `screenshot()`), while `ui.window(pid, window_id).screenshot()`
also captures a coordinate-grounded screenshot directly without requiring a prior
`observe()`. `waitFor` (also on `ui.page`, `ui.app`, and `ui.humanPage`, capped at `15s` / `25` polls) compresses async UI waits (string substring, `[role, name]`, `{text, role, name, gone, absent, enabled}` where `absent` aliases `gone`, or predicate function) into one `ui_exec` turn, aborts immediately on `bot_wall` or `window_closed`, refuses to match (including `gone`/`absent`) on structurally unreadable views (`window_other_space`, `window_offscreen`, `_meta.degraded_reason` including Linux `accessibility_off`, `_meta.window_tree_empty` / empty window trees, or empty page YAML snapshots, surfacing the unreadable reason on timeout), and uses lightweight pinned-window polling (`wait_poll` on macOS/Windows `ui.window`/`view`/`humanPage` waits skips per-poll macOS `modalPanels` lookups while `ui.app().waitFor` keeps modal discovery, and snapshot row eviction preserves every window's current snapshot). Read-only post-write assertions via `expect(target, opts?)` (on `ui.page`, `ui.humanPage`, `ui.window`, and `ui.app` views and handles) accept a string, `RegExp`, or structured predicate (`{text, notText, url, title, role, name, value, checked, selected, disabled, gone, exists}`) with `{timeout, interval, soft}` options (default `3000ms`, capped at `15000ms` with bounded polling backoff, first-read and per-poll revision freshness checks, call/sleep budget guards preserving QuickJS `state`, and zero write replays or window-switching/app-launch side effects). `expect` reads a full unfiltered view before evaluating partial/filtered/header-only views, refuses absence checks (`gone`, `exists: false`, `notText`) on truncated or omitted-controls desktop trees, resolves `humanPage` `url` strictly from live location/address-bar metadata without falling back to the initial launch URL or in-page links, evaluates full in-sandbox text (excluding `humanPage` advisory notes), scopes `text` to the matched control whenever control fields are specified, refuses to pass on structurally unreadable views, returns the fresh matched view on success (or `{ok, view, expected, actual, diff, alerts, elapsedMs}` with sensitive values redacted and nested `view.text` capped strictly to `<= 12 KiB` including any truncation notice when `{soft: true}`), and on timeout throws `COMPUTER_EXPECTATION_FAILED` (`escalation: "retry"`, preserving QuickJS `state` and window caches) with sensitive field and descendant values redacted across the bounded `<= 4096 B` `expectation` payload, visible `alert`/`status`/`dialog` lines, attached latest view text, and `last_results`. When a default text-only full `get_window_state` on macOS or Windows returns a live `snapshot_id` with zero non-chrome content controls (e.g., custom-drawn canvases or image/3D viewports), the Daemon automatically merges a single 1:1 logical-grid screenshot into the same response. `view.click(...)` accepts `(role, name)` (matching quoted titles or macOS parenthesized AX descriptions such as `AXButton (All Clear)`), `[role, name]` tuples, numeric index `n`, explicit `snapshot_id:N` tokens, or
logical window coordinates `{x, y}` / `[x, y]` with optional `{visual, delivery_mode}`;
`view.clickAt(x, y, opts?)` and `app.clickAt(x, y, opts?)` dispatch window-relative
logical pointer clicks on macOS and Windows (`app.clickAt` requires a fresh
`app.observe({screenshot: true})` or `app.screenshot()` on the current computer
revision, re-verifies live window ownership via `list_windows({pid})` against
concurrent revision invalidation, and preserves explicit secondary/floating-panel
window pinning across chained `app.clickAt` calls; Linux desktop handles reject
window-relative `clickAt` because Linux pointer coordinates are screen-relative);
`view.clickMany(targets, opts?)` batches up to 20 clicks per `run_actions` call
with one final readback (pass `{screenshot: true}` for a final image). Snapshot-independent
keyboard helpers (`view.press`, `view.hotkey`, `view.paste`, and single-argument
`view.type(text)`) can be chained without reassigning `view`, and `press`/`hotkey`
normalize variadic or `cmd+s` chord strings. Direct browser refs accept `"e4"`,
`"ref=e4"`, or `"[ref=e4]"`, and desktop window targets also accept bracketed
`"[18]"` or prefixed `"e18"` indices alongside plain numeric indices (and
`click`/`hover` accept an optional trailing label alongside a direct ref).
`app.openSheet(path, opts?)` and `app.saveSheet(path, opts?)` drive native
Open/Save file sheets across macOS, Windows, and Linux using parsed structural
accessibility rows and `windowRowCaches` (including macOS `Cmd+Shift+G`
Go-to-Folder navigation and localized `id=open-panel`/`id=save-panel`/`id=OKButton`
panels). Returned browser page views and failed-action browser context show only the live
viewport plus a `- Viewport:` line counting off-viewport elements while `v.text`
inside QuickJS retains the whole page by default; scripts on long pages can also
opt into in-page CSS-safe viewport pruning with `{scope: "viewport"}` on
`ui.page(url, opts?)`, `v.observe(opts?)`, and `v.snapshot(opts?)` (skipping
off-viewport iframes and clipped subtrees while preserving `position: fixed`/
`sticky` overlays, `display: contents`, and `overflow: visible` protruding
descendants, with `await v.full()` escalation and single-shot automatic full-page
escalation when an off-viewport locator misses before any write is dispatched).
Returned dense page and window observations automatically render a
compact interactive view (`<= 250` items, preserving headers, dialogs, critical dialog/footer controls, focused/selected/checked/expanded/active
rows, form inputs, headings, and concise leaf previews while stripping structural
wrappers, redacting sensitive values, budgeting multi-cell and Linux multi-column table rows as atomic units (keeping unnumbered `AXStaticText` row labels), and folding the middle of long desktop list/table/outline/sibling runs with `... (N middle rows omitted) ...` markers that retain head, stateful rows with neighbors, and tail with original `[N]` indices; pass `{compact: false}` or call `await v.full()` for uncompacted model
output) and verbatim returned text/observations are capped at 12 KiB for the model
(using tail-preserving accessibility tree compaction when an uncompacted window tree
exceeds the cap, while `v.text` inside QuickJS always retains the full snapshot),
error `last_results` entries cap embedded text at 2 KiB so failed turns never
leak full snapshots, `ui.help("<namespace>")` strips verbose per-property prose
while keeping valid JSON schemas (`type`, `required`, `enum`, `items`) to keep
16K–32K local models within context limits, `ui_exec` enforces an 8 s minimum
execution budget (`minUIExecutionBudget`, adding a 7 s dispatch reserve) and
includes `"error"` inside failed `structuredContent` envelopes so MCP clients
surface the exact error reason, and `ui.window()` / `ui.app()` expose
`bringToFront()` / `bring_to_front()` (preserving the current `view` revision on
`v.bringToFront()`, and supporting `app.bringToFront()` and variadic/chord/object
`app.hotkey(...)` on zero-window macOS app handles with a `150 ms` Launch Services
reopen fallback under the foreground focus gate). Text-only macOS window snapshots
derive fallback `effectiveWindowBounds` from the root `AXWindow` frame when
`window_bounds` is omitted and annotate active `AXRadioButton` / `AXCheckBox` rows
with `[selected]` / `[checked]`. On macOS, keyboard input targeting an active layer-8 modal
panel routes through desktop-scoped HID events after `focusApp` verifies the
target app is frontmost and the panel is on screen; background clicks targeting menu bar items
(`AXMenuBarItem` / `AXMenuItem`) that `cua-driver` refuses with
`element_outside_target_window` automatically retry in foreground mode under the
focus gate; background launches and background inputs re-check and silently restore
the user's previous frontmost app after post-action readback settles (and at
`run_actions` batch boundaries) so delayed self-activation by wxWidgets/AppKit
dialogs does not leave the target app stuck in the foreground. On both
macOS and Windows, post-input unchanged/reindexed/unavailable readbacks (on both
single inputs and `run_actions` batches — including explicit-screenshot full
readbacks — seeded from `list_windows` and `launch_app`, including `agent_browser`)
probe for newly opened same-PID windows (including named non-helper macOS
layer-3 floating panels, tracked independently from unfiltered window lists;
newly opened layer-0 windows enter `_meta.modal_window_ids` only when an
unobserved shallow `cua-driver` `get_window_state` probe confirms top-level
`AXSheet`/`AXDialog`, `subrole=AXDialog`/`AXSystemDialog`/`AXModal`, `modal`/`modal=true`, or
`id=open-panel`/`id=save-panel`/`id=GoToWindow` semantics outside quoted attributes — failing closed on
ordinary windows without modal/dialog semantics, which still emit
`NEW_OWNED_WINDOW` — while confirmed layer-8 modal panels always take
precedence). Filtered
macOS `list_windows` records known ordinary windows (including minimized ones)
and merges visible floating panels before off-screen filtering, and
`bring_to_front` overlay recovery fails closed if modal panel probing fails or
no verified overlay/floating panel sits above the target window. `observe({screenshot: true})` attaches
both the accessibility tree and screenshot; once a complete unfiltered window
tree has been delivered to the model, subsequent unfiltered `observe()` calls
automatically pass `since: "latest"` across turns (pass `{full: true}` to force
a full tree). Returning an
observation object (`return v;`) emits `v.text` verbatim ahead of the summary
JSON and strips duplicate text copies from `value.content`. Call
`view.click(role, name)` on that observation and use its returned view for
the next step. A newer driver call in the same namespace expires the previous
observation. In a browser, `view.fill(fields)` resolves
all named fields against one observation before sending the driver call. If an
action has no browser snapshot, the helper obtains one. Use `ui.help("browser")`
or `ui.help("computer")` for the underlying methods. `ui.emit(result)` selects
text or native images for the model; the script receives opaque image handles.
`console.log` lines join the same output. A script that emits no image and
returns an observation holding screenshots delivers those screenshots too. A
result with an image part carries no `structuredContent`, because Codex shows
the model `structuredContent` in place of `content` and would drop the image;
its last text part is the same summary.

For a browser row `generic [ref=...] [cursor=pointer]: text`, use
`view.click('generic', exactVisibleText)`. The role and visible text must
match exactly one control.

For coordinate input, capture a PNG CSS-pixel viewport (`return await view.capture()`,
or pass `{som: true}` / `{grid: N}` for non-destructive host-rendered coordinate
rulers and labeled Set-of-Mark grid cells `A1..`, or call
`return await view.zoom({x, y, width, height}, {som: true})` for a zoomed crop
with full-viewport logical coordinates). Oversized captures (`>1280px` long edge)
are downscaled aspect-ratio-preserving for delivery while retaining full-resolution
source pixels for `zoom()`. Returning the image or zoomed viewport crop (or
selecting it with `ui.emit`) authorizes a single click within the delivered region
once the successful reply includes the image (`clickAt(x, y, {visual: 'always', som: true})`
overlays the post-click frame directly; desktop `v.zoom(rectOrControl, {som: true})`
supports both rectangles and AX element targets). Text snapshots, discarded
images, element or full-page screenshots, and device-pixel screenshots cannot
authorize a click. In the next call click directly via
`return await ui.clickAt(x, y, {visual: 'always'})` (or pass an explicit
captured token via `await ui.page({viewportObservation: state.viewport}).clickAt(x, y, {visual: 'always'})`).
Coordinates are nonnegative integers from the viewport's top-left corner.
The raw `ui.browser.mouse_click_xy({x, y, expectedObservation})` uses the same
guard. The driver checks a clipped 17-by-17 CSS-pixel area against the
delivered PNG. Window scrolling, viewport changes, or a changed scroll
offset in a container covering the point require a fresh capture.
Unrelated animation and sidebar scrolling can continue. Coordinate input
inside embedded frames is unavailable. Use a control reference there.
A confirmed click whose readback fails retains its receipt. An unknown
outcome blocks further writes. Never replay either click.

On macOS and Windows, `return await view.click(role, name, {visual: 'always'})`
returns the screenshot from the existing post-click read of that process and
window (stripping pixels and returning `visual_status: "unavailable"` whenever
the driver reports `screenshot_frame_valid: false` or omits the frame).
`ui.emit(view)` or emitting its image handle also delivers the frame.
`if_changed` compares with the last visual click frame included in a previous
`ui_exec` response. It compares the pixels at the resolution supplied by the
driver, which may resize the capture before returning it. A different target
or image size starts a new baseline. Identical pixels produce
`visual_status: "unchanged"` and the click receipt. Reading only the text,
discarding a frame, or exceeding an image budget does not establish a new
baseline. After `ui_reset`, the first selected frame is delivered again.
Ordinary window reads and clicks keep their existing screenshot behavior.

Inside `ui_exec`, `ui.computer.press_key` called with a `keys` array (and no
`key`) normalizes to `hotkey`, and `ui.computer.list_windows` called with
`app_name` (and no `app`) normalizes to `app` before permission review; calling
an unavailable method names the method and provides a targeted recovery hint
(such as `app.observe({screenshot: true})` / `get_window_state` for
`computer.observe`). Pure `ui.help(...)` scripts exempted from the zero-action
loop guard also accept `await ui.help(...); return;` and
`const/let/var h = await ui.help(...); return h;`.

The public tool allows ten minutes. The default script budget is 165 seconds,
with up to nine minutes per call. Nested calls reserve time to return their
receipts. Cancellation stops scheduling actions; an already dispatched action
can still complete within its hard deadline. After a script error, inspect the
returned receipts and current state before taking another action.

After actions such as click and type, Playwright
writes the page snapshot to a file and returns only a link; the Daemon reads the
file, puts the snapshot back into the result and deletes the file, so the model
need not call `browser_snapshot` again. Only links under `.linger/browser-output/`
are replaced.

A Codex Context home receives the public entry as a URL server in its projected
`config.toml`, together with `mcp_oauth_credentials_store = "file"`. Codex
otherwise reads the OAuth credentials of every URL server from the OS keyring,
and on Linux a session bus whose Secret Service never answers blocks the turn
until the Run times out. The managed servers never use OAuth, and the setting
applies only to that runtime home, not to the user's own Codex home.

The tool catalog is cached per Computer installation; an Operation's tool service
expires as soon as it closes. After connecting to the Runner Gateway, the Daemon
discovers the catalog once in the background so the first run does not wait. On
macOS this starts the CuaDriver service in the background without requesting
system permissions or taking the foreground; an Agent that never uses the
computer tools pays only this one background start. Preparation only reads the
catalog; it opens no pages and sends no input.

On macOS, a desktop host can set `desktop.cua_socket` to connect the Computer
to its embedded Cua service. The host starts the driver directly, provides a
Unix socket in its private directory, and stops the driver when the daemon
exits. Each new daemon gets a fresh driver and socket. Desktop actions require
the driver to report both Accessibility and Screen Recording with host attribution.

Without that socket the Computer launches the signed CuaDriver.app with the
automatic permission wizard off and sets `CUA_DRIVER_WINDOW_CHANGE_TIMEOUT_MS` to
0: by default Cua waits up to 1 second after each action for a window change,
adding 0.3–0.4 seconds to every click and key press, and the Agent reads the
window itself after a series of inputs. The service directory is a hash of the
state directory and driver path, and its `environment` file records the
service's start environment; when that differs from the current version, the
Daemon stops the old service before starting the new one. The Daemon takes the
service's pid from the socket peer rather than a file in /tmp, which macOS cleans
after 3 days unused.

On one computer, a desktop call holds the screen and clipboard until it ends, and
other tasks' desktop calls queue. Browser calls run in lanes of their own, one
per Agent: the tasks of one Agent take turns in its browser, and different
Agents' browser calls run at the same time as each other and as desktop reads.
A desktop input that needs the front window or the clipboard waits for the
browser calls in flight. From the moment it starts waiting, new browser calls
wait for it, because a browser call can bring Chrome forward or copy and paste
in the page. A browser call holds its turn until it returns, so one long call,
such as a slow navigation or `browser_wait_for`, delays the waiting input and
with it every Agent's next browser call. These inputs are keys and text, foreground and modifier clicks,
menu bar and floating inline-editor clicks, `invoke_menu`,
double-clicks, which may fall back to the front app, drags, cursor moves,
scripts, batches, app launches, bringing a window to the front, window moves,
the clipboard tools, all native Linux input, every Windows input, and text
recognition on Windows or when it pages on macOS. A
macOS background click, right-click or scroll to a known app runs beside
browser calls, unless the app is a Chromium browser other than the Computer's
own Chrome. A queued call that is cancelled returns
`COMPUTER_BUSY` without sending input. `check_permissions` only reads permissions
and never requests them, and the permission answer must come from the Cua service
itself. An embedded service reports Linger's permissions and the desktop app
handles the owner's request. For an independent service, the Daemon runs
`cua-driver permissions grant` in the background, one at a time for at most 10
minutes, because CuaDriver refuses to prompt from its tools.

`launch_app` opens an application, with an optional file or URL, in the
background through LaunchServices without taking the foreground. With a file or
URL it waits for a new window or 5 seconds; without one it returns at once if the
application already has a window. The result lists the application's pid and
windows, marking new ones. A `name` is either the bundle's file name,
which `open -a` knows, or the name the bundle declares (`CFBundleName` or
`CFBundleDisplayName`), which the Daemon resolves to the bundle's path; the
running application is then found by either name or by that path.

On macOS, key input means `press_key`, `hotkey` and `type_text` without an
`element_token` or coordinates. With only `pid`, keys go to that application's
current focus, as a person typing would. If the application is not frontmost, the
Daemon activates it once and sends keys through Cua's desktop session. With `window_id` as well, that window must be the application's focused window,
and keys use Cua's exact-window foreground delivery (retrying once via desktop
scope when Cua refuses with `exact target window did not become focused` while
`checkFront` confirms the target app is still frontmost, such as Finder's
floating inline rename field); otherwise the call returns
`COMPUTER_INPUT_NOT_SENT`, names the window in front and suggests
`bring_to_front` first. When `type_text`, `set_value`, or `click` targeting an outside-window
overlay editable control (such as Finder's `ShrinkToFit Text Field`) is refused
with `element_outside_target_window` while holding `focusGate` on a non-agent
browser app, the Daemon enforces user-focus lease (all three), everyday-Chrome
key refusal (`type_text`/`set_value`), and target-window focus (`set_value`/`click`)
before falling back to app-focused `sendKeys` (for `type_text`, or `cmd+a` +
`type_text`/`backspace` for `set_value` after process-only activation that
preserves the inline editor) or foreground click.
When `bring_to_front({pid, window_id})` reports `bring_to_front_exact_window_unverified`
with `request_accepted=true`, `process_activated=true`, `focused=true`,
`target_visible_ordinary=true`, and `front_in_process_on_display=false`, the
Daemon accepts the activation only if `frontmostPID == pid`, `modalPanels`
confirms zero blocking dialogs, `observed.focused_window_id == window_id`,
`observed.process_front_window_on_display` names a non-target window, and every
higher window on that display (including `process_front_window_on_display`) is
proven to be a non-blocking overlay. In the `ui_exec` window cache, `reindexed`
partial diffs evict the cached row table so the next `observe()` (or an
auto-diffed `observe()` / `no_change` readback, preserving trailing post-action
notes) fetches a complete tree with true shifted indices. On non-Darwin
platforms, `ui.app()` falls back to matching trailing `" - <app>"` /
`" — <app>"` window title segments (excluding browsers, terminals, code
editors, Explorer, and 1-char targets) when `app_name` and exact titles miss,
and on Windows a multi-key `hotkey`, modified `press_key`, or `run_actions`
batch containing one delivered `via PostMessage` appends a single trailing note
after the final post-action readback warning that WinUI 3 apps can ignore
background modifier state. `invoke_menu` is exposed on macOS under `focusGate`
and retries once via `focusApp` when Cua refuses a disabled
background menu item (`!agentChrome`). Role/name `locate` and `invoke_menu`
auto-fill missing `window_id` from `focusedWindow` (falling back to
`c.named[pid]`), and multi-window `bring_to_front({pid})` prefers
`focusedWindow` once focus is tracked (or `c.named[pid]` before focus tracking
starts). When an alive macOS app has zero open windows (for example after
closing its last document), both `bring_to_front({pid})` and `focusApp`
(such as `hotkey({pid, keys: ["cmd","n"]})`) activate the process directly
when Cua refuses with `No eligible top-level windows found`, while windowless
`invoke_menu` refuses immediately with `COMPUTER_INPUT_NOT_SENT`. When an
`AXTextArea` / `AXTextField` / `AXSearchField` / `AXComboBox` / `AXDateTimeArea`
click fails with `AXPress` `-25206`, the Daemon falls back to a validated
in-bounds center pixel click using a dedicated bounds-checked `logicalScales`
cache (kept separate from `coordScales` used by normalized screenshot scaling). `cleanWindowStateResult`
annotates `AXSlider` rows with `= "<value>"` and `range=min..max`, `bring_to_front`
surfaces visible floating panels, and empty `get_window_state` reads mark
`_meta.window_closed: true` only after confirming the window is absent from
both `list_windows` and `modalPanels`. When the application is already frontmost,
the Daemon does not raise any of its windows again, since re-raising would end a
rename field or close a menu. On macOS the key tools take no `scope` or
`target`; `delivery_mode` applies only to input with an element or coordinates.

Unfiltered `list_windows({})` retains live macOS windows on other Spaces
(`on_current_space: false`, `minimized: false`) behind current-Space visible
windows while still dropping minimized/hidden ghost windows and honoring
explicit `on_screen_only: true`. When `get_window_state` hits an AX-unresolved
other-Space window, it marks `_meta.window_other_space: true` (and
`_meta.window_auto_surface: true` when `checkFront` allows taking focus) so
`ui.app().observe()` automatically surfaces it via
`bring_to_front({pid, window_id, respect_user_focus: true})` and re-observes
through `runWithAppWindow` (including Space-2 modals even when `bring_to_front`
reports `bring_to_front_exact_window_unverified`). Background inputs refused
with `off_space_or_ax_unresolved` refresh `appWindows` space visibility and,
when holding `focusGate`, escalate through `focusApp` to switch Spaces or bring
on-screen AX-unresolved overlays forward. In `uiruntime`, view and app handles expose
`doubleClick`/`rightClick` (plus `click(..., {doubleClick: true})`), `openItem(target)` (strictly scoped to root `AXWindow` content rows across full reads and diffs on `id=FinderWindow` macOS Finder windows, requiring positive single-selection confirmation with matching target identity and no active inline rename before sending strict-window `Cmd+O` with async settle; `double_click` on other macOS/Windows views; and `click_element` + `Return` on Linux), `moveItem(target, destination)` (macOS `id=FinderWindow`-only content-view targets across all lookup forms, strict-window `Cmd+C` with fail-closed macOS pasteboard `changeCount` verification -> parent-verified `Cmd+Up` / relative content-view or strict-window `PathTextField` Go-to-Folder navigation failing closed on unverified same-basename destinations -> strict-window `Cmd+Option+V` without desktop-scope fallback, aborting fail-closed on missing or externally changed clipboard count, unconfirmed selection, modal/overwrite change, unconfirmed collision, navigation failure, or concurrent revision change), expand cached full trees into JS `v.text` on
`no_change` while keeping the wire reply compact, and synchronize cached
`ui.app()` handles on modal open or window close.

Cua's `z_index` does not follow window switches inside an application, so the
Daemon tracks each application's focused window itself. After `bring_to_front`
confirms the foreground, or after the Daemon activates an application, it records
that window and all of the application's windows at that moment. A window that
appears later with a higher layer counts as frontmost, such as a new document, a
form or a panel. A new window with a title counts as frontmost even at a lower
layer, because TextEdit restores old documents at launch and Cua may give the new
one a lower layer than theirs; a new window without a title must have a higher
layer, because Finder briefly shows untitled windows. When activating a
background application, the Daemon brings along the window of that application
the Agent named last.

A modal dialog, a window at `NSModalPanelWindowLevel`, is in none of those
lists: Cua `list_windows` holds only layer-0 windows, and a screenshot of a
window shows that window alone. The Daemon asks the window server for an
application's visible (`alpha > 0.01`, larger than `40x40`) modal dialogs and
names any other than the addressed window in the result of `get_window_state`,
`list_windows` with a `pid`, and each input (omitting floating utility panels
at `NSFloatingWindowLevel` and untitled sibling overlays when already
addressing a modal dialog). Foreground input and keys addressed to a visible
floating or modal panel pass the front-window check, and `bring_to_front` on it
(or any window Cua rejects with `bring_to_front_window_not_ordinary`) brings
the application forward without a `window_id`, which Cua accepts only for
ordinary windows. Floating utility panels and non-blocking overlays (off-screen,
transparent, tiny, or untitled child windows without an AX window during
foreground pointer clicks) do not hijack `focusedWindow` or block input to the
application's main window, while unfiltered `list_windows({})` merges visible
named layer-3 floating panels in one pure CoreGraphics pass and per-PID
`modalPanels` (`focusedWindow` and `list_windows({pid})`) supplements empty
`kCGWindowName` titles from Accessibility (setting per-element messaging
timeouts within a `0.25s` monotonic budget) only when the target PID's
`lstart`-verified bundle identifier is an approved non-protected application in
`ApprovedComputerApps` (or in unreviewed local mode). On macOS,
CoreGraphics window metadata (`lookupWindowDisplayInfo`), floating and modal
panel enumeration (`modalPanels`, `allFloatingPanels`), bundle display-name
resolution (`appPathByName`), and background focus-restore PID activation
(`activateAppPID`) run over a lazy persistent JSON-line child process
(`LingerWindowShare.app/Contents/MacOS/linger-window-share --query-daemon` in
packaged builds, or an embedded Swift helper compiled once into
`~/Library/Caches/linger/mac-cg-query-<sha256>` on developer Macs with Command
Line Tools installed), auto-restarting if the helper exits and falling back to
`/usr/bin/osascript` whenever the native helper is unavailable.

The Daemon remembers the application it raised last. When the user brings
another application forward, key input returns `COMPUTER_USER_TOOK_OVER` and the
Daemon does not take the foreground back (switching to the Linger desktop client
itself or to this Operation's own live managed Playwright/isolated Agent Chrome
profile is exempt so `focusApp` can re-front the target app without false
takeovers while still enforcing real user Chrome takeover and mid-typing/paste
frontmost checks; `restoreFocusIfStolen` skips pushing an actively `c.leased`
foreground target behind Linger or our own managed browser and skips whenever
an input explicitly upgraded to foreground, while still restoring genuine user
apps). Before every key and every 16
characters of text, the Daemon checks the frontmost application; if it changed
midway, it stops and returns `COMPUTER_INPUT_PARTIAL` with the number of
characters typed.

`type_text` with only `pid` first asks Cua to insert into the focused element
through Accessibility, bypassing input methods and auto-capitalization. When Cua
refuses, for example with several Finder windows or focus in a save panel, the
Daemon writes the text to the clipboard and sends `cmd+v` to the frontmost
application. Before pasting it saves the whole clipboard and restores it 200 ms
after the paste, unless someone changed the clipboard in between. It also
restores on cancellation; saving and restoring each have a 5-second limit that
cancellation does not shorten. A file the Agent copied in Finder before typing a
path therefore stays on the clipboard. No browser call runs during the paste.

A single macOS input tool reports only whether the input was delivered;
`run_actions` reads the window once after the last step. When a Finder list row
refuses `double_click`'s AXOpen, the Daemon brings the application forward and
double-clicks again, as a person would; if that still fails, the error suggests
`click` plus `cmd+down`. A click with a `modifier`, such as cmd-click to
multi-select in Finder, uses foreground delivery, because Cua holds modifier keys
only for foreground events. A `type_text` right after a shortcut in the same batch
waits 300 ms first, for cmd+shift+n or cmd+shift+g to open its field. An AX click
on a menu bar title (`AXMenuBarItem`, such as File) opens the menu, and the
application takes no other input until the menu closes; when post-click readback
shows changes the Daemon adds a hint to click a menu item or press escape, and
when readback is `no_change` it points to `invoke_menu` / `query`. Verified
idempotent `set_value` replies (`Value already matched; write was idempotent.`)
keep the snapshot generation unchanged so sibling tokens from the same read
remain usable. The tool descriptions also tell the model that cmd+delete on a file
selected in the Trash puts it back, and that context menus do not appear in
window reads.

The Agent calls `get_window_state` once at the end of a series of inputs, with
`since:"latest"` to see the effect; delta text replies collapse runs of three or
more consecutively numbered removed rows into a single compact
`- [a..b] (n removed)` line (handled automatically by the `ui.window()` delta
cache). `get_window_state` may take only `pid`; the
Daemon then reads that application's focused window, such as a panel that just
opened. Choosing the focused window skips windows that are off screen, such as a
save panel's accessory view. When the focused window has no readable
accessibility tree, for example a save panel that forms an empty window of its
own, the Daemon reads the application's most recently used window instead, which
holds the panel in its tree; it does the same when the chosen window just closed,
such as the Go to Folder panel after Return.

A read without `max_elements` walks at most 500 nodes; Cua's default of 250 cuts
off deep files once Finder expands subfolders. The tool descriptions ask for
`max_depth:3` on save and open panels, where every control sits, because a deeper
read walks the panel's file list. Every Cua call writes one `cua.call.timing` log
with the raise, the Cua request and the total time. On Windows, after a successful
input with `pid` and `window_id`, the Daemon still reads that window's text diff
and appends it to the result. When the Agent calls `get_window_state` itself,
macOS reads text only, with no screenshot by default.

A read without `timeout_ms` gets a 4000 ms walk budget for the accessibility tree: Cua's own 1000 ms cuts a browser page of a thousand nodes, and a cut tree counts as unreadable. Truncated or degraded full-depth macOS `AXSheet` reads without an explicit `max_depth` or `query` automatically retry once with `max_depth: 3` so Save/Open sheet buttons surface quickly.
A screenshot is attached only when the Agent passes `include_screenshot: true`. When a window's tree cannot be read, the Daemon waits 200 ms and reads the text again with a 4500 ms budget, and only then reads once more with a screenshot.
Screenshots are compacted to JPEG before they reach the Runtime: the Runtime resends earlier screenshots every turn, so a 1 MB PNG slows every later turn. On macOS Retina and Windows HiDPI captures larger than the window's logical `window_bounds`, window screenshots are downscaled to 1:1 logical dimensions (updating only the leading `window_id=...` header's `size=WxH`) and pointer coordinates sent back to `cua-driver` (`click`, `double_click`, `right_click`, `move_cursor`, `drag`, `scroll`) are scaled back to driver pixel space using the recorded window scale; on macOS, verbose Objective-C `NSImage` dumps are stripped and unlabeled titlebar close/minimize/zoom chrome buttons are annotated from `window_bounds`. Non-scaled captures keep the same pixel grid.
macOS also offers `run_script`: Cua runs one JavaScript program in a single call, with loops, waits, reads and input inside the driver, and returns only its value to the model.
The Daemon admits only background, output-file-free scripts, fits the time limit into the call's remaining time, and cuts the result to its text: the first and last call-log lines and 40000 characters, with no screenshots.
On macOS, `click` takes `delivery_mode: "foreground"` and `action`: the first for web controls that react only to a real pointer, the second for accessibility actions such as `show_alternate_ui`.

The macOS and Linux developer instructions identify the public entry. Codex
calls the public tools directly, outside code mode and deferred tool search.
Web tools depend on the link the Runtime reaches its model through
(`RuntimeModel.Link`). On a vendor subscription, Claude Code keeps `WebSearch`
and `WebFetch`, deferred behind `ToolSearch`, so its developer instructions name
them and how to load them; Codex keeps its own `web_search`. Both are told to
use their own tools first and, when those fail, `teamhub web search` and
`teamhub web open`, which search and read through the search providers the user
set up, or DuckDuckGo without a key. On an API link, an endpoint and key set up
in the Runtime's own configuration, provider-hosted search may not run, so the
instructions name `teamhub web search`, `open` and `list` and tell the model to
use them instead of its own web tools. A Runtime whose profile is a
localmodels-managed profile (local models or BYOK on Pi, see
`localmodels.GatewayRuntime`) is on an API link that cannot run provider-hosted
search at all: Pi has no web tools of its own and always gets that `teamhub web`
line. Without a TeamHub CLI for the
Agent, only Claude's own tools are named. A parked Codex process launched with
the other web setting is not reused.

On macOS these tools show only the fields the Computer routes. They hide Cua's `scope` and `capture_id`; only `click` takes `delivery_mode`, as described above.
Within `ui_exec`, scripts can call individual input methods. An input to a
specified macOS window includes its next observation. Browser actions return
a snapshot without Playwright's generated code transcript.
`run_actions` sends each step as its own driver call, in order and without pauses, and stops at the first failed step.
On macOS it reads the window after the last step and returns the full tree
when available. By default it reads the last step's window, or the
application's focused window when that step gave no `window_id`; pass `read` to
read another window or add a `query`. When a step is refused or its result is
unknown, the result lists the completed, unsent and possibly applied steps.
An `element_token` from an older read is refused, never rebound to another element with the same role and label. A step can name its target by role and name instead; the Daemon finds it when the step runs, and white space in a label, such as a no-break space, matches any white space.
On Windows, after a successful input the Daemon waits 100 ms before reading the
window diff, because Cua already waits for its own read-back after input. The MCP
initialize result carries no usage instructions, because Codex prepends them to
every tool description and the model's tool listing would be truncated.

On macOS and Windows, whenever Google Chrome is installed and the owner has
neither connected it nor skipped the connection, browser tools ask to connect
the owner's Chrome through the Playwright Extension. Owners who choose "Skip
and remember" (persisted as `computer-tools/browser-connections/<owner>.skip`)
or Computers without Chrome installed (and Linux) use a dedicated local CDP
profile stored under `computer-tools/browser-profiles/` in the state directory.
A later successful `configure` clears the skip record automatically. That local
profile runs in Google Chrome, or on macOS and Windows in Microsoft Edge when
Chrome is not installed. On Linux, Chromium starts with `--password-store=basic`
so GNOME keyring prompts do not block automated runs. Healthy Playwright MCP and
CDP proxy pairs for an Agent's dedicated browser are reused across Operations
while idle (10 minutes). For `browser_navigate` calls targeting a `file://` URL
strictly inside the Operation's `WorkingDirectory`, the Daemon serves the
workspace over an Operation-scoped loopback HTTP preview server (`127.0.0.1:0`
with a random token prefix and realpath containment) and rewrites the URL, while
rejecting out-of-workspace `file://` URLs with `FILE_URL_OUTSIDE_WORKSPACE`.
Structured URL and iframe bot-wall detection (11 challenge families: Cloudflare,
Google Sorry, DataDome, PerimeterX, Akamai, GeeTest, Tencent Captcha, NetEase
YiDun, Taobao Verify, Aliyun WAF, and Xiaohongshu Verify including
`/website-login/error`, `/website-login/security`, and `verifyType`/`verifyUuid`
redirects) attaches `_meta.bot_wall` (`detected`, `family`, `channel`,
`recommended_route`, `recommended_action`, and `upgrade_available`) plus a
`COMPUTER_BOT_WALL` text hint to successful `browser_navigate`/`browser_snapshot`
results on both local CDP (`agent_cdp`) and connected Chrome
(`user_chrome_extension`, recommending in-place `report_blocker` or
user-approved upgrade without auto-persisting a route), as well as to held
zero-CDP `agent_browser` window reads and post-action readbacks (inspecting only
browser chrome address-bar values, never web page content, and immediately
halting further task inputs with `COMPUTER_SITE_BLOCKED` so a blind `ui_exec`
loop cannot keep clicking into a challenge or risk-control wall). Per-owner Domain Route Memory persists remembered `humanlike_browse`
registrable domains under `computer-tools/domain-routes-<owner>.json` with a
14-day TTL (bounded to 256 entries per owner; loopback, `.local`, and raw IP
hosts are never stored). After resolving Chrome connection readiness, subsequent
`browser_navigate` calls short-circuit with `COMPUTER_ROUTE_HUMANLIKE` before
touching CDP or starting Playwright for remembered `bot_wall:*` or post-bot-wall
`user_authorized` domains on local CDP (`agent_cdp`), and only for explicit
post-bot-wall `user_authorized` domains on connected Chrome
(`user_chrome_extension`, so an earlier local CDP `bot_wall:*` entry never
blocks a newly connected signed-in Chrome; ordinary exploratory `launch_app`
records remain hints and do not block `browser_navigate` on any channel). Live
browser calls receive `_meta.bot_wall` alongside a short stop-and-wait-for-user
`COMPUTER_BOT_WALL` fallback text block (without `ui_exec` scripts, URLs, or
background-task instructions, so older TeamHub releases still surface a stop
signal while newer TeamHub strips the block and reads `_meta.bot_wall`), and
classify `COMPUTER_ROUTE_HUMANLIKE` as `browser_route_humanlike` and
`COMPUTER_SITE_COOLDOWN` as `browser_site_cooldown` before anything runs. With
neither browser installed, a browser call fails with `BROWSER_UNAVAILABLE`
before anything runs, which Live reports as `browser_unavailable`. Cua can
observe the native Chrome window that Playwright connects to.

On macOS, Windows, and Linux, `launch_app` with `agent_browser: true` opens the
Computer's zero-CDP browser window for a site that watches for automated
browsers and records the site in `computer-tools/domain-routes-<owner>.json`. The Agent
drives it only with the computer tools, never through Playwright or a debugging
port. On macOS, Chrome opens a window in the user's everyday Chrome when Chrome
is not running (starting it with `--disable-backgrounding-occluded-windows`) or
is already running with that flag; when everyday Chrome is already running
without `--disable-backgrounding-occluded-windows`, the Daemon neither reuses it
nor restarts it and instead falls through directly to a dedicated zero-CDP
isolated profile (`computer-tools/agent-chrome`) with persistent cookies,
`--disable-backgrounding-occluded-windows`, and full background keyboard input
support. Windows and Linux apply the same zero-CDP isolated fallback
(`computer-tools/agent-chrome` / `agent-edge`) when an everyday Chromium browser
runs without `--disable-backgrounding-occluded-windows`, and launch Firefox
with a persistent isolated profile (`computer-tools/agent-firefox` and
`user.js` preferences, `-no-remote`). After a start of everyday Chrome on macOS,
before the Computer opens its window, it waits until the list of Chrome windows
stops changing, so every restored window is there. The Computer's window is the
new window with one tab: the one whose address bar shows the site just opened,
or the only new window when the home page moved to another site. Two or more new
one-tab windows that the site does not tell apart are refused with
`COMPUTER_WINDOW_AMBIGUOUS`. Every window the Computer opened there stays its
own for pacing and the key rule, until Chrome restarts. The address bar and the
tabs are found by role and place in the window, not by their names, which
follow the user's language. The Daemon finds the running Chrome by its
executable wherever the app is installed. The user's everyday Chrome takes no
keys from the Computer (`COMPUTER_KEYS_REFUSED`), in any of its windows, in tool
calls, `run_actions` steps and scripts: a shortcut runs as a menu command in the
Chrome window that has the keyboard, and Cua types text as keys that all read as
the A key. A key named by its `element_token` goes to the app the token was read
from, and a key that names no app is refused while that Chrome runs. Not even
Return bound to a search box goes: Cua refuses a background key while its app
has another window, and the user's Chrome always has one. A script's guard
refuses a key whose arguments name an app or window of their own, and no script
opens an app or URL, so the key rule knows every app a script reaches. The
Agent fills fields in everyday Chrome with `set_value`, presses the page's
buttons and goes back through its links; isolated `agent-chrome` runs under its
own PID so background keyboard input works normally there. Edge and Firefox each
run as a separate instance with their own profile under
`computer-tools/agent-<browser>` in the state directory, so the user signs in
there once. Safari cannot run a second profile; the Computer uses its own window
in the user's Safari. Without a `bundle_id`, the Daemon picks the first
installed of Chrome, Edge, Firefox and Safari.
It opens a site at its home page or a clean non-search direct URL (attaching a
1-line advisory note in `ui.humanPage` reminding callers to continue navigating
in-page) and refuses constructed search or filter URLs with
`COMPUTER_DEEPLINK_BLOCKED` unless explicit deep-link authorization is passed:
the Agent reaches a search or filtered listing through the site's own search
box, menus and links, as a person does.
Input to that browser is paced after each action completes: 650 to 1800 ms
between inputs (plus an automatic 3 to 6 s reading breather once 10 inputs land
within 60 s; 600 to 1500 ms inside a script; typed text 45 ms per character;
one script `cua.sleep` at most 1.5 s), at most 120 inputs per task and 600 per
day, and at most 10 inputs per `run_script`.
`report_blocker` with the page URL stops
the task; `rate_limited` also puts the site (its registrable domain) in a
60-minute cooldown. The record lives in `computer-tools/agent-chrome-pace.json`.
Once a task opens a site there, the browser tools refuse that site for the
rest of the task, and `launch_app` refuses to open it in another browser.
A change of the front tab between the task's inputs that also changed the
number of tabs refuses inputs there with `COMPUTER_TAB_CHANGED`, because they
could reach another page, until the Agent reads the window with
`get_window_state`; it goes on only when the front tab is its page. A tab its
own input opened late, after the reads that followed the input, looks the
same, so the task is not stopped, and the next input is held to the tabs the
window shows then. The Daemon reads the tab strip before an input
only when the window's title in `list_windows` differs from the front tab's
title after the last input, so a tab opened or closed behind the front tab
does not stop the task: the input still reaches the task's page, and its
result reports the new count without saying the input changed it; after
an input it reads the strip only to its depth, unless a script returned reads
the Agent may act on, and not at all after a script that sent no input. A
bounded read that shows no tabs or fewer than before is read again in full. A
tab that the task's own input or script opens or closes is the task's: the
task holds the browser's input lease, and the count is kept once the tab strip
settles, since the browser shows such a tab a moment later. The input's
result then says, from that same read, when it opened or closed a tab or
changed the title of the tab in front. A click there on an element whose row
lists no press notes that the press reaches it anyway, since Cua warns that
such a press may have done nothing; a repeat by x,y waits for a read that
shows no effect. Reading the tab
strip replaces Cua's snapshot of the window, so the Daemon remembers the rows
of recent reads and moves an Agent's element token, in an input or written
into a script, to the current snapshot when its row reads the same there.
A script's reads after its last input count too: the script guard returns
them beside the script's value, and the Daemon takes them out of the result.
A read that started before an input finished, such as one beside an input
the script did not await, does not count. Only the windows
the task opened with `launch_app` are held, each to its own tab count. A script that names no window in
its `args` is taken to drive that window; a script to another app is neither
paced nor held, and no script may open an app or URL. The browser
window is the largest window whose tab strip reads: a starting Chrome can list
a larger surface without an accessibility window, which is skipped. The
`launch_app` result tells the Agent to move between pages through the site's
own controls and never type into the address bar.

Desktop input keeps one persistent action record,
`computer-tools/action.json`. Each Agent's browser and each seat in the
everyday Chrome keep their own, `computer-tools/action-browser-<hash>.json`.
Each record file is removed once its action settles. An unknown record blocks its own desktop, Agent browser or seat,
and a Daemon restart reads every record again. The two sides also block each
other where one could still reach the other: an unknown browser action blocks
desktop input that needs the front window or the clipboard, and an unknown
desktop input of that kind blocks browser calls, so does a record that an
older Daemon left without saying which kind it was. Such a call returns
`COMPUTER_ACTION_UNKNOWN` and names the Agent and the record file that blocks it.
A record that an earlier Daemon left has no task here to settle it; the error
says so. Removing that file once the action is known to be finished frees its
desktop, Agent browser or seat at the next call, with no restart. A record of
this Daemon's own task still settles only through that task. An unknown action on a whole everyday Chrome profile, left before
the extension kept many clients, also blocks every seat of that profile. After a
cancellation, the original connection must confirm that the Cua session was
cleaned up; the exit of a shared service's proxy process does not count, and a
Daemon restart does not clear unknown actions. Without the original connection's
cleanup receipt, later input stays blocked. The exception is when the Cua service
process itself has exited, as macOS jetsam ends this background application under
memory pressure: when the connection is gone and the recorded service process no
longer exists, the action can no longer run, so the Daemon settles the record. That
call returns `COMPUTER_DRIVER_RESTARTED`, and the next call starts a new service
and session. A normal exit closes the Chrome the Computer started itself.

Windows uses the bundled `cua/cua-driver.exe` (Cua 0.35.4); the release manifest's
`cua_entry` points to it, and the installer refuses a bundle without it. Cleanly
drained `cua-driver` clients are pooled across Operations while idle (5 minutes)
to avoid repeated cold starts; only the driver enters its Job Object, so
applications started by `launch_app` or `open_url` belong to the user and stay
after the task. Windows `get_window_state` reads default to text-first (with
degraded retry and screenshot fallback), post-input readbacks return the full
accessibility tree, and `CUA_DRIVER_WINDOW_CHANGE_TIMEOUT_MS=0` avoids double
waiting. `open_url` validates `http(s)://` URLs or non-executable `file://` URLs
inside the workspace or user home and opens them via `ShellExecuteW`. The Daemon
must run in the signed-in user's desktop
session: session 0 returns `COMPUTER_SESSION_NONINTERACTIVE`, the lock screen and
secure desktop return `COMPUTER_DESKTOP_LOCKED` without sending input, and an
unavailable UI Automation returns `COMPUTER_PERMISSION_REQUIRED` without
elevating. Whole-screen read-only tools use a separate desktop session, which
does not affect the window tools. Browser and file tools do not depend on Cua.

Windows input stays in the background, because Cua's foreground and desktop
routes send real input through the system queue, where it reaches whichever
window is in front or under the pointer when it arrives. The Daemon hides
`delivery_mode` and `scope` from the Windows input tools and refuses them with
`COMPUTER_INPUT_NOT_SENT` before anything is sent. It also leaves out
`bring_to_front`, which keeps another app in front of the user, `move_cursor`,
which moves the user's pointer, and `invoke_menu`. As defense in depth against
accidental workstation locks (`Win+L`), Windows `hotkey`, `press_key`, and
modified pointer calls normalize `cmd`/`command`/`super`/`meta`/`control` to
`ctrl` and `option`/`opt` to `alt`, and tool hints emit platform-appropriate
`ctrl` shortcuts instead of macOS `cmd`/Finder hints. Canonical Windows desktop
selectors (`Calculator`, `Notepad`, `File Explorer`, `Settings`, `Paint`,
`Photos`, `Terminal`, `PowerShell`, `Command Prompt`) resolve language-agnostically
through OS-level `AppUserModelID`s, executable basenames, allowed Win32 window
classes (`CabinetWClass`/`ExploreWClass`), and `ApplicationFrameHost` child or
out-of-band `CoreWindow` inspection while filtering shell/helper/popup HWNDs
(`Shell_TrayWnd`, `Progman`, `WorkerW`, `PopupWindowSiteBridge`, and driver
cursor overlays). When a XAML `hotkey` misses a lazily materialized UIA
`AcceleratorKey`, the Daemon expands top-level menu bar items in the background
and retries (or routes hybrid Win32 + XAML Islands hotkeys through
`DesktopChildSiteBridge`/`DesktopWindowXamlSource`), and `#32770` Common Item
file dialogs normalize structural `AutomationId`s (`System.*`, `FileNameControlHost`,
`1001`, and `IDOK` `1`) across full and delta reads. `run_actions` also exposes
the optional `read` argument on Windows (for `clickMany({screenshot: true})`),
and post-input `detectNewOwnedWindows` populates `_meta.modal_window_ids` for
newly opened visible titled owned dialogs (larger than `40x40`). `double_click` and
`right_click` are refused in a Chromium window (class `Chrome_WidgetWin_*` or
`CefBrowser*`: Chrome, Edge and Electron apps), where Cua sends them as real
mouse events. Cua's background refusals, which recommend a foreground retry or
`bring_to_front`, reach the Agent as `COMPUTER_INPUT_NOT_SENT` with the
background route instead. Cua 0.35.4 refuses a background scroll in a
Chromium window, so the Agent reads such a page with a `get_window_state`
query instead; elsewhere a list or pane scrolls by its own `element_token`
through UI Automation. Before a `get_window_state` or an input names a
minimized window by `window_id`, the Daemon restores that window without
activating it and orders it right below the window in front, so the user's
foreground window and keyboard focus stay unchanged and background input then
reaches it. An input to a window the Daemon just restored is not sent: the
element positions of the earlier read belonged to the minimized window, so the
Agent reads the window again first.

On macOS, Windows, and Linux, `launch_app` with `agent_browser: true` opens one
site's home page or clean non-search direct URL in the user's browser without a
remote debugging port (refusing constructed search or filter URLs with
`COMPUTER_DEEPLINK_BLOCKED` unless `allow_deep_link: true` is passed; Chrome,
Edge, Firefox, or Safari on macOS; Chrome, Edge, or Firefox on Windows; Chrome,
Chromium, or Firefox on Linux — suited for unattended/Xvfb displays) and routes
subsequent inputs through the shared pacing, burst breather, budget (`120`/task,
`600`/day), site-lock, address-bar bot-wall circuit breaker, and
`report_blocker` (60-minute domain cooldown) guardrails. The
`humanlike-browse` built-in Skill (`1.4.0`) documents this cross-platform route.

`ui_exec` exposes a concise OS-scoped tool description and lazily injects the
full OS- and surface-scoped playbook (`ui_guide`) once on the first `ui_exec`
call of an Operation (and again after `ui_reset`). Agents can reload the
playbook on demand after context compaction with `await ui.help('guide')`.

Windows Operations get `WindowsToolGuide`, macOS Operations get `MacToolGuide`,
and Linux Operations get `NativeLinuxToolGuide`.

Linux controls the signed-in user's X11 desktop. The driver `local_linux.py` is
embedded in the Go binary; it reads windows through AT-SPI and sends input with
`xdotool`. The host needs `python3-pyatspi`, `xdotool`, ImageMagick and `xclip`;
a reachable user systemd manager is used when available, with detached session
fallback otherwise. The Daemon must run as the desktop user and inherit
`DISPLAY`, `XAUTHORITY`, `DBUS_SESSION_BUS_ADDRESS` and `XDG_SESSION_TYPE`. With a
missing dependency or under Wayland, `check_permissions` explains why; browser and
file tools still work.

`open_application` and `open_url` launch the program in its own session inside a
transient user scope (`systemd-run --user --scope` under `app.slice`) when
`org.freedesktop.systemd1` is reachable on the user session bus, or directly
detached otherwise, so launched apps outlive the tool call and Snap apps can
create their own tracking scope without `.service` cgroup rejections. The driver
observes startup briefly and surfaces immediate non-zero exits (with stderr from
the user journal stream, or an unlinked temporary file fallback) as confirmed
errors without waiting 8 seconds or blocking the action record. Otherwise
`open_url` waits up to 8 seconds for the active window or its title to change,
failing with any post-exit launch stderr when neither does. After any input, a
page that is still loading is read again until it loads, for at most 8 seconds;
the result marks `loading` when it has not. A desktop with no active window, as
right after a GNOME login, still launches: any window that appears counts as
opened.

`type_text` pastes the text. A terminal emulator gets it on both the clipboard
and the primary selection and receives `shift+Insert`, which every common
terminal pastes; any other window gets it on the clipboard and receives
`ctrl+v`, so a GTK field keeps the selection the paste replaces. `scroll` first moves the pointer to
the middle of the active window when the pointer is outside it, because the
wheel scrolls whatever is under the pointer. `press_key` accepts key names in any
case, such as `f5` or `insert`, and `hotkey` sends multi-key chords while
mapping cross-OS modifier aliases (`cmd`/`command`/`super`/`meta` -> `ctrl` in
chords, bare `super`/`meta` -> `Super_L`, `option`/`opt` -> `alt`). Text over 64 KiB is refused before any
input. `list_windows` enumerates open X11 top-level windows (with `pid`,
`window_id`, `title`, `app_name`, bounds, and `active` flag) for `ui.app()`
discovery; `focus_window` / `bring_to_front` activates a target window by
`window_id`, `pid`, `title`, or `app` (failing closed on PID mismatch or
unverifiable `_NET_WM_PID`, and reporting a confirmed `failed` status without
write-latching the Operation when a modal dialog blocks focus). Targeted
`get_window_state({pid, window_id})` verifies ownership and reads that window
directly instead of falling back to an unrelated active X11 window. `set_value`
resolves and validates the target editable control before `begin_input()` so
pre-input target errors stay confirmed rather than latching unknown outcomes.

Input goes to the active window, so input planned for the window the Agent
last observed fails with `WINDOW_CHANGED` when another window, such as one the
user clicked, became active since. The result shows the active window, and the
next input to it goes through. `open_application` and `open_url` are not
checked, because they bring up a window of their own.

When no X11 window is active—or GNOME Shell's `OverviewActive` D-Bus property
is true, as in the Activities Overview even after a single `Escape` restores
`_NET_ACTIVE_WINDOW` to a background window—`type_text` and non-exempt
`press_key` inputs (including `Return` and chords such as `Super+l` or `ctrl+a`)
fail with `NO_ACTIVE_WINDOW` before any input is sent (`not_dispatched`) for
single-step calls and before step 1 of `run_actions`, preserving the last
observed window so returning to it does not trigger `WINDOW_CHANGED`. Mid-batch
in `run_actions`, after earlier steps have already run, hitting an empty active
window stops the batch early with `completed_steps`, `total_steps`, a desktop
screenshot, and a `NO_ACTIVE_WINDOW` `stopped` reason rather than reporting
`not_dispatched`, while still preserving the last observed window. Bare
overview-dismiss and toggle keys (`Escape`, `Esc`, `Super`, `Super_L`,
`Super_R`, `win`, `meta`) remain allowed while no window is active—including
immediately after observing another window—alongside pointer, observation,
launch, and semantic element tools. In `run_actions`, bare overview keys wait a
250 ms settle pause before the inter-step active-window check so GNOME Shell
finishes toggling Overview before the next step runs; bare `Super`/`Meta`/`Win`
keys also unconditionally stop the batch before any subsequent keyboard or text
step so the Agent observes the overview/launcher state regardless of compositor
latency (while `Escape` inside a still-focused window continues normally).

GTK4 applications report their controls as sensitive rather than enabled, and
on X11 report every control at the screen origin. The driver counts either
state as enabled, and clicks a GTK4 control at the X11 window position plus
its client-side shadow (`_GTK_FRAME_EXTENTS`) plus the control's position in
the window. A launched window that shows no controls yet is read again for up
to 3 seconds, because its X11 window appears before the application registers
with AT-SPI. Read-only focusable/valued fields expose their bounded live
`value` without setting `editable`, unnamed actionable, editable, and valued
read-only controls resolve `ATSPI_RELATION_LABELLED_BY` labels, and default
dialog buttons report `default`. Healthy `GtkFileChooserDialog` windows keep
their full AT-SPI control tree; only when AT-SPI is unavailable, unresponsive
(`Peer.Ping` or CPU-busy directory enumeration), returns an empty or timed-out
control read, or exceeds the 2,000-item file-list child cap
does `local_linux.py` degrade to X11-verified `Location`, `Confirm`, and
`Cancel` controls (verifying X11 client ownership via `XResQueryClientIds`,
binding paste to the verified window, reporting unverified readback explicitly,
and requiring actual dialog closure before reporting confirmation).

Input on a locked screen would reach the lock dialog, so every input first asks
the desktop's screen saver service (GNOME, freedesktop, Cinnamon or Xfce) and
fails with `SCREEN_LOCKED` while it is active. Only input enters the action
record; a screenshot or window read that a Daemon crash interrupts sent
nothing and leaves no block. When an Operation ends cleanly without unknown
actions, the Daemon resets `local_linux.py` (clearing clipboards and held
inputs) and retains it in a 1-slot idle pool (5 minutes) so subsequent
Operations skip Python and AT-SPI startup. When the driver exits (such as after
a lost accessibility bus or a hung read), read-only actions on the active lease
confirm cleanup of the exited helper and respawn it automatically (or fail
closed with `ErrCleanupUnconfirmed` if cleanup cannot be confirmed), while
subsequent calls start a fresh driver. `paste_text` detects
terminal windows by inspecting the active window's `WM_CLASS` via `libX11`
directly rather than scanning all windows on the display.

A window read walks at most 1,500 shown accessibility nodes, 30 levels deep,
bounds large container children to 20 per container within a 4.0-second total
read deadline, and skips hidden subtrees such as closed menus. A larger page
still returns the browser toolbar and the top of the page, and the result marks
`truncated` when part of the window was left out or the read deadline expired. GNOME's `toolkit-accessibility` setting is off by default,
and then Firefox and Chrome expose no controls; a window without controls then
tells the Agent to ask the user to turn it on. Screenshots are sent as JPEG
unless the PNG is smaller, as on macOS and Windows.

The user attaches their everyday Chrome from Settings, Computers, or from the
card an Agent posts in a Room chat when it needs that browser. The preferred
connection pairs the Linger Chrome extension (`apps/chrome-extension`) over
Chrome Native Messaging (`com.heylinger.computer`, served by
`linger-computer-daemon native-messaging` and backed by the owner-only daemon
registry under `~/.linger/browser-native-hosts/`): the owner confirms a 4-character
verification code in the extension's `pair.html`, the Daemon verifies a live
loopback Playwright relay round trip with a single-use launch ticket, and the
resulting non-secret grant reference (`extension_kind: "linger"`, `grant_id`,
`installation_id`) is stored readable only by the current user under
`computer-tools/browser-connections/`. Each Agent works in its own isolated
background tabs grouped under a shared purple `Linger` tab group, with an
isolated-world border overlay and virtual cursor; revoking a grant from either
Linger or the extension cancels in-flight handshakes, stops active Playwright
relays, and detaches extension debugging without closing user-created tabs.
The official Playwright Extension's token mode (`extension_kind: "playwright"`)
remains supported in the same private store.
macOS and Windows support this mode; Linux returns `unsupported`. When Google
Chrome is installed and the owner has neither connected it nor chosen "Skip and
remember", the status is `not_connected` and browser calls wait for the user to
connect or skip rather than silently falling back to the built-in local CDP
browser. Completing either Linger extension pairing or Playwright token
configuration clears any earlier "Skip and remember" marker for that owner. A
Computer that can connect the everyday browser declares the host capability
`browser_connection`. A Linux Computer, or one without the local browser tools,
does not declare it, answers a connection request as unsupported, and does not
tell Agents to post a connection card.

On Linux the managed browser is the first Google Chrome or Chromium found in the
usual install folders, Snap included, and then on `PATH`. A Snap browser keeps
its Agent profiles under `~/snap/<name>/common/linger-browser-profiles/`,
because confinement denies the hidden state folder. Without `DISPLAY` or
`WAYLAND_DISPLAY` the browser tools fail with that reason before starting Chrome.
Before a launch, the Daemon stops a Chrome that an earlier Daemon left on the
same Agent profile, identified by the profile's `SingletonLock` and that
process's command line. Otherwise Chrome would hand every new launch to the
old process. A managed Chrome that exits during a task, closed by the user or
crashed, starts again on the next browser call. A cancelled browser call whose
outcome is unknown blocks that Agent's later browser calls until its task ends;
the task then stops the Agent Chrome, which proves no command still runs, and
settles the record. The owner's everyday Chrome is never stopped. A task holds
one seat in it. When every installed version of the Playwright Extension in
the profile is 0.5.0 or later, the extension keeps several Playwright clients
connected, each in its own tab group. Each Agent then has its own seat, and
Agents work in their own background tabs at once. An earlier extension may drop
one client when the next connects, so its whole profile is one seat. Chrome lets the extension
set a file input only when the user turns on Allow access to file URLs for it,
which is off by default. When the profile's preferences show it off, the Daemon
fails `browser_file_upload` with `BROWSER_FILE_ACCESS_DISABLED` before Chrome
sees it. The Agent asks the user to turn it on, then opens the file chooser
again: Chrome reloads the extension on the change, which closes the chooser,
and saves the setting a few seconds later. Release
bundles patch Playwright to keep focus emulation on its CDP connections, this
Chrome and the Agent Chrome alike. Without it a background tab is hidden: it
stops rendering, clicks wait for it, and mouse and key events are lost. One task or Live call holds a seat at a time, so tasks of
one Agent take turns. An unknown action blocks the calls to its seat and
settles once the task's Playwright child, the only sender, has stopped. A task
waits up to 40 seconds for a seat and a Live call up to 8 seconds; the call
then fails with `BROWSER_BUSY`, which Live reports as `browser_busy`. A task
passes the seat on when it ends and its Playwright child has stopped, even when
an unrelated part of its cleanup fails. The `computer` tool names are Cua 0.35.4's real names, such as
`move_cursor`, `press_key`, `launch_app` and `bring_to_front`. `doctor` reports
Chrome and the extension.

The release bundle pins Playwright MCP 0.0.86 and QuickJS-WASI 3.6.2.
CLI and Desktop ship the same engine in `cli/computer-tools/node_modules/quickjs-wasi/`.
The release manifest covers its JavaScript files and WebAssembly binary.
Pi's MCP extension uses the
official 1.2.0 API. Cua is pinned to the official 0.35.4 release assets: the
signed macOS application and `cua-driver.exe` for Windows x64 and ARM64. The
bundle includes every dependency resource and a per-file SHA-256 manifest; the
installer refuses files outside the manifest, damaged resources and symlinks. The
runtime never runs `npx latest` or downloads tool dependencies. Pi still uses its
existing RPC executor, and images keep their native content types. Pi loads
every extension through jiti, which a Pi unpacked from its bare npm bundle (the
managed runtime harness installs it so) lacks; the Daemon puts the bundle's
`node_modules`, which carries jiti, on that Pi's `NODE_PATH`. A Pi installed
with its dependencies resolves its own jiti first. Node reads `NODE_PATH` at
startup, so the extension then restores the value Pi inherited, and the
commands Pi starts never resolve a package from the bundle.

The same extension carries Pi's bash `pipefail` wrapper, permission review,
dynamic MCP attachment (via `/linger-sync-mcp` and `before_agent_start`),
lexicographic MCP tool-tail sorting, and the Windows PowerShell UTF-8
override, so every Pi Run loads it with `NODE_PATH` pointing at the tools'
`node_modules` (and `tool_search,mcp__*` in `--tools` when MCP is wired or syncable, stripping `tool_search` from active tools whenever no deferred MCP server is configured;
Windows Pi passes `powershell` in `--tools` instead of `bash`). On Room-presence
`provider.prepare`, Pi starts with a 40-second timeout, verifies `get_state`
and applies any clamped thinking level, then parks without submitting a prompt.
When a Run adopts a parked Pi process whose MCP server set changed, the Daemon
writes the new front-rewritten `linger-mcp.json`, verifies `get_commands`
exposes `linger-sync-mcp`, runs `/linger-sync-mcp` and reads the structured
verdict from its `linger.mcp_sync` RPC dialog before submitting the prompt; an
attachment failure recycles the process and falls back to a cold spawn. Its
`tool_call` hook opens an RPC `input` dialog titled `linger.permission_review`
for each `bash`, `powershell`, and `mcp__*` call, with the call as JSON. The
Daemon answers it with a JSON verdict from the Run's permission review: `bash`
is evaluated by the POSIX shell allowlist (`Shell`), while `powershell` is
evaluated separately as `PowerShell` by `ShellPowerShell`. A Run without review
gets an allow verdict, because a resident Pi process may serve both kinds of
Run. A missing or unreadable verdict blocks the call. The Daemon cancels any
other extension dialog.

Idle session compaction (`execute` `session_compact`) compacts a parked Pi
process in place through Pi's native `compact` RPC (forwarding optional
`customInstructions` and reporting `tokensBefore` as `pre_tokens`). Local
pre-flight checks run first: the Daemon verifies idle state and transcript
validity, resolves Pi's effective `compaction.keepRecentTokens` from the
`<agentDir>/settings.json` and `modelOverrides` snapshotted when the Pi process
launched (managed Pi starts with `--no-approve`, so Pi ignores project
`<cwd>/.pi/settings.json`), and structurally evaluates Pi's active branch,
`context_edit` records, and cut-point rules so empty, post-compaction
metadata-only, or under-budget sessions return `nothing_to_compact` without
matching error prose and without triggering gateway or local model loads. Only
when compaction will proceed does the Daemon check model gateway and local
model readiness off the admission lock using the active model observed from
`get_state`. Clean compaction parks the process back for reuse; a clean
JSON-RPC rejection probes idle state and parks a still-healthy process back
when its fence still admits it; transport errors, unhealthy probes, and
cancellation (which sends a bounded `abort` RPC) retire the process before
returning; and a pre-RPC gateway or local model failure parks the untouched
process back when its fence still admits it.

Before Runs start and on model library updates, the Daemon writes computed
`compaction.modelOverrides` (`reserveTokens` and `keepRecentTokens`) into
Linger-managed `pi-home` (and legacy `gateway-home`/`byok-home`)
`<agentDir>/settings.json` under
Pi's `<settingsPath>.lock` directory lock, coordinated with `ModelSource.Apply`
via a shared `RWMutex` and without modifying personal `~/.pi/agent`. During
idle compaction, `compactPi` compares the active model's snapshotted launch
thresholds against `<agentDir>/settings.json` before pre-flight checks and
after preparation, retiring any stale parked Pi process with `no_process`.

The compatibility probe of the pinned Playwright catalog is
`TestPinnedPlaywrightCatalog`; it needs `LINGER_PLAYWRIGHT_COMPAT_ENTRY` and
`LINGER_PLAYWRIGHT_COMPAT_NODE`. The macOS read-only probe is
`TestPinnedCuaReadOnlyPermissions`; point `LINGER_CUA_COMPAT_EXECUTABLE` at a
verified asset.

Real desktop probes run on demand and are skipped by default:

| Test                         | Switch                                                | Covers                                                                                                                   |
| ---------------------------- | ----------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------ |
| `TestMacDesktopLive`         | `LINGER_MAC_DESKTOP_PROBE=1`                          | Non-Latin background input in TextEdit, whole-screen screenshot, separate browser                                        |
| `TestWindowsDesktopLive`     | `LINGER_WINDOWS_EXPECT=ready\|locked\|noninteractive` | Three lines of non-Latin text in Notepad, keys, whole-screen tools, lock screen, session 0, separate browser             |
| `TestUserChromeLive`         | `LINGER_USER_CHROME_PROBE=1`                          | Wrong token, connect, reconnect after restart, private storage, disconnect                                               |
| `TestNativeLinuxDesktopLive` | `LINGER_NATIVE_LINUX_LIVE=1`                          | Mousepad Unicode save, AT-SPI windows, screenshot, out-of-bounds, unknown-key and oversized-text refusal, cancelled drag |
| `TestNativeLinuxOpenURLLive` | `LINGER_NATIVE_LINUX_BROWSER_LIVE=1`                  | `open_url` in the default browser, a second URL in the running browser, a page that answers late                         |
| `TestNativeLinuxGNOMELive`   | `LINGER_NATIVE_LINUX_GNOME_LIVE=1`                    | GTK4 Text Editor read as text, `WINDOW_CHANGED` after the user activates another window, GTK4 Calculator clicks          |

The first three read `LINGER_COMPUTER_TOOLS` (the unpacked tool directory) and
`LINGER_NODE`; the Linux tests need only an isolated X11 session,
`TestNativeLinuxGNOMELive` a GNOME one, and
`TestNativeLinuxOpenURLLive` also a default browser.
`LINGER_PROBE_EVIDENCE` sets the evidence JSON path. `TestUserChromeLive` reads
the whole line the extension copied from `LINGER_USER_CHROME_TOKEN_FILE` or the
clipboard. Windows probes must run on the interactive desktop, for example started
with `schtasks /IT`.

During development, `LINGER_COMPUTER_CUA_PATH` makes the Daemon use an already
authorized Cua executable.

`LINGER_COMPUTER_UI_FEATURES` (default `"all"`) controls the 10 CUA and
Browser-Use runtime feature flags (`guide_v2`, `settle_v2`, `save_v2`,
`ax_boost`, `browser_fast`, `mask`, `think_gears`, `micro_prefix`,
`app_hints`, `pip`). Disable individual flags with `-<flag>` (for example
`"-pip,-think_gears"`) or set `"off"` for a complete runtime rollback.

Before delivery, still run `make check BASE=<target-branch>` from the repository
root; it includes the Computer's fast checks.
