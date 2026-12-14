// Zero-LLM deterministic compaction fallback for constrained local models in
// the managed Pi extension (staged alongside extensions/pi-mcp.mjs).

import { isPlainRecord, nonNegativeSafeInt } from "./pi-ui-obs-meta.mjs";

const LOCAL_COMPACTION_HEADER =
  "Zero-LLM local compaction (older turns condensed deterministically without a model call):";
const MAX_SUMMARY_CHARS = 3200;
const MAX_CARRIED_PREVIOUS_SUMMARY_CHARS = 1000;
const MAX_USER_MESSAGES = 4;
const MAX_USER_MESSAGE_CHARS = 260;
const MAX_ACTIONS = 12;
const MAX_COMMAND_HEAD_CHARS = 80;
const MAX_TARGET_CHARS = 80;
const MAX_ERROR_SNIPPET_CHARS = 100;
const MAX_ASSISTANT_PROSE = 2;
const MAX_ASSISTANT_PROSE_CHARS = 200;
const MAX_RENDERED_READ_FILES = 20;
const MAX_RENDERED_MODIFIED_FILES = 20;
const TOOL_OUTPUT_PATH_PATTERN = /playground\/\.tool-output\/[0-9a-f]+\.txt/gu;
const READ_FILES_BLOCK_PATTERN = /<read-files>[\s\S]*?<\/read-files>/gu;
const MODIFIED_FILES_BLOCK_PATTERN =
  /<modified-files>[\s\S]*?<\/modified-files>/gu;
const MESSAGE_ID_PATTERN = /message_id=[^\s,;)\]]+/u;
const PIPEFAIL_PREFIX_PATTERN =
  /^if \[ -n "\$\{BASH_VERSION:-\}\$\{ZSH_VERSION:-\}" \]; then set -o pipefail; fi\r?\n/u;

function safeSlicePrefix(text, len) {
  if (len <= 0) return "";
  if (len >= text.length) return text;
  const code = text.charCodeAt(len - 1);
  return code >= 0xd800 && code <= 0xdbff
    ? text.slice(0, len - 1)
    : text.slice(0, len);
}

function safeSliceSuffix(text, len) {
  if (len <= 0) return "";
  if (len >= text.length) return text;
  const start = text.length - len;
  const code = text.charCodeAt(start);
  return code >= 0xdc00 && code <= 0xdfff
    ? text.slice(start + 1)
    : text.slice(start);
}

function extractMessageText(content) {
  if (typeof content === "string") {
    return content.trim();
  }
  if (Array.isArray(content)) {
    return content
      .filter((part) => part?.type === "text" && typeof part.text === "string")
      .map((part) => part.text.trim())
      .filter(Boolean)
      .join(" ");
  }
  return "";
}

function collapseSingleLine(text) {
  return typeof text === "string" ? text.replace(/\s+/gu, " ").trim() : "";
}

function capSingleLine(text, maxChars) {
  const collapsed = collapseSingleLine(text);
  if (!collapsed || collapsed.length <= maxChars) {
    return collapsed;
  }
  if (maxChars <= 3) {
    return safeSlicePrefix(collapsed, maxChars);
  }
  return `${safeSlicePrefix(collapsed, maxChars - 3)}...`;
}

function capUserMessage(text) {
  const collapsed = collapseSingleLine(text);
  if (!collapsed) {
    return "";
  }
  if (collapsed.length <= MAX_USER_MESSAGE_CHARS) {
    return collapsed;
  }
  const msgIdMatch = MESSAGE_ID_PATTERN.exec(collapsed);
  const base = `${safeSlicePrefix(collapsed, MAX_USER_MESSAGE_CHARS - 3)}...`;
  if (!msgIdMatch || base.includes(msgIdMatch[0])) {
    return base;
  }
  const suffix = `... (${msgIdMatch[0]})`;
  if (suffix.length >= MAX_USER_MESSAGE_CHARS) {
    return safeSlicePrefix(msgIdMatch[0], MAX_USER_MESSAGE_CHARS);
  }
  const headLen = MAX_USER_MESSAGE_CHARS - suffix.length;
  return `${safeSlicePrefix(collapsed, headLen)}${suffix}`;
}

function serializeCompactionFileOps(fileOps) {
  if (!isPlainRecord(fileOps)) {
    return { readFiles: [], modifiedFiles: [] };
  }
  const modifiedSet = new Set();
  for (const bucket of [fileOps.written, fileOps.edited]) {
    if (bucket instanceof Set || Array.isArray(bucket)) {
      for (const filePath of bucket) {
        if (typeof filePath === "string" && filePath) {
          modifiedSet.add(filePath);
        }
      }
    }
  }
  const readSet = new Set();
  if (fileOps.read instanceof Set || Array.isArray(fileOps.read)) {
    for (const filePath of fileOps.read) {
      if (
        typeof filePath === "string" &&
        filePath &&
        !modifiedSet.has(filePath)
      ) {
        readSet.add(filePath);
      }
    }
  }
  return {
    readFiles: [...readSet].sort(),
    modifiedFiles: [...modifiedSet].sort(),
  };
}

