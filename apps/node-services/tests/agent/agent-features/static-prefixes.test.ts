import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it, vi } from "vitest";

import {
  createBuiltinAgentFeatures,
  type BuiltinFeatureServices,
} from "../../../src/agent/agent-features/builtin.js";
import type { BuiltinFeatureHost } from "../../../src/agent/agent-features/host-ports.js";
import { createUserMemoryTracker } from "../../../src/agent/agent-features/user-memory/index.js";
import type { AgentLogger } from "../../../src/agent/observability/agent-log.js";
import {
  COMPACT_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
  LOCAL_MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
  MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
  STATIC_PREFIX_END_MARKER,
  type InstructionTier,
  type ShellDialect,
  renderStaticPrefixBundle,
} from "../../../src/agent/prompt/index.js";
import type { ExecutionContextRef } from "../../../src/agent/executor/context-ref.js";
import { makeTestFeatureContext } from "./fixtures.js";

const warmupSponsor = {
  actorId: "actor:warmup-sponsor",
  displayName: "Warmup Sponsor",
} as const;

interface PrefixCase {
  readonly contextKind: "meta" | "alter_ego";
  readonly tier: InstructionTier;
  readonly connectedApps: boolean;
  readonly permissionReview: boolean;
  readonly shellDialect: ShellDialect;
}

const cases: readonly PrefixCase[] = (["meta", "alter_ego"] as const).flatMap(
  (contextKind) =>
    (["full", "compact", "minimal"] as const).flatMap((tier) =>
      (["posix", "windows", "windows-pi"] as const).flatMap((shellDialect) =>
        [false, true].flatMap((connectedApps) =>
          [false, true].map((permissionReview) => ({
            contextKind,
            tier,
            connectedApps,
            permissionReview,
            shellDialect,
          })),
        ),
      ),
    ),
);

function createFullStubbedServices(): BuiltinFeatureServices {
  const logger: AgentLogger = { log: vi.fn(), child: () => logger };
  return {
    logger,
    runWakes: { registerTarget: vi.fn(() => ({ stop: vi.fn() })) },
    flashback: {
      client: {
        suggest: vi.fn(async () => ({ reason: "no_cue" as const })),
        record: vi.fn(async () => undefined),
      },
    },
    proactive: {
      client: {
        window: vi.fn(async () => undefined),
        finish: vi.fn(async () => true),
        queueWake: vi.fn(async () => undefined),
      },
    },
    taskProgress: {
      client: {
        read: vi.fn(async () => ({ live_foreground: false, tasks: [] })),
      },
    },
    roomReplyGuard: {
      readReplyStatus: vi.fn(async () => ({ replied: true })),
    },
    agentMemory: {
      agentMemory: {
        recordRun: vi.fn(async () => undefined),
        wake: vi.fn(async () => undefined),
      },
      agentMemoryProjection: {
        prepare: vi.fn(async () => ({ summary: "memory summary" })),
      },
    },
    contextRestart: {},
    resolveUserMemory: vi.fn(async () => ({
      version: 1,
      markdown: "# Memory",
    })),
    userMemories: createUserMemoryTracker(),
    replyRhythm: {
      settings: {
        activationRate: 1,
        enabled: true,
        maxMessageCount: 4,
        minMessageCount: 2,
        version: "v1",
      },
    },
  };
}

function createFullStubbedHost(): BuiltinFeatureHost {
  return {
    inbox: { takeUpQueuedInput: vi.fn() },
    trackBackground: vi.fn(),
    timers: { set: vi.fn(), clear: vi.fn() },
  };
}

function renderComposedStaticPrefix(entry: PrefixCase): string {
  const ref: ExecutionContextRef =
    entry.contextKind === "meta"
      ? { kind: "meta", agentId: "agent-warmup", roomId: "room-warmup" }
      : { kind: "alter_ego", agentId: "agent-warmup", taskId: "task-warmup" };
  const { context } = makeTestFeatureContext({
    ref,
    ...(entry.contextKind === "meta" ? { roomKind: "direct" as const } : {}),
    identity: {
      actorId: "actor:warmup-agent",
      agentType: "anotherme",
      sponsor: warmupSponsor,
      representedHuman: warmupSponsor,
    },
    agentName: "Warmup Agent",
    agent: { name: "Warmup Agent", instructions: "unused" },
    capabilities: entry.permissionReview ? ["permissionReview"] : [],
  });
  const composed = createBuiltinAgentFeatures({
    services: createFullStubbedServices(),
  })
    .composeContext({
      context,
      host: createFullStubbedHost(),
    })
    .contextInstructions({
      connectedApps: entry.connectedApps,
      connectedAppKeys: [],
      connectableAppKeys: [],
      instructionTier: entry.tier,
      ...(entry.shellDialect !== "posix"
        ? { shellDialect: entry.shellDialect }
        : {}),
    });
  if (!composed) {
    throw new Error("Expected composed context instructions");
  }
  const delimiter = `\n\n${STATIC_PREFIX_END_MARKER}`;
  const markerIndex = composed.indexOf(delimiter);
  if (markerIndex === -1) {
    throw new Error(
      "Expected STATIC_PREFIX_END_MARKER in composed instructions",
    );
  }
  return composed.slice(0, markerIndex);
}

