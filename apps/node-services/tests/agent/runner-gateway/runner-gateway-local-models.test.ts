import type {
  AgentToDaemonEnvelope,
  CapabilityLocalModelsExecute,
  LocalModelsSnapshot,
  RuntimeDiagnostic,
  RuntimeDiagnostics,
} from "@linger/wire-contracts/runner-gateway/types";
import { parseDaemonToAgentEnvelope } from "@linger/wire-contracts/runner-gateway/validator";
import { afterEach, describe, expect, it, vi } from "vitest";
import { modelCallPolicies, runPriorities } from "../../../src/model-tasks.js";

import {
  LocalComputerCapabilityError,
  LocalComputerNotFoundError,
  LocalComputerOfflineError,
  LocalModelUnavailableError,
} from "../../../src/agent/runner-gateway/local-computer-management.js";
import {
  CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
  CONSTRAINED_LOCAL_WARMUP_HOLD_MS,
} from "../../../src/agent/runner-gateway/model-queue.js";
import { RunnerModelInvokeYieldedError } from "../../../src/agent/runner-gateway/runner-model-invocation.js";
import { type RunnerGatewayConnection } from "../../../src/agent/runner-gateway/runner-gateway.js";
import { TeamHubRuntimeStateError } from "../../../src/agent/executor/teamhub-runtime-state-client.js";
import {
  DEFAULT_LOCAL_MODEL_LOAD_WAIT_MS,
  LocalModelsActionTimeoutError,
} from "../../../src/agent/runner-gateway/runner-local-models.js";
import {
  createTestLocalComputerRegistry,
  type TestLocalComputerRegistry,
} from "../test-support/local-computer-registry.js";
import { createTestRunnerGateway } from "../test-support/runner-gateway.js";
import { runtimeDiagnostics } from "./runtime-diagnostics-fixture.js";
import {
  acceptReadyConnection,
  authenticatedPrincipal,
  contextHello,
  contextRunTarget,
  defaultAgentPlacement,
  event,
  localContextViewIdentity,
  RecordingPeer,
  sequenceIds,
} from "./runner-gateway-fixtures.js";
import {
  CURRENT_RUNNER_CAPABILITIES,
  currentRunnerIdentity,
} from "../test-support/runner-capabilities.js";

const connections: RunnerGatewayConnection[] = [];
afterEach(() => {
  for (const connection of connections.splice(0)) connection.disconnect();
});

const target = {
  computerId: "computer-local",
  tenantId: "tenant-1",
  ownerActorId: "actor-1",
} as const;

const snapshot = (toolVersion: string): LocalModelsSnapshot => ({
  available: true,
  observed_at: new Date().toISOString(),
  tool_version: toolVersion,
  pools: [
    {
      id: "gpu:0",
      kind: "gpu",
      gpu_index: 0,
      total_bytes: 24_000,
      used_bytes: 0,
      holders: [],
    },
  ],
  models: [
    {
      id: "qwen3-4b:Q4_K_M",
      name: "Qwen3 4B",
      description: "",
      quant: "Q4_K_M",
      context_tokens: 32_768,
      vision: false,
      download_bytes: 4_000,
      memory_bytes: 5_000,
      fit: "gpu",
      recommended: true,
      availability: { downloadable: true },
      pool: "gpu:0",
      state: "absent",
    },
    {
      id: "giant:Q8",
      name: "Giant",
      description: "",
      quant: "Q8",
      context_tokens: 8_192,
      vision: false,
      download_bytes: 90_000,
      memory_bytes: 90_000,
      fit: "none",
      recommended: false,
      availability: {
        downloadable: false,
        reason: {
          code: "MEMORY_INSUFFICIENT",
          need_bytes: 90_000,
          have_bytes: 24_000,
        },
      },
      state: "absent",
    },
  ],
});

const connect = async (
  registry?: TestLocalComputerRegistry,
  daemonVersion = "dev",
  localSpeech = true,
  heartbeatIntervalMs = 60_000,
) => {
  const computerRegistry = registry ?? createTestLocalComputerRegistry();
  computerRegistry.enroll({ ...target });
  const gateway = createTestRunnerGateway({
    heartbeatIntervalMs,
    computerRegistry,
    localSpeech,
  });
  const sent: AgentToDaemonEnvelope[] = [];
  const close = vi.fn();
  const connection = await gateway.acceptConnection(
    {
      runnerId: target.computerId,
      credentialGeneration: 0,
      tenantOwners: [
        { tenantId: target.tenantId, ownerActorId: target.ownerActorId },
      ],
    },
    {
      type: "runner.hello",
      platform: "linux",
      protocol_version: "2",
      daemon_version: daemonVersion,
      ...currentRunnerIdentity(),
      capabilities: [...CURRENT_RUNNER_CAPABILITIES],
      runner_id: target.computerId,
      display_name: "Studio",
      connection_nonce: "nonce-1",
      sent_at: new Date().toISOString(),
      runtimes: ["codex"],
      runtime_diagnostics: runtimeDiagnostics(),
      workspace_grants: [],
      agent_runners: [],
      active_operations: [],
    },
    {
      send: vi.fn(async (envelope: AgentToDaemonEnvelope) => {
        sent.push(envelope);
      }),
      close,
    },
  );
  connections.push(connection);
  const report = (revision: number, toolVersion = `v${revision}`) =>
    connection.receive({
      type: "runner.local_models",
      protocol_version: "2",
      runner_id: target.computerId,
      sent_at: new Date().toISOString(),
      revision,
      local_models: snapshot(toolVersion),
    });
  const command = async (): Promise<CapabilityLocalModelsExecute> => {
    await vi.waitFor(() => expect(sent.some(isLocalModelsCommand)).toBe(true));
    const value = [...sent].reverse().find(isLocalModelsCommand);
    if (!value) throw new Error("Missing local-models command");
    sent.splice(sent.indexOf(value), 1);
    return value;
  };
  return {
    gateway,
    connection,
    computerRegistry,
    report,
    command,
    close,
    sent,
  };
};

const isLocalModelsCommand = (
  frame: AgentToDaemonEnvelope,
): frame is CapabilityLocalModelsExecute =>
  frame.type === "execute" && frame.kind === "local_models";

const identityOf = (request: CapabilityLocalModelsExecute) => ({
  protocol_version: request.protocol_version,
  command_id: request.command_id,
  runner_id: request.runner_id,
  tenant_id: request.tenant_id,
  owner_actor_id: request.owner_actor_id,
  connection_epoch: request.connection_epoch,
  expires_at: request.expires_at,
});

const inSeconds = (seconds: number) =>
  new Date(Date.now() + seconds * 1_000).toISOString();

const versions = (registry: TestLocalComputerRegistry) =>
  registry
    .localModels(target.computerId)
    .map((recorded) => recorded.tool_version);

