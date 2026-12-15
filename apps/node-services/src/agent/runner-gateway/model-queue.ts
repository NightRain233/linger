import {
  managedPiModelSource,
  normalizeLocalPiModel,
  sameLocalPiModel,
} from "@linger/service-kit/local-pi-model";
import {
  admissionLimit,
  INTERACTIVE_PRIORITY,
  isBackgroundModelCall,
  isModelCallKind,
  RunPriority,
  type ModelLease,
  type ModelLeaseResult,
} from "../../model-tasks.js";
import { ModelPlaces, type ModelPlace } from "./model-places.js";
import { logAgentEvent } from "../observability/agent-log.js";
import {
  AdaptiveLimit,
  BATCH_MIN_OUTPUT_TOKENS,
  Occupancy,
  type ConcurrencyRange,
  type ModelSignal,
} from "./adaptive-limit.js";
import type { LocalModelsSnapshot } from "@linger/wire-contracts/runner-gateway/types";
import {
  findRuntimeModel,
  type LocalComputerModel,
  type LocalRuntimeModelCatalog,
  type LocalRuntimeType,
} from "./local-computer-management.js";

/** One Runtime on one Computer, which model work queues for. */
export interface ModelEndpoint {
  readonly computerId: string;
  readonly runtimeType: LocalRuntimeType;
  /** Optional target model ID when a Runtime (e.g. Pi) serves both local and BYOK models. */
  readonly model?: string;
}

/** Whether two endpoints map to the same model-queue lane. */
export function sameModelEndpoint(a: ModelEndpoint, b: ModelEndpoint): boolean {
  return endpointKey(a) === endpointKey(b);
}

/**
 * Resolves a caller-supplied model selector (including `"pi-default"` and
 * legacy local/BYOK Pi aliases) against the Computer's Runtime catalog so
 * operations, model invocations, and session compactions share one lane.
 */
export function resolveQueueEndpoint(
  computerId: string,
  runtimeType: LocalRuntimeType,
  requestedModel: string | undefined,
  catalog: LocalRuntimeModelCatalog,
): ModelEndpoint {
  const resolvedModel = requestedModel
    ? (findRuntimeModel(catalog, runtimeType, requestedModel)?.id ??
      requestedModel)
    : undefined;
  return {
    computerId,
    runtimeType,
    ...(resolvedModel ? { model: resolvedModel } : {}),
  };
}

export interface ModelWork {
  /** Lowest first; see model-tasks. A raised Run priority re-ranks the wait. */
  readonly priority: number | RunPriority;
  /** A call kind, a Run kind or compaction. */
  readonly kind: string;
  /** Names the work in the log. */
  readonly key: string;
  /** The conversation or chain whose prompt prefix this work can reuse. */
  readonly affinity?: string;
  /** Comparable background workload key for BYOK batch throughput probing. */
  readonly batchKey?: string;
  /** A chain's steps share this signal, which aborts when the chain ends. */
  readonly chain?: AbortSignal;
}

/** How long interactive work waits for a place before the log says who
 * holds the places and why none of them yields. */
export const INTERACTIVE_STALL_MS = 30_000;

/** Locality protection after a completed background chain step. */
export const CHAIN_NEXT_STEP_MS = 1_000;

/** Cache protection between interactive turns on constrained local models. */
export const CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS = 10 * 60_000;
/** Background quiet hold after a cold Room-presence activation on a constrained local model. */
export const CONSTRAINED_LOCAL_PRESENCE_HOLD_MS = 60_000;
/** Background quiet hold after a constrained local PolyStrata model loads so Layer-1 prefix warm-up completes uncontended. */
export const CONSTRAINED_LOCAL_WARMUP_HOLD_MS = 45_000;
export const CONSTRAINED_LOCAL_VRAM_MAX_BYTES = 16 * 1024 ** 3;
const MAX_FOREGROUND_QUIET_MS = 2_147_483_647;
/** Strictly above INTERACTIVE_PRIORITY so RunnerGateway yields only yieldable
 * background model calls (priority >= 30) and never interrupts active Run Operations. */
const PRESENCE_BACKGROUND_YIELD_PRIORITY = INTERACTIVE_PRIORITY + 1;

/**
 * Resolves the constrained local-model foreground quiet window from
 * `LINGER_LOCAL_FOREGROUND_QUIET_MS`, falling back to
 * `CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS` when unset or invalid.
 */
export function resolveConstrainedLocalForegroundQuietMs(
  env: NodeJS.ProcessEnv = process.env,
): number {
  const raw = env.LINGER_LOCAL_FOREGROUND_QUIET_MS?.trim();
  if (!raw || !/^\d+$/.test(raw)) {
    return CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS;
  }
  const parsed = Number(raw);
  if (
    !Number.isSafeInteger(parsed) ||
    parsed < 0 ||
    parsed > MAX_FOREGROUND_QUIET_MS
  ) {
    return CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS;
  }
  return parsed;
}

/** A Runtime whose every model is on the signed-in account. */
const SUBSCRIPTION_CONCURRENCY: ConcurrencyRange = { initial: 10, max: 10 };
/** A Runtime that reaches its models through an API link, or whose models
 * are unknown. */
const API_CONCURRENCY: ConcurrencyRange = { initial: 1, max: 8 };
/** An unfixed BYOK endpoint starts at 1 and probes up to 8 via batch TPS. */
const BYOK_AUTO_CONCURRENCY: ConcurrencyRange = {
  initial: 1,
  max: 8,
  strategy: "batch_tps",
};
const GATE_BACKOFF_INITIAL_MS = 5_000;
const GATE_BACKOFF_MAX_MS = 60_000;
/** Outcomes that prove a half-open recovery probe reached and completed on the endpoint. */
const HALF_OPEN_SUCCESS_OUTCOMES: ReadonlySet<string> = new Set([
  "completed",
  "output_limited",
  "operation.completed",
  "compacted",
  "nothing_to_compact",
]);
/** Maximum age of already-active matching background leases that may join a
 * freshly formed comparable batch cohort (e.g., Promise.all fan-out). */
const COHORT_JOIN_WINDOW_MS = 250;

/** Whether a Pi Runtime model ID belongs to the BYOK model source. */
export function isByokModelId(id: string | undefined): boolean {
  if (!id) return false;
  return (
    id === "localmodels-byok" ||
    id === "localmodels/localmodels-byok" ||
    id.startsWith("localmodels-byok/")
  );
}

function isValidConcurrency(value: number | undefined): value is number {
  return value !== undefined && Number.isSafeInteger(value) && value >= 1;
}

function isByokManagedRange(range: ConcurrencyRange): boolean {
  return Boolean(range.fixed) || range.strategy === "batch_tps";
}

function pinnedLocalConcurrency(limit: number): ConcurrencyRange {
  return { initial: limit, max: limit, pinned: true };
}

/**
 * Units an endpoint runs at once, from where it starts to how far probing may
 * take it. The signed-in account serves many requests and starts high.
 * BYOK endpoints follow three buckets: pinned manual or trusted private
 * `/props` concurrency (`fixed: true`), or unfixed auto probing (`1..8` via
 * comparable batch TPS). Verified local library concurrency stays pinned at
 * the reported slot count.
 */
