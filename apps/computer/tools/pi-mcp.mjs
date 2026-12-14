import { execFile } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import {
  existsSync,
  lstatSync,
  mkdirSync,
  readFileSync,
  renameSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { isAbsolute, join, resolve, sep, win32 } from "node:path";
import {
  buildUiObservationMaskStub,
  extractUiExecObservationMeta,
  isPlainRecord,
  positiveInt,
} from "./pi-ui-obs-meta.mjs";
import { buildZeroLlmUiCompaction as buildZeroLlmUiCompactionImpl } from "./pi-ui-compaction.mjs";
import { buildZeroLlmLocalCompaction as buildZeroLlmLocalCompactionImpl } from "./pi-local-compaction.mjs";
import { registerUiObservationMasking as registerUiObservationMaskingImpl } from "./pi-ui-masking.mjs";
import {
  THINKING_GEAR_REACTION_TOKENS,
  registerThinkingBudgetGears as registerThinkingBudgetGearsImpl,
} from "./pi-think-gears.mjs";
// The Daemon puts the Computer tools on NODE_PATH so Pi can load this
// extension. Node has read it by now; put back the value Pi inherited so the
// commands Pi starts never resolve a package from the tools.
if (process.env.LINGER_PI_INHERITED_NODE_PATH !== undefined) {
  if (process.env.LINGER_PI_INHERITED_NODE_PATH)
    process.env.NODE_PATH = process.env.LINGER_PI_INHERITED_NODE_PATH;
  else delete process.env.NODE_PATH;
  delete process.env.LINGER_PI_INHERITED_NODE_PATH;
}
// The Daemon executable that judges a shell command (bash or PowerShell)
// before Pi runs it; the commands Pi starts do not inherit it.
const shellTextHook = process.env.LINGER_PI_SHELL_TEXT_HOOK;
delete process.env.LINGER_PI_SHELL_TEXT_HOOK;
// The resolved non-WSL Git Bash executable on Windows; consumed at load so
// child processes never inherit it and WSL System32\bash.exe cannot hijack Pi.
const windowsGitBashPath = process.env.LINGER_PI_GIT_BASH_PATH;
delete process.env.LINGER_PI_GIT_BASH_PATH;
// One-shot prefix warm-up pin metadata consumed at extension load; cleared
// immediately so child processes never observe it.
const strataPinEnvRaw = process.env.LINGER_PI_STRATA_PIN;
delete process.env.LINGER_PI_STRATA_PIN;
// Rollout toggles forwarded from the Daemon; consumed once at extension load
// so child shells never inherit internal control variables.
const uiFeaturesEnvRaw = process.env.LINGER_PI_UI_FEATURES;
delete process.env.LINGER_PI_UI_FEATURES;
// Per-text-part tool-output budget the Daemon sets only for managed local
// models; consumed at load so child shells never inherit it.
const toolOutputMaxChars = parseToolOutputMaxChars(
  process.env.LINGER_PI_TOOL_OUTPUT_MAX_CHARS,
);
delete process.env.LINGER_PI_TOOL_OUTPUT_MAX_CHARS;
// Local-model fast-stop toggle for final standalone teamhub send calls;
// consumed at load so child shells never inherit it.
const fastStopEnabled = process.env.LINGER_PI_FAST_STOP === "1";
delete process.env.LINGER_PI_FAST_STOP;
// Local-model zero-LLM deterministic compaction fallback toggle; consumed at
// load so child shells never inherit it.
const zeroLlmLocalCompactionEnabled =
  process.env.LINGER_PI_ZERO_LLM_COMPACTION === "1";
delete process.env.LINGER_PI_ZERO_LLM_COMPACTION;
// Local-model safe bash send rewrite toggle for shell-text-hook; consumed at
// load so child shells never inherit it.
const safeSendRewriteEnabled = process.env.LINGER_PI_SAFE_SEND_REWRITE === "1";
delete process.env.LINGER_PI_SAFE_SEND_REWRITE;

const UI_FEATURE_KEYS = [
  "guide_v2",
  "settle_v2",
  "save_v2",
  "ax_boost",
  "browser_fast",
  "mask",
  "think_gears",
  "micro_prefix",
  "app_hints",
  "pip",
];

/**
 * Reads the canonical boolean map forwarded by Go's computerconfig.UIFeatures
 * (JSON), with a minimal "off" fallback for older daemons or standalone runs.
 */
export function resolveUiFeatures(raw) {
  const features = {};
  for (const key of UI_FEATURE_KEYS) features[key] = true;
  if (typeof raw !== "string") return features;
  const trimmed = raw.trim();
  if (!trimmed) return features;
  if (trimmed.startsWith("{")) {
    try {
      const parsed = JSON.parse(trimmed);
      if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
        for (const key of UI_FEATURE_KEYS) {
          if (typeof parsed[key] === "boolean") features[key] = parsed[key];
        }
        return features;
      }
    } catch {
      return features;
    }
  }
  const lower = trimmed.toLowerCase();
  if (
    lower === "off" ||
    lower === "none" ||
    lower === "false" ||
    lower === "0"
  ) {
    for (const key of UI_FEATURE_KEYS) features[key] = false;
  }
  return features;
}

const activeUiFeatures = resolveUiFeatures(uiFeaturesEnvRaw);

/** Returns the active rollout feature flags resolved when the extension loaded. */
export function getActiveUiFeatures() {
  return { ...activeUiFeatures };
}
// An installed Pi may alias bare package imports to its own version. Resolve
// the pinned public entry by URL so this adapter keeps its shipped API.
const {
  DEFAULT_COMPACTION_SETTINGS,
  SettingsManager,
  buildSessionProjection,
  calculateContextTokens,
  compact,
  convertToLlm,
  createBashToolDefinition,
  createMcpExtension,
  createPowerShellToolDefinition,
  createToolSearchExtension,
  estimateTokens,
  getPowerShellConfig,
  serializeConversation,
} = await import(
  new URL(
    "../node_modules/@earendil-works/pi-coding-agent/dist/bundle/index.js",
    import.meta.url,
  ).href
);

// Pi's built-in powershell tool sets [Console]::OutputEncoding but omits
// $OutputEncoding, so Windows PowerShell 5.1 encodes piped native-command
// stdin as US-ASCII and corrupts non-ASCII text. UTF8Encoding($false) avoids
// a leading BOM on piped stdin.
export const POWERSHELL_UTF8_PREFIX =
  "$OutputEncoding = [System.Text.UTF8Encoding]::new($false); try { [Console]::OutputEncoding = $OutputEncoding } catch {}; try { if (-not [Console]::IsInputRedirected) { [Console]::InputEncoding = $OutputEncoding } } catch {}";

// Overrides Pi's built-in powershell tool on Windows so every PowerShell
// invocation runs with UTF-8 stdin and stdout encoding.
export function registerWindowsPowerShellTool(
  pi,
  {
    platform = process.platform,
    cwd = process.cwd(),
    createToolDefinition = createPowerShellToolDefinition,
    operations,
    fastStop,
  } = {},
) {
  if (
    platform !== "win32" ||
    typeof pi?.registerTool !== "function" ||
    typeof createToolDefinition !== "function"
  ) {
    return false;
  }
  const definition = createToolDefinition(cwd, {
    commandPrefix: POWERSHELL_UTF8_PREFIX,
    ...(operations ? { operations } : {}),
  });
  pi.registerTool(
    fastStop?.enabled
      ? wrapShellToolForFastStop(definition, "powershell", fastStop)
      : definition,
  );
  return true;
}

// Defaults applied to Windows Git Bash invocations so MSYS2 does not rewrite
// native CLI flags such as "/plan" or "/api/v1" into Git install paths and
// stdio stays UTF-8.
export const WINDOWS_BASH_ENV = Object.freeze({
  MSYS_NO_PATHCONV: "1",
  MSYS2_ARG_CONV_EXCL: "*",
  LANG: "C.UTF-8",
  LC_ALL: "C.UTF-8",
});

const WINDOWS_BASH_ENV_KEYS_LOWER = new Set(
  Object.keys(WINDOWS_BASH_ENV).map((key) => key.toLowerCase()),
);

export function applyWindowsBashEnv(env) {
  const cleaned = {};
  for (const [key, value] of Object.entries(env ?? {})) {
    if (!WINDOWS_BASH_ENV_KEYS_LOWER.has(key.toLowerCase())) {
      cleaned[key] = value;
    }
  }
  return {
    ...cleaned,
    ...WINDOWS_BASH_ENV,
  };
}

// Git Bash resolves extensionless `teamhub` before `teamhub.exe`; when
// MSYS_NO_PATHCONV=1 is active, older POSIX `teamhub` shims pass `/c/...`
// script paths to native Windows Node/Electron and fail. Routing `teamhub`
// directly to `teamhub.exe` keeps Git Bash invocations fast and immune to path
// conversion issues across Desktop versions.
export const WINDOWS_BASH_PREFIX =
  'if command -v teamhub.exe >/dev/null 2>&1; then teamhub() { command teamhub.exe "$@"; }; export -f teamhub; fi';

// Overrides Pi's built-in bash tool on Windows so Git Bash runs with MSYS2
// path conversion disabled, UTF-8 locale defaults, explicit shellPath (preventing
// WSL System32\bash.exe hijacking), and direct teamhub.exe dispatch. Pi activates
// the tool only when --tools allows "bash".
export function registerWindowsBashTool(
  pi,
  {
    platform = process.platform,
    cwd = process.cwd(),
    createToolDefinition = createBashToolDefinition,
    shellPath = windowsGitBashPath,
    operations,
    fastStop,
  } = {},
) {
  if (
    platform !== "win32" ||
    typeof pi?.registerTool !== "function" ||
    typeof createToolDefinition !== "function"
  ) {
    return false;
  }
  const resolvedShellPath =
    typeof shellPath === "string" && shellPath.trim()
      ? shellPath.trim()
      : undefined;
  const definition = createToolDefinition(cwd, {
    commandPrefix: WINDOWS_BASH_PREFIX,
    ...(resolvedShellPath ? { shellPath: resolvedShellPath } : {}),
    ...(operations ? { operations } : {}),
    spawnHook: (context) => ({
      ...context,
      env: applyWindowsBashEnv(context.env),
    }),
  });
  pi.registerTool(
    fastStop?.enabled
      ? wrapShellToolForFastStop(definition, "bash", fastStop)
      : definition,
  );
  return true;
}

// This explicit extension uses Pi's public MCP implementation. It does not
// discover ambient configuration or create another Agent execution loop.
// Managed loopback MCP servers (including `computer`) default to direct
// exposure so tool declarations stay identical across prefix warm-up and every
// turn of a Run, while honoring explicit `exposure: "deferred"` entries.
export function loadManagedMcpConfig(configPath) {
  if (!configPath || !isAbsolute(configPath)) {
    throw new Error("Managed Pi MCP configuration is missing");
  }
  const stat = lstatSync(configPath);
  if (!stat.isFile() || stat.isSymbolicLink() || stat.size > 1024 * 1024) {
    throw new Error("Managed Pi MCP configuration is unsafe");
  }
  if (process.platform !== "win32" && (stat.mode & 0o077) !== 0) {
    throw new Error("Managed Pi MCP configuration must be private");
  }
  const parsed = JSON.parse(readFileSync(configPath, "utf8"));
  const servers = Object.entries(parsed.mcpServers ?? {})
    .sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
    .map(([name, config]) => {
      const url = new URL(config.url);
      if (
        config.type !== "http" ||
        url.protocol !== "http:" ||
        url.hostname !== "127.0.0.1" ||
        url.username ||
        url.password ||
        config.command ||
        config.headers ||
        config.auth ||
        config.oauth
      ) {
        throw new Error("Managed Pi MCP requires a bound local proxy");
      }
      const exposure = config.exposure === "deferred" ? "deferred" : "direct";
      const description =
        typeof config.description === "string" && config.description.trim()
          ? config.description.trim()
          : undefined;
      return {
        name,
        config: {
          type: "http",
          url: url.href,
          exposure,
          ...(description ? { description } : {}),
          timeout: config.tool_timeout_sec ?? 180,
        },
        source: configPath,
        scope: "extension",
      };
    });
  return { servers, autoEnableCodemode: false, errors: [] };
}

function isMcpToolName(name) {
  return (
    name.startsWith("mcp__") ||
    name === "list_mcp_resources" ||
    name === "read_mcp_resource"
  );
}

/**
 * Keeps built-in tools in their declared order at the front of the prompt and
 * sorts MCP tools lexicographically at the tail so token-0 tool declarations
 * stay byte-identical across async server connects.
 */
export function sortActiveToolNames(toolNames) {
  const nonMcp = [];
  const mcp = [];
  for (const name of toolNames) {
    if (isMcpToolName(name)) mcp.push(name);
    else nonMcp.push(name);
  }
  mcp.sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
  return [...nonMcp, ...mcp];
}

/**
 * Applies `next` as Pi's active tool list in exact index order. Pi's
 * `AgentSession._applyToolLoadout` keeps already-active tools in their prior
 * order (`[...kept, ...requested]`), so when membership or index order differs
 * we clear the active loadout first and immediately apply `next`.
 */
export function applyOrderedActiveTools(pi, next) {
  if (
    typeof pi?.getActiveTools !== "function" ||
    typeof pi?.setActiveTools !== "function" ||
    !Array.isArray(next)
  ) {
    return false;
  }
  const current = pi.getActiveTools();
  if (
    Array.isArray(current) &&
    current.length === next.length &&
    current.every((name, idx) => name === next[idx])
  ) {
    return false;
  }
  pi.setActiveTools([]);
  pi.setActiveTools(next);
  return true;
}

const TEAMHUB_PROGRAM_PATTERN = /\bteamhub(?:\.(?:exe|cmd))?\b/iu;
const TEAMHUB_SUBCOMMAND_PATTERN = /^[a-z][a-z0-9-]*$/u;

/**
 * Reports whether Pi's Windows powershell tool resolves to Windows PowerShell
 * 5.1 (`powershell.exe`) rather than PowerShell 7 (`pwsh.exe`). Fails open so
 * shell resolution errors never block execution.
 */
export function isWindowsPowerShell51({
  platform = process.platform,
  resolveShell = getPowerShellConfig,
} = {}) {
  if (platform !== "win32" || typeof resolveShell !== "function") {
    return false;
  }
  try {
    const config = resolveShell();
    if (typeof config?.shell !== "string" || !config.shell) {
      return false;
    }
    return win32.basename(config.shell).toLowerCase() === "powershell.exe";
  } catch {
    return false;
  }
}

/**
 * Refuses a bash or powershell call whose TeamHub text the shell would corrupt,
 * by invoking the Daemon's shell-text-hook. Fast-paths skip the hook (and
 * PowerShell 5.1 detection) unless the command names teamhub and contains
 * characters that the target shell can corrupt. When `allowSafeSendRewrite` is
 * enabled for bash, a safe rewrite returned on stdout mutates
 * `event.input.command` in place. A hook that cannot run lets the call proceed.
 */
