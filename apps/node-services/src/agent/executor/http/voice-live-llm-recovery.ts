import { isRecord } from "@linger/service-kit";

export interface VoiceLiveTurnToolCall {
  readonly name: string;
  readonly arguments_json: string;
}

export interface VoiceLiveTurnOutput {
  readonly speech: string;
  readonly tool_calls: readonly VoiceLiveTurnToolCall[];
}

function stripOuterCodeFence(text: string): string {
  const trimmed = text.trim();
  const match = /^```(?:json)?[ \t]*\r?\n([\s\S]*?)\r?\n?```$/iu.exec(trimmed);
  return match ? match[1]!.trim() : trimmed;
}

/**
 * Strictly parses a voice-live structured turn response via `JSON.parse` (with
 * minimal outer markdown code-fence unwrapping). Rejects non-JSON prose,
 * truncated JSON, unknown fields, unlisted tool names, and malformed or
 * non-object `arguments_json`.
 */
export function parseVoiceLiveTurnOutput(
  rawText: string,
  allowedToolNames: ReadonlySet<string>,
): VoiceLiveTurnOutput | undefined {
  const cleaned = stripOuterCodeFence(rawText);
  if (!cleaned) return undefined;
  let parsed: unknown;
  try {
    parsed = JSON.parse(cleaned);
  } catch {
    return undefined;
  }
  if (!isRecord(parsed)) return undefined;
  if (typeof parsed.speech !== "string" || !Array.isArray(parsed.tool_calls)) {
    return undefined;
  }
  for (const key of Object.keys(parsed)) {
    if (key !== "speech" && key !== "tool_calls") return undefined;
  }
  const toolCalls: VoiceLiveTurnToolCall[] = [];
  for (const entry of parsed.tool_calls) {
    if (!isRecord(entry)) return undefined;
    for (const key of Object.keys(entry)) {
      if (key !== "name" && key !== "arguments_json") return undefined;
    }
    if (
      typeof entry.name !== "string" ||
      entry.name.trim().length === 0 ||
      typeof entry.arguments_json !== "string"
    ) {
      return undefined;
    }
    if (!allowedToolNames.has(entry.name)) {
      return undefined;
    }
    let parsedArgs: unknown;
    try {
      parsedArgs = JSON.parse(entry.arguments_json);
    } catch {
      return undefined;
    }
    if (!isRecord(parsedArgs)) {
      return undefined;
    }
    toolCalls.push({
      name: entry.name,
      arguments_json: entry.arguments_json,
    });
  }
  return { speech: parsed.speech, tool_calls: toolCalls };
}