export function endpointConcurrency(
  models:
    | readonly (Pick<
        LocalComputerModel,
        "link" | "concurrency" | "concurrencyFixed"
      > & {
        readonly id?: string;
        readonly isDefault?: boolean;
      })[]
    | undefined,
  localModels?: LocalModelsSnapshot,
  targetModel?: string,
): ConcurrencyRange {
  if (models?.length && models.every(({ link }) => link === "subscription")) {
    return SUBSCRIPTION_CONCURRENCY;
  }
  const defaultModel = models?.length
    ? (models.find((model) => model.isDefault) ??
      (models.every((model) => isByokModelId(model.id))
        ? models[0]
        : undefined))
    : undefined;
  const targetIsLocal =
    targetModel !== undefined && managedPiModelSource(targetModel) === "local";
  const targetIsByok = isByokModelId(targetModel);
  if (
    targetIsByok ||
    (!targetIsLocal && defaultModel && isByokModelId(defaultModel.id))
  ) {
    const byokModel = targetIsByok
      ? (models?.find((model) => model.id === targetModel) ??
        (defaultModel && isByokModelId(defaultModel.id)
          ? defaultModel
          : undefined) ??
        models?.find((model) => isByokModelId(model.id)))
      : defaultModel;
    if (isValidConcurrency(byokModel?.concurrency)) {
      return {
        initial: byokModel.concurrency,
        max: byokModel.concurrency,
        fixed: true,
      };
    }
    return BYOK_AUTO_CONCURRENCY;
  }
  const localCatalog = models?.filter(
    (model) =>
      model.link !== "subscription" &&
      !isByokModelId(model.id) &&
      (!model.concurrencyFixed || managedPiModelSource(model.id) === "local"),
  );
  if (targetIsLocal) {
    const matchedLocal = localCatalog?.find((model) =>
      sameLocalPiModel(model.id, targetModel),
    );
    if (isValidConcurrency(matchedLocal?.concurrency)) {
      return pinnedLocalConcurrency(matchedLocal.concurrency);
    }
    const libraryRows = localModels?.available ? localModels.models : undefined;
    const matchedRow = libraryRows?.find(
      (row) =>
        row.state === "loaded" && sameLocalPiModel(row.pi_model, targetModel),
    );
    if (isValidConcurrency(matchedRow?.concurrency)) {
      return pinnedLocalConcurrency(matchedRow.concurrency);
    }
    // A specific local model without measured concurrency must not inherit
    // another loaded local model's slot pin; only the legacy generic local
    // sentinel falls through to the catalog/snapshot summary below.
    if (
      normalizeLocalPiModel(targetModel) !== "localmodels/localmodels-agent"
    ) {
      return API_CONCURRENCY;
    }
  }
  const explicitConcurrencies =
    localCatalog
      ?.map((model) => model.concurrency)
      .filter(isValidConcurrency) ?? [];
  if (explicitConcurrencies.length > 0) {
    return pinnedLocalConcurrency(Math.min(...explicitConcurrencies));
  }
  const libraryRows = localModels?.available ? localModels.models : undefined;
  if (libraryRows?.length) {
    const modelIds = new Set(
      localCatalog?.map((model) => normalizeLocalPiModel(model.id)),
    );
    const loadedConcurrencies = libraryRows
      .filter(
        (row) =>
          row.state === "loaded" &&
          (!models?.length ||
            (row.pi_model &&
              modelIds.has(normalizeLocalPiModel(row.pi_model)))),
      )
      .map((row) => row.concurrency)
      .filter(isValidConcurrency);
    if (loadedConcurrencies.length > 0) {
      return pinnedLocalConcurrency(Math.min(...loadedConcurrencies));
    }
  }
  return API_CONCURRENCY;
}

interface EndpointLocality {
  readonly foregroundHoldMs: number;
  readonly modelIdentity?: string;
  readonly hasLoadedModel?: boolean;
}

interface LocalityModel extends Pick<
  LocalComputerModel,
  "link" | "isDefault" | "concurrency" | "concurrencyFixed"
> {
  readonly id?: string;
}

function isConstrainedLocalHost(localModels: LocalModelsSnapshot): boolean {
  const poolBytes = localModels.pools
    .filter(
      ({ kind, total_bytes }) =>
        (kind === "gpu" || kind === "unified") && total_bytes > 0,
    )
    .map(({ total_bytes }) => total_bytes);
  if (poolBytes.length > 0) {
    return Math.max(...poolBytes) <= CONSTRAINED_LOCAL_VRAM_MAX_BYTES;
  }
  const gpuBytes = (localModels.host?.gpus ?? [])
    .map(({ total_bytes }) => total_bytes)
    .filter((bytes) => bytes > 0);
  if (gpuBytes.length > 0) {
    return Math.max(...gpuBytes) <= CONSTRAINED_LOCAL_VRAM_MAX_BYTES;
  }
  const ram = localModels.host?.ram_total_bytes ?? 0;
  return ram > 0 && ram <= CONSTRAINED_LOCAL_VRAM_MAX_BYTES;
}

/** Identifies the serving model across catalog refreshes, including unloads
 * and replacements at the same concurrency and GPU memory size. */
export function endpointLocality(
  models: readonly LocalityModel[] | undefined,
  localModels?: LocalModelsSnapshot,
  targetModel?: string,
): EndpointLocality {
  const model = targetModel
    ? models?.find(
        (entry) =>
          entry.id === targetModel || sameLocalPiModel(entry.id, targetModel),
      )
    : (models?.find(({ isDefault }) => isDefault) ?? models?.[0]);
  const rawModelId = model?.id ?? targetModel;
  const modelId = normalizeLocalPiModel(rawModelId) || undefined;
  if (!localModels?.available || model?.link === "subscription") {
    return { foregroundHoldMs: 0, modelIdentity: modelId };
  }
  if (isByokModelId(modelId)) {
    if (
      model?.concurrency === 1 &&
      model?.concurrencyFixed === true &&
      isConstrainedLocalHost(localModels)
    ) {
      return {
        foregroundHoldMs: resolveConstrainedLocalForegroundQuietMs(),
        modelIdentity: modelId,
      };
    }
    return { foregroundHoldMs: 0, modelIdentity: modelId };
  }

  const selected = localModels.models.find((row) =>
    sameLocalPiModel(row.pi_model, modelId),
  );
  if (
    !selected &&
    managedPiModelSource(modelId) !== "local" &&
    !modelId?.startsWith("localmodels-library/")
  ) {
    return { foregroundHoldMs: 0, modelIdentity: modelId };
  }

  // A concrete selector must never inherit a different loaded model's cache.
  const concreteTarget =
    targetModel &&
    normalizeLocalPiModel(targetModel) !== "localmodels/localmodels-agent";
  const rows =
    selected?.state === "loaded"
      ? [selected]
      : localModels.models
          .filter((row) => !concreteTarget && row.state === "loaded")
          .sort((a, b) => a.id.localeCompare(b.id));
  const constrained = rows.some((row) => {
    const pool = localModels.pools.find(({ id, kind }) =>
      row.pool ? id === row.pool : kind === "gpu" || kind === "unified",
    );
    // Apple Silicon reports its unified memory as a pool with no GPU entry.
    const totalBytes =
      pool?.total_bytes ||
      localModels.host?.gpus.find(
        ({ index }) => !row.pool || row.pool === `gpu:${index}`,
      )?.total_bytes ||
      (row.pool === "unified" || pool?.kind === "unified"
        ? (localModels.host?.ram_total_bytes ?? 0)
        : 0);
    return totalBytes > 0 && totalBytes <= CONSTRAINED_LOCAL_VRAM_MAX_BYTES;
  });
  return {
    foregroundHoldMs: constrained
      ? resolveConstrainedLocalForegroundQuietMs()
      : 0,
    hasLoadedModel: rows.length > 0,
    modelIdentity: JSON.stringify([
      modelId,
      ...rows.map((row) => [
        row.id,
        normalizeLocalPiModel(row.pi_model),
        row.pool,
        row.endpoint?.base_url,
      ]),
    ]),
  };
}

interface Waiter {
  readonly affinity?: string;
  readonly enqueuedAt: number;
  readonly model?: string;
  readonly kind: string;
  readonly batchKey?: string;
  readonly priority: () => number;
  readonly seq: number;
  readonly signal?: AbortSignal;
  readonly chain?: AbortSignal;
  readonly resumeLeaseId?: symbol;
  readonly onQueuePosition?: (queueAhead: number) => void;
  lastQueueAhead: number;
  readonly admit: (leaseId: symbol) => void;
  readonly reject: (error: unknown) => void;
  readonly onAbort: () => void;
}