export async function refuseRewrittenShellText(
  event,
  hook = shellTextHook,
  { isPowerShell51, allowSafeSendRewrite = safeSendRewriteEnabled } = {},
) {
  const command = event?.input?.command;
  if (!hook || typeof command !== "string") {
    return undefined;
  }
  let payload;
  if (event.toolName === "bash") {
    if (!TEAMHUB_PROGRAM_PATTERN.test(command) || !/[$`]/u.test(command)) {
      return undefined;
    }
    payload = {
      tool_name: "bash",
      tool_input: { command },
      ...(allowSafeSendRewrite ? { rewrite_simple_send: true } : {}),
    };
  } else if (event.toolName === "powershell") {
    const hasDollar = command.includes("$");
    const hasHeredoc = command.includes("<<");
    if (
      !TEAMHUB_PROGRAM_PATTERN.test(command) ||
      (!command.includes('"') && !hasHeredoc && !hasDollar)
    ) {
      return undefined;
    }
    const ps51 =
      typeof isPowerShell51 === "function"
        ? Boolean(isPowerShell51())
        : isWindowsPowerShell51();
    if (!ps51 && !hasHeredoc && !hasDollar) {
      return undefined;
    }
    payload = {
      tool_name: "powershell",
      powershell_51: ps51,
      tool_input: { command },
    };
  } else {
    return undefined;
  }
  const outcome = await new Promise((resolve) => {
    const child = execFile(
      hook,
      ["shell-text-hook"],
      { timeout: 10_000, windowsHide: true },
      (error, stdout, stderr) => {
        if (error?.code === 2) {
          const reason = typeof stderr === "string" ? stderr.trim() : "";
          resolve(reason ? { block: true, reason } : undefined);
          return;
        }
        if (!error && event.toolName === "bash" && allowSafeSendRewrite) {
          const trimmedOut = typeof stdout === "string" ? stdout.trim() : "";
          if (trimmedOut) {
            try {
              const parsed = JSON.parse(trimmedOut);
              if (
                isPlainRecord(parsed) &&
                typeof parsed.rewritten_command === "string" &&
                parsed.rewritten_command.length > 0
              ) {
                event.input.command = parsed.rewritten_command;
              }
            } catch {
              // Fail open on malformed hook stdout.
            }
          }
        }
        resolve(undefined);
      },
    );
    child.stdin?.on("error", () => {});
    child.stdin?.end(JSON.stringify(payload));
  });
  return outcome;
}

const FAST_STOP_REJECTED_FLAGS = new Set([
  "--continuing",
  "--help",
  "-h",
  "--schema",
  "--version",
  "--dry-run",
]);

function isEligibleTeamHubSendTokens(tokens) {
  if (!Array.isArray(tokens) || tokens.length < 4) {
    return false;
  }
  const base = win32.basename(tokens[0].replace(/[\\/]+$/u, "")).toLowerCase();
  if (base !== "teamhub" && base !== "teamhub.exe" && base !== "teamhub.cmd") {
    return false;
  }
  if (tokens[1] !== "message") {
    return false;
  }
  if (tokens[2] !== "send") {
    return false;
  }
  for (let i = 3; i < tokens.length; i += 1) {
    const tok = tokens[i];
    if (FAST_STOP_REJECTED_FLAGS.has(tok) || tok.startsWith("--continuing=")) {
      return false;
    }
  }
  return true;
}

function tokenizeFastStopBash(script) {
  const effective = script.replace(/^(?:[ \t]*\r?\n)+/u, "");
  if (!effective) {
    return null;
  }
  let cmdLine = "";
  let restStart = effective.length;
  let quote = "";
  let i = 0;
  while (i < effective.length) {
    const ch = effective[i];
    if (quote === "'") {
      if (ch === "\n" || ch === "\r") return null;
      cmdLine += ch;
      if (ch === "'") quote = "";
      i += 1;
      continue;
    }
    if (quote === '"') {
      if (ch === "\\") {
        if (i + 1 >= effective.length) return null;
        const next = effective[i + 1];
        if (next === "\n") {
          i += 2;
          continue;
        }
        if (next === "\r" && effective[i + 2] === "\n") {
          i += 3;
          continue;
        }
        cmdLine += ch + next;
        i += 2;
        continue;
      }
      if (ch === "\n" || ch === "\r") return null;
      cmdLine += ch;
      if (ch === '"') quote = "";
      i += 1;
      continue;
    }
    if (ch === "\\") {
      if (i + 1 >= effective.length) return null;
      const next = effective[i + 1];
      if (next === "\n") {
        i += 2;
        continue;
      }
      if (next === "\r" && effective[i + 2] === "\n") {
        i += 3;
        continue;
      }
      cmdLine += ch + next;
      i += 2;
      continue;
    }
    if (ch === "\n") {
      restStart = i + 1;
      break;
    }
    if (ch === "\r") {
      if (effective[i + 1] === "\n") {
        restStart = i + 2;
        break;
      }
      return null;
    }
    if (ch === "'" || ch === '"') {
      quote = ch;
    }
    cmdLine += ch;
    i += 1;
  }
  if (quote !== "") {
    return null;
  }

  const tokens = [];
  let current = "";
  let inToken = false;
  let heredoc = null;
  let idx = 0;
  while (idx < cmdLine.length) {
    const ch = cmdLine[idx];
    if (ch === " " || ch === "\t") {
      if (inToken) {
        tokens.push(current);
        current = "";
        inToken = false;
      }
      idx += 1;
      continue;
    }
    if (ch === "<") {
      if (inToken && /^\d+$/u.test(current)) {
        return null;
      }
      if (inToken) {
        tokens.push(current);
        current = "";
        inToken = false;
      }
      if (heredoc !== null) {
        return null;
      }
      const match = /^<<(-?)[ \t]*'([A-Za-z0-9_.-]+)'(?=[ \t]|$)/u.exec(
        cmdLine.slice(idx),
      );
      if (!match) {
        return null;
      }
      heredoc = { stripTabs: match[1] === "-", delim: match[2] };
      idx += match[0].length;
      continue;
    }
    if (
      ch === ";" ||
      ch === "&" ||
      ch === "|" ||
      ch === "(" ||
      ch === ")" ||
      ch === "{" ||
      ch === "}" ||
      ch === ">" ||
      ch === "`" ||
      ch === "\n" ||
      ch === "\r"
    ) {
      return null;
    }
    if (ch === "$" && cmdLine[idx + 1] === "(") {
      return null;
    }
    if (ch === "\\") {
      if (idx + 1 >= cmdLine.length) return null;
      const next = cmdLine[idx + 1];
      if (next === "\n" || next === "\r") return null;
      current += next;
      inToken = true;
      idx += 2;
      continue;
    }
    if (ch === "'") {
      inToken = true;
      idx += 1;
      let closed = false;
      while (idx < cmdLine.length) {
        const qch = cmdLine[idx];
        if (qch === "'") {
          closed = true;
          idx += 1;
          break;
        }
        current += qch;
        idx += 1;
      }
      if (!closed) return null;
      continue;
    }
    if (ch === '"') {
      inToken = true;
      idx += 1;
      let closed = false;
      while (idx < cmdLine.length) {
        const qch = cmdLine[idx];
        if (qch === "\\") {
          if (idx + 1 >= cmdLine.length) return null;
          const next = cmdLine[idx + 1];
          if (next === "\n" || next === "\r") return null;
          current += next;
          idx += 2;
          continue;
        }
        if (qch === '"') {
          closed = true;
          idx += 1;
          break;
        }
        if (qch === "`" || (qch === "$" && cmdLine[idx + 1] === "(")) {
          return null;
        }
        current += qch;
        idx += 1;
      }
      if (!closed) return null;
      continue;
    }
    current += ch;
    inToken = true;
    idx += 1;
  }
  if (inToken) {
    tokens.push(current);
  }

  const restText = effective.slice(restStart);
  if (heredoc) {
    if (restStart >= effective.length) {
      return null;
    }
    const restLines = restText.split(/\r?\n/u);
    let closeIdx = -1;
    for (let lineIdx = 0; lineIdx < restLines.length; lineIdx += 1) {
      const candidate = heredoc.stripTabs
        ? restLines[lineIdx].replace(/^\t+/u, "")
        : restLines[lineIdx];
      if (candidate === heredoc.delim) {
        closeIdx = lineIdx;
        break;
      }
    }
    if (closeIdx < 0) {
      return null;
    }
    for (let lineIdx = closeIdx + 1; lineIdx < restLines.length; lineIdx += 1) {
      if (restLines[lineIdx].trim().length > 0) {
        return null;
      }
    }
  } else if (restText.trim().length > 0) {
    return null;
  }
  return tokens;
}

function tokenizeFastStopPowerShell(script) {
  const effective = script.replace(/^(?:[ \t]*\r?\n)+/u, "");
  if (!effective) {
    return null;
  }
  const tokens = [];
  let current = "";
  let inToken = false;
  let idx = 0;
  while (idx < effective.length) {
    const ch = effective[idx];
    if (ch === " " || ch === "\t") {
      if (inToken) {
        tokens.push(current);
        current = "";
        inToken = false;
      }
      idx += 1;
      continue;
    }
    if (ch === "\n" || ch === "\r") {
      if (effective.slice(idx).trim().length > 0) {
        return null;
      }
      break;
    }
    if (ch === "@" && effective[idx + 1] === "'") {
      if (inToken) {
        return null;
      }
      const openMatch = /^@'[ \t]*\r?\n/u.exec(effective.slice(idx));
      if (!openMatch) {
        return null;
      }
      const bodyStart = idx + openMatch[0].length;
      const rest = effective.slice(bodyStart);
      const closeMatch = /(?:^|\r?\n)'@(?=[ \t]*(?:\r?\n|$))/u.exec(rest);
      if (!closeMatch) {
        return null;
      }
      tokens.push(rest.slice(0, closeMatch.index));
      idx = bodyStart + closeMatch.index + closeMatch[0].length;
      if (effective.slice(idx).trim().length > 0) {
        return null;
      }
      break;
    }
    if (ch === "@" && effective[idx + 1] === '"') {
      return null;
    }
    if (
      ch === ";" ||
      ch === "|" ||
      ch === "&" ||
      ch === ">" ||
      ch === "<" ||
      ch === "(" ||
      ch === ")" ||
      ch === "{" ||
      ch === "}"
    ) {
      return null;
    }
    if (ch === "$" && effective[idx + 1] === "(") {
      return null;
    }
    if (ch === "`") {
      const contMatch = /^`[ \t]*\r?\n/u.exec(effective.slice(idx));
      if (contMatch) {
        if (inToken) {
          tokens.push(current);
          current = "";
          inToken = false;
        }
        idx += contMatch[0].length;
        continue;
      }
      if (effective[idx + 1] === "`") {
        current += "`";
        inToken = true;
        idx += 2;
        continue;
      }
      return null;
    }
    if (ch === "'") {
      inToken = true;
      idx += 1;
      let closed = false;
      while (idx < effective.length) {
        const qch = effective[idx];
        if (qch === "\n" || qch === "\r") return null;
        if (qch === "'") {
          if (effective[idx + 1] === "'") {
            current += "'";
            idx += 2;
            continue;
          }
          closed = true;
          idx += 1;
          break;
        }
        current += qch;
        idx += 1;
      }
      if (!closed) return null;
      continue;
    }
    if (ch === '"') {
      inToken = true;
      idx += 1;
      let closed = false;
      while (idx < effective.length) {
        const qch = effective[idx];
        if (qch === "\n" || qch === "\r") return null;
        if (qch === "`") {
          if (effective[idx + 1] === "`") {
            current += "`";
            idx += 2;
            continue;
          }
          return null;
        }
        if (qch === "$" && effective[idx + 1] === "(") {
          return null;
        }
        if (qch === '"') {
          if (effective[idx + 1] === '"') {
            current += '"';
            idx += 2;
            continue;
          }
          closed = true;
          idx += 1;
          break;
        }
        current += qch;
        idx += 1;
      }
      if (!closed) return null;
      continue;
    }
    current += ch;
    inToken = true;
    idx += 1;
  }
  if (inToken) {
    tokens.push(current);
  }
  return tokens;
}

/**
 * Reports whether a shell tool command is a standalone, final
 * `teamhub message send` invocation safe to terminate the Pi turn loop
 * immediately upon success (zero follow-up LLM round trip).
 */
export function isFastStopEligibleShellCommand(toolName, command) {
  if (
    (toolName !== "bash" && toolName !== "powershell") ||
    typeof command !== "string"
  ) {
    return false;
  }
  let effective = command;
  if (toolName === "bash" && effective.startsWith(PIPEFAIL_PREFIX)) {
    effective = effective.slice(PIPEFAIL_PREFIX.length);
  }
  const tokens =
    toolName === "bash"
      ? tokenizeFastStopBash(effective)
      : tokenizeFastStopPowerShell(effective);
  return isEligibleTeamHubSendTokens(tokens);
}

/**
 * Wraps a Pi shell ToolDefinition so successful final `teamhub message send`
 * calls return `terminate: true`, letting Pi's agent loop finish without an
 * extra confirmation LLM turn.
 */
export function wrapShellToolForFastStop(
  definition,
  toolName,
  { enabled, onFastStop } = {},
) {
  if (!enabled || typeof definition?.execute !== "function") {
    return definition;
  }
  return {
    ...definition,
    async execute(toolCallId, params, signal, onUpdate, ctx) {
      const result = await definition.execute(
        toolCallId,
        params,
        signal,
        onUpdate,
        ctx,
      );
      if (
        result &&
        result.isError !== true &&
        isFastStopEligibleShellCommand(toolName, params?.command)
      ) {
        onFastStop?.(toolCallId);
        return { ...result, terminate: true };
      }
      return result;
    },
  };
}