function capCarriedPreviousSummary(rawSummary, limit) {
  if (typeof rawSummary !== "string" || limit <= 0) {
    return "";
  }
  let cleaned = rawSummary
    .replace(READ_FILES_BLOCK_PATTERN, "")
    .replace(MODIFIED_FILES_BLOCK_PATTERN, "")
    .replace(/\r\n/gu, "\n")
    .trim();
  while (cleaned.startsWith(LOCAL_COMPACTION_HEADER)) {
    cleaned = cleaned.slice(LOCAL_COMPACTION_HEADER.length).trimStart();
  }
  cleaned = cleaned.replace(/\n{3,}/gu, "\n\n").trim();
  if (!cleaned) {
    return "";
  }
  if (cleaned.length <= limit) {
    return cleaned;
  }
  let tail = safeSliceSuffix(cleaned, limit);
  const firstNewline = tail.indexOf("\n");
  if (firstNewline >= 0 && firstNewline < Math.floor(tail.length / 2)) {
    tail = tail.slice(firstNewline + 1);
  }
  return tail.trimStart();
}

function compactToolTarget(toolName, args) {
  if (!isPlainRecord(args)) {
    return "";
  }
  if (typeof args.path === "string" && args.path.trim()) {
    return capSingleLine(args.path, MAX_TARGET_CHARS);
  }
  if (typeof args.file_path === "string" && args.file_path.trim()) {
    return capSingleLine(args.file_path, MAX_TARGET_CHARS);
  }
  if (typeof args.command === "string" && args.command.trim()) {
    const command =
      toolName === "bash"
        ? args.command.replace(PIPEFAIL_PREFIX_PATTERN, "")
        : args.command;
    return capSingleLine(command, MAX_COMMAND_HEAD_CHARS);
  }
  if (typeof args.query === "string" && args.query.trim()) {
    return capSingleLine(args.query, MAX_TARGET_CHARS);
  }
  if (typeof args.url === "string" && args.url.trim()) {
    return capSingleLine(args.url, MAX_TARGET_CHARS);
  }
  if (typeof args.pattern === "string" && args.pattern.trim()) {
    return capSingleLine(args.pattern, MAX_TARGET_CHARS);
  }
  return "";
}

function extractToolOutputPaths(text) {
  if (typeof text !== "string" || !text.includes("playground/.tool-output/")) {
    return [];
  }
  const seen = new Set();
  for (const match of text.matchAll(TOOL_OUTPUT_PATH_PATTERN)) {
    seen.add(match[0]);
    if (seen.size >= 2) {
      break;
    }
  }
  return [...seen];
}

function formatActionEntry(entry) {
  const target = entry.target ? `(${entry.target})` : "";
  const pathsPart =
    entry.toolOutputPaths.length > 0
      ? ` [saved: ${entry.toolOutputPaths.join(", ")}]`
      : "";
  const errorPart =
    entry.status === "error" && entry.errorSnippet
      ? ` - ${entry.errorSnippet}`
      : "";
  return `${entry.toolName}${target}: ${entry.status}${pathsPart}${errorPart}`;
}

function renderFileListBlock(tag, files, omittedCount) {
  if (files.length === 0) {
    return "";
  }
  const lines =
    omittedCount > 0
      ? [`... (+${omittedCount} earlier files)`, ...files]
      : files;
  return `<${tag}>\n${lines.join("\n")}\n</${tag}>`;
}

function renderLocalCompactionSummary({
  carried,
  users,
  actions,
  prose,
  renderedReadFiles,
  omittedReadCount,
  renderedModifiedFiles,
  omittedModifiedCount,
}) {
  const sections = [LOCAL_COMPACTION_HEADER];
  if (carried) {
    sections.push(`Previous summary:\n${carried}`);
  }
  if (users.length > 0) {
    sections.push(
      `Recent user messages:\n${users.map((line) => `- ${line}`).join("\n")}`,
    );
  }
  if (actions.length > 0) {
    sections.push(
      `Recent tool calls:\n${actions.map((line) => `- ${line}`).join("\n")}`,
    );
  }
  if (prose.length > 0) {
    sections.push(
      `Recent assistant notes:\n${prose.map((line) => `- ${line}`).join("\n")}`,
    );
  }
  const readBlock = renderFileListBlock(
    "read-files",
    renderedReadFiles,
    omittedReadCount,
  );
  if (readBlock) {
    sections.push(readBlock);
  }
  const modifiedBlock = renderFileListBlock(
    "modified-files",
    renderedModifiedFiles,
    omittedModifiedCount,
  );
  if (modifiedBlock) {
    sections.push(modifiedBlock);
  }
  return sections.join("\n\n");
}

/**
 * Deterministic zero-LLM compaction fallback for managed local models: when
 * Pi's automatic compaction triggers (and UI receipt compaction did not apply),
 * condenses older messages into a bounded factual digest without a model call.
 */
