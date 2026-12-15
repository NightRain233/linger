import {
  findRuntimeModelMatch,
  normalizeLocalPiModel,
} from "@linger/service-kit/local-pi-model";
import {
  formatRuntimeFailureDetail,
  type RuntimeExecutionFailure,
} from "../executor/provider.js";
import type {
  LocalModelActionAck,
  LocalModelActionCommand,
} from "./runner-local-models.js";
import type {
  LocalModelsKitActionAck,
  LocalModelsKitActionCommand,
} from "./runner-local-models-kit.js";
import type {
  LocalAsrTranscribeCommand,
  LocalAsrTranscribeResult,
  LocalSpeechActionAck,
  LocalSpeechActionCommand,
} from "./runner-local-speech.js";
import type {
  LocalTtsActionAck,
  LocalTtsActionCommand,
  LocalTtsStreamCommand,
  LocalTtsStreamStart,
  LocalTtsSynthesizeCommand,
  LocalTtsSynthesizeResult,
} from "./runner-local-tts.js";
import { stripStaticPrefixSharedSlotMarker } from "../prompt/prefix-boundary.js";
import type {
  BrowserConnectionStatus,
  ByokConfigInput,
  ByokModelList,
  ByokTestResult,
  ComputerPermissionStatus,
  LocalModel,
  LocalModelsSnapshot,
  ModelSourceStatus,
  RuntimeSetupStatus,
  SessionOptions,
} from "@linger/wire-contracts/runner-gateway/types";

export type LocalRuntimeType = "claude" | "codex" | "pi" | "antigravity";

export const isSupportedLocalRuntimeType = (
  value: unknown,
): value is LocalRuntimeType =>
  value === "codex" ||
  value === "claude" ||
  value === "pi" ||
  value === "antigravity";
// A Computer below this release is refused with `upgrade_required` and the
// user reruns the installer.
export const MINIMUM_COMPUTER_VERSION = "0.22.0";
// A Computer below this release, or without every required capability,
// connects only to receive `target_release` and runs no work until it
// reconnects as a current release. 0.44.0 adds the model call output cap.
export const MINIMUM_CURRENT_COMPUTER_VERSION = "0.44.0";
// The first release that speaks Runner protocol 2. A protocol 2 Computer
// below the current release updates itself from the welcome's
// `target_release`; an older protocol 2 build is refused.
export const FIRST_PROTOCOL_2_COMPUTER_VERSION = "0.43.0";
// The first release that decodes runner.welcome's `service_features`. An
// older Computer rejects the unknown key and would never reach its
// `target_release`, so it is welcomed without the field.
export const FIRST_SERVICE_FEATURES_COMPUTER_VERSION = "0.52.0";
// The first release that decodes a cancel for one model_invoke. An older
// Computer closes the connection on it, so its calls are never swapped out.
export const FIRST_MODEL_INVOKE_CANCEL_COMPUTER_VERSION = "0.53.0";
// The first release that runs `model_source` commands. An older Computer
// closes the connection on a command kind it cannot decode.
export const FIRST_MODEL_SOURCE_COMPUTER_VERSION = "0.54.0";
// Older Daemons do not decode Pi as a model_invoke Runtime.
export const FIRST_PI_MODEL_INVOKE_COMPUTER_VERSION = "0.55.0";
// The first release that decodes a BYOK path, endpoint and protocol and
// reports them back. An older Computer closes the connection on a byok input
// that carries them, so it gets no BYOK command and no `byok_endpoint`.
export const FIRST_BYOK_ENDPOINT_COMPUTER_VERSION = "0.56.0";
// The first release that decodes `stop_hook` on `provider.prepare`,
// `operation.prepare`, and `operation.start`. An older Computer rejects the
// unknown field and closes the connection, so the field is omitted for it.
export const FIRST_STOP_HOOK_COMPUTER_VERSION = "0.57.0";
// The first release that understands the `local_models_diagnostics` welcome
// feature and gates extended local-model availability reasons, refusal codes,
// and debug-mode metadata behind it.
export const FIRST_LOCAL_MODELS_DIAGNOSTICS_COMPUTER_VERSION = "0.58.0";
// The first release that understands the `model_invoke_outcomes` welcome
// feature and emits `context_too_long` and `unsupported` on executed
// `model_invoke`.
export const FIRST_MODEL_INVOKE_OUTCOMES_COMPUTER_VERSION = "0.60.0";

// The first release that understands the `local_models_engine` welcome feature
// and gates per-model engine, engine_label, concurrency, and host_ram_bytes
// fields behind it.
export const FIRST_LOCAL_MODELS_ENGINE_COMPUTER_VERSION = "0.61.0";

// The first release that decodes an explicit `model` on `execute`
// `model_invoke`. An older Computer rejects the unknown field and closes the
// connection, so the field is omitted for it.
export const FIRST_MODEL_INVOKE_MODEL_COMPUTER_VERSION = "0.62.0";

// The first release that decodes `previous_session` on `operation.start` and
// exports the superseded native session transcript (current Daemon builds write
// `./playground/.previous-context/<idx>.md`, and inject the actual exported path
// into `<system-reminder>`; keep 0.63.0 as the wire-field floor).
// Older Computers reject unknown envelope fields and close the connection, so
// the field is omitted for them.
export const FIRST_PREVIOUS_SESSION_COMPUTER_VERSION = "0.63.0";

