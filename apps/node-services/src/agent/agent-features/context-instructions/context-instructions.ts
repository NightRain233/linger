import type {
  MetaRoomChannel,
  MetaRoomKind,
  TaskSkill,
} from "../../executor/context-ref.js";
import type {
  AgentRepresentedHuman,
  AgentSponsorIdentity,
  AgentType,
} from "../../executor/types.js";
import { renderAgentInstructions } from "../../prompt/agent-instructions.js";
import { renderBehaviorPattern } from "../../prompt/behavior-pattern.js";
import type { InstructionTier } from "../../prompt/instruction-tier.js";
import { renderCompactMetaInstructions } from "../../prompt/compact-meta-instructions.js";
import {
  isWindowsShellDialect,
  renderAlterEgoTaskContext,
  renderEnvironmentKnowledgeStatic,
  renderTaskSkillReminder,
  type ShellDialect,
} from "../../prompt/environment-knowledge.js";
import { renderMetaInstructions } from "../../prompt/meta-instructions.js";
import { renderMinimalMetaInstructions } from "../../prompt/minimal-meta-instructions.js";
import {
  PERSONALITY_SPEC,
  PERSONALITY_SPEC_COMPACT,
  PERSONALITY_SPEC_MINIMAL,
} from "../../prompt/personality-spec.js";
import {
  PERSONAL_CONTEXT_METHOD_STATIC,
  renderConnectedAppContextSources,
} from "../../prompt/personal-context-method.js";
import {
  PERSONAL_KNOWLEDGE_AND_CONTEXT_MINIMAL,
  PERSONAL_KNOWLEDGE_POLICY,
  PERSONAL_KNOWLEDGE_POLICY_COMPACT,
} from "../../prompt/personal-knowledge-policy.js";
import type { SplitInstructions } from "../../prompt/prefix-boundary.js";

interface ExecutionContextDeveloperInstructionsCommonInput {
  readonly agentName: string;
  readonly agentActorId: string;
  readonly agentType: AgentType;
  readonly representedHuman?: AgentRepresentedHuman;
  readonly sponsor: AgentSponsorIdentity;
  /** TeamHub has a Composio API key, so the connected app commands work. */
  readonly connectedApps: boolean;
  /** Keys of the apps with an account granted to this Agent. */
  readonly connectedAppKeys: readonly string[];
  /** Keys of every catalog app the Human can connect. */
  readonly connectableAppKeys: readonly string[];
  /** Selected 3-tier prompt sizing for the placed Runtime model. */
  readonly instructionTier: InstructionTier;
  /** Shell syntax dialect matching the connected Local Computer OS. */
  readonly shellDialect?: ShellDialect;
}

export type ExecutionContextDeveloperInstructionsInput =
  ExecutionContextDeveloperInstructionsCommonInput &
    (
      | {
          readonly contextKind: "meta";
          readonly roomId: string;
          readonly roomKind: MetaRoomKind;
          readonly roomChannel?: MetaRoomChannel;
          readonly taskId?: never;
        }
      | {
          readonly contextKind: "alter_ego";
          readonly roomId?: never;
          readonly roomKind?: never;
          readonly roomChannel?: never;
          readonly taskId: string;
          readonly taskSkills?: readonly TaskSkill[];
        }
      | {
          readonly contextKind: "document";
          readonly roomId?: never;
          readonly roomKind?: never;
          readonly roomChannel?: never;
          readonly taskId?: never;
        }
    );

/**
 * Renders developer instructions split into a cacheable static prefix and a
 * per-Agent / per-Context dynamic tail.
 */