const OPEN_THINK_OR_TOOL_RE = /<(?:think(?:\s[^>]*)?|tool_call\s*)>/giu;
const CLOSE_THINK_RE = /<\/think\s*>/giu;
const CLOSE_TOOL_CALL_RE = /<\/tool_call\s*>/giu;
const GREEDY_ORPHAN_THINK_CLOSE_RE = /^[\s\S]*<\/think\s*>/iu;
const UNCLOSED_THINK_TAIL_RE = /<think\b[\s\S]*$/iu;
const BROKEN_JSON_PREFIX_RE = /^(?:```(?:json)?[ \t]*\r?\n)?\s*\{/iu;
const STRAY_TOOL_MARKUP_RE =
  /<\/?tool_call\b|<\/?function(?:\s*=|\s*>)|<\/?parameter(?:\s*=|\s*>)/iu;
const XML_FUNCTION_BLOCK_RE =
  /^<function\s*=\s*([^>]+?)>([\s\S]*?)<\/function\s*>$/iu;
const JSON_NUMBER_RE = /^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?$/u;

function extractOutsideSegmentsAndToolCalls(rawText: string):
  | {
      readonly outsideSegments: string[];
      readonly toolCallBodies: string[];
    }
  | undefined {
  const openRe = new RegExp(OPEN_THINK_OR_TOOL_RE.source, "giu");
  const closeThinkRe = new RegExp(CLOSE_THINK_RE.source, "giu");
  const closeToolRe = new RegExp(CLOSE_TOOL_CALL_RE.source, "giu");

  const outsideSegments: string[] = [""];
  const toolCallBodies: string[] = [];
  let pos = 0;

  while (pos < rawText.length) {
    openRe.lastIndex = pos;
    const openMatch = openRe.exec(rawText);
    if (!openMatch) {
      outsideSegments[outsideSegments.length - 1] += rawText.slice(pos);
      break;
    }
    outsideSegments[outsideSegments.length - 1] += rawText.slice(
      pos,
      openMatch.index,
    );
    const tagLower = openMatch[0].toLowerCase();
    const afterOpen = openRe.lastIndex;

    if (tagLower.startsWith("<think")) {
      closeThinkRe.lastIndex = afterOpen;
      const closeThink = closeThinkRe.exec(rawText);
      if (!closeThink) {
        // Unclosed <think> runs to EOF so reasoning never leaks or fires tools.
        outsideSegments[outsideSegments.length - 1] += " ";
        break;
      }
      outsideSegments[outsideSegments.length - 1] += " ";
      pos = closeThinkRe.lastIndex;
      continue;
    }

    closeToolRe.lastIndex = afterOpen;
    const closeTool = closeToolRe.exec(rawText);
    if (!closeTool) {
      return undefined;
    }
    toolCallBodies.push(rawText.slice(afterOpen, closeTool.index));
    outsideSegments.push("");
    pos = closeToolRe.lastIndex;
  }

  // Strip orphan closing </think> tags (including repeated closing tags from
  // template-prefilled reasoning) strictly on outside segments so literal
  // </think> text inside <tool_call> parameters is never truncated.
  let lastOrphanThinkSegIdx = -1;
  for (let i = outsideSegments.length - 1; i >= 0; i -= 1) {
    if (/<\/think\s*>/iu.test(outsideSegments[i]!)) {
      lastOrphanThinkSegIdx = i;
      break;
    }
  }
  let keptOutside = outsideSegments;
  let keptToolBodies = toolCallBodies;
  if (lastOrphanThinkSegIdx >= 0) {
    const trimmedSegment = outsideSegments[lastOrphanThinkSegIdx]!.replace(
      GREEDY_ORPHAN_THINK_CLOSE_RE,
      " ",
    );
    keptOutside = [
      trimmedSegment,
      ...outsideSegments.slice(lastOrphanThinkSegIdx + 1),
    ];
    keptToolBodies = toolCallBodies.slice(lastOrphanThinkSegIdx);
  }

  for (let i = 0; i < keptOutside.length; i += 1) {
    keptOutside[i] = keptOutside[i]!.replace(UNCLOSED_THINK_TAIL_RE, " ");
  }

  return { outsideSegments: keptOutside, toolCallBodies: keptToolBodies };
}

function normalizeXmlParameterValue(rawValue: string): string {
  return rawValue.replace(/^\r?\n/u, "").replace(/\r?\n$/u, "");
}

function resolveSchemaPropertyType(
  toolSchema: Readonly<Record<string, unknown>> | undefined,
  key: string,
): string | undefined {
  if (!toolSchema || !isRecord(toolSchema.properties)) return undefined;
  const prop = toolSchema.properties[key];
  if (!isRecord(prop) || typeof prop.type !== "string") return undefined;
  return prop.type;
}

function coerceXmlParameterValue(
  value: string,
  declaredType: string | undefined,
): unknown {
  if (declaredType === "string") {
    return value;
  }
  const trimmed = value.trim();
  if (declaredType === "boolean") {
    if (trimmed === "true") return true;
    if (trimmed === "false") return false;
    return value;
  }
  if (declaredType === "integer" || declaredType === "number") {
    if (JSON_NUMBER_RE.test(trimmed)) {
      const num = Number(trimmed);
      if (
        Number.isFinite(num) &&
        (declaredType !== "integer" || Number.isSafeInteger(num))
      ) {
        return num;
      }
    }
    return value;
  }
  if (declaredType === "array") {
    if (trimmed.startsWith("[")) {
      try {
        const parsed: unknown = JSON.parse(trimmed);
        if (Array.isArray(parsed)) return parsed;
      } catch {
        return value;
      }
    }
    return value;
  }
  if (declaredType === "object") {
    if (trimmed.startsWith("{")) {
      try {
        const parsed: unknown = JSON.parse(trimmed);
        if (isRecord(parsed)) return parsed;
      } catch {
        return value;
      }
    }
    return value;
  }
  if (trimmed === "true") return true;
  if (trimmed === "false") return false;
  if (trimmed === "null") return null;
  if (JSON_NUMBER_RE.test(trimmed)) {
    const num = Number(trimmed);
    const isIntegerLiteral = /^-?(?:0|[1-9]\d*)$/u.test(trimmed);
    if (
      Number.isFinite(num) &&
      (!isIntegerLiteral || Number.isSafeInteger(num))
    ) {
      return num;
    }
  }
  if (trimmed.startsWith("{") || trimmed.startsWith("[")) {
    try {
      const parsed: unknown = JSON.parse(trimmed);
      if (isRecord(parsed) || Array.isArray(parsed)) return parsed;
    } catch {
      return value;
    }
  }
  return value;
}

function parseXmlFunctionParameters(
  fnBody: string,
  toolSchema: Readonly<Record<string, unknown>> | undefined,
): Record<string, unknown> | undefined {
  const args = Object.create(null) as Record<string, unknown>;
  const paramOpenRe = /<parameter\s*=\s*([^>]+?)>/giuy;
  const paramCloseRe = /<\/parameter\s*>/giu;
  const nestedParamOpenRe = /<parameter\s*=/iu;
  const len = fnBody.length;
  let pos = 0;

  while (pos < len) {
    while (pos < len && /\s/u.test(fnBody[pos]!)) {
      pos += 1;
    }
    if (pos >= len) break;
    paramOpenRe.lastIndex = pos;
    const openMatch = paramOpenRe.exec(fnBody);
    if (!openMatch || openMatch.index !== pos) {
      return undefined;
    }
    const key = openMatch[1]!.trim();
    if (
      !key ||
      /[\s<>]/u.test(key) ||
      key === "__proto__" ||
      key === "constructor" ||
      key === "prototype"
    ) {
      return undefined;
    }
    const valueStart = paramOpenRe.lastIndex;
    paramCloseRe.lastIndex = valueStart;
    const closeMatch = paramCloseRe.exec(fnBody);
    if (!closeMatch) {
      return undefined;
    }
    const rawValue = fnBody.slice(valueStart, closeMatch.index);
    if (nestedParamOpenRe.test(rawValue)) {
      return undefined;
    }
    const normalizedValue = normalizeXmlParameterValue(rawValue);
    const declaredType = resolveSchemaPropertyType(toolSchema, key);
    args[key] = coerceXmlParameterValue(normalizedValue, declaredType);
    pos = paramCloseRe.lastIndex;
  }

  return args;
}

function parseSingleXmlToolCall(
  rawInner: string,
  allowedToolNames: ReadonlySet<string>,
  toolParameterSchemas?: ReadonlyMap<string, Readonly<Record<string, unknown>>>,
): VoiceLiveTurnToolCall | undefined {
  const inner = rawInner.trim();
  if (!inner) return undefined;

  const fnMatch = XML_FUNCTION_BLOCK_RE.exec(inner);
  if (fnMatch) {
    const name = fnMatch[1]!.trim();
    if (!name || !allowedToolNames.has(name)) {
      return undefined;
    }
    const argsObj = parseXmlFunctionParameters(
      fnMatch[2]!,
      toolParameterSchemas?.get(name),
    );
    if (!argsObj) {
      return undefined;
    }
    let serialized: string;
    let reparsed: unknown;
    try {
      serialized = JSON.stringify(argsObj);
      reparsed = JSON.parse(serialized);
    } catch {
      return undefined;
    }
    if (!isRecord(reparsed)) {
      return undefined;
    }
    return { name, arguments_json: serialized };
  }

  const jsonCandidate = stripOuterCodeFence(inner);
  if (!jsonCandidate.startsWith("{")) {
    return undefined;
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(jsonCandidate);
  } catch {
    return undefined;
  }
  if (!isRecord(parsed) || typeof parsed.name !== "string") {
    return undefined;
  }
  const name = parsed.name.trim();
  if (!name || !allowedToolNames.has(name)) {
    return undefined;
  }
  let argsObj: Record<string, unknown>;
  if (typeof parsed.arguments === "string") {
    let parsedArgs: unknown;
    try {
      parsedArgs = JSON.parse(parsed.arguments);
    } catch {
      return undefined;
    }
    if (!isRecord(parsedArgs)) {
      return undefined;
    }
    argsObj = parsedArgs;
  } else if (isRecord(parsed.arguments)) {
    argsObj = parsed.arguments;
  } else {
    return undefined;
  }
  let serialized: string;
  try {
    serialized = JSON.stringify(argsObj);
  } catch {
    return undefined;
  }
  return { name, arguments_json: serialized };
}

/**
 * Narrow fallback parser for older/unconstrained local models that emit Qwen
 * native `<tool_call>` markup instead of the structured JSON turn schema.
 * Requires at least one well-formed, allowlisted `<tool_call>` block and
 * rejects any malformed, unclosed, or unlisted tool call wholesale.
 */
export function parseVoiceLiveTurnXmlFallback(
  rawText: string,
  allowedToolNames: ReadonlySet<string>,
  toolParameterSchemas?: ReadonlyMap<string, Readonly<Record<string, unknown>>>,
): VoiceLiveTurnOutput | undefined {
  if (!rawText) return undefined;
  const extracted = extractOutsideSegmentsAndToolCalls(rawText);
  if (!extracted || extracted.toolCallBodies.length === 0) {
    return undefined;
  }
  if (BROKEN_JSON_PREFIX_RE.test(extracted.outsideSegments[0]!.trimStart())) {
    return undefined;
  }
  const withoutToolCalls = extracted.outsideSegments.join(" ");
  if (STRAY_TOOL_MARKUP_RE.test(withoutToolCalls)) {
    return undefined;
  }
  const toolCalls: VoiceLiveTurnToolCall[] = [];
  for (const body of extracted.toolCallBodies) {
    const parsedCall = parseSingleXmlToolCall(
      body,
      allowedToolNames,
      toolParameterSchemas,
    );
    if (!parsedCall) {
      return undefined;
    }
    toolCalls.push(parsedCall);
  }
  if (toolCalls.length === 0) {
    return undefined;
  }
  const speech = withoutToolCalls.replace(/\s+/gu, " ").trim();
  return { speech, tool_calls: toolCalls };
}

function decodeJsonSingleEscape(ch: string): string | undefined {
  switch (ch) {
    case '"':
    case "\\":
    case "/":
      return ch;
    case "b":
      return "\b";
    case "f":
      return "\f";
    case "n":
      return "\n";
    case "r":
      return "\r";
    case "t":
      return "\t";
    default:
      return undefined;
  }
}

function isJsonWhitespace(ch: string): boolean {
  return ch === " " || ch === "\t" || ch === "\n" || ch === "\r";
}

function isHexDigit(ch: string): boolean {
  const code = ch.charCodeAt(0);
  return (
    (code >= 0x30 && code <= 0x39) ||
    (code >= 0x41 && code <= 0x46) ||
    (code >= 0x61 && code <= 0x66)
  );
}

function isJsonPrimitiveChar(ch: string): boolean {
  const code = ch.charCodeAt(0);
  return (
    (code >= 0x30 && code <= 0x39) ||
    (code >= 0x41 && code <= 0x5a) ||
    (code >= 0x61 && code <= 0x7a) ||
    ch === "." ||
    ch === "+" ||
    ch === "-"
  );
}

type JsonExtractorState =
  | "seeking_root"
  | "skip_fence_header"
  | "expect_key_or_end"
  | "in_key"
  | "expect_colon"
  | "expect_value"
  | "in_target_string"
  | "skip_string"
  | "skip_nested"
  | "skip_primitive"
  | "expect_comma_or_end"
  | "done";

/**
 * Incrementally extracts and decodes the string value of one top-level JSON
 * object property (such as `"speech"`) from arbitrarily chunked LLM deltas.
 * Skips nested objects/arrays at depth >= 1 and enforces strict RFC 8259 JSON
 * escape parity with `JSON.parse`.
 */
export class StreamingJsonStringFieldExtractor {
  readonly #fieldName: string;
  #state: JsonExtractorState = "seeking_root";
  #fenceTicks = 0;
  #fenceSkipped = false;
  #fenceHeader = "";
  #keyBuf = "";
  #matchedKey = false;
  #escapeMode: "none" | "backslash" | "unicode" = "none";
  #unicodeHex = "";
  #pendingHighSurrogate: number | undefined;
  #skipEscaped = false;
  #skipDepth = 0;
  #inNestedString = false;
  #nestedEscaped = false;

  constructor(fieldName: string) {
    this.#fieldName = fieldName;
  }

  push(chunk: string): string {
    if (!chunk || this.#state === "done") return "";
    let emitted = "";
    const emitTarget = (text: string) => {
      emitted += text;
    };
    const emitKey = (text: string) => {
      this.#keyBuf += text;
    };

    for (let i = 0; i < chunk.length; i += 1) {
      const ch = chunk[i]!;
      switch (this.#state) {
        case "done":
          return emitted;
        case "seeking_root":
          if (this.#fenceTicks > 0) {
            if (ch === "`") {
              this.#fenceTicks += 1;
              if (this.#fenceTicks === 3) {
                this.#fenceTicks = 0;
                this.#fenceHeader = "";
                this.#state = "skip_fence_header";
              }
            } else {
              this.#state = "done";
            }
          } else if (isJsonWhitespace(ch)) {
            break;
          } else if (ch === "{") {
            this.#state = "expect_key_or_end";
          } else if (ch === "`" && !this.#fenceSkipped) {
            this.#fenceTicks = 1;
          } else {
            this.#state = "done";
          }
          break;
        case "skip_fence_header":
          if (ch === "\n") {
            if (/^(?:json)?[ \t]*\r?$/iu.test(this.#fenceHeader)) {
              this.#fenceSkipped = true;
              this.#state = "seeking_root";
            } else {
              this.#state = "done";
            }
          } else if (this.#fenceHeader.length < 32) {
            this.#fenceHeader += ch;
          } else {
            this.#state = "done";
          }
          break;
        case "expect_key_or_end":
          if (isJsonWhitespace(ch)) break;
          if (ch === '"') {
            this.#keyBuf = "";
            this.#resetStringDecode();
            this.#state = "in_key";
          } else {
            this.#state = "done";
          }
          break;
        case "in_key": {
          const status = this.#consumeStringChar(ch, emitKey);
          if (status === "closed") {
            this.#matchedKey = this.#keyBuf === this.#fieldName;
            this.#state = "expect_colon";
          } else if (status === "invalid") {
            this.#state = "done";
          }
          break;
        }
        case "expect_colon":
          if (isJsonWhitespace(ch)) break;
          this.#state = ch === ":" ? "expect_value" : "done";
          break;
        case "expect_value":
          if (isJsonWhitespace(ch)) break;
          if (ch === '"') {
            if (this.#matchedKey) {
              this.#resetStringDecode();
              this.#state = "in_target_string";
            } else {
              this.#skipEscaped = false;
              this.#state = "skip_string";
            }
          } else if (ch === "{" || ch === "[") {
            this.#matchedKey = false;
            this.#skipDepth = 1;
            this.#inNestedString = false;
            this.#nestedEscaped = false;
            this.#state = "skip_nested";
          } else if (isJsonPrimitiveChar(ch)) {
            this.#matchedKey = false;
            this.#state = "skip_primitive";
          } else {
            this.#state = "done";
          }
          break;
        case "in_target_string": {
          const status = this.#consumeStringChar(ch, emitTarget);
          if (status === "closed" || status === "invalid") {
            this.#state = "done";
          }
          break;
        }
        case "skip_string":
          if (this.#skipEscaped) {
            this.#skipEscaped = false;
          } else if (ch === "\\") {
            this.#skipEscaped = true;
          } else if (ch === '"') {
            this.#state = "expect_comma_or_end";
          }
          break;
        case "skip_nested":
          if (this.#inNestedString) {
            if (this.#nestedEscaped) {
              this.#nestedEscaped = false;
            } else if (ch === "\\") {
              this.#nestedEscaped = true;
            } else if (ch === '"') {
              this.#inNestedString = false;
            }
          } else if (ch === '"') {
            this.#inNestedString = true;
          } else if (ch === "{" || ch === "[") {
            this.#skipDepth += 1;
          } else if (ch === "}" || ch === "]") {
            this.#skipDepth -= 1;
            if (this.#skipDepth === 0) {
              this.#state = "expect_comma_or_end";
            }
          }
          break;
        case "skip_primitive":
          if (isJsonWhitespace(ch)) {
            this.#state = "expect_comma_or_end";
          } else if (ch === ",") {
            this.#state = "expect_key_or_end";
          } else if (ch === "}") {
            this.#state = "done";
          } else if (!isJsonPrimitiveChar(ch)) {
            this.#state = "done";
          }
          break;
        case "expect_comma_or_end":
          if (isJsonWhitespace(ch)) break;
          this.#state = ch === "," ? "expect_key_or_end" : "done";
          break;
      }
    }
    return emitted;
  }

  #resetStringDecode(): void {
    this.#escapeMode = "none";
    this.#unicodeHex = "";
    this.#pendingHighSurrogate = undefined;
  }

  #flushPendingSurrogate(onEmit: (text: string) => void): void {
    if (this.#pendingHighSurrogate !== undefined) {
      onEmit(String.fromCharCode(this.#pendingHighSurrogate));
      this.#pendingHighSurrogate = undefined;
    }
  }

  #emitCodeUnit(code: number, onEmit: (text: string) => void): void {
    if (this.#pendingHighSurrogate !== undefined) {
      if (code >= 0xdc00 && code <= 0xdfff) {
        onEmit(String.fromCharCode(this.#pendingHighSurrogate, code));
        this.#pendingHighSurrogate = undefined;
        return;
      }
      this.#flushPendingSurrogate(onEmit);
    }
    if (code >= 0xd800 && code <= 0xdbff) {
      this.#pendingHighSurrogate = code;
      return;
    }
    onEmit(String.fromCharCode(code));
  }

  #consumeStringChar(
    ch: string,
    onEmit: (text: string) => void,
  ): "continue" | "closed" | "invalid" {
    if (this.#escapeMode === "unicode") {
      if (!isHexDigit(ch)) {
        this.#escapeMode = "none";
        this.#unicodeHex = "";
        return "invalid";
      }
      this.#unicodeHex += ch;
      if (this.#unicodeHex.length === 4) {
        const code = Number.parseInt(this.#unicodeHex, 16);
        this.#unicodeHex = "";
        this.#escapeMode = "none";
        this.#emitCodeUnit(code, onEmit);
      }
      return "continue";
    }
    if (this.#escapeMode === "backslash") {
      this.#escapeMode = "none";
      if (ch === "u") {
        this.#escapeMode = "unicode";
        this.#unicodeHex = "";
        return "continue";
      }
      const decoded = decodeJsonSingleEscape(ch);
      if (decoded === undefined) {
        return "invalid";
      }
      this.#flushPendingSurrogate(onEmit);
      onEmit(decoded);
      return "continue";
    }
    if (ch === "\\") {
      this.#escapeMode = "backslash";
      return "continue";
    }
    if (ch === '"') {
      this.#flushPendingSurrogate(onEmit);
      return "closed";
    }
    const code = ch.charCodeAt(0);
    if (code < 0x20) {
      return "invalid";
    }
    this.#emitCodeUnit(code, onEmit);
    return "continue";
  }
}

/**
 * Returns the unstreamed suffix of `fullText` only when `streamedText` is an
 * exact prefix of `fullText` (never matching via unanchored substring search).
 */
export function remainingStreamSuffix(
  fullText: string,
  streamedText: string,
): string {
  if (!fullText) return "";
  if (streamedText.length === 0) return fullText;
  return fullText.startsWith(streamedText)
    ? fullText.slice(streamedText.length)
    : "";
}