// The first release that understands the `local_models_concurrency_probe`
// welcome feature and gates per-model `concurrency_probing` behind it.
export const FIRST_LOCAL_MODELS_CONCURRENCY_PROBE_COMPUTER_VERSION = "0.64.0";

// The first release that decodes `"pi"` in `SessionCompact.runtime_type`.
// Older Computers reject `"pi"` in `SessionCompact.runtime_type` and close the
// connection, so Pi session compaction is gated to this release and later.
export const FIRST_PI_SESSION_COMPACTION_COMPUTER_VERSION = "0.65.0";

// The first release that decodes `"antigravity"` in `SessionCompact.runtime_type`.
// Computers on 0.65.0 and earlier reject `"antigravity"` and close the connection.
export const FIRST_ANTIGRAVITY_SESSION_COMPACTION_COMPUTER_VERSION = "0.66.0";

// The first release that serves Antigravity native transcript history.
export const FIRST_ANTIGRAVITY_HISTORY_COMPUTER_VERSION = "0.67.0";

// The first release that decodes Antigravity as a `model_invoke` Runtime.
export const FIRST_ANTIGRAVITY_MODEL_INVOKE_COMPUTER_VERSION = "0.67.0";

// The first release that understands the `local_voice_asr` welcome feature and
// handles `runner.local_speech`, `execute:local_speech_action`, and
// `execute:local_asr_transcribe`.
export const FIRST_LOCAL_VOICE_ASR_COMPUTER_VERSION = "0.68.0";
// The first release that decodes `wake_local_model` on `execute`
// `model_invoke`. An older Computer rejects the unknown field and closes the
// connection, so the field is omitted for it.
export const FIRST_MODEL_INVOKE_WAKE_LOCAL_MODEL_COMPUTER_VERSION = "0.69.0";

// The first release that decodes `force` on `execute` `local_models` (for
// load). An older Computer rejects the unknown field and closes the
// connection, so force-load actions are refused before sending.
export const FIRST_LOCAL_MODELS_FORCE_LOAD_COMPUTER_VERSION = "0.70.0";

// The first release that accepts start_pairing and cancel_pairing browser
// connection commands and emits optional pairing fields on status.
export const FIRST_BROWSER_PAIRING_COMPUTER_VERSION = "0.71.0";

// The first release that decodes `"none"` in `ModelInvoke.reasoning_effort`.
// Older Computers reject `"none"` and fail or close the connection, so Agent
// Service downgrades `"none"` to `"low"` for releases below this floor.
export const FIRST_MODEL_INVOKE_NONE_EFFORT_COMPUTER_VERSION = "0.72.0";

// The first release that understands the `local_voice_tts` welcome feature and
// handles `runner.local_tts`, `execute:local_tts_action`, and
// `execute:local_tts_synthesize`.
export const FIRST_LOCAL_VOICE_TTS_COMPUTER_VERSION = "0.73.0";

// The first release that decodes `execute:local_tts_stream` and
// `cancel:local_tts_stream`. An older Computer closes the whole connection on
// a command it cannot decode, so Agent Service refuses the stream before
// sending it and Voice Runtime falls back to batch WAV synthesis.
export const FIRST_LOCAL_TTS_STREAM_COMPUTER_VERSION = "0.74.0";

// The first release that decodes execute:download_source. An older Computer
// closes the connection on a command kind it cannot decode.
export const FIRST_DOWNLOAD_SOURCE_COMPUTER_VERSION = "0.75.0";

// The first release that decodes execute:local_models action "upgrade_engine"
// and its defer_until_idle / force_terminate fields. An older Computer closes
// the connection on an action or field it cannot decode.
export const FIRST_LOCAL_MODELS_ENGINE_UPGRADE_COMPUTER_VERSION = "0.76.0";

// The first release that decodes explicit BYOK `concurrency` on
// `ByokConfigInput` and reports it on `ByokSummary` and `RuntimeModel` once
// welcomed with `byok_concurrency`.
export const FIRST_BYOK_CONCURRENCY_COMPUTER_VERSION = "0.77.0";

// The first release that decodes `stream_deltas` and
// `expected_session_instance_id` on `execute:model_invoke`, emits
// `model_invoke.delta` chunks when the welcome advertises
// `model_invoke_delta`, and accepts `context_id` on `local_tts_*`. An older
// Computer rejects unknown fields and closes the connection, so they are gated
// on this floor.
export const FIRST_MODEL_INVOKE_DELTA_COMPUTER_VERSION = "0.78.0";

// The first release that runs `runtime_setup` commands for zero-terminal
// installation, update, and web OAuth sign-in, and accepts `antigravity` in
// `model_source` commands (reporting `status.runtime: "antigravity"` once
// welcomed with `antigravity_model_source`).
export const FIRST_RUNTIME_SETUP_COMPUTER_VERSION = "0.79.0";

// The first release whose Context resolver consumes and strips
// `STATIC_PREFIX_SHARED_SLOT_MARKER` from `session_options` instructions.
// Older Daemons only strip `STATIC_PREFIX_END_MARKER` and would forward the
// shared-slot HTML comment literally to the model, so Agent Service strips it
// for releases below this floor (`"dev"` builds return `true` via
// `isComputerVersionAtLeast`).
export const FIRST_SHARED_STATIC_PREFIX_SLOT_COMPUTER_VERSION = "0.80.0";

