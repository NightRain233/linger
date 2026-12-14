import { describe, expect, it } from "vitest";

import { composeContextFeatures } from "../../../src/agent/agent-features/compose.js";
import {
  assembleExecutionContextDeveloperInstructions,
  createContextInstructionsFeature,
  type ExecutionContextDeveloperInstructionsInput,
} from "../../../src/agent/agent-features/context-instructions/index.js";
import {
  STATIC_PREFIX_END_MARKER,
  shellDialectFromPlatform,
  type ShellDialect,
} from "../../../src/agent/prompt/index.js";
import { createToolApprovalFeature } from "../../../src/agent/agent-features/tool-approval/index.js";
import type { AgentCapability } from "../../../src/agent/executor/types.js";
import type { ExecutionContextRef } from "../../../src/agent/executor/context-ref.js";
import { makeTestFeatureContext } from "./fixtures.js";

const sponsor = { actorId: "actor:sponsor", displayName: "Test Sponsor" };
const representedHuman = {
  actorId: "actor:human",
  displayName: "Memory Owner",
  memory: {
    version: 7,
    markdown: "# Memory\n- Prefers evidence. [2026-11-01]",
  },
};

type Scene = Pick<ExecutionContextDeveloperInstructionsInput, "agentType"> &
  (
    | {
        readonly contextKind: "meta";
        readonly roomId: string;
        readonly roomKind: "direct" | "collaboration";
      }
    | { readonly contextKind: "alter_ego"; readonly taskId: string }
    | { readonly contextKind: "document" }
  );

/** TeamHub sends the app catalog with or without a Composio key. */
const catalogAppKeys = ["gmail", "google_calendar", "linear"];

const render = (scene: Scene): string => {
  const sections = assembleExecutionContextDeveloperInstructions({
    agentName: "Research Partner",
    agentActorId: "actor:agent-1",
    sponsor,
    connectedApps: true,
    connectedAppKeys: ["gmail", "google_calendar"],
    connectableAppKeys: catalogAppKeys,
    instructionTier: "full",
    ...(scene.agentType === "anotherme" ? { representedHuman } : {}),
    ...scene,
  });
  return [sections.static, sections.dynamic].filter(Boolean).join("\n\n");
};

/** The Context instructions an Agent reads, as the composed features build them. */
interface Deployment {
  readonly capabilities: readonly AgentCapability[];
  readonly connectedApps: boolean;
  readonly connectedAppKeys: readonly string[];
  readonly connectableAppKeys: readonly string[];
  /** Selected 3-tier prompt sizing for the placed model. */
  readonly instructionTier?: "full" | "compact" | "minimal";
  /** Shell syntax dialect matching the connected Local Computer OS. */
  readonly shellDialect?: ShellDialect;
}

/** `.env.example`: a permission judge and no Composio key. */
const defaultDeployment: Deployment = {
  capabilities: ["permissionReview"],
  connectedApps: false,
  connectedAppKeys: [],
  connectableAppKeys: catalogAppKeys,
};
const fullDeployment: Deployment = {
  capabilities: ["permissionReview"],
  connectedApps: true,
  connectedAppKeys: ["gmail", "google_calendar"],
  connectableAppKeys: catalogAppKeys,
};
const unconfiguredDeployment: Deployment = {
  capabilities: [],
  connectedApps: false,
  connectedAppKeys: [],
  connectableAppKeys: catalogAppKeys,
};
const compactDeployment: Deployment = {
  ...fullDeployment,
  instructionTier: "compact",
};