interface ProbeWave {
  readonly target: number;
  /** True once the wave reached `target` concurrent units; further
   * admissions stay at steady-state admissionLimit until the wave finishes. */
  filled: boolean;
  /** Active leases belonging to this probe wave. */
  readonly leases: Set<symbol>;
}

interface BatchCohort {
  readonly mode: "baseline" | "trial";
  readonly batchKey: string;
  readonly concurrency: number;
  readonly targetSize: number;
  readonly readyAt: number;
  admitted: number;
  sampled: number;
  completed: number;
  totalInputTokens: number;
  totalOutputTokens: number;
  lastEndedAt: number;
  readonly leases: Set<symbol>;
}

interface EndpointCooldownGate {
  cooldownUntil: number;
  backoffMs: number;
  halfOpenPending: boolean;
  halfOpenLeaseId?: symbol;
}

interface EndpointState {
  readonly key: string;
  readonly endpoint: ModelEndpoint;
  readonly places: ModelPlaces;
  readonly active: number;
  model?: string;
  locality: EndpointLocality;
  /** Constrained local endpoint-wide quiet hold set by a cold Room-presence activation. */
  presenceHoldUntil: number;
  wake?: { readonly at: number; readonly timer: ReturnType<typeof setTimeout> };
  /** Operations temporarily suspended while waiting on background tools. */
  suspended: number;
  /** Active units that are not yieldable background calls. */
  activeNonBackground: number;
  /** Active yieldable background leases carrying a batchKey, with admit time. */
  readonly activeBatchLeases: Map<
    symbol,
    { readonly batchKey: string; readonly startedAt: number }
  >;
  probeWave?: ProbeWave;
  batchCohort?: BatchCohort;
  /** A timed request lies within its unit's place, so the history never
   * needs to outlive an idle endpoint. */
  readonly occupancy: Occupancy;
  readonly waiting: Waiter[];
}

/** Admits the highest ranked eligible waiter on each endpoint. Only active
 * leases contribute to occupancy measurements and preemption decisions. */
export class ModelQueue {
  readonly #endpoints = new Map<string, EndpointState>();
  /** Outlives idle endpoints, so what was learned is kept. */
  readonly #limits = new Map<string, AdaptiveLimit>();
  /** Endpoint descriptor for each cached limit key so runtime-wide refreshes re-evaluate every lane. */
  readonly #limitEndpoints = new Map<string, ModelEndpoint>();
  /** Shared BYOK overload cooldown gate per endpoint. */
  readonly #gates = new Map<string, EndpointCooldownGate>();
  #seq = 0;

  constructor(
    private readonly concurrency: (endpoint: ModelEndpoint) => ConcurrencyRange,
    private readonly now: () => number = Date.now,
    private readonly onInteractiveWait?: (
      endpoint: ModelEndpoint,
      priority: number,
      count: number,
    ) => void,
    /** The Runs holding places on endpoint and why each cannot yield. */
    private readonly describeHolders?: (
      endpoint: ModelEndpoint,
    ) => readonly Record<string, unknown>[],
    /** Whether background calls on endpoint can be stopped for interactive work. */
    private readonly canYieldBackground: (
      endpoint: ModelEndpoint,
    ) => boolean = () => true,
    private readonly localityForEndpoint: (
      endpoint: ModelEndpoint,
    ) => EndpointLocality | number = () => 0,
  ) {}

  /** A model request on endpoint finished, whoever holds its place. Pass
   * `deferDrain: true` when the finishing call is about to release its lease
   * immediately afterward so a newly eligible probe wave starts after that
   * lease releases its active place. */
  observe(
    endpoint: ModelEndpoint,
    signal: ModelSignal,
    options?: { readonly deferDrain?: boolean },
  ): void {
    const key = endpointKey(endpoint);
    const limit = this.#limit(key, endpoint);
    const state = this.#endpoints.get(key);
    const active = state?.active ?? 0;
    const saturated = (state?.waiting.length ?? 0) > 0;
    const now = this.now();
    const ended = now - (signal.type === "latency" ? signal.endedMsAgo : 0);
    const started = ended - (signal.type === "latency" ? signal.latencyMs : 0);
    const concurrency = state?.occupancy.over(
      started,
      ended,
      limit.probing,
    ) ?? {
      mean: 0,
      peak: 0,
    };
    const { change, probeFailure, latency } = limit.observe(signal, {
      concurrency,
      saturated,
      now,
    });
    if (state && limit.probing === undefined) state.probeWave = undefined;
    let gateCleared = false;
    if (isByokManagedRange(limit.range)) {
      if (signal.type === "overload") {
        if (state?.batchCohort) state.batchCohort = undefined;
        this.#recordGateOverload(key, state, endpoint, signal, now);
      } else {
        const gate = this.#gates.get(key);
        if (gate && now >= gate.cooldownUntil) {
          gateCleared = this.#clearGate(key, endpoint);
        }
      }
    }
    if (state?.batchCohort && limit.range.strategy === "batch_tps") {
      if (signal.type === "latency") {
        if (
          signal.source === "call" &&
          signal.batchKey === state.batchCohort.batchKey
        ) {
          const outputTokens = signal.outputTokens ?? 0;
          if (outputTokens < BATCH_MIN_OUTPUT_TOKENS) {
            this.#abortBatchCohort(state, limit);
          } else {
            state.batchCohort.sampled += 1;
            state.batchCohort.totalInputTokens += signal.inputTokens ?? 0;
            state.batchCohort.totalOutputTokens += outputTokens;
            state.batchCohort.lastEndedAt = Math.max(
              state.batchCohort.lastEndedAt,
              ended,
            );
          }
        } else if (signal.source !== "call") {
          this.#abortBatchCohort(state, limit);
        }
      }
    }
    if (latency)
      logAgentEvent("debug", "model_queue.latency_sampled", {
        computer_id: endpoint.computerId,
        runtime_type: endpoint.runtimeType,
        source: latency.source,
        ms_per_thousand: Math.round(latency.perThousand),
        ...(latency.baseline === undefined
          ? {}
          : { baseline_ms_per_thousand: Math.round(latency.baseline) }),
        ...(latency.window === undefined
          ? {}
          : { window_ms_per_thousand: Math.round(latency.window) }),
        concurrency: Math.round(concurrency.mean * 10) / 10,
        peak_concurrency: concurrency.peak,
        active,
        waiting: state?.waiting.length ?? 0,
        limit: limit.value,
        ...(limit.probing === undefined ? {} : { probing: limit.probing }),
        ...(limit.ceiling === undefined ? {} : { ceiling: limit.ceiling }),
      });
    if (probeFailure)
      logAgentEvent("info", "model_queue.probe_stopped", {
        computer_id: endpoint.computerId,
        runtime_type: endpoint.runtimeType,
        limit: limit.value,
        probing: probeFailure.probing,
        outcome: "failed",
        reason: probeFailure.reason,
        ...(limit.ceiling === undefined ? {} : { ceiling: limit.ceiling }),
        ...(probeFailure.ratio === undefined
          ? {}
          : { ratio: Math.round(probeFailure.ratio * 100) / 100 }),
      });
    if (change) {
      logAgentEvent("info", "model_queue.limit_changed", {
        computer_id: endpoint.computerId,
        runtime_type: endpoint.runtimeType,
        from: change.from,
        to: change.to,
        reason: change.reason,
        ...(limit.ceiling === undefined ? {} : { ceiling: limit.ceiling }),
        ...(change.ratio === undefined
          ? {}
          : { ratio: Math.round(change.ratio * 100) / 100 }),
      });
      if (state && !options?.deferDrain) this.#drain(state);
      return;
    }
    if (
      state &&
      !options?.deferDrain &&
      (gateCleared || (!limit.probing && limit.canStartProbe(now)))
    )
      this.#drain(state);
  }

