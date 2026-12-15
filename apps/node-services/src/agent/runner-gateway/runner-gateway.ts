import { INTERACTIVE_PRIORITY, type ModelLease } from "../../model-tasks.js";
import {
  RunnerComputerTools,
  type ComputerToolRequest,
} from "./runner-computer-tools.js";
import type {
  DebugHistoryInspectionRequest,
  DebugHistoryInspectionResult,
  LocalMcpRelayDescriptor,
  RunnerHello,
} from "@linger/wire-contracts/runner-gateway/types";
import { AgentRunnerLifecycle } from "./agent-runner-lifecycle.js";
import {
  type LocalAgentRunnerManagement,
  type LocalBrowserConnectionCommand,
  type LocalBrowserConnectionStatus,
  type LocalComputerPermissionCommand,
  type LocalComputerPermissionStatus,
  type LocalDownloadSourceCommand,
  type LocalModelSourceCommand,
  type LocalPlacementRequirement,
  type LocalReasoningEffort,
  type LocalRuntimeModelDefinition,
  type LocalRuntimeSetupCommand,
  type LocalRuntimeSetupStatus,
  type LocalRuntimeType,
  type LocalSkillScanCommand,
  type LocalSkillScanResult,
  normalizeLocalPiModel,
} from "./local-computer-management.js";
import { RunnerCliCredentials } from "./runner-cli-credentials.js";
import {
  RunnerConnections,
  type OutdatedComputerHello,
  type OutdatedComputerWelcome,
} from "./runner-connections.js";
import {
  createContextViewContent,
  type ContextViewContent,
} from "./context-view-content.js";
import {
  renderStaticPrefixBundle,
  shellDialectFromPlatform,
} from "../prompt/index.js";
import { RunnerDebugInspection } from "./runner-debug-inspection.js";
import type {
  AgentCliCredentialEnsure,
  DetachedLocalHistoryRequest,
  LocalAgentRunnerOptions,
  LocalContextViewIdentity,
  LocalMcpRelayRunIdentity,
  RunnerAgentCliCredentialController,
  RunnerContextDebugInspector,
  RunnerGatewayConnection,
  RunnerGatewayControllers,
  RunnerGatewayOptions,
  RunnerGatewayPeer,
} from "./runner-gateway-context.js";
import {
  createRunnerGatewayContext,
  validateRunnerGatewayContext,
} from "./runner-gateway-context.js";
import { type RunnerGatewayPrincipal } from "./runner-gateway-principal.js";
import { RunnerLocalCapabilities } from "./runner-local-capabilities.js";
import {
  RunnerLocalModels,
  type EnsureLocalModelLoadedOptions,
  type LocalModelActionAck,
  type LocalModelActionCommand,
} from "./runner-local-models.js";
import {
  RunnerLocalModelsKit,
  type LocalModelsKitActionAck,
  type LocalModelsKitActionCommand,
} from "./runner-local-models-kit.js";
import {
  RunnerLocalSpeech,
  type LocalAsrTranscribeCommand,
  type LocalAsrTranscribeResult,
  type LocalSpeechActionAck,
  type LocalSpeechActionCommand,
} from "./runner-local-speech.js";
import {
  RunnerLocalTts,
  type LocalTtsActionAck,
  type LocalTtsActionCommand,
  type LocalTtsStreamCommand,
  type LocalTtsStreamStart,
  type LocalTtsSynthesizeCommand,
  type LocalTtsSynthesizeResult,
} from "./runner-local-tts.js";
import { RunnerOperationPreparation } from "./runner-operation-preparation.js";
import type {
  RunnerCapacityPermit,
  RunnerCapacityTarget,
} from "./runner-operation.js";
import {
  type RunnerOperation,
  type RunnerOperationDispatcher,
  type RunnerOperationTarget,
  type RunnerProviderPrepareOptions,
  type RunnerProviderPrepareTarget,
  type RunnerSessionCompactOptions,
  type RunnerSessionCompactOutcome,
  type RunnerSessionCompactTarget,
} from "./runner-operation.js";
import { RunnerOperations } from "./runner-operations.js";
import {
  endpointConcurrency,
  endpointLocality,
  ModelQueue,
  resolveQueueEndpoint,
  type ModelEndpoint,
  type ModelWork,
} from "./model-queue.js";
import {
  RunnerModelInvocation,
  type RunnerModelInvokeOutcome,
  type RunnerModelInvokeRequest,
} from "./runner-model-invocation.js";
import { RunnerSessionCompaction } from "./runner-session-compaction.js";
export type {
  AgentRunnerIdentity,
  AgentRunnerPlacement,
} from "./agent-runner-desired-state.js";
export type {
  AgentCliCredentialEnsure,
  DetachedLocalHistoryRequest,
  InvalidOperationFrame,
  LocalContextRunIdentity,
  LocalContextViewIdentity,
  LocalMcpRelayRunIdentity,
  RunnerAgentCliCredentialController,
  RunnerContextDebugInspector,
  RunnerGatewayConnection,
  RunnerGatewayOptions,
  RunnerGatewayPeer,
  RunnerGatewayWriteGuard,
  RunnerModelInvokeUsageEvent,
  RunnerSessionCompactUsageEvent,
} from "./runner-gateway-context.js";
export type { RunnerGatewayPrincipal } from "./runner-gateway-principal.js";
export {
  MODEL_INVOKE_MAX_PROMPT_BYTES,
  RunnerModelInvokeUnavailableError,
} from "./runner-model-invocation.js";
export type {
  RunnerModelInvokeOutcome,
  RunnerModelInvokeRequest,
} from "./runner-model-invocation.js";
export {
  RunnerDaemonIdentityInUseError,
  RunnerGatewayError,
  RunnerGatewayProtocolError,
  RunnerOperationError,
  RunnerOperationInputError,
  RunnerUpgradeRequiredError,
} from "./runner-operation.js";
export type {
  RunnerOperation,
  RunnerOperationDispatcher,
  RunnerOperationInput,
  RunnerOperationScope,
  RunnerOperationTarget,
} from "./runner-operation.js";
export class RunnerGateway
  implements
    RunnerOperationDispatcher,
    LocalAgentRunnerManagement,
    RunnerAgentCliCredentialController,
    RunnerContextDebugInspector
{
  /** Serves Context View manifests and files to connected Computers. */
  readonly contextViewContent?: ContextViewContent;
  readonly #connections: RunnerConnections;
  readonly #lifecycle: AgentRunnerLifecycle;
  readonly #operations: RunnerOperations;
  readonly #debug: RunnerDebugInspection;
  readonly #capabilities: RunnerLocalCapabilities;
  readonly #cli: RunnerCliCredentials;
  readonly #preparation: RunnerOperationPreparation;
  readonly #compaction: RunnerSessionCompaction;
  readonly #modelInvocation: RunnerModelInvocation;
  readonly #queue: ModelQueue;
  readonly #computerTools: RunnerComputerTools;
  readonly #localModels: RunnerLocalModels;
  readonly #localModelsKit: RunnerLocalModelsKit;
  readonly #localSpeech: RunnerLocalSpeech;
  readonly #localTts: RunnerLocalTts;
  constructor(options: RunnerGatewayOptions) {
    const context = createRunnerGatewayContext(options);
    const owners: RunnerGatewayControllers = {
      connections: () => this.#connections,
      lifecycle: () => this.#lifecycle,
      operations: () => this.#operations,
      debug: () => this.#debug,
      capabilities: () => this.#capabilities,
      cli: () => this.#cli,
      preparation: () => this.#preparation,
      compaction: () => this.#compaction,
      modelInvocation: () => this.#modelInvocation,
      queue: () => this.#queue,
      computerTools: () => this.#computerTools,
      localModels: () => this.#localModels,
      localModelsKit: () => this.#localModelsKit,
      localSpeech: () => this.#localSpeech,
      localTts: () => this.#localTts,
      contextViewContent: () => this.contextViewContent,
    };
    this.#connections = new RunnerConnections(context, owners);
    this.#lifecycle = new AgentRunnerLifecycle(context, owners);
    this.#operations = new RunnerOperations(context, owners);
    this.#debug = new RunnerDebugInspection(context, owners);
    this.#capabilities = new RunnerLocalCapabilities(context, owners);
    this.#cli = new RunnerCliCredentials(context, owners);
    this.#preparation = new RunnerOperationPreparation(context, owners);
    this.#compaction = new RunnerSessionCompaction(context, owners);
    this.#modelInvocation = new RunnerModelInvocation(context, owners);
    this.#queue = new ModelQueue(
      (endpoint) => {
        const connection = this.#connections.getConnection(endpoint.computerId);
        return endpointConcurrency(
          this.runtimeModels(endpoint.computerId, endpoint.runtimeType),
          endpoint.runtimeType === "pi" &&
            connection?.connected &&
            this.#connections.supportsLocalModelsConcurrencyProbe(
              endpoint.computerId,
            )
            ? connection.localModelsSnapshot
            : undefined,
          endpoint.model,
        );
      },
      options.now ?? Date.now,
      // A background model call is below every Run, so it is swapped out first.
      (endpoint, priority, count) => {
        if (
          this.#modelInvocation.yieldCall(endpoint, priority, count) < count &&
          priority <= INTERACTIVE_PRIORITY
        )
          this.#operations.yieldFor(endpoint, priority);
      },
      (endpoint) => this.#operations.describeHolders(endpoint),
      (endpoint) => {
        const connection = this.#connections.getConnection(endpoint.computerId);
        return (
          connection !== undefined &&
          this.#connections.supportsModelInvokeCancel(
            endpoint.computerId,
            connection.connectionEpoch,
          )
        );
      },
      ({ computerId, runtimeType, model }) => {
        const connection = this.#connections.getConnection(computerId);
        return endpointLocality(
          this.runtimeModels(computerId, runtimeType),
          runtimeType === "pi" && connection?.connected
            ? connection.localModelsSnapshot
            : undefined,
          model,
        );
      },
    );
    this.#computerTools = new RunnerComputerTools(context, owners);
    this.#localModels = new RunnerLocalModels(context, owners);
    this.#localModelsKit = new RunnerLocalModelsKit(context, owners);
    this.#localSpeech = new RunnerLocalSpeech(context, owners);
    this.#localTts = new RunnerLocalTts(context, owners);
    validateRunnerGatewayContext(context);
    if (options.contextContent) {
      this.contextViewContent = createContextViewContent({
        ...options.contextContent,
        isCurrentConnection: (computerId, connectionEpoch) =>
          this.#connections.isCurrentConnection(computerId, connectionEpoch),
        staticPrefixes: (computerId, prefixOptions) =>
          renderStaticPrefixBundle({
            ...context.deploymentFeatures,
            shellDialect: shellDialectFromPlatform(
              this.#connections.localComputerPlatform(computerId),
              "pi",
              {
                windowsGitBash:
                  prefixOptions?.windowsGitBash ??
                  this.#connections.localComputerHasWindowsGitBash(computerId),
              },
            ),
            sharedPrefixSlot: prefixOptions?.sharedPrefixSlot ?? false,
          }),
      });
    }
  }
  subscribeLocalComputerReady(
    listener: (computerId: string) => void,
  ): () => void {
    return this.#connections.subscribeLocalComputerReady(listener);
  }

  async awaitLocalComputerReconnect(
    computerId: string,
    signal: AbortSignal,
  ): Promise<void> {
    return this.#connections.awaitLocalComputerReconnect(computerId, signal);
  }

  isLocalComputerExecutionReady(computerId: string): boolean {
    return this.#connections.isLocalComputerExecutionReady(computerId);
  }

  /** Admits Computers once this process has opened its epoch. */
  openConnections(): void {
    this.#connections.openConnections();
  }

  async acceptConnection(
    principal: RunnerGatewayPrincipal,
    value: RunnerHello,
    peer: RunnerGatewayPeer,
  ): Promise<RunnerGatewayConnection> {
    return this.#connections.acceptConnection(principal, value, peer);
  }

  async requireComputerReinstall(
    principal: RunnerGatewayPrincipal,
  ): Promise<void> {
    return this.#connections.requireComputerReinstall(principal);
  }

  async acceptOutdatedComputer(
    principal: RunnerGatewayPrincipal,
    hello: OutdatedComputerHello,
  ): Promise<OutdatedComputerWelcome> {
    return this.#connections.acceptOutdatedComputer(principal, hello);
  }

  readReadyLocalAgentRunnerRevision(options: LocalAgentRunnerOptions): number {
    return this.#lifecycle.readReadyLocalAgentRunnerRevision(options);
  }

  async ensureReadyLocalAgentRunner(
    options: LocalAgentRunnerOptions,
  ): Promise<number> {
    return this.#lifecycle.ensureReadyLocalAgentRunner(options);
  }

  noteAgentPlacement(agentId: string, computerId: string): Promise<void> {
    return this.#lifecycle.noteAgentPlacement(agentId, computerId);
  }

  async finalizeDeletedLocalAgentRunner(agentId: string): Promise<void> {
    return this.#lifecycle.finalizeDeletedLocalAgentRunner(agentId);
  }

  async acquireOperationCapacity(
    target: RunnerCapacityTarget,
    signal: AbortSignal,
    onQueueWait?: (queueAhead: number) => void,
  ): Promise<RunnerCapacityPermit> {
    return this.#operations.acquireOperationCapacity(
      target,
      signal,
      onQueueWait,
    );
  }

  async startOperation(
    target: RunnerOperationTarget,
  ): Promise<RunnerOperation> {
    return this.#operations.startOperation(target);
  }

  async authorizeLocalMcpRelay(options: {
    run: LocalMcpRelayRunIdentity;
    operationId: string;
    executionLeaseId: string;
    descriptor: LocalMcpRelayDescriptor;
    methodClass?:
      | "initialize"
      | "initialized"
      | "tools_list"
      | "tools_call"
      | "other";
    signal?: AbortSignal;
  }): Promise<void> {
    return this.#preparation.authorizeLocalMcpRelay(options);
  }

  async ensureAgentCliCredential(
    options: AgentCliCredentialEnsure,
  ): Promise<void> {
    return this.#cli.ensureAgentCliCredential(options);
  }

  async inspectDetachedLocalHistory(
    options: DetachedLocalHistoryRequest,
  ): Promise<DebugHistoryInspectionResult> {
    return this.#debug.inspectDetachedLocalHistory(options);
  }

  inspectLocalContext(options: {
    readonly context: LocalContextViewIdentity;
    readonly request: DebugHistoryInspectionRequest;
    readonly signal?: AbortSignal;
  }): Promise<DebugHistoryInspectionResult> {
    return this.#debug.inspectLocalContext(options);
  }

  canReadDetachedHistory(
    computerId: string,
    runtimeType: "codex" | "claude" | "pi" | "antigravity",
  ): boolean {
    return this.#debug.canReadDetachedHistory(computerId, runtimeType);
  }

  async connectLocalBrowser(
    command: LocalBrowserConnectionCommand,
  ): Promise<LocalBrowserConnectionStatus> {
    return this.#capabilities.connectLocalBrowser(command);
  }

  async computerPermissions(
    command: LocalComputerPermissionCommand,
  ): Promise<LocalComputerPermissionStatus> {
    return this.#capabilities.computerPermissions(command);
  }

  async scanLocalSkills(
    command: LocalSkillScanCommand,
  ): Promise<LocalSkillScanResult> {
    return this.#capabilities.scanLocalSkills(command);
  }

  async actOnLocalModels(
    command: LocalModelActionCommand,
  ): Promise<LocalModelActionAck> {
    return this.#localModels.act(command);
  }

  async actOnLocalModelsKit(
    command: LocalModelsKitActionCommand,
  ): Promise<LocalModelsKitActionAck> {
    return this.#localModelsKit.act(command);
  }

  async ensureLocalModelLoaded(
    options: EnsureLocalModelLoadedOptions,
  ): Promise<boolean> {
    return this.#localModels.ensureLoaded(options);
  }

  async actOnLocalSpeech(
    command: LocalSpeechActionCommand,
  ): Promise<LocalSpeechActionAck> {
    return this.#localSpeech.act(command);
  }

  async transcribeLocalAsr(
    command: LocalAsrTranscribeCommand,
  ): Promise<LocalAsrTranscribeResult> {
    return this.#localSpeech.transcribe(command);
  }

  async actOnLocalTts(
    command: LocalTtsActionCommand,
  ): Promise<LocalTtsActionAck> {
    return this.#localTts.act(command);
  }

  async synthesizeLocalTts(
    command: LocalTtsSynthesizeCommand,
  ): Promise<LocalTtsSynthesizeResult> {
    return this.#localTts.synthesize(command);
  }

  async streamLocalTts(
    command: LocalTtsStreamCommand,
  ): Promise<LocalTtsStreamStart> {
    return this.#localTts.stream(command);
  }

  async modelSource(command: LocalModelSourceCommand) {
    return this.#capabilities.modelSource(command);
  }

  async downloadSource(command: LocalDownloadSourceCommand) {
    return this.#capabilities.downloadSource(command);
  }

  async runtimeSetup(
    command: LocalRuntimeSetupCommand,
  ): Promise<LocalRuntimeSetupStatus> {
    return this.#capabilities.runtimeSetup(command);
  }

  async runLocalComputerMutation<T>(
    computerId: string,
    operation: () => Promise<T>,
  ): Promise<T> {
    return this.#connections.runLocalComputerMutation(computerId, operation);
  }

  async removeLocalComputer(command: {
    readonly tenantId: string;
    readonly ownerActorId: string;
    readonly computerId: string;
  }): Promise<void> {
    return this.#connections.removeLocalComputer(command);
  }

  requireLocalPlacement(
    requirement: LocalPlacementRequirement,
    modelId: string,
    reasoningEffort?: LocalReasoningEffort,
  ): LocalRuntimeModelDefinition {
    return this.#connections.requireLocalPlacement(
      requirement,
      modelId,
      reasoningEffort,
    );
  }

  localComputerPlatform(computerId: string): string | undefined {
    return this.#connections.localComputerPlatform(computerId);
  }

  localComputerHasWindowsGitBash(computerId: string): boolean {
    return this.#connections.localComputerHasWindowsGitBash(computerId);
  }

  /** The models a connected Computer reports for a Runtime; undefined while
   * it is offline. */
  runtimeModels(
    computerId: string,
    runtimeType: LocalRuntimeType,
  ): readonly LocalRuntimeModelDefinition[] | undefined {
    const connection = this.#connections.getConnection(computerId);
    if (!connection?.connected) return undefined;
    const models =
      this.#preparation.runtimeModelsForComputer(computerId)[runtimeType];
    if (runtimeType !== "pi") return models;
    if (!this.#connections.supportsLocalModelsConcurrencyProbe(computerId)) {
      return models;
    }
    const snapshot = connection.localModelsSnapshot;
    if (!snapshot?.available) return models;
    const loadedConcurrency = new Map<string, number>();
    for (const row of snapshot.models) {
      if (
        row.state === "loaded" &&
        row.pi_model &&
        typeof row.concurrency === "number" &&
        Number.isSafeInteger(row.concurrency) &&
        row.concurrency >= 1
      ) {
        loadedConcurrency.set(
          normalizeLocalPiModel(row.pi_model),
          row.concurrency,
        );
      }
    }
    if (loadedConcurrency.size === 0) return models;
    return models.map((model) => {
      if (model.concurrencyFixed) return model;
      const concurrency = loadedConcurrency.get(
        normalizeLocalPiModel(model.id),
      );
      return concurrency === undefined ? model : { ...model, concurrency };
    });
  }

  supportsDurableCodexSession(runnerId: string): boolean {
    return this.#connections.supportsDurableCodexSession(runnerId);
  }

  prepareProvider(
    target: RunnerProviderPrepareTarget,
    options: RunnerProviderPrepareOptions,
  ): { readonly prepareId: string } | undefined {
    return this.#preparation.prepareProvider(target, options);
  }

  compactParkedSession(
    target: RunnerSessionCompactTarget,
    options: RunnerSessionCompactOptions,
  ): Promise<RunnerSessionCompactOutcome> {
    return this.#compaction.compactParkedSession(target, options);
  }

  supportsSessionCompaction(
    computerId: string,
    runtimeType: "codex" | "claude" | "pi" | "antigravity",
  ): boolean {
    return this.#connections.supportsSessionCompaction(computerId, runtimeType);
  }

  /**
   * Runs one model call on the Computer's signed-in Runtime once the model
   * queue admits it. It takes no Operation slot. Throws
   * LocalComputerOfflineError when the Computer is offline or drops, and
   * RunnerModelInvokeUnavailableError when it cannot run this Runtime.
   */
  invokeModel(
    computerId: string,
    request: RunnerModelInvokeRequest,
  ): Promise<RunnerModelInvokeOutcome> {
    return this.#modelInvocation.invokeModel(computerId, request);
  }

  /** Reserves a place for one model call on this endpoint. */
  acquireModelCall(
    endpoint: ModelEndpoint,
    work: ModelWork,
    signal: AbortSignal,
  ): Promise<ModelLease> {
    const resolved = resolveQueueEndpoint(
      endpoint.computerId,
      endpoint.runtimeType,
      endpoint.model,
      this.#preparation.runtimeModelsForComputer(endpoint.computerId),
    );
    return this.#queue.acquire(resolved, work, signal);
  }

  callComputerTool(request: ComputerToolRequest) {
    return this.#computerTools.call(request);
  }

  supportsModelInvoke(
    computerId: string,
    runtimeType: "codex" | "claude" | "pi" | "antigravity",
  ): boolean {
    return this.#connections.supportsModelInvoke(computerId, runtimeType);
  }

  /** Reports effective concurrency and constrained-hardware status for an
   * Agent's model endpoint so background maintenance cadence scales cleanly. */
  modelExtractionProfile(
    computerId: string,
    runtimeType: LocalRuntimeType,
    model?: string,
  ):
    | {
        readonly concurrency: number;
        readonly constrainedHardware: boolean;
      }
    | undefined {
    const connection = this.#connections.getConnection(computerId);
    if (!connection?.connected) return undefined;
    const models = this.runtimeModels(computerId, runtimeType);
    const snapshot =
      runtimeType === "pi" &&
      this.#connections.supportsLocalModelsConcurrencyProbe(computerId)
        ? connection.localModelsSnapshot
        : undefined;
    const range = endpointConcurrency(models, snapshot, model);
    const constrainedHardware =
      runtimeType === "pi" &&
      Boolean(connection.localModelsSnapshot?.available) &&
      endpointLocality(models, connection.localModelsSnapshot, model)
        .foregroundHoldMs > 0;
    return {
      concurrency: range.initial,
      constrainedHardware,
    };
  }
}