describe("Runner Gateway local models", () => {
  // A Computer sends runner.local_models only when the welcome names the
  // family; a release before 0.52.0 rejects the unknown welcome key, so it
  // is welcomed without it and keeps receiving its target_release. BYOK
  // paths are named only to a release that decodes them.
  it.each([
    [
      "dev",
      [
        "local_models",
        "byok_endpoint",
        "local_models_diagnostics",
        "model_invoke_outcomes",
        "local_models_engine",
        "local_models_concurrency_probe",
        "local_voice_asr",
        "local_voice_tts",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    [
      "0.68.0",
      [
        "local_models",
        "byok_endpoint",
        "local_models_diagnostics",
        "model_invoke_outcomes",
        "local_models_engine",
        "local_models_concurrency_probe",
        "local_voice_asr",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    [
      "0.67.0",
      [
        "local_models",
        "byok_endpoint",
        "local_models_diagnostics",
        "model_invoke_outcomes",
        "local_models_engine",
        "local_models_concurrency_probe",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    [
      "0.64.0",
      [
        "local_models",
        "byok_endpoint",
        "local_models_diagnostics",
        "model_invoke_outcomes",
        "local_models_engine",
        "local_models_concurrency_probe",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    [
      "0.63.0",
      [
        "local_models",
        "byok_endpoint",
        "local_models_diagnostics",
        "model_invoke_outcomes",
        "local_models_engine",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    [
      "0.62.0",
      [
        "local_models",
        "byok_endpoint",
        "local_models_diagnostics",
        "model_invoke_outcomes",
        "local_models_engine",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    [
      "0.61.0",
      [
        "local_models",
        "byok_endpoint",
        "local_models_diagnostics",
        "model_invoke_outcomes",
        "local_models_engine",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    [
      "0.60.0",
      [
        "local_models",
        "byok_endpoint",
        "local_models_diagnostics",
        "model_invoke_outcomes",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    [
      "0.59.0",
      [
        "local_models",
        "byok_endpoint",
        "local_models_diagnostics",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    [
      "0.58.0",
      [
        "local_models",
        "byok_endpoint",
        "local_models_diagnostics",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    [
      "0.57.0",
      [
        "local_models",
        "byok_endpoint",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    [
      "0.56.0",
      [
        "local_models",
        "byok_endpoint",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    [
      "0.55.0",
      [
        "local_models",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    [
      "0.52.0",
      [
        "local_models",
        "local_model_unavailable",
        "model_gateway_unavailable",
        "byok_authentication_failed",
        "local_models_external_holders",
        "local_models_storage",
        "runtime_failure_detail",
        "operation_background_wait",
        "dynamic_reasoning_efforts",
        "runtime_available_version",
        "antigravity_history",
        "antigravity_usage_provider",
        "pi_usage_provider",
        "model_invoke_usage_details",
        "session_compact_usage",
        "local_models_admission_v2",
        "local_model_loading_status",
        "prestart_runtime_stages",
        "browser_pairing",
        "direct_pi_model_source",
        "local_models_catalog_v2",
        "local_models_best_for_tier",
        "local_models_download_source",
        "local_models_forward_compat",
        "local_speech_forward_compat",
        "windows_git_bash",
        "local_models_kit_update",
        "local_models_kit_current_engines",
        "local_models_engine_upgrade",
        "byok_concurrency",
        "model_invoke_delta",
        "antigravity_model_source",
      ],
    ],
    ["0.51.0", undefined],
  ])(
    "welcomes a %s Computer with service_features %j",
    async (daemonVersion, expected) => {
      const { sent } = await connect(undefined, daemonVersion);
      const welcome = sent.find((frame) => frame.type === "runner.welcome");
      expect(welcome).toBeDefined();
      expect(
        welcome && "service_features" in welcome
          ? welcome.service_features
          : undefined,
      ).toEqual(expected);
    },
  );

  // When local speech is disabled, even a Computer that understands it never
  // reports speech status or takes a speech command.
  it("welcomes no Computer with local_voice_asr while local speech is off", async () => {
    const { sent } = await connect(undefined, "dev", false);
    const welcome = sent.find((frame) => frame.type === "runner.welcome");
    expect(welcome && "service_features" in welcome).toBe(true);
    expect(
      welcome && "service_features" in welcome
        ? welcome.service_features
        : undefined,
    ).not.toContain("local_voice_asr");
  });

  it("records each snapshot in TeamHub and drops a stale revision", async () => {
    const { computerRegistry, report } = await connect();
    await report(1);
    await vi.waitFor(() => expect(versions(computerRegistry)).toEqual(["v1"]));
    await report(1, "replayed");
    await report(3);
    await vi.waitFor(() =>
      expect(versions(computerRegistry)).toEqual(["v1", "v3"]),
    );
    expect(computerRegistry.localModels(target.computerId)[1]).toEqual(
      expect.objectContaining({
        models: [
          expect.objectContaining({ pool: "gpu:0" }),
          expect.not.objectContaining({ pool: expect.anything() }),
        ],
      }),
    );
  });

  it("keeps one snapshot in flight per Computer and sends only the newest after it", async () => {
    const registry = createTestLocalComputerRegistry();
    const released: Array<() => void> = [];
    const record = registry.recordLocalModels;
    registry.recordLocalModels = async (computerId, value) => {
      await new Promise<void>((resolve) => released.push(resolve));
      await record(computerId, value);
    };
    const { report } = await connect(registry);
    await report(1);
    await report(2);
    await report(3);
    await vi.waitFor(() => expect(released).toHaveLength(1));
    released.shift()!();
    await vi.waitFor(() => expect(released).toHaveLength(1));
    released.shift()!();
    await vi.waitFor(() => expect(versions(registry)).toEqual(["v1", "v3"]));
  });

  it("keeps the connection when TeamHub refuses a snapshot", async () => {
    const registry = createTestLocalComputerRegistry();
    const record = registry.recordLocalModels;
    let failures = 1;
    registry.recordLocalModels = async (computerId, value) => {
      if (failures-- > 0) throw new Error("TeamHub is unavailable");
      await record(computerId, value);
    };
    const { gateway, report, close } = await connect(registry);
    await report(1);
    await report(2);
    await vi.waitFor(() => expect(versions(registry)).toEqual(["v2"]));
    expect(close).not.toHaveBeenCalled();
    expect(gateway.isLocalComputerExecutionReady(target.computerId)).toBe(true);
  });

  it("retries the newest snapshot until TeamHub stores it", async () => {
    const registry = createTestLocalComputerRegistry();
    const record = registry.recordLocalModels;
    let failures = 2;
    const attempt = vi.fn(
      async (computerId: string, value: LocalModelsSnapshot) => {
        if (failures-- > 0) throw new Error("TeamHub is unavailable");
        await record(computerId, value);
      },
    );
    registry.recordLocalModels = attempt;
    const { report, connection } = await connect(registry);
    vi.useFakeTimers();
    try {
      // The Computer's last report fails, and no newer one follows.
      await report(1);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(versions(registry)).toEqual(["v1"]);
      expect(attempt).toHaveBeenCalledTimes(3);
      // Stored once: nothing is written again.
      await vi.advanceTimersByTimeAsync(60_000);
      expect(attempt).toHaveBeenCalledTimes(3);
    } finally {
      connection.disconnect();
      vi.useRealTimers();
    }
  });

  it("retries with the snapshot that replaced a failed one", async () => {
    const registry = createTestLocalComputerRegistry();
    const record = registry.recordLocalModels;
    let failures = 1;
    registry.recordLocalModels = async (computerId, value) => {
      if (failures-- > 0) throw new Error("TeamHub is unavailable");
      await record(computerId, value);
    };
    const { report, connection } = await connect(registry);
    vi.useFakeTimers();
    try {
      await report(1);
      await report(2);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(versions(registry)).toEqual(["v2"]);
    } finally {
      connection.disconnect();
      vi.useRealTimers();
    }
  });

  it("stops retrying a snapshot TeamHub will never store", async () => {
    const registry = createTestLocalComputerRegistry();
    const attempt = vi.fn(async () => {
      throw new TeamHubRuntimeStateError(404, "Local Computer was not found");
    });
    registry.recordLocalModels = attempt;
    const { report, connection } = await connect(registry);
    vi.useFakeTimers();
    try {
      await report(1);
      await vi.advanceTimersByTimeAsync(600_000);
      expect(attempt).toHaveBeenCalledTimes(1);
    } finally {
      connection.disconnect();
      vi.useRealTimers();
    }
  });

  it("sends no action to a connection that never reported a library", async () => {
    const { gateway, connection } = await connect();
    await expect(
      gateway.actOnLocalModels({
        ...target,
        action: "download",
        modelId: "qwen3-4b:Q4_K_M",
        expiresAt: inSeconds(10),
      }),
    ).rejects.toBeInstanceOf(LocalComputerCapabilityError);
    await expect(
      gateway.actOnLocalModels({
        ...target,
        ownerActorId: "actor-other",
        action: "refresh",
        expiresAt: inSeconds(10),
      }),
    ).rejects.toBeInstanceOf(LocalComputerNotFoundError);
    connection.disconnect();
    await expect(
      gateway.actOnLocalModels({
        ...target,
        action: "refresh",
        expiresAt: inSeconds(10),
      }),
    ).rejects.toBeInstanceOf(LocalComputerOfflineError);
  });

  it("answers each action with the Computer's accept or refusal for that command", async () => {
    const { gateway, connection, report, command } = await connect();
    await report(1);
    const loading = gateway.actOnLocalModels({
      ...target,
      action: "load",
      modelId: "qwen3-4b:Q4_K_M",
      unloadFirst: ["gemma-3:Q4"],
      expiresAt: inSeconds(10),
    });
    const load = await command();
    expect(load).toMatchObject({
      action: "load",
      model_id: "qwen3-4b:Q4_K_M",
      unload_first: ["gemma-3:Q4"],
      tenant_id: target.tenantId,
      owner_actor_id: target.ownerActorId,
    });
    const downloading = gateway.actOnLocalModels({
      ...target,
      action: "download",
      modelId: "giant:Q8",
      expiresAt: inSeconds(10),
    });
    const download = await command();
    // Answers arrive out of order; each settles its own command.
    await connection.receive({
      type: "executed",
      kind: "local_models",
      outcome: "refused",
      ...identityOf(download),
      action: "download",
      model_id: "giant:Q8",
      refusal: {
        code: "MEMORY_INSUFFICIENT",
        need_bytes: 90_000,
        free_bytes: 24_000,
      },
    });
    await connection.receive({
      type: "executed",
      kind: "local_models",
      outcome: "accepted",
      ...identityOf(load),
      action: "load",
      model_id: "qwen3-4b:Q4_K_M",
    });
    await expect(loading).resolves.toEqual({ outcome: "accepted" });
    await expect(downloading).resolves.toEqual({
      outcome: "refused",
      refusal: {
        code: "MEMORY_INSUFFICIENT",
        need_bytes: 90_000,
        free_bytes: 24_000,
      },
    });
  });

  it("fails an unanswered action at its deadline and ignores the late answer", async () => {
    const { gateway, connection, report, command, close } = await connect();
    await report(1);
    const unloading = gateway.actOnLocalModels({
      ...target,
      action: "unload",
      modelId: "qwen3-4b:Q4_K_M",
      expiresAt: new Date(Date.now() + 50).toISOString(),
    });
    const request = await command();
    await expect(unloading).rejects.toBeInstanceOf(
      LocalModelsActionTimeoutError,
    );
    await connection.receive({
      type: "executed",
      kind: "local_models",
      outcome: "accepted",
      ...identityOf(request),
      action: "unload",
      model_id: "qwen3-4b:Q4_K_M",
    });
    expect(close).not.toHaveBeenCalled();
  });

  it("fails a waiting action when the Computer disconnects", async () => {
    const { gateway, connection, report, command } = await connect();
    await report(1);
    const removing = gateway.actOnLocalModels({
      ...target,
      action: "remove",
      modelId: "qwen3-4b:Q4_K_M",
      expiresAt: inSeconds(10),
    });
    await command();
    connection.disconnect();
    await expect(removing).rejects.toBeInstanceOf(LocalComputerOfflineError);
  });

  it("treats an answer naming another action as a protocol violation", async () => {
    const { gateway, connection, report, command, close } = await connect();
    await report(1);
    const cancelling = gateway.actOnLocalModels({
      ...target,
      action: "cancel",
      modelId: "qwen3-4b:Q4_K_M",
      expiresAt: inSeconds(10),
    });
    const request = await command();
    await expect(
      connection.receive({
        type: "executed",
        kind: "local_models",
        outcome: "accepted",
        ...identityOf(request),
        action: "remove",
        model_id: "qwen3-4b:Q4_K_M",
      }),
    ).rejects.toThrow(/identity mismatch/u);
    expect(close).toHaveBeenCalledWith(1002, "Runner protocol violation");
    await expect(cancelling).rejects.toBeInstanceOf(LocalComputerOfflineError);
  });
});

describe("runner.local_models external_holders", () => {
  it.each([
    ["an empty list", []],
    ["a listed app", [{ name: "msedge", bytes: 188_743_680 }]],
  ])("parses and keeps %s as sent", (_label, externalHolders) => {
    const base = snapshot("v1");
    const envelope = parseDaemonToAgentEnvelope({
      type: "runner.local_models",
      protocol_version: "2",
      runner_id: target.computerId,
      sent_at: new Date().toISOString(),
      revision: 1,
      local_models: {
        ...base,
        pools: [{ ...base.pools[0], external_holders: externalHolders }],
      },
    });
    if (envelope.type !== "runner.local_models")
      throw new Error("Unexpected envelope");
    expect(envelope.local_models.pools[0]?.external_holders).toEqual(
      externalHolders,
    );
  });
});

describe("runner.local_models storage", () => {
  it("parses host.models_dir, host.models_dir_exists, and model.storage", () => {
    const base = snapshot("v1");
    const storage = {
      dir: "/home/alice/.simplexai/runtime/localmodels/models/models",
      primary_path:
        "/home/alice/.simplexai/runtime/localmodels/models/models/qwen3-4b.gguf",
      dedicated_dir: false,
      disk_bytes: 4_123_456_789,
      files_present: true,
      files: [
        {
          path: "/home/alice/.simplexai/runtime/localmodels/models/models/qwen3-4b.gguf",
          role: "weights" as const,
          size_bytes: 3_900_000_000,
          present: true,
          shared: false,
        },
        {
          path: "/home/alice/.simplexai/runtime/localmodels/models/models/assets/mmproj-qwen3-4b.gguf",
          role: "mmproj" as const,
          size_bytes: 223_456_789,
          present: true,
          shared: true,
        },
      ],
    };
    const envelope = parseDaemonToAgentEnvelope({
      type: "runner.local_models",
      protocol_version: "2",
      runner_id: target.computerId,
      sent_at: new Date().toISOString(),
      revision: 2,
      local_models: {
        ...base,
        host: {
          platform: "linux",
          arch: "x86_64",
          os_label: "Ubuntu 24.04",
          engine_label: "llama.cpp · CUDA",
          ram_total_bytes: 64_000_000_000,
          disk_free_bytes: 500_000_000_000,
          models_dir:
            "/home/alice/.simplexai/runtime/localmodels/models/models",
          models_dir_exists: true,
          gpus: [],
        },
        models: [
          {
            ...base.models[0]!,
            state: "idle",
            storage,
          },
          base.models[1]!,
        ],
      },
    });
    if (envelope.type !== "runner.local_models")
      throw new Error("Unexpected envelope");
    expect(envelope.local_models.host?.models_dir).toBe(
      "/home/alice/.simplexai/runtime/localmodels/models/models",
    );
    expect(envelope.local_models.host?.models_dir_exists).toBe(true);
    expect(envelope.local_models.models[0]?.storage).toEqual(storage);
  });
});

describe("runner.local_models concurrency probing and ModelQueue wiring", () => {
  const piModel =
    "localmodels-library/localmodels-lib-qwen3-4b-q4-k-m/Qwen3-4B-Q4_K_M";

  const piDiagnostics = (): RuntimeDiagnostics => {
    const [d0, d1, d2, d3] = runtimeDiagnostics({
      ready: ["pi"],
      link: "api",
    });
    const withPiModel = (diagnostic: RuntimeDiagnostic): RuntimeDiagnostic =>
      diagnostic.type === "pi"
        ? {
            ...diagnostic,
            models: [
              {
                id: piModel,
                label: "Qwen3 4B",
                allowed_reasoning_effort: [],
                link: "api",
              },
            ],
          }
        : diagnostic;
    return [withPiModel(d0), withPiModel(d1), withPiModel(d2), withPiModel(d3)];
  };

  const connectWithPi = async (
    daemonVersion = "0.64.0",
    heartbeatIntervalMs = 60_000,
  ) => {
    const computerRegistry = createTestLocalComputerRegistry();
    computerRegistry.enroll({ ...target });
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs,
      computerRegistry,
    });
    const sent: AgentToDaemonEnvelope[] = [];
    const connection = await gateway.acceptConnection(
      {
        runnerId: target.computerId,
        credentialGeneration: 0,
        tenantOwners: [
          { tenantId: target.tenantId, ownerActorId: target.ownerActorId },
        ],
      },
      {
        type: "runner.hello",
        platform: "linux",
        protocol_version: "2",
        daemon_version: daemonVersion,
        ...currentRunnerIdentity(),
        capabilities: [...CURRENT_RUNNER_CAPABILITIES],
        runner_id: target.computerId,
        display_name: "Studio",
        connection_nonce: "nonce-probe",
        sent_at: new Date().toISOString(),
        runtimes: ["pi"],
        runtime_diagnostics: piDiagnostics(),
        workspace_grants: [],
        agent_runners: [],
        active_operations: [],
      },
      {
        send: vi.fn(async (envelope: AgentToDaemonEnvelope) => {
          sent.push(envelope);
        }),
        close: vi.fn(),
      },
    );
    connections.push(connection);
    return { gateway, connection, sent };
  };

  it.for([16, 24])("schedules Pi on a %d GiB GPU", async (gib, context) => {
    vi.useFakeTimers();
    context.onTestFinished(() => {
      vi.useRealTimers();
    });
    const { gateway, connection } = await connectWithPi(
      "0.64.0",
      CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS + 60_000,
    );
    const base = snapshot("v1");
    base.pools[0]!.total_bytes = gib * 1024 ** 3;
    const probingModel = {
      ...base.models[0]!,
      state: "loading" as const,
      concurrency_probing: true,
      pi_model: piModel,
    };

    const parsedProbing = parseDaemonToAgentEnvelope({
      type: "runner.local_models",
      protocol_version: "2",
      runner_id: target.computerId,
      sent_at: new Date().toISOString(),
      revision: 1,
      local_models: {
        ...base,
        models: [probingModel, base.models[1]!],
      },
    });
    if (parsedProbing.type !== "runner.local_models") {
      throw new Error("Unexpected envelope");
    }
    expect(parsedProbing.local_models.models[0]?.concurrency_probing).toBe(
      true,
    );

    await connection.receive(parsedProbing);
    expect(
      gateway.runtimeModels(target.computerId, "pi")?.[0]?.concurrency,
    ).toBeUndefined();

    const signal = new AbortController().signal;
    const piEndpoint = {
      computerId: target.computerId,
      runtimeType: "pi" as const,
    };
    const first = await gateway.acquireModelCall(
      piEndpoint,
      { priority: runPriorities.chat, kind: "chat", key: "run-1" },
      signal,
    );
    let secondAdmitted = false;
    const secondPromise = gateway
      .acquireModelCall(
        piEndpoint,
        { priority: runPriorities.chat, kind: "chat", key: "run-2" },
        signal,
      )
      .then((lease) => {
        secondAdmitted = true;
        return lease;
      });
    let wikiAdmitted = false;
    const wikiPromise = gateway
      .acquireModelCall(
        piEndpoint,
        {
          priority: modelCallPolicies.wiki.priority,
          kind: "wiki",
          key: "wiki-1",
        },
        signal,
      )
      .then((lease) => {
        wikiAdmitted = true;
        return lease;
      });
    await vi.advanceTimersByTimeAsync(0);
    expect(secondAdmitted).toBe(false);
    expect(wikiAdmitted).toBe(false);

    await connection.receive({
      type: "runner.local_models",
      protocol_version: "2",
      runner_id: target.computerId,
      sent_at: new Date().toISOString(),
      revision: 2,
      local_models: {
        ...base,
        models: [
          {
            ...base.models[0]!,
            state: "loaded",
            concurrency: 2,
            pi_model: piModel,
          },
          base.models[1]!,
        ],
      },
    });

    expect(
      gateway.runtimeModels(target.computerId, "pi")?.[0]?.concurrency,
    ).toBe(2);

    const second = await secondPromise;
    await vi.advanceTimersByTimeAsync(0);
    expect(wikiAdmitted).toBe(false);

    first.release({ outcome: "completed" });
    await vi.advanceTimersByTimeAsync(10);
    expect(wikiAdmitted).toBe(false);

    second.release({ outcome: "completed" });
    if (gib === 16) {
      // Slot 1 became warm at t=0 (expires at CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS);
      // 10ms elapsed before `second` released Slot 2, so Slot 1 stays warm for
      // CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS - 10 ms before opening for `wiki`.
      await vi.advanceTimersByTimeAsync(
        CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS - 11,
      );
      expect(wikiAdmitted).toBe(false);
      await vi.advanceTimersByTimeAsync(1);
    } else {
      await vi.advanceTimersByTimeAsync(0);
    }
    expect(wikiAdmitted).toBe(true);
    const wiki = await wikiPromise;
    wiki.release({ outcome: "completed" });
  });

  it("caps Pi concurrency at 1 when probed loaded model reports concurrency 1", async () => {
    const { gateway, connection } = await connectWithPi();
    const base = snapshot("v1");
    await connection.receive({
      type: "runner.local_models",
      protocol_version: "2",
      runner_id: target.computerId,
      sent_at: new Date().toISOString(),
      revision: 1,
      local_models: {
        ...base,
        models: [
          {
            ...base.models[0]!,
            state: "loaded",
            concurrency: 1,
            pi_model: piModel,
          },
          base.models[1]!,
        ],
      },
    });

    expect(
      gateway.runtimeModels(target.computerId, "pi")?.[0]?.concurrency,
    ).toBe(1);

    const signal = new AbortController().signal;
    const piEndpoint = {
      computerId: target.computerId,
      runtimeType: "pi" as const,
    };
    const first = await gateway.acquireModelCall(
      piEndpoint,
      { priority: runPriorities.chat, kind: "chat", key: "run-1" },
      signal,
    );
    let secondAdmitted = false;
    const secondPromise = gateway
      .acquireModelCall(
        piEndpoint,
        { priority: runPriorities.chat, kind: "chat", key: "run-2" },
        signal,
      )
      .then((lease) => {
        secondAdmitted = true;
        return lease;
      });
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(secondAdmitted).toBe(false);

    first.release({ outcome: "completed" });
    const second = await secondPromise;
    second.release({ outcome: "completed" });
  });

  it("ignores unverified concurrency from Computers below 0.64.0 and falls back to API_CONCURRENCY", async () => {
    const { gateway, connection, sent } = await connectWithPi("0.63.0");
    const welcome = sent.find((frame) => frame.type === "runner.welcome");
    expect(welcome?.type).toBe("runner.welcome");
    if (welcome?.type === "runner.welcome") {
      expect(welcome.service_features).not.toContain(
        "local_models_concurrency_probe",
      );
    }

    const base = snapshot("v1");
    await connection.receive({
      type: "runner.local_models",
      protocol_version: "2",
      runner_id: target.computerId,
      sent_at: new Date().toISOString(),
      revision: 1,
      local_models: {
        ...base,
        models: [
          {
            ...base.models[0]!,
            state: "loaded",
            concurrency: 8,
            pi_model: piModel,
          },
          base.models[1]!,
        ],
      },
    });

    expect(
      gateway.runtimeModels(target.computerId, "pi")?.[0]?.concurrency,
    ).toBeUndefined();

    const signal = new AbortController().signal;
    const piEndpoint = {
      computerId: target.computerId,
      runtimeType: "pi" as const,
    };
    const first = await gateway.acquireModelCall(
      piEndpoint,
      { priority: runPriorities.chat, kind: "chat", key: "legacy-run-1" },
      signal,
    );
    let secondAdmitted = false;
    const secondPromise = gateway
      .acquireModelCall(
        piEndpoint,
        { priority: runPriorities.chat, kind: "chat", key: "legacy-run-2" },
        signal,
      )
      .then((lease) => {
        secondAdmitted = true;
        return lease;
      });
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(secondAdmitted).toBe(false);

    first.release({ outcome: "completed" });
    const second = await secondPromise;
    second.release({ outcome: "completed" });
  });

  it("keeps loaded model concurrency at 2 when another local model enters loading", async () => {
    const { gateway, connection } = await connectWithPi("0.64.0");
    const base = snapshot("v1");
    await connection.receive({
      type: "runner.local_models",
      protocol_version: "2",
      runner_id: target.computerId,
      sent_at: new Date().toISOString(),
      revision: 1,
      local_models: {
        ...base,
        models: [
          {
            ...base.models[0]!,
            state: "loaded",
            concurrency: 2,
            pi_model: piModel,
          },
          {
            ...base.models[1]!,
            state: "loading",
            concurrency_probing: true,
            pi_model: "localmodels-library/giant/Giant",
          },
        ],
      },
    });

    expect(
      gateway.runtimeModels(target.computerId, "pi")?.[0]?.concurrency,
    ).toBe(2);

    const signal = new AbortController().signal;
    const piEndpoint = {
      computerId: target.computerId,
      runtimeType: "pi" as const,
    };
    const first = await gateway.acquireModelCall(
      piEndpoint,
      { priority: runPriorities.chat, kind: "chat", key: "mixed-run-1" },
      signal,
    );
    let secondAdmitted = false;
    const secondPromise = gateway
      .acquireModelCall(
        piEndpoint,
        { priority: runPriorities.chat, kind: "chat", key: "mixed-run-2" },
        signal,
      )
      .then((lease) => {
        secondAdmitted = true;
        return lease;
      });
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(secondAdmitted).toBe(true);

    const second = await secondPromise;
    first.release({ outcome: "completed" });
    second.release({ outcome: "completed" });
  });

  it("accepts an operation.failed frame carrying model_gateway_unavailable", () => {
    const parsed = parseDaemonToAgentEnvelope({
      type: "operation.failed",
      protocol_version: "2",
      host_access: "trusted",
      runner_id: target.computerId,
      tenant_id: target.tenantId,
      agent_id: "agent-1",
      registration_id: "reg-1",
      assignment_revision: 1,
      operation_id: "op-1",
      connection_epoch: 1,
      runner_revision: 1,
      generation: 1,
      execution_lease_id: "lease-1",
      workspace_grant_id: "grant-1",
      runtime_type: "codex",
      execution_context_key: "context-1",
      runtime_instance_id: "runtime-1",
      context_view_ref: { view_digest: "a".repeat(64) },
      seq: 1,
      stage: "runtime_execution",
      error: {
        code: "OPERATION_FAILED",
        message: "The BYOK gateway could not be started on this Computer.",
        retryable: true,
        failure: {
          code: "model_gateway_unavailable",
          runtime_type: "codex",
        },
      },
    });
    expect(parsed.type).toBe("operation.failed");
    if (parsed.type === "operation.failed") {
      expect(parsed.error.failure).toEqual({
        code: "model_gateway_unavailable",
        runtime_type: "codex",
      });
    }
  });

  it("accepts an operation.failed frame carrying byok_authentication_failed", () => {
    const detail =
      '401: {"type":"authentication_error","message":"missing or wrong API key"}';
    const parsed = parseDaemonToAgentEnvelope({
      type: "operation.failed",
      protocol_version: "2",
      host_access: "trusted",
      runner_id: target.computerId,
      tenant_id: target.tenantId,
      agent_id: "agent-1",
      registration_id: "reg-1",
      assignment_revision: 1,
      operation_id: "op-1",
      connection_epoch: 1,
      runner_revision: 1,
      generation: 1,
      execution_lease_id: "lease-1",
      workspace_grant_id: "grant-1",
      runtime_type: "pi",
      execution_context_key: "context-1",
      runtime_instance_id: "runtime-1",
      context_view_ref: { view_digest: "a".repeat(64) },
      seq: 1,
      stage: "runtime_execution",
      error: {
        code: "RUNTIME_EXECUTION_FAILED",
        message: "Runtime execution failed",
        retryable: false,
        failure: {
          code: "byok_authentication_failed",
          runtime_type: "pi",
          runtime_version: "1.5.2",
          detail,
        },
      },
    });
    expect(parsed.type).toBe("operation.failed");
    if (parsed.type === "operation.failed") {
      expect(parsed.error.failure).toEqual({
        code: "byok_authentication_failed",
        runtime_type: "pi",
        runtime_version: "1.5.2",
        detail,
      });
    }
  });

  it("advertises admission v2 and loading status features and gates force load by Computer version", async () => {
    const modern = await connect(undefined, "0.70.0");
    const modernWelcome = modern.sent.find(
      (frame) => frame.type === "runner.welcome",
    );
    expect(modernWelcome?.type).toBe("runner.welcome");
    if (modernWelcome?.type === "runner.welcome") {
      expect(modernWelcome.service_features).toContain(
        "local_models_admission_v2",
      );
      expect(modernWelcome.service_features).toContain(
        "local_model_loading_status",
      );
    }
    await modern.report(1);

    const forceLoad = modern.gateway.actOnLocalModels({
      ...target,
      action: "load",
      modelId: "qwen3-4b:Q4_K_M",
      force: true,
      expiresAt: new Date(Date.now() + 30_000).toISOString(),
    });
    const sentCommand = await modern.command();
    expect(sentCommand.action).toBe("load");
    expect(sentCommand.force).toBe(true);
    await modern.connection.receive({
      type: "executed",
      kind: "local_models",
      protocol_version: "2",
      command_id: sentCommand.command_id,
      runner_id: target.computerId,
      tenant_id: target.tenantId,
      owner_actor_id: target.ownerActorId,
      connection_epoch: sentCommand.connection_epoch,
      expires_at: sentCommand.expires_at,
      action: "load",
      model_id: "qwen3-4b:Q4_K_M",
      outcome: "refused",
      refusal: {
        code: "LOAD_NO_ROOM",
        pool: "unified",
        need_bytes: 12_000,
        free_bytes: 8_000,
        shortfall_bytes: 4_000,
        can_force: false,
      },
    });
    await expect(forceLoad).resolves.toEqual({
      outcome: "refused",
      refusal: {
        code: "LOAD_NO_ROOM",
        pool: "unified",
        need_bytes: 12_000,
        free_bytes: 8_000,
        shortfall_bytes: 4_000,
        can_force: false,
      },
    });

    // An older Computer (0.69.0) must not be sent unknown `force` on execute local_models.
    const older = await connect(undefined, "0.69.0");
    await older.report(1);
    await expect(
      older.gateway.actOnLocalModels({
        ...target,
        action: "load",
        modelId: "qwen3-4b:Q4_K_M",
        force: true,
        expiresAt: new Date(Date.now() + 30_000).toISOString(),
      }),
    ).rejects.toBeInstanceOf(LocalComputerCapabilityError);
  });

  it("ensureLocalModelLoaded wakes standby Pi models once and exposes degraded effective_posture", async () => {
    const piModel = "localmodels-library/qwen3-4b";
    const computerRegistry = createTestLocalComputerRegistry();
    computerRegistry.enroll({ ...target });
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 60_000,
      computerRegistry,
    });
    const sent: AgentToDaemonEnvelope[] = [];
    const connection = await gateway.acceptConnection(
      {
        runnerId: target.computerId,
        credentialGeneration: 0,
        tenantOwners: [
          { tenantId: target.tenantId, ownerActorId: target.ownerActorId },
        ],
      },
      {
        type: "runner.hello",
        platform: "linux",
        protocol_version: "2",
        daemon_version: "dev",
        ...currentRunnerIdentity(),
        capabilities: [...CURRENT_RUNNER_CAPABILITIES],
        runner_id: target.computerId,
        display_name: "Studio",
        connection_nonce: "nonce-ensure-load",
        sent_at: new Date().toISOString(),
        runtimes: ["pi"],
        runtime_diagnostics: runtimeDiagnostics({ ready: ["pi"] }).map(
          (entry) =>
            entry.type === "pi"
              ? {
                  ...entry,
                  models: [
                    {
                      id: piModel,
                      label: "Qwen3 4B",
                      allowed_reasoning_effort: [],
                      context_window: 131_072,
                    },
                  ],
                }
              : entry,
        ) as unknown as RuntimeDiagnostics,
        workspace_grants: [
          {
            grant_id: "grant-owner",
            tenant_id: target.tenantId,
            label: "Linger managed workspace",
            mode: "workspace-write",
            scope: "owner",
          },
        ],
        agent_runners: [],
        active_operations: [],
      },
      {
        send: vi.fn(async (envelope: AgentToDaemonEnvelope) => {
          sent.push(envelope);
        }),
        close: vi.fn(),
      },
    );
    connections.push(connection);

    const piPlacement = {
      type: "local" as const,
      computerId: target.computerId,
      runtimeType: "pi" as const,
      tenantId: target.tenantId,
      ownerActorId: target.ownerActorId,
      workspaceGrantId: "grant-owner",
      assignmentRevision: 1,
    };

    const pushSnapshot = (
      revision: number,
      state: "idle" | "loading" | "loaded",
      effectiveContextTokens?: number,
    ) =>
      connection.receive({
        type: "runner.local_models",
        protocol_version: "2",
        runner_id: target.computerId,
        sent_at: new Date().toISOString(),
        revision,
        local_models: {
          ...snapshot("0.70.0"),
          models: [
            {
              ...snapshot("0.70.0").models[0]!,
              pi_model: piModel,
              context_tokens: 131_072,
              state,
              ...(effectiveContextTokens !== undefined
                ? {
                    effective_posture: {
                      context_tokens: effectiveContextTokens,
                      slots: 1,
                    },
                  }
                : {}),
            },
          ],
        },
      });

    await pushSnapshot(1, "idle");
    expect(
      gateway.requireLocalPlacement(piPlacement, piModel).contextWindow,
    ).toBe(131_072);

    const ac = new AbortController();
    const firstWait = gateway.ensureLocalModelLoaded({
      computerId: target.computerId,
      piModel,
      signal: ac.signal,
    });
    const secondWait = gateway.ensureLocalModelLoaded({
      computerId: target.computerId,
      piModel,
      signal: ac.signal,
    });

    await vi.waitFor(() =>
      expect(sent.filter(isLocalModelsCommand)).toHaveLength(1),
    );
    const loadCmd = sent.find(isLocalModelsCommand)!;
    expect(loadCmd.action).toBe("load");
    expect(loadCmd.model_id).toBe("qwen3-4b:Q4_K_M");

    await connection.receive(
      parseDaemonToAgentEnvelope({
        ...identityOf(loadCmd),
        type: "executed",
        kind: "local_models",
        outcome: "accepted",
        action: "load",
        model_id: "qwen3-4b:Q4_K_M",
      }),
    );
    await pushSnapshot(2, "loading");
    await pushSnapshot(3, "loaded", 16_384);

    await expect(Promise.all([firstWait, secondWait])).resolves.toEqual([
      true,
      true,
    ]);
    expect(sent.filter(isLocalModelsCommand)).toHaveLength(1);
    expect(
      gateway.requireLocalPlacement(piPlacement, piModel).contextWindow,
    ).toBe(16_384);

    await expect(
      gateway.ensureLocalModelLoaded({
        computerId: target.computerId,
        piModel,
        signal: ac.signal,
      }),
    ).resolves.toBe(false);
    expect(sent.filter(isLocalModelsCommand)).toHaveLength(1);
  });

  it("ensureLocalModelLoaded rejects absent, stopped-download, timed-out, and offline loads cleanly", async () => {
    expect(DEFAULT_LOCAL_MODEL_LOAD_WAIT_MS).toBe(10 * 60_000);
    const { gateway, connection, command, sent } = await connect();
    const piModel = "localmodels-library/qwen3-4b";
    const pushState = (
      revision: number,
      state: "absent" | "downloading" | "failed" | "idle" | "loading",
      errorCode?:
        | "DOWNLOAD_FAILED"
        | "NETWORK_UNAVAILABLE"
        | "DISK_INSUFFICIENT",
    ) =>
      connection.receive({
        type: "runner.local_models",
        protocol_version: "2",
        runner_id: target.computerId,
        sent_at: new Date().toISOString(),
        revision,
        local_models: {
          ...snapshot("0.70.0"),
          models: [
            {
              ...snapshot("0.70.0").models[0]!,
              pi_model: piModel,
              state,
              ...(errorCode ? { error: { code: errorCode } } : {}),
            },
          ],
        },
      });

    const onLoading = vi.fn();
    await pushState(1, "absent");
    await expect(
      gateway.ensureLocalModelLoaded({
        computerId: target.computerId,
        piModel,
        signal: new AbortController().signal,
        onLoading,
      }),
    ).rejects.toBeInstanceOf(LocalModelUnavailableError);

    await pushState(2, "downloading");
    await expect(
      gateway.ensureLocalModelLoaded({
        computerId: target.computerId,
        piModel,
        signal: new AbortController().signal,
        onLoading,
      }),
    ).rejects.toBeInstanceOf(LocalModelUnavailableError);

    for (const [index, code] of (
      ["DOWNLOAD_FAILED", "NETWORK_UNAVAILABLE", "DISK_INSUFFICIENT"] as const
    ).entries()) {
      await pushState(3 + index, "failed", code);
      await expect(
        gateway.ensureLocalModelLoaded({
          computerId: target.computerId,
          piModel,
          signal: new AbortController().signal,
          onLoading,
        }),
      ).rejects.toBeInstanceOf(LocalModelUnavailableError);
    }
    expect(onLoading).not.toHaveBeenCalled();
    expect(sent.filter(isLocalModelsCommand)).toHaveLength(0);

    await pushState(6, "idle");
    const refusedPromise = gateway.ensureLocalModelLoaded({
      computerId: target.computerId,
      piModel,
      signal: new AbortController().signal,
      onLoading,
    });
    expect(onLoading).toHaveBeenCalledOnce();
    const refusedCmd = await command();
    await connection.receive(
      parseDaemonToAgentEnvelope({
        ...identityOf(refusedCmd),
        type: "executed",
        kind: "local_models",
        outcome: "refused",
        action: "load",
        model_id: "qwen3-4b:Q4_K_M",
        refusal: { code: "LOAD_NO_ROOM", detail: "not enough free memory" },
      }),
    );
    await expect(refusedPromise).rejects.toMatchObject({
      name: "LocalModelUnavailableError",
      failure: { code: "local_model_unavailable", runtime_type: "pi" },
    });

    await pushState(7, "loading");
    await expect(
      gateway.ensureLocalModelLoaded({
        computerId: target.computerId,
        piModel,
        signal: new AbortController().signal,
        waitTimeoutMs: 20,
      }),
    ).rejects.toBeInstanceOf(LocalModelUnavailableError);

    const disconnectWait = gateway.ensureLocalModelLoaded({
      computerId: target.computerId,
      piModel,
      signal: new AbortController().signal,
      waitTimeoutMs: 5_000,
    });
    connection.disconnect();
    await expect(disconnectWait).rejects.toBeInstanceOf(
      LocalComputerOfflineError,
    );
  });

  it("ensureLocalModelLoaded retries downloaded failed models and settles on newer revisions", async () => {
    const { gateway, connection, command } = await connect();
    const piModel = "localmodels-library/qwen3-4b";
    const pushState = (
      revision: number,
      state: "idle" | "loading" | "loaded" | "failed",
      errorCode?:
        | "LOAD_NO_ROOM"
        | "MEMORY_INSUFFICIENT"
        | "HEALTH_CHECK_FAILED"
        | "OUT_OF_MEMORY",
    ) =>
      connection.receive({
        type: "runner.local_models",
        protocol_version: "2",
        runner_id: target.computerId,
        sent_at: new Date().toISOString(),
        revision,
        local_models: {
          ...snapshot("0.70.0"),
          models: [
            {
              ...snapshot("0.70.0").models[0]!,
              pi_model: piModel,
              context_tokens: 131_072,
              state,
              ...(errorCode ? { error: { code: errorCode } } : {}),
              ...(state === "loaded"
                ? {
                    effective_posture: {
                      context_tokens: 16_384,
                      slots: 1,
                    },
                  }
                : {}),
            },
          ],
        },
      });

    // Retry LOAD_NO_ROOM: ignore stale failed snapshot at startRevision until newer revisions arrive.
    await pushState(1, "failed", "LOAD_NO_ROOM");
    const onLoading = vi.fn();
    const retryLoaded = gateway.ensureLocalModelLoaded({
      computerId: target.computerId,
      piModel,
      signal: new AbortController().signal,
      onLoading,
    });
    expect(onLoading).toHaveBeenCalledOnce();
    const cmd1 = await command();
    await connection.receive(
      parseDaemonToAgentEnvelope({
        ...identityOf(cmd1),
        type: "executed",
        kind: "local_models",
        outcome: "accepted",
        action: "load",
        model_id: "qwen3-4b:Q4_K_M",
      }),
    );
    await Promise.resolve();
    await pushState(2, "loading");
    await pushState(3, "loaded");
    await expect(retryLoaded).resolves.toBe(true);

    // Retry HEALTH_CHECK_FAILED: unload resets to idle before loading starts.
    await pushState(4, "failed", "HEALTH_CHECK_FAILED");
    const healthRetry = gateway.ensureLocalModelLoaded({
      computerId: target.computerId,
      piModel,
      signal: new AbortController().signal,
    });
    const cmd2 = await command();
    await connection.receive(
      parseDaemonToAgentEnvelope({
        ...identityOf(cmd2),
        type: "executed",
        kind: "local_models",
        outcome: "accepted",
        action: "load",
        model_id: "qwen3-4b:Q4_K_M",
      }),
    );
    await pushState(5, "idle");
    await pushState(6, "loading");
    await pushState(7, "loaded");
    await expect(healthRetry).resolves.toBe(true);

    // Fail once a newer revision reports failed after loading started.
    await pushState(8, "failed", "MEMORY_INSUFFICIENT");
    const retryFailed = gateway.ensureLocalModelLoaded({
      computerId: target.computerId,
      piModel,
      signal: new AbortController().signal,
    });
    const cmd3 = await command();
    await connection.receive(
      parseDaemonToAgentEnvelope({
        ...identityOf(cmd3),
        type: "executed",
        kind: "local_models",
        outcome: "accepted",
        action: "load",
        model_id: "qwen3-4b:Q4_K_M",
      }),
    );
    await pushState(9, "loading");
    await pushState(10, "failed", "OUT_OF_MEMORY");
    await expect(retryFailed).rejects.toMatchObject({
      name: "LocalModelUnavailableError",
      message: expect.stringContaining("OUT_OF_MEMORY"),
    });

    // Fail if a newer revision reports failed directly without an intermediate loading snapshot.
    await pushState(11, "failed", "LOAD_NO_ROOM");
    const directFailed = gateway.ensureLocalModelLoaded({
      computerId: target.computerId,
      piModel,
      signal: new AbortController().signal,
    });
    const cmd4 = await command();
    await connection.receive(
      parseDaemonToAgentEnvelope({
        ...identityOf(cmd4),
        type: "executed",
        kind: "local_models",
        outcome: "accepted",
        action: "load",
        model_id: "qwen3-4b:Q4_K_M",
      }),
    );
    await pushState(12, "failed", "MEMORY_INSUFFICIENT");
    await expect(directFailed).rejects.toMatchObject({
      name: "LocalModelUnavailableError",
      message: expect.stringContaining("MEMORY_INSUFFICIENT"),
    });

    // Unrelated snapshot revision bumps carrying the same unchanged failed row
    // before loading starts must not prematurely abort the retry.
    await pushState(13, "failed", "LOAD_NO_ROOM");
    const unrelatedBumpRetry = gateway.ensureLocalModelLoaded({
      computerId: target.computerId,
      piModel,
      signal: new AbortController().signal,
    });
    const cmd5 = await command();
    await pushState(14, "failed", "LOAD_NO_ROOM");
    await connection.receive(
      parseDaemonToAgentEnvelope({
        ...identityOf(cmd5),
        type: "executed",
        kind: "local_models",
        outcome: "accepted",
        action: "load",
        model_id: "qwen3-4b:Q4_K_M",
      }),
    );
    await pushState(15, "failed", "LOAD_NO_ROOM");
    await pushState(16, "loading");
    await pushState(17, "loaded");
    await expect(unrelatedBumpRetry).resolves.toBe(true);
  });

  it("ensureLocalModelLoaded rejects on disconnect race and clears pending loads on reconnect", async () => {
    const first = await connect();
    const piModel = "localmodels-library/qwen3-4b";
    const pushState = (
      conn: RunnerGatewayConnection,
      revision: number,
      state: "idle" | "loading" | "loaded",
    ) =>
      conn.receive({
        type: "runner.local_models",
        protocol_version: "2",
        runner_id: target.computerId,
        sent_at: new Date().toISOString(),
        revision,
        local_models: {
          ...snapshot("0.70.0"),
          models: [
            {
              ...snapshot("0.70.0").models[0]!,
              pi_model: piModel,
              state,
            },
          ],
        },
      });

    await pushState(first.connection, 1, "idle");
    const firstWait = first.gateway.ensureLocalModelLoaded({
      computerId: target.computerId,
      piModel,
      signal: new AbortController().signal,
      waitTimeoutMs: 10_000,
    });
    const firstCmd = await first.command();
    await first.connection.receive(
      parseDaemonToAgentEnvelope({
        ...identityOf(firstCmd),
        type: "executed",
        kind: "local_models",
        outcome: "accepted",
        action: "load",
        model_id: "qwen3-4b:Q4_K_M",
      }),
    );
    // Wake snapshot waiters with loading, then disconnect immediately before the next wait registers.
    await pushState(first.connection, 2, "loading");
    first.connection.disconnect();
    await expect(firstWait).rejects.toBeInstanceOf(LocalComputerOfflineError);

    // Reconnect on the same gateway with a new connectionEpoch; must not reuse dead pendingLoads.
    const sent2: AgentToDaemonEnvelope[] = [];
    const secondConnection = await first.gateway.acceptConnection(
      {
        runnerId: target.computerId,
        credentialGeneration: 0,
        tenantOwners: [
          { tenantId: target.tenantId, ownerActorId: target.ownerActorId },
        ],
      },
      {
        type: "runner.hello",
        platform: "linux",
        protocol_version: "2",
        daemon_version: "dev",
        ...currentRunnerIdentity(),
        capabilities: [...CURRENT_RUNNER_CAPABILITIES],
        runner_id: target.computerId,
        display_name: "Studio",
        connection_nonce: "nonce-2",
        sent_at: new Date().toISOString(),
        runtimes: ["pi"],
        runtime_diagnostics: runtimeDiagnostics({ ready: ["pi"] }),
        workspace_grants: [],
        agent_runners: [],
        active_operations: [],
      },
      {
        send: vi.fn(async (envelope: AgentToDaemonEnvelope) => {
          sent2.push(envelope);
        }),
        close: vi.fn(),
      },
    );
    connections.push(secondConnection);
    await pushState(secondConnection, 1, "idle");

    const secondWait = first.gateway.ensureLocalModelLoaded({
      computerId: target.computerId,
      piModel,
      signal: new AbortController().signal,
    });
    await vi.waitFor(() =>
      expect(sent2.filter(isLocalModelsCommand)).toHaveLength(1),
    );
    const secondCmd = sent2.find(isLocalModelsCommand)!;
    await secondConnection.receive(
      parseDaemonToAgentEnvelope({
        ...identityOf(secondCmd),
        type: "executed",
        kind: "local_models",
        outcome: "accepted",
        action: "load",
        model_id: "qwen3-4b:Q4_K_M",
      }),
    );
    await pushState(secondConnection, 2, "loaded");
    await expect(secondWait).resolves.toBe(true);
  });

  it("ensureLocalModelLoaded awaits snapshots after action ack timeout and allows 10m loads", async () => {
    vi.useFakeTimers();
    try {
      const { gateway, connection, sent } = await connect(
        undefined,
        "dev",
        true,
        1_000_000,
      );
      const piModel = "localmodels-library/qwen3-4b";
      const pushState = (
        revision: number,
        state: "idle" | "loading" | "loaded",
      ) =>
        connection.receive({
          type: "runner.local_models",
          protocol_version: "2",
          runner_id: target.computerId,
          sent_at: new Date().toISOString(),
          revision,
          local_models: {
            ...snapshot("0.70.0"),
            models: [
              {
                ...snapshot("0.70.0").models[0]!,
                pi_model: piModel,
                state,
              },
            ],
          },
        });

      await pushState(1, "idle");
      const slowLoad = gateway.ensureLocalModelLoaded({
        computerId: target.computerId,
        piModel,
        signal: new AbortController().signal,
      });
      await vi.waitFor(() =>
        expect(sent.filter(isLocalModelsCommand)).toHaveLength(1),
      );
      // Action ack times out at 30s (e.g. reset unload during startLoad), must keep waiting for snapshots.
      await vi.advanceTimersByTimeAsync(30_000);
      await vi.advanceTimersByTimeAsync(5_000);
      await pushState(2, "loading");
      // Load + concurrency probe exceeds 120s but finishes within 10m.
      await vi.advanceTimersByTimeAsync(180_000);
      await pushState(3, "loaded");
      await expect(slowLoad).resolves.toBe(true);

      // If no loading/loaded snapshot arrives within the unconfirmed grace window, fail cleanly.
      await pushState(4, "idle");
      const lostLoad = gateway.ensureLocalModelLoaded({
        computerId: target.computerId,
        piModel,
        signal: new AbortController().signal,
      });
      const lostRejection = expect(lostLoad).rejects.toMatchObject({
        name: "LocalModelUnavailableError",
        message: "Local model load request timed out",
      });
      await vi.advanceTimersByTimeAsync(30_000);
      await vi.advanceTimersByTimeAsync(90_000);
      await lostRejection;

      // Slow reset unload from HEALTH_CHECK_FAILED must survive past the 2-minute
      // normal unconfirmed timeout and succeed when loading starts before the
      // reset-unload grace expires.
      const pushHealthFailed = (revision: number) =>
        connection.receive({
          type: "runner.local_models",
          protocol_version: "2",
          runner_id: target.computerId,
          sent_at: new Date().toISOString(),
          revision,
          local_models: {
            ...snapshot("0.70.0"),
            models: [
              {
                ...snapshot("0.70.0").models[0]!,
                pi_model: piModel,
                state: "failed",
                error: { code: "HEALTH_CHECK_FAILED" },
              },
            ],
          },
        });
      await pushHealthFailed(5);
      const slowResetLoad = gateway.ensureLocalModelLoaded({
        computerId: target.computerId,
        piModel,
        signal: new AbortController().signal,
      });
      await vi.waitFor(() =>
        expect(sent.filter(isLocalModelsCommand)).toHaveLength(3),
      );
      await vi.advanceTimersByTimeAsync(30_000);
      await vi.advanceTimersByTimeAsync(180_000);
      await pushHealthFailed(6);
      await vi.advanceTimersByTimeAsync(30_000);
      await pushState(7, "loading");
      await vi.advanceTimersByTimeAsync(90_000);
      await pushState(8, "loaded");
      await expect(slowResetLoad).resolves.toBe(true);

      // Once slow reset unload reaches idle after ack timeout without starting
      // loading, fail cleanly after the unconfirmed grace window.
      await pushHealthFailed(9);
      const stalledAfterReset = gateway.ensureLocalModelLoaded({
        computerId: target.computerId,
        piModel,
        signal: new AbortController().signal,
      });
      const stalledRejection = expect(stalledAfterReset).rejects.toMatchObject({
        name: "LocalModelUnavailableError",
        message: "Local model load request timed out",
      });
      await vi.waitFor(() =>
        expect(sent.filter(isLocalModelsCommand)).toHaveLength(4),
      );
      await vi.advanceTimersByTimeAsync(30_000);
      await vi.advanceTimersByTimeAsync(150_000);
      await pushState(10, "idle");
      await vi.advanceTimersByTimeAsync(90_000);
      await stalledRejection;

      // If slow reset unload itself fails or never leaves failed (HEALTH_CHECK_FAILED),
      // fail cleanly at the bounded reset-unload grace instead of waiting 10 minutes.
      await pushHealthFailed(11);
      const stalledHealthReset = gateway.ensureLocalModelLoaded({
        computerId: target.computerId,
        piModel,
        signal: new AbortController().signal,
      });
      const stalledHealthRejection = expect(
        stalledHealthReset,
      ).rejects.toMatchObject({
        name: "LocalModelUnavailableError",
        message: "Local model load request timed out",
      });
      await vi.waitFor(() =>
        expect(sent.filter(isLocalModelsCommand)).toHaveLength(5),
      );
      await vi.advanceTimersByTimeAsync(30_000);
      await pushHealthFailed(12);
      await vi.advanceTimersByTimeAsync(4 * 60_000);
      await stalledHealthRejection;
    } finally {
      vi.useRealTimers();
    }
  });

  it("ensureLocalModelLoaded matches normalized direct-Pi and legacy-prefixed pi_model IDs", async () => {
    const directPiModel = "localmodels-lib-qwen3-4b/Qwen3-4B";
    const { gateway, connection, sent } = await connect(undefined, "0.70.0");
    const pushState = (
      revision: number,
      state: "idle" | "loading" | "loaded",
    ) =>
      connection.receive({
        type: "runner.local_models",
        protocol_version: "2",
        runner_id: target.computerId,
        sent_at: new Date().toISOString(),
        revision,
        local_models: {
          ...snapshot("0.70.0"),
          models: [
            {
              ...snapshot("0.70.0").models[0]!,
              pi_model: directPiModel,
              state,
            },
          ],
        },
      });
    await pushState(1, "idle");

    const loadPromise = gateway.ensureLocalModelLoaded({
      computerId: target.computerId,
      piModel: `localmodels-library/${directPiModel}`,
      signal: new AbortController().signal,
    });
    await vi.waitFor(() =>
      expect(sent.filter(isLocalModelsCommand)).toHaveLength(1),
    );
    const loadCmd = sent.filter(isLocalModelsCommand)[0]!;
    await connection.receive(
      parseDaemonToAgentEnvelope({
        ...identityOf(loadCmd),
        type: "executed",
        kind: "local_models",
        outcome: "accepted",
        action: "load",
        model_id: "qwen3-4b:Q4_K_M",
      }),
    );
    await pushState(2, "loading");
    await pushState(3, "loaded");
    await expect(loadPromise).resolves.toBe(true);
  });

  it("relays upgrade_engine with defer_until_idle and force_terminate to 0.76.0+ Computers and accepts engine_update snapshots", async () => {
    const { gateway, connection, command, computerRegistry } = await connect(
      undefined,
      "0.76.0",
    );
    await connection.receive({
      type: "runner.local_models",
      protocol_version: "2",
      runner_id: target.computerId,
      sent_at: new Date().toISOString(),
      revision: 1,
      local_models: {
        ...snapshot("0.2.0"),
        models: [
          {
            ...snapshot("0.2.0").models[0]!,
            state: "loaded",
            engine: "polystrata",
            engine_label: "PolyStrata 0.2.19-poly.1 · CUDA",
            engine_update: {
              available: true,
              upgradeable: true,
              installed_version: "0.2.19-poly.1",
              target_version: "0.2.20-poly.1",
              download_bytes: 120_000_000,
              reuses_weights: true,
              requires_restart: true,
              upgrade_state: "waiting_for_idle",
              deferred: true,
            },
          },
        ],
      },
    });
    await vi.waitFor(() =>
      expect(
        computerRegistry.localModels(target.computerId)[0]?.models[0]
          ?.engine_update?.upgrade_state,
      ).toBe("waiting_for_idle"),
    );

    const pending = gateway.actOnLocalModels({
      ...target,
      action: "upgrade_engine",
      modelId: "qwen3-4b:Q4_K_M",
      deferUntilIdle: true,
      expiresAt: inSeconds(30),
    });
    const sentCmd = await command();
    expect(sentCmd).toMatchObject({
      type: "execute",
      kind: "local_models",
      action: "upgrade_engine",
      model_id: "qwen3-4b:Q4_K_M",
      defer_until_idle: true,
    });
    await connection.receive(
      parseDaemonToAgentEnvelope({
        ...identityOf(sentCmd),
        type: "executed",
        kind: "local_models",
        outcome: "accepted",
        action: "upgrade_engine",
        model_id: "qwen3-4b:Q4_K_M",
      }),
    );
    await expect(pending).resolves.toEqual({ outcome: "accepted" });

    const pendingForce = gateway.actOnLocalModels({
      ...target,
      action: "upgrade_engine",
      modelId: "qwen3-4b:Q4_K_M",
      forceTerminate: true,
      expiresAt: inSeconds(30),
    });
    const forceCmd = await command();
    expect(forceCmd).toMatchObject({
      action: "upgrade_engine",
      model_id: "qwen3-4b:Q4_K_M",
      force_terminate: true,
    });
    await connection.receive(
      parseDaemonToAgentEnvelope({
        ...identityOf(forceCmd),
        type: "executed",
        kind: "local_models",
        outcome: "refused",
        action: "upgrade_engine",
        model_id: "qwen3-4b:Q4_K_M",
        refusal: { code: "MODEL_BUSY", detail: "active lease" },
      }),
    );
    await expect(pendingForce).resolves.toEqual({
      outcome: "refused",
      refusal: { code: "MODEL_BUSY", detail: "active lease" },
    });
  });

  it("refuses upgrade_engine with ENGINE_UPGRADE_UNSUPPORTED before sending to Computers older than 0.76.0", async () => {
    const { gateway, report, sent } = await connect(undefined, "0.75.0");
    await report(1);
    const ack = await gateway.actOnLocalModels({
      ...target,
      action: "upgrade_engine",
      modelId: "qwen3-4b:Q4_K_M",
      expiresAt: inSeconds(30),
    });
    expect(ack).toEqual({
      outcome: "refused",
      refusal: {
        code: "ENGINE_UPGRADE_UNSUPPORTED",
        detail:
          "Local Computer must be updated before upgrading inference engines in place",
      },
    });
    expect(sent.filter(isLocalModelsCommand)).toHaveLength(0);
  });
});

describe("Runner Gateway local models PolyStrata Layer-1 warm-up hold", () => {
  const piModel = "localmodels-lib-qwen3-4b/Qwen3-4B";

  const setupConstrainedPi = async (
    poolGiB = 16,
    engine: LocalModelsSnapshot["models"][number]["engine"] = "polystrata",
    options: { readonly includePiModelInHello?: boolean } = {},
  ) => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 120_000,
      createId: sequenceIds(),
    });
    const peer = new RecordingPeer();
    const [codexDiag, claudeDiag, piDiag, antigravityDiag] = runtimeDiagnostics(
      {
        ready: ["pi"],
        link: "api",
      },
    );
    const piCatalogModel: NonNullable<RuntimeDiagnostic["models"]>[number] = {
      id: piModel,
      label: "Qwen3 4B",
      allowed_reasoning_effort: ["low"],
      link: "api",
      is_default: true,
      concurrency: 2,
    };
    const makeDiagnostics = (
      models: NonNullable<RuntimeDiagnostic["models"]>,
    ): RuntimeDiagnostics => [
      codexDiag,
      claudeDiag,
      {
        ...piDiag,
        models,
      },
      antigravityDiag,
    ];
    const includePiModelInHello = options.includePiModelInHello ?? true;
    const diagnostics = makeDiagnostics(
      includePiModelInHello ? [piCatalogModel] : [],
    );
    const helloFrame = {
      ...contextHello(),
      daemon_version: "0.78.0",
      runtimes: ["pi"] as ("codex" | "claude" | "pi" | "antigravity")[],
      runtime_diagnostics: diagnostics,
    };
    const connection = includePiModelInHello
      ? await acceptReadyConnection(
          gateway,
          peer,
          helloFrame,
          defaultAgentPlacement({
            workspaceGrantId: "grant-owner",
            runtime: { type: "pi", model: piModel },
          }),
        )
      : await gateway.acceptConnection(
          authenticatedPrincipal(),
          helloFrame,
          peer,
        );
    connections.push(connection);

    const context = localContextViewIdentity();
    const sendRuntimeDiagnostics = (
      revision: number,
      models: NonNullable<RuntimeDiagnostic["models"]> = [piCatalogModel],
    ) =>
      connection.receive({
        type: "runner.runtime_diagnostics",
        protocol_version: "2",
        runner_id: "runner-local",
        sent_at: "2026-12-15T06:00:10.000Z",
        revision,
        runtime_diagnostics: makeDiagnostics(models),
      });

    const sendLocalModels = (
      revision: number,
      overrides: {
        readonly state: "loading" | "loaded" | "idle";
        readonly concurrency_probing?: boolean;
        readonly engine?: LocalModelsSnapshot["models"][number]["engine"];
        readonly base_url?: string;
        readonly pi_model?: string;
      },
    ) =>
      connection.receive({
        type: "runner.local_models",
        protocol_version: "2",
        runner_id: "runner-local",
        sent_at: "2026-12-15T06:00:00.000Z",
        revision,
        local_models: {
          available: true,
          observed_at: "2026-12-15T06:00:00.000Z",
          tool_version: "0.9.0",
          pools: [
            {
              id: "unified",
              kind: "unified",
              total_bytes: poolGiB * 1024 ** 3,
              used_bytes: 6 * 1024 ** 3,
              holders: [],
            },
          ],
          models: [
            {
              id: "qwen3-4b:Q4_K_M",
              name: "Qwen3 4B",
              description: "",
              quant: "Q4_K_M",
              vision: false,
              fit: "unified",
              pool: "unified",
              state: overrides.state,
              pi_model: overrides.pi_model ?? piModel,
              engine: overrides.engine ?? engine,
              concurrency: 2,
              ...(overrides.concurrency_probing !== undefined
                ? { concurrency_probing: overrides.concurrency_probing }
                : {}),
              ...(overrides.base_url !== undefined
                ? { endpoint: { base_url: overrides.base_url } }
                : {}),
              download_bytes: 1,
              memory_bytes: 1,
              context_tokens: 32_768,
              recommended: true,
              availability: { downloadable: true },
            },
          ],
        },
      });

    const invoke = (kind: "agent_memory" | "approval", key: string) =>
      gateway.invokeModel("runner-local", {
        tenantId: context.tenantId,
        ownerActorId: "actor-alice",
        agentId: context.agentId,
        runtimeType: "pi",
        model: piModel,
        mode: "structured",
        instructions: "extract",
        input: "facts",
        outputSchema: { type: "object" },
        reasoningEffort: "low",
        timeoutMs: 60_000,
        queue: {
          kind,
          key,
          priority: modelCallPolicies[kind].priority,
        },
        signal: new AbortController().signal,
      });

    const sentModelInvokes = () =>
      peer.sent.filter(
        (envelope) =>
          envelope.type === "execute" && envelope.kind === "model_invoke",
      );

    const completeInvoke = (
      command: Extract<
        AgentToDaemonEnvelope,
        { type: "execute"; kind: "model_invoke" }
      >,
      outcome: "completed" | "canceled" = "completed",
    ) =>
      connection.receive({
        type: "executed",
        kind: "model_invoke",
        command_id: command.command_id,
        runner_id: "runner-local",
        invoke_id: command.invoke_id,
        outcome,
        ...(outcome === "completed" ? { text: "{}" } : {}),
        duration_ms: 100,
      });

    return {
      gateway,
      peer,
      connection,
      context,
      sendLocalModels,
      sendRuntimeDiagnostics,
      invoke,
      sentModelInvokes,
      completeInvoke,
    };
  };

  it("holds background agent_memory for 45s on initial loaded PolyStrata snapshot while admitting interactive approval immediately", async (testContext) => {
    vi.useFakeTimers();
    testContext.onTestFinished(() => {
      vi.useRealTimers();
    });
    const { sendLocalModels, invoke, sentModelInvokes, completeInvoke } =
      await setupConstrainedPi(16, "polystrata");

    await sendLocalModels(1, {
      state: "loaded",
      base_url: "http://127.0.0.1:41001",
    });

    const bg = invoke("agent_memory", "am-1");
    await vi.advanceTimersByTimeAsync(0);
    expect(sentModelInvokes()).toHaveLength(0);

    // Interactive approval admits immediately during the warm-up hold.
    const approval = invoke("approval", "approval-1");
    await vi.advanceTimersByTimeAsync(0);
    expect(sentModelInvokes()).toHaveLength(1);
    const approvalCmd = sentModelInvokes()[0]!;
    await completeInvoke(approvalCmd, "completed");
    await expect(approval).resolves.toMatchObject({ outcome: "completed" });

    await vi.advanceTimersByTimeAsync(CONSTRAINED_LOCAL_WARMUP_HOLD_MS - 1);
    expect(sentModelInvokes()).toHaveLength(1);

    await vi.advanceTimersByTimeAsync(1);
    expect(sentModelInvokes()).toHaveLength(2);
    await completeInvoke(sentModelInvokes()[1]!, "completed");
    await expect(bg).resolves.toMatchObject({ outcome: "completed" });
  });

  it("yields active background calls and holds queued ones on loading/probing -> loaded transition without cancelling active Runs", async (testContext) => {
    vi.useFakeTimers();
    testContext.onTestFinished(() => {
      vi.useRealTimers();
    });
    const {
      gateway,
      peer,
      connection,
      context,
      sendLocalModels,
      invoke,
      sentModelInvokes,
      completeInvoke,
    } = await setupConstrainedPi(16, "strata");

    await sendLocalModels(1, {
      state: "loading",
      concurrency_probing: true,
    });

    // Background call starts while model is still probing (unconstrained locality until loaded).
    const activeBg = invoke("agent_memory", "am-active");
    await vi.advanceTimersByTimeAsync(0);
    expect(sentModelInvokes()).toHaveLength(1);
    const activeBgCmd = sentModelInvokes()[0]!;

    // A second background call queues behind the 1-slot soft limit.
    const queuedBg = invoke("agent_memory", "am-queued");
    await vi.advanceTimersByTimeAsync(0);
    expect(sentModelInvokes()).toHaveLength(1);

    // A running Agent Run Operation is also active on the second slot.
    const baseRun = contextRunTarget(context, []);
    const activeOp = await gateway.startOperation({
      ...baseRun,
      runKind: "task",
      request: {
        ...baseRun.request,
        runtime: { type: "pi", model: piModel },
        session: {
          provider: "pi",
          sessionId: "22345678-1234-4234-8234-123456789012",
          lingerMaterialized: true,
        },
      },
    });
    const opStart = peer.sent.find(
      (envelope) => envelope.type === "operation.start",
    );
    if (opStart?.type !== "operation.start") {
      throw new Error("Expected operation.start");
    }
    await connection.receive(
      event(opStart, 1, {
        type: "operation.accepted",
        command_id: opStart.command_id,
        runner_pid: 200,
      }),
    );
    await connection.receive(
      event(opStart, 2, {
        type: "operation.event",
        event: {
          type: "run.started",
          turn_id: "turn-1",
          session: {
            provider: "pi",
            sessionId: "22345678-1234-4234-8234-123456789012",
            lingerMaterialized: true,
          },
        },
      }),
    );
    await connection.receive(
      event(opStart, 3, {
        type: "operation.event",
        event: {
          type: "message.delta",
          message_id: "m1",
          delta: "working",
        },
      }),
    );

    // Transitioning to loaded triggers scheduler_yield for the active background call
    // and holds queuedBg for 45s without cancelling the running Operation.
    await sendLocalModels(2, {
      state: "loaded",
      concurrency_probing: false,
      base_url: "http://127.0.0.1:41001",
    });
    await vi.advanceTimersByTimeAsync(0);

    expect(
      peer.sent.some(
        (envelope) =>
          envelope.type === "cancel" &&
          envelope.target === "model_invoke" &&
          envelope.invoke_id === activeBgCmd.invoke_id &&
          envelope.reason === "scheduler_yield",
      ),
    ).toBe(true);
    expect(
      peer.sent.some(
        (envelope) =>
          envelope.type === "cancel" && envelope.target === "operation",
      ),
    ).toBe(false);

    const yieldedResult = expect(activeBg).rejects.toThrow(
      RunnerModelInvokeYieldedError,
    );
    await completeInvoke(activeBgCmd, "canceled");
    await yieldedResult;

    await connection.receive(
      event(opStart, 4, {
        type: "operation.completed",
        result: {
          type: "run",
          final_response: "working",
          session: {
            provider: "pi",
            sessionId: "22345678-1234-4234-8234-123456789012",
            lingerMaterialized: true,
          },
        },
      }),
    );
    await activeOp.result;

    // Queued background call remains blocked until the 45s warm-up hold expires.
    await vi.advanceTimersByTimeAsync(CONSTRAINED_LOCAL_WARMUP_HOLD_MS - 1);
    expect(sentModelInvokes()).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(sentModelInvokes()).toHaveLength(2);
    await completeInvoke(sentModelInvokes()[1]!, "completed");
    await expect(queuedBg).resolves.toMatchObject({ outcome: "completed" });
  });

  it("does not re-arm the hold or yield background calls on repeated already-loaded or stale snapshots", async (testContext) => {
    vi.useFakeTimers();
    testContext.onTestFinished(() => {
      vi.useRealTimers();
    });
    const { peer, sendLocalModels, invoke, sentModelInvokes, completeInvoke } =
      await setupConstrainedPi(16, "polystrata");

    await sendLocalModels(2, {
      state: "loaded",
      base_url: "http://127.0.0.1:41001",
    });
    // Let the initial 45s warm-up hold expire.
    await vi.advanceTimersByTimeAsync(CONSTRAINED_LOCAL_WARMUP_HOLD_MS);

    const runningBg = invoke("agent_memory", "am-running");
    await vi.advanceTimersByTimeAsync(0);
    expect(sentModelInvokes()).toHaveLength(1);
    const runningCmd = sentModelInvokes()[0]!;

    // Repeated snapshot for the same already-loaded model must NOT yield or re-arm the hold.
    await sendLocalModels(3, {
      state: "loaded",
      base_url: "http://127.0.0.1:41001",
    });
    // Stale revision must also be ignored.
    await sendLocalModels(1, {
      state: "loaded",
      base_url: "http://127.0.0.1:49999",
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(
      peer.sent.some(
        (envelope) =>
          envelope.type === "cancel" && envelope.target === "model_invoke",
      ),
    ).toBe(false);

    await completeInvoke(runningCmd, "completed");
    await expect(runningBg).resolves.toMatchObject({ outcome: "completed" });

    // A new background call admits immediately (no re-armed hold).
    const immediateBg = invoke("agent_memory", "am-immediate");
    await vi.advanceTimersByTimeAsync(0);
    expect(sentModelInvokes()).toHaveLength(2);
    await completeInvoke(sentModelInvokes()[1]!, "completed");
    await expect(immediateBg).resolves.toMatchObject({ outcome: "completed" });
  });

  it.for([
    {
      label: "non-PolyStrata engine (llama.cpp)",
      poolGiB: 16,
      engine: "llama.cpp" as const,
    },
    {
      label: "unconstrained 32 GiB PolyStrata host",
      poolGiB: 32,
      engine: "polystrata" as const,
    },
  ])(
    "is a complete no-op for $label",
    async ({ poolGiB, engine }, testContext) => {
      vi.useFakeTimers();
      testContext.onTestFinished(() => {
        vi.useRealTimers();
      });
      const {
        peer,
        sendLocalModels,
        invoke,
        sentModelInvokes,
        completeInvoke,
      } = await setupConstrainedPi(poolGiB, engine);

      await sendLocalModels(1, {
        state: "loading",
        concurrency_probing: true,
      });
      const activeBg = invoke("agent_memory", "am-active");
      await vi.advanceTimersByTimeAsync(0);
      expect(sentModelInvokes()).toHaveLength(1);

      await sendLocalModels(2, {
        state: "loaded",
        concurrency_probing: false,
        base_url: "http://127.0.0.1:41001",
      });
      await vi.advanceTimersByTimeAsync(0);
      expect(
        peer.sent.some(
          (envelope) =>
            envelope.type === "cancel" && envelope.target === "model_invoke",
        ),
      ).toBe(false);
      await completeInvoke(sentModelInvokes()[0]!, "completed");
      await expect(activeBg).resolves.toMatchObject({ outcome: "completed" });

      const nextBg = invoke("agent_memory", "am-noop");
      await vi.advanceTimersByTimeAsync(0);
      expect(sentModelInvokes()).toHaveLength(2);
      await completeInvoke(sentModelInvokes()[1]!, "completed");
      await expect(nextBg).resolves.toMatchObject({ outcome: "completed" });
    },
  );

  it("preserves the 45s warm-up hold across legacy localmodels-library prefixes arriving before runtime_diagnostics", async (testContext) => {
    vi.useFakeTimers();
    testContext.onTestFinished(() => {
      vi.useRealTimers();
    });
    const {
      sendLocalModels,
      sendRuntimeDiagnostics,
      invoke,
      sentModelInvokes,
      completeInvoke,
    } = await setupConstrainedPi(16, "polystrata", {
      includePiModelInHello: false,
    });

    // runner.local_models arrives with a legacy prefixed and whitespace-padded pi_model
    // before runner.runtime_diagnostics registers the model in catalog.pi.
    await sendLocalModels(1, {
      state: "loaded",
      pi_model: ` localmodels-library/${piModel} `,
      base_url: "http://127.0.0.1:41001",
    });

    const bg = invoke("agent_memory", "am-legacy");
    await vi.advanceTimersByTimeAsync(0);
    expect(sentModelInvokes()).toHaveLength(0);

    // Registering a legacy alias and then switching to the canonical ID in
    // runner.runtime_diagnostics must keep the hold intact.
    await vi.advanceTimersByTimeAsync(5_000);
    await sendRuntimeDiagnostics(2, [
      {
        id: `localmodels-library/${piModel}`,
        label: "Qwen3 4B",
        allowed_reasoning_effort: ["low"],
        link: "api",
        is_default: true,
        concurrency: 2,
      },
    ]);
    await vi.advanceTimersByTimeAsync(5_000);
    await sendRuntimeDiagnostics(3);
    await vi.advanceTimersByTimeAsync(0);
    expect(sentModelInvokes()).toHaveLength(0);

    // Canonicalizing pi_model in a follow-up local_models snapshot must neither clear nor re-arm the hold.
    await vi.advanceTimersByTimeAsync(10_000);
    await sendLocalModels(2, {
      state: "loaded",
      pi_model: piModel,
      base_url: "http://127.0.0.1:41001",
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(sentModelInvokes()).toHaveLength(0);

    await vi.advanceTimersByTimeAsync(
      CONSTRAINED_LOCAL_WARMUP_HOLD_MS - 20_000 - 1,
    );
    expect(sentModelInvokes()).toHaveLength(0);

    await vi.advanceTimersByTimeAsync(1);
    expect(sentModelInvokes()).toHaveLength(1);
    await completeInvoke(sentModelInvokes()[0]!, "completed");
    await expect(bg).resolves.toMatchObject({ outcome: "completed" });
  });

  it("invalidates the prior engine's warm cache and stale hold on endpoint.base_url restart while holding background work for 45s", async (testContext) => {
    vi.useFakeTimers();
    testContext.onTestFinished(() => {
      vi.useRealTimers();
    });
    const {
      gateway,
      peer,
      connection,
      context,
      sendLocalModels,
      invoke,
      sentModelInvokes,
      completeInvoke,
    } = await setupConstrainedPi(16, "polystrata");

    await sendLocalModels(1, {
      state: "loaded",
      base_url: "http://127.0.0.1:41001",
    });
    await vi.advanceTimersByTimeAsync(CONSTRAINED_LOCAL_WARMUP_HOLD_MS);

    // Complete an interactive chat Run on :41001 so ModelPlaces warms a 10-minute foreground place.
    const baseRun = contextRunTarget(context, []);
    const chatOp = await gateway.startOperation({
      ...baseRun,
      runKind: "chat",
      request: {
        ...baseRun.request,
        runtime: { type: "pi", model: piModel },
        session: {
          provider: "pi",
          sessionId: "32345678-1234-4234-8234-123456789012",
          lingerMaterialized: true,
        },
      },
    });
    const opStart = peer.sent.find(
      (envelope) => envelope.type === "operation.start",
    );
    if (opStart?.type !== "operation.start") {
      throw new Error("Expected operation.start");
    }
    await connection.receive(
      event(opStart, 1, {
        type: "operation.accepted",
        command_id: opStart.command_id,
        runner_pid: 201,
      }),
    );
    await connection.receive(
      event(opStart, 2, {
        type: "operation.completed",
        result: {
          type: "run",
          final_response: "done",
          session: {
            provider: "pi",
            sessionId: "32345678-1234-4234-8234-123456789012",
            lingerMaterialized: true,
          },
        },
      }),
    );
    await chatOp.result;

    // Arm a longer 60s cold-presence hold on :41001 before the engine restarts.
    gateway.prepareProvider(
      {
        tenantId: context.tenantId,
        agentId: context.agentId,
        runnerId: context.computerId,
        ownerActorId: "actor-alice",
        workspaceGrantId: context.workspaceGrantId,
        executionContextKey: context.executionContextKey,
        runtimeInstanceId: context.runtimeInstanceId,
      },
      {
        runtime: { type: "pi", model: piModel },
        sessionOptions: { thread_name: "Chat" },
        session: {
          provider: "pi",
          sessionId: "32345678-1234-4234-8234-123456789012",
          lingerMaterialized: true,
        },
        contextViewRef: { view_digest: context.viewDigest },
        coldPresence: true,
      },
    );

    const queuedBg = invoke("agent_memory", "am-restart");
    await vi.advanceTimersByTimeAsync(0);
    expect(sentModelInvokes()).toHaveLength(0);

    // Engine restarts onto :41002: queued background work must stay held during the fresh 45s
    // warm-up window, then run immediately at 45s (proving :41001's 60s hold and 10-minute warm
    // foreground place were both invalidated).
    await sendLocalModels(2, {
      state: "loaded",
      base_url: "http://127.0.0.1:41002",
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(sentModelInvokes()).toHaveLength(0);

    await vi.advanceTimersByTimeAsync(CONSTRAINED_LOCAL_WARMUP_HOLD_MS - 1);
    expect(sentModelInvokes()).toHaveLength(0);

    await vi.advanceTimersByTimeAsync(1);
    expect(sentModelInvokes()).toHaveLength(1);
    await completeInvoke(sentModelInvokes()[0]!, "completed");
    await expect(queuedBg).resolves.toMatchObject({ outcome: "completed" });
  });
});