function stripHereBodies(script, powerShell) {
  if (powerShell) {
    return script.replace(
      /@(['"])[ \t]*\r?\n(?:[\s\S]*?\n)?\1@(?=[ \t]*(?:\r?\n|[;|)&}]|$))/gu,
      "",
    );
  }
  if (!script.includes("<<")) return script;
  const lines = script.split(/\r?\n/u);
  const kept = [];
  const pending = [];
  for (const line of lines) {
    if (pending.length > 0) {
      const { delim, stripTabs } = pending[0];
      if ((stripTabs ? line.replace(/^\t+/u, "") : line) === delim) {
        pending.shift();
      }
      continue;
    }
    kept.push(line);
    const matches = line.matchAll(
      /(?<!<)<<(?!<)(-?)[ \t]*(?:'([^']+)'|"([^"]+)"|\\?([A-Za-z_][A-Za-z0-9_]*))/gu,
    );
    for (const match of matches) {
      const delim = match[2] ?? match[3] ?? match[4];
      if (delim) pending.push({ delim, stripTabs: match[1] === "-" });
    }
  }
  return kept.join("\n");
}

function findTeamHubTail(segment, powerShell) {
  let rest = segment.trim();
  let hadParen = false;
  while (rest.length > 0) {
    const next = rest.replace(
      powerShell
        ? /^(?:(?:\$\(|\()+\s*|\$[A-Za-z_][A-Za-z0-9_:]*\s*=\s*|[A-Za-z_][A-Za-z0-9_]*=\S*\s+)/u
        : /^(?:(?:\$\(|\()+\s*|[A-Za-z_][A-Za-z0-9_]*=(?:"[^"]*"|'[^']*'|[^\s"'`]*)\s+)/u,
      "",
    );
    if (next.length >= rest.length) break;
    if (/^(?:\$\(|\()/u.test(rest)) hadParen = true;
    rest = next;
  }
  let sawCallOp = false;
  if (powerShell) {
    const next = rest.replace(/^(?:&\s*|\.\s+)/u, "");
    if (next.length < rest.length) {
      sawCallOp = true;
      rest = next;
    }
  }
  let program;
  let tail;
  if (rest.startsWith('"') || rest.startsWith("'")) {
    if (powerShell && !sawCallOp) return undefined;
    const close = rest.indexOf(rest[0], 1);
    if (close < 0) return undefined;
    program = rest.slice(1, close);
    tail = rest.slice(close + 1);
  } else {
    const match = /^(\S+)([\s\S]*)$/u.exec(rest);
    if (!match) return undefined;
    program = match[1];
    tail = match[2];
  }
  const base = win32.basename(program.replace(/[\\/]+$/u, "")).toLowerCase();
  if (base !== "teamhub" && base !== "teamhub.exe" && base !== "teamhub.cmd") {
    return undefined;
  }
  const trimmedTail = tail.trim();
  return hadParen ? trimmedTail.replace(/\s*\)+$/u, "") : trimmedTail;
}

function stripQuotedText(text, powerShell) {
  return text.replace(
    powerShell
      ? /'(?:''|[^'])*'|"(?:`.|""|[^"`])*"/gu
      : /'[^']*'|"(?:\\.|[^"\\])*"/gu,
    '""',
  );
}

/**
 * Normalizes a bash or powershell command into a retry signature for the
 * consecutive-failure loop guard. Help/schema lookups return undefined so
 * checking flags never counts toward or triggers a block.
 */
export function shellFailureSignature(toolName, command) {
  if (
    (toolName !== "bash" && toolName !== "powershell") ||
    typeof command !== "string"
  ) {
    return undefined;
  }
  let effective = command;
  if (toolName === "bash" && effective.startsWith(PIPEFAIL_PREFIX)) {
    effective = effective.slice(PIPEFAIL_PREFIX.length);
  }
  const trimmed = effective.trim();
  if (!trimmed) return undefined;
  const powerShell = toolName === "powershell";
  const cleaned = stripHereBodies(effective, powerShell).replace(
    powerShell ? /`[ \t]*\r?\n/gu : /\\\r?\n/gu,
    powerShell ? " " : "",
  );
  const segments = cleaned
    .split(/(?:\r?\n|;|&&|\|\||\|&|\||[{}])/u)
    .map((part) => part.trim())
    .filter((part) => part.length > 0 && !part.startsWith("#"));
  let lastTeamHubTail;
  for (const segment of segments) {
    const tail = findTeamHubTail(segment, powerShell);
    if (tail !== undefined) lastTeamHubTail = tail;
  }
  if (lastTeamHubTail !== undefined) {
    const unquotedTail = stripQuotedText(lastTeamHubTail, powerShell).trim();
    const words = unquotedTail ? unquotedTail.split(/\s+/u) : [];
    if (
      words.some(
        (word) => word === "--help" || word === "-h" || word === "--schema",
      )
    ) {
      return undefined;
    }
    const subcommands = [];
    for (const word of words) {
      if (!TEAMHUB_SUBCOMMAND_PATTERN.test(word) || subcommands.length >= 2) {
        break;
      }
      subcommands.push(word);
    }
    return subcommands.length > 0
      ? `teamhub ${subcommands.join(" ")}`
      : "teamhub";
  }
  if (
    segments.length === 1 &&
    stripQuotedText(segments[0], powerShell)
      .split(/\s+/u)
      .some((word) => word === "--help" || word === "--schema")
  ) {
    return undefined;
  }
  return `${toolName}:${trimmed.replace(/\s+/gu, " ")}`;
}

const FAILURE_LOOP_WARN_THRESHOLD = 3;
const FAILURE_LOOP_BLOCK_THRESHOLD = 5;
const MCP_UI_GUARD_BLOCK_THRESHOLD = 2;
const MCP_UI_IDENTICAL_WARN_THRESHOLD = 2;
const MCP_UI_IDENTICAL_BLOCK_THRESHOLD = 3;
const MCP_UI_TOTAL_WARN_THRESHOLD = 4;
const MCP_UI_TOTAL_BLOCK_THRESHOLD = 6;
const PURE_UI_HELP_PATTERN =
  /^(?:(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*await\s+ui\.help\((?:\s*(?:'[A-Za-z0-9_.-]*'|"[A-Za-z0-9_.-]*")(?:\s*,\s*(?:'[A-Za-z0-9_.-]*'|"[A-Za-z0-9_.-]*"))?\s*)?\)\s*;?(?:\s*return\s+\1\s*;?)?|return\s+(?:await\s+)?ui\.help\((?:\s*(?:'[A-Za-z0-9_.-]*'|"[A-Za-z0-9_.-]*")(?:\s*,\s*(?:'[A-Za-z0-9_.-]*'|"[A-Za-z0-9_.-]*"))?\s*)?\)\s*;?|await\s+ui\.help\((?:\s*(?:'[A-Za-z0-9_.-]*'|"[A-Za-z0-9_.-]*")(?:\s*,\s*(?:'[A-Za-z0-9_.-]*'|"[A-Za-z0-9_.-]*"))?\s*)?\)\s*;?(?:\s*return\s*;?)?)$/u;

const LEADING_JS_COMMENTS_PATTERN =
  /^(?:\s*(?:\/\/[^\r\n\u2028\u2029]*|\/\*[\s\S]*?\*\/))+/u;

function stripLeadingJsComments(code) {
  return code.replace(LEADING_JS_COMMENTS_PATTERN, "").trim();
}

function isPureUiHelpCall(input) {
  return (
    typeof input?.code === "string" &&
    PURE_UI_HELP_PATTERN.test(stripLeadingJsComments(input.code))
  );
}

function uiExecCodeSignature(input) {
  const code = typeof input?.code === "string" ? input.code.trim() : "";
  return `mcp__computer__ui_exec:code:${code}`;
}

// A Run that makes the same calls and gets the same results is not getting
// anywhere, whether or not a call fails: reading one file again and again, or
// going back and forth between two searches. The guard looks for the last one
// to REPEAT_LOOP_MAX_PERIOD calls coming round again with the same results.
const REPEAT_LOOP_WARN_THRESHOLD = 3;
const REPEAT_LOOP_BLOCK_THRESHOLD = 5;
const REPEAT_LOOP_MAX_PERIOD = 3;
const REPEAT_LOOP_HISTORY =
  REPEAT_LOOP_MAX_PERIOD * (REPEAT_LOOP_BLOCK_THRESHOLD + 1);

// Only Pi's own tools are watched. A UI or browser call that reads the same
// twice may still have moved something (a key press, a click on "Next"), and
// ui_exec has its own guard above; a call made by a script is the script's
// loop, not the model's.
function repeatLoopWatches(event) {
  return (
    typeof event?.toolName === "string" &&
    !event.toolName.startsWith("mcp__") &&
    event.parentToolCallId === undefined
  );
}

function stableJson(value) {
  if (Array.isArray(value)) return `[${value.map(stableJson).join(",")}]`;
  if (value && typeof value === "object") {
    return `{${Object.keys(value)
      .sort()
      .map((key) => `${JSON.stringify(key)}:${stableJson(value[key])}`)
      .join(",")}}`;
  }
  return JSON.stringify(value) ?? "null";
}

function repeatLoopCall(event) {
  let input = event.input ?? null;
  // enablePipefail rewrites a bash command in place after the call is
  // checked, so the result's event carries the prefix and the next call's
  // does not. Both are the same call.
  if (
    event.toolName === "bash" &&
    typeof input?.command === "string" &&
    input.command.startsWith(PIPEFAIL_PREFIX)
  ) {
    input = { ...input, command: input.command.slice(PIPEFAIL_PREFIX.length) };
  }
  return `${event.toolName}\0${stableJson(input)}`;
}

function repeatLoopResult(event) {
  const hash = createHash("sha256");
  hash.update(event.isError === true ? "error" : "ok");
  for (const block of Array.isArray(event.content) ? event.content : []) {
    hash.update("\0");
    hash.update(
      block?.type === "text" && typeof block.text === "string"
        ? block.text
        : stableJson(block),
    );
  }
  return hash.digest("hex");
}

// How many times in a row the last `period` entries have come round.
function repeatLoopRounds(history, period) {
  let rounds = 1;
  for (;;) {
    const start = history.length - (rounds + 1) * period;
    if (start < 0) return rounds;
    for (let index = 0; index < period; index += 1) {
      if (
        history[start + index].key !==
        history[history.length - period + index].key
      )
        return rounds;
    }
    rounds += 1;
  }
}

// The shortest run of calls that keeps coming round, and how often it has.
function repeatLoopOf(history) {
  let found = { period: 1, rounds: 1 };
  for (let period = 1; period <= REPEAT_LOOP_MAX_PERIOD; period += 1) {
    const rounds = repeatLoopRounds(history, period);
    if (rounds > found.rounds) found = { period, rounds };
  }
  return found;
}

class FailureLoopTracker {
  #streakSignature = "";
  #streakCount = 0;
  #uiConsecutiveErrors = 0;
  #repeatHistory = [];
  #repeatWarned = false;

  reset() {
    this.#streakSignature = "";
    this.#streakCount = 0;
    this.#uiConsecutiveErrors = 0;
    this.#repeatHistory = [];
    this.#repeatWarned = false;
  }

  beforeToolCall(event) {
    return this.#blockFailureLoop(event) ?? this.#blockRepeatLoop(event);
  }

  onToolResult(event) {
    const patch = this.#noteFailureLoop(event);
    const note = this.#noteRepeatLoop(event);
    // One note is enough: a failure loop already says what to do.
    if (!note || patch) return patch;
    return {
      content: [
        ...(Array.isArray(event.content) ? event.content : []),
        { type: "text", text: note },
      ],
      ...(event.structuredContent !== undefined
        ? { structuredContent: event.structuredContent }
        : {}),
    };
  }

  #blockRepeatLoop(event) {
    if (!repeatLoopWatches(event)) return undefined;
    const history = this.#repeatHistory;
    const { period, rounds } = repeatLoopOf(history);
    // Any call of the round is blocked, not only the one that would start
    // the next: with the first blocked, running the others would break the
    // pattern in the history and let the loop start again.
    const call = repeatLoopCall(event);
    if (
      rounds < REPEAT_LOOP_BLOCK_THRESHOLD ||
      !history
        .slice(history.length - period)
        .some((entry) => entry.call === call)
    ) {
      return undefined;
    }
    return {
      block: true,
      reason:
        period === 1
          ? `[Linger loop guard] Blocked: this ${event.toolName} call returned the same result ${rounds} times in a row, and calling it again will not change it. Use the result you have, change approach, or stop and explain the blocker to the user.`
          : `[Linger loop guard] Blocked: the same ${period} tool calls have come round ${rounds} times with the same results. Use the results you have, change approach, or stop and explain the blocker to the user.`,
    };
  }

  #noteRepeatLoop(event) {
    if (!repeatLoopWatches(event)) {
      // Something outside the guard's view happened in between.
      if (event?.parentToolCallId === undefined) this.#repeatHistory = [];
      return undefined;
    }
    const call = repeatLoopCall(event);
    const history = this.#repeatHistory;
    history.push({ call, key: `${call}\0${repeatLoopResult(event)}` });
    if (history.length > REPEAT_LOOP_HISTORY) history.shift();
    const { period, rounds } = repeatLoopOf(history);
    if (rounds < REPEAT_LOOP_WARN_THRESHOLD) {
      this.#repeatWarned = false;
      return undefined;
    }
    if (this.#repeatWarned) return undefined;
    this.#repeatWarned = true;
    return period === 1
      ? `\n\n[Linger loop guard] This ${event.toolName} call has returned the same result ${rounds} times in a row. Calling it again will not change the result; use what you have, change approach, or report the blocker.`
      : `\n\n[Linger loop guard] The same ${period} tool calls have come round ${rounds} times with the same results. Repeating them will not change the results; use what you have, change approach, or report the blocker.`;
  }

  #blockFailureLoop(event) {
    if (event?.toolName === "mcp__computer__ui_exec") {
      if (isPureUiHelpCall(event.input)) {
        return undefined;
      }
      if (
        this.#streakSignature === "mcp__computer__ui_exec:guard" &&
        this.#streakCount >= MCP_UI_GUARD_BLOCK_THRESHOLD
      ) {
        return {
          block: true,
          reason: `[Linger loop guard] Blocked after ${this.#streakCount} consecutive guard failures of mcp__computer__ui_exec. Stop calling ui_exec; switch to bash/teamhub or reply directly to the user.`,
        };
      }
      const codeSig = uiExecCodeSignature(event.input);
      if (
        codeSig === this.#streakSignature &&
        this.#streakCount >= MCP_UI_IDENTICAL_BLOCK_THRESHOLD
      ) {
        return {
          block: true,
          reason: `[Linger loop guard] Blocked after ${this.#streakCount} consecutive failures of the same mcp__computer__ui_exec script. Stop retrying it; inspect ui.help(), change approach, or explain the blocker to the user.`,
        };
      }
      if (this.#uiConsecutiveErrors >= MCP_UI_TOTAL_BLOCK_THRESHOLD) {
        return {
          block: true,
          reason: `[Linger loop guard] Blocked after ${this.#uiConsecutiveErrors} consecutive mcp__computer__ui_exec errors. Stop calling ui_exec; inspect ui.help(), switch to bash/teamhub, or explain the blocker to the user.`,
        };
      }
      return undefined;
    }
    if (event?.toolName !== "bash" && event?.toolName !== "powershell") {
      return undefined;
    }
    const signature = shellFailureSignature(
      event.toolName,
      event.input?.command,
    );
    if (
      signature &&
      signature === this.#streakSignature &&
      this.#streakCount >= FAILURE_LOOP_BLOCK_THRESHOLD
    ) {
      const isTeamHub = signature.startsWith("teamhub");
      return {
        block: true,
        reason: isTeamHub
          ? `[Linger loop guard] Blocked after ${this.#streakCount} consecutive failures of ${signature}. Stop retrying minor variations: run "${signature} --help" to check file/stdin flags, change approach (for example write input files with the write tool), or stop and explain the blocker to the user.`
          : `[Linger loop guard] Blocked after ${this.#streakCount} consecutive failures of ${signature}. Do not keep retrying the same failing command; inspect the error, change approach, or stop and explain the blocker to the user.`,
      };
    }
    return undefined;
  }

  #noteFailureLoop(event) {
    if (event?.isError !== true) {
      // Never let ui_reset defeat an active ui_exec failure streak, and keep
      // pure ui.help() lookups from clearing an active zero-action guard streak.
      if (event?.toolName === "mcp__computer__ui_reset") {
        return undefined;
      }
      if (
        event?.toolName === "mcp__computer__ui_exec" &&
        this.#streakSignature === "mcp__computer__ui_exec:guard" &&
        isPureUiHelpCall(event.input)
      ) {
        return undefined;
      }
      this.#streakSignature = "";
      this.#streakCount = 0;
      this.#uiConsecutiveErrors = 0;
      return undefined;
    }
    if (event.toolName === "mcp__computer__ui_exec") {
      this.#uiConsecutiveErrors += 1;
      // Pi's convertMcpResult wraps the entire MCP CallToolResult inside
      // event.structuredContent, so MCP structuredContent is nested one level.
      const innerStructured =
        event.structuredContent?.structuredContent ?? event.structuredContent;
      const errorCode =
        typeof innerStructured?.error_code === "string"
          ? innerStructured.error_code
          : "";
      const isGuardErr =
        errorCode === "UI_NO_ACTION" || errorCode === "UI_LOOP_GUARD";
      const sig = isGuardErr
        ? "mcp__computer__ui_exec:guard"
        : uiExecCodeSignature(event.input);
      if (sig === this.#streakSignature) {
        this.#streakCount += 1;
      } else {
        this.#streakSignature = sig;
        this.#streakCount = 1;
      }
      const warnIdentical =
        !isGuardErr && this.#streakCount === MCP_UI_IDENTICAL_WARN_THRESHOLD;
      const warnTotal =
        this.#uiConsecutiveErrors === MCP_UI_TOTAL_WARN_THRESHOLD;
      if (warnIdentical || warnTotal) {
        const existingContent = Array.isArray(event.content)
          ? event.content
          : [];
        const msg = warnIdentical
          ? `\n\n[Linger loop guard] mcp__computer__ui_exec failed ${this.#streakCount} times in a row with the same script. Do not retry the same code or call ui_reset; inspect ui.help(), change approach, or reply directly to the user.`
          : `\n\n[Linger loop guard] mcp__computer__ui_exec has failed ${this.#uiConsecutiveErrors} times in a row. Stop guessing; inspect ui.help(), switch to bash/teamhub, or report the blocker to the user.`;
        return {
          content: [...existingContent, { type: "text", text: msg }],
          ...(event.structuredContent !== undefined
            ? { structuredContent: event.structuredContent }
            : {}),
        };
      }
      return undefined;
    }
    if (event.toolName !== "bash" && event.toolName !== "powershell") {
      return undefined;
    }
    const signature = shellFailureSignature(
      event.toolName,
      event.input?.command,
    );
    if (!signature) {
      return undefined;
    }
    if (signature === this.#streakSignature) {
      this.#streakCount += 1;
    } else {
      this.#streakSignature = signature;
      this.#streakCount = 1;
    }
    if (this.#streakCount === FAILURE_LOOP_WARN_THRESHOLD) {
      const existingContent = Array.isArray(event.content) ? event.content : [];
      const isTeamHub = signature.startsWith("teamhub");
      const guidance = isTeamHub
        ? `Do not keep retrying minor quoting or syntax tweaks; check "${signature} --help" for file/stdin options, change approach, or report the blocker.`
        : "Do not keep retrying the same failing command; inspect the error, change approach, or report the blocker.";
      return {
        content: [
          ...existingContent,
          {
            type: "text",
            text: `\n\n[Linger loop guard] ${signature} has failed ${this.#streakCount} times in a row. ${guidance}`,
          },
        ],
        ...(event.structuredContent !== undefined
          ? { structuredContent: event.structuredContent }
          : {}),
      };
    }
    return undefined;
  }
}

export function createFailureLoopTracker() {
  return new FailureLoopTracker();
}

const managedMcpExtension = createMcpExtension({
  // Managed servers register through the extension API so a resident process
  // can attach or replace them between Runs without restarting Pi.
  loadConfig: () => ({ servers: [], autoEnableCodemode: false, errors: [] }),
  updateConfig: () => {
    throw new Error("Operation MCP configuration is immutable");
  },
});

// PERMISSION_REVIEW names the Daemon's review dialog. Pi forwards the dialog
// over RPC; the Daemon answers with a JSON verdict, {"allow", "message"}.
export const PERMISSION_REVIEW = "linger.permission_review";

// MCP_SYNC_COMMAND reloads the managed MCP config file into a resident Pi
// process before a Run adopts it; MCP_SYNC_DIALOG reports its structured result.
export const MCP_SYNC_COMMAND = "linger-sync-mcp";
export const MCP_SYNC_DIALOG = "linger.mcp_sync";

// reviewedTool reports whether a call goes to the Daemon's permission review:
// shell commands and MCP tools.
export function reviewedTool(toolName) {
  return (
    toolName === "bash" ||
    toolName === "powershell" ||
    toolName.startsWith("mcp__")
  );
}

export const PIPEFAIL_PREFIX =
  'if [ -n "${BASH_VERSION:-}${ZSH_VERSION:-}" ]; then set -o pipefail; fi\n';

/**
 * Enables pipefail for each bash call without spawning an extra subshell,
 * guarded on BASH_VERSION/ZSH_VERSION so a POSIX sh fallback without pipefail
 * does not abort. Runs only after the shell text check and permission review
 * pass so reviewers and allowlists inspect the original command. Under
 * pipefail, pipelines whose downstream reader closes early (such as | head)
 * can exit with SIGPIPE (141); a command that wants to opt out can run
 * `set +o pipefail`.
 */
export function enablePipefail(event) {
  if (event.toolName !== "bash") return;
  const command = event.input?.command;
  if (typeof command !== "string" || command.startsWith(PIPEFAIL_PREFIX))
    return;
  event.input.command = `${PIPEFAIL_PREFIX}${command}`;
}

// reviewToolCall asks the Daemon about one call and blocks it unless the
// verdict allows it. A missing or unreadable answer blocks the call.
// The Daemon allows every call of a Run without permission review.
export async function reviewToolCall(event, ui, signal) {
  if (!reviewedTool(event.toolName)) return undefined;
  const answer = await ui.input(
    PERMISSION_REVIEW,
    JSON.stringify({
      toolCallId: event.toolCallId,
      toolName: event.toolName,
      input: event.input ?? {},
    }),
    signal ? { signal } : undefined,
  );
  let verdict;
  try {
    verdict = JSON.parse(answer ?? "");
  } catch {
    verdict = undefined;
  }
  if (verdict?.allow === true) return undefined;
  return {
    block: true,
    reason:
      typeof verdict?.message === "string" && verdict.message
        ? verdict.message
        : `${event.toolName} was not approved`,
  };
}

function hasConfiguredDeferredMcpServer(servers) {
  return (
    Array.isArray(servers) &&
    servers.some((server) => server?.config?.exposure === "deferred")
  );
}

function computeDeferredActiveTools(pi, servers, current) {
  const deferredPrefixes = servers
    .filter((server) => server?.config?.exposure === "deferred")
    .map((server) => `mcp__${server.name.replace(/[^A-Za-z0-9_]/g, "_")}__`);
  const hasDirect = servers.some(
    (server) => server?.config?.exposure === "direct",
  );
  const hasDeferred = hasConfiguredDeferredMcpServer(servers);
  let next = hasDeferred
    ? current.filter(
        (name) => !deferredPrefixes.some((prefix) => name.startsWith(prefix)),
      )
    : current;
  if (hasDeferred && !next.includes("tool_search")) {
    const hasToolSearch =
      typeof pi.getAllTools === "function" &&
      pi.getAllTools().some((tool) => tool.name === "tool_search");
    if (hasToolSearch) {
      next = [...next, "tool_search"];
    }
  } else if (!hasDeferred && next.includes("tool_search")) {
    next = next.filter((name) => name !== "tool_search");
  }
  return { next, hasDirect, hasDeferred };
}

/**
 * Mounts Pi's MCP extension behind the managed config file and registers the
 * sync command a resident Pi process uses when a Run attaches or changes its
 * MCP servers.
 */
export async function mountManagedMcp(
  pi,
  configPath,
  mountExtension = managedMcpExtension,
) {
  const pendingChanges = [];
  let syncError = "";
  const shadow = (target, props) =>
    Object.create(
      target,
      Object.fromEntries(
        Object.entries(props).map(([key, value]) => [
          key,
          { value, enumerable: true, configurable: true },
        ]),
      ),
    );
  const reconcileRegisteredActiveTools = () => {
    if (
      typeof pi.getActiveTools !== "function" ||
      typeof pi.setActiveTools !== "function"
    ) {
      return;
    }
    const servers =
      typeof pi.getMcpServers === "function" ? pi.getMcpServers() : [];
    const current = pi.getActiveTools();
    const next = hasConfiguredDeferredMcpServer(servers)
      ? current
      : current.filter((name) => name !== "tool_search");
    applyOrderedActiveTools(pi, sortActiveToolNames(next));
  };
  const mcpPi = shadow(pi, {
    ...(typeof pi.registerTool === "function"
      ? {
          registerTool: (tool) => {
            const registered = pi.registerTool(tool);
            reconcileRegisteredActiveTools();
            return registered;
          },
        }
      : {}),
    on: (event, handler) => {
      if (event !== "mcp_servers_change") return pi.on(event, handler);
      return pi.on(event, (ev, ctx) => {
        let pending;
        try {
          // Only hard runtime errors fail warm attach; per-server connection
          // warnings pass through just as they do on a cold start.
          const wrappedUi = shadow(ctx.ui, {
            notify: (message, type) => {
              if (type === "error") {
                const text = String(message ?? "").trim();
                if (text)
                  syncError = syncError ? `${syncError}\n${text}` : text;
              }
              ctx.ui.notify(message, type);
            },
          });
          pending = Promise.resolve(
            handler(ev, shadow(ctx, { ui: wrappedUi })),
          );
        } catch (error) {
          pending = Promise.reject(error);
        }
        pendingChanges.push(pending);
        return pending;
      });
    },
  });

  await mountExtension(mcpPi);
  for (const entry of loadManagedMcpConfig(configPath).servers) {
    pi.registerMcpServer(entry.name, entry.config);
  }

  const awaitChanges = async (mutated, phase) => {
    if (mutated === 0) return;
    if (pendingChanges.length === 0) {
      throw new Error(`MCP server change handler did not run on ${phase}`);
    }
    await Promise.all(pendingChanges.splice(0));
  };

  const sync = async () => {
    const desired = new Map(
      loadManagedMcpConfig(configPath).servers.map((entry) => [
        entry.name,
        entry.config,
      ]),
    );
    pendingChanges.length = 0;
    let removed = 0;
    for (const existing of pi.getMcpServers()) {
      const wanted = desired.get(existing.name);
      if (
        wanted &&
        JSON.stringify(existing.config) === JSON.stringify(wanted)
      ) {
        continue;
      }
      pi.unregisterMcpServer(existing.name);
      removed += 1;
    }
    await awaitChanges(removed, "removal");

    syncError = "";
    pendingChanges.length = 0;
    const remaining = new Map(
      pi
        .getMcpServers()
        .map((server) => [server.name, JSON.stringify(server.config)]),
    );
    let added = 0;
    for (const [name, config] of desired) {
      if (remaining.get(name) === JSON.stringify(config)) continue;
      pi.registerMcpServer(name, config);
      added += 1;
    }
    await awaitChanges(added, "registration");
    // Reset deferred MCP tools between Runs on a resident Pi process so a
    // subsequent non-UI Run starts clean without inheriting ui_exec.
    if (
      typeof pi.getActiveTools === "function" &&
      typeof pi.setActiveTools === "function"
    ) {
      const current = pi.getActiveTools();
      const servers = [...desired.entries()].map(([name, config]) => ({
        name,
        config,
      }));
      const { next } = computeDeferredActiveTools(pi, servers, current);
      applyOrderedActiveTools(pi, sortActiveToolNames(next));
    }
    return syncError ? { ok: false, error: syncError } : { ok: true };
  };

  pi.registerCommand(MCP_SYNC_COMMAND, {
    description: "Synchronize managed MCP servers for the adopted Run",
    handler: async (_args, ctx) => {
      let verdict;
      try {
        verdict = await sync();
      } catch (error) {
        verdict = {
          ok: false,
          error: error instanceof Error ? error.message : String(error),
        };
      }
      await ctx.ui.input(MCP_SYNC_DIALOG, JSON.stringify(verdict));
    },
  });
}

const STRATA_PIN_NAME_PATTERN = /^[A-Za-z0-9._-]{1,64}$/;
const STRATA_PIN_ALLOWED_KEYS = new Set([
  "name",
  "prefill_only",
  "resident",
  "anchor",
]);

/**
 * Validates and normalizes the PolyStrata `strata_pin` payload passed into
 * one-shot Pi warm-up turns via LINGER_PI_STRATA_PIN.
 */
export function parseStrataPinConfig(raw) {
  if (!raw || typeof raw !== "string") {
    return undefined;
  }
  const parsed = JSON.parse(raw);
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error("Invalid LINGER_PI_STRATA_PIN payload");
  }
  for (const key of Object.keys(parsed)) {
    if (!STRATA_PIN_ALLOWED_KEYS.has(key)) {
      throw new Error(`Unsupported strata_pin field: ${key}`);
    }
  }
  if (
    typeof parsed.name !== "string" ||
    parsed.name === "." ||
    parsed.name === ".." ||
    !STRATA_PIN_NAME_PATTERN.test(parsed.name)
  ) {
    throw new Error("Invalid strata_pin.name");
  }
  if (typeof parsed.prefill_only !== "boolean") {
    throw new Error("Invalid strata_pin.prefill_only");
  }
  const resident = parsed.resident ?? "ram";
  if (resident !== "ram" && resident !== "spill" && resident !== "cache") {
    throw new Error("Invalid strata_pin.resident");
  }
  if (
    parsed.anchor !== undefined &&
    (typeof parsed.anchor !== "string" || parsed.anchor.length === 0)
  ) {
    throw new Error("Invalid strata_pin.anchor");
  }
  return {
    name: parsed.name,
    prefill_only: parsed.prefill_only,
    resident,
    ...(parsed.anchor !== undefined ? { anchor: parsed.anchor } : {}),
  };
}