const COMPUTER_RELEASE_VERSION = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/;

/** Source builds report `dev` and follow the current wire contract. */
export const isComputerVersionAtLeast = (
  version: unknown,
  minimum: string,
): boolean => {
  if (version === "dev") return true;
  const observed =
    typeof version === "string" ? COMPUTER_RELEASE_VERSION.exec(version) : null;
  const required = COMPUTER_RELEASE_VERSION.exec(minimum);
  if (!observed || !required) return false;
  const left = observed.slice(1, 4).map(Number);
  const right = required.slice(1, 4).map(Number);
  if (![...left, ...right].every(Number.isSafeInteger)) return false;
  for (let index = 0; index < 3; index += 1) {
    if (left[index] !== right[index]) return left[index]! > right[index]!;
  }
  return true;
};

/**
 * Strips `STATIC_PREFIX_SHARED_SLOT_MARKER` from `session_options` for Daemons
 * older than {@link FIRST_SHARED_STATIC_PREFIX_SLOT_COMPUTER_VERSION} so they
 * never send the literal HTML comment to a model.
 */
export function filterSessionOptionsForDaemon(
  sessionOptions: SessionOptions,
  daemonVersion: string,
): SessionOptions {
  if (
    isComputerVersionAtLeast(
      daemonVersion,
      FIRST_SHARED_STATIC_PREFIX_SLOT_COMPUTER_VERSION,
    )
  ) {
    return sessionOptions;
  }
  const baseInstructions =
    sessionOptions.base_instructions === undefined
      ? undefined
      : stripStaticPrefixSharedSlotMarker(sessionOptions.base_instructions);
  const developerInstructions =
    sessionOptions.developer_instructions === undefined
      ? undefined
      : stripStaticPrefixSharedSlotMarker(
          sessionOptions.developer_instructions,
        );
  if (
    baseInstructions === sessionOptions.base_instructions &&
    developerInstructions === sessionOptions.developer_instructions
  ) {
    return sessionOptions;
  }
  return {
    ...sessionOptions,
    ...(baseInstructions === undefined
      ? {}
      : { base_instructions: baseInstructions }),
    ...(developerInstructions === undefined
      ? {}
      : { developer_instructions: developerInstructions }),
  };
}

/** Local Computer Context executors and parked Codex share this idle window. */
export const LOCAL_COMPUTER_IDLE_TIMEOUT_MS = 20 * 60 * 1000;

export interface LocalComputerModel {
  readonly id: string;
  readonly label: string;
  readonly allowedReasoningEffort?: readonly LocalReasoningEffort[];
  readonly defaultReasoningEffort?: LocalReasoningEffort;
  /** Context length in tokens as the Computer reports it. */
  readonly contextWindow?: number;
  /** The model the Runtime runs when none is selected. */
  readonly isDefault?: boolean;
  /** How the Runtime reaches the model: through a configured gateway (api)
   * or the signed-in account (subscription). */
  readonly link?: "api" | "subscription";
  /** Verified effective concurrency reported by the Computer when known. */
  readonly concurrency?: number;
  /** True when `concurrency` was explicitly configured by the operator or
   * statically probed from a private server's slot count (for example BYOK
   * settings or llama.cpp /props) rather than probed from a local library
   * model. */
  readonly concurrencyFixed?: boolean;
}

export type LocalReasoningEffort = string;

export const MAX_RUNTIME_MODEL_REASONING_EFFORTS = 32;

export interface LocalRuntimeModelDefinition extends LocalComputerModel {
  /** Exact provider model sent over the Gateway; omitted selects the host Runtime default. */
  readonly runtimeModel?: string;
}

export type LocalRuntimeModelCatalog = Readonly<
  Record<LocalRuntimeType, readonly LocalRuntimeModelDefinition[]>
>;

export const DEFAULT_LOCAL_RUNTIME_MODELS: LocalRuntimeModelCatalog = {
  pi: [{ id: "pi-default", label: "Pi default", allowedReasoningEffort: [] }],
  claude: [
    {
      id: "claude-default",
      label: "Claude default",
      allowedReasoningEffort: [],
    },
  ],
  codex: [
    { id: "codex-default", label: "Codex default", allowedReasoningEffort: [] },
  ],
  antigravity: [
    {
      id: "antigravity-default",
      label: "Antigravity default",
      allowedReasoningEffort: [],
    },
  ],
};

export interface LocalPlacementRequirement {
  readonly type: "local";
  readonly tenantId: string;
  readonly ownerActorId: string;
  readonly computerId: string;
  readonly runtimeType: LocalRuntimeType;
  readonly workspaceGrantId: string;
  /** Advances whenever TeamHub moves the Agent to another Computer, Runtime or grant. */
  readonly assignmentRevision: number;
}

export interface LocalComputerManagement {
  removeLocalComputer(command: {
    readonly tenantId: string;
    readonly ownerActorId: string;
    readonly computerId: string;
  }): void | Promise<void>;

  runLocalComputerMutation<T>(
    computerId: string,
    operation: () => Promise<T>,
  ): Promise<T>;

  scanLocalSkills?(
    command: LocalSkillScanCommand,
  ): Promise<LocalSkillScanResult>;