  /** Waits for the work's turn; aborting stops waiting. */
  async acquire(
    endpoint: ModelEndpoint,
    work: ModelWork,
    signal: AbortSignal,
    onQueueWait?: (queueAhead: number) => void,
  ): Promise<ModelLease> {
    signal.throwIfAborted();
    const queuedAt = this.now();
    const seq = this.#seq++;
    const state = this.#state(endpoint);
    const { priority } = work;
    // A raise keeps the arrival order within the new priority.
    const unsubscribe =
      priority instanceof RunPriority
        ? priority.onRaise(() => this.#drain(state))
        : undefined;
    const value = () => priorityOf(work);
    let stall: ReturnType<typeof setTimeout> | undefined;
    const watchStall = () => {
      stall = setTimeout(() => {
        if (value() > INTERACTIVE_PRIORITY) return watchStall();
        logAgentEvent("warn", "model_queue.interactive_waiting", {
          kind: work.kind,
          key: work.key.slice(0, 200),
          priority: value(),
          computer_id: endpoint.computerId,
          runtime_type: endpoint.runtimeType,
          waited_ms: this.now() - queuedAt,
          active: state.active,
          waiting: state.waiting.length,
          limit: this.#limits.get(state.key)?.value,
          holders: this.describeHolders?.(endpoint) ?? [],
        });
      }, INTERACTIVE_STALL_MS);
      stall.unref?.();
    };
    if (priority instanceof RunPriority || priority <= INTERACTIVE_PRIORITY)
      watchStall();
    let leaseId: symbol;
    try {
      leaseId = await new Promise<symbol>((resolve, reject) => {
        const onAbort = () => {
          if (this.#removeWaiter(state, waiter)) {
            this.#notifyQueuePositions(state);
          }
          this.#drainAfterAbort(state);
          reject(signal.reason);
        };
        const waiter: Waiter = {
          kind: work.kind,
          affinity: work.affinity,
          ...this.#waiterLocality(endpoint, queuedAt),
          ...(work.batchKey ? { batchKey: work.batchKey } : {}),
          priority: value,
          seq,
          signal,
          ...(work.chain ? { chain: work.chain } : {}),
          ...(onQueueWait ? { onQueuePosition: onQueueWait } : {}),
          lastQueueAhead: -1,
          admit: (id) => {
            if (waiter.lastQueueAhead > 0) {
              waiter.lastQueueAhead = 0;
              waiter.onQueuePosition?.(0);
            }
            resolve(id);
          },
          reject,
          onAbort,
        };
        state.waiting.push(waiter);
        signal.addEventListener("abort", onAbort, { once: true });
        this.#drain(state);
      });
    } finally {
      clearTimeout(stall);
      unsubscribe?.();
    }
    return this.#lease(state, endpoint, work, queuedAt, seq, leaseId);
  }

  /** Holds a constrained local endpoint quiet for background model calls and
   * yields active background calls during cold Room presence or newly-loaded
   * Layer-1 prefix warm-up. */
  reserveForegroundPresence(endpoint: ModelEndpoint, holdMs: number): void {
    if (!Number.isFinite(holdMs) || holdMs <= 0) return;
    const locality = this.#locality(endpoint);
    if (locality.foregroundHoldMs <= 0) return;
    const state = this.#state(endpoint);
    const targetModel = normalizeLocalPiModel(endpoint.model);
    if (state.model === targetModel) {
      this.#applyLocality(state, locality);
    } else if (state.active === 0) {
      state.places.invalidate();
      state.presenceHoldUntil = 0;
      state.model = targetModel;
      state.locality = locality;
    }
    const effectiveHoldMs = Math.min(holdMs, state.locality.foregroundHoldMs);
    if (effectiveHoldMs <= 0) return;
    const now = this.now();
    state.presenceHoldUntil = Math.max(
      state.presenceHoldUntil,
      now + effectiveHoldMs,
    );
    this.#drain(state);
  }

  /** Waiting work first in line and blocked asks lower work holding places to
   * yield: interactive work clears a place, and non-background work trims
   * background calls left above its steady-state cap after a probe aborts. */
  recheckInteractiveWait(endpoint: ModelEndpoint): void {
    const state = this.#endpoints.get(endpointKey(endpoint));
    if (
      state &&
      (state.waiting.length > 0 ||
        (state.locality.foregroundHoldMs > 0 &&
          state.presenceHoldUntil > this.now()))
    ) {
      this.#drain(state);
    }
  }

  /** Re-evaluates the endpoint limit after models or local-model probe state change and wakes waiters. */
  refreshEndpoint(endpoint: ModelEndpoint): void {
    const keys = new Map<string, ModelEndpoint>();
    if (endpoint.model !== undefined) {
      keys.set(endpointKey(endpoint), endpoint);
    } else {
      const base = endpointKey(endpoint);
      const prefix = `${base}\n`;
      const matches = (key: string): boolean =>
        key === base || key.startsWith(prefix);
      for (const [key, state] of this.#endpoints) {
        if (matches(key)) keys.set(key, state.endpoint);
      }
      for (const [key, cachedEndpoint] of this.#limitEndpoints) {
        if (matches(key) && !keys.has(key)) keys.set(key, cachedEndpoint);
      }
      if (keys.size === 0) keys.set(base, endpoint);
    }
    for (const [key, target] of keys) {
      const state = this.#endpoints.get(key);
      if (state) {
        const locality = this.#locality({ ...target, model: state.model });
        this.#applyLocality(state, locality);
        this.#drain(state);
        continue;
      }
      if (this.#limits.has(key)) {
        this.#limit(key, target);
      }
    }
  }

  /** The Computer is gone; work waiting for it fails with error. */
  rejectWaiters(computerId: string, error: unknown): void {
    for (const state of [...this.#endpoints.values()]) {
      if (state.endpoint.computerId !== computerId) continue;
      for (const waiter of state.waiting.splice(0)) {
        waiter.signal?.removeEventListener("abort", waiter.onAbort);
        waiter.reject(error);
      }
      state.presenceHoldUntil = 0;
      state.places.invalidate();
      this.#wakeAt(state, Infinity);
      this.#clearGate(state.key);
      this.#prune(state);
    }
    for (const key of [...this.#gates.keys()]) {
      if (key.startsWith(`${computerId}\n`)) {
        this.#clearGate(key);
      }
    }
  }

  /** Whether tool-execution lease suspension is safe on this endpoint: it
   * needs non-constrained hardware and an effective concurrency of at least 2,
   * so a single-slot or constrained local endpoint never overlaps a returning
   * tool call with another model call mid-prefill. */
  allowsToolExecutionSuspend(endpoint: ModelEndpoint): boolean {
    if (this.#locality(endpoint).foregroundHoldMs > 0) return false;
    return this.#limit(endpointKey(endpoint), endpoint).value >= 2;
  }

  #locality(endpoint: ModelEndpoint): EndpointLocality {
    const locality = this.localityForEndpoint(endpoint);
    return typeof locality === "number"
      ? { foregroundHoldMs: locality }
      : locality;
  }

  #applyLocality(state: EndpointState, locality: EndpointLocality): void {
    const becameLoaded =
      state.locality.hasLoadedModel === false &&
      locality.hasLoadedModel === true;
    const localityChanged =
      !becameLoaded &&
      (locality.modelIdentity !== state.locality.modelIdentity ||
        locality.foregroundHoldMs !== state.locality.foregroundHoldMs);
    if (localityChanged) state.places.invalidate();
    if (locality.foregroundHoldMs <= 0 || localityChanged) {
      state.presenceHoldUntil = 0;
    }
    state.locality = locality;
  }

  #waiterLocality(endpoint: ModelEndpoint, enqueuedAt: number) {
    return {
      model: normalizeLocalPiModel(endpoint.model),
      enqueuedAt,
    };
  }

  #waiterLocalityDeadlineAt(state: EndpointState, waiter: Waiter): number {
    const holdMs =
      waiter.model === state.model
        ? state.locality.foregroundHoldMs
        : this.#locality({ ...state.endpoint, model: waiter.model })
            .foregroundHoldMs;
    return waiter.enqueuedAt + Math.max(CHAIN_NEXT_STEP_MS, holdMs);
  }