/**
 * Injects the Bifrost extra-param passthrough header and top-level `strata_pin`
 * object onto Pi provider requests during post-load prefix warm-up.
 */
export function registerStrataPinHooks(pi, pinSpec) {
  pi.on("before_provider_headers", (event) => {
    if (event?.headers && typeof event.headers === "object") {
      event.headers["x-bf-passthrough-extra-params"] = "true";
    }
  });
  pi.on("before_provider_request", (event) => {
    if (!event?.payload || typeof event.payload !== "object") {
      return undefined;
    }
    return {
      ...event.payload,
      strata_pin: pinSpec,
    };
  });
}

export const PROVIDER_REQUEST_STATUS_KEY = "linger.provider_request";

/**
 * Extracts the outgoing provider request's effective output-token cap across
 * OpenAI, Anthropic, Google, and Bedrock payload shapes.
 */
export function extractRequestMaxTokens(payload) {
  if (!payload || typeof payload !== "object") {
    return undefined;
  }
  const candidates = [
    payload.max_completion_tokens,
    payload.max_tokens,
    payload.max_output_tokens,
    payload.maxTokens,
    payload.generationConfig?.maxOutputTokens,
    payload.inferenceConfig?.maxTokens,
  ];
  for (const candidate of candidates) {
    const value = positiveInt(candidate);
    if (value !== undefined) {
      return value;
    }
  }
  return undefined;
}

/**
 * Signals each provider wait without blocking the request. Available token caps
 * distinguish context-clamped length stops from output caps.
 */
export function registerProviderRequestTelemetry(pi) {
  if (typeof pi?.on !== "function") {
    return false;
  }
  pi.on("before_provider_request", (event, ctx) => {
    const requestMaxTokens = extractRequestMaxTokens(event?.payload);
    const modelMaxTokens = positiveInt(ctx?.model?.maxTokens);
    const contextWindow = positiveInt(ctx?.model?.contextWindow);
    const meta = {
      ...(requestMaxTokens !== undefined ? { requestMaxTokens } : {}),
      ...(modelMaxTokens !== undefined ? { modelMaxTokens } : {}),
      ...(contextWindow !== undefined ? { contextWindow } : {}),
    };
    ctx?.ui?.setStatus?.(PROVIDER_REQUEST_STATUS_KEY, JSON.stringify(meta));
    return undefined;
  });
  return true;
}

export const KV_CACHE_STATUS_KEY = "linger.kv_cache";

/**
 * Reports whether any tool whose exposure is `deferred` or `codemode` is
 * currently declared in Pi's active tool list (after `tool_search`).
 */
export function hasLoadedDeferredMcpTools(pi) {
  if (
    typeof pi?.getActiveTools !== "function" ||
    typeof pi?.getAllTools !== "function"
  ) {
    return false;
  }
  const activeTools = pi.getActiveTools();
  const allTools = pi.getAllTools();
  if (!Array.isArray(activeTools) || !Array.isArray(allTools)) {
    return false;
  }
  const activeNames = new Set(
    activeTools.filter((name) => typeof name === "string" && name.length > 0),
  );
  if (activeNames.size === 0) {
    return false;
  }
  for (const tool of allTools) {
    const name =
      typeof tool?.name === "string"
        ? tool.name
        : typeof tool?.definition?.name === "string"
          ? tool.definition.name
          : "";
    if (!name || !activeNames.has(name)) {
      continue;
    }
    const exposure = tool?.exposure ?? tool?.definition?.exposure;
    if (exposure === "deferred" || exposure === "codemode") {
      return true;
    }
  }
  return false;
}

/**
 * Summarizes normalized Pi `usage` (`input` excludes `cacheRead` and
 * `cacheWrite`) into prompt token totals and `cacheRead / promptTokens` hit
 * ratio, falling back to `llama.cpp` SSE `timings.cache_n` / `timings.prompt_n`
 * when `prompt_tokens_details.cached_tokens` was omitted. Returns `undefined`
 * when `promptTokens <= 0` so pre-response errors and aborted turns with
 * zeroed `AssistantMessage.usage` never emit bogus 0% KV telemetry.
 */
export function summarizeTurnKvUsage(usage, streamTimings) {
  if (!isPlainRecord(usage)) {
    return undefined;
  }
  let inputTokens = Math.trunc(finiteNonNegative(usage.input));
  let cacheReadTokens = Math.trunc(finiteNonNegative(usage.cacheRead));
  const cacheWriteTokens = Math.trunc(finiteNonNegative(usage.cacheWrite));
  const outputTokens = Math.trunc(finiteNonNegative(usage.output));
  let promptTokens = inputTokens + cacheReadTokens + cacheWriteTokens;
  if (
    cacheReadTokens === 0 &&
    cacheWriteTokens === 0 &&
    isPlainRecord(streamTimings)
  ) {
    const timingsCacheN = Math.trunc(finiteNonNegative(streamTimings.cache_n));
    if (timingsCacheN > 0) {
      const timingsPromptN = Math.trunc(
        finiteNonNegative(streamTimings.prompt_n),
      );
      cacheReadTokens = timingsCacheN;
      promptTokens = Math.max(inputTokens, cacheReadTokens + timingsPromptN);
      inputTokens = Math.max(0, promptTokens - cacheReadTokens);
    }
  }
  if (promptTokens <= 0) {
    return undefined;
  }
  const kvHitRatio = Math.round((cacheReadTokens / promptTokens) * 1e6) / 1e6;
  return {
    inputTokens,
    cacheReadTokens,
    cacheWriteTokens,
    promptTokens,
    outputTokens,
    kvHitRatio,
  };
}

function splitQualifiedModel(rawProvider, rawModel) {
  let provider = typeof rawProvider === "string" ? rawProvider.trim() : "";
  let model = typeof rawModel === "string" ? rawModel.trim() : "";
  if (!provider && model) {
    const slash = model.indexOf("/");
    if (slash > 0 && slash < model.length - 1) {
      provider = model.slice(0, slash);
      model = model.slice(slash + 1);
    }
  } else if (provider && model.startsWith(`${provider}/`)) {
    model = model.slice(provider.length + 1);
  }
  return { provider, model };
}

/**
 * Emits fire-and-forget per-turn KV prefix telemetry via ctx.ui.setStatus
 * without mutating prompts, tools, payloads, or messages.
 */
export function registerKvCacheTelemetry(pi, options = {}) {
  if (typeof pi?.on !== "function") {
    return false;
  }
  const configuredStrataPin = Boolean(options?.strataPinActive);
  let turnIndex = 0;
  let sawTurnStart = false;
  let assistantStreaming = false;
  let pendingRequest;
  let pendingStreamTimings;

  pi.on("agent_start", () => {
    turnIndex = 0;
    sawTurnStart = false;
    assistantStreaming = false;
    pendingRequest = undefined;
    pendingStreamTimings = undefined;
    return undefined;
  });

  pi.on("agent_end", () => {
    assistantStreaming = false;
    pendingRequest = undefined;
    pendingStreamTimings = undefined;
    return undefined;
  });

  pi.on("turn_start", (event) => {
    assistantStreaming = false;
    pendingRequest = undefined;
    pendingStreamTimings = undefined;
    if (Number.isInteger(event?.turnIndex) && event.turnIndex >= 0) {
      sawTurnStart = true;
      turnIndex = event.turnIndex;
    }
    return undefined;
  });

  pi.on("before_provider_request", (event, ctx) => {
    // Ignore mid-stream background requests (such as CacheWarmer refreshes) so
    // they cannot overwrite the active assistant turn's snapshot.
    if (assistantStreaming) {
      return undefined;
    }
    pendingStreamTimings = undefined;
    pendingRequest = {
      deferredToolsLoaded: hasLoadedDeferredMcpTools(pi),
      strataPinActive:
        configuredStrataPin || isPlainRecord(event?.payload?.strata_pin),
      provider:
        typeof ctx?.model?.provider === "string"
          ? ctx.model.provider
          : undefined,
      model: typeof ctx?.model?.id === "string" ? ctx.model.id : undefined,
    };
    return undefined;
  });

  pi.on("message_start", (event) => {
    if (event?.message?.role === "assistant") {
      assistantStreaming = true;
    }
    return undefined;
  });

  pi.on("provider_stream_event", (event) => {
    if (!assistantStreaming && pendingRequest === undefined) {
      return undefined;
    }
    const timings = isPlainRecord(event?.data?.timings)
      ? event.data.timings
      : undefined;
    if (timings) {
      pendingStreamTimings = {
        cache_n: timings.cache_n,
        prompt_n: timings.prompt_n,
      };
    }
    return undefined;
  });

  pi.on("message_end", (event, ctx) => {
    const message = event?.message;
    if (message?.role !== "assistant") {
      return undefined;
    }
    assistantStreaming = false;
    const requestSnapshot = pendingRequest;
    const streamTimings = pendingStreamTimings;
    pendingRequest = undefined;
    pendingStreamTimings = undefined;
    const currentTurnIndex = turnIndex;
    if (!sawTurnStart) {
      turnIndex += 1;
    }
    const summary = summarizeTurnKvUsage(message.usage, streamTimings);
    if (!summary) {
      return undefined;
    }
    const { provider, model } = splitQualifiedModel(
      message.provider ?? requestSnapshot?.provider ?? ctx?.model?.provider,
      message.model ?? requestSnapshot?.model ?? ctx?.model?.id,
    );
    const strataPinActive =
      configuredStrataPin || Boolean(requestSnapshot?.strataPinActive);
    ctx?.ui?.setStatus?.(
      KV_CACHE_STATUS_KEY,
      JSON.stringify({
        turnIndex: currentTurnIndex,
        provider,
        model,
        strataPinActive,
        inputTokens: summary.inputTokens,
        cacheReadTokens: summary.cacheReadTokens,
        cacheWriteTokens: summary.cacheWriteTokens,
        promptTokens: summary.promptTokens,
        outputTokens: summary.outputTokens,
        kvHitRatio: summary.kvHitRatio,
        deferredToolsLoaded: Boolean(requestSnapshot?.deferredToolsLoaded),
      }),
    );
    return undefined;
  });

  return true;
}

export const COMPACTION_FAILURE_STATUS_KEY = "linger.compaction_failure";

const COMPACTION_SUMMARIZATION_OVERHEAD_CHARS = 3600;
const COMPACTION_TURN_PREFIX_OVERHEAD_CHARS = 1600;

const COMPACTION_CLIP_PROFILES = [
  {
    toolCallArgChars: 1500,
    toolResultChars: 1000,
    messageTextChars: 3000,
    dropOldest: false,
  },
  {
    toolCallArgChars: 400,
    toolResultChars: 400,
    messageTextChars: 1200,
    dropOldest: true,
  },
];

const TOO_LONG_ERROR_CODES = new Set([
  "exceed_context_size_error",
  "context_length_exceeded",
  "context_window_exceeded",
  "contextWindowExceeded",
  "prompt_too_long",
  "request_too_large",
]);

const FATAL_ERROR_CODES = new Set([
  "invalid_api_key",
  "authentication_error",
  "authentication_failed",
  "unauthorized",
  "UNAUTHENTICATED",
  "PERMISSION_DENIED",
  "model_not_found",
  "model_not_loaded",
  "insufficient_quota",
  "billing",
  "permission_error",
]);

const RETRYABLE_ERROR_CODES = new Set([
  "provider_transport_failure",
  "server_error",
  "overloaded_error",
  "service_unavailable",
  "unavailable_error",
  "rate_limit_exceeded",
  "rate_limit",
  "rate_limit_error",
  "too_many_requests",
  "RESOURCE_EXHAUSTED",
  "UNAVAILABLE",
  "INTERNAL",
  "ECONNRESET",
  "ECONNREFUSED",
  "ETIMEDOUT",
  "ENOTFOUND",
  "EAI_AGAIN",
  "EPIPE",
  "EHOSTUNREACH",
  "ENETUNREACH",
  "ECONNABORTED",
  "ERR_STREAM_PREMATURE_CLOSE",
  "UND_ERR_CONNECT_TIMEOUT",
  "UND_ERR_SOCKET",
  "UND_ERR_HEADERS_TIMEOUT",
  "UND_ERR_BODY_TIMEOUT",
  "TimeoutError",
]);

const DEFAULT_COMPACTION_RETRY_DELAY_MS = 1000;
const MAX_COMPACTION_RETRY_DELAY_MS = 10_000;
const MAX_SSE_EVENT_BUFFER_CHARS = 64 * 1024;
const NO_CUSTOM_FETCH_APIS = new Set([
  "google-vertex",
  "google-generative-ai",
  "google-gemini-cli",
  "bedrock-converse-stream",
]);