  connectLocalBrowser?(
    command: LocalBrowserConnectionCommand,
  ): Promise<LocalBrowserConnectionStatus>;

  computerPermissions?(
    command: LocalComputerPermissionCommand,
  ): Promise<LocalComputerPermissionStatus>;

  actOnLocalModels?(
    command: LocalModelActionCommand,
  ): Promise<LocalModelActionAck>;

  actOnLocalModelsKit?(
    command: LocalModelsKitActionCommand,
  ): Promise<LocalModelsKitActionAck>;

  actOnLocalSpeech?(
    command: LocalSpeechActionCommand,
  ): Promise<LocalSpeechActionAck>;

  transcribeLocalAsr?(
    command: LocalAsrTranscribeCommand,
  ): Promise<LocalAsrTranscribeResult>;

  actOnLocalTts?(command: LocalTtsActionCommand): Promise<LocalTtsActionAck>;

  synthesizeLocalTts?(
    command: LocalTtsSynthesizeCommand,
  ): Promise<LocalTtsSynthesizeResult>;

  streamLocalTts?(command: LocalTtsStreamCommand): Promise<LocalTtsStreamStart>;

  modelSource?(command: LocalModelSourceCommand): Promise<{
    readonly status?: ModelSourceStatus;
    readonly testResult?: ByokTestResult;
    readonly modelList?: ByokModelList;
  }>;

  downloadSource?(
    command: LocalDownloadSourceCommand,
  ): Promise<LocalDownloadSourceState>;

  runtimeSetup?(
    command: LocalRuntimeSetupCommand,
  ): Promise<LocalRuntimeSetupStatus>;

  /** Returns the placed model as the connected Computer reports it. */
  requireLocalPlacement(
    requirement: LocalPlacementRequirement,
    modelId: string,
    reasoningEffort?: LocalReasoningEffort,
  ): LocalRuntimeModelDefinition;
}

export interface LocalSkillScanCommand {
  readonly tenantId: string;
  readonly ownerActorId: string;
  readonly computerId: string;
  readonly commandId: string;
  readonly scanId: string;
  readonly runtimeType: LocalRuntimeType;
  readonly expiresAt: string;
  readonly signal?: AbortSignal;
}

export type LocalBrowserConnectionStatus = BrowserConnectionStatus;

/**
 * Reads, configures, or disconnects the owner's own Chrome on one Local
 * Computer. `extensionToken` is only valid with `configure` and must never be
 * logged, persisted, or returned.
 */
export interface LocalBrowserConnectionCommand {
  readonly tenantId: string;
  readonly ownerActorId: string;
  readonly computerId: string;
  readonly action:
    | "status"
    | "configure"
    | "disconnect"
    | "skip"
    | "start_pairing"
    | "cancel_pairing";
  readonly profile?: string;
  readonly extensionToken?: string;
  readonly signal?: AbortSignal;
}

export type LocalComputerPermissionStatus = ComputerPermissionStatus;

/**
 * Reads or acts on the macOS privacy permissions of one Local Computer.
 * `subject` is required for every action except status, and `permission`
 * for prompt and open_settings.
 */
export interface LocalComputerPermissionCommand {
  readonly tenantId: string;
  readonly ownerActorId: string;
  readonly computerId: string;
  readonly action: "status" | "prompt" | "open_settings" | "relaunch";
  readonly subject?: "linger" | "computer_use";
  readonly permission?: "screen_recording" | "accessibility";
  readonly signal?: AbortSignal;
}

export interface LocalSkillScanResult {
  readonly scanId: string;
  readonly computerId: string;
  readonly runtimeType: LocalRuntimeType;
  readonly expiresAt: string;
  readonly items: readonly LocalSkillCandidate[];
}

export interface LocalSkillCandidate {
  readonly nativeSource?: string;
  readonly nativeEnabled?: boolean;
  readonly candidateRef: string;
  readonly name: string;
  readonly description: string;
  readonly packageSha256: string;
  readonly fileCount: number;
  readonly sizeBytes: number;
  readonly normalizations: readonly string[];
  readonly riskFlags: readonly string[];
  readonly importability: "ready" | "unsupported";
  readonly errorCode?: string;
  readonly errorDetail?: string;
  readonly manifestExcerpt?: string;
}

export interface LocalAgentRunnerManagement extends LocalComputerManagement {
  ensureReadyLocalAgentRunner(options: {
    readonly placement: LocalPlacementRequirement;
    readonly modelId: string;
    readonly reasoningEffort?: LocalReasoningEffort;
    readonly agentId: string;
    readonly signal?: AbortSignal;
  }): Promise<number>;

  /**
   * TeamHub committed the Agent on this Computer. Releasing the Agent's
   * Contexts on a Computer it left does not wait for that Computer.
   */
  noteAgentPlacement(agentId: string, computerId: string): Promise<void>;

  /** Persist removal of every Runner of a revoked Agent; an offline Computer applies it when it reconnects. */
  finalizeDeletedLocalAgentRunner(agentId: string): Promise<void>;
}

export class LocalComputerPlacementError extends Error {
  constructor(message = "Local Computer is unavailable") {
    super(message);
    this.name = "LocalComputerPlacementError";
  }
}