export function buildZeroLlmLocalCompaction(event, _ctx, opts = {}) {
  const enabled = opts.enabled ?? false;
  if (!enabled || !event?.preparation || event?.reason === "manual") {
    return undefined;
  }
  const prep = event.preparation;
  const toSummarize = Array.isArray(prep.messagesToSummarize)
    ? prep.messagesToSummarize
    : [];
  const turnPrefix =
    prep.isSplitTurn && Array.isArray(prep.turnPrefixMessages)
      ? prep.turnPrefixMessages
      : [];
  const allMessages = [...toSummarize, ...turnPrefix];
  const rawPreviousSummary =
    typeof prep.previousSummary === "string" ? prep.previousSummary.trim() : "";
  if (allMessages.length === 0 && !rawPreviousSummary) {
    return undefined;
  }

  const userMessages = [];
  const assistantProse = [];
  const actionEntries = [];
  const actionByCallId = new Map();

  for (const msg of allMessages) {
    if (!isPlainRecord(msg)) {
      continue;
    }
    if (msg.role === "user") {
      const capped = capUserMessage(extractMessageText(msg.content));
      if (capped) {
        userMessages.push(capped);
      }
      continue;
    }
    if (msg.role === "assistant") {
      const text = capSingleLine(
        extractMessageText(msg.content),
        MAX_ASSISTANT_PROSE_CHARS,
      );
      if (text) {
        assistantProse.push(text);
      }
      if (Array.isArray(msg.content)) {
        for (const block of msg.content) {
          if (block?.type !== "toolCall") {
            continue;
          }
          const toolName =
            typeof block.name === "string" && block.name.trim()
              ? block.name.trim()
              : "tool";
          const entry = {
            toolName,
            target: compactToolTarget(toolName, block.arguments),
            status: "ok",
            toolOutputPaths: [],
            errorSnippet: "",
          };
          actionEntries.push(entry);
          if (typeof block.id === "string" && block.id) {
            actionByCallId.set(block.id, entry);
          }
        }
      }
      continue;
    }
    if (msg.role === "toolResult") {
      const callId = typeof msg.toolCallId === "string" ? msg.toolCallId : "";
      const resultText = extractMessageText(msg.content);
      const status = msg.isError === true ? "error" : "ok";
      const toolOutputPaths = extractToolOutputPaths(resultText);
      const errorSnippet =
        status === "error"
          ? capSingleLine(resultText, MAX_ERROR_SNIPPET_CHARS)
          : "";
      const matched = callId ? actionByCallId.get(callId) : undefined;
      if (matched) {
        matched.status = status;
        matched.toolOutputPaths = toolOutputPaths;
        matched.errorSnippet = errorSnippet;
      } else {
        const toolName =
          typeof msg.toolName === "string" && msg.toolName.trim()
            ? msg.toolName.trim()
            : "tool";
        actionEntries.push({
          toolName,
          target: "",
          status,
          toolOutputPaths,
          errorSnippet,
        });
      }
    }
  }

  let carried = capCarriedPreviousSummary(
    rawPreviousSummary,
    MAX_CARRIED_PREVIOUS_SUMMARY_CHARS,
  );
  const users = userMessages.slice(-MAX_USER_MESSAGES);
  const actions = actionEntries.slice(-MAX_ACTIONS).map(formatActionEntry);
  const prose = assistantProse.slice(-MAX_ASSISTANT_PROSE);
  const { readFiles, modifiedFiles } = serializeCompactionFileOps(prep.fileOps);
  const renderedReadFiles = readFiles.slice(-MAX_RENDERED_READ_FILES);
  let omittedReadCount = readFiles.length - renderedReadFiles.length;
  const renderedModifiedFiles = modifiedFiles.slice(
    -MAX_RENDERED_MODIFIED_FILES,
  );
  let omittedModifiedCount =
    modifiedFiles.length - renderedModifiedFiles.length;

  const renderCurrent = () =>
    renderLocalCompactionSummary({
      carried,
      users,
      actions,
      prose,
      renderedReadFiles,
      omittedReadCount,
      renderedModifiedFiles,
      omittedModifiedCount,
    });

  let summary = renderCurrent();

  while (summary.length > MAX_SUMMARY_CHARS) {
    const overflow = summary.length - MAX_SUMMARY_CHARS;
    if (carried.length > 0) {
      const nextLen = carried.length - overflow;
      carried =
        nextLen >= 40 ? capCarriedPreviousSummary(carried, nextLen) : "";
    } else if (actions.length > 0) {
      actions.shift();
    } else if (prose.length > 0) {
      prose.shift();
    } else if (renderedReadFiles.length > 0) {
      renderedReadFiles.shift();
      omittedReadCount += 1;
    } else if (renderedModifiedFiles.length > 0) {
      renderedModifiedFiles.shift();
      omittedModifiedCount += 1;
    } else if (users.length > 1) {
      users.shift();
    } else {
      summary = safeSlicePrefix(summary, MAX_SUMMARY_CHARS);
      break;
    }
    summary = renderCurrent();
  }

  return {
    summary,
    firstKeptEntryId: prep.firstKeptEntryId,
    tokensBefore: nonNegativeSafeInt(prep.tokensBefore) ?? 0,
    details: {
      zeroLlmLocalCompaction: true,
      summarizedMessages: allMessages.length,
      readFiles,
      modifiedFiles,
    },
  };
}