const renderComposed = (
  scene: Scene,
  deployment: Deployment,
): string | undefined => {
  const ref: ExecutionContextRef =
    scene.contextKind === "meta"
      ? { kind: "meta", agentId: "agent-1", roomId: scene.roomId }
      : scene.contextKind === "alter_ego"
        ? { kind: "alter_ego", agentId: "agent-1", taskId: scene.taskId }
        : { kind: "document", agentId: "agent-1", documentId: "document-1" };
  const { context } = makeTestFeatureContext({
    ref,
    ...(scene.contextKind === "meta" ? { roomKind: scene.roomKind } : {}),
    identity: {
      actorId: "actor:agent-1",
      agentType: scene.agentType,
      sponsor,
      ...(scene.agentType === "anotherme" ? { representedHuman } : {}),
    },
    agentName: "Research Partner",
    agent: { name: "Research Partner", instructions: "unused" },
    capabilities: deployment.capabilities,
  });
  return composeContextFeatures({
    context,
    features: [createContextInstructionsFeature(), createToolApprovalFeature()],
  }).contextInstructions({
    connectedApps: deployment.connectedApps,
    connectedAppKeys: deployment.connectedAppKeys,
    connectableAppKeys: deployment.connectableAppKeys,
    instructionTier: deployment.instructionTier ?? "full",
    ...(deployment.shellDialect
      ? { shellDialect: deployment.shellDialect }
      : {}),
  });
};

const meta = (
  agentType: Scene["agentType"],
  roomKind: "direct" | "collaboration",
): Scene => ({ agentType, contextKind: "meta", roomId: "room-1", roomKind });

// Each snapshot is the full prompt one identity reads; review prompt changes as
// diffs of these files rather than as substring assertions.
const scenes: readonly (readonly [string, Scene])[] = [
  ["meta-anotherme-direct", meta("anotherme", "direct")],
  ["meta-anotherme-collaboration", meta("anotherme", "collaboration")],
  ["meta-general-direct", meta("general", "direct")],
  ["meta-general-collaboration", meta("general", "collaboration")],
  [
    "alter-ego-anotherme",
    { agentType: "anotherme", contextKind: "alter_ego", taskId: "task-1" },
  ],
  [
    "alter-ego-general",
    { agentType: "general", contextKind: "alter_ego", taskId: "task-1" },
  ],
  ["document-anotherme", { agentType: "anotherme", contextKind: "document" }],
  ["document-general", { agentType: "general", contextKind: "document" }],
];