const FATAL_HTTP_STATUSES = new Set([401, 403, 404]);
const RETRYABLE_HTTP_STATUSES = new Set([
  408, 429, 500, 502, 503, 504, 520, 524,
]);
const STRUCTURED_HTTP_STATUS_KEYS = [
  "status",
  "statusCode",
  "httpStatusCode",
  "http_status_code",
];
const STRUCTURED_HTTP_PREFIX_PATTERNS = [
  /^([45][0-9]{2})(?::\s|\s+\{|\s+status code\b)/,
  /^[A-Za-z][A-Za-z0-9._ -]{0,63}\(([45][0-9]{2})\):\s/,
];

/**
 * Estimates tokens from UTF-8 byte length so multi-byte non-ASCII text does
 * not undercount compared to UTF-16 code-unit length.
 */
export function estimateUtf8Tokens(text) {
  if (typeof text !== "string" || text.length === 0) {
    return 0;
  }
  return Math.ceil(Buffer.byteLength(text, "utf8") / 4);
}

/**
 * Computes the safety buffer reserved for summarization output tokens and
 * tokenizer/overhead variance inside `contextWindow`.
 */
export function compactionBufferTokens(contextWindow) {
  if (!positiveInt(contextWindow)) {
    return 0;
  }
  const outputReserve = Math.min(4096, Math.floor(contextWindow / 4));
  const safetyMargin = Math.max(2048, Math.floor(contextWindow * 0.15));
  return Math.min(
    Math.floor(contextWindow * 0.4),
    outputReserve + safetyMargin,
  );
}

/**
 * Estimates the outbound summarization request tokens for `preparation` across
 * both main history summarization and split-turn prefix summarization.
 */
export function estimateCompactionTokens(preparation, customInstructions) {
  const messagesToSummarize = Array.isArray(preparation?.messagesToSummarize)
    ? preparation.messagesToSummarize
    : [];
  const turnPrefixMessages = Array.isArray(preparation?.turnPrefixMessages)
    ? preparation.turnPrefixMessages
    : [];
  const previousSummary =
    typeof preparation?.previousSummary === "string"
      ? preparation.previousSummary
      : "";
  const customText =
    typeof customInstructions === "string" ? customInstructions : "";

  let historyTokens = 0;
  if (messagesToSummarize.length > 0) {
    const serializedHistory = serializeConversation(
      convertToLlm(messagesToSummarize),
    );
    historyTokens =
      estimateUtf8Tokens(serializedHistory) +
      estimateUtf8Tokens(previousSummary) +
      estimateUtf8Tokens(customText) +
      Math.ceil(COMPACTION_SUMMARIZATION_OVERHEAD_CHARS / 4);
  }

  let turnPrefixTokens = 0;
  if (preparation?.isSplitTurn && turnPrefixMessages.length > 0) {
    const serializedTurnPrefix = serializeConversation(
      convertToLlm(turnPrefixMessages),
    );
    turnPrefixTokens =
      estimateUtf8Tokens(serializedTurnPrefix) +
      estimateUtf8Tokens(customText) +
      Math.ceil(COMPACTION_TURN_PREFIX_OVERHEAD_CHARS / 4);
  }

  return {
    maxRequestTokens: Math.max(historyTokens, turnPrefixTokens),
    historyTokens,
    turnPrefixTokens,
  };
}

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

function truncateHeadTail(text, maxChars) {
  if (typeof text !== "string" || text.length <= maxChars) {
    return text;
  }
  const omitted = text.length - maxChars;
  const marker = `\n[... ${omitted} chars omitted for compaction]\n`;
  if (maxChars <= 64) {
    return `${safeSlicePrefix(text, maxChars)}${marker}`;
  }
  const headLen = Math.ceil(maxChars * 0.6);
  const tailLen = maxChars - headLen;
  return `${safeSlicePrefix(text, headLen)}${marker}${safeSliceSuffix(text, tailLen)}`;
}

function clipContentArray(content, maxChars) {
  if (!Array.isArray(content)) {
    return typeof content === "string"
      ? truncateHeadTail(content, maxChars)
      : content;
  }
  return content.map((block) => {
    if (
      block &&
      typeof block === "object" &&
      block.type === "text" &&
      typeof block.text === "string"
    ) {
      return { ...block, text: truncateHeadTail(block.text, maxChars) };
    }
    return block;
  });
}

function clipToolCallArguments(args, maxChars) {
  if (!args || typeof args !== "object" || Array.isArray(args)) {
    return args;
  }
  const clipped = {};
  for (const [key, value] of Object.entries(args)) {
    if (typeof value === "string") {
      clipped[key] = truncateHeadTail(value, maxChars);
    } else if (value !== null && typeof value === "object") {
      const json = JSON.stringify(value);
      clipped[key] =
        typeof json === "string" && json.length > maxChars
          ? truncateHeadTail(json, maxChars)
          : value;
    } else {
      clipped[key] = value;
    }
  }
  return clipped;
}

function clipCompactionMessage(message, profile) {
  if (!message || typeof message !== "object") {
    return message;
  }
  switch (message.role) {
    case "user":
      return {
        ...message,
        content: clipContentArray(message.content, profile.messageTextChars),
      };
    case "toolResult":
      return {
        ...message,
        content: clipContentArray(message.content, profile.toolResultChars),
      };
    case "assistant": {
      if (!Array.isArray(message.content)) {
        return { ...message };
      }
      const nextContent = [];
      for (const block of message.content) {
        if (!block || typeof block !== "object") {
          nextContent.push(block);
          continue;
        }
        if (block.type === "text" && typeof block.text === "string") {
          nextContent.push({
            ...block,
            text: truncateHeadTail(block.text, profile.messageTextChars),
          });
          continue;
        }
        if (block.type === "toolCall") {
          nextContent.push({
            ...block,
            arguments: clipToolCallArguments(
              block.arguments,
              profile.toolCallArgChars,
            ),
          });
          continue;
        }
        nextContent.push(block);
      }
      return { ...message, content: nextContent };
    }
    case "bashExecution":
      return {
        ...message,
        ...(typeof message.output === "string"
          ? {
              output: truncateHeadTail(message.output, profile.toolResultChars),
            }
          : {}),
      };
    case "custom":
      return {
        ...message,
        content: clipContentArray(message.content, profile.messageTextChars),
      };
    case "branchSummary":
    case "compactionSummary":
      return {
        ...message,
        ...(typeof message.summary === "string"
          ? {
              summary: truncateHeadTail(
                message.summary,
                profile.messageTextChars,
              ),
            }
          : {}),
      };
    default:
      return { ...message };
  }
}

function estimateSerializedMessagesTokens(messages) {
  if (!Array.isArray(messages) || messages.length === 0) {
    return 0;
  }
  return estimateUtf8Tokens(serializeConversation(convertToLlm(messages)));
}

function trimOldestMessagesToTarget(messages, fixedTokens, targetTokens) {
  if (messages.length <= 1 || !positiveInt(targetTokens)) {
    return messages;
  }
  if (
    estimateSerializedMessagesTokens(messages) + fixedTokens <=
    targetTokens
  ) {
    return messages;
  }
  if (
    estimateSerializedMessagesTokens(messages.slice(messages.length - 1)) +
      fixedTokens >
    targetTokens
  ) {
    return messages.slice(messages.length - 1);
  }
  let lo = 0;
  let hi = messages.length - 1;
  while (lo + 1 < hi) {
    const mid = Math.floor((lo + hi) / 2);
    if (
      estimateSerializedMessagesTokens(messages.slice(mid)) + fixedTokens <=
      targetTokens
    ) {
      hi = mid;
    } else {
      lo = mid;
    }
  }
  return messages.slice(hi);
}

/**
 * Returns a non-mutating clipped copy of `preparation`, or `null` when
 * nothing remains or aggressive clipping still cannot fit `targetTokens`.
 */
export function clipCompactionPreparation(
  preparation,
  level,
  targetTokens,
  customInstructions,
) {
  if (!preparation || typeof preparation !== "object") {
    return null;
  }
  const profile = COMPACTION_CLIP_PROFILES[level >= 1 ? 1 : 0];
  let messagesToSummarize = Array.isArray(preparation.messagesToSummarize)
    ? preparation.messagesToSummarize.map((msg) =>
        clipCompactionMessage(msg, profile),
      )
    : [];
  let turnPrefixMessages = Array.isArray(preparation.turnPrefixMessages)
    ? preparation.turnPrefixMessages.map((msg) =>
        clipCompactionMessage(msg, profile),
      )
    : [];

  if (messagesToSummarize.length === 0 && turnPrefixMessages.length === 0) {
    return null;
  }

  let clipped = {
    ...preparation,
    messagesToSummarize,
    turnPrefixMessages,
  };

  if (!profile.dropOldest) {
    return clipped;
  }

  const previousSummary =
    typeof clipped.previousSummary === "string" ? clipped.previousSummary : "";
  const customText =
    typeof customInstructions === "string" ? customInstructions : "";
  const historyFixedTokens =
    estimateUtf8Tokens(previousSummary) +
    estimateUtf8Tokens(customText) +
    Math.ceil(COMPACTION_SUMMARIZATION_OVERHEAD_CHARS / 4);
  messagesToSummarize = trimOldestMessagesToTarget(
    messagesToSummarize,
    historyFixedTokens,
    targetTokens,
  );

  if (clipped.isSplitTurn) {
    const turnPrefixFixedTokens =
      estimateUtf8Tokens(customText) +
      Math.ceil(COMPACTION_TURN_PREFIX_OVERHEAD_CHARS / 4);
    turnPrefixMessages = trimOldestMessagesToTarget(
      turnPrefixMessages,
      turnPrefixFixedTokens,
      targetTokens,
    );
  }

  clipped = {
    ...clipped,
    messagesToSummarize,
    turnPrefixMessages,
  };

  const finalTokens = estimateCompactionTokens(
    clipped,
    customInstructions,
  ).maxRequestTokens;
  if (positiveInt(targetTokens) && finalTokens > targetTokens) {
    return null;
  }
  return clipped;
}

/**
 * Applies the 3-tier pre-compaction admission check:
 * Tier 1 (> contextWindow): unexecutable;
 * Tier 2 (> contextWindow - buffer): soft-clip and re-check;
 * Tier 3 (<= contextWindow - buffer): executable.
 */
export function evaluateCompactionAdmission(
  preparation,
  contextWindow,
  customInstructions,
) {
  if (!preparation || !positiveInt(contextWindow)) {
    return {
      executable: false,
      tier: 1,
      estimatedTokens: 0,
      contextWindow: contextWindow ?? 0,
      safeLimit: 0,
    };
  }
  const buffer = compactionBufferTokens(contextWindow);
  const safeLimit = contextWindow - buffer;
  const estimated = estimateCompactionTokens(
    preparation,
    customInstructions,
  ).maxRequestTokens;

  if (estimated > contextWindow) {
    return {
      executable: false,
      tier: 1,
      estimatedTokens: estimated,
      contextWindow,
      safeLimit,
    };
  }

  if (estimated > safeLimit) {
    const clipped = clipCompactionPreparation(
      preparation,
      0,
      safeLimit,
      customInstructions,
    );
    const clippedTokens = clipped
      ? estimateCompactionTokens(clipped, customInstructions).maxRequestTokens
      : Number.POSITIVE_INFINITY;
    if (!clipped || clippedTokens > safeLimit) {
      return {
        executable: false,
        tier: 2,
        estimatedTokens: estimated,
        clippedTokens,
        contextWindow,
        safeLimit,
      };
    }
    return {
      executable: true,
      tier: 2,
      preparation: clipped,
      estimatedTokens: clippedTokens,
      contextWindow,
      safeLimit,
    };
  }

  return {
    executable: true,
    tier: 3,
    preparation,
    estimatedTokens: estimated,
    contextWindow,
    safeLimit,
  };
}

function isHttpErrorStatus(value) {
  return Number.isInteger(value) && value >= 400 && value <= 599;
}

function extractBalancedJsonObject(text, startIndex) {
  let depth = 0;
  let inString = false;
  let escaped = false;
  for (let i = startIndex; i < text.length; i += 1) {
    const ch = text[i];
    if (inString) {
      if (escaped) {
        escaped = false;
      } else if (ch === "\\") {
        escaped = true;
      } else if (ch === '"') {
        inString = false;
      }
      continue;
    }
    if (ch === '"') {
      inString = true;
    } else if (ch === "{") {
      depth += 1;
    } else if (ch === "}") {
      depth -= 1;
      if (depth === 0) {
        return text.slice(startIndex, i + 1);
      }
    }
  }
  return undefined;
}

function collectStructuredFieldsFromObject(obj, state) {
  if (!obj || typeof obj !== "object" || Array.isArray(obj)) {
    return;
  }
  for (const key of STRUCTURED_HTTP_STATUS_KEYS) {
    if (isHttpErrorStatus(obj[key]) && state.statusCode === undefined) {
      state.statusCode = obj[key];
    }
  }
  if (isHttpErrorStatus(obj.code) && state.statusCode === undefined) {
    state.statusCode = obj.code;
  }
  for (const key of ["code", "errorCode", "error_code", "type", "reason"]) {
    const value = obj[key];
    if (typeof value === "string" && value.trim()) {
      state.tokens.add(value.trim());
    } else if (
      typeof value === "number" &&
      Number.isInteger(value) &&
      !isHttpErrorStatus(value)
    ) {
      state.tokens.add(String(value));
    }
  }
}

function extractStructuredFieldsFromText(text, state) {
  if (typeof text !== "string" || !text.trim()) {
    return;
  }
  const trimmed = text.trim();
  if (state.statusCode === undefined) {
    for (const pattern of STRUCTURED_HTTP_PREFIX_PATTERNS) {
      const match = trimmed.match(pattern);
      if (match) {
        const parsed = Number.parseInt(match[1], 10);
        if (isHttpErrorStatus(parsed)) {
          state.statusCode = parsed;
          break;
        }
      }
    }
  }
  for (let i = 0; i < trimmed.length; i += 1) {
    if (trimmed[i] !== "{") {
      continue;
    }
    const candidate = extractBalancedJsonObject(trimmed, i);
    if (!candidate) {
      break;
    }
    try {
      const parsed = JSON.parse(candidate);
      if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
        if (
          parsed.error &&
          typeof parsed.error === "object" &&
          !Array.isArray(parsed.error)
        ) {
          collectStructuredFieldsFromObject(parsed.error, state);
        }
        collectStructuredFieldsFromObject(parsed, state);
        return;
      }
    } catch {
      // Keep scanning in case a non-JSON brace precedes an embedded JSON object.
    }
  }
}

function extractProviderStreamErrorEvent(streamEvent) {
  if (!isPlainRecord(streamEvent)) {
    return undefined;
  }
  if (streamEvent.type === "error") {
    return isPlainRecord(streamEvent.error) ? streamEvent.error : streamEvent;
  }
  if (streamEvent.type === "response.failed") {
    return isPlainRecord(streamEvent.response?.error)
      ? streamEvent.response.error
      : undefined;
  }
  return undefined;
}

function finiteNonNegative(value) {
  return typeof value === "number" && Number.isFinite(value) && value >= 0
    ? value
    : 0;
}

function collectDiagnosticsStructuredFields(diagnostics, state) {
  if (!Array.isArray(diagnostics)) {
    return;
  }
  for (const entry of diagnostics) {
    if (!entry || typeof entry !== "object") {
      continue;
    }
    if (
      entry.type === "provider_transport_failure" &&
      typeof entry.details?.fallbackTransport === "string" &&
      entry.details.fallbackTransport.trim() !== ""
    ) {
      continue;
    }
    collectStructuredFieldsFromObject(entry.details, state);
    collectStructuredFieldsFromObject(entry.error, state);
    if (entry.type === "provider_transport_failure") {
      state.tokens.add(entry.type);
    }
  }
}

function collectErrorChainStructuredFields(
  root,
  state,
  { treatAbortAsAborted = true } = {},
) {
  let current = root;
  const visited = new Set();
  for (
    let depth = 0;
    depth < 6 &&
    current &&
    typeof current === "object" &&
    !visited.has(current);
    depth += 1
  ) {
    visited.add(current);
    if (current.name === "TimeoutError") {
      state.tokens.add("TimeoutError");
    } else if (current.name === "AbortError") {
      if (treatAbortAsAborted) {
        state.aborted = true;
      } else {
        state.tokens.add("TimeoutError");
      }
    }
    if (state.statusCode === undefined) {
      if (isHttpErrorStatus(current.status)) {
        state.statusCode = current.status;
      } else if (isHttpErrorStatus(current.statusCode)) {
        state.statusCode = current.statusCode;
      }
    }
    for (const candidate of [current.code, current.errno]) {
      if (typeof candidate === "string" && candidate.trim()) {
        state.tokens.add(candidate.trim());
      } else if (typeof candidate === "number" && Number.isInteger(candidate)) {
        state.tokens.add(String(candidate));
      }
    }
    if (typeof current.message === "string") {
      extractStructuredFieldsFromText(current.message, state);
    }
    current = current.cause;
  }
}

function lengthIndicatesContextOverflow(response, lengthContext = {}) {
  const state = {
    statusCode: undefined,
    tokens: new Set(),
  };
  collectDiagnosticsStructuredFields(response?.diagnostics, state);
  extractStructuredFieldsFromText(response?.errorMessage, state);
  if ([...state.tokens].some((token) => TOO_LONG_ERROR_CODES.has(token))) {
    return true;
  }
  const modelMaxTokens = positiveInt(lengthContext.modelMaxTokens);
  const usage = isPlainRecord(response?.usage) ? response.usage : undefined;
  const output = usage ? finiteNonNegative(usage.output) : 0;
  if (usage && modelMaxTokens !== undefined && output >= modelMaxTokens) {
    return false;
  }
  const requestMaxTokens = positiveInt(lengthContext.requestMaxTokens);
  if (
    requestMaxTokens !== undefined &&
    modelMaxTokens !== undefined &&
    requestMaxTokens < modelMaxTokens
  ) {
    return true;
  }
  const contextWindow = positiveInt(lengthContext.contextWindow);
  if (contextWindow === undefined || !usage) {
    return false;
  }
  const input = finiteNonNegative(usage.input);
  const cacheRead = finiteNonNegative(usage.cacheRead);
  const cacheWrite = finiteNonNegative(usage.cacheWrite);
  const total =
    finiteNonNegative(usage.totalTokens) ||
    input + output + cacheRead + cacheWrite;
  if (total >= contextWindow) {
    return true;
  }
  return (
    output === 0 && input + cacheRead >= Math.floor((contextWindow * 99) / 100)
  );
}