export class LocalComputerOfflineError extends LocalComputerPlacementError {
  constructor(message = "Local Computer is offline") {
    super(message);
    this.name = "LocalComputerOfflineError";
  }
}

/** A new-runtime admission diagnostic, not proof that an active Turn stopped. */
export class LocalRuntimeAdmissionUnavailableError extends LocalComputerOfflineError {
  constructor() {
    super("Local Computer runtime is unavailable");
    this.name = "LocalRuntimeAdmissionUnavailableError";
  }
}

/** Only pure offline failures are waiting; mixed cleanup/provider failures still alert. */
export const isLocalComputerOfflineError = (error: unknown): boolean =>
  error instanceof LocalComputerOfflineError ||
  (error instanceof AggregateError &&
    error.errors.length > 0 &&
    error.errors.every(isLocalComputerOfflineError));

/**
 * The Computer does not offer the Agent's model or reasoning effort. Only a
 * configuration change fixes it, so activation fails the queued Runs with
 * this public failure instead of leaving them silently queued.
 */
export class LocalComputerModelError extends LocalComputerPlacementError {
  readonly failure: RuntimeExecutionFailure;

  constructor(
    runtimeType: LocalRuntimeType,
    message = "Local Computer model is unavailable",
  ) {
    super(message);
    this.name = "LocalComputerModelError";
    const detail = formatRuntimeFailureDetail(message);
    this.failure = {
      code: "model_not_offered",
      runtime_type: runtimeType,
      ...(detail ? { detail } : {}),
    };
  }
}

/**
 * The Computer could not load the Agent's local model (for example, not enough
 * free memory, not downloaded, or load timed out).
 */
export class LocalModelUnavailableError extends LocalComputerPlacementError {
  readonly failure: RuntimeExecutionFailure;

  constructor(
    runtimeType: LocalRuntimeType,
    message = "Local Computer model could not be loaded",
  ) {
    super(message);
    this.name = "LocalModelUnavailableError";
    const detail = formatRuntimeFailureDetail(message);
    this.failure = {
      code: "local_model_unavailable",
      runtime_type: runtimeType,
      ...(detail ? { detail } : {}),
    };
  }
}

export class LocalRuntimeAuthenticationRequiredError extends LocalComputerPlacementError {
  readonly code = "RUNTIME_AUTHENTICATION_REQUIRED";
  readonly failure: RuntimeExecutionFailure;

  constructor(
    runtimeType: LocalRuntimeType,
    message = "Local Runtime authentication is required",
  ) {
    super(message);
    this.name = "LocalRuntimeAuthenticationRequiredError";
    this.failure = {
      code: "authentication_required",
      runtime_type: runtimeType,
    };
  }
}

/**
 * Structured Run failure carried by a local Computer placement or readiness
 * error, so activation and the Run loop classify the same set of causes.
 */
export function localComputerRunFailure(
  error: unknown,
): RuntimeExecutionFailure | null {
  if (
    error instanceof LocalComputerModelError ||
    error instanceof LocalModelUnavailableError ||
    error instanceof LocalRuntimeAuthenticationRequiredError
  ) {
    return error.failure;
  }
  return null;
}

export class LocalAgentRunnerReadinessError extends LocalComputerPlacementError {
  constructor(message = "Local Agent Runner is not ready") {
    super(message);
    this.name = "LocalAgentRunnerReadinessError";
  }
}

export class LocalComputerNotFoundError extends Error {
  constructor(message = "Local Computer was not found") {
    super(message);
    this.name = "LocalComputerNotFoundError";
  }
}

export class LocalComputerCapabilityError extends LocalComputerPlacementError {
  constructor(message = "Local Computer does not support this capability") {
    super(message);
    this.name = "LocalComputerCapabilityError";
  }
}

export class LocalSkillOperationError extends Error {
  constructor(
    readonly code: string,
    message: string,
    readonly retryable: boolean,
  ) {
    super(message);
    this.name = "LocalSkillOperationError";
  }
}

/** The Computer rejected a browser connection command or did not answer. */
export class LocalBrowserConnectionError extends Error {
  constructor(
    readonly code: string,
    message: string,
    readonly retryable: boolean,
  ) {
    super(message);
    this.name = "LocalBrowserConnectionError";
  }
}

/** The Computer rejected a permission command or did not answer. */
export class LocalComputerPermissionError extends Error {
  constructor(
    readonly code: string,
    message: string,
    readonly retryable: boolean,
  ) {
    super(message);
    this.name = "LocalComputerPermissionError";
  }
}

export interface LocalModelSourceCommand {
  readonly tenantId: string;
  readonly ownerActorId: string;
  readonly computerId: string;
  readonly action: "status" | "test" | "models" | "apply";
  readonly mode?: "local" | "subscription" | "byok";
  readonly runtime?: LocalRuntimeType;
  readonly localModelId?: string;
  readonly byok?: ByokConfigInput;
  readonly signal?: AbortSignal;
}

/** The Computer rejected a model-source command or did not answer. */
export class LocalModelSourceError extends Error {
  constructor(
    readonly code: string,
    message: string,
    readonly retryable: boolean,
  ) {
    super(message);
    this.name = "LocalModelSourceError";
  }
}

export interface LocalDownloadSourceCommand {
  readonly tenantId: string;
  readonly ownerActorId: string;
  readonly computerId: string;
  readonly action: "status" | "set" | "redetect";
  readonly preference?: "auto" | "cn" | "global";
  readonly signal?: AbortSignal;
}