describe("execution Context instructions", () => {
  // The fully configured deployment (permission judge and Composio key).
  it.each(scenes)("renders the %s prompt", async (name, scene) => {
    await expect(renderComposed(scene, fullDeployment)).toMatchFileSnapshot(
      `./__snapshots__/context-instructions/${name}.txt`,
    );
  });

  // Neither a permission judge nor a Composio key.
  it.each(scenes)(
    "renders the %s prompt without optional features",
    async (name, scene) => {
      await expect(
        renderComposed(scene, unconfiguredDeployment),
      ).toMatchFileSnapshot(
        `./__snapshots__/context-instructions/${name}-unconfigured.txt`,
      );
    },
  );

  // A small-context model, such as a local model, reads the compact version
  // of every section.
  it.each(scenes)("renders the compact %s prompt", async (name, scene) => {
    const compact = renderComposed(scene, compactDeployment)!;
    expect(compact.length).toBeLessThan(
      renderComposed(scene, fullDeployment)!.length / 2,
    );
    await expect(compact).toMatchFileSnapshot(
      `./__snapshots__/context-instructions/${name}-compact.txt`,
    );
  });

  // Without a permission judge only the tool approval protocol is left out.
  it.each(scenes)(
    "leaves the tool approval protocol out of %s without a judge",
    (_, scene) => {
      const reviewed = renderComposed(scene, fullDeployment)!;
      const unreviewed = renderComposed(scene, {
        ...fullDeployment,
        capabilities: [],
      })!;
      expect(unreviewed).not.toContain("<tool-approval-protocol>");
      expect(unreviewed).toBe(
        reviewed.replace(
          /\n\n<tool-approval-protocol>[\s\S]*<\/tool-approval-protocol>/u,
          "",
        ),
      );
    },
  );

  // Without a Composio key a Room conversation still names the catalog and
  // routes a request about one of its apps to teamhub apps connect, which asks
  // for the key first; other contexts teach no connected app command.
  it.each(scenes)(
    "routes catalog apps to an authorization card in %s even without a Composio key",
    (_, scene) => {
      const withApps = renderComposed(scene, fullDeployment)!;
      const withoutApps = renderComposed(scene, defaultDeployment)!;
      if (scene.contextKind === "meta") {
        expect(withoutApps).toContain(
          "Apps the Human can connect: gmail, google_calendar, linear.",
        );
        expect(withoutApps).toContain("run teamhub apps connect <app-key>");
      } else {
        for (const text of [
          "Connected app",
          "Connected Apps",
          "teamhub apps",
        ]) {
          expect(withoutApps).not.toContain(text);
        }
      }
      expect(withApps).toContain("Connected app");
      if (scene.contextKind !== "document") {
        expect(withoutApps).toContain("<tool-approval-protocol>");
      }
      if (scene.contextKind === "meta") {
        expect(withoutApps).toContain("- Routines:");
      }
    },
  );

  // The personal context sources name only the apps the Agent can query, so it
  // never runs a command for an app without a granted account. Document
  // contexts carry no personal context method.
  it.each(scenes.filter(([, scene]) => scene.contextKind !== "document"))(
    "lists only the connected app sources in %s",
    (_, scene) => {
      const gmailOnly = renderComposed(scene, {
        ...fullDeployment,
        connectedAppKeys: ["gmail"],
      })!;
      expect(gmailOnly).toContain("- mail (teamhub gmail list / read)");
      if (scene.contextKind === "meta") {
        expect(gmailOnly).toContain(
          "when this Run started, these apps had an account you can use: gmail",
        );
      }
      expect(gmailOnly).not.toContain("teamhub gcal");
      expect(gmailOnly).not.toContain("teamhub slack");
      expect(gmailOnly).not.toContain("other connected apps");
      const outlookOnly = renderComposed(scene, {
        ...fullDeployment,
        connectedAppKeys: ["outlook"],
      })!;
      expect(outlookOnly).toContain(
        "- calendar (teamhub outlook-calendar list / free / read)",
      );
      expect(outlookOnly).toContain("- mail (teamhub outlook list / read)");
      const outlookCalendar = renderComposed(scene, {
        ...fullDeployment,
        connectedAppKeys: ["outlook_calendar"],
      })!;
      expect(outlookCalendar).toContain(
        "- other connected apps (outlook_calendar): find a tool with teamhub apps search",
      );
      const both = renderComposed(scene, fullDeployment)!;
      expect(both).toContain("- calendar (teamhub gcal list / free / read)");
      const none = renderComposed(scene, defaultDeployment)!;
      expect(none).not.toContain("teamhub gmail");
      expect(none).toContain("- Tracking Items (teamhub tracking-items list)");
    },
  );

  it.each(scenes)(
    "leaves memory.md to the user-memory feature for %s",
    (_, scene) => {
      const prompt = render(scene);
      expect(prompt).not.toContain("Prefers evidence");
      expect(prompt).not.toContain("profile-data");
    },
  );
});