/**
 * Classifies a compaction failure strictly from structured fields (stopReason,
 * HTTP status codes, and API/runtime/transport error codes) without matching error prose.
 */
export function classifyCompactionError(
  response,
  error,
  signal,
  streamError,
  context = {},
) {
  const state = {
    statusCode: isHttpErrorStatus(context?.httpStatus)
      ? context.httpStatus
      : undefined,
    tokens: new Set(),
    aborted: false,
  };
  const callerAborted = Boolean(
    signal?.aborted || response?.stopReason === "aborted",
  );
  collectErrorChainStructuredFields(error, state, {
    treatAbortAsAborted: true,
  });
  collectErrorChainStructuredFields(context?.transportError, state, {
    treatAbortAsAborted: callerAborted,
  });

  if (callerAborted || state.aborted) {
    return { kind: "aborted" };
  }
  if (response?.stopReason === "length") {
    return lengthIndicatesContextOverflow(response, context)
      ? { kind: "too_long" }
      : { kind: "length_exhausted" };
  }

  collectDiagnosticsStructuredFields(response?.diagnostics, state);

  if (isPlainRecord(streamError)) {
    if (isPlainRecord(streamError.error)) {
      collectStructuredFieldsFromObject(streamError.error, state);
    }
    collectStructuredFieldsFromObject(streamError, state);
  }

  extractStructuredFieldsFromText(response?.errorMessage, state);
  if (typeof error === "string") {
    extractStructuredFieldsFromText(error, state);
  }

  if (
    state.statusCode === 413 ||
    [...state.tokens].some((token) => TOO_LONG_ERROR_CODES.has(token))
  ) {
    return { kind: "too_long" };
  }
  if (
    FATAL_HTTP_STATUSES.has(state.statusCode) ||
    [...state.tokens].some((token) => FATAL_ERROR_CODES.has(token))
  ) {
    return { kind: "fatal" };
  }
  if (
    RETRYABLE_HTTP_STATUSES.has(state.statusCode) ||
    [...state.tokens].some((token) => RETRYABLE_ERROR_CODES.has(token))
  ) {
    return { kind: "retryable" };
  }
  return { kind: "fatal" };
}

export function parseRetryAfterHeaderMs(headers) {
  if (!headers || typeof headers.get !== "function") {
    return undefined;
  }
  const retryAfterMs = headers.get("retry-after-ms");
  if (retryAfterMs) {
    const parsedMs = Number.parseFloat(retryAfterMs);
    if (Number.isFinite(parsedMs) && parsedMs >= 0) {
      return parsedMs;
    }
  }
  const retryAfter = headers.get("retry-after");
  if (retryAfter) {
    const seconds = Number.parseFloat(retryAfter);
    if (Number.isFinite(seconds) && seconds >= 0) {
      return seconds * 1000;
    }
    const parsedDate = Date.parse(retryAfter);
    if (Number.isFinite(parsedDate)) {
      return Math.max(0, parsedDate - Date.now());
    }
  }
  return undefined;
}