const WARMUP_PLACEHOLDERS = [
  "Warmup Agent",
  "actor:warmup-agent",
  "Warmup Sponsor",
  "actor:warmup-sponsor",
  "room-warmup",
  "task-warmup",
  "agent-warmup",
  "tenant-warmup",
] as const;

describe("renderStaticPrefixBundle", () => {
  it("reports schema version, marker, and compact/minimal context thresholds", () => {
    const bundle = renderStaticPrefixBundle({
      connectedApps: true,
      permissionReview: true,
    });
    expect(bundle.version).toBe(1);
    expect(bundle.marker).toBe(STATIC_PREFIX_END_MARKER);
    expect(bundle.compact_max_context_tokens).toBe(
      COMPACT_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
    );
    expect(bundle.compact_max_context_tokens).toBe(128 * 1024);
    expect(bundle.minimal_max_context_tokens).toBe(
      MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
    );
    expect(bundle.minimal_max_context_tokens).toBe(32 * 1024);
    expect(bundle.local_minimal_max_context_tokens).toBe(
      LOCAL_MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
    );
    expect(bundle.local_minimal_max_context_tokens).toBe(64 * 1024);
  });

  it("pins the 32K and 64K local minimal thresholds to the Daemon Pi skills thresholds", () => {
    const goFile = path.resolve(
      import.meta.dirname,
      "../../../../computer/local-daemon/internal/provider/native/pi_skills.go",
    );
    const source = readFileSync(goFile, "utf8");
    const generalMatch =
      /piMinimalSkillsMaxContextWindow\s*=\s*(\d+)\s*\*\s*1024/u.exec(source);
    expect(generalMatch).not.toBeNull();
    expect(Number(generalMatch![1]) * 1024).toBe(
      MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
    );
    const localMatch =
      /piLocalMinimalSkillsMaxContextWindow\s*=\s*(\d+)\s*\*\s*1024/u.exec(
        source,
      );
    expect(localMatch).not.toBeNull();
    expect(Number(localMatch![1]) * 1024).toBe(
      LOCAL_MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
    );
  });

  it.each(["posix", "windows", "windows-pi"] as const)(
    "keeps minimal static prefixes well within the 16K context budget (shellDialect=%s)",
    (shellDialect) => {
      const bundle = renderStaticPrefixBundle({
        connectedApps: true,
        permissionReview: true,
        shellDialect,
      });
      // Minimal Meta static prefix (~1,800 tok max) leaves room for dynamic tail,
      // Daemon ToolGuide, minimal skill index, and ~1,450 tok Pi/MCP tool schemas.
      expect(bundle.prefixes.meta.minimal.length).toBeLessThanOrEqual(7_600);
      expect(bundle.prefixes.alter_ego.minimal.length).toBeLessThanOrEqual(
        4_200,
      );
      expect(bundle.prefixes.meta.minimal.length).toBeLessThan(
        bundle.prefixes.meta.compact.length * 0.5,
      );
      expect(bundle.prefixes.meta.minimal).toContain(
        "Inbox updates show new messages; use them directly when sufficient, and read earlier history with teamhub message read or search only when needed.",
      );
      expect(bundle.prefixes.meta.minimal).toContain(
        "attach local files directly with --attach <path> (never base64-encode or pipe to pbcopy); write multi-line bodies to a file and pass --file <path>.",
      );
    },
  );

  it.each(cases)(
    "matches full builtin feature composition byte-for-byte ($contextKind, tier=$tier, dialect=$shellDialect, connectedApps=$connectedApps, permissionReview=$permissionReview)",
    (entry) => {
      const bundle = renderStaticPrefixBundle({
        connectedApps: entry.connectedApps,
        permissionReview: entry.permissionReview,
        shellDialect: entry.shellDialect,
      });
      const rendered = bundle.prefixes[entry.contextKind][entry.tier];
      expect(rendered).toBe(renderComposedStaticPrefix(entry));
      for (const placeholder of WARMUP_PLACEHOLDERS) {
        expect(rendered).not.toContain(placeholder);
      }
      if (entry.shellDialect !== "posix") {
        if (entry.shellDialect === "windows-pi") {
          expect(rendered).toContain("powershell");
        } else {
          expect(rendered).not.toContain("powershell");
          expect(rendered).not.toContain("here-string");
        }
        expect(rendered).toContain("$6.4M");
        expect(rendered).not.toContain("<<'EOF'");
        expect(rendered).not.toContain("find -L");
        expect(rendered).not.toContain("bash -lc");
        expect(rendered).not.toContain("tar --no-same-owner");
        expect(rendered).not.toContain('NODE_PATH="$(pwd)');
        if (entry.contextKind === "meta") {
          expect(rendered).toContain(
            "teamhub message send --content 'Doing well, you?'",
          );
          expect(rendered).not.toContain("send one complete --message instead");
          expect(rendered).not.toContain("send one complete --message without");
        }
      } else {
        expect(rendered).not.toContain("powershell");
      }
    },
  );
});