describe("context-instructions feature", () => {
  it("contributes assembled instructions through the composed port", () => {
    const { context } = makeTestFeatureContext({
      roomKind: "direct",
      agent: { name: "Research Partner", instructions: "be helpful" },
    });
    const composed = composeContextFeatures({
      context,
      features: [createContextInstructionsFeature()],
    });
    expect(
      composed.contextInstructions({
        connectedApps: true,
        connectedAppKeys: [],
        connectableAppKeys: [],
        instructionTier: "full",
      }),
    ).toContain('"display_name":"Research Partner"');
  });

  it("keeps Task Skills after the static marker", () => {
    const { context } = makeTestFeatureContext({
      ref: { kind: "alter_ego", agentId: "agent-1", taskId: "task-1" },
    });
    const facts = {
      connectedApps: false,
      connectedAppKeys: [],
      connectableAppKeys: [],
      instructionTier: "full" as const,
    };
    const features = [createContextInstructionsFeature()];
    const baseline = composeContextFeatures({ context, features });
    const selected = composeContextFeatures({
      context: {
        ...context,
        taskSkills: [
          {
            name: "review-deck",
            description: "Review slides.",
            thinking_effort: "high",
          },
        ],
      },
      features,
    });
    const instructions = selected.contextInstructions(facts)!;
    const reminder =
      "<skill-reminder>\nThis Task requires the following Skills. Read each SKILL.md before starting and follow its workflow:\n- review-deck (`.agents/skills/review-deck/SKILL.md`): Review slides.\n</skill-reminder>";
    expect(staticPrefixBeforeMarker(instructions)).toBe(
      staticPrefixBeforeMarker(baseline.contextInstructions(facts)!),
    );
    expect(instructions.split(STATIC_PREFIX_END_MARKER)[1]).toContain(reminder);
  });

  it("appends external channel guidance only for channel Rooms", () => {
    const facts = {
      connectedApps: true,
      connectedAppKeys: [],
      connectableAppKeys: [],
      instructionTier: "full" as const,
    };

    const normal = composeContextFeatures({
      context: makeTestFeatureContext({
        roomKind: "direct",
        agent: { name: "Research Partner", instructions: "be helpful" },
      }).context,
      features: [createContextInstructionsFeature()],
    }).contextInstructions(facts)!;
    expect(normal).not.toContain("External messaging channel");
    expect(normal).not.toContain("html_fragment");

    const wechat = composeContextFeatures({
      context: makeTestFeatureContext({
        roomKind: "direct",
        roomChannel: "wechat",
        agent: { name: "Research Partner", instructions: "be helpful" },
      }).context,
      features: [createContextInstructionsFeature()],
    }).contextInstructions(facts)!;
    expect(wechat).toContain("External messaging channel (WeChat)");
    expect(wechat).toContain("html_fragment");
    expect(wechat).not.toContain("Document cards as PDF");

    const fullIMessage = composeContextFeatures({
      context: makeTestFeatureContext({
        roomKind: "direct",
        roomChannel: "imessage",
        agent: { name: "Research Partner", instructions: "be helpful" },
      }).context,
      features: [createContextInstructionsFeature()],
    }).contextInstructions(facts)!;
    expect(fullIMessage).toContain("External messaging channel (iMessage)");
    expect(fullIMessage).toContain("Document cards as PDF");
    expect(fullIMessage).toContain("uploaded file attachments unchanged");

    const compactIMessage = composeContextFeatures({
      context: makeTestFeatureContext({
        roomKind: "direct",
        roomChannel: "imessage",
        agent: { name: "Research Partner", instructions: "be helpful" },
      }).context,
      features: [createContextInstructionsFeature()],
    }).contextInstructions({ ...facts, instructionTier: "compact" })!;
    expect(compactIMessage).toContain("External channel (iMessage)");
    expect(compactIMessage).toContain("html_fragment");
    expect(compactIMessage).toContain("Document cards as PDF");

    const minimalIMessage = composeContextFeatures({
      context: makeTestFeatureContext({
        roomKind: "direct",
        roomChannel: "imessage",
        agent: { name: "Research Partner", instructions: "be helpful" },
      }).context,
      features: [createContextInstructionsFeature()],
    }).contextInstructions({ ...facts, instructionTier: "minimal" })!;
    expect(minimalIMessage).toContain("External channel (iMessage)");
    expect(minimalIMessage).toContain("Document cards as PDF");

    const minimalWeChat = composeContextFeatures({
      context: makeTestFeatureContext({
        roomKind: "direct",
        roomChannel: "wechat",
        agent: { name: "Research Partner", instructions: "be helpful" },
      }).context,
      features: [createContextInstructionsFeature()],
    }).contextInstructions({ ...facts, instructionTier: "minimal" })!;
    expect(minimalWeChat).toContain("External channel (WeChat)");
    expect(minimalWeChat).toContain("html_fragment");
    expect(minimalWeChat).not.toContain("Document cards as PDF");
  });
});

function staticPrefixBeforeMarker(instructions: string): string {
  const index = instructions.indexOf(STATIC_PREFIX_END_MARKER);
  expect(index).toBeGreaterThan(0);
  return instructions.slice(0, index + STATIC_PREFIX_END_MARKER.length);
}