function abortableCompactionSleep(ms, signal) {
  if (signal?.aborted) {
    const abortErr = new Error("Request aborted");
    abortErr.name = "AbortError";
    return Promise.reject(abortErr);
  }
  if (ms <= 0) {
    return Promise.resolve();
  }
  return new Promise((resolve, reject) => {
    const onAbort = () => {
      clearTimeout(timer);
      const abortErr = new Error("Request aborted");
      abortErr.name = "AbortError";
      reject(abortErr);
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

/**
 * Runs 3-tier compaction admission followed by at most 2 compression attempts:
 * one retry with aggressive clipping on `too_long`/`length_exhausted`, or one
 * backed-off retry on a transient retryable error.
 */
export async function runGuardedCompaction({
  preparation,
  contextWindow,
  modelMaxTokens,
  customInstructions,
  signal,
  conductCompress,
  sleepFn = abortableCompactionSleep,
  retryDelayMs = DEFAULT_COMPACTION_RETRY_DELAY_MS,
}) {
  const admission = evaluateCompactionAdmission(
    preparation,
    contextWindow,
    customInstructions,
  );
  if (!admission.executable) {
    return {
      status: "unexecutable",
      detail: `Compaction input (${admission.estimatedTokens} estimated tokens) cannot fit within context window (${admission.contextWindow})`,
      admission,
    };
  }

  let currentPrep = admission.preparation;
  const aggressiveTarget = Math.max(
    1024,
    Math.floor(admission.safeLimit * 0.65),
  );
  let lastKind = "fatal";
  let lastDetail = "Pi compaction failed";

  for (let attempt = 0; attempt < 2; attempt += 1) {
    const outcome = await conductCompress(currentPrep, attempt);
    if (outcome?.ok) {
      return {
        status: "compacted",
        compaction: outcome.compaction,
        attempts: attempt + 1,
      };
    }
    const classified = classifyCompactionError(
      outcome?.response,
      outcome?.error,
      signal,
      outcome?.streamError,
      {
        contextWindow,
        modelMaxTokens,
        requestMaxTokens: outcome?.requestMaxTokens,
        transportError: outcome?.transportError,
        httpStatus: outcome?.httpStatus,
      },
    );
    lastKind = classified.kind;
    if (typeof outcome?.detail === "string" && outcome.detail.trim()) {
      lastDetail = outcome.detail.trim();
    }
    if (classified.kind === "aborted") {
      return { status: "aborted", attempts: attempt + 1 };
    }
    if (attempt === 1) {
      break;
    }
    if (
      classified.kind === "too_long" ||
      classified.kind === "length_exhausted"
    ) {
      const clipped = clipCompactionPreparation(
        currentPrep,
        1,
        aggressiveTarget,
        customInstructions,
      );
      if (!clipped) {
        break;
      }
      currentPrep = clipped;
      continue;
    }
    if (classified.kind === "retryable") {
      const delayMs =
        Number.isFinite(outcome?.retryAfterMs) && outcome.retryAfterMs >= 0
          ? Math.min(outcome.retryAfterMs, MAX_COMPACTION_RETRY_DELAY_MS)
          : Math.min(Math.max(0, retryDelayMs), MAX_COMPACTION_RETRY_DELAY_MS);
      try {
        await sleepFn(delayMs, signal);
      } catch (sleepError) {
        if (signal?.aborted || sleepError?.name === "AbortError") {
          return { status: "aborted", attempts: attempt + 1 };
        }
      }
      if (signal?.aborted) {
        return { status: "aborted", attempts: attempt + 1 };
      }
      continue;
    }
    break;
  }

  return lastKind === "too_long"
    ? { status: "unexecutable", detail: lastDetail, admission }
    : { status: "failed", detail: lastDetail, admission };
}

function isEventStreamContentType(headers) {
  if (!headers || typeof headers.get !== "function") {
    return false;
  }
  return (headers.get("content-type") ?? "")
    .toLowerCase()
    .includes("text/event-stream");
}

function createSseBlockObserver(onObservation) {
  const decoder = new TextDecoder();
  let buffer = "";
  let tailForDiscard = "";
  let discardingOversized = false;

  const processBlock = (block) => {
    let eventName = "";
    const dataLines = [];
    for (const line of block.split(/\r?\n/u)) {
      if (line.startsWith("event:")) {
        eventName = line.slice(6).trim();
      } else if (line.startsWith("data:")) {
        dataLines.push(line.slice(5).trimStart());
      }
    }
    if (dataLines.length === 0) {
      return;
    }
    const data = dataLines.join("\n").trim();
    if (!data || data === "[DONE]") {
      return;
    }
    if (
      eventName !== "error" &&
      eventName !== "response.failed" &&
      !data.includes('"error"') &&
      !data.includes('"response.failed"')
    ) {
      return;
    }
    try {
      const parsed = JSON.parse(data);
      if (!isPlainRecord(parsed)) {
        return;
      }
      const extracted =
        extractProviderStreamErrorEvent(parsed) ??
        (isPlainRecord(parsed.error)
          ? parsed.error
          : eventName === "error"
            ? parsed
            : undefined);
      if (extracted) {
        onObservation?.({ streamError: extracted });
      }
    } catch {
      // Non-JSON SSE data is forwarded unchanged.
    }
  };

  return {
    push(chunk) {
      const text =
        typeof chunk === "string"
          ? chunk
          : decoder.decode(chunk, { stream: true });
      if (!text) {
        return;
      }
      if (discardingOversized) {
        const combined = tailForDiscard + text;
        const match = /\r?\n\r?\n/u.exec(combined);
        if (!match) {
          tailForDiscard = combined.slice(-4);
          return;
        }
        discardingOversized = false;
        tailForDiscard = "";
        buffer = combined.slice(match.index + match[0].length);
      } else {
        buffer += text;
      }
      for (;;) {
        const match = /\r?\n\r?\n/u.exec(buffer);
        if (!match) {
          break;
        }
        const block = buffer.slice(0, match.index);
        buffer = buffer.slice(match.index + match[0].length);
        processBlock(block);
      }
      if (buffer.length > MAX_SSE_EVENT_BUFFER_CHARS) {
        discardingOversized = true;
        tailForDiscard = buffer.slice(-4);
        buffer = "";
      }
    },
    flush() {
      const tail = decoder.decode();
      if (tail && !discardingOversized) {
        buffer += tail;
      }
      if (!discardingOversized && buffer.trim()) {
        processBlock(buffer);
      }
      buffer = "";
    },
  };
}

/**
 * Wraps fetch to capture Retry-After headers, pre-yield SSE error payloads,
 * and transport/socket errors before the provider SDK flattens or drops them.
 */
export function createObservingCompactionFetch(baseFetch, onObservation) {
  return async (input, init) => {
    let response;
    try {
      response = await baseFetch(input, init);
    } catch (error) {
      onObservation?.({ transportError: error });
      throw error;
    }
    if (isHttpErrorStatus(response?.status)) {
      onObservation?.({ httpStatus: response.status });
    }
    const retryAfterMs = parseRetryAfterHeaderMs(response?.headers);
    if (retryAfterMs !== undefined) {
      onObservation?.({ retryAfterMs });
    }
    if (
      !response?.ok ||
      !response?.body ||
      typeof response.body.getReader !== "function" ||
      !isEventStreamContentType(response.headers)
    ) {
      return response;
    }
    const observer = createSseBlockObserver(onObservation);
    let reader;
    let cancelled = false;
    const observedBody = new ReadableStream({
      start() {
        reader = response.body.getReader();
      },
      async pull(controller) {
        try {
          const { done, value } = await reader.read();
          if (done) {
            observer.flush();
            controller.close();
            return;
          }
          if (value !== undefined) {
            observer.push(value);
          }
          controller.enqueue(value);
        } catch (error) {
          if (!cancelled && error?.name !== "AbortError") {
            onObservation?.({ transportError: error });
          }
          controller.error(error);
        }
      },
      cancel(reason) {
        cancelled = true;
        return reader?.cancel?.(reason);
      },
    });
    return new Response(observedBody, {
      status: response.status,
      statusText: response.statusText,
      headers: response.headers,
    });
  };
}

/**
 * Resolves Pi's effective provider timeout from in-memory session settings
 * (provider retry timeout override or HTTP idle timeout) without touching disk.
 */
export function resolveCompactionRequestTimeoutMs(pi) {
  try {
    if (typeof pi?.getSettings !== "function") {
      return undefined;
    }
    const rawSettings = pi.getSettings();
    if (!isPlainRecord(rawSettings)) {
      return undefined;
    }
    const settingsManager = SettingsManager.inMemory(rawSettings);
    const providerRetry = settingsManager.getProviderRetrySettings();
    const httpIdleTimeoutMs = settingsManager.getHttpIdleTimeoutMs();
    const effectiveTimeoutMs =
      httpIdleTimeoutMs === 0 ? 2147483647 : httpIdleTimeoutMs;
    return providerRetry.timeoutMs ?? effectiveTimeoutMs;
  } catch {
    return undefined;
  }
}

/**
 * Carries forward readFiles/modifiedFiles from the newest managed (fromHook)
 * compaction checkpoint without mutating `preparation`.
 */
export function carryManagedCompactionFileOps(preparation, branchEntries) {
  if (!isPlainRecord(preparation) || !Array.isArray(branchEntries)) {
    return preparation;
  }
  let latestCompaction;
  for (let i = branchEntries.length - 1; i >= 0; i -= 1) {
    const entry = branchEntries[i];
    if (entry?.type === "compaction") {
      latestCompaction = entry;
      break;
    }
  }
  if (
    !latestCompaction ||
    latestCompaction.fromHook !== true ||
    !isPlainRecord(latestCompaction.details)
  ) {
    return preparation;
  }
  const read = new Set(
    preparation.fileOps?.read instanceof Set ? preparation.fileOps.read : [],
  );
  const written = new Set(
    preparation.fileOps?.written instanceof Set
      ? preparation.fileOps.written
      : [],
  );
  const edited = new Set(
    preparation.fileOps?.edited instanceof Set
      ? preparation.fileOps.edited
      : [],
  );
  if (Array.isArray(latestCompaction.details.readFiles)) {
    for (const filePath of latestCompaction.details.readFiles) {
      if (typeof filePath === "string" && filePath) {
        read.add(filePath);
      }
    }
  }
  if (Array.isArray(latestCompaction.details.modifiedFiles)) {
    for (const filePath of latestCompaction.details.modifiedFiles) {
      if (typeof filePath === "string" && filePath) {
        edited.add(filePath);
      }
    }
  }
  return {
    ...preparation,
    fileOps: { read, written, edited },
  };
}

export function isCleanAgentEndReply(messages, fastStopToolCallIds) {
  if (!Array.isArray(messages)) {
    return false;
  }
  let lastAssistantIndex = -1;
  for (let i = messages.length - 1; i >= 0; i -= 1) {
    if (messages[i]?.role === "assistant") {
      lastAssistantIndex = i;
      break;
    }
  }
  if (lastAssistantIndex < 0) {
    return false;
  }
  const lastAssistant = messages[lastAssistantIndex];
  if (lastAssistant.stopReason === "stop") {
    return true;
  }
  if (
    lastAssistant.stopReason !== "toolUse" ||
    !fastStopToolCallIds ||
    !(fastStopToolCallIds.size > 0) ||
    typeof fastStopToolCallIds.has !== "function"
  ) {
    return false;
  }
  const trailing = messages.slice(lastAssistantIndex + 1);
  if (trailing.length === 0) {
    return false;
  }
  return trailing.every(
    (msg) =>
      msg?.role === "toolResult" &&
      msg.isError !== true &&
      fastStopToolCallIds.has(msg.toolCallId),
  );
}

// What an automatic compaction is asked to keep. Pi passes no instructions
// when it compacts on its own (`threshold` or `overflow`), so without this the
// summary of a long Run follows only Pi's generic prompt, while an idle
// compaction of the same session gets these keep requirements from the Agent
// Service. Must stay equal to renderCompactInstructions() in
// apps/node-services/src/agent/agent-features/context-restart/prompt.ts.
export const AUTO_COMPACTION_KEEP_INSTRUCTIONS = `Keep, for whoever continues this conversation:
- work in progress, and commitments made to whom;
- what you are waiting for, and from whom;
- Task ids and their current state;
- the latest human requests verbatim, with their message ids;
- agreements already settled in this Room;
- ids and paths of produced documents and files;
- the next step.
Drop completed and already reported process, and raw tool output. For anything the teamhub CLI can read again, keep only its id.`;

/**
 * The instructions an automatic compaction runs with: the ones the event
 * carries when it has any, otherwise the keep requirements above.
 */
export function autoCompactionInstructions(customInstructions) {
  return typeof customInstructions === "string" && customInstructions.trim()
    ? customInstructions
    : AUTO_COMPACTION_KEEP_INSTRUCTIONS;
}

/**
 * Registers the 3-tier compaction admission guard and phase-aware fail-fast
 * short-circuit for automatic compactions that cannot fit within context.
 */
export function registerCompactionGuard(
  pi,
  {
    compactFn = compact,
    sleepFn,
    retryDelayMs,
    zeroLlmLocalCompaction = zeroLlmLocalCompactionEnabled,
    fastStopToolCallIds,
  } = {},
) {
  if (typeof pi?.on !== "function") {
    return false;
  }
  let runPhase = "idle";
  let pendingPreRunOverflow = null;
  let lastAgentEndCleanReply = false;

  pi.on("session_start", () => {
    runPhase = "idle";
    pendingPreRunOverflow = null;
    lastAgentEndCleanReply = false;
    return undefined;
  });

  pi.on("agent_settled", () => {
    runPhase = "idle";
    pendingPreRunOverflow = null;
    lastAgentEndCleanReply = false;
    return undefined;
  });

  pi.on("session_before_compact", async (event, ctx) => {
    pendingPreRunOverflow = null;
    if (event?.reason === "manual") {
      return undefined;
    }
    const preparation = event?.preparation
      ? carryManagedCompactionFileOps(event.preparation, event.branchEntries)
      : undefined;
    if (preparation) {
      const zeroLlmCompaction = buildZeroLlmUiCompaction(
        { ...event, preparation },
        ctx,
      );
      if (zeroLlmCompaction) {
        return { compaction: zeroLlmCompaction };
      }
      const localCompaction = buildZeroLlmLocalCompaction(
        { ...event, preparation },
        ctx,
        { enabled: zeroLlmLocalCompaction },
      );
      if (localCompaction) {
        return { compaction: localCompaction };
      }
    }
    const phaseAtStart = runPhase;
    const contextWindow = positiveInt(ctx?.model?.contextWindow);
    if (
      !preparation ||
      !ctx?.model ||
      contextWindow === undefined ||
      typeof ctx?.modelRegistry?.streamSimple !== "function"
    ) {
      return undefined;
    }

    const customInstructions = autoCompactionInstructions(
      event.customInstructions,
    );
    const modelMaxTokens = positiveInt(ctx?.model?.maxTokens);
    const configuredTimeoutMs = resolveCompactionRequestTimeoutMs(pi);

    let lastResponse;
    let lastStreamError;
    let lastTransportError;
    let lastHttpStatus;
    let lastRetryAfterMs;
    let lastRequestMaxTokens;

    const resetAttemptObservations = () => {
      lastResponse = undefined;
      lastStreamError = undefined;
      lastTransportError = undefined;
      lastHttpStatus = undefined;
      lastRetryAfterMs = undefined;
      lastRequestMaxTokens = undefined;
    };

    const recordTransportObservation = (observation) => {
      if (!observation || typeof observation !== "object") {
        return;
      }
      if (observation.streamError !== undefined) {
        lastStreamError = observation.streamError;
      }
      if (observation.transportError !== undefined) {
        lastTransportError = observation.transportError;
      }
      if (isHttpErrorStatus(observation.httpStatus)) {
        lastHttpStatus = observation.httpStatus;
      }
      if (observation.retryAfterMs !== undefined) {
        lastRetryAfterMs = observation.retryAfterMs;
      }
    };

    const wrappedStreamFn = async (model, context, options) => {
      resetAttemptObservations();
      const priorOnProviderStreamEvent = options?.onProviderStreamEvent;
      const priorOnPayload = options?.onPayload;
      const effectiveTimeoutMs = options?.timeoutMs ?? configuredTimeoutMs;
      const rawFetch = options?.fetch ?? globalThis.fetch;
      const canWrapFetch =
        !NO_CUSTOM_FETCH_APIS.has(model?.api) && typeof rawFetch === "function";
      const wrappedOptions = {
        ...options,
        ...(effectiveTimeoutMs !== undefined
          ? { timeoutMs: effectiveTimeoutMs }
          : {}),
        maxRetries: 0,
        ...(canWrapFetch
          ? {
              fetch: createObservingCompactionFetch(
                rawFetch,
                recordTransportObservation,
              ),
            }
          : {}),
        onPayload: async (payload, payloadModel) => {
          const nextPayload =
            typeof priorOnPayload === "function"
              ? await priorOnPayload(payload, payloadModel)
              : undefined;
          const effectivePayload =
            nextPayload !== undefined ? nextPayload : payload;
          const requestCap = extractRequestMaxTokens(effectivePayload);
          if (requestCap !== undefined) {
            lastRequestMaxTokens = requestCap;
          }
          return nextPayload;
        },
        onProviderStreamEvent: async (streamEvent, streamModel) => {
          const extracted = extractProviderStreamErrorEvent(streamEvent);
          if (extracted) {
            lastStreamError = extracted;
          }
          if (typeof priorOnProviderStreamEvent === "function") {
            await priorOnProviderStreamEvent(streamEvent, streamModel);
          }
        },
      };
      const stream = await ctx.modelRegistry.streamSimple(
        model,
        context,
        wrappedOptions,
      );
      return {
        [Symbol.asyncIterator]: () => stream[Symbol.asyncIterator](),
        result: async () => {
          const response = await stream.result();
          lastResponse = response;
          return response;
        },
      };
    };

    const conductCompress = async (prep) => {
      resetAttemptObservations();
      try {
        const result = await compactFn(
          prep,
          ctx.model,
          undefined,
          undefined,
          customInstructions,
          event.signal,
          ctx.thinkingLevel,
          wrappedStreamFn,
          undefined,
          { enabled: false, maxRetries: 0 },
          undefined,
          undefined,
        );
        if (event.signal?.aborted || lastResponse?.stopReason === "aborted") {
          return {
            ok: false,
            response: lastResponse,
            streamError: lastStreamError,
            transportError: lastTransportError,
            httpStatus: lastHttpStatus,
            retryAfterMs: lastRetryAfterMs,
            requestMaxTokens: lastRequestMaxTokens,
            detail: "Compaction aborted",
          };
        }
        return { ok: true, compaction: result };
      } catch (error) {
        const detail =
          lastResponse?.errorMessage ||
          (error instanceof Error ? error.message : String(error));
        return {
          ok: false,
          response: lastResponse,
          streamError: lastStreamError,
          transportError: lastTransportError,
          httpStatus: lastHttpStatus,
          retryAfterMs: lastRetryAfterMs,
          requestMaxTokens: lastRequestMaxTokens,
          error,
          detail,
        };
      }
    };

    const result = await runGuardedCompaction({
      preparation,
      contextWindow,
      modelMaxTokens,
      customInstructions,
      signal: event.signal,
      conductCompress,
      ...(typeof sleepFn === "function" ? { sleepFn } : {}),
      ...(retryDelayMs !== undefined ? { retryDelayMs } : {}),
    });

    if (result.status === "compacted") {
      return { compaction: result.compaction };
    }
    if (result.status === "aborted") {
      return { cancel: true };
    }
    const isPreOrMidRun = phaseAtStart !== "post_run";
    if (isPreOrMidRun) {
      if (result.status !== "unexecutable") {
        return { cancel: true };
      }
      ctx?.ui?.setStatus?.(
        COMPACTION_FAILURE_STATUS_KEY,
        JSON.stringify({
          code: "context_too_long",
          status: result.status,
          reason: event.reason,
          abortRequested: true,
          detail: result.detail,
        }),
      );
      if (phaseAtStart === "running" || phaseAtStart === "starting") {
        ctx?.abort?.();
      } else {
        pendingPreRunOverflow = { detail: result.detail };
      }
      return { cancel: true };
    }

    if (event.reason !== "overflow" || lastAgentEndCleanReply) {
      return { cancel: true };
    }
    if (result.status === "unexecutable" || result.status === "failed") {
      ctx?.ui?.setStatus?.(
        COMPACTION_FAILURE_STATUS_KEY,
        JSON.stringify({
          code: "context_too_long",
          status: result.status,
          reason: event.reason,
          abortRequested: false,
          detail: result.detail,
        }),
      );
    }
    return { cancel: true };
  });

  pi.on("before_agent_start", (_event, ctx) => {
    runPhase = "starting";
    lastAgentEndCleanReply = false;
    if (!pendingPreRunOverflow) {
      return undefined;
    }
    pendingPreRunOverflow = null;
    ctx?.abort?.();
    return undefined;
  });

  pi.on("agent_start", () => {
    runPhase = "running";
    lastAgentEndCleanReply = false;
    pendingPreRunOverflow = null;
    return undefined;
  });

  pi.on("agent_end", (event) => {
    runPhase = "post_run";
    pendingPreRunOverflow = null;
    lastAgentEndCleanReply = isCleanAgentEndReply(
      event?.messages,
      fastStopToolCallIds,
    );
    return undefined;
  });

  return true;
}

export const INCOMPLETE_RESPONSE_ERROR =
  "Incomplete response returned, reason: max_output_tokens";

export const INCOMPLETE_OVERFLOW_RESPONSE_ERROR = JSON.stringify({
  error: {
    code: "context_length_exceeded",
    message: "Incomplete response returned, reason: context_length_exceeded",
  },
});

/**
 * Matches Codex's ResponseIncomplete handling for output-limit truncation (and
 * any truncated tool call): turns stopReason="length" into a terminal
 * non-retryable error before Pi's tool-call loop executes or fakes tool errors,
 * preserves the raw entry in the session transcript as trace evidence and for
 * usage accounting, and omits it from future model context and compaction via
 * context_edit. Non-tool-call context overflows stay untouched so Pi's overflow
 * compaction recovery continues to own them.
 */
export function registerIncompleteResponseGuard(pi) {
  if (typeof pi?.on !== "function") {
    return false;
  }
  const incompleteMessages = new WeakSet();
  let lastRequestMeta = {};
  let assistantStreaming = false;

  pi.on("agent_start", () => {
    lastRequestMeta = {};
    assistantStreaming = false;
    return undefined;
  });

  pi.on("agent_end", () => {
    lastRequestMeta = {};
    assistantStreaming = false;
    return undefined;
  });

  pi.on("before_provider_request", (event, ctx) => {
    // Mid-stream background requests such as Pi's CacheWarmer (max_tokens: 1)
    // share onPayload and must not overwrite the active turn's request metadata.
    if (assistantStreaming) {
      return undefined;
    }
    lastRequestMeta = {
      requestMaxTokens: extractRequestMaxTokens(event?.payload),
      modelMaxTokens: positiveInt(ctx?.model?.maxTokens),
      contextWindow: positiveInt(ctx?.model?.contextWindow),
    };
    return undefined;
  });

  pi.on("message_start", (event) => {
    if (event?.message?.role === "assistant") {
      assistantStreaming = true;
    }
    return undefined;
  });

  pi.on("message_end", (event, ctx) => {
    const message = event?.message;
    if (message?.role !== "assistant") {
      return undefined;
    }
    assistantStreaming = false;
    const requestMeta = lastRequestMeta;
    lastRequestMeta = {};
    if (message.stopReason !== "length") {
      return undefined;
    }
    const lengthContext = {
      requestMaxTokens: requestMeta.requestMaxTokens,
      modelMaxTokens:
        requestMeta.modelMaxTokens ?? positiveInt(ctx?.model?.maxTokens),
      contextWindow:
        requestMeta.contextWindow ?? positiveInt(ctx?.model?.contextWindow),
    };
    const isOverflow = lengthIndicatesContextOverflow(message, lengthContext);
    const hasToolCalls =
      Array.isArray(message.content) &&
      message.content.some((block) => block?.type === "toolCall");
    if (isOverflow && !hasToolCalls) {
      return undefined;
    }
    incompleteMessages.add(message);
    return {
      message: {
        ...message,
        stopReason: "error",
        errorMessage: isOverflow
          ? INCOMPLETE_OVERFLOW_RESPONSE_ERROR
          : INCOMPLETE_RESPONSE_ERROR,
      },
    };
  });

  pi.on("turn_end", (event) => {
    if (!incompleteMessages.delete(event?.message) || !event?.messageEntryId) {
      return undefined;
    }
    return {
      entries: [
        ...(Array.isArray(event.entries) ? event.entries : []),
        {
          type: "context_edit",
          targetId: event.messageEntryId,
          replacement: null,
        },
      ],
    };
  });

  return true;
}

export {
  THINKING_GEAR_REACTION_TOKENS,
  buildUiObservationMaskStub,
  extractUiExecObservationMeta,
};

export function buildZeroLlmUiCompaction(event, ctx, opts = {}) {
  return buildZeroLlmUiCompactionImpl(event, ctx, {
    activeUiFeatures,
    ...opts,
  });
}

export function buildZeroLlmLocalCompaction(event, ctx, opts = {}) {
  return buildZeroLlmLocalCompactionImpl(event, ctx, {
    enabled: zeroLlmLocalCompactionEnabled,
    ...opts,
  });
}

export function registerUiObservationMasking(pi, opts = {}) {
  return registerUiObservationMaskingImpl(pi, opts, {
    DEFAULT_COMPACTION_SETTINGS,
    SettingsManager,
    activeUiFeatures,
    buildSessionProjection,
    calculateContextTokens,
    estimateTokens,
  });
}

export function registerThinkingBudgetGears(pi, opts = {}) {
  return registerThinkingBudgetGearsImpl(pi, opts, {
    activeUiFeatures,
    extractRequestMaxTokens,
    extractStructuredFieldsFromText,
  });
}

// Parses LINGER_PI_TOOL_OUTPUT_MAX_CHARS. Anything but a decimal integer in
// 1..1_000_000 returns 0, which disables the budget.
export function parseToolOutputMaxChars(raw) {
  if (typeof raw !== "string" || !/^\d+$/.test(raw)) return 0;
  const n = Number(raw);
  return n >= 1 && n <= 1_000_000 ? n : 0;
}

const TOOL_OUTPUT_DIR_PARTS = ["playground", ".tool-output"];

// Refuses a spill directory that is a symlink or not a directory, so a
// redirected playground cannot pull the write outside the workspace.
function assertRealToolOutputDirs(root) {
  let dir = root;
  for (const part of TOOL_OUTPUT_DIR_PARTS) {
    dir = join(dir, part);
    let info;
    try {
      info = lstatSync(dir);
    } catch (error) {
      if (error?.code === "ENOENT") return;
      throw error;
    }
    if (info.isSymbolicLink() || !info.isDirectory()) {
      throw new Error(`${dir} is not a real directory`);
    }
  }
}

// Writes a tool output under playground/.tool-output named by its content
// hash, so identical output reuses one file. Returns the workspace-relative
// path shown to the model. The temp file plus rename keeps a reader from ever
// seeing a partial file. Throws when the spill directory is not a real
// directory; the caller then omits the path from its note.
export function writeToolOutputFile(text, root = process.cwd()) {
  const name = createHash("sha256").update(text).digest("hex").slice(0, 16);
  assertRealToolOutputDirs(root);
  const dir = join(root, ...TOOL_OUTPUT_DIR_PARTS);
  const file = join(dir, `${name}.txt`);
  if (!existsSync(file)) {
    mkdirSync(dir, { recursive: true });
    const tmp = `${file}.${process.pid}-${randomBytes(4).toString("hex")}.tmp`;
    try {
      writeFileSync(tmp, text, { flag: "wx", mode: 0o600 });
      renameSync(tmp, file);
    } catch (error) {
      rmSync(tmp, { force: true });
      throw error;
    }
  }
  return `playground/.tool-output/${name}.txt`;
}

function isTextPart(part) {
  return (
    isPlainRecord(part) && part.type === "text" && typeof part.text === "string"
  );
}

// The largest per-part cap C with sum(min(length, C)) <= maxChars. Short parts
// stay whole and only the longest parts are cut, so the kept text fits the
// total budget.
function partCharCap(lengths, maxChars) {
  const sorted = [...lengths].sort((a, b) => a - b);
  let remaining = maxChars;
  for (let i = 0; i < sorted.length; i++) {
    const share = Math.floor(remaining / (sorted.length - i));
    if (sorted[i] > share) return share;
    remaining -= sorted[i];
  }
  return maxChars;
}

const INLINE_BASE64_URI_PATTERN = /;base64,[A-Za-z0-9+/=\r\n]{256}/u;
const SKILL_MARKDOWN_PATH_PATTERN =
  /(?:^|\/)\.agents\/skills\/[^/]+\/SKILL\.md$/u;
const TOOL_OUTPUT_READ_MAX_LIMIT = 200;
const DENSE_BLOB_MAX_PREFIX_CHARS = 200;

function isDenseEncodedChar(code) {
  return (
    (code >= 65 && code <= 90) || // A-Z
    (code >= 97 && code <= 122) || // a-z
    (code >= 48 && code <= 57) || // 0-9
    code === 43 || // +
    code === 47 || // /
    code === 61 || // =
    code === 95 || // _
    code === 45 // -
  );
}

function isStrictBase64Char(code) {
  return (
    (code >= 65 && code <= 90) ||
    (code >= 97 && code <= 122) ||
    (code >= 48 && code <= 57) ||
    code === 43 ||
    code === 47 ||
    code === 61
  );
}

/**
 * Detects unwrapped or wrapped encoded ASCII floods (base64, data-URI base64,
 * PEM, or dense encoded blobs) without false-positiving on non-ASCII prose or
 * normal source code.
 */
export function isDenseEncodedBlob(text) {
  if (typeof text !== "string" || text.length < 256) {
    return false;
  }
  if (INLINE_BASE64_URI_PATTERN.test(text)) {
    return true;
  }
  const lines = text.split(/\r?\n/u);
  let nonEmptyCount = 0;
  let allNonEmptyAtMost100 = true;
  let totalNonNewlineChars = 0;
  let strictBase64Chars = 0;
  const nonEmptyLines = [];

  for (const line of lines) {
    const len = line.length;
    if (len >= 512) {
      let denseCount = 0;
      for (let i = 0; i < len; i += 1) {
        if (isDenseEncodedChar(line.charCodeAt(i))) {
          denseCount += 1;
        }
      }
      if (denseCount * 100 >= len * 95) {
        return true;
      }
    }
    if (len > 0) {
      nonEmptyCount += 1;
      nonEmptyLines.push(line);
      if (len > 100) {
        allNonEmptyAtMost100 = false;
      }
      totalNonNewlineChars += len;
      if (text.length >= 1024 && allNonEmptyAtMost100) {
        for (let i = 0; i < len; i += 1) {
          if (isStrictBase64Char(line.charCodeAt(i))) {
            strictBase64Chars += 1;
          }
        }
      }
    }
  }

  if (
    text.length >= 1024 &&
    nonEmptyCount >= 8 &&
    allNonEmptyAtMost100 &&
    totalNonNewlineChars > 0 &&
    strictBase64Chars * 100 >= totalNonNewlineChars * 95
  ) {
    const nonFinalCount = nonEmptyLines.length - 1;
    const lengthCounts = new Map();
    let maxSameLen = 0;
    for (let i = 0; i < nonFinalCount; i += 1) {
      const len = nonEmptyLines[i].length;
      if (len >= 60) {
        const next = (lengthCounts.get(len) ?? 0) + 1;
        lengthCounts.set(len, next);
        if (next > maxSameLen) {
          maxSameLen = next;
        }
      }
    }
    if (maxSameLen * 10 >= nonFinalCount * 9) {
      return true;
    }
  }
  return false;
}

function formatDenseBlobNote(omitted, location) {
  return location
    ? `[${omitted} characters of encoded data omitted; full output saved to ${location}. Never base64-encode files to send them; use teamhub message send --attach <path> or --file <path> instead]`
    : `[${omitted} characters of encoded data omitted. Never base64-encode files to send them; use teamhub message send --attach <path> or --file <path> instead]`;
}

// Limits the total text across all text parts to maxChars. Dense encoded blobs
// are spilled immediately and capped to at most 200 chars even when total text
// is under maxChars. Remaining long text parts keep head and tail (75/25) and
// drop the middle. writeFullText returns the path to cite, or a falsy value or
// throw when the full text could not be saved. Returns undefined when nothing
// needed budgeting.
export function budgetToolResultContent(
  content,
  maxChars,
  writeFullText,
  options = {},
) {
  if (!Array.isArray(content)) return undefined;
  const blobPrefixCap = Math.min(DENSE_BLOB_MAX_PREFIX_CHARS, maxChars);
  const blobReplacements = new Map();
  let keptBlobChars = 0;

  for (let i = 0; i < content.length; i += 1) {
    const part = content[i];
    if (!isTextPart(part) || !isDenseEncodedBlob(part.text)) {
      continue;
    }
    const text = part.text;
    const prefix = safeSlicePrefix(text, blobPrefixCap);
    const omitted = text.length - prefix.length;
    let location;
    try {
      location = writeFullText(text);
    } catch {
      location = null;
    }
    const note = formatDenseBlobNote(omitted, location);
    blobReplacements.set(i, {
      ...part,
      text: `${prefix}\n…${note}…`,
    });
    keptBlobChars += prefix.length;
  }

  const nonBlobLengths = [];
  for (let i = 0; i < content.length; i += 1) {
    if (!blobReplacements.has(i) && isTextPart(content[i])) {
      nonBlobLengths.push(content[i].text.length);
    }
  }
  const nonBlobTotal = nonBlobLengths.reduce((sum, length) => sum + length, 0);
  const needsNonBlobBudget = nonBlobTotal + keptBlobChars > maxChars;
  if (blobReplacements.size === 0 && !needsNonBlobBudget) {
    return undefined;
  }

  const nonBlobBudget = Math.max(0, maxChars - keptBlobChars);
  const cap = needsNonBlobBudget
    ? partCharCap(nonBlobLengths, nonBlobBudget)
    : Number.POSITIVE_INFINITY;
  const headChars = Number.isFinite(cap) ? Math.floor(cap * 0.75) : 0;
  const tailChars = Number.isFinite(cap) ? cap - headChars : 0;
  const formatOmissionNote =
    typeof options?.formatOmissionNote === "function"
      ? options.formatOmissionNote
      : undefined;

  return content.map((part, index) => {
    if (blobReplacements.has(index)) {
      return blobReplacements.get(index);
    }
    if (!isTextPart(part) || part.text.length <= cap) {
      return part;
    }
    const text = part.text;
    // safe slices keep a surrogate pair whole at both cuts.
    const head = safeSlicePrefix(text, headChars);
    const tail = safeSliceSuffix(text, tailChars);
    const omitted = text.length - head.length - tail.length;
    let location;
    try {
      location = writeFullText(text);
    } catch {
      location = null;
    }
    const note = formatOmissionNote
      ? formatOmissionNote(omitted, location)
      : location
        ? `[${omitted} characters omitted; full output saved to ${location}, read it in pieces with the read tool's offset and limit]`
        : `[${omitted} characters omitted]`;
    return {
      ...part,
      text: `${head}\n…${note}…\n${tail}`,
    };
  });
}

// A read of a spilled output under playground/.tool-output.
function isToolOutputRead(event, root) {
  if (event?.toolName !== "read") return false;
  const target = event.input?.path;
  if (typeof target !== "string" || target === "") return false;
  const spillDir = resolve(root, ...TOOL_OUTPUT_DIR_PARTS);
  return resolve(root, target).startsWith(spillDir + sep);
}

/**
 * Reports whether an unpaged `read` targets a skill's `SKILL.md`, where an
 * outline-preserving excerpt keeps every section navigable without losing
 * middle sections.
 */
export function isSkillMarkdownRead(event, root) {
  if (event?.toolName !== "read") return false;
  const target = event.input?.path;
  if (typeof target !== "string" || target === "") return false;
  if (event.input?.offset != null || event.input?.limit != null) {
    return false;
  }
  const candidate =
    typeof root === "string" && root ? resolve(root, target) : target;
  const normalized = candidate.replace(/\\/gu, "/");
  return SKILL_MARKDOWN_PATH_PATTERN.test(normalized);
}

/**
 * Condenses an oversized `SKILL.md` into an outline-preserving excerpt with
 * exact 1-based section line ranges and key `teamhub` commands, strictly
 * bounded within `maxChars` plus a trailing read-instruction note.
 */
export function budgetSkillMarkdown(text, maxChars, skillPath) {
  if (typeof text !== "string" || maxChars <= 0 || text.length <= maxChars) {
    return text;
  }
  const lines = text.split(/\r?\n/u);
  let bodyStartIdx = 0;
  const frontmatterLines = [];
  if (lines[0]?.trim() === "---") {
    let fmEnd = -1;
    for (let i = 1; i < lines.length; i += 1) {
      const trimmed = lines[i].trim();
      if (trimmed === "---" || trimmed === "...") {
        fmEnd = i;
        break;
      }
    }
    if (fmEnd > 0) {
      bodyStartIdx = fmEnd + 1;
      for (let i = 1; i < fmEnd; i += 1) {
        const line = lines[i];
        const fieldMatch = /^(name|description):[ \t]*(.*)$/u.exec(line);
        if (!fieldMatch) continue;
        const key = fieldMatch[1];
        let val = fieldMatch[2].trim();
        if ((val === ">" || val === "|" || val === "") && i + 1 < fmEnd) {
          const nextLine = lines[i + 1];
          if (/^[ \t]+\S/u.test(nextLine)) {
            val = nextLine.trim();
          }
        }
        if (val) {
          frontmatterLines.push(`${key}: ${safeSlicePrefix(val, 240)}`);
        }
      }
    }
  }

  const headings = [];
  const teamhubCommands = [];
  const seenCommands = new Set();
  let firstH2Idx = -1;
  let inFence = false;
  let fenceChar = "";
  let fenceLen = 0;

  for (let i = bodyStartIdx; i < lines.length; i += 1) {
    const line = lines[i];
    const trimmed = line.trim();
    if (!inFence) {
      const openFence = /^\s{0,3}(`{3,}|~{3,})/u.exec(line);
      if (openFence) {
        inFence = true;
        fenceChar = openFence[1][0];
        fenceLen = openFence[1].length;
      } else {
        const headingMatch = /^(#{1,3})[ \t]+(.+?)\s*$/u.exec(line);
        if (headingMatch) {
          const level = headingMatch[1].length;
          const title = headingMatch[2].replace(/[ \t]+#+$/u, "").trim();
          if (title) {
            if (level === 2 && firstH2Idx < 0) {
              firstH2Idx = i;
            }
            headings.push({
              level,
              text: `${headingMatch[1]} ${safeSlicePrefix(title, 120)}`,
              line: i + 1,
              endLine: lines.length,
            });
          }
        }
      }
    } else {
      const closeFence = /^\s{0,3}(`{3,}|~{3,})\s*$/u.exec(line);
      if (
        closeFence &&
        closeFence[1][0] === fenceChar &&
        closeFence[1].length >= fenceLen
      ) {
        inFence = false;
      }
    }

    if (teamhubCommands.length < 6 && trimmed.includes("teamhub ")) {
      const capped = safeSlicePrefix(trimmed, 160);
      if (!seenCommands.has(capped)) {
        seenCommands.add(capped);
        teamhubCommands.push(capped);
      }
    }
  }

  for (let k = 0; k < headings.length; k += 1) {
    const current = headings[k];
    let endLine = lines.length;
    for (let nextIdx = k + 1; nextIdx < headings.length; nextIdx += 1) {
      if (headings[nextIdx].level <= current.level) {
        endLine = Math.max(current.line, headings[nextIdx].line - 1);
        break;
      }
    }
    current.endLine = endLine;
  }

  const introEndIdx = firstH2Idx >= 0 ? firstH2Idx : lines.length;
  const rawIntroParts = [];
  if (frontmatterLines.length > 0) {
    rawIntroParts.push(frontmatterLines.join("\n"));
  }
  const bodyIntro = lines.slice(bodyStartIdx, introEndIdx).join("\n").trim();
  if (bodyIntro) {
    rawIntroParts.push(bodyIntro);
  }
  const introCap = headings.length > 0 ? Math.floor(maxChars * 0.4) : maxChars;
  let intro = safeSlicePrefix(
    rawIntroParts.join("\n\n").trim(),
    introCap,
  ).trim();

  const displayPath =
    typeof skillPath === "string" && skillPath ? skillPath : "SKILL.md";
  const sectionsHeader = `Sections (read a section with read(path="${displayPath}", offset=<start>, limit=80)):`;
  const tocLines = headings.map(
    (heading) => `- L${heading.line}-L${heading.endLine}: ${heading.text}`,
  );
  const commandLines = teamhubCommands.map((cmd) => `- ${cmd}`);

  const buildNote = (bodyLen) => {
    const omitted = Math.max(1, text.length - bodyLen);
    return `\n…[${omitted} characters omitted from ${displayPath}; read specific sections with read(path="${displayPath}", offset=<start>, limit=80)]…`;
  };
  const approxNoteLen = buildNote(0).length;
  const maxBodyChars = Math.min(
    maxChars,
    text.length > approxNoteLen + 64
      ? text.length - approxNoteLen - 1
      : maxChars,
  );
  const targetBodyChars =
    maxBodyChars > approxNoteLen + 120
      ? maxBodyChars - approxNoteLen
      : maxBodyChars;

  const assemble = () => {
    const parts = [];
    if (intro) {
      parts.push(intro);
    }
    if (tocLines.length > 0) {
      parts.push(`${sectionsHeader}\n${tocLines.join("\n")}`);
    }
    if (commandLines.length > 0) {
      parts.push(`Key commands:\n${commandLines.join("\n")}`);
    }
    return parts.join("\n\n");
  };

  let body = assemble();
  while (body.length > targetBodyChars) {
    const overflow = body.length - targetBodyChars;
    if (intro.length > 0) {
      const nextIntroLen = intro.length - overflow;
      intro =
        nextIntroLen >= 40 ? safeSlicePrefix(intro, nextIntroLen).trim() : "";
    } else if (commandLines.length > 0) {
      commandLines.pop();
    } else if (tocLines.length > 1) {
      tocLines.pop();
    } else {
      body = safeSlicePrefix(body, targetBodyChars).trim();
      break;
    }
    body = assemble();
  }

  return `${body}${buildNote(body.length)}`;
}

// Applies the budget after the failure-loop patch, so the note it adds is
// budgeted too. Never throws: an unexpected error returns the patch unchanged.
export function budgetToolResultPatch(event, patch, root = process.cwd()) {
  if (toolOutputMaxChars === 0) return patch;
  try {
    const content = patch?.content ?? event.content;
    if (!Array.isArray(content)) return patch;
    if (isToolOutputRead(event, root)) {
      const textParts = content.filter(isTextPart);
      const totalChars = textParts.reduce(
        (sum, part) => sum + part.text.length,
        0,
      );
      const limit = event.input?.limit;
      const hasBoundedLimit =
        positiveInt(limit) !== undefined && limit <= TOOL_OUTPUT_READ_MAX_LIMIT;
      const passthroughCap = Math.max(2 * toolOutputMaxChars, 8000);
      const hasDenseBlob = textParts.some((part) =>
        isDenseEncodedBlob(part.text),
      );
      if (hasBoundedLimit && totalChars <= passthroughCap && !hasDenseBlob) {
        return patch;
      }
      const existingPath = event.input.path;
      const budgeted = budgetToolResultContent(
        content,
        toolOutputMaxChars,
        () => null,
        {
          formatOmissionNote: (omitted) =>
            `[${omitted} characters omitted; read ${existingPath} in smaller slices with offset and limit, e.g. offset=1, limit=80]`,
        },
      );
      if (!budgeted) return patch;
      return { ...patch, content: budgeted };
    }
    if (isSkillMarkdownRead(event, root)) {
      let modified = false;
      const skillPath = event.input.path;
      const budgeted = content.map((part) => {
        if (!isTextPart(part)) return part;
        if (isDenseEncodedBlob(part.text)) {
          const single = budgetToolResultContent(
            [part],
            toolOutputMaxChars,
            (text) => writeToolOutputFile(text, root),
          );
          if (single?.[0]) {
            modified = true;
            return single[0];
          }
          return part;
        }
        if (part.text.length > toolOutputMaxChars) {
          modified = true;
          return {
            ...part,
            text: budgetSkillMarkdown(part.text, toolOutputMaxChars, skillPath),
          };
        }
        return part;
      });
      if (modified) {
        return { ...patch, content: budgeted };
      }
    }
    const budgeted = budgetToolResultContent(
      content,
      toolOutputMaxChars,
      (text) => writeToolOutputFile(text, root),
    );
    if (!budgeted) return patch;
    return { ...patch, content: budgeted };
  } catch {
    return patch;
  }
}

// The Daemon loads this extension for every Pi Run to enforce bash pipefail,
// the shell-text-hook check (POSIX bash and Windows PowerShell), the
// consecutive shell failure loop guard, permission review, managed MCP
// servers, and the Windows PowerShell UTF-8 override. The review hook stays on
// because a resident Pi process may serve a reviewed Run after an unreviewed
// one. A call a shell guard refuses never reaches review, and a refused call is
// neither run nor rewritten.
export default async function managedExtension(pi) {
  const strataPinConfig = parseStrataPinConfig(strataPinEnvRaw);
  const fastStopToolCallIds = new Set();
  const fastStopOptions =
    fastStopEnabled && !strataPinConfig
      ? {
          enabled: true,
          onFastStop: (toolCallId) => {
            if (typeof toolCallId === "string" && toolCallId) {
              fastStopToolCallIds.add(toolCallId);
            }
          },
        }
      : undefined;
  if (process.platform === "win32") {
    registerWindowsPowerShellTool(pi, { fastStop: fastStopOptions });
    registerWindowsBashTool(pi, { fastStop: fastStopOptions });
  } else if (
    fastStopOptions?.enabled &&
    typeof pi?.registerTool === "function" &&
    typeof createBashToolDefinition === "function"
  ) {
    pi.registerTool(
      wrapShellToolForFastStop(
        createBashToolDefinition(process.cwd()),
        "bash",
        fastStopOptions,
      ),
    );
  }
  if (typeof pi?.on === "function") {
    pi.on("session_start", () => {
      fastStopToolCallIds.clear();
      return undefined;
    });
    pi.on("agent_start", () => {
      fastStopToolCallIds.clear();
      return undefined;
    });
    pi.on("agent_settled", () => {
      fastStopToolCallIds.clear();
      return undefined;
    });
  }
  registerProviderRequestTelemetry(pi);
  registerKvCacheTelemetry(pi, { strataPinActive: Boolean(strataPinConfig) });
  registerCompactionGuard(pi, { fastStopToolCallIds });
  if (strataPinConfig) {
    registerStrataPinHooks(pi, strataPinConfig);
  } else {
    registerIncompleteResponseGuard(pi);
    registerUiObservationMasking(pi);
    registerThinkingBudgetGears(pi);
  }
  const failureLoop = createFailureLoopTracker();
  let cachedPowerShell51;
  const isPowerShell51 = () => {
    if (cachedPowerShell51 === undefined) {
      cachedPowerShell51 = isWindowsPowerShell51();
    }
    return cachedPowerShell51;
  };
  pi.on("tool_call", async (event, ctx) => {
    if (strataPinConfig) {
      return { block: true, reason: "prefix warmup does not execute tools" };
    }
    const blocked =
      (await refuseRewrittenShellText(event, shellTextHook, {
        isPowerShell51,
      })) ??
      failureLoop.beforeToolCall(event) ??
      (await reviewToolCall(event, ctx.ui, ctx.signal));
    if (blocked) return blocked;
    enablePipefail(event);
    return undefined;
  });
  pi.on("tool_result", (event) =>
    budgetToolResultPatch(event, failureLoop.onToolResult(event)),
  );
  if (process.env.LINGER_PI_MANAGED_MCP_CONFIG) {
    if (
      typeof createToolSearchExtension === "function" &&
      typeof pi.registerTool === "function"
    ) {
      createToolSearchExtension()(pi);
    }
    await mountManagedMcp(pi, process.env.LINGER_PI_MANAGED_MCP_CONFIG);
  }
  // Register after mountManagedMcp so createMcpExtension's before_agent_start
  // (waitForDirectServers) finishes initialize + tools/list + registerTool
  // before we sort active tool names or validate warm-up readiness.
  pi.on("before_agent_start", (_event, ctx) => {
    failureLoop.reset();
    if (
      typeof pi.getActiveTools !== "function" ||
      typeof pi.setActiveTools !== "function"
    ) {
      return undefined;
    }
    let current = pi.getActiveTools();
    if (
      process.env.LINGER_PI_MANAGED_MCP_CONFIG &&
      typeof pi.getMcpServers === "function"
    ) {
      const servers = pi.getMcpServers();
      // Always start each new Run (prompt) with deferred MCP tools unloaded,
      // covering resident Pi reuse (when sync() is skipped) and session resumes
      // (where Pi restores previously loaded tools from the transcript).
      const { next, hasDirect, hasDeferred } = computeDeferredActiveTools(
        pi,
        servers,
        current,
      );
      current = next;
      if (strataPinConfig) {
        const missingDirect =
          hasDirect && !current.some((name) => name.startsWith("mcp__"));
        const missingDeferred = hasDeferred && !current.includes("tool_search");
        if (missingDirect || missingDeferred) {
          ctx?.ui?.notify?.(
            "Managed MCP tools did not register before prefix warm-up",
            "error",
          );
          ctx?.abort?.();
          return undefined;
        }
      }
    }
    applyOrderedActiveTools(pi, sortActiveToolNames(current));
    return undefined;
  });
}