export function assembleExecutionContextDeveloperInstructions(
  input: ExecutionContextDeveloperInstructionsInput,
): SplitInstructions {
  const representedHuman = input.representedHuman ?? input.sponsor;
  const tier = input.instructionTier;
  const shellDialect = input.shellDialect ?? "posix";
  if (input.contextKind === "meta") {
    const renderMeta =
      tier === "minimal"
        ? renderMinimalMetaInstructions
        : tier === "compact"
          ? renderCompactMetaInstructions
          : renderMetaInstructions;
    return renderMeta({
      agentName: input.agentName,
      agentActorId: input.agentActorId,
      agentType: input.agentType,
      representedHuman,
      roomId: input.roomId,
      roomKind: input.roomKind,
      ...(input.roomChannel !== undefined
        ? { roomChannel: input.roomChannel }
        : {}),
      connectedApps: input.connectedApps,
      connectedAppKeys: input.connectedAppKeys,
      connectableAppKeys: input.connectableAppKeys,
      shellDialect,
    });
  }
  const compact = tier !== "full";
  const staticParts: string[] = [];
  if (input.contextKind !== "document" && tier === "minimal") {
    staticParts.push(PERSONAL_KNOWLEDGE_AND_CONTEXT_MINIMAL);
  }
  staticParts.push(
    tier === "minimal"
      ? PERSONALITY_SPEC_MINIMAL
      : tier === "compact"
        ? PERSONALITY_SPEC_COMPACT
        : PERSONALITY_SPEC,
    renderTeamHubCommands(input, tier, shellDialect),
  );
  if (input.contextKind !== "document" && tier !== "minimal") {
    staticParts.push(
      PERSONAL_CONTEXT_METHOD_STATIC,
      compact ? PERSONAL_KNOWLEDGE_POLICY_COMPACT : PERSONAL_KNOWLEDGE_POLICY,
    );
  }
  staticParts.push(
    renderEnvironmentKnowledgeStatic(input.contextKind, tier, shellDialect),
    renderBehaviorPattern({ contextKind: input.contextKind, tier }),
  );
  const dynamicParts: string[] = [
    renderAgentInstructions({
      agentName: input.agentName,
      agentActorId: input.agentActorId,
      agentType: input.agentType,
      representedHuman,
    }),
  ];
  if (input.contextKind === "alter_ego") {
    dynamicParts.push(renderAlterEgoTaskContext(input.taskId, compact));
    if (input.taskSkills?.length) {
      dynamicParts.push(renderTaskSkillReminder(input.taskSkills));
    }
    const appSources = renderConnectedAppContextSources(
      input.connectedApps,
      input.connectedAppKeys,
    );
    if (appSources) dynamicParts.push(appSources);
  }
  return {
    static: staticParts.join("\n\n"),
    dynamic: dynamicParts.join("\n\n"),
  };
}

const CONNECTED_APP_WRITES = ` Connected app writes are an exception: when an external write's outcome is unknown, do not rerun it blindly. Rerunning submits the write again whatever its operation ID; only a confirmation-card command with the same operation ID returns the same card. Check the result in the external application first, and submit again only after confirming the write did not take effect.`;

const COMPACT_CONNECTED_APP_WRITES = ` Never rerun a connected app write whose outcome is unknown; check the app first.`;

function renderMinimalTeamHubCommands(
  input: Exclude<
    ExecutionContextDeveloperInstructionsInput,
    { readonly contextKind: "meta" }
  >,
  shellDialect: ShellDialect,
): string {
  const isWindows = isWindowsShellDialect(shellDialect);
  const common = isWindows
    ? `Run teamhub via ${shellDialect === "windows-pi" ? "powershell" : "shell"} (never call a tool named teamhub; never chain with ${shellDialect === "windows-pi" ? "; or $(...)" : ";, pipes, or $(...)"}). Use teamhub <domain> <action> --help for flags, single quotes for short text (e.g. 'ARR is $6.4M'), --file <path> for UTF-8 file input, --json for JSON. Credentials are installed; never read them. Reuse --operation-id printed on unknown errors${input.connectedApps ? "; check connected apps before rerunning an unknown write" : ""}.`
    : `Run teamhub via shell (never call a tool named teamhub; never join with &&, pipes, or $(...)). Use teamhub <domain> <action> --help for flags, --file - for stdin, --json for JSON. Credentials are installed; never read them. Reuse --operation-id printed on unknown errors${input.connectedApps ? "; check connected apps before rerunning an unknown write" : ""}.`;
  if (input.contextKind === "document")
    return `<teamhub-commands>\n${common}
Use the thread ID in input: teamhub docs comment get <thread-id>, reply <thread-id> --content ${isWindows ? "'...'" : '"..."'}, replace <thread-id> --content ${isWindows ? "'...'" : '"..."'} (only if explicitly asked). Never send Room messages.
</teamhub-commands>`;
  return `<teamhub-commands>\n${common}
In a Task you can't message people or create Docs, Rooms, or Tasks (auth/connection cards like teamhub browser connect or computer permissions request are allowed). Read with teamhub message read, docs get, and docs list; edit an existing Document only if asked. Write outputs under ./playground/<current-task-id>/.
</teamhub-commands>`;
}