export interface LocalDownloadSourceState {
  readonly preference: "auto" | "cn" | "global";
  readonly effective_region?: "cn" | "global";
  readonly method?: "env" | "user" | "probe" | "fallback";
  readonly resolved_at?: string;
  readonly env_forced: boolean;
}

/** The Computer rejected a download-source command or did not answer. */
export class LocalDownloadSourceError extends Error {
  constructor(
    readonly code: string,
    message: string,
    readonly retryable: boolean,
  ) {
    super(message);
    this.name = "LocalDownloadSourceError";
  }
}

export type ManagedSetupRuntime = "codex" | "claude" | "antigravity";

export function isManagedSetupRuntime(
  value: unknown,
): value is ManagedSetupRuntime {
  return value === "codex" || value === "claude" || value === "antigravity";
}

export type LocalRuntimeSetupStatus = RuntimeSetupStatus;

/** Installs, updates, signs in to, submits a code for, or cancels a managed runtime setup. */
export interface LocalRuntimeSetupCommand {
  readonly tenantId: string;
  readonly ownerActorId: string;
  readonly computerId: string;
  readonly runtime: ManagedSetupRuntime;
  readonly action:
    | "status"
    | "install"
    | "update"
    | "login"
    | "submit_code"
    | "cancel";
  readonly method?: "browser" | "device";
  readonly code?: string;
  readonly signal?: AbortSignal;
}

/** The Computer rejected a runtime setup command or did not answer. */
export class LocalRuntimeSetupError extends Error {
  constructor(
    readonly code: string,
    message: string,
    readonly retryable: boolean,
  ) {
    super(message);
    this.name = "LocalRuntimeSetupError";
  }
}

export class LocalComputerHasAgentsError extends Error {
  readonly code = "local_computer_has_agents";

  constructor(readonly agentCount: number) {
    super(
      `Local Computer has ${agentCount} assigned ${agentCount === 1 ? "Agent" : "Agents"}`,
    );
    this.name = "LocalComputerHasAgentsError";
  }
}

export class LocalComputerBusyError extends Error {
  readonly code = "local_computer_busy";

  constructor(readonly operationCount: number) {
    super(
      `Local Computer is busy with ${operationCount} ${operationCount === 1 ? "Operation" : "Operations"}`,
    );
    this.name = "LocalComputerBusyError";
  }
}

const PREFERRED_DEFAULT_REASONING_EFFORTS: readonly LocalReasoningEffort[] = [
  "medium",
  "low",
  "high",
];

/**
 * Selects a valid default reasoning effort from a model's advertised levels:
 * the explicit default when offered, otherwise medium -> low -> high -> first
 * non-none level -> first offered level.
 */
export function resolveDefaultReasoningEffort(
  allowed: readonly LocalReasoningEffort[] | undefined,
  explicitDefault?: LocalReasoningEffort,
): LocalReasoningEffort | undefined {
  if (!allowed || allowed.length === 0) return undefined;
  if (explicitDefault !== undefined && allowed.includes(explicitDefault)) {
    return explicitDefault;
  }
  for (const candidate of PREFERRED_DEFAULT_REASONING_EFFORTS) {
    if (allowed.includes(candidate)) return candidate;
  }
  return allowed.find((effort) => effort !== "none") ?? allowed[0];
}

const REASONING_EFFORT_ORDER: readonly string[] = [
  "none",
  "minimal",
  "low",
  "medium",
  "high",
  "xhigh",
  "max",
  "ultra",
];

/** Orders canonical effort tokens from lowest to highest. */
export function reasoningEffortRank(effort: LocalReasoningEffort): number {
  return REASONING_EFFORT_ORDER.indexOf(effort === "off" ? "none" : effort);
}

/**
 * Keeps exact advertised tokens, including provider-specific levels. An
 * unsupported canonical effort steps down to the closest offered level.
 * Use the model's default when there is no comparable lower level or request.
 */
export function resolveSupportedReasoningEffort(
  model: LocalRuntimeModelDefinition,
  reasoningEffort: LocalReasoningEffort | undefined,
): LocalReasoningEffort | undefined {
  const allowed = model.allowedReasoningEffort ?? [];
  // A model without effort levels runs without one.
  if (allowed.length === 0) return undefined;
  if (reasoningEffort !== undefined) {
    if (allowed.includes(reasoningEffort)) return reasoningEffort;
    const requestedRank = reasoningEffortRank(reasoningEffort);
    let best: LocalReasoningEffort | undefined;
    let bestRank = -1;
    for (const effort of allowed) {
      const rank = reasoningEffortRank(effort);
      if (rank <= requestedRank && rank > bestRank) {
        best = effort;
        bestRank = rank;
      }
    }
    if (best !== undefined) return best;
  }
  return resolveDefaultReasoningEffort(allowed, model.defaultReasoningEffort);
}

export const resolveRuntimeModel = (
  runtime: RuntimeConfig,
  model: LocalRuntimeModelDefinition | undefined,
): RuntimeConfig => {
  if (!model) {
    return runtime;
  }
  const { model: _productModel, ...rest } = runtime;
  const supported = withSupportedReasoningEffort(rest, model);
  return model.runtimeModel === undefined
    ? supported
    : { ...supported, model: model.runtimeModel };
};