  #state(endpoint: ModelEndpoint): EndpointState {
    const key = endpointKey(endpoint);
    let state = this.#endpoints.get(key);
    if (!state) {
      state = {
        key,
        endpoint,
        places: new ModelPlaces(),
        get active() {
          return this.places.activeLeases.size;
        },
        model: normalizeLocalPiModel(endpoint.model),
        locality: this.#locality(endpoint),
        presenceHoldUntil: 0,
        suspended: 0,
        activeNonBackground: 0,
        activeBatchLeases: new Map(),
        occupancy: new Occupancy(this.now()),
        waiting: [],
      };
      this.#endpoints.set(key, state);
    }
    return state;
  }

  /** The endpoint's limit; it starts over when its models change link. */
  #limit(key: string, endpoint: ModelEndpoint): AdaptiveLimit {
    this.#limitEndpoints.set(key, endpoint);
    const range = this.concurrency(endpoint);
    let limit = this.#limits.get(key);
    if (
      !limit ||
      limit.range.initial !== range.initial ||
      limit.range.max !== range.max ||
      Boolean(limit.range.fixed) !== Boolean(range.fixed) ||
      Boolean(limit.range.pinned) !== Boolean(range.pinned) ||
      (limit.range.strategy ?? "latency") !== (range.strategy ?? "latency")
    ) {
      limit = new AdaptiveLimit(range);
      this.#limits.set(key, limit);
      this.#clearGate(key);
    }
    return limit;
  }

  /** Admission already counted the unit as active. */
  #lease(
    state: EndpointState,
    endpoint: ModelEndpoint,
    work: ModelWork,
    queuedAt: number,
    seq: number,
    leaseId: symbol,
  ): ModelLease {
    const startedAt = this.now();
    const nonBackground = !isBackgroundModelCall(work.kind);
    let result: ModelLeaseResult | undefined;
    let warmUntil: number | undefined;
    let borrowers = 0;
    let suspended = false;
    let suspendPending = false;
    let pendingResume:
      | { promise: Promise<void>; cancel: () => void }
      | undefined;
    const applySuspend = () => {
      if (result || suspended) return;
      suspendPending = false;
      suspended = true;
      state.places.finish(leaseId);
      state.activeBatchLeases.delete(leaseId);
      state.suspended += 1;
      if (nonBackground) state.activeNonBackground -= 1;
      const gate = this.#gates.get(state.key);
      if (gate?.halfOpenLeaseId === leaseId) {
        gate.halfOpenLeaseId = undefined;
      }
      if (state.batchCohort?.leases.has(leaseId)) {
        const limit = this.#limits.get(state.key);
        if (limit) this.#abortBatchCohort(state, limit);
        else state.batchCohort = undefined;
      }
      this.#releaseProbeWaveLease(state, leaseId);
      state.occupancy.record(this.now(), state.active);
      this.#drain(state);
    };
    const finish = () => {
      if (!result || borrowers > 0) return;
      if (suspended) {
        state.suspended -= 1;
        this.#releaseHalfOpenLease(state, leaseId, result.outcome);
      } else {
        const now = this.now();
        state.places.finish(leaseId, warmUntil, () =>
          this.#drainAfterAbort(state),
        );
        state.activeBatchLeases.delete(leaseId);
        if (nonBackground) state.activeNonBackground -= 1;
        this.#releaseHalfOpenLease(state, leaseId, result.outcome);
        this.#releaseBatchCohortLease(state, leaseId, result.outcome);
        this.#releaseProbeWaveLease(state, leaseId);
        state.occupancy.record(now, state.active);
      }
      logAgentEvent("info", "model_queue.finished", {
        kind: work.kind,
        key: work.key.slice(0, 200),
        computer_id: state.endpoint.computerId,
        runtime_type: state.endpoint.runtimeType,
        outcome: result.outcome,
        queued_ms: startedAt - queuedAt,
        run_ms: this.now() - startedAt,
        limit: this.#limits.get(state.key)?.value,
        ...(result.usage === undefined ? {} : { usage: result.usage }),
      });
      this.#drain(state);
    };
    return {
      get suspended() {
        return suspended || suspendPending;
      },
      borrow() {
        if (result) throw new Error("The model lease was released");
        borrowers++;
        let held = true;
        return {
          release() {
            if (!held) return;
            held = false;
            borrowers--;
            if (borrowers === 0 && suspendPending) {
              if (result) suspendPending = false;
              else applySuspend();
            }
            finish();
          },
        };
      },
      suspend: () => {
        if (result) return;
        if (suspended) {
          if (pendingResume) {
            pendingResume.cancel();
            this.#drain(state);
          }
          return;
        }
        // A borrowed call still runs on this place; freeing it now would let
        // another call start on the same model while that call is in flight.
        if (borrowers > 0) {
          suspendPending = true;
          return;
        }
        applySuspend();
      },
      resume: (signal) => {
        if (result) return Promise.resolve();
        if (suspendPending) {
          suspendPending = false;
          return Promise.resolve();
        }
        if (!suspended) return Promise.resolve();
        if (pendingResume) return pendingResume.promise;
        const waitSignal =
          work.chain && signal
            ? AbortSignal.any([work.chain, signal])
            : (signal ?? work.chain);
        if (waitSignal?.aborted) return Promise.reject(waitSignal.reason);

        let waiter!: Waiter & { cancel: () => void };
        const promise = new Promise<void>((resolve, reject) => {
          const unsubscribe =
            work.priority instanceof RunPriority
              ? work.priority.onRaise(() => this.#drain(state))
              : undefined;
          const clear = () => {
            unsubscribe?.();
            pendingResume = undefined;
          };
          waiter = {
            kind: work.kind,
            affinity: work.affinity,
            batchKey: work.batchKey,
            ...this.#waiterLocality(endpoint, this.now()),
            priority: () => priorityOf(work),
            seq,
            signal: waitSignal,
            chain: work.chain,
            resumeLeaseId: leaseId,
            lastQueueAhead: -1,
            admit: () => {
              suspended = false;
              state.suspended -= 1;
              clear();
              resolve();
            },
            reject: (error) => {
              clear();
              reject(error);
            },
            onAbort: () => {
              this.#removeWaiter(state, waiter);
              waiter.reject(waitSignal?.reason);
              this.#drainAfterAbort(state);
            },
            cancel: () => {
              this.#removeWaiter(state, waiter);
              clear();
              resolve();
            },
          };
          state.waiting.push(waiter);
          waitSignal?.addEventListener("abort", waiter.onAbort, { once: true });
        });
        pendingResume = { promise, cancel: waiter.cancel };
        try {
          this.#drain(state);
        } catch (error) {
          if (pendingResume?.promise === promise) {
            this.#removeWaiter(state, waiter);
            waiter.reject(error);
          }
        }
        return promise;
      },
      release: (outcome) => {
        if (result) return;
        result = outcome;
        // An outstanding borrowed call still controls the model's prefix.
        if (!suspended && borrowers === 0) {
          const holdMs = this.#warmHoldMs(
            state,
            endpoint,
            work,
            outcome.outcome,
          );
          if (holdMs > 0) warmUntil = this.now() + holdMs;
        }
        if (pendingResume) {
          pendingResume.cancel();
          if (borrowers > 0) this.#drain(state);
        }
        finish();
      },
    };
  }

  #warmHoldMs(
    state: EndpointState,
    endpoint: ModelEndpoint,
    work: ModelWork,
    outcome: string,
  ): number {
    if (
      this.#gates.has(state.key) ||
      (outcome !== "completed" && outcome !== "operation.completed")
    )
      return 0;
    if (isBackgroundModelCall(work.kind)) {
      if (
        state.batchCohort !== undefined ||
        this.#limits.get(state.key)?.probing !== undefined
      )
        return 0;
      return work.chain ? CHAIN_NEXT_STEP_MS : 0;
    }
    if (
      priorityOf(work) > INTERACTIVE_PRIORITY ||
      (isModelCallKind(work.kind) && !work.affinity)
    )
      return 0;
    return normalizeLocalPiModel(endpoint.model) === state.model
      ? state.locality.foregroundHoldMs
      : this.#locality(endpoint).foregroundHoldMs;
  }

  /** All admission paths walk the same sorted queue. A protected place or a
   * soft cap can block one waiter without blocking the waiter behind it. */
  #next(
    state: EndpointState,
    limit: AdaptiveLimit,
    now: number,
    probeCap?: number,
  ) {
    const constrained = state.locality.foregroundHoldMs > 0;
    const activeBackground = state.active - state.activeNonBackground;
    const canPreemptBackground =
      constrained &&
      activeBackground > 0 &&
      Boolean(this.onInteractiveWait) &&
      this.canYieldBackground(state.endpoint);
    const hasWaitingNonBackground =
      constrained &&
      state.waiting.some(
        (waiter) =>
          !isWaiterAborted(waiter) && !isBackgroundModelCall(waiter.kind),
      );
    const foregroundWarmUntil = constrained
      ? state.places.foregroundWarmUntil
      : 0;
    const presenceHoldUntil =
      constrained && state.presenceHoldUntil > now
        ? state.presenceHoldUntil
        : 0;
    let earliestTakeoverDeadline = Infinity;
    for (const waiter of state.waiting) {
      if (isWaiterAborted(waiter)) continue;
      const cap = probeCap ?? waiterCap(limit, waiter);
      if (state.active >= cap) continue;
      if (
        (constrained &&
          isBackgroundModelCall(waiter.kind) &&
          (state.activeNonBackground > 0 || presenceHoldUntil > now)) ||
        (canPreemptBackground && !isBackgroundModelCall(waiter.kind))
      ) {
        continue;
      }
      earliestTakeoverDeadline = Math.min(
        earliestTakeoverDeadline,
        this.#waiterLocalityDeadlineAt(state, waiter),
      );
    }
    for (const waiter of state.waiting) {
      if (isWaiterAborted(waiter)) continue;
      const cap = probeCap ?? waiterCap(limit, waiter);
      if (state.active >= cap) continue;
      if (constrained && isBackgroundModelCall(waiter.kind)) {
        if (
          state.activeNonBackground > 0 ||
          hasWaitingNonBackground ||
          presenceHoldUntil > now
        ) {
          continue;
        }
        if (foregroundWarmUntil > now && now < earliestTakeoverDeadline) {
          continue;
        }
      }
      if (canPreemptBackground && !isBackgroundModelCall(waiter.kind)) {
        continue;
      }
      const place = state.places.select(
        waiter,
        Math.max(limit.value, cap),
        earliestTakeoverDeadline,
        now,
      );
      if (place !== undefined) return { waiter, place };
    }
    return undefined;
  }

  #wakeAt(state: EndpointState, at: number): void {
    if (state.wake?.at === at) return;
    clearTimeout(state.wake?.timer);
    state.wake = undefined;
    if (!Number.isFinite(at)) return;
    const timer = setTimeout(
      () => {
        state.wake = undefined;
        if (this.#endpoints.get(state.key) === state) this.#drain(state);
      },
      Math.max(0, at - this.now()),
    );
    timer.unref?.();
    state.wake = { at, timer };
  }

  #abortProbe(state: EndpointState, limit: AdaptiveLimit): void {
    state.probeWave = undefined;
    const aborted = limit.abortProbe();
    if (aborted !== undefined)
      logAgentEvent("info", "model_queue.probe_stopped", {
        computer_id: state.endpoint.computerId,
        runtime_type: state.endpoint.runtimeType,
        limit: limit.value,
        probing: aborted,
        outcome: "aborted",
      });
  }

  #abortBatchCohort(state: EndpointState, limit: AdaptiveLimit): void {
    state.batchCohort = undefined;
    if (limit.probing !== undefined) {
      this.#abortProbe(state, limit);
    }
  }

  #releaseBatchCohortLease(
    state: EndpointState,
    leaseId: symbol,
    outcome: string,
  ): void {
    const cohort = state.batchCohort;
    if (!cohort?.leases.has(leaseId)) return;
    cohort.leases.delete(leaseId);
    cohort.completed += 1;
    const limit = this.#limits.get(state.key);
    if (
      (outcome !== "completed" && outcome !== "output_limited") ||
      cohort.sampled < cohort.completed
    ) {
      if (limit) this.#abortBatchCohort(state, limit);
      else state.batchCohort = undefined;
      return;
    }
    if (cohort.completed === cohort.targetSize && cohort.leases.size === 0) {
      state.batchCohort = undefined;
      if (!limit) return;
      const now = this.now();
      const wallMs = Math.max(1, cohort.lastEndedAt - cohort.readyAt);
      const decision = limit.observeBatch({
        batchKey: cohort.batchKey,
        concurrency: cohort.concurrency,
        sampleCount: cohort.completed,
        totalInputTokens: cohort.totalInputTokens,
        totalOutputTokens: cohort.totalOutputTokens,
        wallMs,
        now,
      });
      logAgentEvent("debug", "model_queue.batch_observed", {
        computer_id: state.endpoint.computerId,
        runtime_type: state.endpoint.runtimeType,
        mode: cohort.mode,
        batch_key: cohort.batchKey,
        concurrency: cohort.concurrency,
        sample_count: cohort.completed,
        wall_ms: wallMs,
        outcome: decision.outcome,
        ...(decision.batchTps === undefined
          ? {}
          : { batch_tps: Math.round(decision.batchTps * 10) / 10 }),
        ...(decision.baselineTps === undefined
          ? {}
          : { baseline_tps: Math.round(decision.baselineTps * 10) / 10 }),
        ...(decision.ratio === undefined
          ? {}
          : { ratio: Math.round(decision.ratio * 100) / 100 }),
        limit: limit.value,
      });
      if (decision.probeFailure) {
        logAgentEvent("info", "model_queue.probe_stopped", {
          computer_id: state.endpoint.computerId,
          runtime_type: state.endpoint.runtimeType,
          limit: limit.value,
          probing: decision.probeFailure.probing,
          outcome: "failed",
          reason: decision.probeFailure.reason,
          ...(limit.ceiling === undefined ? {} : { ceiling: limit.ceiling }),
          ...(decision.probeFailure.ratio === undefined
            ? {}
            : { ratio: Math.round(decision.probeFailure.ratio * 100) / 100 }),
        });
      }
      if (decision.change) {
        logAgentEvent("info", "model_queue.limit_changed", {
          computer_id: state.endpoint.computerId,
          runtime_type: state.endpoint.runtimeType,
          from: decision.change.from,
          to: decision.change.to,
          reason: decision.change.reason,
          ...(limit.ceiling === undefined ? {} : { ceiling: limit.ceiling }),
          ...(decision.change.ratio === undefined
            ? {}
            : { ratio: Math.round(decision.change.ratio * 100) / 100 }),
        });
      }
    }
  }

  #recordGateOverload(
    key: string,
    state: EndpointState | undefined,
    endpoint: ModelEndpoint,
    signal: Extract<ModelSignal, { readonly type: "overload" }>,
    now: number,
  ): void {
    if (state) {
      state.presenceHoldUntil = 0;
      state.places.invalidate();
      this.#wakeAt(state, Infinity);
    }
    const reason = signal.reason ?? "transient";
    let gate = this.#gates.get(key);
    if (!gate) {
      gate = {
        cooldownUntil: 0,
        backoffMs: GATE_BACKOFF_INITIAL_MS,
        halfOpenPending: false,
      };
      this.#gates.set(key, gate);
    }
    let delayMs: number;
    if (now < gate.cooldownUntil) {
      delayMs = gate.backoffMs;
    } else {
      if (gate.halfOpenPending) {
        gate.backoffMs = Math.min(gate.backoffMs * 2, GATE_BACKOFF_MAX_MS);
      } else {
        gate.backoffMs = GATE_BACKOFF_INITIAL_MS;
      }
      delayMs = gate.backoffMs;
    }
    gate.cooldownUntil = Math.max(gate.cooldownUntil, now + delayMs);
    gate.halfOpenPending = true;
    gate.halfOpenLeaseId = undefined;
    logAgentEvent("info", "model_queue.cooldown_activated", {
      computer_id: endpoint.computerId,
      runtime_type: endpoint.runtimeType,
      reason,
      cooldown_ms: Math.max(0, gate.cooldownUntil - now),
    });
    if (state && state.waiting.some((waiter) => !isWaiterAborted(waiter))) {
      this.#wakeAt(state, gate.cooldownUntil);
    } else if (state) {
      this.#prune(state);
    }
  }

  #releaseHalfOpenLease(
    state: EndpointState,
    leaseId: symbol,
    outcome: string,
  ): void {
    const gate = this.#gates.get(state.key);
    if (!gate || gate.halfOpenLeaseId !== leaseId) return;
    gate.halfOpenLeaseId = undefined;
    if (HALF_OPEN_SUCCESS_OUTCOMES.has(outcome)) {
      this.#clearGate(state.key, state.endpoint);
    }
  }

  #clearGate(key: string, endpoint?: ModelEndpoint): boolean {
    const gate = this.#gates.get(key);
    if (!gate) return false;
    this.#gates.delete(key);
    if (endpoint) {
      logAgentEvent("info", "model_queue.cooldown_cleared", {
        computer_id: endpoint.computerId,
        runtime_type: endpoint.runtimeType,
      });
    }
    return true;
  }

  #releaseProbeWaveLease(state: EndpointState, leaseId: symbol): void {
    if (!state.probeWave) return;
    state.probeWave.leases.delete(leaseId);
    if (state.probeWave.filled && state.probeWave.leases.size === 0) {
      const limit = this.#limits.get(state.key);
      if (limit) this.#abortProbe(state, limit);
      else state.probeWave = undefined;
    }
  }

  #removeWaiter(state: EndpointState, waiter: Waiter): boolean {
    waiter.signal?.removeEventListener("abort", waiter.onAbort);
    const index = state.waiting.indexOf(waiter);
    if (index < 0) return false;
    state.waiting.splice(index, 1);
    return true;
  }

  #admitWaiter(
    state: EndpointState,
    { waiter: next, place }: { waiter: Waiter; place: ModelPlace },
    now: number,
    halfOpenGate?: EndpointCooldownGate,
  ): symbol {
    const leaseId = next.resumeLeaseId ?? Symbol();
    if (halfOpenGate) halfOpenGate.halfOpenLeaseId = leaseId;
    if (state.model !== next.model) {
      state.model = next.model;
      state.locality = this.#locality({ ...state.endpoint, model: next.model });
      if (state.locality.foregroundHoldMs <= 0) {
        state.presenceHoldUntil = 0;
      }
    }
    state.places.occupy(place, leaseId, next);
    if (isBackgroundModelCall(next.kind) && next.batchKey) {
      state.activeBatchLeases.set(leaseId, {
        batchKey: next.batchKey,
        startedAt: now,
      });
    } else if (!isBackgroundModelCall(next.kind)) {
      state.activeNonBackground += 1;
    }
    state.occupancy.record(now, state.active);
    this.#removeWaiter(state, next);
    next.admit(leaseId);
    return leaseId;
  }

  #prepareProbe(state: EndpointState, limit: AdaptiveLimit, now: number): void {
    const eligibleWaiting = state.waiting.filter(
      (waiter) => !isWaiterAborted(waiter),
    );
    // A resumed lease uses confirmed capacity and stays out of probe samples.
    const backgroundOnly =
      state.activeNonBackground === 0 &&
      !(state.locality.foregroundHoldMs > 0 && state.presenceHoldUntil > now) &&
      !eligibleWaiting.some(
        (waiter) =>
          waiter.resumeLeaseId !== undefined ||
          !isBackgroundModelCall(waiter.kind),
      ) &&
      this.canYieldBackground(state.endpoint);
    if (limit.range.strategy === "batch_tps") {
      if (!backgroundOnly && state.batchCohort) {
        this.#abortBatchCohort(state, limit);
      }
      if (state.batchCohort?.mode === "trial" && limit.probing === undefined) {
        state.batchCohort = undefined;
      }
      if (
        backgroundOnly &&
        state.places.nextExpiry === Infinity &&
        !state.batchCohort &&
        limit.value < limit.range.max &&
        state.active + eligibleWaiting.length >= limit.value + 1
      ) {
        const targetSize = limit.value + 1;
        const firstKey = eligibleWaiting[0]?.batchKey;
        const neededWaiters = targetSize - state.active;
        let earliestActive = now;
        const activeMatch =
          state.activeBatchLeases.size === state.active &&
          [...state.activeBatchLeases.values()].every((entry) => {
            if (entry.startedAt < earliestActive) {
              earliestActive = entry.startedAt;
            }
            return (
              entry.batchKey === firstKey &&
              now - entry.startedAt <= COHORT_JOIN_WINDOW_MS
            );
          });
        if (
          firstKey &&
          neededWaiters > 0 &&
          activeMatch &&
          eligibleWaiting
            .slice(0, neededWaiters)
            .every(
              (waiter) =>
                isBackgroundModelCall(waiter.kind) &&
                waiter.batchKey === firstKey,
            )
        ) {
          const readyAt = state.active > 0 ? earliestActive : now;
          if (!limit.hasBatchBaseline(firstKey)) {
            state.batchCohort = {
              mode: "baseline",
              batchKey: firstKey,
              concurrency: limit.value,
              targetSize,
              readyAt,
              admitted: state.active,
              sampled: 0,
              completed: 0,
              totalInputTokens: 0,
              totalOutputTokens: 0,
              lastEndedAt: readyAt,
              leases: new Set(state.places.activeLeases.keys()),
            };
          } else if (limit.canStartBatchProbe(now, firstKey)) {
            const probing = limit.startProbe();
            if (probing !== undefined) {
              state.batchCohort = {
                mode: "trial",
                batchKey: firstKey,
                concurrency: probing,
                targetSize: probing,
                readyAt,
                admitted: state.active,
                sampled: 0,
                completed: 0,
                totalInputTokens: 0,
                totalOutputTokens: 0,
                lastEndedAt: readyAt,
                leases: new Set(state.places.activeLeases.keys()),
              };
              logAgentEvent("info", "model_queue.probe_started", {
                computer_id: state.endpoint.computerId,
                runtime_type: state.endpoint.runtimeType,
                strategy: "batch_tps",
                batch_key: firstKey,
                limit: limit.value,
                probing,
              });
            }
          }
        }
      }
    } else {
      if (!backgroundOnly && limit.probing !== undefined) {
        this.#abortProbe(state, limit);
      }
      if (limit.probing === undefined) state.probeWave = undefined;
      if (
        backgroundOnly &&
        state.places.nextExpiry === Infinity &&
        limit.probing === undefined &&
        state.active + eligibleWaiting.length >= limit.value + 1 &&
        limit.canStartProbe(now)
      ) {
        const probing = limit.startProbe();
        if (probing !== undefined) {
          state.probeWave = {
            target: probing,
            filled: state.active >= probing,
            leases: new Set(state.places.activeLeases.keys()),
          };
          logAgentEvent("info", "model_queue.probe_started", {
            computer_id: state.endpoint.computerId,
            runtime_type: state.endpoint.runtimeType,
            limit: limit.value,
            probing,
          });
        }
      }
    }
  }

  #drainAfterAbort(state: EndpointState): void {
    // Sibling steps sharing an aborting parent must see their own abort before
    // newly freed capacity can admit them.
    queueMicrotask(() => {
      if (this.#endpoints.get(state.key) === state) this.#drain(state);
    });
  }

  #drain(state: EndpointState): void {
    state.waiting.sort((a, b) => a.priority() - b.priority() || a.seq - b.seq);
    const limit = this.#limit(state.key, state.endpoint);
    const now = this.now();
    if (
      state.locality.foregroundHoldMs <= 0 ||
      state.presenceHoldUntil <= now
    ) {
      state.presenceHoldUntil = 0;
    }
    state.places.reconcile(limit.value, now);
    const gate = isByokManagedRange(limit.range)
      ? this.#gates.get(state.key)
      : undefined;
    if (gate) {
      if (now < gate.cooldownUntil) {
        if (state.batchCohort) this.#abortBatchCohort(state, limit);
        const hasWaiters = state.waiting.some(
          (waiter) => !isWaiterAborted(waiter),
        );
        if (hasWaiters) {
          this.#wakeAt(
            state,
            state.presenceHoldUntil > now
              ? Math.min(gate.cooldownUntil, state.presenceHoldUntil)
              : gate.cooldownUntil,
          );
        } else if (state.presenceHoldUntil > now) {
          this.#wakeAt(state, state.presenceHoldUntil);
        } else {
          this.#wakeAt(state, Infinity);
        }
        this.#notifyQueuePositions(state);
        this.#prune(state);
        return;
      }
      if (gate.halfOpenPending) {
        this.#wakeAt(
          state,
          state.presenceHoldUntil > now ? state.presenceHoldUntil : Infinity,
        );
        if (state.batchCohort) this.#abortBatchCohort(state, limit);
        if (gate.halfOpenLeaseId !== undefined) {
          this.#notifyQueuePositions(state);
          this.#requestYield(state, limit);
          this.#prune(state);
          return;
        }
        const next = this.#next(state, limit, now);
        if (next) this.#admitWaiter(state, next, now, gate);
        this.#notifyQueuePositions(state);
        this.#requestYield(state, limit);
        this.#prune(state);
        return;
      }
    }
    this.#prepareProbe(state, limit, now);
    while (state.waiting.length > 0) {
      const cohort = state.batchCohort;
      if (cohort && cohort.admitted >= cohort.targetSize) break;
      const probeCap =
        cohort?.concurrency ??
        (state.probeWave && !state.probeWave.filled
          ? limit.probing
          : undefined);
      const next = this.#next(state, limit, now, probeCap);
      if (!next) break;
      if (cohort && next.waiter.batchKey !== cohort.batchKey) {
        this.#abortBatchCohort(state, limit);
        continue;
      }
      const hadWarm = state.places.nextExpiry !== Infinity;
      const leaseId = this.#admitWaiter(state, next, now);
      if (cohort) {
        cohort.admitted++;
        cohort.leases.add(leaseId);
      }
      if (state.probeWave && !state.probeWave.filled) {
        state.probeWave.leases.add(leaseId);
        if (state.active >= state.probeWave.target)
          state.probeWave.filled = true;
      }
      if (
        hadWarm &&
        state.places.nextExpiry === Infinity &&
        !state.batchCohort &&
        !state.probeWave &&
        state.waiting.length > 0
      ) {
        this.#prepareProbe(state, limit, now);
      }
    }
    this.#notifyQueuePositions(state);
    let wakeAt = state.places.nextExpiry;
    if (Number.isFinite(wakeAt)) {
      for (const waiter of state.waiting) {
        let deadline = this.#waiterLocalityDeadlineAt(state, waiter);
        if (
          state.presenceHoldUntil > now &&
          isBackgroundModelCall(waiter.kind)
        ) {
          deadline = Math.max(deadline, state.presenceHoldUntil);
        }
        if (
          !isWaiterAborted(waiter) &&
          state.active < waiterCap(limit, waiter) &&
          deadline > now
        ) {
          wakeAt = Math.min(wakeAt, deadline);
        }
      }
    }
    if (state.presenceHoldUntil > now) {
      wakeAt = Math.min(wakeAt, state.presenceHoldUntil);
    }
    this.#wakeAt(state, wakeAt);
    this.#requestYield(state, limit);
    this.#prune(state);
  }

  #requestYield(state: EndpointState, limit: AdaptiveLimit): void {
    if (!this.onInteractiveWait) return;
    const constrained = state.locality.foregroundHoldMs > 0;
    const activeBackground = state.active - state.activeNonBackground;
    const yieldAllBackground =
      constrained &&
      activeBackground > 0 &&
      this.canYieldBackground(state.endpoint);
    for (const waiter of state.waiting) {
      if (isWaiterAborted(waiter)) continue;
      const priority = waiter.priority();
      const excess = state.active - waiterCap(limit, waiter);
      if (priority <= INTERACTIVE_PRIORITY && excess >= 0) {
        this.onInteractiveWait(
          state.endpoint,
          priority,
          yieldAllBackground
            ? Math.max(excess + 1, activeBackground)
            : excess + 1,
        );
        return;
      }
      if (
        !isBackgroundModelCall(waiter.kind) &&
        state.activeNonBackground === 0 &&
        excess > 0
      ) {
        this.onInteractiveWait(
          state.endpoint,
          priority,
          yieldAllBackground ? Math.max(excess, activeBackground) : excess,
        );
        return;
      }
      if (yieldAllBackground && !isBackgroundModelCall(waiter.kind)) {
        this.onInteractiveWait(state.endpoint, priority, activeBackground);
        return;
      }
    }
    if (yieldAllBackground && state.presenceHoldUntil > this.now()) {
      this.onInteractiveWait(
        state.endpoint,
        PRESENCE_BACKGROUND_YIELD_PRIORITY,
        activeBackground,
      );
    }
  }

  #notifyQueuePositions(state: EndpointState): void {
    for (let index = 0; index < state.waiting.length; index += 1) {
      const waiter = state.waiting[index]!;
      const ahead = index + 1;
      if (waiter.onQueuePosition && ahead !== waiter.lastQueueAhead) {
        waiter.lastQueueAhead = ahead;
        waiter.onQueuePosition(ahead);
      }
    }
  }

  #prune(state: EndpointState): void {
    if (
      state.active === 0 &&
      state.suspended === 0 &&
      state.waiting.length === 0 &&
      state.places.nextExpiry === Infinity &&
      (state.locality.foregroundHoldMs <= 0 ||
        state.presenceHoldUntil <= this.now()) &&
      this.#endpoints.get(state.key) === state
    ) {
      const limit = this.#limits.get(state.key);
      if (limit) {
        if (state.batchCohort) this.#abortBatchCohort(state, limit);
        else this.#abortProbe(state, limit);
      } else {
        state.probeWave = undefined;
        state.batchCohort = undefined;
      }
      this.#wakeAt(state, Infinity);
      this.#endpoints.delete(state.key);
    }
  }
}

