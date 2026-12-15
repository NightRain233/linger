import {
  createBuiltinAgentFeatures,
  type BuiltinAgentFeatures,
} from "../agent-features/builtin.js";
import type { FeatureContext } from "../agent-features/contracts.js";
import type { BuiltinFeatureHost } from "../agent-features/host-ports.js";
import type { ExecutionContextRef } from "../executor/context-ref.js";
import type { AgentLogger } from "../observability/agent-log.js";
import {
  COMPACT_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
  LOCAL_MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
  MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
  type InstructionTier,
} from "./instruction-tier.js";
import {
  isWindowsShellDialect,
  type ShellDialect,
} from "./environment-knowledge.js";
import {
  STATIC_PREFIX_END_MARKER,
  stripStaticPrefixSharedSlotMarker,
} from "./prefix-boundary.js";

export { COMPACT_INSTRUCTIONS_MAX_CONTEXT_WINDOW };

export interface StaticPrefixVariants {
  readonly full: string;
  readonly compact: string;
  readonly minimal: string;
}

export interface StaticPrefixBundle {
  readonly version: 1;
  readonly marker: string;
  readonly compact_max_context_tokens: number;
  readonly minimal_max_context_tokens: number;
  readonly local_minimal_max_context_tokens?: number;
  readonly prefixes: {
    readonly meta: StaticPrefixVariants;
    readonly alter_ego: StaticPrefixVariants;
  };
}

export interface RenderStaticPrefixBundleOptions {
  readonly connectedApps: boolean;
  readonly permissionReview: boolean;
  readonly shellDialect?: ShellDialect;
  /**
   * Whether to retain `STATIC_PREFIX_SHARED_SLOT_MARKER` in rendered prefixes.
   * Defaults to `true` for direct callers; `/static-prefixes/v1` sets `false`
   * unless the Daemon opts in via `shared_prefix_slot=1`.
   */
  readonly sharedPrefixSlot?: boolean;
}

const STATIC_WARMUP_SPONSOR = {
  actorId: "actor:warmup-sponsor",
  displayName: "Warmup Sponsor",
} as const;

const SILENT_LOGGER: AgentLogger = {
  log() {},
  child() {
    return SILENT_LOGGER;
  },
};

const STATIC_FEATURE_HOST: BuiltinFeatureHost = {
  trackBackground() {},
  timers: {
    set() {},
    clear() {},
  },
};

let cachedBuiltinFeatures: BuiltinAgentFeatures | undefined;

function getStaticBuiltinFeatures(): BuiltinAgentFeatures {
  cachedBuiltinFeatures ??= createBuiltinAgentFeatures({
    services: { logger: SILENT_LOGGER },
  });
  return cachedBuiltinFeatures;
}

function renderStaticPrefixVariant(
  contextKind: "meta" | "alter_ego",
  tier: InstructionTier,
  options: RenderStaticPrefixBundleOptions,
): string {
  const ref: ExecutionContextRef =
    contextKind === "meta"
      ? { kind: "meta", agentId: "agent-warmup", roomId: "room-warmup" }
      : { kind: "alter_ego", agentId: "agent-warmup", taskId: "task-warmup" };
  const context: FeatureContext = {
    ref,
    ...(contextKind === "meta" ? { roomKind: "direct" as const } : {}),
    configurationRevision: "warmup",
    runtime: undefined,
    identity: {
      actorId: "actor:warmup-agent",
      agentType: "anotherme",
      representedHuman: STATIC_WARMUP_SPONSOR,
      sponsor: STATIC_WARMUP_SPONSOR,
    },
    tenantId: "tenant-warmup",
    actorId: "actor:warmup-agent",
    agentName: "Warmup Agent",
    agent: { name: "Warmup Agent", instructions: "" },
    capabilities: options.permissionReview ? ["permissionReview"] : [],
    signal: new AbortController().signal,
    activeRunId: () => undefined,
    steer: async () => ({ status: "skipped", reason: "static prefix warmup" }),
    followUp: async () => ({
      status: "skipped",
      reason: "static prefix warmup",
    }),
  };

  const composed = getStaticBuiltinFeatures()
    .composeContext({ context, host: STATIC_FEATURE_HOST })
    .contextInstructions({
      connectedApps: options.connectedApps,
      connectedAppKeys: [],
      connectableAppKeys: [],
      instructionTier: tier,
      ...(isWindowsShellDialect(options.shellDialect)
        ? { shellDialect: options.shellDialect }
        : {}),
    });
  const delimiter = `\n\n${STATIC_PREFIX_END_MARKER}`;
  const markerIndex = composed?.indexOf(delimiter) ?? -1;
  if (!composed || markerIndex === -1) {
    throw new Error(
      `Expected ${STATIC_PREFIX_END_MARKER} in composed static prefix`,
    );
  }
  const prefix = composed.slice(0, markerIndex);
  return options.sharedPrefixSlot === false
    ? stripStaticPrefixSharedSlotMarker(prefix)
    : prefix;
}

/**
 * Renders the static system prompt prefixes shared across Agents on this
 * deployment so a Daemon can prefill and pin them right after a model loads.
 */
export function renderStaticPrefixBundle(
  options: RenderStaticPrefixBundleOptions,
): StaticPrefixBundle {
  return {
    version: 1,
    marker: STATIC_PREFIX_END_MARKER,
    compact_max_context_tokens: COMPACT_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
    minimal_max_context_tokens: MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
    local_minimal_max_context_tokens:
      LOCAL_MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
    prefixes: {
      meta: {
        full: renderStaticPrefixVariant("meta", "full", options),
        compact: renderStaticPrefixVariant("meta", "compact", options),
        minimal: renderStaticPrefixVariant("meta", "minimal", options),
      },
      alter_ego: {
        full: renderStaticPrefixVariant("alter_ego", "full", options),
        compact: renderStaticPrefixVariant("alter_ego", "compact", options),
        minimal: renderStaticPrefixVariant("alter_ego", "minimal", options),
      },
    },
  };
}