/**
 * Normalizes a runtime config's reasoning effort against the Computer model's
 * advertised levels and omits it when the model offers none.
 */
export const withSupportedReasoningEffort = <
  T extends {
    readonly type?: LocalRuntimeType;
    readonly reasoning_effort?: LocalReasoningEffort;
  },
>(
  runtime: T,
  model: LocalRuntimeModelDefinition,
): T => {
  const resolved = resolveSupportedReasoningEffort(
    model,
    runtime.reasoning_effort,
  );
  if (resolved === runtime.reasoning_effort) {
    return runtime;
  }
  const { reasoning_effort: _ignored, ...rest } = runtime;
  return (
    resolved === undefined ? rest : { ...rest, reasoning_effort: resolved }
  ) as T;
};

export const resolveOperationModel = (
  target: RunnerOperationTarget,
  model: LocalRuntimeModelDefinition | undefined,
): RunnerOperationTarget => {
  if (!model) {
    return target;
  }
  return {
    ...target,
    request: {
      ...target.request,
      runtime: resolveRuntimeModel(target.request.runtime, model),
    },
  };
};

export { normalizeLocalPiModel };

export const findRuntimeModel = (
  catalog: LocalRuntimeModelCatalog,
  runtimeType: LocalRuntimeType,
  modelId: string,
): LocalRuntimeModelDefinition | undefined =>
  findRuntimeModelMatch(catalog[runtimeType], runtimeType, modelId);

/** Claude reports no context window. On the signed-in account a model runs
 * with Anthropic's standard window unless its id selects the 1M one. */
function claudeSubscriptionWindow(id: string): number {
  return id.endsWith("[1m]") ? 1_000_000 : 200_000;
}

const positiveContextWindow = (value: unknown): number | undefined =>
  typeof value === "number" && Number.isSafeInteger(value) && value >= 1
    ? value
    : undefined;

const resolveModelContextWindow = (
  runtimeType: LocalRuntimeType,
  model: {
    readonly id: string;
    readonly context_window?: number;
    readonly link?: string;
  },
  localModel: LocalModel | undefined,
): number | undefined => {
  if (runtimeType === "pi" && localModel) {
    if (localModel.state === "loaded") {
      const effective = positiveContextWindow(
        localModel.effective_posture?.context_tokens,
      );
      if (effective !== undefined) return effective;
      if (model.context_window !== undefined) return model.context_window;
      return positiveContextWindow(localModel.context_tokens);
    }
    const nominal = positiveContextWindow(localModel.context_tokens);
    if (nominal !== undefined) return nominal;
  }
  if (model.context_window !== undefined) {
    return model.context_window;
  }
  if (runtimeType === "claude" && model.link === "subscription") {
    return claudeSubscriptionWindow(model.id);
  }
  return undefined;
};

export const runtimeModelCatalogForComputer = (
  hello: RunnerHello,
  fallback: LocalRuntimeModelCatalog,
  localModelsSnapshot?: LocalModelsSnapshot,
): LocalRuntimeModelCatalog => {
  const localModelsByPiId = new Map<string, LocalModel>();
  if (localModelsSnapshot?.available) {
    for (const row of localModelsSnapshot.models) {
      if (row.pi_model) {
        localModelsByPiId.set(normalizeLocalPiModel(row.pi_model), row);
      }
    }
  }
  const catalog = {} as Record<
    LocalRuntimeType,
    readonly LocalRuntimeModelDefinition[]
  >;
  for (const runtimeType of ["claude", "codex", "pi", "antigravity"] as const) {
    const diagnostic = hello.runtime_diagnostics.find(
      ({ type }) => type === runtimeType,
    );
    const legacyDefaults = fallback[runtimeType].filter(
      ({ runtimeModel }) => runtimeModel === undefined,
    );
    const legacyDefaultIds = new Set(legacyDefaults.map(({ id }) => id));
    const discovered = (diagnostic?.models ?? []).map((model) => {
      const seenEfforts = new Set<string>();
      const allowedReasoningEffort: LocalReasoningEffort[] = [];
      for (const effort of model.allowed_reasoning_effort ?? []) {
        if (!isLocalReasoningEffort(effort) || seenEfforts.has(effort)) {
          continue;
        }
        seenEfforts.add(effort);
        allowedReasoningEffort.push(effort);
        if (
          allowedReasoningEffort.length >= MAX_RUNTIME_MODEL_REASONING_EFFORTS
        ) {
          break;
        }
      }
      const defaultReasoningEffort = resolveDefaultReasoningEffort(
        allowedReasoningEffort,
        model.default_reasoning_effort,
      );
      const contextWindow = resolveModelContextWindow(
        runtimeType,
        model,
        runtimeType === "pi"
          ? localModelsByPiId.get(normalizeLocalPiModel(model.id))
          : undefined,
      );
      const explicitConcurrency =
        typeof model.concurrency === "number" &&
        Number.isSafeInteger(model.concurrency) &&
        model.concurrency >= 1
          ? model.concurrency
          : undefined;
      return {
        id: model.id,
        label: model.label,
        ...(legacyDefaultIds.has(model.id) ? {} : { runtimeModel: model.id }),
        allowedReasoningEffort,
        ...(defaultReasoningEffort ? { defaultReasoningEffort } : {}),
        ...(contextWindow !== undefined ? { contextWindow } : {}),
        ...(model.is_default ? { isDefault: true } : {}),
        ...(model.link ? { link: model.link } : {}),
        ...(explicitConcurrency !== undefined
          ? { concurrency: explicitConcurrency, concurrencyFixed: true }
          : {}),
      };
    });
    catalog[runtimeType] = diagnostic?.model_catalog_error
      ? []
      : diagnostic && diagnostic.models === undefined
        ? legacyDefaults
        : discovered;
  }
  validateRuntimeModelCatalog(catalog);

  return catalog;
};