describe("static prompt prefix stability", () => {
  const composedFor = (input: {
    readonly contextKind: "meta" | "alter_ego" | "document";
    readonly agentType: "anotherme" | "general";
    readonly agentName: string;
    readonly agentActorId: string;
    readonly roomId?: string;
    readonly roomKind?: "direct" | "collaboration";
    readonly taskId?: string;
    readonly humanActorId?: string;
    readonly connectedAppKeys: readonly string[];
    readonly connectableAppKeys: readonly string[];
    readonly instructionTier: "full" | "compact";
  }): string => {
    const ref: ExecutionContextRef =
      input.contextKind === "meta"
        ? {
            kind: "meta",
            agentId: input.agentActorId,
            roomId: input.roomId ?? "room-a",
          }
        : input.contextKind === "alter_ego"
          ? {
              kind: "alter_ego",
              agentId: input.agentActorId,
              taskId: input.taskId ?? "task-a",
            }
          : {
              kind: "document",
              agentId: input.agentActorId,
              documentId: "doc-a",
            };
    const { context } = makeTestFeatureContext({
      ref,
      ...(input.contextKind === "meta"
        ? { roomKind: input.roomKind ?? "direct" }
        : {}),
      identity: {
        actorId: input.agentActorId,
        agentType: input.agentType,
        sponsor: { actorId: "actor:sponsor-x", displayName: "Sponsor X" },
        ...(input.agentType === "anotherme"
          ? {
              representedHuman: {
                actorId: input.humanActorId ?? "actor:human-x",
                displayName: "Human X",
                memory: { version: 1, markdown: "" },
              },
            }
          : {}),
      },
      agentName: input.agentName,
      agent: { name: input.agentName, instructions: "per-agent base prompt" },
      capabilities: ["permissionReview"],
    });
    return composeContextFeatures({
      context,
      features: [
        createContextInstructionsFeature(),
        createToolApprovalFeature(),
      ],
    }).contextInstructions({
      connectedApps: true,
      connectedAppKeys: input.connectedAppKeys,
      connectableAppKeys: input.connectableAppKeys,
      instructionTier: input.instructionTier,
    })!;
  };

  it.each(["full", "compact"] as const)(
    "shares an identical static prefix across all Meta agents, humans, rooms, and connected apps (tier=%s)",
    (instructionTier) => {
      const baseline = staticPrefixBeforeMarker(
        composedFor({
          contextKind: "meta",
          agentType: "anotherme",
          agentName: "Alpha",
          agentActorId: "actor:alpha",
          roomId: "room-alpha",
          roomKind: "direct",
          humanActorId: "human-1",
          connectedAppKeys: ["gmail", "slack"],
          connectableAppKeys: ["gmail", "slack", "notion"],
          instructionTier,
        }),
      );
      expect(baseline).toContain("<tool-approval-protocol>");

      for (const variant of [
        {
          agentType: "anotherme" as const,
          agentName: "Beta",
          agentActorId: "actor:beta",
          roomId: "room-beta",
          roomKind: "collaboration" as const,
          humanActorId: "human-2",
          connectedAppKeys: ["feishu_mail"],
          connectableAppKeys: ["feishu_mail", "linear"],
        },
        {
          agentType: "general" as const,
          agentName: "Researcher",
          agentActorId: "actor:spec-1",
          roomId: "room-gamma",
          roomKind: "direct" as const,
          connectedAppKeys: [],
          connectableAppKeys: ["github"],
        },
        {
          agentType: "general" as const,
          agentName: "Reviewer",
          agentActorId: "actor:spec-2",
          roomId: "room-delta",
          roomKind: "collaboration" as const,
          connectedAppKeys: ["outlook", "github"],
          connectableAppKeys: [],
        },
      ]) {
        const rendered = composedFor({
          contextKind: "meta",
          instructionTier,
          ...variant,
        });
        expect(staticPrefixBeforeMarker(rendered)).toBe(baseline);
      }

      const specialistDirect = composedFor({
        contextKind: "meta",
        agentType: "general",
        agentName: "Researcher",
        agentActorId: "actor:spec-1",
        roomId: "room-gamma",
        roomKind: "direct",
        connectedAppKeys: [],
        connectableAppKeys: ["github"],
        instructionTier,
      });
      expect(specialistDirect).toContain(
        instructionTier === "compact"
          ? "Don't create Rooms or dispatch other Agents"
          : "Don't create collaboration Rooms or dispatch other Agents.",
      );
      expect(specialistDirect).not.toContain("teamhub room handoff");
      expect(specialistDirect).not.toContain("you orchestrate work");
    },
  );

  it.each(["full", "compact"] as const)(
    "shares an identical static prefix across AlterEgo agents, tasks, and connected apps (tier=%s)",
    (instructionTier) => {
      const a = composedFor({
        contextKind: "alter_ego",
        agentType: "anotherme",
        agentName: "Alpha",
        agentActorId: "actor:alpha",
        taskId: "task-111",
        humanActorId: "human-1",
        connectedAppKeys: ["gmail"],
        connectableAppKeys: ["gmail"],
        instructionTier,
      });
      const b = composedFor({
        contextKind: "alter_ego",
        agentType: "general",
        agentName: "Worker",
        agentActorId: "actor:worker",
        taskId: "task-222",
        connectedAppKeys: ["outlook", "github"],
        connectableAppKeys: [],
        instructionTier,
      });
      expect(staticPrefixBeforeMarker(a)).toBe(staticPrefixBeforeMarker(b));
      expect(a).toContain("./playground/task-111/");
      expect(b).toContain("./playground/task-222/");
      expect(staticPrefixBeforeMarker(a)).not.toContain("task-111");
    },
  );

  it.each(["full", "compact"] as const)(
    "shares an identical static prefix across Document agents (tier=%s)",
    (instructionTier) => {
      const a = composedFor({
        contextKind: "document",
        agentType: "anotherme",
        agentName: "Alpha",
        agentActorId: "actor:alpha",
        humanActorId: "human-1",
        connectedAppKeys: ["gmail"],
        connectableAppKeys: ["gmail"],
        instructionTier,
      });
      const b = composedFor({
        contextKind: "document",
        agentType: "general",
        agentName: "Reviewer",
        agentActorId: "actor:reviewer",
        connectedAppKeys: [],
        connectableAppKeys: [],
        instructionTier,
      });
      expect(staticPrefixBeforeMarker(a)).toBe(staticPrefixBeforeMarker(b));
    },
  );

  it.each(["full", "compact"] as const)(
    "allows authorization and connection cards in AlterEgo prompts (tier=%s)",
    (instructionTier) => {
      const prompt = composedFor({
        contextKind: "alter_ego",
        agentType: "general",
        agentName: "Worker",
        agentActorId: "actor:worker",
        taskId: "task-1",
        connectedAppKeys: [],
        connectableAppKeys: [],
        instructionTier,
      });
      expect(prompt).toContain("teamhub browser connect");
      expect(prompt).toContain("teamhub computer permissions request");
      expect(prompt).toMatch(/authorization and connection cards/i);
      expect(prompt).toMatch(/not chat messages|not chatting with people/i);
    },
  );
});