function renderCompactTeamHubCommands(
  input: Exclude<
    ExecutionContextDeveloperInstructionsInput,
    { readonly contextKind: "meta" }
  >,
  shellDialect: ShellDialect,
): string {
  const isWindows = isWindowsShellDialect(shellDialect);
  const common = isWindows
    ? `teamhub is a command-line program, not a tool: run it with your ${shellDialect === "windows-pi" ? "`powershell` tool, passing the whole command line as its command argument" : "shell tool (exec_command or run_command), passing the whole command line as its cmd or CommandLine argument"}, and never call a tool named teamhub. teamhub <domain> <action> --help explains each command, and TeamHub checks your authority on every call. Use single quotes for short text (especially with $ like 'ARR is $6.4M'), write a UTF-8 file and pass --file <path> for multi-line text, JSON, or text with quotes/backticks/$, and pass --json for structured results. Credentials are installed; never read or print them. With --operation-id, use a unique id per write; after an unknown outcome, rerun the same command with the id the error printed.${input.connectedApps ? COMPACT_CONNECTED_APP_WRITES : ""}`
    : `teamhub is a command-line program, not a tool: run it with your shell tool (exec_command, Bash, or bash), passing the whole command line as its cmd or command argument, and never call a tool named teamhub. teamhub <domain> <action> --help explains each command, and TeamHub checks your authority on every call. Use --file - for a body from stdin and --json for structured results. Credentials are installed; never read or print them. With --operation-id, use a unique id per write; after an unknown outcome, rerun the same command with the id the error printed.${input.connectedApps ? COMPACT_CONNECTED_APP_WRITES : ""}`;
  if (input.contextKind === "document")
    return `<teamhub-commands>\n${common}
Use the thread ID from this input: teamhub docs comment get <thread-id> reads it, teamhub docs comment reply <thread-id> --content ${isWindows ? "'...'" : '"..."'} replies, and teamhub docs comment replace <thread-id> --content ${isWindows ? "'...'" : '"..."'} applies an explicitly requested text change. Don't send Room messages.
</teamhub-commands>`;
  return `<teamhub-commands>\n${common}
In a Task you can't send messages or create Documents, Rooms, or Tasks, though authorization and connection cards are allowed. Read with teamhub message read, teamhub docs get, and teamhub docs list; edit an existing Document only when the Task asks. Write outputs under ./playground/<current-task-id>/ and describe them in your final reply.
</teamhub-commands>`;
}

function renderTeamHubCommands(
  input: Exclude<
    ExecutionContextDeveloperInstructionsInput,
    { readonly contextKind: "meta" }
  >,
  tier: InstructionTier,
  shellDialect: ShellDialect,
): string {
  if (tier === "minimal")
    return renderMinimalTeamHubCommands(input, shellDialect);
  if (tier === "compact")
    return renderCompactTeamHubCommands(input, shellDialect);
  const isWindows = isWindowsShellDialect(shellDialect);
  const common = `${
    isWindows
      ? `Use teamhub through your ${shellDialect === "windows-pi" ? "`powershell`" : "shell"} tool for internal business operations. teamhub --help and teamhub <domain> <action> --help describe the static command catalog, not current permissions; TeamHub checks current authority on every request. Use single-quoted flags for short text (especially with $ like 'ARR is $6.4M', since double quotes expand $6 to empty), write a UTF-8 file and pass --file <path> (or --message-file / --questions-file / --arguments-file <path>) for multi-line text, JSON, or text with quotes/backticks/$, and pass --json for structured results.`
      : `Use teamhub through your shell for internal business operations. teamhub --help and teamhub <domain> <action> --help describe the static command catalog, not current permissions; TeamHub checks current authority on every request. Use ordinary flags for text and business identifiers, --file - for a body from stdin, and --json for structured results.`
  } Credentials are installed by the Runtime; never read, log, copy or override them. Internal commands do not need MCP discovery; external MCP tools remain separate.
For commands that expose --operation-id, use a unique ID for each logical write. After an unknown TeamHub HTTP outcome, rerun the exact command with the same input and the operation ID the error printed: TeamHub returns the original result instead of writing twice. Without --operation-id every run is a new write.${input.connectedApps ? CONNECTED_APP_WRITES : ""} An operation ID does not replace CAS.`;
  if (input.contextKind === "document")
    return `<teamhub-commands>\n${common}
Use the exact thread ID supplied in this input. Read with teamhub docs comment get <thread-id>, reply with teamhub docs comment reply <thread-id> --content ${isWindows ? "'Your reply'" : '"Your reply"'}, and apply an explicitly requested text change with teamhub docs comment replace <thread-id> --content ${isWindows ? "'Replacement text'" : '"Replacement text"'}. Do not send Room messages from this Context.
teamhub docs comment reply <current-thread-id> --operation-id <unique-reply-id> --content ${isWindows ? "'Your reply'" : '"Your reply"'} --json
</teamhub-commands>`;
  return `<teamhub-commands>\n${common}
In a Task you don't send messages or create Documents, Rooms, or Tasks; TeamHub refuses them. Posting authorization or connection cards (such as teamhub browser connect or teamhub computer permissions request) is allowed and is separate from sending chat messages. Read with teamhub message read, teamhub docs get, and teamhub docs list; edit an existing Document only when the Task asks for it. Write outputs under ./playground/<current-task-id>/ and describe them in your final reply.
</teamhub-commands>`;
}