export const assertRuntimeModelCatalogCapability = (
  hello: RunnerHello,
): void => {
  runtimeModelCatalogForComputer(hello, DEFAULT_LOCAL_RUNTIME_MODELS);
};

export const validateRuntimeModelCatalog = (
  catalog: LocalRuntimeModelCatalog,
): LocalRuntimeModelCatalog => {
  const result = {} as Record<
    LocalRuntimeType,
    readonly LocalRuntimeModelDefinition[]
  >;
  for (const runtimeType of ["claude", "codex", "pi", "antigravity"] as const) {
    const models = catalog[runtimeType];
    const ids = new Set<string>();
    if (!Array.isArray(models) || models.length > 100) {
      throw new TypeError(
        `Local Runtime "${runtimeType}" must configure 0-100 models`,
      );
    }
    result[runtimeType] = models.map((model) => {
      if (
        typeof model !== "object" ||
        model === null ||
        typeof model.id !== "string" ||
        model.id.trim().length === 0 ||
        Array.from(model.id).length > 160 ||
        ids.has(model.id) ||
        typeof model.label !== "string" ||
        model.label.trim().length === 0 ||
        Array.from(model.label).length > 160 ||
        (model.runtimeModel !== undefined &&
          (typeof model.runtimeModel !== "string" ||
            model.runtimeModel.trim().length === 0 ||
            Array.from(model.runtimeModel).length > 160)) ||
        (model.contextWindow !== undefined &&
          (!Number.isSafeInteger(model.contextWindow) ||
            model.contextWindow < 1)) ||
        (model.isDefault !== undefined &&
          typeof model.isDefault !== "boolean") ||
        (model.link !== undefined &&
          model.link !== "api" &&
          model.link !== "subscription") ||
        (model.concurrency !== undefined &&
          (!Number.isSafeInteger(model.concurrency) ||
            model.concurrency < 1 ||
            model.concurrency > 64)) ||
        (model.concurrencyFixed !== undefined &&
          typeof model.concurrencyFixed !== "boolean")
      ) {
        throw new TypeError(
          `Local Runtime "${runtimeType}" has an invalid model`,
        );
      }
      ids.add(model.id);
      const allowedReasoningEffort = model.allowedReasoningEffort ?? [];
      if (
        !Array.isArray(allowedReasoningEffort) ||
        allowedReasoningEffort.length > MAX_RUNTIME_MODEL_REASONING_EFFORTS ||
        allowedReasoningEffort.some(
          (effort, index) =>
            !isLocalReasoningEffort(effort) ||
            allowedReasoningEffort.indexOf(effort) !== index,
        ) ||
        (model.defaultReasoningEffort !== undefined &&
          !allowedReasoningEffort.includes(model.defaultReasoningEffort))
      ) {
        throw new TypeError(
          `Local Runtime "${runtimeType}" has invalid reasoning efforts`,
        );
      }
      return { ...model, allowedReasoningEffort: [...allowedReasoningEffort] };
    });
  }
  return result;
};

export const isLocalReasoningEffort = (
  value: unknown,
): value is LocalReasoningEffort =>
  typeof value === "string" && /^[A-Za-z0-9][A-Za-z0-9_-]{0,19}$/.test(value);

export const parseLocalPlacement = (
  value: unknown,
): LocalPlacementRequirement => {
  if (!isRecord(value)) {
    throw new TypeError("Local placement must be an object");
  }
  const expectedKeys = [
    "assignmentRevision",
    "computerId",
    "ownerActorId",
    "runtimeType",
    "tenantId",
    "type",
    "workspaceGrantId",
  ] as const;
  if (
    Object.keys(value).length !== expectedKeys.length ||
    !expectedKeys.every((key) => key in value) ||
    value.type !== "local" ||
    !isProtocolId(value.tenantId) ||
    !isProtocolId(value.ownerActorId) ||
    !isProtocolId(value.computerId) ||
    !isSupportedLocalRuntimeType(value.runtimeType) ||
    !isProtocolId(value.workspaceGrantId) ||
    !Number.isSafeInteger(value.assignmentRevision) ||
    (value.assignmentRevision as number) < 1
  ) {
    throw new TypeError("Local placement is invalid");
  }
  return value as unknown as LocalPlacementRequirement;
};

const isProtocolId = (value: unknown): value is string =>
  typeof value === "string" &&
  value.length <= 64 &&
  /^[A-Za-z0-9][A-Za-z0-9_-]*$/.test(value);

import type {
  RunnerHello,
  RuntimeConfig,
} from "@linger/wire-contracts/runner-gateway/types";

import type { RunnerOperationTarget } from "./runner-operation.js";
import { isRecord } from "@linger/service-kit";