describe("16K minimal instruction tier", () => {
  const minimalDeployment: Deployment = {
    ...fullDeployment,
    instructionTier: "minimal",
  };

  it("preserves core persona, voice examples, docs commands, and delivery templates while removing skill overlaps", () => {
    const metaPrompt = renderComposed(
      {
        agentType: "anotherme",
        contextKind: "meta",
        roomId: "room-1",
        roomKind: "direct",
      },
      minimalDeployment,
    )!;

    // Kept protocols, identity, persona, Wrong/Right examples, docs, task delivery JSON
    for (const kept of [
      "## Who you are",
      "## How you talk",
      "sharp, warm colleague",
      "## Your voice",
      '- Wrong: ending the turn with the plain text "Doing well, you?"',
      "- Wrong: calling a tool whose name is teamhub or teamhub message send.",
      '- Right: your shell tool with the command teamhub message send --content "Doing well, you?"',
      "Deliver every reply via teamhub message send, never plain text alone.",
      "Once teamhub message send succeeds (without --continuing), STOP immediately",
      "For greetings, small talk, and opinions, reply in one teamhub message send call",
      "Inbox updates show new messages; use them directly when sufficient, and read earlier history with teamhub message read or search only when needed.",
      "attach local files directly with --attach <path> (never base64-encode or pipe to pbcopy); write multi-line bodies to a file and pass --file <path>.",
      "## How a turn works",
      "## Who you answer to",
      "teamhub docs list [--shared]",
      "teamhub docs get <id>",
      'teamhub docs create --title "..." --file <markdown-path>',
      '"presentation":"card"',
      'teamhub task create --name "<title>" --requirement "<brief>"',
      '"type":"document","document_id":"<document-id>"',
      '"content-path":"<path>"',
      "teamhub <domain> <action> --help",
      "teamhub knowledge search",
      "when ./memory/ is present",
      "Current user corrections override old memory",
    ]) {
      expect(metaPrompt).toContain(kept);
    }

    // Removed skill-overlapping rules and offloaded CLI flag catalogs
    for (const removed of [
      "chat-card",
      "artifact",
      "slide-deck",
      "pptx",
      "canvas",
      "collaborate",
      "--every-minutes",
      "Team outing",
      "--agent-id <actor-id>",
    ]) {
      expect(metaPrompt).not.toContain(removed);
    }

    // Minimal tool-approval variant and token budget guard (~2.2K tok before Daemon guides/tools)
    expect(metaPrompt).toContain("<tool-approval-protocol>");
    expect(metaPrompt.length).toBeLessThanOrEqual(9_200);
    expect(metaPrompt.length).toBeLessThan(
      renderComposed(
        {
          agentType: "anotherme",
          contextKind: "meta",
          roomId: "room-1",
          roomKind: "direct",
        },
        compactDeployment,
      )!.length * 0.55,
    );
  });

  it("supports specialist Meta, AlterEgo, and Document contexts in the minimal tier", () => {
    const specialistRoom = renderComposed(
      {
        agentType: "general",
        contextKind: "meta",
        roomId: "room-2",
        roomKind: "collaboration",
      },
      minimalDeployment,
    )!;
    expect(specialistRoom).toContain("specialist Agent");
    expect(specialistRoom).toContain("## Who you answer to");
    expect(specialistRoom).not.toContain("collaborate");

    const alterEgoPrompt = renderComposed(
      {
        agentType: "anotherme",
        contextKind: "alter_ego",
        taskId: "task-9",
      },
      minimalDeployment,
    )!;
    expect(alterEgoPrompt).toContain("<personal-knowledge>");
    expect(alterEgoPrompt).toContain("./playground/task-9/");
    expect(alterEgoPrompt).toContain("teamhub browser connect");
    expect(alterEgoPrompt.length).toBeLessThanOrEqual(5_200);

    const docPrompt = renderComposed(
      {
        agentType: "anotherme",
        contextKind: "document",
      },
      minimalDeployment,
    )!;
    expect(docPrompt).toContain("teamhub docs comment reply");
    expect(docPrompt).not.toContain("<personal-knowledge>");
    expect(docPrompt.length).toBeLessThanOrEqual(2_900);
  });
});