/** Whether a waiter is no longer asking for a place. A chain's step waits on
 * its own signal, which aborts a moment after the chain's signal does, so a
 * step of an ended chain counts as gone at once. */
function isWaiterAborted(waiter: Waiter): boolean {
  return Boolean(waiter.signal?.aborted || waiter.chain?.aborted);
}

function waiterCap(limit: AdaptiveLimit, waiter: Waiter): number {
  return admissionLimit(
    limit.value,
    waiter.priority(),
    waiter.kind,
    limit.range.pinned,
  );
}

function priorityOf(work: ModelWork): number {
  return work.priority instanceof RunPriority
    ? work.priority.value
    : work.priority;
}

function endpointModelLane(endpoint: ModelEndpoint): string | undefined {
  if (endpoint.runtimeType !== "pi" || !endpoint.model) return undefined;
  if (isByokModelId(endpoint.model)) return "byok";
  if (managedPiModelSource(endpoint.model) === "local") {
    return `local:${normalizeLocalPiModel(endpoint.model)}`;
  }
  return undefined;
}

function endpointKey(endpoint: ModelEndpoint): string {
  const lane = endpointModelLane(endpoint);
  return lane
    ? `${endpoint.computerId}\n${endpoint.runtimeType}\n${lane}`
    : `${endpoint.computerId}\n${endpoint.runtimeType}`;
}