describe("Windows vs POSIX conditional prompt rendering", () => {
  it("maps Local Computer platforms and runtime types to prompt shell dialects", () => {
    expect(shellDialectFromPlatform("win32")).toBe("windows");
    expect(shellDialectFromPlatform("windows")).toBe("windows");
    expect(shellDialectFromPlatform("win32", "pi")).toBe("windows-pi");
    expect(shellDialectFromPlatform("windows", "pi")).toBe("windows-pi");
    expect(
      shellDialectFromPlatform("win32", "pi", { windowsGitBash: false }),
    ).toBe("windows-pi");
    expect(
      shellDialectFromPlatform("win32", "pi", { windowsGitBash: true }),
    ).toBe("posix");
    expect(
      shellDialectFromPlatform("windows", "pi", { windowsGitBash: true }),
    ).toBe("posix");
    expect(shellDialectFromPlatform("win32", "codex")).toBe("windows");
    expect(shellDialectFromPlatform("windows", "codex")).toBe("windows");
    expect(shellDialectFromPlatform("win32", "antigravity")).toBe("windows");
    expect(shellDialectFromPlatform("win32", "claude")).toBe("posix");
    expect(shellDialectFromPlatform("windows", "claude")).toBe("posix");
    expect(shellDialectFromPlatform("darwin", "pi")).toBe("posix");
    expect(shellDialectFromPlatform("linux", "codex")).toBe("posix");
    expect(shellDialectFromPlatform(undefined, "pi")).toBe("posix");
    expect(shellDialectFromPlatform(undefined)).toBe("posix");
  });

  const tiers = ["full", "compact", "minimal"] as const;
  const contextScenes: readonly Scene[] = [
    {
      agentType: "anotherme",
      contextKind: "meta",
      roomId: "room-1",
      roomKind: "direct",
    },
    {
      agentType: "general",
      contextKind: "alter_ego",
      taskId: "task-1",
    },
    {
      agentType: "anotherme",
      contextKind: "document",
    },
  ];

  const forbiddenOnWindows = [
    "<<'EOF'",
    "find -L",
    "bash -lc",
    "tar --no-same-owner",
    'NODE_PATH="$(pwd)/agent/node_modules"',
    "exec_command, Bash, bash, or powershell",
    "exec_command, Bash, or bash",
    "never joined with &&, pipes",
    "not joined with cd, mkdir, cat, pipes",
    "send one complete --message instead",
    "send one complete --message without",
  ] as const;

  it.each(
    (["windows-pi", "windows"] as const).flatMap((dialect) =>
      tiers.flatMap((tier) =>
        contextScenes.map(
          (scene) => [dialect, tier, scene.contextKind, scene] as const,
        ),
      ),
    ),
  )(
    "renders clean Windows PowerShell guidance with no POSIX contradictions (dialect=%s, tier=%s, context=%s)",
    (shellDialect, instructionTier, contextKind, scene) => {
      const prompt = renderComposed(scene, {
        ...fullDeployment,
        instructionTier,
        shellDialect,
      })!;

      for (const forbidden of forbiddenOnWindows) {
        expect(prompt).not.toContain(forbidden);
      }

      if (shellDialect === "windows-pi") {
        expect(prompt).toContain("powershell");
      } else {
        expect(prompt).not.toContain("powershell");
        expect(prompt).not.toContain("here-string");
      }
      expect(prompt).toContain("$6.4M");
      expect(prompt).toContain("'ARR is $6.4M'");
      expect(prompt).toContain("--file <path>");

      if (contextKind === "meta") {
        expect(prompt).toContain(
          "teamhub message send --content 'Doing well, you?'",
        );
        expect(prompt).not.toContain(
          'teamhub message send --content "Doing well, you?"',
        );
        expect(prompt).toContain("--questions-file");
        expect(prompt).not.toContain(`--questions '[{"question":`);
        expect(prompt).toContain("--message-file <path>");
        if (shellDialect === "windows-pi" && instructionTier !== "minimal") {
          expect(prompt).toContain("here-string");
        }
      }

      if (instructionTier === "full") {
        expect(prompt).toContain("$env:NODE_PATH");
      }
      if (instructionTier === "minimal" && contextKind === "meta") {
        expect(prompt.length).toBeLessThanOrEqual(9_200);
        expect(prompt).toContain(
          "Inbox updates show new messages; use them directly when sufficient, and read earlier history with teamhub message read or search only when needed.",
        );
        expect(prompt).toContain(
          "attach local files directly with --attach <path> (never base64-encode or pipe to pbcopy); write multi-line bodies to a file and pass --file <path>.",
        );
      }
    },
  );

  it.each(
    tiers.flatMap((tier) =>
      contextScenes.map((scene) => [tier, scene.contextKind, scene] as const),
    ),
  )(
    "keeps POSIX shell wording free of powershell tool references (tier=%s, context=%s)",
    (instructionTier, contextKind, scene) => {
      const prompt = renderComposed(scene, {
        ...fullDeployment,
        instructionTier,
        shellDialect: "posix",
      })!;

      expect(prompt).not.toContain("powershell");
      if (contextKind === "meta") {
        expect(prompt).toContain(
          'teamhub message send --content "Doing well, you?"',
        );
        expect(prompt).toContain("<<'EOF'");
        if (instructionTier !== "full") {
          expect(prompt).toContain("exec_command, Bash, or bash");
        }
      } else if (instructionTier === "compact") {
        expect(prompt).toContain("exec_command, Bash, or bash");
      }
    },
  );
});
