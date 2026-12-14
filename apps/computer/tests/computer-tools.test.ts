import { execFile } from "node:child_process";
import {
  access,
  constants as fsConstants,
  mkdir,
  mkdtemp,
  readdir,
  readFile,
  realpath,
  rename,
  rm,
  stat,
  symlink,
  writeFile,
} from "node:fs/promises";
import { createServer, type Server } from "node:http";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { ModelRegistry, ModelRuntime } from "@earendil-works/pi-coding-agent";
import { describe, expect, it } from "vitest";

const run = promisify(execFile);

it("keeps Pi's public MCP extension bound to private Operation proxies", async () => {
  const root = await mkdtemp(path.join(tmpdir(), "linger-pi-extension-"));
  try {
    const result = await run(
      process.execPath,
      [
        "--input-type=module",
        "--eval",
        `
      import assert from "node:assert/strict";
      import { chmodSync, writeFileSync } from "node:fs";
      import { loadManagedMcpConfig } from ${JSON.stringify(new URL("../tools/pi-mcp.mjs", import.meta.url).href)};
      const file = ${JSON.stringify(path.join(root, "mcp.json"))};
      const write = (server, extra = {}) => writeFileSync(file, JSON.stringify({mcpServers:{computer:server,...extra}}),{mode:0o600});
      write(
        {type:"http",url:"http://127.0.0.1:1234/mcp/fixture"},
        {
          docs:{type:"http",url:"http://127.0.0.1:1234/mcp/docs"},
          vault:{type:"http",url:"http://127.0.0.1:1234/mcp/vault",exposure:"deferred",description:"Deferred vault"},
        },
      );
      const config=loadManagedMcpConfig(file);
      assert.equal(config.autoEnableCodemode,false);
      const byName=Object.fromEntries(config.servers.map((s)=>[s.name,s.config]));
      assert.equal(byName.computer.exposure,"direct");
      assert.equal(byName.computer.description,undefined);
      assert.equal(byName.docs.exposure,"direct");
      assert.equal(byName.vault.exposure,"deferred");
      assert.equal(byName.vault.description,"Deferred vault");
      for(const server of [
        {type:"http",url:"https://example.com"},
        {type:"http",url:"http://localhost:1234"},
        {type:"http",url:"http://secret@127.0.0.1:1234"},
        {type:"http",url:"http://127.0.0.1:1234",headers:{Authorization:"credential"}},
        {type:"stdio",url:"http://127.0.0.1:1234",command:"untrusted"}
      ]){write(server);assert.throws(()=>loadManagedMcpConfig(file));}
      write({type:"http",url:"http://127.0.0.1:1234"});
      if(process.platform!=="win32"){chmodSync(file,0o644);assert.throws(()=>loadManagedMcpConfig(file),/private/);}
      assert.equal(process.env.NODE_PATH,"inherited");
      assert.equal(process.env.LINGER_PI_INHERITED_NODE_PATH,undefined);
      console.log("private immutable MCP configuration passed");
    `,
      ],
      {
        timeout: 20_000,
        env: {
          ...process.env,
          NODE_PATH: path.join(root, "tools", "node_modules"),
          LINGER_PI_INHERITED_NODE_PATH: "inherited",
        },
      },
    );
    expect(result.stdout).toContain(
      "private immutable MCP configuration passed",
    );
  } finally {
    await rm(root, { recursive: true, force: true });
  }
}, 30_000);

it.skipIf(process.platform === "win32")(
  "refuses a bash call the Daemon's shell-text-hook refuses",
  async () => {
    const root = await mkdtemp(path.join(tmpdir(), "linger-pi-shell-text-"));
    try {
      const hook = path.join(root, "daemon");
      await writeFile(
        hook,
        `#!${process.execPath}
let input = "";
process.stdin.on("data", (chunk) => (input += chunk));
process.stdin.on("end", () => {
  const { tool_input } = JSON.parse(input);
  if (process.argv[2] !== "shell-text-hook" || !tool_input.command.includes("$1")) process.exit(0);
  process.stderr.write("Not run: use a quoted heredoc\\n");
  process.exit(2);
});
`,
        { mode: 0o700 },
      );
      const result = await run(
        process.execPath,
        [
          "--input-type=module",
          "--eval",
          `
      import assert from "node:assert/strict";
      import { refuseRewrittenShellText } from ${JSON.stringify(new URL("../tools/pi-mcp.mjs", import.meta.url).href)};
      const hook = ${JSON.stringify(hook)};
      const bash = (command) => ({ toolName: "bash", input: { command } });
      assert.deepEqual(
        await refuseRewrittenShellText(bash('teamhub message send --content "Quote: $180"'), hook),
        { block: true, reason: "Not run: use a quoted heredoc" },
      );
      assert.equal(await refuseRewrittenShellText(bash('teamhub message send --content "Total $TOTAL"'), hook), undefined);
      assert.equal(await refuseRewrittenShellText(bash('teamhub message send --content "Done."'), hook), undefined);
      assert.equal(await refuseRewrittenShellText({ toolName: "read", input: { path: "$1" } }, hook), undefined);
      assert.deepEqual(
        await refuseRewrittenShellText({ toolName: "powershell", input: { command: 'teamhub message send --content "Quote: $180"' } }, hook),
        { block: true, reason: "Not run: use a quoted heredoc" },
      );
      assert.equal(await refuseRewrittenShellText(bash('teamhub message send --content "$180"'), ${JSON.stringify(path.join(root, "missing"))}), undefined);
      assert.equal(await refuseRewrittenShellText(bash('teamhub message send --content "$180"'), undefined), undefined);
      console.log("shell text check passed");
    `,
        ],
        { timeout: 20_000 },
      );
      expect(result.stdout).toContain("shell text check passed");
    } finally {
      await rm(root, { recursive: true, force: true });
    }
  },
  30_000,
);

it("asks the Daemon about Pi commands and MCP calls and blocks unless allowed", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const { PERMISSION_REVIEW, reviewToolCall, reviewedTool } = (await import(
    entry
  )) as {
    PERMISSION_REVIEW: string;
    reviewedTool: (toolName: string) => boolean;
    reviewToolCall: (
      event: { toolName: string; input: Record<string, unknown> },
      ui: { input: (title: string, placeholder: string) => Promise<unknown> },
    ) => Promise<unknown>;
  };
  const asked: Array<{ title: string; call: unknown }> = [];
  const ui = (answer: string | undefined) => ({
    input: async (title: string, placeholder: string) => {
      asked.push({ title, call: JSON.parse(placeholder) });
      return answer;
    },
  });
  const bash = { toolName: "bash", input: { command: "git push" } };
  const powershell = {
    toolName: "powershell",
    input: { command: "Invoke-WebRequest https://example.com" },
  };

  expect(reviewedTool("bash")).toBe(true);
  expect(reviewedTool("powershell")).toBe(true);
  expect(reviewedTool("mcp__computer__click")).toBe(true);
  expect(reviewedTool("read")).toBe(false);

  expect(
    await reviewToolCall({ toolName: "read", input: {} }, ui("")),
  ).toBeUndefined();
  expect(asked).toEqual([]);
  expect(
    await reviewToolCall(bash, ui(JSON.stringify({ allow: true }))),
  ).toBeUndefined();
  expect(
    await reviewToolCall(powershell, ui(JSON.stringify({ allow: true }))),
  ).toBeUndefined();
  expect(asked).toEqual([
    { title: PERMISSION_REVIEW, call: bash },
    { title: PERMISSION_REVIEW, call: powershell },
  ]);
  expect(
    await reviewToolCall(
      powershell,
      ui(JSON.stringify({ allow: false, message: "denied" })),
    ),
  ).toEqual({ block: true, reason: "denied" });
  expect(
    await reviewToolCall(
      { toolName: "mcp__computer__click", input: {} },
      ui(JSON.stringify({ allow: false, message: "not now" })),
    ),
  ).toEqual({ block: true, reason: "not now" });
  expect(await reviewToolCall(bash, ui(undefined))).toEqual({
    block: true,
    reason: "bash was not approved",
  });
  expect(await reviewToolCall(powershell, ui(undefined))).toEqual({
    block: true,
    reason: "powershell was not approved",
  });
});

it("registers the UTF-8 PowerShell override only on Windows", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const { POWERSHELL_UTF8_PREFIX, registerWindowsPowerShellTool } =
    (await import(entry)) as {
      POWERSHELL_UTF8_PREFIX: string;
      registerWindowsPowerShellTool: (
        pi: { registerTool?: (tool: Record<string, unknown>) => void },
        options?: {
          platform?: string;
          cwd?: string;
          operations?: {
            exec: (
              command: string,
              cwd: string,
              options: { onData: (data: Buffer) => void },
            ) => Promise<{ exitCode: number }>;
          };
        },
      ) => boolean;
    };

  const registered: Array<Record<string, unknown>> = [];
  const fakePi = {
    registerTool: (tool: Record<string, unknown>) => {
      registered.push(tool);
    },
  };

  expect(registerWindowsPowerShellTool(fakePi, { platform: "darwin" })).toBe(
    false,
  );
  expect(registerWindowsPowerShellTool(fakePi, { platform: "linux" })).toBe(
    false,
  );
  expect(registerWindowsPowerShellTool({}, { platform: "win32" })).toBe(false);
  expect(registered).toEqual([]);

  const executed: Array<{ command: string; cwd: string }> = [];
  const ok = registerWindowsPowerShellTool(fakePi, {
    platform: "win32",
    cwd: "C:\\workspace",
    operations: {
      exec: async (command, cwd, { onData }) => {
        executed.push({ command, cwd });
        onData(Buffer.from("ok\n", "utf8"));
        return { exitCode: 0 };
      },
    },
  });
  expect(ok).toBe(true);
  expect(registered).toHaveLength(1);
  const tool = registered[0];
  expect(tool).toBeDefined();
  if (!tool) throw new Error("expected powershell tool");
  expect(tool.name).toBe("powershell");

  const execute = tool.execute as (
    toolCallId: string,
    params: { command: string },
  ) => Promise<unknown>;
  const sample = "@'\nHello \u4f60\u597d\n'@ | teamhub message send --file -";
  await execute("call_1", { command: sample });
  expect(executed).toEqual([
    {
      command: `${POWERSHELL_UTF8_PREFIX}\n${sample}`,
      cwd: "C:\\workspace",
    },
  ]);
});

it("registers the Windows Git Bash override only on Windows with MSYS_NO_PATHCONV", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const {
    WINDOWS_BASH_ENV,
    WINDOWS_BASH_PREFIX,
    applyWindowsBashEnv,
    registerWindowsBashTool,
  } = (await import(entry)) as {
    WINDOWS_BASH_ENV: Record<string, string>;
    WINDOWS_BASH_PREFIX: string;
    applyWindowsBashEnv: (
      env?: Record<string, string>,
    ) => Record<string, string>;
    registerWindowsBashTool: (
      pi: { registerTool?: (tool: Record<string, unknown>) => void },
      options?: {
        platform?: string;
        cwd?: string;
        shellPath?: string;
        createToolDefinition?: (
          cwd: string,
          opts?: Record<string, unknown>,
        ) => Record<string, unknown>;
        operations?: {
          exec: (
            command: string,
            cwd: string,
            options: {
              onData: (data: Buffer) => void;
              env?: Record<string, string>;
            },
          ) => Promise<{ exitCode: number }>;
        };
      },
    ) => boolean;
  };

  const registered: Array<Record<string, unknown>> = [];
  const fakePi = {
    registerTool: (tool: Record<string, unknown>) => {
      registered.push(tool);
    },
  };

  expect(registerWindowsBashTool(fakePi, { platform: "darwin" })).toBe(false);
  expect(registerWindowsBashTool(fakePi, { platform: "linux" })).toBe(false);
  expect(registerWindowsBashTool({}, { platform: "win32" })).toBe(false);
  expect(registered).toEqual([]);

  // Inherited MSYS/locale overrides lose to WINDOWS_BASH_ENV case-insensitively.
  const mergedEnv = applyWindowsBashEnv({
    msys_no_pathconv: "0",
    MSYS2_ARG_CONV_EXCL: "",
    lc_all: "C",
    LANG: "C",
    KEEP_ME: "yes",
  });
  expect(mergedEnv).toEqual({
    KEEP_ME: "yes",
    ...WINDOWS_BASH_ENV,
  });

  // Verify shellPath forwarding without passing custom operations (which would
  // bypass createLocalBashOperations({ shellPath })).
  const capturedCalls: Array<{
    cwd: string;
    opts?: Record<string, unknown>;
  }> = [];
  const stubOk = registerWindowsBashTool(fakePi, {
    platform: "win32",
    cwd: "C:\\workspace",
    shellPath: "  C:\\Linger\\resources\\runtime\\git-bash\\bin\\bash.exe  ",
    createToolDefinition: (cwd, opts) => {
      capturedCalls.push({ cwd, opts });
      return { name: "bash", stub: true };
    },
  });
  expect(stubOk).toBe(true);
  expect(capturedCalls).toHaveLength(1);
  expect(capturedCalls[0]?.cwd).toBe("C:\\workspace");
  expect(capturedCalls[0]?.opts?.shellPath).toBe(
    "C:\\Linger\\resources\\runtime\\git-bash\\bin\\bash.exe",
  );
  expect(capturedCalls[0]?.opts?.commandPrefix).toBe(WINDOWS_BASH_PREFIX);
  expect(capturedCalls[0]?.opts?.operations).toBeUndefined();
  registered.length = 0;

  // Verify module-load consumption and deletion of LINGER_PI_GIT_BASH_PATH in a
  // fresh child process so child commands never inherit the env var.
  const envBashPath = "C:\\Linger\\resources\\runtime\\git-bash\\bin\\bash.exe";
  const child = await run(
    process.execPath,
    [
      "--input-type=module",
      "--eval",
      `
        import assert from "node:assert/strict";
        const mod = await import(${JSON.stringify(entry)});
        assert.equal(process.env.LINGER_PI_GIT_BASH_PATH, undefined);
        let seenOpts;
        const ok = mod.registerWindowsBashTool(
          { registerTool() {} },
          {
            platform: "win32",
            cwd: "C:\\\\workspace",
            createToolDefinition: (_cwd, opts) => {
              seenOpts = opts;
              return { name: "bash" };
            },
          },
        );
        assert.equal(ok, true);
        assert.equal(seenOpts?.shellPath, ${JSON.stringify(envBashPath)});
        process.stdout.write("git-bash-env-consumed");
      `,
    ],
    {
      timeout: 20_000,
      env: {
        ...process.env,
        LINGER_PI_GIT_BASH_PATH: envBashPath,
      },
    },
  );
  expect(child.stdout).toBe("git-bash-env-consumed");

  const executed: Array<{
    command: string;
    cwd: string;
    env?: Record<string, string>;
  }> = [];
  const ok = registerWindowsBashTool(fakePi, {
    platform: "win32",
    cwd: "C:\\workspace",
    shellPath: envBashPath,
    operations: {
      exec: async (command, cwd, { onData, env }) => {
        executed.push({ command, cwd, env });
        onData(Buffer.from("ok\n", "utf8"));
        return { exitCode: 0 };
      },
    },
  });
  expect(ok).toBe(true);
  expect(registered).toHaveLength(1);
  const tool = registered[0];
  expect(tool?.name).toBe("bash");
  const execute = tool?.execute as (
    toolCallId: string,
    params: { command: string },
  ) => Promise<unknown>;
  await execute("call_1", {
    command: 'teamhub message send --content "/plan"',
  });
  expect(executed).toHaveLength(1);
  expect(executed[0]?.command).toBe(
    `${WINDOWS_BASH_PREFIX}\nteamhub message send --content "/plan"`,
  );
  expect(executed[0]?.cwd).toBe("C:\\workspace");
  expect(executed[0]?.env).toMatchObject({
    MSYS_NO_PATHCONV: WINDOWS_BASH_ENV.MSYS_NO_PATHCONV,
    MSYS2_ARG_CONV_EXCL: WINDOWS_BASH_ENV.MSYS2_ARG_CONV_EXCL,
    LC_ALL: WINDOWS_BASH_ENV.LC_ALL,
  });
  expect(executed[0]?.env?.LANG).toContain("UTF-8");
});

it("synchronizes managed MCP servers dynamically and reports structured verdicts", async () => {
  const root = await mkdtemp(path.join(tmpdir(), "linger-pi-sync-mcp-"));
  try {
    const configPath = path.join(root, "linger-mcp.json");
    const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
    const mod = (await import(entry)) as {
      MCP_SYNC_COMMAND: string;
      MCP_SYNC_DIALOG: string;
      mountManagedMcp: (
        pi: Record<string, unknown>,
        configPath: string,
        mountExtension: (pi: Record<string, unknown>) => Promise<void>,
      ) => Promise<void>;
    };
    const writeConfig = (mcpServers: Record<string, unknown>) =>
      writeFile(configPath, JSON.stringify({ mcpServers }), { mode: 0o600 });
    const proxy = (port: number, name: string) => ({
      type: "http",
      url: `http://127.0.0.1:${port}/mcp/tok/${name}`,
    });
    await writeConfig({});

    type EventHandler = (event: unknown, ctx: unknown) => Promise<void> | void;
    type CommandHandler = (args: string, ctx: unknown) => Promise<void>;
    const registered = new Map<string, Record<string, unknown>>();
    const handlers = new Map<string, EventHandler[]>();
    const commands = new Map<string, { handler: CommandHandler }>();
    const notifications: string[] = [];
    let nextNotice: { message: string; type: "warning" | "error" } | undefined;

    const emit = async (event: string, payload: unknown) => {
      // Real Pi exposes ExtensionContext.ui as a getter-only property.
      const ui = {
        get notify() {
          return (_message: string, type: string) => notifications.push(type);
        },
      };
      const ctx = {
        get ui() {
          return ui;
        },
      };
      for (const handler of handlers.get(event) ?? []) {
        await handler(payload, ctx);
      }
    };

    const serverToolMap: Record<string, string[]> = {
      computer: ["mcp__computer__ui_exec"],
      docs: ["mcp__docs__lookup"],
    };
    let activeTools = [
      "read",
      "bash",
      "tool_search",
      "mcp__docs__lookup",
      "mcp__computer__ui_exec",
    ];
    const fakePi = {
      on: (event: string, handler: EventHandler) => {
        handlers.set(event, [...(handlers.get(event) ?? []), handler]);
      },
      getAllTools: () => [
        { name: "read" },
        { name: "bash" },
        { name: "tool_search" },
        ...[...registered.keys()].flatMap((name) =>
          (serverToolMap[name] ?? []).map((toolName) => ({ name: toolName })),
        ),
      ],
      getActiveTools: () => [...activeTools],
      // Emulate Pi AgentSession._applyToolLoadout: already-active tools keep
      // their prior order unless cleared first via setActiveTools([]).
      setActiveTools: (next: string[]) => {
        const requested = new Set(next);
        const kept = activeTools.filter((name) => requested.has(name));
        activeTools = [...new Set([...kept, ...next])];
      },
      getMcpServers: () =>
        [...registered.entries()].map(([name, config]) => ({
          name,
          config: structuredClone(config),
          extensionPath: entry,
        })),
      registerMcpServer: (name: string, config: Record<string, unknown>) => {
        registered.set(name, structuredClone(config));
        void emit("mcp_servers_change", { servers: fakePi.getMcpServers() });
      },
      unregisterMcpServer: (name: string) => {
        if (registered.delete(name)) {
          void emit("mcp_servers_change", { servers: fakePi.getMcpServers() });
        }
      },
      registerCommand: (name: string, def: { handler: CommandHandler }) => {
        commands.set(name, def);
      },
    };

    await mod.mountManagedMcp(fakePi, configPath, async (mcpPi) => {
      (mcpPi.on as typeof fakePi.on)(
        "mcp_servers_change",
        async (_ev, rawCtx) => {
          const { ui } = rawCtx as {
            ui: { notify: (message: string, type: string) => void };
          };
          await new Promise((resolve) => setTimeout(resolve, 10));
          const allowedMcp = new Set(
            [...registered.entries()].flatMap(([name, cfg]) =>
              cfg.exposure === "deferred" ? [] : (serverToolMap[name] ?? []),
            ),
          );
          const retained = activeTools.filter(
            (name) => !name.startsWith("mcp__") || allowedMcp.has(name),
          );
          for (const toolName of allowedMcp) {
            if (!retained.includes(toolName)) retained.push(toolName);
          }
          activeTools = retained;
          if (nextNotice) {
            const notice = nextNotice;
            nextNotice = undefined;
            ui.notify(notice.message, notice.type);
          }
        },
      );
    });
    expect(registered.size).toBe(0);

    const runSync = async () => {
      let verdict: { title: string; payload: unknown } | undefined;
      await commands.get(mod.MCP_SYNC_COMMAND)!.handler("", {
        ui: {
          input: async (title: string, placeholder: string) => {
            verdict = { title, payload: JSON.parse(placeholder) };
            return "ok";
          },
        },
      });
      return verdict;
    };

    const ok = { title: mod.MCP_SYNC_DIALOG, payload: { ok: true } };
    await writeConfig({
      computer: proxy(4101, "computer"),
      docs: proxy(4101, "docs"),
    });
    expect(await runSync()).toEqual(ok);
    expect([...registered.keys()].sort()).toEqual(["computer", "docs"]);
    // Syncing direct managed MCP servers strips tool_search and reorders
    // already-active MCP tools lexicographically via applyOrderedActiveTools.
    expect(activeTools).toEqual([
      "read",
      "bash",
      "mcp__computer__ui_exec",
      "mcp__docs__lookup",
    ]);

    // Replace one server and drop the other.
    await writeConfig({ computer: proxy(4102, "computer") });
    expect(await runSync()).toEqual(ok);
    expect([...registered.keys()]).toEqual(["computer"]);
    expect(registered.get("computer")?.url).toBe(proxy(4102, "computer").url);
    expect(activeTools).toEqual(["read", "bash", "mcp__computer__ui_exec"]);

    // Switching to docs removes computer tools and keeps tool_search absent.
    await writeConfig({ docs: proxy(4102, "docs") });
    expect(await runSync()).toEqual(ok);
    expect(activeTools).toEqual(["read", "bash", "mcp__docs__lookup"]);

    // Re-attaching computer alongside already-active docs reorders computer
    // ahead of docs despite AgentSession._applyToolLoadout keeping kept order.
    await writeConfig({
      computer: proxy(4102, "computer"),
      docs: proxy(4102, "docs"),
    });
    expect(await runSync()).toEqual(ok);
    expect(activeTools).toEqual([
      "read",
      "bash",
      "mcp__computer__ui_exec",
      "mcp__docs__lookup",
    ]);

    // Per-server connection warnings pass through without failing warm attach.
    nextNotice = {
      type: "warning",
      message: "MCP servers need attention:\n  flaky: failed",
    };
    await writeConfig({
      computer: proxy(4102, "computer"),
      flaky: proxy(4102, "flaky"),
    });
    expect(await runSync()).toEqual(ok);

    // Hard runtime errors fail the verdict so the Daemon falls back cleanly.
    nextNotice = { type: "error", message: "MCP failed to load: boom" };
    await writeConfig({
      computer: proxy(4102, "computer"),
      flaky: proxy(4102, "flaky"),
      broken: proxy(4102, "broken"),
    });
    expect(await runSync()).toEqual({
      title: mod.MCP_SYNC_DIALOG,
      payload: { ok: false, error: "MCP failed to load: boom" },
    });
    expect(notifications).toEqual(["warning", "error"]);
  } finally {
    await rm(root, { recursive: true, force: true });
  }
}, 30_000);

it("sorts managed MCP servers and active tool names deterministically", async () => {
  const root = await mkdtemp(path.join(tmpdir(), "linger-pi-tool-order-"));
  try {
    const file = path.join(root, "mcp.json");
    const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
    const mod = (await import(entry)) as {
      default: (pi: Record<string, unknown>) => Promise<void>;
      loadManagedMcpConfig: (configPath: string) => {
        servers: Array<{ name: string }>;
      };
      sortActiveToolNames: (names: string[]) => string[];
    };

    await writeFile(
      file,
      JSON.stringify({
        mcpServers: {
          zeta: { type: "http", url: "http://127.0.0.1:1001/zeta" },
          alpha: { type: "http", url: "http://127.0.0.1:1002/alpha" },
          mid: { type: "http", url: "http://127.0.0.1:1003/mid" },
        },
      }),
      { mode: 0o600 },
    );
    expect(mod.loadManagedMcpConfig(file).servers.map((s) => s.name)).toEqual([
      "alpha",
      "mid",
      "zeta",
    ]);

    expect(
      mod.sortActiveToolNames([
        "read",
        "mcp__zeta__b",
        "bash",
        "mcp__alpha__z",
        "edit",
        "read_mcp_resource",
        "mcp__alpha__a",
        "list_mcp_resources",
      ]),
    ).toEqual([
      "read",
      "bash",
      "edit",
      "list_mcp_resources",
      "mcp__alpha__a",
      "mcp__alpha__z",
      "mcp__zeta__b",
      "read_mcp_resource",
    ]);

    const handlers = new Map<string, () => Promise<void> | void>();
    let currentTools = ["read", "bash", "mcp__zeta__b", "mcp__alpha__a"];
    const setCalls: string[][] = [];
    const fakePi = {
      on: (event: string, handler: () => Promise<void> | void) => {
        handlers.set(event, handler);
      },
      getActiveTools: () => currentTools,
      setActiveTools: (next: string[]) => {
        setCalls.push(next);
        const requested = new Set(next);
        const kept = currentTools.filter((name) => requested.has(name));
        currentTools = [...new Set([...kept, ...next])];
      },
      getMcpServers: () => [
        { name: "computer", config: { exposure: "direct" } },
      ],
    };
    const prevConfig = process.env.LINGER_PI_MANAGED_MCP_CONFIG;
    delete process.env.LINGER_PI_MANAGED_MCP_CONFIG;
    try {
      await mod.default(fakePi);
      const beforeStart = handlers.get("before_agent_start");
      expect(beforeStart).toBeTypeOf("function");
      await beforeStart!();
      expect(setCalls).toEqual([
        [],
        ["read", "bash", "mcp__alpha__a", "mcp__zeta__b"],
      ]);
      // Running again when already sorted does not trigger an extra rebuild.
      await beforeStart!();
      expect(setCalls).toHaveLength(2);

      // Late (>10s) direct-server connect calling mcpPi.registerTool triggers
      // Pi's _refreshToolRegistry (re-activating tool_search and appending the
      // new direct tool unsorted); mountManagedMcp reconciles synchronously
      // inside registerTool before prepareNextTurn snapshots agent.state.tools.
      const { mountManagedMcp } = (await import(entry)) as {
        mountManagedMcp: (
          pi: Record<string, unknown>,
          configPath: string,
          mountExtension: (pi: Record<string, unknown>) => Promise<void>,
        ) => Promise<void>;
      };
      let configuredServers: Array<{
        name: string;
        config: Record<string, unknown>;
      }> = [{ name: "computer", config: { exposure: "direct" } }];
      let lateActive = ["read", "bash", "mcp__computer__ui_exec"];
      let capturedMcpPi:
        | { registerTool?: (tool: { name: string }) => void }
        | undefined;
      const latePi = {
        on: () => {},
        registerCommand: () => {},
        registerMcpServer: () => {},
        unregisterMcpServer: () => {},
        getMcpServers: () => configuredServers,
        getActiveTools: () => [...lateActive],
        setActiveTools: (next: string[]) => {
          const requested = new Set(next);
          const kept = lateActive.filter((name) => requested.has(name));
          lateActive = [...new Set([...kept, ...next])];
        },
        registerTool: (tool: { name: string }) => {
          // Simulate AgentSession._refreshToolRegistry re-activating tool_search
          // from --tools and appending the newly registered direct MCP tool.
          if (!lateActive.includes("tool_search")) {
            lateActive.push("tool_search");
          }
          if (!lateActive.includes(tool.name)) {
            lateActive.push(tool.name);
          }
        },
      };
      await mountManagedMcp(latePi, file, async (mcpPi) => {
        capturedMcpPi = mcpPi;
      });
      expect(capturedMcpPi?.registerTool).toBeTypeOf("function");
      capturedMcpPi!.registerTool!({ name: "mcp__alpha__ping" });
      expect(lateActive).toEqual([
        "read",
        "bash",
        "mcp__alpha__ping",
        "mcp__computer__ui_exec",
      ]);

      // When a deferred server IS configured, registerTool keeps tool_search
      // active while still sorting MCP tools lexicographically.
      configuredServers = [
        { name: "computer", config: { exposure: "direct" } },
        { name: "vault", config: { exposure: "deferred" } },
      ];
      lateActive = ["read", "bash", "tool_search", "mcp__zeta__z"];
      capturedMcpPi!.registerTool!({ name: "mcp__beta__b" });
      expect(lateActive).toEqual([
        "read",
        "bash",
        "tool_search",
        "mcp__beta__b",
        "mcp__zeta__z",
      ]);
    } finally {
      if (prevConfig !== undefined) {
        process.env.LINGER_PI_MANAGED_MCP_CONFIG = prevConfig;
      } else {
        delete process.env.LINGER_PI_MANAGED_MCP_CONFIG;
      }
    }
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

it("stages a compact self-contained computer-tools bundle with bundled Pi MCP, jiti, Playwright MCP, and QuickJS", async () => {
  const root = await mkdtemp(path.join(tmpdir(), "linger-staged-tools-"));
  const methods: string[] = [];
  let server: Server | undefined;
  try {
    const bundler = (await import(
      new URL("../scripts/bundle-computer-tools.mjs", import.meta.url).href
    )) as {
      COMPUTER_TOOL_VERSIONS: { pi: string };
      stageComputerTools: (
        bundle: string,
        options: { target: string },
      ) => Promise<{
        assets: Array<{ path: string; size_bytes: number }>;
        packages: Array<{ name: string; version: string; path: string }>;
      }>;
      validatedComputerToolAssets: (
        bundle: string,
        target: string,
      ) => Promise<string[]>;
    };
    const stageTarget =
      process.platform === "win32" ? "win32-x64" : "linux-x64";
    const manifest = await bundler.stageComputerTools(root, {
      target: stageTarget,
    });
    const validated = await bundler.validatedComputerToolAssets(
      root,
      stageTarget,
    );
    expect(validated).toContain("cli/computer-tools/manifest.json");
    expect(manifest.assets.length).toBeLessThan(400);
    expect(manifest.packages).toEqual(
      expect.arrayContaining([
        {
          name: "@earendil-works/pi-coding-agent",
          version: bundler.COMPUTER_TOOL_VERSIONS.pi,
          path: "node_modules/@earendil-works/pi-coding-agent",
        },
        expect.objectContaining({
          name: "jiti",
          path: "node_modules/jiti",
        }),
      ]),
    );

    // Minimal loopback Streamable HTTP MCP server so the staged bundle's lazy
    // MCP runtime (runtime.lazy.js -> runtime.js -> @earendil-works/pi-mcp)
    // executes a real initialize + tools/list + tools/call + shutdown cycle.
    server = createServer((request, response) => {
      void (async () => {
        if (request.method === "GET") {
          response.writeHead(405);
          response.end();
          return;
        }
        if (request.method === "DELETE") {
          methods.push("DELETE");
          response.writeHead(204);
          response.end();
          return;
        }
        if (request.method !== "POST") {
          response.writeHead(405);
          response.end();
          return;
        }
        const chunks: Buffer[] = [];
        for await (const chunk of request) chunks.push(Buffer.from(chunk));
        const message = JSON.parse(Buffer.concat(chunks).toString("utf8")) as {
          id?: number | string;
          method?: string;
          params?: Record<string, unknown>;
        };
        if (message.method) methods.push(message.method);
        if (message.method === "notifications/initialized") {
          response.writeHead(202);
          response.end();
          return;
        }
        const reply = (result: Record<string, unknown>, extraHeaders = {}) => {
          response.writeHead(200, {
            "content-type": "application/json",
            ...extraHeaders,
          });
          response.end(
            JSON.stringify({ jsonrpc: "2.0", id: message.id, result }),
          );
        };
        if (message.method === "initialize") {
          reply(
            {
              protocolVersion:
                typeof message.params?.protocolVersion === "string"
                  ? message.params.protocolVersion
                  : "2025-03-26",
              capabilities: { tools: {} },
              serverInfo: { name: "fixture-mcp", version: "1.0.0" },
            },
            { "mcp-session-id": "fixture-session-1" },
          );
          return;
        }
        if (message.method === "tools/list") {
          reply({
            tools: [
              {
                name: "echo_ping",
                description: "Echo ping fixture",
                inputSchema: {
                  type: "object",
                  properties: { text: { type: "string" } },
                  required: ["text"],
                },
              },
            ],
          });
          return;
        }
        if (message.method === "tools/call") {
          const toolArgs = (message.params?.arguments ?? {}) as Record<
            string,
            unknown
          >;
          const text = typeof toolArgs.text === "string" ? toolArgs.text : "";
          reply({
            content: [
              {
                type: "text",
                text: `pong:${text}`,
              },
            ],
          });
          return;
        }
        response.writeHead(200, { "content-type": "application/json" });
        response.end(
          JSON.stringify({
            jsonrpc: "2.0",
            id: message.id,
            error: { code: -32601, message: "Method not found" },
          }),
        );
      })().catch((error: unknown) => {
        if (!response.headersSent) response.writeHead(500);
        response.end(error instanceof Error ? error.message : String(error));
      });
    });
    await new Promise<void>((resolve) =>
      server!.listen(0, "127.0.0.1", resolve),
    );
    const address = server.address();
    if (!address || typeof address === "string")
      throw new Error("Fixture MCP server did not bind a TCP port");

    const toolsDir = path.join(root, "cli", "computer-tools");
    const expectedJitiDir = await realpath(
      path.join(toolsDir, "node_modules", "jiti"),
    );
    const piMcpPath = path.join(toolsDir, "extensions", "pi-mcp.mjs");
    const mcpConfigPath = path.join(root, "managed-mcp.json");
    await writeFile(
      mcpConfigPath,
      JSON.stringify({
        mcpServers: {
          computer: {
            type: "http",
            url: `http://127.0.0.1:${address.port}/mcp/fixture`,
          },
        },
      }),
      { mode: 0o600 },
    );

    // Run outside the repository with no inherited repo NODE_PATH so any
    // missing bundled dependency fails immediately.
    const cleanEnv: NodeJS.ProcessEnv = { ...process.env };
    delete cleanEnv.NODE_PATH;

    const piResult = await run(
      process.execPath,
      [
        "--input-type=module",
        "--eval",
        `
      import assert from "node:assert/strict";
      import { realpathSync } from "node:fs";
      import { createRequire } from "node:module";
      import path from "node:path";

      const req = createRequire(import.meta.url);
      const jitiEntry = req.resolve("jiti");
      assert.ok(
        realpathSync(jitiEntry).startsWith(${JSON.stringify(expectedJitiDir)} + path.sep),
        "jiti must resolve from staged computer-tools",
      );
      const { createJiti } = req("jiti");
      const jiti = createJiti(import.meta.url, {
        moduleCache: false,
        fsCache: false,
      });
      // Load extensions/pi-mcp.mjs through staged jiti, matching Pi's loader.
      const piMcp = await jiti.import(${JSON.stringify(piMcpPath)});
      assert.equal(process.env.NODE_PATH, undefined, "pi-mcp restores NODE_PATH");
      assert.equal(typeof piMcp.default, "function");

      const loaded = piMcp.loadManagedMcpConfig(${JSON.stringify(mcpConfigPath)});
      assert.equal(loaded.servers.length, 1);
      assert.equal(loaded.servers[0].name, "computer");

      const registered = new Map();
      const handlers = new Map();
      const commands = new Map();
      const tools = new Map();
      let activeTools = [];
      const renderers = [];
      const notices = [];
      const fakePi = {
        on: (event, handler) => {
          handlers.set(event, [...(handlers.get(event) ?? []), handler]);
        },
        getMcpServers: () =>
          [...registered.entries()].map(([name, config]) => ({
            name,
            config: structuredClone(config),
            extensionPath: ${JSON.stringify(piMcpPath)},
          })),
        registerMcpServer: (name, config) => {
          registered.set(name, structuredClone(config));
        },
        unregisterMcpServer: (name) => {
          registered.delete(name);
        },
        registerCommand: (name, def) => {
          commands.set(name, def);
        },
        registerTool: (def) => {
          tools.set(def.name, def);
          if (def.defaultActive !== false && def.exposure !== "deferred" && def.exposure !== "hidden") {
            if (!activeTools.includes(def.name)) activeTools.push(def.name);
          } else {
            activeTools = activeTools.filter((n) => n !== def.name);
          }
        },
        registerToolRenderer: (renderer) => {
          renderers.push(renderer);
        },
        getAllTools: () => [...tools.values()],
        getActiveTools: () => [...activeTools],
        setActiveTools: (next) => {
          activeTools = [...next];
        },
        events: { emit: () => {}, on: () => () => {} },
      };

      await piMcp.default(fakePi);
      assert.ok(commands.has("mcp"), "real createMcpExtension registers /mcp command");
      assert.ok(commands.has(piMcp.MCP_SYNC_COMMAND), "registers managed sync command");
      assert.ok(tools.has("tool_search"), "real createToolSearchExtension registers tool_search");
      assert.ok(renderers.length > 0, "registers MCP tool renderers");
      assert.deepEqual([...registered.keys()], ["computer"]);

      const ctx = {
        cwd: ${JSON.stringify(root)},
        isProjectTrusted: () => true,
        modelRegistry: { getApiKeyForProvider: async () => undefined },
        ui: {
          notify: (message, type) => {
            notices.push({ message: String(message), type });
          },
          input: async () => JSON.stringify({ allow: true }),
        },
      };
      for (const start of handlers.get("session_start") ?? []) {
        await start({}, ctx);
      }
      const promptOpts = { sections: {} };
      for (const before of handlers.get("before_agent_start") ?? []) {
        await before({ systemPromptOptions: promptOpts }, ctx);
      }
      assert.ok(!activeTools.includes("tool_search"), "tool_search is inactive when all managed MCP servers are direct");
      assert.ok(activeTools.includes("mcp__computer__echo_ping"), "direct computer tool is active from turn 0");
      assert.equal(promptOpts.sections.mcp_servers, undefined);

      const tool = tools.get("mcp__computer__echo_ping");
      assert.ok(tool, "registered MCP tool from loopback server");
      const result = await tool.execute("call_1", { text: "hello-bundle" });
      assert.equal(result.content?.[0]?.text, "pong:hello-bundle");

      for (const shutdown of handlers.get("session_shutdown") ?? []) {
        await shutdown({}, ctx);
      }
      assert.deepEqual(
        notices.filter((entry) => entry.type === "error"),
        [],
        "no MCP error notifications",
      );
      console.log("staged bundled pi-mcp end-to-end passed");
    `,
      ],
      {
        cwd: root,
        env: {
          ...cleanEnv,
          NODE_PATH: path.join(toolsDir, "node_modules"),
          LINGER_PI_INHERITED_NODE_PATH: "",
          LINGER_PI_MANAGED_MCP_CONFIG: mcpConfigPath,
        },
        timeout: 20_000,
      },
    );
    expect(piResult.stdout).toContain(
      "staged bundled pi-mcp end-to-end passed",
    );
    expect(methods).toEqual(
      expect.arrayContaining([
        "initialize",
        "notifications/initialized",
        "tools/list",
        "tools/call",
        "DELETE",
      ]),
    );

    const playwrightResult = await run(
      process.execPath,
      [path.join(toolsDir, "node_modules/@playwright/mcp/cli.js"), "--help"],
      { cwd: root, env: cleanEnv, timeout: 20_000 },
    );
    expect(playwrightResult.stdout).toContain("--browser");

    const quickjsResult = await run(
      process.execPath,
      [
        "--input-type=module",
        "--eval",
        `
      import { readFile } from "node:fs/promises";
      import { QuickJS } from "quickjs-wasi";
      const wasm = await readFile("node_modules/quickjs-wasi/quickjs.wasm");
      using vm = await QuickJS.create({ wasm });
      using value = vm.evalCode("6 * 7");
      console.log(value.toNumber());
    `,
      ],
      { cwd: toolsDir, env: cleanEnv, timeout: 20_000 },
    );
    expect(quickjsResult.stdout.trim()).toBe("42");

    if (process.platform !== "win32") {
      // Desktop packaged layout: invoke staged bin/pi through an external
      // symlink matching <home>/runtime/bundled-pi/bin/pi -> .../cli/computer-tools/bin/pi.
      const runtimeBinDir = path.join(root, "runtime", "bin");
      await mkdir(runtimeBinDir, { recursive: true });
      await symlink(process.execPath, path.join(runtimeBinDir, "node"));
      const externalLink = path.join(
        root,
        "external-home",
        "runtime",
        "bundled-pi",
        "bin",
        "pi",
      );
      await mkdir(path.dirname(externalLink), { recursive: true });
      await symlink(path.join(toolsDir, "bin", "pi"), externalLink);
      const desktopVersion = await run(externalLink, ["--version"], {
        cwd: root,
        env: cleanEnv,
        timeout: 20_000,
      });
      expect(desktopVersion.stdout).toContain(
        bundler.COMPUTER_TOOL_VERSIONS.pi,
      );

      // Standalone Local Computer symlink layout:
      // lib-1.0.0/cli/computer-tools -> ../../deps-sha/computer-tools
      // lib-1.0.0/runtime -> ../deps-sha/runtime
      const standaloneRoot = path.join(root, "standalone");
      const depsDir = path.join(standaloneRoot, "deps-abc");
      await mkdir(path.join(depsDir, "runtime", "bin"), { recursive: true });
      await rename(toolsDir, path.join(depsDir, "computer-tools"));
      await symlink(
        process.execPath,
        path.join(depsDir, "runtime", "bin", "node"),
      );
      const standaloneCliDir = path.join(standaloneRoot, "lib-1.0.0", "cli");
      await mkdir(standaloneCliDir, { recursive: true });
      await symlink(
        path.join("..", "..", "deps-abc", "computer-tools"),
        path.join(standaloneCliDir, "computer-tools"),
      );
      await symlink(
        path.join("..", "deps-abc", "runtime"),
        path.join(standaloneRoot, "lib-1.0.0", "runtime"),
      );
      const standaloneDirect = await run(
        path.join(standaloneCliDir, "computer-tools", "bin", "pi"),
        ["--version"],
        { cwd: standaloneRoot, env: cleanEnv, timeout: 20_000 },
      );
      expect(standaloneDirect.stdout).toContain(
        bundler.COMPUTER_TOOL_VERSIONS.pi,
      );

      const standaloneLink = path.join(
        standaloneRoot,
        "home",
        "runtime",
        "bundled-pi",
        "bin",
        "pi",
      );
      await mkdir(path.dirname(standaloneLink), { recursive: true });
      await symlink(
        path.join(standaloneCliDir, "computer-tools", "bin", "pi"),
        standaloneLink,
      );
      const standaloneViaLink = await run(standaloneLink, ["--version"], {
        cwd: standaloneRoot,
        env: cleanEnv,
        timeout: 20_000,
      });
      expect(standaloneViaLink.stdout).toContain(
        bundler.COMPUTER_TOOL_VERSIONS.pi,
      );
    }
  } finally {
    if (server) {
      await new Promise<void>((resolve) => server!.close(() => resolve()));
    }
    await rm(root, { recursive: true, force: true });
  }
}, 60_000);

it("enables pipefail for each managed Pi bash call only after review allows it", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  interface ToolCallEvent {
    toolName: string;
    input?: { command?: unknown };
  }
  interface ToolCallContext {
    ui: { input: (title: string, placeholder: string) => Promise<unknown> };
  }
  type ToolCallHandler = (
    event: ToolCallEvent,
    ctx: ToolCallContext,
  ) => Promise<unknown>;
  const mod = (await import(entry)) as {
    PIPEFAIL_PREFIX: string;
    enablePipefail: (event: ToolCallEvent) => void;
    default: (pi: {
      on: (event: string, handler: ToolCallHandler) => void;
    }) => Promise<void>;
  };

  const bash = { toolName: "bash", input: { command: "false | head -1" } };
  mod.enablePipefail(bash);
  expect(bash.input.command).toBe(`${mod.PIPEFAIL_PREFIX}false | head -1`);
  mod.enablePipefail(bash);
  expect(bash.input.command).toBe(`${mod.PIPEFAIL_PREFIX}false | head -1`);

  const read = { toolName: "read", input: { command: "false | head -1" } };
  mod.enablePipefail(read);
  expect(read.input.command).toBe("false | head -1");

  const powershell = {
    toolName: "powershell",
    input: { command: "Get-Date | Out-String" },
  };
  mod.enablePipefail(powershell);
  expect(powershell.input.command).toBe("Get-Date | Out-String");

  const malformed = { toolName: "bash", input: { command: 42 } };
  mod.enablePipefail(malformed);
  expect(malformed.input.command).toBe(42);

  let toolCall: ToolCallHandler | undefined;
  await mod.default({
    on: (event, handler) => {
      if (event === "tool_call") toolCall = handler;
    },
  });

  const allowedReviewed: Array<unknown> = [];
  const hooked = { toolName: "bash", input: { command: "false | head -1" } };
  const allowedResult = await toolCall!(hooked, {
    ui: {
      input: async (_title, placeholder) => {
        allowedReviewed.push(JSON.parse(placeholder));
        return JSON.stringify({ allow: true });
      },
    },
  });
  expect(allowedReviewed).toEqual([
    { toolName: "bash", input: { command: "false | head -1" } },
  ]);
  expect(allowedResult).toBeUndefined();
  expect(hooked.input.command).toBe(`${mod.PIPEFAIL_PREFIX}false | head -1`);

  const deniedReviewed: Array<unknown> = [];
  const denied = { toolName: "bash", input: { command: "git push" } };
  const deniedResult = await toolCall!(denied, {
    ui: {
      input: async (_title, placeholder) => {
        deniedReviewed.push(JSON.parse(placeholder));
        return JSON.stringify({ allow: false, message: "denied" });
      },
    },
  });
  expect(deniedReviewed).toEqual([
    { toolName: "bash", input: { command: "git push" } },
  ]);
  expect(deniedResult).toEqual({ block: true, reason: "denied" });
  expect(denied.input.command).toBe("git push");
});

it.skipIf(process.platform === "win32")(
  "runs the shell text check before enabling pipefail and leaves refused commands unchanged",
  async () => {
    const root = await mkdtemp(
      path.join(tmpdir(), "linger-pi-pipefail-shell-text-"),
    );
    try {
      const hook = path.join(root, "daemon.mjs");
      const recorded = path.join(root, "command");
      const original = 'teamhub message send --content "Quote: $180"';
      await writeFile(
        hook,
        `#!${process.execPath}
import { writeFileSync } from "node:fs";
let input = "";
process.stdin.on("data", (chunk) => (input += chunk));
process.stdin.on("end", () => {
  const { tool_input } = JSON.parse(input);
  writeFileSync(${JSON.stringify(recorded)}, String(tool_input.command ?? ""));
  if (process.argv[2] !== "shell-text-hook" || tool_input.command !== ${JSON.stringify(original)}) process.exit(0);
  process.stderr.write("Not run: use a quoted heredoc\\n");
  process.exit(2);
});
`,
        { mode: 0o700 },
      );
      const result = await run(
        process.execPath,
        [
          "--input-type=module",
          "--eval",
          `
      import assert from "node:assert/strict";
      import managedExtension from ${JSON.stringify(new URL("../tools/pi-mcp.mjs", import.meta.url).href)};
      let toolCall;
      await managedExtension({
        on: (event, handler) => {
          if (event === "tool_call") toolCall = handler;
        },
      });
      let uiCalls = 0;
      const event = { toolName: "bash", input: { command: ${JSON.stringify(original)} } };
      const blocked = await toolCall(event, {
        ui: {
          input: async () => {
            uiCalls += 1;
            return JSON.stringify({ allow: true });
          },
        },
      });
      assert.deepEqual(blocked, { block: true, reason: "Not run: use a quoted heredoc" });
      assert.equal(uiCalls, 0);
      assert.equal(event.input.command, ${JSON.stringify(original)});
      console.log("refused shell text stayed unprefixed");
    `,
        ],
        {
          timeout: 20_000,
          env: {
            ...process.env,
            LINGER_PI_SHELL_TEXT_HOOK: hook,
          },
        },
      );
      expect(result.stdout).toContain("refused shell text stayed unprefixed");
      expect(await readFile(recorded, "utf8")).toBe(original);
    } finally {
      await rm(root, { recursive: true, force: true });
    }
  },
  30_000,
);

it.skipIf(process.platform === "win32")(
  "enforces pipefail in bash while staying compatible with sh and opt-out",
  async () => {
    const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
    const { PIPEFAIL_PREFIX } = (await import(entry)) as {
      PIPEFAIL_PREFIX: string;
    };
    const shellOptions = {
      timeout: 20_000,
      env: { PATH: process.env.PATH ?? "/usr/bin:/bin" },
    };

    let bashFailureCode: unknown;
    try {
      await run(
        "/bin/bash",
        ["--norc", "--noprofile", "-c", `${PIPEFAIL_PREFIX}false | head -1`],
        shellOptions,
      );
    } catch (error) {
      bashFailureCode = (error as { code?: unknown }).code;
    }
    expect(typeof bashFailureCode).toBe("number");
    expect(bashFailureCode).not.toBe(0);

    await expect(
      run(
        "/bin/bash",
        [
          "--norc",
          "--noprofile",
          "-c",
          `${PIPEFAIL_PREFIX}set +o pipefail\nfalse | head -1`,
        ],
        shellOptions,
      ),
    ).resolves.toMatchObject({ stdout: "", stderr: "" });

    await expect(
      run(
        "/bin/bash",
        ["--norc", "--noprofile", "-c", `${PIPEFAIL_PREFIX}true`],
        shellOptions,
      ),
    ).resolves.toMatchObject({ stdout: "", stderr: "" });

    await expect(
      run("/bin/sh", ["-c", `${PIPEFAIL_PREFIX}true`], shellOptions),
    ).resolves.toMatchObject({ stdout: "", stderr: "" });

    await expect(
      run(
        "/bin/sh",
        ["-n", "-c", `${PIPEFAIL_PREFIX}false | head -1`],
        shellOptions,
      ),
    ).resolves.toMatchObject({ stdout: "", stderr: "" });
  },
  30_000,
);

it("detects Windows PowerShell 5.1 only on win32 and fails open on errors", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const { isWindowsPowerShell51 } = (await import(entry)) as {
    isWindowsPowerShell51: (options?: {
      platform?: string;
      resolveShell?: () => { shell: string; args: string[] };
    }) => boolean;
  };

  expect(
    isWindowsPowerShell51({
      platform: "win32",
      resolveShell: () => ({
        shell: "C:\\Windows\\System32\\WindowsPowerShell\\v1.0\\powershell.exe",
        args: [],
      }),
    }),
  ).toBe(true);
  expect(
    isWindowsPowerShell51({
      platform: "win32",
      resolveShell: () => ({
        shell: "C:\\Program Files\\PowerShell\\7\\pwsh.exe",
        args: [],
      }),
    }),
  ).toBe(false);
  expect(
    isWindowsPowerShell51({
      platform: "darwin",
      resolveShell: () => ({ shell: "powershell.exe", args: [] }),
    }),
  ).toBe(false);
  expect(
    isWindowsPowerShell51({
      platform: "linux",
      resolveShell: () => ({ shell: "powershell.exe", args: [] }),
    }),
  ).toBe(false);
  expect(
    isWindowsPowerShell51({
      platform: "win32",
      resolveShell: () => {
        throw new Error("no powershell");
      },
    }),
  ).toBe(false);
});

it.skipIf(process.platform === "win32")(
  "routes powershell shell-text checks to shell-text-hook with lazy PS 5.1 fast-paths",
  async () => {
    const root = await mkdtemp(path.join(tmpdir(), "linger-pi-ps-hook-"));
    try {
      const hook = path.join(root, "daemon");
      const logFile = path.join(root, "calls.jsonl");
      await writeFile(
        hook,
        `#!${process.execPath}
const fs = require("node:fs");
let input = "";
process.stdin.on("data", (chunk) => (input += chunk));
process.stdin.on("end", () => {
  const payload = JSON.parse(input);
  fs.appendFileSync(${JSON.stringify(logFile)}, JSON.stringify({ argv: process.argv.slice(2), payload }) + "\\n");
  if (payload.tool_input.command.includes("<<")) {
    process.stderr.write("Not run: PowerShell does not support POSIX heredocs\\n");
    process.exit(2);
  }
  if (payload.tool_input.command.includes("$6")) {
    process.stderr.write("Not run: PowerShell would rewrite numeric dollar text\\n");
    process.exit(2);
  }
  if (payload.powershell_51 && payload.tool_input.command.includes("'[{")) {
    process.stderr.write("Not run: Windows PowerShell 5.1 strips embedded double quotes\\n");
    process.exit(2);
  }
  process.exit(0);
});
`,
        { mode: 0o700 },
      );

      const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
      const { refuseRewrittenShellText } = (await import(entry)) as {
        refuseRewrittenShellText: (
          event: { toolName: string; input?: { command?: string } },
          hook?: string,
          options?: { isPowerShell51?: () => boolean },
        ) => Promise<{ block: boolean; reason: string } | undefined>;
      };

      const ps = (command: string) => ({
        toolName: "powershell",
        input: { command },
      });
      let ps51Calls = 0;
      const isPs51True = () => {
        ps51Calls += 1;
        return true;
      };
      let ps7Calls = 0;
      const isPs51False = () => {
        ps7Calls += 1;
        return false;
      };

      // Fast-path skips both hook and isPowerShell51 when command has no
      // teamhub or no double quotes / heredoc operator.
      expect(
        await refuseRewrittenShellText(
          ps(`node -e 'console.log("hi")'`),
          hook,
          {
            isPowerShell51: isPs51True,
          },
        ),
      ).toBeUndefined();
      expect(
        await refuseRewrittenShellText(
          ps("teamhub message ask-user --title Pick --questions-file q.json"),
          hook,
          { isPowerShell51: isPs51True },
        ),
      ).toBeUndefined();
      expect(ps51Calls).toBe(0);

      // PowerShell 7 with double quotes and no << skips spawning the hook.
      expect(
        await refuseRewrittenShellText(
          ps(
            `teamhub message ask-user --title "Pick" --questions '[{"question":"Where?"}]'`,
          ),
          hook,
          { isPowerShell51: isPs51False },
        ),
      ).toBeUndefined();
      expect(ps7Calls).toBe(1);

      // PowerShell 5.1 with double quotes invokes shell-text-hook and blocks on exit 2.
      const ps51Cmd = `teamhub message ask-user --title "Pick" --questions '[{"question":"Where?"}]'`;
      expect(
        await refuseRewrittenShellText(ps(ps51Cmd), hook, {
          isPowerShell51: isPs51True,
        }),
      ).toEqual({
        block: true,
        reason: "Not run: Windows PowerShell 5.1 strips embedded double quotes",
      });
      expect(ps51Calls).toBe(1);

      // PowerShell 5.1 command allowed by hook (exit 0) passes through.
      expect(
        await refuseRewrittenShellText(
          ps('teamhub message send --content "Done."'),
          hook,
          { isPowerShell51: isPs51True },
        ),
      ).toBeUndefined();

      // PowerShell 7 with POSIX heredoc invokes shell-text-hook with powershell_51: false.
      const heredocCmd = "teamhub message send --file - <<'EOF'\nHello\nEOF";
      expect(
        await refuseRewrittenShellText(ps(heredocCmd), hook, {
          isPowerShell51: isPs51False,
        }),
      ).toEqual({
        block: true,
        reason: "Not run: PowerShell does not support POSIX heredocs",
      });

      // PowerShell 7 with $ invokes shell-text-hook with powershell_51: false.
      const dollarCmd = 'teamhub message send --content "ARR $6.4M"';
      expect(
        await refuseRewrittenShellText(ps(dollarCmd), hook, {
          isPowerShell51: isPs51False,
        }),
      ).toEqual({
        block: true,
        reason: "Not run: PowerShell would rewrite numeric dollar text",
      });

      // Missing or unset hook fails open.
      expect(
        await refuseRewrittenShellText(
          ps(ps51Cmd),
          path.join(root, "missing"),
          {
            isPowerShell51: isPs51True,
          },
        ),
      ).toBeUndefined();
      expect(
        await refuseRewrittenShellText(ps(ps51Cmd), "", {
          isPowerShell51: isPs51True,
        }),
      ).toBeUndefined();

      const recorded = (await readFile(logFile, "utf8"))
        .trim()
        .split("\n")
        .map((line) => JSON.parse(line));
      expect(recorded).toEqual([
        {
          argv: ["shell-text-hook"],
          payload: {
            tool_name: "powershell",
            powershell_51: true,
            tool_input: { command: ps51Cmd },
          },
        },
        {
          argv: ["shell-text-hook"],
          payload: {
            tool_name: "powershell",
            powershell_51: true,
            tool_input: { command: 'teamhub message send --content "Done."' },
          },
        },
        {
          argv: ["shell-text-hook"],
          payload: {
            tool_name: "powershell",
            powershell_51: false,
            tool_input: { command: heredocCmd },
          },
        },
        {
          argv: ["shell-text-hook"],
          payload: {
            tool_name: "powershell",
            powershell_51: false,
            tool_input: { command: dollarCmd },
          },
        },
      ]);
    } finally {
      await rm(root, { recursive: true, force: true });
    }
  },
  30_000,
);

it("warns at 3 consecutive failures, blocks at 5, preserves structuredContent, exempts --help, and resets cleanly", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const { createFailureLoopTracker, PIPEFAIL_PREFIX, shellFailureSignature } =
    (await import(entry)) as {
      PIPEFAIL_PREFIX: string;
      shellFailureSignature: (
        toolName: string,
        command: string,
      ) => string | undefined;
      createFailureLoopTracker: () => {
        reset: () => void;
        beforeToolCall: (
          event: Record<string, unknown>,
        ) => { block: boolean; reason: string } | undefined;
        onToolResult: (event: Record<string, unknown>) =>
          | {
              content?: Array<{ type: string; text: string }>;
              structuredContent?: unknown;
            }
          | undefined;
      };
    };

  expect(
    shellFailureSignature(
      "powershell",
      `@'\n[{"a":"b"}]\n'@ | teamhub.exe message ask-user --title "Pick" --questions-file -`,
    ),
  ).toBe("teamhub message ask-user");
  expect(
    shellFailureSignature(
      "powershell",
      `$q = '[{"a":"b"}]'; & teamhub.cmd message ask-user --title "Pick" --questions $q`,
    ),
  ).toBe("teamhub message ask-user");
  expect(
    shellFailureSignature(
      "powershell",
      `& "C:\\bin\\teamhub.exe" message ask-user --title "Pick"`,
    ),
  ).toBe("teamhub message ask-user");
  expect(
    shellFailureSignature(
      "powershell",
      `&"C:\\bin\\teamhub.exe" message ask-user --title "Pick"`,
    ),
  ).toBe("teamhub message ask-user");
  expect(
    shellFailureSignature("powershell", "./teamhub message send --content hi"),
  ).toBe("teamhub message send");
  expect(
    shellFailureSignature("powershell", "teamhub message ask-user `\n  --help"),
  ).toBeUndefined();
  expect(
    shellFailureSignature("powershell", `$body = "teamhub" + ' says "hello"'`),
  ).toBe(`powershell:$body = "teamhub" + ' says "hello"'`);
  expect(shellFailureSignature("powershell", "& teamhub @args")).toBe(
    "teamhub",
  );
  expect(
    shellFailureSignature(
      "bash",
      "teamhub docs update doc-1 --command str_replace --pattern a --content b",
    ),
  ).toBe("teamhub docs update");
  expect(shellFailureSignature("bash", 'teamhub message search "budget"')).toBe(
    "teamhub message search",
  );
  expect(shellFailureSignature("bash", "teamhub message search budget")).toBe(
    "teamhub message search",
  );
  expect(
    shellFailureSignature(
      "bash",
      "teamhub docs comment reply thr_1 --content hi",
    ),
  ).toBe("teamhub docs comment");
  expect(
    shellFailureSignature(
      "bash",
      "teamhub image-gen --provider fal --model fal-ai/flux/dev --prompt fox",
    ),
  ).toBe("teamhub image-gen");
  expect(
    shellFailureSignature(
      "bash",
      "cat <<'EOF' | teamhub message send --file -\nteamhub docs create --title \"fake\"\nEOF",
    ),
  ).toBe("teamhub message send");
  expect(
    shellFailureSignature(
      "bash",
      `${PIPEFAIL_PREFIX}teamhub message ask-user --title "Pick"`,
    ),
  ).toBe("teamhub message ask-user");
  expect(
    shellFailureSignature("powershell", "teamhub message ask-user --help"),
  ).toBeUndefined();
  expect(
    shellFailureSignature("bash", "teamhub message ask-user -h"),
  ).toBeUndefined();
  expect(
    shellFailureSignature("bash", "teamhub message ask-user --schema --json"),
  ).toBeUndefined();
  expect(
    shellFailureSignature("bash", 'teamhub message send --content "--help"'),
  ).toBe("teamhub message send");
  expect(
    shellFailureSignature(
      "bash",
      'teamhub message send --content "see --help here"',
    ),
  ).toBe("teamhub message send");
  expect(
    shellFailureSignature(
      "powershell",
      "teamhub message send --content 'it''s --help and -h here'",
    ),
  ).toBe("teamhub message send");
  expect(
    shellFailureSignature("bash", 'teamhub message send --content "hi" --help'),
  ).toBeUndefined();
  expect(
    shellFailureSignature(
      "bash",
      'df -h; teamhub message ask-user --title "Pick" --questions-file q.json',
    ),
  ).toBe("teamhub message ask-user");
  expect(
    shellFailureSignature(
      "powershell",
      'teamhub apps list; teamhub message ask-user --title "Pick" --questions-file q.json',
    ),
  ).toBe("teamhub message ask-user");
  expect(
    shellFailureSignature(
      "powershell",
      "teamhub apps list; teamhub message ask-user --help",
    ),
  ).toBeUndefined();
  expect(shellFailureSignature("bash", "df -h")).toBe("bash:df -h");
  expect(shellFailureSignature("bash", "git status --help")).toBeUndefined();
  expect(shellFailureSignature("bash", 'echo "--help"')).toBe(
    'bash:echo "--help"',
  );
  expect(shellFailureSignature("bash", 'echo "see --help here"')).toBe(
    'bash:echo "see --help here"',
  );
  expect(shellFailureSignature("bash", "pnpm   test\n")).toBe("bash:pnpm test");
  expect(shellFailureSignature("read", "teamhub message send")).toBeUndefined();

  const tracker = createFailureLoopTracker();
  const variants = [
    `teamhub message ask-user --title "Pick" --questions '[{"a":"b"}]'`,
    `$q = '[{"a":"b"}]'; teamhub message ask-user --title "Pick" --questions $q`,
    `teamhub.exe message ask-user --title "Pick" --questions-file missing.json`,
    `@'\n[]\n'@ | teamhub message ask-user --title "Pick" --questions-file -`,
    `& teamhub.cmd message ask-user --title "Pick" --questions-file broken.json`,
  ];

  for (let i = 0; i < variants.length; i += 1) {
    const call = {
      toolCallId: `call_${i}`,
      toolName: "powershell",
      input: { command: variants[i] },
    };
    expect(tracker.beforeToolCall(call)).toBeUndefined();
    const structuredContent = { exitCode: 2 };
    const result = tracker.onToolResult({
      ...call,
      isError: true,
      content: [{ type: "text", text: "invalid_input" }],
      structuredContent,
    });
    if (i === 2) {
      expect(result).toEqual({
        content: [
          { type: "text", text: "invalid_input" },
          {
            type: "text",
            text: expect.stringContaining(
              "[Linger loop guard] teamhub message ask-user has failed 3 times in a row.",
            ),
          },
        ],
        structuredContent,
      });
    } else {
      expect(result).toBeUndefined();
    }
  }

  // 6th call (after 5 consecutive failures) is blocked.
  expect(
    tracker.beforeToolCall({
      toolCallId: "call_blocked",
      toolName: "powershell",
      input: { command: "teamhub message ask-user --title 'Again'" },
    }),
  ).toEqual({
    block: true,
    reason: expect.stringContaining(
      "Blocked after 5 consecutive failures of teamhub message ask-user.",
    ),
  });

  // --help is never blocked and succeeding resets the streak.
  const helpCall = {
    toolCallId: "call_help",
    toolName: "powershell",
    input: { command: "teamhub message ask-user --help" },
  };
  expect(tracker.beforeToolCall(helpCall)).toBeUndefined();
  expect(
    tracker.onToolResult({
      ...helpCall,
      isError: false,
      content: [{ type: "text", text: "Usage..." }],
    }),
  ).toBeUndefined();
  expect(
    tracker.beforeToolCall({
      toolCallId: "call_after_help",
      toolName: "powershell",
      input: { command: "teamhub message ask-user --title 'After help'" },
    }),
  ).toBeUndefined();

  // Succeeding with another tool (such as write) also resets a streak, and
  // non-teamhub guidance omits "--help" suggestions.
  for (let i = 0; i < 5; i += 1) {
    const call = {
      toolCallId: `bash_${i}`,
      toolName: "bash",
      input: { command: `${PIPEFAIL_PREFIX}npm test` },
    };
    const res = tracker.onToolResult({ ...call, isError: true, content: [] });
    if (i === 2) {
      expect(res?.content?.[0]?.text).toContain(
        "bash:npm test has failed 3 times in a row. Do not keep retrying the same failing command",
      );
      expect(res?.content?.[0]?.text).not.toContain("--help");
    }
  }
  const bashBlocked = tracker.beforeToolCall({
    toolCallId: "bash_blocked",
    toolName: "bash",
    input: { command: "npm test" },
  });
  expect(bashBlocked).toMatchObject({
    block: true,
    reason: expect.stringContaining(
      "Blocked after 5 consecutive failures of bash:npm test.",
    ),
  });
  expect(bashBlocked?.reason).not.toContain("--help");
  // Distinct non-teamhub command is not blocked.
  expect(
    tracker.beforeToolCall({
      toolCallId: "bash_other",
      toolName: "bash",
      input: { command: "npm run lint" },
    }),
  ).toBeUndefined();

  tracker.onToolResult({
    toolCallId: "write_1",
    toolName: "write",
    isError: false,
    content: [],
  });
  expect(
    tracker.beforeToolCall({
      toolCallId: "bash_after_write",
      toolName: "bash",
      input: { command: "npm test" },
    }),
  ).toBeUndefined();

  // reset() clears streak across Runs in a resident Pi process.
  for (let i = 0; i < 5; i += 1) {
    const call = {
      toolCallId: `res_${i}`,
      toolName: "bash",
      input: { command: "npm test" },
    };
    tracker.onToolResult({ ...call, isError: true, content: [] });
  }
  expect(
    tracker.beforeToolCall({
      toolCallId: "res_blocked",
      toolName: "bash",
      input: { command: "npm test" },
    }),
  ).toMatchObject({ block: true });
  tracker.reset();
  expect(
    tracker.beforeToolCall({
      toolCallId: "res_after_reset",
      toolName: "bash",
      input: { command: "npm test" },
    }),
  ).toBeUndefined();

  // Managed computer MCP tools:
  // 1) Guard errors (UI_NO_ACTION / UI_LOOP_GUARD) in Pi's nested
  //    convertMcpResult shape block after 2 errors; neither ui_reset nor pure
  //    ui.help() clears the guard streak, while pure ui.help() stays reachable.
  for (let i = 0; i < 2; i += 1) {
    const call = {
      toolCallId: `ui_guard_${i}`,
      toolName: "mcp__computer__ui_exec",
      input: { code: `console.log("noop ${i}")` },
    };
    expect(tracker.beforeToolCall(call)).toBeUndefined();
    tracker.onToolResult({
      ...call,
      isError: true,
      content: [{ type: "text", text: "UI_NO_ACTION" }],
      structuredContent: {
        isError: true,
        content: [{ type: "text", text: "UI_NO_ACTION" }],
        structuredContent: {
          error_code: i === 0 ? "UI_NO_ACTION" : "UI_LOOP_GUARD",
        },
      },
    });
  }
  // ui_reset succeeding must NOT clear the ui_exec streak.
  tracker.onToolResult({
    toolCallId: "ui_reset_bypass",
    toolName: "mcp__computer__ui_reset",
    isError: false,
    content: [{ type: "text", text: '{"reset":true}' }],
  });
  expect(
    tracker.beforeToolCall({
      toolCallId: "ui_guard_blocked",
      toolName: "mcp__computer__ui_exec",
      input: { code: 'console.log("noop 3")' },
    }),
  ).toEqual({
    block: true,
    reason: expect.stringContaining(
      "Blocked after 2 consecutive guard failures of mcp__computer__ui_exec.",
    ),
  });
  // Pure ui.help() stays reachable even when blocked (across awaited/returned
  // forms matching Go's isPureUIHelpScript), while unawaited ui.help() or
  // mismatched return variables remain blocked, and succeeding does NOT clear
  // the guard lockout for a subsequent non-help script.
  for (const acceptedHelp of [
    "return await ui.help('guide');",
    "return ui.help('computer');",
    "await ui.help('computer');",
    "await ui.help('computer'); return;",
    "const h = await ui.help('computer'); return h;",
    "let info = await ui.help();",
    "// check computer methods\nreturn await ui.help('computer');",
    "/* block comment */\nawait ui.help('guide');",
  ]) {
    const helpUiCall = {
      toolCallId: `ui_help_ok_${acceptedHelp}`,
      toolName: "mcp__computer__ui_exec",
      input: { code: acceptedHelp },
    };
    expect(tracker.beforeToolCall(helpUiCall)).toBeUndefined();
    tracker.onToolResult({
      ...helpUiCall,
      isError: false,
      content: [{ type: "text", text: '{"topic":"guide"}' }],
    });
  }
  for (const rejectedHelp of [
    "ui.help('computer');",
    "ui.help('computer'); return;",
    "const h = ui.help('computer');",
    "const h = await ui.help('computer'); return other;",
    "const h = await ui.help('computer'); console.log(h);",
    "// smuggle via CR\rawait ui.computer.click({x:1,y:2});\nreturn await ui.help('computer');",
    "// smuggle via LS\u2028await ui.computer.click({x:1,y:2});\nreturn await ui.help('computer');",
    "// smuggle via PS\u2029await ui.computer.click({x:1,y:2});\nreturn await ui.help('computer');",
  ]) {
    expect(
      tracker.beforeToolCall({
        toolCallId: `ui_help_rejected_${rejectedHelp}`,
        toolName: "mcp__computer__ui_exec",
        input: { code: rejectedHelp },
      }),
    ).toEqual({
      block: true,
      reason: expect.stringContaining(
        "Blocked after 2 consecutive guard failures of mcp__computer__ui_exec.",
      ),
    });
  }
  expect(
    tracker.beforeToolCall({
      toolCallId: "ui_guard_still_blocked_after_help",
      toolName: "mcp__computer__ui_exec",
      input: { code: 'console.log("noop 4")' },
    }),
  ).toEqual({
    block: true,
    reason: expect.stringContaining(
      "Blocked after 2 consecutive guard failures of mcp__computer__ui_exec.",
    ),
  });
  tracker.reset();

  // 2) Distinct transient ui_exec failures do not falsely block after 3 calls,
  //    but identical failing scripts warn at 2 and block after 3, and 6
  //    consecutive errors across any scripts hit the safety cap.
  for (let i = 0; i < 3; i += 1) {
    const call = {
      toolCallId: `ui_distinct_${i}`,
      toolName: "mcp__computer__ui_exec",
      input: { code: `await step(${i})` },
    };
    expect(tracker.beforeToolCall(call)).toBeUndefined();
    tracker.onToolResult({
      ...call,
      isError: true,
      content: [{ type: "text", text: "transient" }],
    });
  }
  expect(
    tracker.beforeToolCall({
      toolCallId: "ui_distinct_4_allowed",
      toolName: "mcp__computer__ui_exec",
      input: { code: "await step(3)" },
    }),
  ).toBeUndefined();
  for (let i = 3; i < 6; i += 1) {
    const call = {
      toolCallId: `ui_distinct_${i}`,
      toolName: "mcp__computer__ui_exec",
      input: { code: `await step(${i})` },
    };
    const res = tracker.onToolResult({
      ...call,
      isError: true,
      content: [{ type: "text", text: "still failing" }],
    });
    if (i === 3) {
      expect(res?.content?.[1]?.text).toContain("failed 4 times in a row");
    }
  }
  expect(
    tracker.beforeToolCall({
      toolCallId: "ui_total_cap_blocked",
      toolName: "mcp__computer__ui_exec",
      input: { code: "await step(6)" },
    }),
  ).toEqual({
    block: true,
    reason: expect.stringContaining(
      "Blocked after 6 consecutive mcp__computer__ui_exec errors.",
    ),
  });
  tracker.reset();

  for (let i = 0; i < 3; i += 1) {
    const call = {
      toolCallId: `ui_same_${i}`,
      toolName: "mcp__computer__ui_exec",
      input: { code: "await broken()" },
    };
    expect(tracker.beforeToolCall(call)).toBeUndefined();
    const structuredContent = { error_code: "COMPUTER_STALE_SNAPSHOT" };
    const res = tracker.onToolResult({
      ...call,
      isError: true,
      content: [{ type: "text", text: "same err" }],
      structuredContent,
    });
    if (i === 1) {
      expect(res).toEqual({
        content: [
          { type: "text", text: "same err" },
          {
            type: "text",
            text: expect.stringContaining(
              "mcp__computer__ui_exec failed 2 times in a row with the same script.",
            ),
          },
        ],
        structuredContent,
      });
    } else {
      expect(res).toBeUndefined();
    }
  }
  expect(
    tracker.beforeToolCall({
      toolCallId: "ui_same_blocked",
      toolName: "mcp__computer__ui_exec",
      input: { code: "await broken()" },
    }),
  ).toEqual({
    block: true,
    reason: expect.stringContaining(
      "Blocked after 3 consecutive failures of the same mcp__computer__ui_exec script.",
    ),
  });
  tracker.reset();
  expect(
    tracker.beforeToolCall({
      toolCallId: "ui_after_reset",
      toolName: "mcp__computer__ui_exec",
      input: { code: "await fresh()" },
    }),
  ).toBeUndefined();
});

describe("Pi repeat loop guard", () => {
  interface Tracker {
    reset: () => void;
    beforeToolCall: (
      event: Record<string, unknown>,
    ) => { block: boolean; reason: string } | undefined;
    onToolResult: (
      event: Record<string, unknown>,
    ) => { content?: { type: string; text: string }[] } | undefined;
  }
  const tracker = async () =>
    (
      (await import(new URL("../tools/pi-mcp.mjs", import.meta.url).href)) as {
        createFailureLoopTracker: () => Tracker;
      }
    ).createFailureLoopTracker();
  const read = (path: string) => ({ toolName: "read", input: { path } });
  const grep = (pattern: string) => ({ toolName: "grep", input: { pattern } });
  /** One call and its result: whether it was blocked, else the note added. */
  const run = (
    guard: Tracker,
    call: Record<string, unknown>,
    text = "same",
    isError = false,
  ) => {
    const blocked = guard.beforeToolCall(call);
    if (blocked) return { blocked: blocked.reason };
    const patch = guard.onToolResult({
      ...call,
      isError,
      content: [{ type: "text", text }],
    });
    return { note: patch?.content?.at(-1)?.text };
  };

  it("warns on the third identical call with the same result and blocks the sixth", async () => {
    const guard = await tracker();
    expect(run(guard, read("a.md"))).toEqual({ note: undefined });
    expect(run(guard, read("a.md"))).toEqual({ note: undefined });
    expect(run(guard, read("a.md")).note).toContain(
      "[Linger loop guard] This read call has returned the same result 3 times in a row.",
    );
    // The warning is given once.
    expect(run(guard, read("a.md"))).toEqual({ note: undefined });
    expect(run(guard, read("a.md"))).toEqual({ note: undefined });
    expect(run(guard, read("a.md")).blocked).toContain(
      "Blocked: this read call returned the same result 5 times in a row",
    );
    // A blocked call stays blocked; any other call goes through.
    expect(run(guard, read("a.md")).blocked).toBeDefined();
    expect(run(guard, read("b.md"))).toEqual({ note: undefined });
    expect(run(guard, read("a.md"))).toEqual({ note: undefined });
  });

  it("does not count a call whose input or result changed", async () => {
    const guard = await tracker();
    for (let index = 0; index < 8; index += 1) {
      // A status that is polled and moves, and a file read page by page.
      expect(
        run(
          guard,
          { toolName: "bash", input: { command: "make status" } },
          `step ${index}`,
        ),
      ).toEqual({ note: undefined });
      expect(
        run(guard, {
          toolName: "read",
          input: { path: "a.md", offset: index * 100 + 1 },
        }),
      ).toEqual({ note: undefined });
    }
    // The same input in another key order is the same call.
    const first = { toolName: "read", input: { path: "a.md", limit: 10 } };
    const second = { toolName: "read", input: { limit: 10, path: "a.md" } };
    run(guard, first);
    run(guard, second);
    expect(run(guard, first).note).toContain("3 times in a row");
  });

  it("sees two or three calls coming round, and blocks every call of the round", async () => {
    const guard = await tracker();
    const notes: (string | undefined)[] = [];
    for (let round = 0; round < 5; round += 1) {
      notes.push(run(guard, read("a.md"), "A").note);
      notes.push(run(guard, grep("todo"), "B").note);
    }
    // Warned once, when the pair had come round three times.
    expect(notes.map((note) => note !== undefined)).toEqual([
      false,
      false,
      false,
      false,
      false,
      true,
      false,
      false,
      false,
      false,
    ]);
    expect(notes[5]).toContain(
      "The same 2 tool calls have come round 3 times with the same results.",
    );
    expect(run(guard, read("a.md"), "A").blocked).toContain(
      "Blocked: the same 2 tool calls have come round 5 times",
    );
    // The other call of the pair is blocked too, in the same turn or the
    // next, and again on a later try: the loop cannot start over.
    expect(run(guard, grep("todo"), "B").blocked).toContain(
      "Blocked: the same 2 tool calls have come round 5 times",
    );
    expect(run(guard, read("a.md"), "A").blocked).toBeDefined();
    expect(run(guard, grep("todo"), "B").blocked).toBeDefined();
    // Leaving the loop is allowed.
    expect(run(guard, read("c.md"), "C")).toEqual({ note: undefined });
    expect(run(guard, read("a.md"), "A")).toEqual({ note: undefined });

    const three = await tracker();
    const seen: boolean[] = [];
    for (let round = 0; round < 3; round += 1) {
      for (const name of ["a.md", "b.md", "c.md"])
        seen.push(run(three, read(name), name).note !== undefined);
    }
    expect(seen).toEqual([
      false,
      false,
      false,
      false,
      false,
      false,
      false,
      false,
      true,
    ]);
  });

  it("blocks a repeated bash command through the extension, where pipefail rewrites the command", async () => {
    const mod = (await import(
      new URL("../tools/pi-mcp.mjs", import.meta.url).href
    )) as {
      default: (pi: Record<string, unknown>) => Promise<void>;
      PIPEFAIL_PREFIX: string;
    };
    type Handler = (
      event: Record<string, unknown>,
      ctx?: Record<string, unknown>,
    ) => unknown;
    const handlers = new Map<string, Handler[]>();
    const prevConfig = process.env.LINGER_PI_MANAGED_MCP_CONFIG;
    delete process.env.LINGER_PI_MANAGED_MCP_CONFIG;
    try {
      await mod.default({
        on: (event: string, handler: Handler) => {
          handlers.set(event, [...(handlers.get(event) ?? []), handler]);
        },
      });
    } finally {
      if (prevConfig !== undefined) {
        process.env.LINGER_PI_MANAGED_MCP_CONFIG = prevConfig;
      }
    }
    const ctx = { ui: { input: async () => JSON.stringify({ allow: true }) } };
    // As Pi does: the call's handlers and its result's share one input
    // object, and every new call gets a fresh one.
    const turn = async (command: string) => {
      const event = { toolCallId: "c", toolName: "bash", input: { command } };
      for (const handler of handlers.get("tool_call") ?? []) {
        const blocked = (await handler(event, ctx)) as
          | { block?: boolean; reason?: string }
          | undefined;
        if (blocked?.block) return { blocked: blocked.reason };
      }
      expect(event.input.command.startsWith(mod.PIPEFAIL_PREFIX)).toBe(true);
      let note: string | undefined;
      for (const handler of handlers.get("tool_result") ?? []) {
        const patch = (await handler(
          { ...event, isError: false, content: [{ type: "text", text: "" }] },
          ctx,
        )) as { content?: { text: string }[] } | undefined;
        note = patch?.content?.at(-1)?.text ?? note;
      }
      return { note };
    };
    const notes: (string | undefined)[] = [];
    for (let index = 0; index < 5; index += 1)
      notes.push((await turn("sleep 30; make status")).note);
    expect(notes.map((note) => note !== undefined)).toEqual([
      false,
      false,
      true,
      false,
      false,
    ]);
    expect((await turn("sleep 30; make status")).blocked).toContain(
      "Blocked: this bash call returned the same result 5 times in a row",
    );
    expect(await turn("sleep 60; make status")).toEqual({ note: undefined });
  });

  it("leaves UI, browser and script calls out, and starts over after one", async () => {
    const guard = await tracker();
    const press = {
      toolName: "mcp__playwright__browser_press_key",
      input: { key: "ArrowDown" },
    };
    for (let index = 0; index < 8; index += 1)
      expect(run(guard, press, "ok")).toEqual({ note: undefined });
    // The page may have changed between two reads of the same file.
    for (let index = 0; index < 8; index += 1) {
      expect(run(guard, read("a.md"))).toEqual({ note: undefined });
      expect(run(guard, press, "ok")).toEqual({ note: undefined });
    }
    // A script's own calls neither count nor start the count over.
    run(guard, read("a.md"));
    run(guard, read("a.md"));
    for (let index = 0; index < 8; index += 1)
      expect(
        run(guard, { ...read("a.md"), parentToolCallId: "call_1" }),
      ).toEqual({ note: undefined });
    expect(run(guard, read("a.md")).note).toContain("3 times in a row");
  });

  it("counts a failing call of any Pi tool, gives a failing command one note, and resets", async () => {
    const guard = await tracker();
    const edit = {
      toolName: "edit",
      input: { path: "a.md", oldText: "x", newText: "y" },
    };
    run(guard, edit, "oldText not found", true);
    run(guard, edit, "oldText not found", true);
    expect(run(guard, edit, "oldText not found", true).note).toContain(
      "This edit call has returned the same result 3 times in a row.",
    );

    guard.reset();
    const command = { toolName: "bash", input: { command: "make build" } };
    run(guard, command, "boom", true);
    run(guard, command, "boom", true);
    const third = guard.onToolResult({
      ...command,
      isError: true,
      content: [{ type: "text", text: "boom" }],
    });
    // The failure guard's note stands alone.
    expect(third?.content).toHaveLength(2);
    expect(third?.content?.[1]?.text).toContain("has failed 3 times in a row");

    guard.reset();
    expect(run(guard, read("a.md"))).toEqual({ note: undefined });
    expect(run(guard, read("a.md"))).toEqual({ note: undefined });
    guard.reset();
    expect(run(guard, read("a.md"))).toEqual({ note: undefined });
  });
});

it("wires loop guard reset on before_agent_start and blocks before review in managedExtension", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const mod = (await import(entry)) as {
    default: (pi: Record<string, unknown>) => Promise<void>;
  };

  type Handler = (
    event: Record<string, unknown>,
    ctx?: Record<string, unknown>,
  ) => unknown;
  const handlers = new Map<string, Handler[]>();
  const fakePi = {
    on: (event: string, handler: Handler) => {
      handlers.set(event, [...(handlers.get(event) ?? []), handler]);
    },
  };
  const prevConfig = process.env.LINGER_PI_MANAGED_MCP_CONFIG;
  delete process.env.LINGER_PI_MANAGED_MCP_CONFIG;
  try {
    await mod.default(fakePi);
  } finally {
    if (prevConfig !== undefined) {
      process.env.LINGER_PI_MANAGED_MCP_CONFIG = prevConfig;
    }
  }

  let reviewCalls = 0;
  const ctx = {
    ui: {
      input: async () => {
        reviewCalls += 1;
        return JSON.stringify({ allow: true });
      },
    },
  };
  const emitToolCall = async (event: Record<string, unknown>) => {
    for (const handler of handlers.get("tool_call") ?? []) {
      const result = await handler(event, ctx);
      if (result) return result;
    }
    return undefined;
  };
  const emitToolResult = async (event: Record<string, unknown>) => {
    for (const handler of handlers.get("tool_result") ?? []) {
      const result = await handler(event, ctx);
      if (result) return result;
    }
    return undefined;
  };

  // 5 consecutive bash failures trigger warning on 3rd and block on 6th before review.
  for (let i = 0; i < 5; i += 1) {
    const call = {
      toolCallId: `loop_${i}`,
      toolName: "bash",
      input: { command: `teamhub message ask-user --title "T${i}"` },
    };
    expect(await emitToolCall(call)).toBeUndefined();
    const res = await emitToolResult({
      ...call,
      isError: true,
      content: [{ type: "text", text: "bad" }],
    });
    if (i === 2) {
      expect(res).toMatchObject({
        content: expect.arrayContaining([
          expect.objectContaining({
            text: expect.stringContaining("failed 3 times in a row"),
          }),
        ]),
      });
    }
  }
  expect(reviewCalls).toBe(5);
  const loopBlocked = await emitToolCall({
    toolCallId: "loop_5",
    toolName: "bash",
    input: { command: 'teamhub message ask-user --title "T5"' },
  });
  expect(loopBlocked).toMatchObject({
    block: true,
    reason: expect.stringContaining("Blocked after 5 consecutive failures"),
  });
  expect(reviewCalls).toBe(5);

  // before_agent_start resets the streak for the next Run.
  for (const start of handlers.get("before_agent_start") ?? []) {
    await start({}, ctx);
  }
  expect(
    await emitToolCall({
      toolCallId: "loop_next_run",
      toolName: "bash",
      input: { command: 'teamhub message ask-user --title "Fresh"' },
    }),
  ).toBeUndefined();
  expect(reviewCalls).toBe(6);
});

it("injects strata_pin and Bifrost passthrough headers during prefix warm-up", async () => {
  const result = await run(
    process.execPath,
    [
      "--input-type=module",
      "--eval",
      `
      import assert from "node:assert/strict";
      const mod = await import(${JSON.stringify(new URL("../tools/pi-mcp.mjs", import.meta.url).href)});
      assert.equal(process.env.LINGER_PI_STRATA_PIN, undefined);

      assert.throws(() => mod.parseStrataPinConfig(JSON.stringify({ name: "meta", prefill_only: true, resident: "ram", persist: true })), /Unsupported strata_pin field/);
      assert.throws(() => mod.parseStrataPinConfig(JSON.stringify({ name: "../bad", prefill_only: true })), /Invalid strata_pin\\.name/);
      assert.throws(() => mod.parseStrataPinConfig(JSON.stringify({ name: "meta", prefill_only: "yes" })), /Invalid strata_pin\\.prefill_only/);
      assert.throws(() => mod.parseStrataPinConfig(JSON.stringify({ name: "meta", prefill_only: true, resident: "disk" })), /Invalid strata_pin\\.resident/);
      assert.throws(() => mod.parseStrataPinConfig(JSON.stringify({ name: "meta", prefill_only: true, resident: "" })), /Invalid strata_pin\\.resident/);

      const parsed = mod.parseStrataPinConfig(JSON.stringify({
        name: "meta",
        prefill_only: true,
        resident: "ram",
        anchor: "<!-- LINGER_STATIC_PREFIX_END -->",
      }));
      assert.deepEqual(parsed, {
        name: "meta",
        prefill_only: true,
        resident: "ram",
        anchor: "<!-- LINGER_STATIC_PREFIX_END -->",
      });

      const cacheParsed = mod.parseStrataPinConfig(JSON.stringify({
        name: "linger-room-warm",
        prefill_only: true,
        resident: "cache",
      }));
      assert.deepEqual(cacheParsed, {
        name: "linger-room-warm",
        prefill_only: true,
        resident: "cache",
      });
      assert.equal("anchor" in cacheParsed, false);

      const handlers = new Map();
      const pi = {
        on: (event, handler) => handlers.set(event, handler),
      };
      await mod.default(pi);
      assert.ok(handlers.has("before_provider_headers"));
      assert.ok(handlers.has("before_provider_request"));
      assert.ok(handlers.has("tool_call"));

      const headers = { Authorization: "Bearer test" };
      await handlers.get("before_provider_headers")({ headers });
      assert.equal(headers["x-bf-passthrough-extra-params"], "true");

      const originalPayload = { model: "localmodels/m", messages: [] };
      const mutatedPayload = await handlers.get("before_provider_request")({ payload: originalPayload });
      assert.equal("strata_pin" in originalPayload, false);
      assert.deepEqual(mutatedPayload, {
        model: "localmodels/m",
        messages: [],
        strata_pin: parsed,
      });

      const blocked = await handlers.get("tool_call")({ toolName: "read", input: {} }, { ui: {} });
      assert.equal(blocked.block, true);
      console.log("strata pin hooks passed");
      `,
    ],
    {
      timeout: 20_000,
      env: {
        ...process.env,
        LINGER_PI_STRATA_PIN: JSON.stringify({
          name: "meta",
          prefill_only: true,
          resident: "ram",
          anchor: "<!-- LINGER_STATIC_PREFIX_END -->",
        }),
      },
    },
  );
  expect(result.stdout).toContain("strata pin hooks passed");
}, 30_000);

it("injects ephemeral resident=cache strata_pin without anchor during room warm-up", async () => {
  const result = await run(
    process.execPath,
    [
      "--input-type=module",
      "--eval",
      `
      import assert from "node:assert/strict";
      const mod = await import(${JSON.stringify(new URL("../tools/pi-mcp.mjs", import.meta.url).href)});
      assert.equal(process.env.LINGER_PI_STRATA_PIN, undefined);

      const handlers = new Map();
      const pi = {
        on: (event, handler) => handlers.set(event, handler),
      };
      await mod.default(pi);
      assert.ok(handlers.has("before_provider_headers"));
      assert.ok(handlers.has("before_provider_request"));

      const headers = { Authorization: "Bearer test" };
      await handlers.get("before_provider_headers")({ headers });
      assert.equal(headers["x-bf-passthrough-extra-params"], "true");

      const originalPayload = { model: "localmodels/m", messages: [] };
      const mutatedPayload = await handlers.get("before_provider_request")({ payload: originalPayload });
      assert.equal("strata_pin" in originalPayload, false);
      assert.deepEqual(mutatedPayload, {
        model: "localmodels/m",
        messages: [],
        strata_pin: {
          name: "linger-room-warm",
          prefill_only: true,
          resident: "cache",
        },
      });
      assert.equal("anchor" in mutatedPayload.strata_pin, false);
      console.log("ephemeral cache strata pin passed");
      `,
    ],
    {
      timeout: 20_000,
      env: {
        ...process.env,
        LINGER_PI_STRATA_PIN: JSON.stringify({
          name: "linger-room-warm",
          prefill_only: true,
          resident: "cache",
        }),
      },
    },
  );
  expect(result.stdout).toContain("ephemeral cache strata pin passed");
}, 30_000);

it("waits for direct MCP servers including computer during prefix warm-up and sorts MCP tools lexicographically", async () => {
  const root = await mkdtemp(path.join(tmpdir(), "linger-pi-warmup-mcp-"));
  const computerMethods: string[] = [];
  const docsMethods: string[] = [];
  const llmRequests: Array<{
    headers: Record<string, string | string[] | undefined>;
    body: {
      strata_pin?: Record<string, unknown>;
      messages?: Array<{ role?: string; content?: unknown }>;
      tools?: Array<{ function?: { name?: string } }>;
    };
  }> = [];
  let mcpServer: Server | undefined;
  let llmServer: Server | undefined;
  try {
    mcpServer = createServer((request, response) => {
      void (async () => {
        if (request.method !== "POST") {
          response.writeHead(405);
          response.end();
          return;
        }
        const isDocs = request.url?.includes("/docs") ?? false;
        const chunks: Buffer[] = [];
        for await (const chunk of request) chunks.push(Buffer.from(chunk));
        const message = JSON.parse(Buffer.concat(chunks).toString("utf8")) as {
          id?: number | string;
          method?: string;
        };
        if (message.method) {
          if (isDocs) docsMethods.push(message.method);
          else computerMethods.push(message.method);
        }
        if (message.method === "notifications/initialized") {
          response.writeHead(202);
          response.end();
          return;
        }
        const reply = (result: Record<string, unknown>) => {
          response.writeHead(200, { "content-type": "application/json" });
          response.end(
            JSON.stringify({ jsonrpc: "2.0", id: message.id, result }),
          );
        };
        if (message.method === "initialize") {
          reply({
            protocolVersion: "2025-03-26",
            capabilities: { tools: { listChanged: false } },
            serverInfo: {
              name: isDocs ? "fixture-docs" : "linger-local-tools",
              version: "0.0.0-test",
            },
          });
          return;
        }
        if (message.method === "tools/list") {
          // Let /docs finish tools/list faster (10 ms) than /computer (60 ms) so
          // docs registers before computer, proving applyOrderedActiveTools
          // genuinely reorders mcp__computer__* ahead of mcp__docs__*.
          await new Promise((resolve) => setTimeout(resolve, isDocs ? 10 : 60));
          reply({
            tools: isDocs
              ? [
                  {
                    name: "lookup",
                    description: "Look up docs",
                    inputSchema: { type: "object", properties: {} },
                  },
                ]
              : [
                  {
                    name: "ui_exec",
                    description: "Execute UI script",
                    inputSchema: {
                      type: "object",
                      properties: { code: { type: "string" } },
                      required: ["code"],
                    },
                  },
                  {
                    name: "ui_reset",
                    description: "Reset UI state",
                    inputSchema: { type: "object", properties: {} },
                  },
                ],
          });
          return;
        }
        reply({
          isError: true,
          content: [{ type: "text", text: "unexpected call" }],
        });
      })();
    });
    await new Promise<void>((resolve) =>
      mcpServer!.listen(0, "127.0.0.1", resolve),
    );
    const mcpAddr = mcpServer.address();
    if (!mcpAddr || typeof mcpAddr === "string")
      throw new Error("MCP server did not bind TCP port");

    llmServer = createServer((request, response) => {
      void (async () => {
        const chunks: Buffer[] = [];
        for await (const chunk of request) chunks.push(Buffer.from(chunk));
        const body = JSON.parse(Buffer.concat(chunks).toString("utf8")) as {
          strata_pin?: Record<string, unknown>;
          messages?: Array<{ role?: string; content?: unknown }>;
          tools?: Array<{ function?: { name?: string } }>;
        };
        llmRequests.push({ headers: request.headers, body });
        response.writeHead(200, {
          "content-type": "text/event-stream",
          "cache-control": "no-cache",
        });
        response.end(
          `data: ${JSON.stringify({
            id: "chatcmpl-warmup",
            object: "chat.completion.chunk",
            choices: [{ index: 0, delta: { role: "assistant", content: "" } }],
          })}\n\ndata: ${JSON.stringify({
            id: "chatcmpl-warmup",
            object: "chat.completion.chunk",
            choices: [{ index: 0, delta: {}, finish_reason: "stop" }],
            usage: {
              prompt_tokens: 12,
              completion_tokens: 0,
              total_tokens: 12,
            },
          })}\n\ndata: [DONE]\n\n`,
        );
      })();
    });
    await new Promise<void>((resolve) =>
      llmServer!.listen(0, "127.0.0.1", resolve),
    );
    const llmAddr = llmServer.address();
    if (!llmAddr || typeof llmAddr === "string")
      throw new Error("LLM server did not bind TCP port");

    const agentDir = path.join(root, "agent");
    await mkdir(agentDir, { recursive: true });
    await writeFile(
      path.join(agentDir, "models.json"),
      JSON.stringify({
        providers: {
          localmodels: {
            baseUrl: `http://127.0.0.1:${llmAddr.port}/v1`,
            api: "openai-completions",
            apiKey: "warmup-test-key",
            models: [{ id: "test-qwen" }],
          },
        },
      }),
      { mode: 0o600 },
    );

    const mcpConfigPath = path.join(root, "linger-mcp.json");
    await writeFile(
      mcpConfigPath,
      JSON.stringify({
        mcpServers: {
          computer: {
            type: "http",
            url: `http://127.0.0.1:${mcpAddr.port}/mcp/warmup/computer`,
            tool_timeout_sec: 600,
          },
          docs: {
            type: "http",
            url: `http://127.0.0.1:${mcpAddr.port}/mcp/warmup/docs`,
            tool_timeout_sec: 600,
          },
        },
      }),
      { mode: 0o600 },
    );
    const systemPromptPath = path.join(root, "meta.md");
    await writeFile(
      systemPromptPath,
      "Static prefix\n\n<!-- LINGER_STATIC_PREFIX_END -->",
      { mode: 0o600 },
    );

    const piCliPath = fileURLToPath(
      new URL(
        "../node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js",
        import.meta.url,
      ),
    );
    const piMcpPath = fileURLToPath(
      new URL("../tools/pi-mcp.mjs", import.meta.url),
    );
    const shellTool = process.platform === "win32" ? "powershell" : "bash";

    const { spawn } = await import("node:child_process");
    const child = spawn(
      process.execPath,
      [
        piCliPath,
        "--mode",
        "rpc",
        "--no-session",
        "--system-prompt",
        systemPromptPath,
        "--model",
        "localmodels/test-qwen",
        "--extension",
        piMcpPath,
        "--tools",
        `read,${shellTool},edit,write,grep,find,ls,tool_search,mcp__*`,
      ],
      {
        cwd: root,
        env: {
          ...process.env,
          PI_CODING_AGENT_DIR: agentDir,
          LINGER_PI_MANAGED_MCP_CONFIG: mcpConfigPath,
          LINGER_PI_STRATA_PIN: JSON.stringify({
            name: "linger-meta",
            prefill_only: true,
            resident: "ram",
            anchor: "<!-- LINGER_STATIC_PREFIX_END -->",
          }),
        },
        stdio: ["pipe", "pipe", "pipe"],
      },
    );

    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (chunk: Buffer) => {
      stdout += chunk.toString("utf8");
    });
    child.stderr.on("data", (chunk: Buffer) => {
      stderr += chunk.toString("utf8");
    });

    const waitForLine = (
      predicate: (line: Record<string, unknown>) => boolean,
    ) =>
      new Promise<Record<string, unknown>>((resolve, reject) => {
        const timer = setTimeout(
          () =>
            reject(
              new Error(
                `Timed out waiting for RPC frame. stdout=${stdout} stderr=${stderr}`,
              ),
            ),
          15_000,
        );
        const check = () => {
          for (const raw of stdout.split("\n")) {
            if (!raw.trim()) continue;
            try {
              const parsed = JSON.parse(raw) as Record<string, unknown>;
              if (predicate(parsed)) {
                clearTimeout(timer);
                child.stdout.off("data", check);
                resolve(parsed);
                return;
              }
            } catch {
              // ignore partial line
            }
          }
        };
        child.stdout.on("data", check);
        check();
      });

    child.stdin.write(JSON.stringify({ id: "1", type: "get_state" }) + "\n");
    const stateResp = await waitForLine(
      (frame) => frame.type === "response" && frame.id === "1",
    );
    expect(stateResp.success).toBe(true);

    child.stdin.write(
      JSON.stringify({ id: "2", type: "prompt", message: "." }) + "\n",
    );
    const settled = await waitForLine(
      (frame) => frame.type === "agent_settled",
    );
    expect(settled.aborted).toBe(false);
    child.stdin.end();
    await new Promise<void>((resolve) => child.once("exit", () => resolve()));

    expect(computerMethods).toEqual([
      "initialize",
      "notifications/initialized",
      "tools/list",
    ]);
    expect(docsMethods).toEqual([
      "initialize",
      "notifications/initialized",
      "tools/list",
    ]);
    expect(llmRequests).toHaveLength(1);
    const [llmRequest] = llmRequests;
    if (!llmRequest) {
      throw new Error("Expected one LLM warm-up request");
    }
    expect(llmRequest.headers["x-bf-passthrough-extra-params"]).toBe("true");
    expect(llmRequest.body.strata_pin).toEqual({
      name: "linger-meta",
      prefill_only: true,
      resident: "ram",
      anchor: "<!-- LINGER_STATIC_PREFIX_END -->",
    });
    const systemContent = llmRequest.body.messages?.find(
      (m) => m.role === "system",
    )?.content;
    const systemMsg =
      typeof systemContent === "string"
        ? systemContent
        : JSON.stringify(systemContent ?? "");
    expect(systemMsg).not.toContain("computer (tool_search):");
    const toolNames = (llmRequest.body.tools ?? []).map(
      (tool) => tool.function?.name,
    );
    expect(toolNames).toEqual([
      "read",
      shellTool,
      "edit",
      "write",
      "grep",
      "find",
      "ls",
      "mcp__computer__ui_exec",
      "mcp__computer__ui_reset",
      "mcp__docs__lookup",
    ]);
  } finally {
    if (mcpServer) {
      await new Promise<void>((resolve) => mcpServer!.close(() => resolve()));
    }
    if (llmServer) {
      await new Promise<void>((resolve) => llmServer!.close(() => resolve()));
    }
    await rm(root, { recursive: true, force: true });
  }
}, 30_000);

it("exposes direct computer tools from turn 0 in real Pi RPC with identical tool declarations across turns and runs", async () => {
  const root = await mkdtemp(path.join(tmpdir(), "linger-pi-deferred-ui-"));
  const llmRequests: Array<{
    tools: string[];
    systemPrompt: string;
  }> = [];
  let mcpServer: Server | undefined;
  let llmServer: Server | undefined;
  try {
    mcpServer = createServer((request, response) => {
      void (async () => {
        if (request.method !== "POST") {
          response.writeHead(405);
          response.end();
          return;
        }
        const chunks: Buffer[] = [];
        for await (const chunk of request) chunks.push(Buffer.from(chunk));
        const message = JSON.parse(Buffer.concat(chunks).toString("utf8")) as {
          id?: number | string;
          method?: string;
        };
        if (message.method === "notifications/initialized") {
          response.writeHead(202);
          response.end();
          return;
        }
        const reply = (result: Record<string, unknown>) => {
          response.writeHead(200, { "content-type": "application/json" });
          response.end(
            JSON.stringify({ jsonrpc: "2.0", id: message.id, result }),
          );
        };
        if (message.method === "initialize") {
          reply({
            protocolVersion: "2025-03-26",
            capabilities: { tools: { listChanged: false } },
            serverInfo: { name: "linger-local-tools", version: "0.0.0-test" },
          });
          return;
        }
        if (message.method === "tools/list") {
          reply({
            tools: [
              {
                name: "ui_exec",
                description: "Execute UI automation script",
                inputSchema: {
                  type: "object",
                  properties: { code: { type: "string" } },
                  required: ["code"],
                },
              },
              {
                name: "ui_reset",
                description: "Reset UI automation state",
                inputSchema: { type: "object", properties: {} },
              },
            ],
          });
          return;
        }
        if (message.method === "tools/call") {
          reply({
            content: [{ type: "text", text: "calculator-ready" }],
          });
          return;
        }
        reply({
          isError: true,
          content: [{ type: "text", text: "unexpected call" }],
        });
      })();
    });
    await new Promise<void>((resolve) =>
      mcpServer!.listen(0, "127.0.0.1", resolve),
    );
    const mcpAddr = mcpServer.address();
    if (!mcpAddr || typeof mcpAddr === "string")
      throw new Error("MCP server did not bind TCP port");

    let turn = 0;
    llmServer = createServer((request, response) => {
      void (async () => {
        const chunks: Buffer[] = [];
        for await (const chunk of request) chunks.push(Buffer.from(chunk));
        const body = JSON.parse(Buffer.concat(chunks).toString("utf8")) as {
          messages?: Array<{ role?: string; content?: unknown }>;
          tools?: Array<{ function?: { name?: string } }>;
        };
        const sysContent = body.messages?.find(
          (m) => m.role === "system",
        )?.content;
        llmRequests.push({
          tools: (body.tools ?? []).map((t) => t.function?.name ?? ""),
          systemPrompt:
            typeof sysContent === "string"
              ? sysContent
              : JSON.stringify(sysContent ?? ""),
        });
        response.writeHead(200, {
          "content-type": "text/event-stream",
          "cache-control": "no-cache",
        });
        turn += 1;
        if (turn === 1) {
          response.end(
            `data: ${JSON.stringify({
              id: "chatcmpl-1",
              object: "chat.completion.chunk",
              choices: [
                {
                  index: 0,
                  delta: {
                    role: "assistant",
                    tool_calls: [
                      {
                        index: 0,
                        id: "call_ui_1",
                        type: "function",
                        function: {
                          name: "mcp__computer__ui_exec",
                          arguments: JSON.stringify({ code: "return 'ok';" }),
                        },
                      },
                    ],
                  },
                },
              ],
            })}\n\ndata: ${JSON.stringify({
              id: "chatcmpl-1",
              object: "chat.completion.chunk",
              choices: [{ index: 0, delta: {}, finish_reason: "tool_calls" }],
              usage: {
                prompt_tokens: 10,
                completion_tokens: 5,
                total_tokens: 15,
              },
            })}\n\ndata: [DONE]\n\n`,
          );
          return;
        }
        response.end(
          `data: ${JSON.stringify({
            id: "chatcmpl-2",
            object: "chat.completion.chunk",
            choices: [
              {
                index: 0,
                delta: { role: "assistant", content: "Calculator ready." },
              },
            ],
          })}\n\ndata: ${JSON.stringify({
            id: "chatcmpl-2",
            object: "chat.completion.chunk",
            choices: [{ index: 0, delta: {}, finish_reason: "stop" }],
            usage: {
              prompt_tokens: 20,
              prompt_tokens_details: { cached_tokens: 19 },
              completion_tokens: 5,
              total_tokens: 25,
            },
          })}\n\ndata: [DONE]\n\n`,
        );
      })();
    });
    await new Promise<void>((resolve) =>
      llmServer!.listen(0, "127.0.0.1", resolve),
    );
    const llmAddr = llmServer.address();
    if (!llmAddr || typeof llmAddr === "string")
      throw new Error("LLM server did not bind TCP port");

    const agentDir = path.join(root, "agent");
    await mkdir(agentDir, { recursive: true });
    await writeFile(
      path.join(agentDir, "models.json"),
      JSON.stringify({
        providers: {
          localmodels: {
            baseUrl: `http://127.0.0.1:${llmAddr.port}/v1`,
            api: "openai-completions",
            apiKey: "test-key",
            models: [{ id: "test-qwen" }],
          },
        },
      }),
      { mode: 0o600 },
    );

    const mcpConfigPath = path.join(root, "linger-mcp.json");
    await writeFile(
      mcpConfigPath,
      JSON.stringify({
        mcpServers: {
          computer: {
            type: "http",
            url: `http://127.0.0.1:${mcpAddr.port}/mcp/computer`,
          },
        },
      }),
      { mode: 0o600 },
    );
    const systemPromptPath = path.join(root, "prompt.md");
    await writeFile(systemPromptPath, "Base prompt", { mode: 0o600 });

    const piCliPath = fileURLToPath(
      new URL(
        "../node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js",
        import.meta.url,
      ),
    );
    const piMcpPath = fileURLToPath(
      new URL("../tools/pi-mcp.mjs", import.meta.url),
    );
    const shellTool = process.platform === "win32" ? "powershell" : "bash";

    const { spawn } = await import("node:child_process");
    const child = spawn(
      process.execPath,
      [
        piCliPath,
        "--mode",
        "rpc",
        "--no-session",
        "--system-prompt",
        systemPromptPath,
        "--model",
        "localmodels/test-qwen",
        "--extension",
        piMcpPath,
        "--tools",
        `read,${shellTool},edit,write,grep,find,ls,tool_search,mcp__*`,
      ],
      {
        cwd: root,
        env: {
          ...process.env,
          PI_CODING_AGENT_DIR: agentDir,
          LINGER_PI_MANAGED_MCP_CONFIG: mcpConfigPath,
        },
        stdio: ["pipe", "pipe", "pipe"],
      },
    );

    let stdout = "";
    let stderr = "";
    const answeredReviews = new Set<string>();
    child.stdout.on("data", (chunk: Buffer) => {
      stdout += chunk.toString("utf8");
      for (const raw of stdout.split("\n")) {
        if (!raw.trim()) continue;
        try {
          const parsed = JSON.parse(raw) as Record<string, unknown>;
          if (
            parsed.type === "extension_ui_request" &&
            parsed.method === "input" &&
            parsed.title === "linger.permission_review" &&
            typeof parsed.id === "string" &&
            !answeredReviews.has(parsed.id)
          ) {
            answeredReviews.add(parsed.id);
            child.stdin.write(
              JSON.stringify({
                type: "extension_ui_response",
                id: parsed.id,
                value: JSON.stringify({ allow: true }),
              }) + "\n",
            );
          }
        } catch {
          // ignore partial line
        }
      }
    });
    child.stderr.on("data", (chunk: Buffer) => {
      stderr += chunk.toString("utf8");
    });

    let settledCount = 0;
    const waitForNextSettled = () => {
      const target = settledCount + 1;
      return new Promise<Record<string, unknown>>((resolve, reject) => {
        const timer = setTimeout(
          () =>
            reject(
              new Error(
                `Timed out waiting for agent_settled #${target}. stdout=${stdout} stderr=${stderr}`,
              ),
            ),
          15_000,
        );
        const check = () => {
          let seen = 0;
          for (const raw of stdout.split("\n")) {
            if (!raw.trim()) continue;
            try {
              const parsed = JSON.parse(raw) as Record<string, unknown>;
              if (parsed.type === "agent_settled") {
                seen += 1;
                if (seen >= target) {
                  settledCount = seen;
                  clearTimeout(timer);
                  child.stdout.off("data", check);
                  resolve(parsed);
                  return;
                }
              }
            } catch {
              // ignore partial line
            }
          }
        };
        child.stdout.on("data", check);
        check();
      });
    };

    child.stdin.write(
      JSON.stringify({ id: "1", type: "prompt", message: "Open Calculator" }) +
        "\n",
    );
    const settled1 = await waitForNextSettled();
    expect(settled1.aborted).toBe(false);

    // A second prompt on the same resident Pi process (without calling
    // /linger-sync-mcp) must keep sorted direct computer tools byte-identical.
    child.stdin.write(
      JSON.stringify({ id: "2", type: "prompt", message: "Summarize text" }) +
        "\n",
    );
    const settled2 = await waitForNextSettled();
    expect(settled2.aborted).toBe(false);

    child.stdin.end();
    await new Promise<void>((resolve) => child.once("exit", () => resolve()));

    expect(llmRequests).toHaveLength(3);
    const expectedTools = [
      "read",
      shellTool,
      "edit",
      "write",
      "grep",
      "find",
      "ls",
      "mcp__computer__ui_exec",
      "mcp__computer__ui_reset",
    ];
    expect(llmRequests[0]!.tools).toEqual(expectedTools);
    expect(llmRequests[0]!.systemPrompt).not.toContain(
      "computer (tool_search):",
    );
    expect(llmRequests[1]!.tools).toEqual(expectedTools);
    expect(llmRequests[2]!.tools).toEqual(expectedTools);

    const kvStatuses = stdout
      .split("\n")
      .filter((line) => line.trim().length > 0)
      .flatMap((line) => {
        try {
          const frame = JSON.parse(line) as Record<string, unknown>;
          if (
            frame.type === "extension_ui_request" &&
            frame.method === "setStatus" &&
            frame.statusKey === "linger.kv_cache" &&
            typeof frame.statusText === "string"
          ) {
            return [JSON.parse(frame.statusText) as Record<string, unknown>];
          }
        } catch {
          // ignore non-JSON line
        }
        return [];
      });
    expect(kvStatuses).toEqual([
      expect.objectContaining({
        turnIndex: 0,
        provider: "localmodels",
        model: "test-qwen",
        strataPinActive: false,
        promptTokens: 10,
        kvHitRatio: 0,
        deferredToolsLoaded: false,
      }),
      expect.objectContaining({
        turnIndex: 1,
        provider: "localmodels",
        model: "test-qwen",
        strataPinActive: false,
        promptTokens: 20,
        cacheReadTokens: 19,
        kvHitRatio: 0.95,
        deferredToolsLoaded: false,
      }),
      expect.objectContaining({
        turnIndex: 0,
        provider: "localmodels",
        model: "test-qwen",
        strataPinActive: false,
        promptTokens: 20,
        cacheReadTokens: 19,
        kvHitRatio: 0.95,
        deferredToolsLoaded: false,
      }),
    ]);
  } finally {
    if (mcpServer) {
      await new Promise<void>((resolve) => mcpServer!.close(() => resolve()));
    }
    if (llmServer) {
      await new Promise<void>((resolve) => llmServer!.close(() => resolve()));
    }
    await rm(root, { recursive: true, force: true });
  }
}, 30_000);

it("extracts request max tokens and emits non-mutating provider request telemetry", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const {
    PROVIDER_REQUEST_STATUS_KEY,
    extractRequestMaxTokens,
    registerProviderRequestTelemetry,
  } = (await import(entry)) as {
    PROVIDER_REQUEST_STATUS_KEY: string;
    extractRequestMaxTokens: (payload: unknown) => number | undefined;
    registerProviderRequestTelemetry: (pi: unknown) => boolean;
  };

  expect(PROVIDER_REQUEST_STATUS_KEY).toBe("linger.provider_request");
  expect(extractRequestMaxTokens({ max_completion_tokens: 1024 })).toBe(1024);
  expect(extractRequestMaxTokens({ max_tokens: 2048 })).toBe(2048);
  expect(extractRequestMaxTokens({ max_output_tokens: 4096 })).toBe(4096);
  expect(extractRequestMaxTokens({ maxTokens: 512 })).toBe(512);
  expect(
    extractRequestMaxTokens({ generationConfig: { maxOutputTokens: 768 } }),
  ).toBe(768);
  expect(extractRequestMaxTokens({ inferenceConfig: { maxTokens: 320 } })).toBe(
    320,
  );
  expect(
    extractRequestMaxTokens({
      max_completion_tokens: 0,
      max_tokens: -10,
      max_output_tokens: 1.5,
      maxTokens: "4096",
      generationConfig: { maxOutputTokens: Number.NaN },
      inferenceConfig: { maxTokens: Number.POSITIVE_INFINITY },
    }),
  ).toBeUndefined();
  expect(extractRequestMaxTokens(undefined)).toBeUndefined();
  expect(extractRequestMaxTokens(null)).toBeUndefined();
  expect(extractRequestMaxTokens({})).toBeUndefined();

  expect(registerProviderRequestTelemetry({})).toBe(false);

  const handlers = new Map<string, (event: unknown, ctx: unknown) => unknown>();
  const fakePi = {
    on: (event: string, handler: (event: unknown, ctx: unknown) => unknown) => {
      handlers.set(event, handler);
    },
  };
  expect(registerProviderRequestTelemetry(fakePi)).toBe(true);
  const handler = handlers.get("before_provider_request");
  expect(handler).toBeTypeOf("function");

  const statuses: Array<{ key: string; text: string }> = [];
  const payload = {
    max_tokens: 1,
    messages: [{ role: "user", content: "hi" }],
  };
  const snapshot = structuredClone(payload);
  const returned = handler!(
    { type: "before_provider_request", payload },
    {
      model: { maxTokens: 8192, contextWindow: 16384 },
      ui: {
        setStatus: (key: string, text: string) => {
          statuses.push({ key, text });
        },
      },
    },
  );
  expect(returned).toBeUndefined();
  expect(payload).toEqual(snapshot);
  expect(statuses).toEqual([
    {
      key: PROVIDER_REQUEST_STATUS_KEY,
      text: JSON.stringify({
        requestMaxTokens: 1,
        modelMaxTokens: 8192,
        contextWindow: 16384,
      }),
    },
  ]);

  statuses.length = 0;
  expect(
    handler!(
      { type: "before_provider_request", payload: {} },
      {
        model: { maxTokens: 0, contextWindow: -1 },
        ui: {
          setStatus: (key: string, text: string) => {
            statuses.push({ key, text });
          },
        },
      },
    ),
  ).toBeUndefined();
  expect(statuses).toEqual([{ key: PROVIDER_REQUEST_STATUS_KEY, text: "{}" }]);
});

it("emits non-mutating per-turn KV prefix telemetry across Turn 0, Turn 1 deferred tool load, Turn 2+, and strata_pin", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const mod = (await import(entry)) as Record<string, unknown>;
  expect("classifyProviderEngine" in mod).toBe(false);

  const {
    KV_CACHE_STATUS_KEY,
    hasLoadedDeferredMcpTools,
    summarizeTurnKvUsage,
    registerKvCacheTelemetry,
  } = mod as {
    KV_CACHE_STATUS_KEY: string;
    hasLoadedDeferredMcpTools: (pi: unknown) => boolean;
    summarizeTurnKvUsage: (
      usage: unknown,
      streamTimings?: unknown,
    ) =>
      | {
          inputTokens: number;
          cacheReadTokens: number;
          cacheWriteTokens: number;
          promptTokens: number;
          outputTokens: number;
          kvHitRatio: number;
        }
      | undefined;
    registerKvCacheTelemetry: (
      pi: unknown,
      options?: Record<string, unknown>,
    ) => boolean;
  };

  expect(KV_CACHE_STATUS_KEY).toBe("linger.kv_cache");

  // Pi subtracts cacheRead and cacheWrite from raw prompt_tokens when setting usage.input.
  expect(
    summarizeTurnKvUsage({
      input: 400,
      cacheRead: 1600,
      cacheWrite: 0,
      output: 32,
    }),
  ).toEqual({
    inputTokens: 400,
    cacheReadTokens: 1600,
    cacheWriteTokens: 0,
    promptTokens: 2000,
    outputTokens: 32,
    kvHitRatio: 0.8,
  });
  expect(
    summarizeTurnKvUsage({
      input: 0,
      cacheRead: 1500,
      cacheWrite: 500,
      output: 18,
    }),
  ).toEqual({
    inputTokens: 0,
    cacheReadTokens: 1500,
    cacheWriteTokens: 500,
    promptTokens: 2000,
    outputTokens: 18,
    kvHitRatio: 0.75,
  });
  // llama.cpp SSE timings.cache_n / timings.prompt_n fallback when cached_tokens is omitted.
  expect(
    summarizeTurnKvUsage(
      { input: 8000, output: 120, cacheRead: 0, cacheWrite: 0 },
      { cache_n: 7200, prompt_n: 800 },
    ),
  ).toEqual({
    inputTokens: 800,
    cacheReadTokens: 7200,
    cacheWriteTokens: 0,
    promptTokens: 8000,
    outputTokens: 120,
    kvHitRatio: 0.9,
  });
  expect(summarizeTurnKvUsage(undefined)).toBeUndefined();
  expect(
    summarizeTurnKvUsage({
      input: 0,
      output: 0,
      cacheRead: 0,
      cacheWrite: 0,
    }),
  ).toBeUndefined();
  expect(
    summarizeTurnKvUsage(
      { input: 0, output: 15, cacheRead: 0, cacheWrite: 0 },
      { cache_n: 0, prompt_n: 0 },
    ),
  ).toBeUndefined();

  expect(registerKvCacheTelemetry({})).toBe(false);

  let activeTools = ["bash", "read", "tool_search"];
  const allTools = [
    { name: "bash" },
    { name: "read" },
    { name: "tool_search", exposure: "model-only" },
    { name: "mcp__teamhub__ping", exposure: "direct" },
    // Sanitized/hyphenated server & tool names without reverse-lookup into mcp.json:
    { name: "mcp__my_server__ui_exec", exposure: "deferred" },
    {
      definition: {
        name: "mcp__my_server__code_eval",
        exposure: "codemode",
      },
    },
  ];
  const handlers = new Map<string, (event: unknown, ctx: unknown) => unknown>();
  const fakePi = {
    on: (event: string, handler: (event: unknown, ctx: unknown) => unknown) => {
      handlers.set(event, handler);
    },
    getActiveTools: () => activeTools,
    getAllTools: () => allTools,
  };

  expect(hasLoadedDeferredMcpTools(fakePi)).toBe(false);
  activeTools = ["bash", "mcp__teamhub__ping", "read", "tool_search"];
  expect(hasLoadedDeferredMcpTools(fakePi)).toBe(false);
  activeTools = ["bash", "mcp__my_server__ui_exec", "read", "tool_search"];
  expect(hasLoadedDeferredMcpTools(fakePi)).toBe(true);
  activeTools = ["bash", "mcp__my_server__code_eval", "read", "tool_search"];
  expect(hasLoadedDeferredMcpTools(fakePi)).toBe(true);

  activeTools = ["bash", "read", "tool_search"];
  expect(registerKvCacheTelemetry(fakePi)).toBe(true);

  const statuses: Array<{ key: string; text: string }> = [];
  const llamaCtx = {
    model: {
      provider: "localmodels-lib-inkling-2-mini-ud-q4-k-m",
      id: "Inkling-2-Mini-UD-Q4_K_M",
      baseUrl: "http://127.0.0.1:18100/v1",
      api: "openai-completions",
    },
    ui: {
      setStatus: (key: string, text: string) => {
        statuses.push({ key, text });
      },
    },
  };

  handlers.get("agent_start")!({ type: "agent_start" }, llamaCtx);

  // Pre-response error / aborted assistant messages carry zeroed usage from @earendil-works/pi-ai
  // and must never emit bogus 0% KV telemetry.
  handlers.get("turn_start")!({ type: "turn_start", turnIndex: 0 }, llamaCtx);
  handlers.get("before_provider_request")!(
    { type: "before_provider_request", payload: {} },
    llamaCtx,
  );
  handlers.get("message_end")!(
    {
      type: "message_end",
      message: {
        role: "assistant",
        provider: "localmodels-lib-inkling-2-mini-ud-q4-k-m",
        model: "Inkling-2-Mini-UD-Q4_K_M",
        stopReason: "error",
        usage: { input: 0, cacheRead: 0, cacheWrite: 0, output: 0 },
      },
    },
    llamaCtx,
  );
  handlers.get("message_end")!(
    {
      type: "message_end",
      message: {
        role: "assistant",
        provider: "localmodels-lib-inkling-2-mini-ud-q4-k-m",
        model: "Inkling-2-Mini-UD-Q4_K_M",
        stopReason: "aborted",
        usage: { input: 0, cacheRead: 0, cacheWrite: 0, output: 0 },
      },
    },
    llamaCtx,
  );
  expect(statuses).toEqual([]);

  // Turn 0: deferred tools unloaded, cold KV cache.
  handlers.get("turn_start")!({ type: "turn_start", turnIndex: 0 }, llamaCtx);
  const turn0Payload = {
    messages: [{ role: "user", content: "Open browser" }],
  };
  const turn0Snapshot = structuredClone(turn0Payload);
  expect(
    handlers.get("before_provider_request")!(
      { type: "before_provider_request", payload: turn0Payload },
      llamaCtx,
    ),
  ).toBeUndefined();
  expect(turn0Payload).toEqual(turn0Snapshot);

  const turn0Message = {
    role: "assistant",
    provider: "localmodels-lib-inkling-2-mini-ud-q4-k-m",
    model: "Inkling-2-Mini-UD-Q4_K_M",
    usage: { input: 2048, cacheRead: 0, cacheWrite: 0, output: 28 },
  };
  const turn0MsgSnapshot = structuredClone(turn0Message);
  expect(
    handlers.get("message_end")!(
      { type: "message_end", message: turn0Message },
      llamaCtx,
    ),
  ).toBeUndefined();
  expect(turn0Message).toEqual(turn0MsgSnapshot);

  // Turn 1: tool_search loaded sanitized deferred tool mcp__my_server__ui_exec.
  activeTools = ["bash", "mcp__my_server__ui_exec", "read", "tool_search"];
  handlers.get("turn_start")!({ type: "turn_start", turnIndex: 1 }, llamaCtx);
  handlers.get("before_provider_request")!(
    { type: "before_provider_request", payload: {} },
    llamaCtx,
  );
  handlers.get("message_end")!(
    {
      type: "message_end",
      message: {
        role: "assistant",
        provider: "localmodels-lib-inkling-2-mini-ud-q4-k-m",
        model: "Inkling-2-Mini-UD-Q4_K_M",
        usage: { input: 512, cacheRead: 2048, cacheWrite: 0, output: 44 },
      },
    },
    llamaCtx,
  );

  // Turn 2: steady-state post-tool_search prefix reuse, including mid-stream
  // CacheWarmer interleaving (ignored while assistantStreaming) and llama.cpp
  // SSE timings.cache_n fallback when usage.cacheRead is 0.
  handlers.get("turn_start")!({ type: "turn_start", turnIndex: 2 }, llamaCtx);
  handlers.get("before_provider_request")!(
    { type: "before_provider_request", payload: {} },
    llamaCtx,
  );
  handlers.get("message_start")!(
    { type: "message_start", message: { role: "assistant" } },
    llamaCtx,
  );
  // Mid-stream background CacheWarmer request must not overwrite pendingRequest.
  activeTools = ["bash", "read", "tool_search"];
  handlers.get("before_provider_request")!(
    { type: "before_provider_request", payload: {} },
    {
      model: {
        provider: "anthropic",
        id: "claude-haiku-4-5",
        baseUrl: "https://api.anthropic.com",
        api: "anthropic-messages",
      },
      ui: llamaCtx.ui,
    },
  );
  expect(
    handlers.get("provider_stream_event")!(
      {
        type: "provider_stream_event",
        provider: "localmodels-lib-inkling-2-mini-ud-q4-k-m",
        api: "openai-completions",
        model: "Inkling-2-Mini-UD-Q4_K_M",
        data: { timings: { cache_n: 7200, prompt_n: 800 } },
      },
      llamaCtx,
    ),
  ).toBeUndefined();
  handlers.get("message_end")!(
    {
      type: "message_end",
      message: {
        role: "assistant",
        provider: "localmodels-lib-inkling-2-mini-ud-q4-k-m",
        model: "Inkling-2-Mini-UD-Q4_K_M",
        usage: { input: 8000, cacheRead: 0, cacheWrite: 0, output: 120 },
      },
    },
    llamaCtx,
  );

  // New Run with strata_pin on payload marks strataPinActive: true and resets Turn 0.
  activeTools = ["bash", "read", "tool_search"];
  handlers.get("agent_start")!({ type: "agent_start" }, llamaCtx);
  handlers.get("turn_start")!({ type: "turn_start", turnIndex: 0 }, llamaCtx);
  handlers.get("before_provider_request")!(
    {
      type: "before_provider_request",
      payload: { strata_pin: { name: "linger-meta", prefill_only: false } },
    },
    llamaCtx,
  );
  handlers.get("message_end")!(
    {
      type: "message_end",
      message: {
        role: "assistant",
        provider: "localmodels",
        model: "Inkling-2-Mini-GSQ",
        usage: { input: 100, cacheRead: 1900, cacheWrite: 0, output: 20 },
      },
    },
    llamaCtx,
  );

  expect(statuses.map((entry) => entry.key)).toEqual([
    KV_CACHE_STATUS_KEY,
    KV_CACHE_STATUS_KEY,
    KV_CACHE_STATUS_KEY,
    KV_CACHE_STATUS_KEY,
  ]);
  expect(statuses.map((entry) => JSON.parse(entry.text))).toEqual([
    {
      turnIndex: 0,
      provider: "localmodels-lib-inkling-2-mini-ud-q4-k-m",
      model: "Inkling-2-Mini-UD-Q4_K_M",
      strataPinActive: false,
      inputTokens: 2048,
      cacheReadTokens: 0,
      cacheWriteTokens: 0,
      promptTokens: 2048,
      outputTokens: 28,
      kvHitRatio: 0,
      deferredToolsLoaded: false,
    },
    {
      turnIndex: 1,
      provider: "localmodels-lib-inkling-2-mini-ud-q4-k-m",
      model: "Inkling-2-Mini-UD-Q4_K_M",
      strataPinActive: false,
      inputTokens: 512,
      cacheReadTokens: 2048,
      cacheWriteTokens: 0,
      promptTokens: 2560,
      outputTokens: 44,
      kvHitRatio: 0.8,
      deferredToolsLoaded: true,
    },
    {
      turnIndex: 2,
      provider: "localmodels-lib-inkling-2-mini-ud-q4-k-m",
      model: "Inkling-2-Mini-UD-Q4_K_M",
      strataPinActive: false,
      inputTokens: 800,
      cacheReadTokens: 7200,
      cacheWriteTokens: 0,
      promptTokens: 8000,
      outputTokens: 120,
      kvHitRatio: 0.9,
      deferredToolsLoaded: true,
    },
    {
      turnIndex: 0,
      provider: "localmodels",
      model: "Inkling-2-Mini-GSQ",
      strataPinActive: true,
      inputTokens: 100,
      cacheReadTokens: 1900,
      cacheWriteTokens: 0,
      promptTokens: 2000,
      outputTokens: 20,
      kvHitRatio: 0.95,
      deferredToolsLoaded: false,
    },
  ]);
});

it("evaluates 3-tier compaction admission and UTF-8 token estimates without mutating inputs", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const {
    clipCompactionPreparation,
    compactionBufferTokens,
    estimateCompactionTokens,
    estimateUtf8Tokens,
    evaluateCompactionAdmission,
  } = (await import(entry)) as {
    clipCompactionPreparation: (
      preparation: unknown,
      level: number,
      targetTokens: number,
      customInstructions?: string,
    ) => {
      messagesToSummarize: Array<{
        role: string;
        content: Array<{ type: string; text?: string; arguments?: unknown }>;
      }>;
    } | null;
    compactionBufferTokens: (contextWindow: number) => number;
    estimateCompactionTokens: (
      preparation: unknown,
      customInstructions?: string,
    ) => {
      maxRequestTokens: number;
      historyTokens: number;
      turnPrefixTokens: number;
    };
    estimateUtf8Tokens: (text: string) => number;
    evaluateCompactionAdmission: (
      preparation: unknown,
      contextWindow: number,
      customInstructions?: string,
    ) => {
      executable: boolean;
      tier: number;
      preparation?: {
        messagesToSummarize: Array<{
          role: string;
          content: Array<{ type: string; text?: string; arguments?: unknown }>;
        }>;
      };
      estimatedTokens: number;
      clippedTokens?: number;
      contextWindow: number;
      safeLimit: number;
    };
  };

  expect(estimateUtf8Tokens("")).toBe(0);
  expect(estimateUtf8Tokens("abcd")).toBe(1);
  // Three-byte UTF-8 non-ASCII characters (U+3042) avoid CJK undercounting.
  expect(estimateUtf8Tokens("\u3042".repeat(4))).toBe(3);

  expect(compactionBufferTokens(0)).toBe(0);
  const buffer64k = compactionBufferTokens(65536);
  expect(buffer64k).toBe(13926);

  const safePrep = {
    firstKeptEntryId: "entry-kept",
    messagesToSummarize: [
      { role: "user", content: [{ type: "text", text: "Hello world" }] },
      {
        role: "assistant",
        content: [{ type: "text", text: "Checking workspace" }],
      },
    ],
    turnPrefixMessages: [],
    isSplitTurn: false,
    tokensBefore: 4000,
    fileOps: { read: new Set<string>(), edited: new Set<string>() },
  };
  const safeEst = estimateCompactionTokens(safePrep);
  expect(safeEst.historyTokens).toBeGreaterThan(900);
  expect(safeEst.turnPrefixTokens).toBe(0);

  // Tier 3: comfortably within contextWindow - buffer.
  const tier3 = evaluateCompactionAdmission(safePrep, 65536);
  expect(tier3.executable).toBe(true);
  expect(tier3.tier).toBe(3);
  expect(tier3.preparation).toBe(safePrep);

  // Tier 2.2: slightly over safeLimit because of oversized toolCall args,
  // then fits under safeLimit after non-mutating soft clip.
  const oversizedArg = "x".repeat(42_000);
  const softClippablePrep = {
    firstKeptEntryId: "entry-kept",
    messagesToSummarize: [
      { role: "user", content: [{ type: "text", text: "Run check" }] },
      {
        role: "assistant",
        content: [
          {
            type: "toolCall",
            id: "call-1",
            name: "bash",
            arguments: { command: oversizedArg },
          },
        ],
      },
      {
        role: "toolResult",
        toolCallId: "call-1",
        content: [{ type: "text", text: "y".repeat(6000) }],
      },
    ],
    turnPrefixMessages: [],
    isSplitTurn: false,
    tokensBefore: 16_000,
    fileOps: { read: new Set<string>(), edited: new Set<string>() },
  };
  const tier2Soft = evaluateCompactionAdmission(softClippablePrep, 16384);
  expect(tier2Soft.executable).toBe(true);
  expect(tier2Soft.tier).toBe(2);
  expect(tier2Soft.clippedTokens).toBeUndefined();
  expect(tier2Soft.estimatedTokens).toBeLessThanOrEqual(tier2Soft.safeLimit);
  // Original preparation and messages must not be mutated.
  expect(
    (
      softClippablePrep.messagesToSummarize[1]!.content[0] as {
        arguments: { command: string };
      }
    ).arguments.command.length,
  ).toBe(42_000);
  expect(
    (
      tier2Soft.preparation!.messagesToSummarize[1]!.content[0] as {
        arguments: { command: string };
      }
    ).arguments.command.length,
  ).toBeLessThan(2000);

  // Level-1 clipping uses binary search to drop the exact minimal oldest prefix.
  const manyMessages = Array.from({ length: 40 }, (_, idx) => ({
    role: idx % 2 === 0 ? "user" : "assistant",
    content: [{ type: "text", text: `msg-${idx} ` + "x".repeat(400) }],
  }));
  const clippedPrefix = clipCompactionPreparation(
    { ...safePrep, messagesToSummarize: manyMessages },
    1,
    2200,
  );
  expect(clippedPrefix).not.toBeNull();
  expect(
    estimateCompactionTokens(clippedPrefix!).historyTokens,
  ).toBeLessThanOrEqual(2200);
  const droppedCount = 40 - clippedPrefix!.messagesToSummarize.length;
  expect(droppedCount).toBeGreaterThan(0);
  expect(clippedPrefix!.messagesToSummarize[0]).toMatchObject({
    role: manyMessages[droppedCount]!.role,
    content: manyMessages[droppedCount]!.content,
  });
  expect(
    estimateCompactionTokens({
      ...safePrep,
      messagesToSummarize: manyMessages.slice(droppedCount - 1),
    }).historyTokens,
  ).toBeGreaterThan(2200);

  // Single message that cannot fit under targetTokens returns null.
  expect(
    clipCompactionPreparation(
      {
        ...safePrep,
        messagesToSummarize: [
          { role: "user", content: [{ type: "text", text: "y".repeat(2000) }] },
        ],
      },
      1,
      950,
    ),
  ).toBeNull();

  // Tier 2.1: falls between safeLimit and contextWindow, still > safeLimit after soft clip.
  const unclippableTier2Messages = Array.from({ length: 16 }, (_, idx) => ({
    role: idx % 2 === 0 ? "user" : "assistant",
    content: [{ type: "text", text: `turn-${idx} ` + "a".repeat(2900) }],
  }));
  const tier2Unfit = evaluateCompactionAdmission(
    {
      ...safePrep,
      messagesToSummarize: unclippableTier2Messages,
    },
    16384,
  );
  expect(tier2Unfit.executable).toBe(false);
  expect(tier2Unfit.tier).toBe(2);
  expect(tier2Unfit.clippedTokens).toBeGreaterThan(tier2Unfit.safeLimit);

  // Tier 1: exceeds full contextWindow directly -> unexecutable before calling model.
  const hugeMessages = Array.from({ length: 24 }, (_, idx) => ({
    role: "user",
    content: [{ type: "text", text: `msg-${idx} ` + "z".repeat(3500) }],
  }));
  const tier1 = evaluateCompactionAdmission(
    { ...safePrep, messagesToSummarize: hugeMessages },
    16384,
  );
  expect(tier1.executable).toBe(false);
  expect(tier1.tier).toBe(1);
});

it("gives an automatic Pi compaction the keep requirements an idle compaction gets", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const {
    AUTO_COMPACTION_KEEP_INSTRUCTIONS,
    autoCompactionInstructions,
    registerCompactionGuard,
  } = (await import(entry)) as {
    AUTO_COMPACTION_KEEP_INSTRUCTIONS: string;
    autoCompactionInstructions: (customInstructions?: unknown) => string;
    registerCompactionGuard: (
      pi: unknown,
      options?: {
        compactFn?: (...args: unknown[]) => Promise<unknown>;
        retryDelayMs?: number;
      },
    ) => boolean;
  };

  expect(AUTO_COMPACTION_KEEP_INSTRUCTIONS).toContain(
    "the latest human requests verbatim",
  );
  expect(autoCompactionInstructions(undefined)).toBe(
    AUTO_COMPACTION_KEEP_INSTRUCTIONS,
  );
  expect(autoCompactionInstructions("  \n")).toBe(
    AUTO_COMPACTION_KEEP_INSTRUCTIONS,
  );
  expect(autoCompactionInstructions("Keep the open pull request.")).toBe(
    "Keep the open pull request.",
  );

  const handlers = new Map<string, (event: unknown, ctx: unknown) => unknown>();
  const seenInstructions: unknown[] = [];
  expect(
    registerCompactionGuard(
      {
        on: (
          event: string,
          handler: (event: unknown, ctx: unknown) => unknown,
        ) => {
          handlers.set(event, handler);
        },
      },
      {
        retryDelayMs: 0,
        compactFn: async (_prep, _model, _key, _headers, instructions) => {
          seenInstructions.push(instructions);
          return {
            summary: "summary",
            firstKeptEntryId: "entry-kept",
            tokensBefore: 2000,
            details: { readFiles: [], modifiedFiles: [] },
          };
        },
      },
    ),
  ).toBe(true);
  const beforeCompact = handlers.get("session_before_compact")!;
  const preparation = {
    firstKeptEntryId: "entry-kept",
    messagesToSummarize: [
      { role: "user", content: [{ type: "text", text: "Fix the login bug" }] },
      { role: "assistant", content: [{ type: "text", text: "Looking." }] },
    ],
    turnPrefixMessages: [],
    isSplitTurn: false,
    tokensBefore: 2000,
    fileOps: {
      read: new Set<string>(),
      written: new Set<string>(),
      edited: new Set<string>(),
    },
  };
  const ctx = {
    model: { contextWindow: 65536 },
    thinkingLevel: "off",
    modelRegistry: { streamSimple: () => undefined },
    ui: { setStatus: () => undefined },
    abort: () => undefined,
  };

  // Pi sends no instructions when it compacts on its own.
  for (const reason of ["threshold", "overflow"]) {
    await expect(
      beforeCompact({ reason, preparation }, ctx),
    ).resolves.toMatchObject({ compaction: { summary: "summary" } });
  }
  expect(seenInstructions).toEqual([
    AUTO_COMPACTION_KEEP_INSTRUCTIONS,
    AUTO_COMPACTION_KEEP_INSTRUCTIONS,
  ]);

  // Instructions the event does carry are used as they are.
  seenInstructions.length = 0;
  await beforeCompact(
    {
      reason: "threshold",
      preparation,
      customInstructions: "Keep the open pull request.",
    },
    ctx,
  );
  expect(seenInstructions).toEqual(["Keep the open pull request."]);

  // A manual compaction stays on Pi's own path with the caller's instructions.
  seenInstructions.length = 0;
  await expect(
    beforeCompact({ reason: "manual", preparation }, ctx),
  ).resolves.toBeUndefined();
  expect(seenInstructions).toEqual([]);

  // With Pi's own summarizer, the requirements reach the model in the request.
  const piHandlers = new Map<
    string,
    (event: unknown, ctx: unknown) => unknown
  >();
  registerCompactionGuard(
    {
      on: (
        event: string,
        handler: (event: unknown, ctx: unknown) => unknown,
      ) => {
        piHandlers.set(event, handler);
      },
    },
    { retryDelayMs: 0 },
  );
  const prompts: string[] = [];
  const result = await piHandlers.get("session_before_compact")!(
    { reason: "threshold", preparation },
    {
      ...ctx,
      model: { contextWindow: 65536, maxTokens: 4096, api: "test", id: "m" },
      modelRegistry: {
        streamSimple: (_model: unknown, context: unknown) => {
          prompts.push(JSON.stringify(context));
          const message = {
            role: "assistant",
            stopReason: "stop",
            content: [{ type: "text", text: "## Goal\nFix the login bug" }],
            usage: { input: 1, output: 1, cacheRead: 0, cacheWrite: 0 },
          };
          return {
            [Symbol.asyncIterator]: async function* () {},
            result: async () => message,
          };
        },
      },
    },
  );
  expect(result).toMatchObject({
    compaction: { firstKeptEntryId: "entry-kept" },
  });
  expect(prompts).toHaveLength(1);
  expect(prompts[0]).toContain("Fix the login bug");
  expect(prompts[0]).toContain(
    JSON.stringify(
      `Additional focus: ${AUTO_COMPACTION_KEEP_INSTRUCTIONS}`,
    ).slice(1, -1),
  );
});

it("runs bounded 2-attempt compaction loop and registers fail-fast session_before_compact guard", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const {
    COMPACTION_FAILURE_STATUS_KEY,
    carryManagedCompactionFileOps,
    classifyCompactionError,
    parseRetryAfterHeaderMs,
    registerCompactionGuard,
    resolveCompactionRequestTimeoutMs,
    runGuardedCompaction,
  } = (await import(entry)) as {
    COMPACTION_FAILURE_STATUS_KEY: string;
    carryManagedCompactionFileOps: (
      preparation: unknown,
      branchEntries: unknown,
    ) => {
      fileOps?: {
        read: Set<string>;
        written: Set<string>;
        edited: Set<string>;
      };
    };
    classifyCompactionError: (
      response?: unknown,
      error?: unknown,
      signal?: AbortSignal,
      streamError?: unknown,
      context?: {
        contextWindow?: number;
        modelMaxTokens?: number;
        requestMaxTokens?: number;
        transportError?: unknown;
        httpStatus?: number;
      },
    ) => { kind: string };
    parseRetryAfterHeaderMs: (
      headers: Headers | undefined,
    ) => number | undefined;
    registerCompactionGuard: (
      pi: unknown,
      options?: {
        compactFn?: (...args: unknown[]) => Promise<unknown>;
        sleepFn?: (ms: number, signal?: AbortSignal) => Promise<void>;
        retryDelayMs?: number;
      },
    ) => boolean;
    resolveCompactionRequestTimeoutMs: (pi: unknown) => number | undefined;
    runGuardedCompaction: (options: {
      preparation: unknown;
      contextWindow: number;
      modelMaxTokens?: number;
      customInstructions?: string;
      signal?: AbortSignal;
      sleepFn?: (ms: number, signal?: AbortSignal) => Promise<void>;
      retryDelayMs?: number;
      conductCompress: (
        prep: unknown,
        attempt: number,
      ) => Promise<{
        ok: boolean;
        compaction?: unknown;
        response?: unknown;
        error?: unknown;
        streamError?: unknown;
        transportError?: unknown;
        httpStatus?: number;
        retryAfterMs?: number;
        requestMaxTokens?: number;
        detail?: string;
      }>;
    }) => Promise<{
      status: string;
      compaction?: unknown;
      attempts?: number;
      detail?: string;
    }>;
  };

  expect(COMPACTION_FAILURE_STATUS_KEY).toBe("linger.compaction_failure");

  // Structured error classification only (never blanket HTTP 400 or prose matching).
  expect(
    classifyCompactionError({
      stopReason: "error",
      errorMessage: '400 {"error":{"code":"exceed_context_size_error"}}',
    }).kind,
  ).toBe("too_long");
  expect(
    classifyCompactionError({
      stopReason: "error",
      errorMessage: '400 {"type":"invalid_request_error","message":"opaque"}',
    }).kind,
  ).toBe("fatal");
  expect(
    classifyCompactionError({
      stopReason: "error",
      errorMessage: '400 {"error":{"code":"unsupported_parameter"}}',
    }).kind,
  ).toBe("fatal");
  expect(
    classifyCompactionError(
      { stopReason: "error", errorMessage: "Payload Too Large" },
      undefined,
      undefined,
      undefined,
      { httpStatus: 413 },
    ).kind,
  ).toBe("too_long");
  expect(
    classifyCompactionError(
      { stopReason: "error", errorMessage: "Service Unavailable" },
      undefined,
      undefined,
      undefined,
      { httpStatus: 503 },
    ).kind,
  ).toBe("retryable");
  expect(
    classifyCompactionError(
      { stopReason: "error", errorMessage: "Invalid parameter" },
      undefined,
      undefined,
      undefined,
      { httpStatus: 400 },
    ).kind,
  ).toBe("fatal");
  // stopReason: "length" distinguishes genuine context overflow from output-cap exhaustion.
  expect(
    classifyCompactionError(
      {
        stopReason: "length",
        usage: {
          input: 61440,
          output: 4096,
          cacheRead: 0,
          cacheWrite: 0,
          totalTokens: 65536,
        },
      },
      undefined,
      undefined,
      undefined,
      { contextWindow: 65536, modelMaxTokens: 4096 },
    ).kind,
  ).toBe("length_exhausted");
  expect(
    classifyCompactionError(
      { stopReason: "length", errorMessage: "" },
      undefined,
      undefined,
      undefined,
      { contextWindow: 65536, modelMaxTokens: 4096, requestMaxTokens: 1024 },
    ).kind,
  ).toBe("too_long");
  expect(
    classifyCompactionError(
      {
        stopReason: "length",
        usage: {
          input: 1000,
          output: 4096,
          cacheRead: 0,
          cacheWrite: 0,
          totalTokens: 5096,
        },
      },
      undefined,
      undefined,
      undefined,
      { contextWindow: 65536, modelMaxTokens: 4096, requestMaxTokens: 1 },
    ).kind,
  ).toBe("length_exhausted");
  expect(
    classifyCompactionError(
      {
        stopReason: "length",
        usage: {
          input: 65000,
          output: 536,
          cacheRead: 0,
          cacheWrite: 0,
          totalTokens: 65536,
        },
      },
      undefined,
      undefined,
      undefined,
      { contextWindow: 65536, modelMaxTokens: 4096 },
    ).kind,
  ).toBe("too_long");
  expect(
    classifyCompactionError(
      {
        stopReason: "length",
        usage: {
          input: 64900,
          output: 0,
          cacheRead: 0,
          cacheWrite: 0,
          totalTokens: 64900,
        },
      },
      undefined,
      undefined,
      undefined,
      { contextWindow: 65536, modelMaxTokens: 4096 },
    ).kind,
  ).toBe("too_long");
  expect(
    classifyCompactionError({
      stopReason: "error",
      diagnostics: [{ type: "provider_error", details: { status: 503 } }],
    }).kind,
  ).toBe("retryable");
  const nestedSocketError = new TypeError("fetch failed", {
    cause: Object.assign(new Error("socket closed"), {
      code: "UND_ERR_SOCKET",
    }),
  });
  expect(classifyCompactionError(undefined, nestedSocketError).kind).toBe(
    "retryable",
  );
  expect(
    classifyCompactionError(
      { stopReason: "error", errorMessage: "fetch failed" },
      new Error("Summarization failed: fetch failed"),
      undefined,
      undefined,
      { transportError: nestedSocketError },
    ).kind,
  ).toBe("retryable");
  const sdkTimeoutAbortError = new DOMException(
    "The operation was aborted",
    "AbortError",
  );
  const fetchTimeoutError = new DOMException("Timed out", "TimeoutError");
  expect(
    classifyCompactionError(
      { stopReason: "error", errorMessage: "Request timed out." },
      new Error("Summarization failed: Request timed out."),
      undefined,
      undefined,
      { transportError: sdkTimeoutAbortError },
    ).kind,
  ).toBe("retryable");
  expect(
    classifyCompactionError(
      { stopReason: "error", errorMessage: "Timed out" },
      new Error("Summarization failed: Timed out"),
      undefined,
      undefined,
      { transportError: fetchTimeoutError },
    ).kind,
  ).toBe("retryable");
  const abortedSignal = new AbortController();
  abortedSignal.abort();
  expect(
    classifyCompactionError(
      { stopReason: "error", errorMessage: "aborted" },
      undefined,
      abortedSignal.signal,
      undefined,
      { transportError: sdkTimeoutAbortError },
    ).kind,
  ).toBe("aborted");
  expect(
    classifyCompactionError(
      { stopReason: "aborted", errorMessage: "aborted" },
      undefined,
      undefined,
      undefined,
      { transportError: sdkTimeoutAbortError },
    ).kind,
  ).toBe("aborted");
  expect(
    classifyCompactionError({
      stopReason: "error",
      errorMessage: '401 {"error":{"code":"invalid_api_key"}}',
    }).kind,
  ).toBe("fatal");
  expect(
    classifyCompactionError({
      stopReason: "error",
      errorMessage: '400 {"error":{"code":"model_not_found"}}',
    }).kind,
  ).toBe("fatal");
  expect(
    classifyCompactionError(
      {
        stopReason: "error",
        errorMessage:
          "Your input exceeds the context window of this model. Please adjust your input and try again.",
      },
      undefined,
      undefined,
      { code: "context_length_exceeded", type: "invalid_request_error" },
    ).kind,
  ).toBe("too_long");

  const smallPrep = {
    firstKeptEntryId: "entry-kept",
    messagesToSummarize: [
      {
        role: "user",
        content: [{ type: "text", text: "First " + "a".repeat(2400) }],
      },
      {
        role: "assistant",
        content: [{ type: "text", text: "Second " + "b".repeat(2400) }],
      },
      { role: "user", content: [{ type: "text", text: "Third short turn" }] },
    ],
    turnPrefixMessages: [],
    isSplitTurn: false,
    tokensBefore: 2000,
    fileOps: {
      read: new Set<string>(),
      written: new Set<string>(),
      edited: new Set<string>(),
    },
  };

  // Attempt 0 succeeds immediately.
  let calls = 0;
  const okFirst = await runGuardedCompaction({
    preparation: smallPrep,
    contextWindow: 65536,
    conductCompress: async () => {
      calls += 1;
      return { ok: true, compaction: { summary: "ok" } };
    },
  });
  expect(okFirst.status).toBe("compacted");
  expect(okFirst.attempts).toBe(1);
  expect(calls).toBe(1);

  // Attempt 0 hits too_long -> aggressive level=1 clip -> attempt 1 succeeds.
  const seenLengths: number[] = [];
  const recoveredOnRetry = await runGuardedCompaction({
    preparation: smallPrep,
    contextWindow: 65536,
    conductCompress: async (prep) => {
      const typed = prep as {
        messagesToSummarize: Array<{ content: Array<{ text: string }> }>;
      };
      seenLengths.push(
        typed.messagesToSummarize.reduce(
          (sum, m) => sum + (m.content[0]?.text.length ?? 0),
          0,
        ),
      );
      if (seenLengths.length === 1) {
        return {
          ok: false,
          response: {
            stopReason: "error",
            errorMessage: '400 {"error":{"code":"exceed_context_size_error"}}',
          },
          detail: "400 exceed_context_size_error",
        };
      }
      return { ok: true, compaction: { summary: "recovered" } };
    },
  });
  expect(recoveredOnRetry.status).toBe("compacted");
  expect(recoveredOnRetry.attempts).toBe(2);
  expect(seenLengths[1]!).toBeLessThan(seenLengths[0]!);

  // Repeated too_long stops after exactly 2 attempts and reports unexecutable.
  let tooLongCalls = 0;
  const repeatedTooLong = await runGuardedCompaction({
    preparation: smallPrep,
    contextWindow: 65536,
    conductCompress: async () => {
      tooLongCalls += 1;
      return {
        ok: false,
        response: {
          stopReason: "error",
          errorMessage: '400 {"error":{"code":"exceed_context_size_error"}}',
        },
        detail: "still too long",
      };
    },
  });
  expect(repeatedTooLong.status).toBe("unexecutable");
  expect(tooLongCalls).toBe(2);

  // Repeated length_exhausted clips once, retries, and stops with failed (never unexecutable).
  let lengthExhaustedCalls = 0;
  const lengthExhaustedLengths: number[] = [];
  const lengthExhaustedRes = await runGuardedCompaction({
    preparation: smallPrep,
    contextWindow: 65536,
    modelMaxTokens: 4096,
    conductCompress: async (prep) => {
      lengthExhaustedCalls += 1;
      const typed = prep as {
        messagesToSummarize: Array<{ content: Array<{ text: string }> }>;
      };
      lengthExhaustedLengths.push(
        typed.messagesToSummarize.reduce(
          (sum, m) => sum + (m.content[0]?.text.length ?? 0),
          0,
        ),
      );
      return {
        ok: false,
        response: {
          stopReason: "length",
          usage: { input: 500, output: 4096, cacheRead: 0, cacheWrite: 0 },
        },
        detail: "Summarization hit max output tokens",
      };
    },
  });
  expect(lengthExhaustedRes.status).toBe("failed");
  expect(lengthExhaustedCalls).toBe(2);
  expect(lengthExhaustedLengths[1]!).toBeLessThan(lengthExhaustedLengths[0]!);

  // Retry-After parsing and bounded abortable backoff before transient retry.
  expect(
    parseRetryAfterHeaderMs(new Headers({ "retry-after-ms": "1500" })),
  ).toBe(1500);
  expect(parseRetryAfterHeaderMs(new Headers({ "retry-after": "3" }))).toBe(
    3000,
  );
  const futureDate = new Date(Date.now() + 5000).toUTCString();
  const parsedDateDelay = parseRetryAfterHeaderMs(
    new Headers({ "retry-after": futureDate }),
  );
  expect(parsedDateDelay).toBeGreaterThanOrEqual(2000);
  expect(parsedDateDelay).toBeLessThanOrEqual(6000);

  let retryCalls = 0;
  const retryPreps: unknown[] = [];
  const sleepDelays: number[] = [];
  const retryOk = await runGuardedCompaction({
    preparation: smallPrep,
    contextWindow: 65536,
    sleepFn: async (ms) => {
      sleepDelays.push(ms);
    },
    conductCompress: async (prep) => {
      retryCalls += 1;
      retryPreps.push(prep);
      if (retryCalls === 1) {
        return {
          ok: false,
          response: { stopReason: "error", errorMessage: "503: busy" },
          detail: "503: busy",
        };
      }
      return { ok: true, compaction: { summary: "after-503" } };
    },
  });
  expect(retryOk.status).toBe("compacted");
  expect(retryCalls).toBe(2);
  expect(retryPreps[1]).toBe(retryPreps[0]);
  expect(sleepDelays).toEqual([1000]);

  const cappedSleepDelays: number[] = [];
  await runGuardedCompaction({
    preparation: smallPrep,
    contextWindow: 65536,
    sleepFn: async (ms) => {
      cappedSleepDelays.push(ms);
    },
    conductCompress: async (_prep, attempt) =>
      attempt === 0
        ? {
            ok: false,
            httpStatus: 429,
            retryAfterMs: 60_000,
            detail: "rate limited",
          }
        : { ok: true, compaction: { summary: "after-429" } },
  });
  expect(cappedSleepDelays).toEqual([10_000]);

  // Aborting signal during backoff sleep resolves cleanly as aborted with 1 attempt.
  const sleepAbortController = new AbortController();
  let abortedDuringSleepCalls = 0;
  const sleepAbortPromise = runGuardedCompaction({
    preparation: smallPrep,
    contextWindow: 65536,
    signal: sleepAbortController.signal,
    retryDelayMs: 5000,
    conductCompress: async () => {
      abortedDuringSleepCalls += 1;
      queueMicrotask(() => sleepAbortController.abort());
      return {
        ok: false,
        httpStatus: 503,
        detail: "503",
      };
    },
  });
  await expect(sleepAbortPromise).resolves.toEqual({
    status: "aborted",
    attempts: 1,
  });
  expect(abortedDuringSleepCalls).toBe(1);

  // Fatal 401 fails on attempt 0 with no retry.
  let fatalCalls = 0;
  const fatalRes = await runGuardedCompaction({
    preparation: smallPrep,
    contextWindow: 65536,
    conductCompress: async () => {
      fatalCalls += 1;
      return {
        ok: false,
        response: {
          stopReason: "error",
          errorMessage: '401 {"error":{"code":"invalid_api_key"}}',
        },
        detail: "401",
      };
    },
  });
  expect(fatalRes.status).toBe("failed");
  expect(fatalCalls).toBe(1);

  // Aborted signal exits immediately without retrying.
  const controller = new AbortController();
  controller.abort();
  let abortCalls = 0;
  const abortedRes = await runGuardedCompaction({
    preparation: smallPrep,
    contextWindow: 65536,
    signal: controller.signal,
    conductCompress: async () => {
      abortCalls += 1;
      return {
        ok: false,
        response: { stopReason: "aborted" },
      };
    },
  });
  expect(abortedRes.status).toBe("aborted");
  expect(abortCalls).toBe(1);

  // registerCompactionGuard wiring across threshold / overflow / fail-open.
  const handlers = new Map<string, (event: unknown, ctx: unknown) => unknown>();
  let mockCompactCalls = 0;
  let compactBehavior: "ok" | "too_long" | "retryable_fail" = "ok";
  const fakePi = {
    on: (event: string, handler: (event: unknown, ctx: unknown) => unknown) => {
      handlers.set(event, handler);
    },
  };
  expect(
    registerCompactionGuard(fakePi, {
      retryDelayMs: 0,
      compactFn: async (_prep, _model, _k, _h, _ci, _sig, _tl, streamFn) => {
        mockCompactCalls += 1;
        const sf = streamFn as (
          model: unknown,
          context: unknown,
          options: unknown,
        ) => Promise<{ result: () => Promise<unknown> }>;
        const s = await sf({}, {}, {});
        const msg = (await s.result()) as {
          stopReason: string;
          errorMessage?: string;
        };
        if (msg.stopReason === "error") {
          throw new Error(msg.errorMessage ?? "failed");
        }
        return {
          summary: "guarded-summary",
          firstKeptEntryId: "entry-kept",
          tokensBefore: 2000,
          details: { readFiles: [], modifiedFiles: [] },
        };
      },
    }),
  ).toBe(true);

  const beforeCompact = handlers.get("session_before_compact")!;
  const beforeAgentStart = handlers.get("before_agent_start")!;
  const statuses: Array<{ key: string; text: string }> = [];
  let abortCount = 0;
  const makeCtx = (contextWindow: number | undefined) => ({
    model: contextWindow !== undefined ? { contextWindow } : undefined,
    thinkingLevel: "off",
    modelRegistry: {
      streamSimple: () => ({
        [Symbol.asyncIterator]: async function* () {},
        result: async () =>
          compactBehavior === "too_long"
            ? {
                stopReason: "error",
                errorMessage:
                  '400 {"error":{"code":"exceed_context_size_error"}}',
              }
            : compactBehavior === "retryable_fail"
              ? { stopReason: "error", errorMessage: "503: busy" }
              : { stopReason: "stop", content: [] },
      }),
    },
    ui: {
      setStatus: (key: string, text: string) => {
        statuses.push({ key, text });
      },
    },
    abort: () => {
      abortCount += 1;
    },
  });

  // Fail-open when contextWindow is absent.
  await expect(
    beforeCompact(
      { reason: "threshold", preparation: smallPrep },
      makeCtx(undefined),
    ),
  ).resolves.toBeUndefined();

  // Manual compaction always stays on Pi's native path.
  mockCompactCalls = 0;
  statuses.length = 0;
  abortCount = 0;
  await expect(
    beforeCompact({ reason: "manual", preparation: smallPrep }, makeCtx(16384)),
  ).resolves.toBeUndefined();
  expect(mockCompactCalls).toBe(0);
  expect(statuses).toEqual([]);
  expect(abortCount).toBe(0);

  // Executable compaction returns `{ compaction }` with no failure status.
  mockCompactCalls = 0;
  statuses.length = 0;
  abortCount = 0;
  await expect(
    beforeCompact(
      { reason: "threshold", preparation: smallPrep },
      makeCtx(65536),
    ),
  ).resolves.toEqual({
    compaction: {
      summary: "guarded-summary",
      firstKeptEntryId: "entry-kept",
      tokensBefore: 2000,
      details: { readFiles: [], modifiedFiles: [] },
    },
  });
  expect(mockCompactCalls).toBe(1);
  expect(statuses).toEqual([]);
  await beforeAgentStart({ type: "before_agent_start" }, makeCtx(65536));
  expect(abortCount).toBe(0);

  // Tier 1 unexecutable threshold compaction emits failure status with abortRequested
  // and aborts the immediately following before_agent_start once before any model request fires.
  const hugePrep = {
    ...smallPrep,
    messagesToSummarize: Array.from({ length: 24 }, (_, idx) => ({
      role: "user",
      content: [{ type: "text", text: `huge-${idx} ` + "k".repeat(3500) }],
    })),
  };
  mockCompactCalls = 0;
  statuses.length = 0;
  abortCount = 0;
  await expect(
    beforeCompact(
      { reason: "threshold", preparation: hugePrep },
      makeCtx(16384),
    ),
  ).resolves.toEqual({ cancel: true });
  expect(mockCompactCalls).toBe(0);
  expect(statuses).toHaveLength(1);
  expect(statuses[0]!.key).toBe(COMPACTION_FAILURE_STATUS_KEY);
  expect(JSON.parse(statuses[0]!.text)).toMatchObject({
    code: "context_too_long",
    status: "unexecutable",
    reason: "threshold",
    abortRequested: true,
  });
  await beforeAgentStart({ type: "before_agent_start" }, makeCtx(16384));
  expect(abortCount).toBe(1);
  // Consumed once; second call does not re-abort.
  await beforeAgentStart({ type: "before_agent_start" }, makeCtx(16384));
  expect(abortCount).toBe(1);

  // Pre-run transient overflow failure cancels silently without emitting failure status
  // or arming a premature abort before the model runs.
  compactBehavior = "retryable_fail";
  mockCompactCalls = 0;
  statuses.length = 0;
  abortCount = 0;
  await expect(
    beforeCompact(
      { reason: "overflow", preparation: smallPrep },
      makeCtx(65536),
    ),
  ).resolves.toEqual({ cancel: true });
  expect(mockCompactCalls).toBe(2);
  expect(statuses).toEqual([]);
  await beforeAgentStart({ type: "before_agent_start" }, makeCtx(65536));
  expect(abortCount).toBe(0);

  // Pre-run unexecutable overflow compaction emits abortRequested: true and arms
  // the one-shot before_agent_start abort instead of sending an overflowing Run.
  mockCompactCalls = 0;
  statuses.length = 0;
  abortCount = 0;
  await expect(
    beforeCompact(
      { reason: "overflow", preparation: hugePrep },
      makeCtx(16384),
    ),
  ).resolves.toEqual({ cancel: true });
  expect(mockCompactCalls).toBe(0);
  expect(statuses).toHaveLength(1);
  expect(JSON.parse(statuses[0]!.text)).toMatchObject({
    code: "context_too_long",
    status: "unexecutable",
    reason: "overflow",
    abortRequested: true,
  });
  await beforeAgentStart({ type: "before_agent_start" }, makeCtx(16384));
  expect(abortCount).toBe(1);

  // Threshold transient failure cancels compaction cleanly without context_too_long
  // or before_agent_start abort.
  mockCompactCalls = 0;
  statuses.length = 0;
  abortCount = 0;
  await expect(
    beforeCompact(
      { reason: "threshold", preparation: smallPrep },
      makeCtx(65536),
    ),
  ).resolves.toEqual({ cancel: true });
  expect(mockCompactCalls).toBe(2);
  expect(statuses).toEqual([]);
  await beforeAgentStart({ type: "before_agent_start" }, makeCtx(65536));
  expect(abortCount).toBe(0);

  // Two successive managed (fromHook: true) compactions preserve readFiles/modifiedFiles
  // without mutating event.preparation.fileOps.
  const originalPrepForCarry = {
    ...smallPrep,
    fileOps: {
      read: new Set<string>(["src/new-read.ts"]),
      written: new Set<string>(["src/new-write.ts"]),
      edited: new Set<string>(),
    },
  };
  const carriedPrep = carryManagedCompactionFileOps(originalPrepForCarry, [
    {
      type: "compaction",
      fromHook: true,
      details: {
        readFiles: ["src/older-read.ts"],
        modifiedFiles: ["src/older-edit.ts"],
      },
    },
    {
      type: "compaction",
      fromHook: false,
      details: {
        readFiles: ["src/ignored-nonhook.ts"],
        modifiedFiles: [],
      },
    },
    {
      type: "compaction",
      fromHook: true,
      details: {
        readFiles: ["src/latest-read.ts"],
        modifiedFiles: ["src/latest-edit.ts"],
      },
    },
  ]);
  expect(Array.from(originalPrepForCarry.fileOps.read)).toEqual([
    "src/new-read.ts",
  ]);
  expect(Array.from(originalPrepForCarry.fileOps.edited)).toEqual([]);
  expect(Array.from(carriedPrep.fileOps!.read).sort()).toEqual([
    "src/latest-read.ts",
    "src/new-read.ts",
  ]);
  expect(Array.from(carriedPrep.fileOps!.written)).toEqual([
    "src/new-write.ts",
  ]);
  expect(Array.from(carriedPrep.fileOps!.edited)).toEqual([
    "src/latest-edit.ts",
  ]);

  // OpenAI Responses SSE error strips status/code from formatted errorMessage;
  // onProviderStreamEvent captures `context_length_exceeded` so Attempt 0
  // clips at level=1 and succeeds on Attempt 1. Also verifies in-memory
  // session settings timeout resolution, carry-forward, and fetch forwarding.
  expect(
    resolveCompactionRequestTimeoutMs({
      getSettings: () => ({ retry: { provider: { timeoutMs: 45000 } } }),
    }),
  ).toBe(45000);
  expect(
    resolveCompactionRequestTimeoutMs({
      getSettings: () => ({ httpIdleTimeoutMs: 0 }),
    }),
  ).toBe(2147483647);
  expect(
    resolveCompactionRequestTimeoutMs({
      getSettings: () => ({}),
    }),
  ).toBe(300000);
  expect(resolveCompactionRequestTimeoutMs(undefined)).toBeUndefined();
  expect(resolveCompactionRequestTimeoutMs({ on: () => {} })).toBeUndefined();

  const observedStreamLengths: number[] = [];
  const seenCompactFileOps: Array<{ read: string[]; edited: string[] }> = [];
  const seenStreamOptions: Array<{
    hasFetch: boolean;
    maxRetries: unknown;
    timeoutMs: unknown;
  }> = [];
  const streamCapturePi = {
    getSettings: () => ({ retry: { provider: { timeoutMs: 45000 } } }),
    on: (event: string, handler: (event: unknown, ctx: unknown) => unknown) => {
      handlers.set(`sse:${event}`, handler);
    },
  };
  let sseCalls = 0;
  registerCompactionGuard(streamCapturePi, {
    retryDelayMs: 0,
    compactFn: async (prep, model, _k, _h, _ci, _sig, _tl, streamFn) => {
      sseCalls += 1;
      const typed = prep as {
        messagesToSummarize: Array<{ content: Array<{ text: string }> }>;
        fileOps?: { read: Set<string>; edited: Set<string> };
      };
      observedStreamLengths.push(
        typed.messagesToSummarize.reduce(
          (sum, m) => sum + (m.content[0]?.text.length ?? 0),
          0,
        ),
      );
      seenCompactFileOps.push({
        read: Array.from(typed.fileOps?.read ?? []),
        edited: Array.from(typed.fileOps?.edited ?? []),
      });
      const sf = streamFn as (
        model: unknown,
        context: unknown,
        options: unknown,
      ) => Promise<{ result: () => Promise<unknown> }>;
      const s = await sf(model, {}, {});
      const msg = (await s.result()) as {
        stopReason: string;
        errorMessage?: string;
      };
      if (msg.stopReason === "error") {
        throw new Error(msg.errorMessage ?? "failed");
      }
      return {
        summary: "sse-recovered-summary",
        firstKeptEntryId: "entry-kept",
        tokensBefore: 2000,
        details: {
          readFiles: Array.from(typed.fileOps?.read ?? []),
          modifiedFiles: Array.from(typed.fileOps?.edited ?? []),
        },
      };
    },
  });
  const sseBeforeCompact = handlers.get("sse:session_before_compact")!;
  statuses.length = 0;
  const sseRecovered = await sseBeforeCompact(
    {
      reason: "threshold",
      preparation: {
        ...smallPrep,
        fileOps: {
          read: new Set<string>(["turn2-read.ts"]),
          written: new Set<string>(),
          edited: new Set<string>(),
        },
      },
      branchEntries: [
        {
          type: "compaction",
          fromHook: true,
          details: {
            readFiles: ["turn1-read.ts"],
            modifiedFiles: ["turn1-edited.ts"],
          },
        },
      ],
    },
    {
      ...makeCtx(65536),
      model: {
        contextWindow: 65536,
        maxTokens: 4096,
        api: "openai-responses",
      },
      modelRegistry: {
        streamSimple: async (
          model: unknown,
          _context: unknown,
          options?: {
            fetch?: unknown;
            maxRetries?: unknown;
            timeoutMs?: unknown;
            onProviderStreamEvent?: (
              event: unknown,
              model: unknown,
            ) => Promise<void> | void;
          },
        ) => {
          seenStreamOptions.push({
            hasFetch: typeof options?.fetch === "function",
            maxRetries: options?.maxRetries,
            timeoutMs: options?.timeoutMs,
          });
          if (sseCalls === 1) {
            await options?.onProviderStreamEvent?.(
              {
                type: "response.failed",
                response: {
                  error: {
                    code: "context_length_exceeded",
                    type: "invalid_request_error",
                  },
                },
              },
              model,
            );
          }
          return {
            [Symbol.asyncIterator]: async function* () {},
            result: async () =>
              sseCalls === 1
                ? {
                    stopReason: "error",
                    errorMessage:
                      "Your input exceeds the context window of this model. Please adjust your input and try again.",
                  }
                : { stopReason: "stop", content: [] },
          };
        },
      },
    },
  );
  expect(sseRecovered).toEqual({
    compaction: {
      summary: "sse-recovered-summary",
      firstKeptEntryId: "entry-kept",
      tokensBefore: 2000,
      details: {
        readFiles: ["turn2-read.ts", "turn1-read.ts"],
        modifiedFiles: ["turn1-edited.ts"],
      },
    },
  });
  expect(sseCalls).toBe(2);
  expect(observedStreamLengths[1]!).toBeLessThan(observedStreamLengths[0]!);
  expect(seenCompactFileOps[0]!.edited).toEqual(["turn1-edited.ts"]);
  expect(seenStreamOptions[0]).toMatchObject({
    hasFetch: true,
    maxRetries: 0,
    timeoutMs: 45000,
  });
  expect(statuses).toEqual([]);

  // Custom fetch wrapper is skipped for SDKs like google-vertex that reject it.
  let vertexFetchOption: unknown = "unset";
  await sseBeforeCompact(
    { reason: "threshold", preparation: smallPrep },
    {
      ...makeCtx(65536),
      model: { contextWindow: 65536, maxTokens: 4096, api: "google-vertex" },
      modelRegistry: {
        streamSimple: async (
          _model: unknown,
          _context: unknown,
          options?: { fetch?: unknown },
        ) => {
          vertexFetchOption = options?.fetch;
          return {
            [Symbol.asyncIterator]: async function* () {},
            result: async () => ({ stopReason: "stop", content: [] }),
          };
        },
      },
    },
  );
  expect(vertexFetchOption).toBeUndefined();

  // Phase-aware lifecycle handling across mid-run, post-run, and parked reuse.
  const phaseHandlers = new Map<
    string,
    (event: unknown, ctx: unknown) => unknown
  >();
  registerCompactionGuard(
    {
      on: (
        event: string,
        handler: (event: unknown, ctx: unknown) => unknown,
      ) => {
        phaseHandlers.set(event, handler);
      },
    },
    {
      retryDelayMs: 0,
      compactFn: async () => {
        throw new Error("503: busy");
      },
    },
  );
  const phaseSessionStart = phaseHandlers.get("session_start")!;
  const phaseBeforeStart = phaseHandlers.get("before_agent_start")!;
  const phaseAgentStart = phaseHandlers.get("agent_start")!;
  const phaseAgentEnd = phaseHandlers.get("agent_end")!;
  const phaseAgentSettled = phaseHandlers.get("agent_settled")!;
  const phaseBeforeCompact = phaseHandlers.get("session_before_compact")!;

  const phaseStatuses: Array<{ key: string; text: string }> = [];
  let phaseAborts = 0;
  const makePhaseCtx = (contextWindow: number) => ({
    model: { contextWindow },
    thinkingLevel: "off",
    modelRegistry: {
      streamSimple: () => ({
        [Symbol.asyncIterator]: async function* () {},
        result: async () => ({
          stopReason: "error",
          errorMessage: "503: busy",
        }),
      }),
    },
    ui: {
      setStatus: (key: string, text: string) => {
        phaseStatuses.push({ key, text });
      },
    },
    abort: () => {
      phaseAborts += 1;
    },
  });

  // 1. Mid-run unexecutable threshold aborts immediately, emits status with abortRequested: true,
  // and does not leak pending abort into a reused parked process.
  phaseStatuses.length = 0;
  phaseAborts = 0;
  await phaseBeforeStart({ type: "before_agent_start" }, makePhaseCtx(16384));
  await phaseAgentStart({ type: "agent_start" }, makePhaseCtx(16384));
  await expect(
    phaseBeforeCompact(
      { reason: "threshold", preparation: hugePrep },
      makePhaseCtx(16384),
    ),
  ).resolves.toEqual({ cancel: true });
  expect(phaseAborts).toBe(1);
  expect(phaseStatuses).toHaveLength(1);
  expect(JSON.parse(phaseStatuses[0]!.text)).toMatchObject({
    code: "context_too_long",
    status: "unexecutable",
    reason: "threshold",
    abortRequested: true,
  });
  await phaseAgentSettled(
    { type: "agent_settled", aborted: true },
    makePhaseCtx(16384),
  );
  await phaseBeforeStart({ type: "before_agent_start" }, makePhaseCtx(65536));
  expect(phaseAborts).toBe(1);

  // 2. Post-run unexecutable threshold after a clean reply emits no status,
  // does not abort, and leaves the next parked run unaffected.
  phaseStatuses.length = 0;
  phaseAborts = 0;
  await phaseAgentStart({ type: "agent_start" }, makePhaseCtx(16384));
  await phaseAgentEnd(
    {
      type: "agent_end",
      messages: [{ role: "assistant", stopReason: "stop", content: [] }],
    },
    makePhaseCtx(16384),
  );
  await expect(
    phaseBeforeCompact(
      { reason: "threshold", preparation: hugePrep },
      makePhaseCtx(16384),
    ),
  ).resolves.toEqual({ cancel: true });
  expect(phaseStatuses).toEqual([]);
  expect(phaseAborts).toBe(0);
  await phaseAgentSettled(
    { type: "agent_settled", aborted: false },
    makePhaseCtx(16384),
  );
  await phaseBeforeStart({ type: "before_agent_start" }, makePhaseCtx(65536));
  expect(phaseAborts).toBe(0);

  // 3. Post-run overflow failure after a clean reply skips status emission.
  phaseStatuses.length = 0;
  await phaseAgentStart({ type: "agent_start" }, makePhaseCtx(65536));
  await phaseAgentEnd(
    {
      type: "agent_end",
      messages: [{ role: "assistant", stopReason: "stop", content: [] }],
    },
    makePhaseCtx(65536),
  );
  await expect(
    phaseBeforeCompact(
      { reason: "overflow", preparation: smallPrep },
      makePhaseCtx(65536),
    ),
  ).resolves.toEqual({ cancel: true });
  expect(phaseStatuses).toEqual([]);
  await phaseAgentSettled(
    { type: "agent_settled", aborted: false },
    makePhaseCtx(65536),
  );

  // 4. Post-run overflow failure after an error reply emits status: "failed" with abortRequested: false.
  phaseStatuses.length = 0;
  phaseAborts = 0;
  await phaseBeforeStart({ type: "before_agent_start" }, makePhaseCtx(65536));
  await phaseAgentStart({ type: "agent_start" }, makePhaseCtx(65536));
  await phaseAgentEnd(
    {
      type: "agent_end",
      messages: [{ role: "assistant", stopReason: "error", content: [] }],
    },
    makePhaseCtx(65536),
  );
  await expect(
    phaseBeforeCompact(
      { reason: "overflow", preparation: smallPrep },
      makePhaseCtx(65536),
    ),
  ).resolves.toEqual({ cancel: true });
  expect(phaseStatuses).toHaveLength(1);
  expect(JSON.parse(phaseStatuses[0]!.text)).toMatchObject({
    code: "context_too_long",
    status: "failed",
    reason: "overflow",
    abortRequested: false,
  });
  await beforeAgentStart({ type: "before_agent_start" }, makePhaseCtx(65536));
  expect(phaseAborts).toBe(0);
  await phaseAgentSettled(
    { type: "agent_settled", aborted: false },
    makePhaseCtx(65536),
  );

  // 5. agent_settled and session_start each clear an armed pre-run threshold abort.
  phaseAborts = 0;
  await expect(
    phaseBeforeCompact(
      { reason: "threshold", preparation: hugePrep },
      makePhaseCtx(16384),
    ),
  ).resolves.toEqual({ cancel: true });
  await phaseAgentSettled(
    { type: "agent_settled", aborted: false },
    makePhaseCtx(16384),
  );
  await phaseBeforeStart({ type: "before_agent_start" }, makePhaseCtx(65536));
  expect(phaseAborts).toBe(0);

  await phaseAgentSettled(
    { type: "agent_settled", aborted: false },
    makePhaseCtx(16384),
  );
  await expect(
    phaseBeforeCompact(
      { reason: "threshold", preparation: hugePrep },
      makePhaseCtx(16384),
    ),
  ).resolves.toEqual({ cancel: true });
  await phaseSessionStart(
    { type: "session_start", reason: "reload" },
    makePhaseCtx(16384),
  );
  await phaseBeforeStart({ type: "before_agent_start" }, makePhaseCtx(65536));
  expect(phaseAborts).toBe(0);
});

it("captures real SSE overflow, plain-text HTTP 503/400, and socket resets through ModelRegistry and compact", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const { COMPACTION_FAILURE_STATUS_KEY, registerCompactionGuard } =
    (await import(entry)) as {
      COMPACTION_FAILURE_STATUS_KEY: string;
      registerCompactionGuard: (
        pi: unknown,
        options?: { retryDelayMs?: number },
      ) => boolean;
    };

  type ServerMode =
    | "sse-overflow-then-ok"
    | "sse-overflow-always"
    | "plain-503-then-ok"
    | "socket-reset-then-ok"
    | "plain-400"
    | "timeout-then-ok"
    | "completions-inline-sse-overflow-then-ok";

  let mode: ServerMode = "sse-overflow-then-ok";
  let currentTimeoutMs: number | undefined;
  const recordedBodies: string[] = [];
  const pendingTimers = new Set<ReturnType<typeof setTimeout>>();

  const sendCompletedChatSse = (
    res: import("node:http").ServerResponse,
    text: string,
  ) => {
    res.writeHead(200, { "Content-Type": "text/event-stream" });
    res.write(
      `data: ${JSON.stringify({
        id: "chatcmpl_fixture",
        object: "chat.completion.chunk",
        created: 1700000000,
        model: "gpt-chat-test",
        choices: [
          {
            index: 0,
            delta: { role: "assistant", content: text },
            finish_reason: null,
          },
        ],
      })}\n\n`,
    );
    res.write(
      `data: ${JSON.stringify({
        id: "chatcmpl_fixture",
        object: "chat.completion.chunk",
        created: 1700000000,
        model: "gpt-chat-test",
        choices: [{ index: 0, delta: {}, finish_reason: "stop" }],
        usage: { prompt_tokens: 120, completion_tokens: 16, total_tokens: 136 },
      })}\n\n`,
    );
    res.write("data: [DONE]\n\n");
    res.end();
  };

  const sendCompletedSse = (
    res: import("node:http").ServerResponse,
    text: string,
  ) => {
    res.writeHead(200, { "Content-Type": "text/event-stream" });
    res.write(
      `event: response.created\ndata: ${JSON.stringify({
        type: "response.created",
        response: { id: "resp_fixture", status: "in_progress", output: [] },
      })}\n\n`,
    );
    res.write(
      `event: response.output_item.added\ndata: ${JSON.stringify({
        type: "response.output_item.added",
        output_index: 0,
        item: {
          id: "msg_fixture",
          type: "message",
          role: "assistant",
          status: "in_progress",
          content: [],
        },
      })}\n\n`,
    );
    res.write(
      `event: response.output_text.delta\ndata: ${JSON.stringify({
        type: "response.output_text.delta",
        output_index: 0,
        content_index: 0,
        delta: text,
      })}\n\n`,
    );
    res.write(
      `event: response.output_item.done\ndata: ${JSON.stringify({
        type: "response.output_item.done",
        output_index: 0,
        item: {
          id: "msg_fixture",
          type: "message",
          role: "assistant",
          status: "completed",
          content: [{ type: "output_text", text }],
        },
      })}\n\n`,
    );
    res.write(
      `event: response.completed\ndata: ${JSON.stringify({
        type: "response.completed",
        response: {
          id: "resp_fixture",
          status: "completed",
          output: [
            {
              id: "msg_fixture",
              type: "message",
              role: "assistant",
              status: "completed",
              content: [{ type: "output_text", text }],
            },
          ],
          usage: { input_tokens: 120, output_tokens: 16, total_tokens: 136 },
        },
      })}\n\n`,
    );
    res.end();
  };

  const server: Server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (chunk: Buffer) => chunks.push(chunk));
    req.on("end", () => {
      recordedBodies.push(Buffer.concat(chunks).toString("utf8"));
      const attempt = recordedBodies.length;
      if (mode === "sse-overflow-then-ok") {
        if (attempt === 1) {
          res.writeHead(200, { "Content-Type": "text/event-stream" });
          res.write(
            `event: error\ndata: ${JSON.stringify({
              type: "error",
              code: "context_length_exceeded",
              message:
                "Your input exceeds the context window of this model. Please adjust your input and try again.",
              param: null,
            })}\n\n`,
          );
          res.end();
          return;
        }
        sendCompletedSse(res, "## Summary\nRecovered after SSE overflow clip.");
        return;
      }
      if (mode === "sse-overflow-always") {
        res.writeHead(200, { "Content-Type": "text/event-stream" });
        res.write(
          `event: error\ndata: ${JSON.stringify({
            type: "error",
            code: "context_length_exceeded",
            message:
              "Your input exceeds the context window of this model. Please adjust your input and try again.",
            param: null,
          })}\n\n`,
        );
        res.end();
        return;
      }
      if (mode === "plain-503-then-ok") {
        if (attempt === 1) {
          res.writeHead(503, {
            "Content-Type": "text/plain",
            "Retry-After": "0",
          });
          res.end("Service Unavailable");
          return;
        }
        sendCompletedSse(res, "## Summary\nRecovered after plain-text 503.");
        return;
      }
      if (mode === "socket-reset-then-ok") {
        if (attempt === 1) {
          req.socket.destroy();
          return;
        }
        sendCompletedSse(res, "## Summary\nRecovered after socket reset.");
        return;
      }
      if (mode === "timeout-then-ok") {
        if (attempt === 1) {
          const timer = setTimeout(() => {
            pendingTimers.delete(timer);
            if (!res.writableEnded) {
              res.end();
            }
          }, 5000);
          pendingTimers.add(timer);
          res.on("close", () => {
            clearTimeout(timer);
            pendingTimers.delete(timer);
          });
          return;
        }
        sendCompletedSse(res, "## Summary\nRecovered after provider timeout.");
        return;
      }
      if (mode === "completions-inline-sse-overflow-then-ok") {
        if (attempt === 1) {
          res.writeHead(200, { "Content-Type": "text/event-stream" });
          res.write(
            `data: ${JSON.stringify({
              error: {
                code: "context_length_exceeded",
                type: "invalid_request_error",
                message: "Your input exceeds the context window.",
              },
            })}\n\n`,
          );
          res.end();
          return;
        }
        sendCompletedChatSse(
          res,
          "## Summary\nRecovered after inline SSE overflow.",
        );
        return;
      }
      res.writeHead(400, { "Content-Type": "text/plain" });
      res.end("Invalid parameter");
    });
  });

  const tmpRoot = await mkdtemp(
    path.join(tmpdir(), "linger-pi-compaction-http-"),
  );
  try {
    await new Promise<void>((resolve) => {
      server.listen(0, "127.0.0.1", () => resolve());
    });
    const addr = server.address();
    if (!addr || typeof addr === "string") {
      throw new Error("Expected TCP address for fixture server");
    }

    const runtime = await ModelRuntime.create({
      modelsPath: null,
      authPath: path.join(tmpRoot, "auth.json"),
      allowModelNetwork: false,
    });
    const modelRegistry = new ModelRegistry(runtime);
    modelRegistry.registerProvider("fixture-openai", {
      baseUrl: `http://127.0.0.1:${addr.port}/v1`,
      apiKey: "fixture-key",
      api: "openai-responses",
      models: [
        {
          id: "gpt-test",
          name: "gpt-test",
          contextWindow: 65536,
          maxTokens: 4096,
          reasoning: false,
          input: ["text"],
          cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
        },
      ],
    });
    modelRegistry.registerProvider("fixture-openai-completions", {
      baseUrl: `http://127.0.0.1:${addr.port}/v1`,
      apiKey: "fixture-key",
      api: "openai-completions",
      models: [
        {
          id: "gpt-chat-test",
          name: "gpt-chat-test",
          contextWindow: 65536,
          maxTokens: 4096,
          reasoning: false,
          input: ["text"],
          cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
        },
      ],
    });
    const model = modelRegistry.find("fixture-openai", "gpt-test")!;
    const chatModel = modelRegistry.find(
      "fixture-openai-completions",
      "gpt-chat-test",
    )!;
    expect(model).toBeTruthy();
    expect(chatModel).toBeTruthy();

    const handlers = new Map<
      string,
      (event: unknown, ctx: unknown) => unknown
    >();
    registerCompactionGuard(
      {
        getSettings: () =>
          currentTimeoutMs !== undefined
            ? { retry: { provider: { timeoutMs: currentTimeoutMs } } }
            : {},
        on: (
          event: string,
          handler: (event: unknown, ctx: unknown) => unknown,
        ) => {
          handlers.set(event, handler);
        },
      },
      { retryDelayMs: 0 },
    );
    const beforeCompact = handlers.get("session_before_compact")!;
    const beforeAgentStart = handlers.get("before_agent_start")!;
    const agentSettled = handlers.get("agent_settled")!;

    const statuses: Array<{ key: string; text: string }> = [];
    let abortCount = 0;
    const ctx = {
      cwd: tmpRoot,
      model,
      modelRegistry,
      thinkingLevel: "off",
      ui: {
        setStatus: (key: string, text: string) => {
          statuses.push({ key, text });
        },
      },
      abort: () => {
        abortCount += 1;
      },
    };

    const prep = {
      firstKeptEntryId: "entry-kept",
      messagesToSummarize: [
        {
          role: "user",
          content: [{ type: "text", text: "First " + "a".repeat(2400) }],
          timestamp: Date.now() - 2000,
        },
        {
          role: "assistant",
          content: [{ type: "text", text: "Second " + "b".repeat(2400) }],
          timestamp: Date.now() - 1000,
        },
        {
          role: "user",
          content: [{ type: "text", text: "Third short turn" }],
          timestamp: Date.now(),
        },
      ],
      turnPrefixMessages: [],
      isSplitTurn: false,
      tokensBefore: 2000,
      fileOps: {
        read: new Set<string>(),
        written: new Set<string>(),
        edited: new Set<string>(),
      },
    };

    // 1. OpenAI Responses SSE event:error before any yielded stream event clips and recovers.
    mode = "sse-overflow-then-ok";
    recordedBodies.length = 0;
    statuses.length = 0;
    abortCount = 0;
    const sseRecovered = (await beforeCompact(
      { reason: "threshold", preparation: prep },
      ctx,
    )) as { compaction?: { summary: string } };
    expect(sseRecovered.compaction?.summary).toContain(
      "Recovered after SSE overflow clip.",
    );
    expect(recordedBodies).toHaveLength(2);
    expect(recordedBodies[1]!.length).toBeLessThan(recordedBodies[0]!.length);
    expect(statuses).toEqual([]);

    // 2. Repeated SSE overflow reports unexecutable pre-run failure with abortRequested: true
    // and arms one-shot before_agent_start abort.
    mode = "sse-overflow-always";
    recordedBodies.length = 0;
    statuses.length = 0;
    abortCount = 0;
    await expect(
      beforeCompact({ reason: "threshold", preparation: prep }, ctx),
    ).resolves.toEqual({ cancel: true });
    expect(recordedBodies).toHaveLength(2);
    expect(statuses).toHaveLength(1);
    expect(statuses[0]!.key).toBe(COMPACTION_FAILURE_STATUS_KEY);
    expect(JSON.parse(statuses[0]!.text)).toMatchObject({
      code: "context_too_long",
      status: "unexecutable",
      reason: "threshold",
      abortRequested: true,
    });
    await beforeAgentStart({ type: "before_agent_start" }, ctx);
    expect(abortCount).toBe(1);
    await agentSettled({ type: "agent_settled", aborted: true }, ctx);

    // 3. Plain-text HTTP 503 retries and succeeds without clipping.
    mode = "plain-503-then-ok";
    recordedBodies.length = 0;
    statuses.length = 0;
    const plain503Recovered = (await beforeCompact(
      { reason: "threshold", preparation: prep },
      ctx,
    )) as { compaction?: { summary: string } };
    expect(plain503Recovered.compaction?.summary).toContain(
      "Recovered after plain-text 503.",
    );
    expect(recordedBodies).toHaveLength(2);
    expect(recordedBodies[1]!.length).toBe(recordedBodies[0]!.length);
    expect(statuses).toEqual([]);

    // 4. Socket reset on attempt 0 retries and succeeds without clipping.
    mode = "socket-reset-then-ok";
    recordedBodies.length = 0;
    statuses.length = 0;
    const socketRecovered = (await beforeCompact(
      { reason: "threshold", preparation: prep },
      ctx,
    )) as { compaction?: { summary: string } };
    expect(socketRecovered.compaction?.summary).toContain(
      "Recovered after socket reset.",
    );
    expect(recordedBodies).toHaveLength(2);
    expect(statuses).toEqual([]);

    // 5. Plain-text HTTP 400 fails fatally on attempt 0 (no retry, no clip, no abort).
    mode = "plain-400";
    recordedBodies.length = 0;
    statuses.length = 0;
    abortCount = 0;
    await expect(
      beforeCompact({ reason: "threshold", preparation: prep }, ctx),
    ).resolves.toEqual({ cancel: true });
    expect(recordedBodies).toHaveLength(1);
    expect(statuses).toEqual([]);
    await beforeAgentStart({ type: "before_agent_start" }, ctx);
    expect(abortCount).toBe(0);
    await agentSettled({ type: "agent_settled", aborted: false }, ctx);

    // 6. Provider request timeout (timeoutMs: 120 via in-memory pi.getSettings())
    // classifies as retryable rather than user aborted and succeeds on retry.
    mode = "timeout-then-ok";
    currentTimeoutMs = 120;
    recordedBodies.length = 0;
    statuses.length = 0;
    const timeoutRecovered = (await beforeCompact(
      { reason: "threshold", preparation: prep },
      ctx,
    )) as { compaction?: { summary: string } };
    currentTimeoutMs = undefined;
    expect(timeoutRecovered.compaction?.summary).toContain(
      "Recovered after provider timeout.",
    );
    expect(recordedBodies).toHaveLength(2);
    expect(statuses).toEqual([]);

    // 7. openai-completions inline SSE error (`data: {"error": ...}` without
    // `event: error` or top-level `"type":"error"`) clips and recovers on retry.
    mode = "completions-inline-sse-overflow-then-ok";
    recordedBodies.length = 0;
    statuses.length = 0;
    const completionsRecovered = (await beforeCompact(
      { reason: "threshold", preparation: prep },
      { ...ctx, model: chatModel },
    )) as { compaction?: { summary: string } };
    expect(completionsRecovered.compaction?.summary).toContain(
      "Recovered after inline SSE overflow.",
    );
    expect(recordedBodies).toHaveLength(2);
    expect(recordedBodies[1]!.length).toBeLessThan(recordedBodies[0]!.length);
    expect(statuses).toEqual([]);
  } finally {
    for (const timer of pendingTimers) {
      clearTimeout(timer);
    }
    pendingTimers.clear();
    server.closeAllConnections?.();
    await new Promise<void>((resolve) => server.close(() => resolve()));
    await rm(tmpRoot, { recursive: true, force: true });
  }
});

it("stops and omits length-truncated Pi responses without executing tool calls", async () => {
  const root = await mkdtemp(path.join(tmpdir(), "linger-pi-incomplete-"));
  try {
    const result = await run(
      process.execPath,
      [
        "--input-type=module",
        "--eval",
        `
      import assert from "node:assert/strict";
      import { mkdirSync, writeFileSync } from "node:fs";
      import path from "node:path";
      import {
        createAgentSession,
        DefaultResourceLoader,
        SessionManager,
        SettingsManager,
      } from "@earendil-works/pi-coding-agent";
      import managedExtension, {
        INCOMPLETE_OVERFLOW_RESPONSE_ERROR,
        INCOMPLETE_RESPONSE_ERROR,
      } from ${JSON.stringify(new URL("../tools/pi-mcp.mjs", import.meta.url).href)};

      const cwd = ${JSON.stringify(root)};
      const agentDir = path.join(cwd, "agent");
      const sessionDir = path.join(cwd, "sessions");
      mkdirSync(agentDir, { recursive: true });
      mkdirSync(sessionDir, { recursive: true });
      writeFileSync(
        path.join(agentDir, "models.json"),
        JSON.stringify({
          providers: {
            localmodels: {
              baseUrl: "http://127.0.0.1:1/v1",
              api: "openai-completions",
              apiKey: "fixture",
              models: [{ id: "localmodels-byok", contextWindow: 65536, maxTokens: 16384 }],
            },
          },
        }),
      );

      const model = {
        id: "localmodels-byok",
        name: "localmodels-byok",
        api: "openai-completions",
        provider: "localmodels",
        baseUrl: "http://127.0.0.1:1/v1",
        reasoning: false,
        input: ["text"],
        cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
        contextWindow: 65536,
        maxTokens: 16384,
      };

      const observedContexts = [];
      const observedBeforeProviderPayloads = [];
      const payloadObserverExtension = (pi) => {
        pi.on("before_provider_request", (event) => {
          observedBeforeProviderPayloads.push(structuredClone(event?.payload));
          return undefined;
        });
      };

      const resourceLoader = new DefaultResourceLoader({
        cwd,
        agentDir,
        noExtensions: true,
        noSkills: true,
        noPromptTemplates: true,
        noThemes: true,
        extensionFactories: [payloadObserverExtension, managedExtension],
      });
      await resourceLoader.reload();

      const sessionManager = SessionManager.create(cwd, sessionDir);
      const settingsManager = SettingsManager.inMemory({
        retry: { enabled: true, maxRetries: 2, baseDelayMs: 1 },
        compaction: { enabled: false },
      });

      const { session } = await createAgentSession({
        cwd,
        agentDir,
        model,
        thinkingLevel: "off",
        noTools: "all",
        resourceLoader,
        sessionManager,
        settingsManager,
      });

      const scripted = [
        // 1. Output-cap length stop with truncated tool call + leaked text and a
        //    mid-stream CacheWarmer (max_tokens: 1) request.
        {
          payload: { max_tokens: 16384 },
          midStreamPayload: { max_tokens: 1 },
          message: {
            role: "assistant",
            api: model.api,
            provider: model.provider,
            model: model.id,
            stopReason: "length",
            usage: {
              input: 18,
              output: 16384,
              cacheRead: 22481,
              cacheWrite: 0,
              totalTokens: 38883,
              cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
            },
            content: [
              { type: "text", text: "leaked truncated tool payload" },
              { type: "toolCall", id: "call_truncated", name: "powershell", arguments: {} },
            ],
            timestamp: Date.now(),
          },
        },
        // 2. Output-cap length stop with plain text below modelMaxTokens plus a
        //    mid-stream CacheWarmer (max_tokens: 1) request. Ignoring mid-stream
        //    before_provider_request keeps requestMaxTokens=16384 so this stays
        //    an output-cap failure instead of being misclassified as overflow.
        {
          payload: { max_tokens: 16384 },
          midStreamPayload: { max_tokens: 1 },
          message: {
            role: "assistant",
            api: model.api,
            provider: model.provider,
            model: model.id,
            stopReason: "length",
            usage: {
              input: 120,
              output: 8000,
              cacheRead: 0,
              cacheWrite: 0,
              totalTokens: 8120,
              cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
            },
            content: [{ type: "text", text: "truncated plain answer" }],
            timestamp: Date.now(),
          },
        },
        // 3. Context-clamped requestMaxTokens < modelMaxTokens (totalTokens still
        //    below contextWindow) with truncated tool call -> classified via
        //    before_provider_request as overflow and omitted without running tools.
        {
          payload: { max_tokens: 4096 },
          message: {
            role: "assistant",
            api: model.api,
            provider: model.provider,
            model: model.id,
            stopReason: "length",
            usage: {
              input: 20000,
              output: 4096,
              cacheRead: 0,
              cacheWrite: 0,
              totalTokens: 24096,
              cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
            },
            content: [
              { type: "text", text: "overflow truncated tool payload" },
              { type: "toolCall", id: "call_overflow", name: "powershell", arguments: {} },
            ],
            timestamp: Date.now(),
          },
        },
        // 4. Context-clamped non-tool-call length stop stays stopReason="length"
        //    for Pi's overflow compaction path instead of being rewritten.
        {
          payload: { max_tokens: 4096 },
          message: {
            role: "assistant",
            api: model.api,
            provider: model.provider,
            model: model.id,
            stopReason: "length",
            usage: {
              input: 20000,
              output: 4096,
              cacheRead: 0,
              cacheWrite: 0,
              totalTokens: 24096,
              cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
            },
            content: [{ type: "text", text: "clamped non-tool reply" }],
            timestamp: Date.now(),
          },
        },
        // 5. Clean recovery turn sees none of the omitted truncated messages.
        {
          payload: { max_tokens: 16384 },
          message: {
            role: "assistant",
            api: model.api,
            provider: model.provider,
            model: model.id,
            stopReason: "stop",
            usage: {
              input: 150,
              output: 12,
              cacheRead: 0,
              cacheWrite: 0,
              totalTokens: 162,
              cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
            },
            content: [{ type: "text", text: "clean recovery answer" }],
            timestamp: Date.now(),
          },
        },
      ];

      session.agent.streamFunction = (reqModel, context, options) => {
        observedContexts.push(structuredClone(context.messages));
        const step = scripted.shift();
        assert.ok(step, "unexpected extra model request");
        const finalMessage = step.message;
        return {
          async *[Symbol.asyncIterator]() {
            await options?.onPayload?.(
              step.payload ?? { max_tokens: reqModel.maxTokens },
              reqModel,
            );
            yield { type: "start", partial: { ...finalMessage, content: [] } };
            if (step.midStreamPayload) {
              await options?.onPayload?.(step.midStreamPayload, reqModel);
            }
            yield { type: "done", reason: finalMessage.stopReason, message: finalMessage };
          },
          result: async () => finalMessage,
        };
      };

      const assistantEnds = [];
      const toolEvents = [];
      session.subscribe((event) => {
        if (event.type === "message_end" && event.message.role === "assistant") {
          assistantEnds.push(event.message);
        }
        if (event.type === "tool_execution_start" || event.type === "tool_execution_end") {
          toolEvents.push(event);
        }
      });

      // Turn 1: output-cap truncated tool call with mid-stream CacheWarmer.
      await session.prompt("check lines");
      assert.equal(observedContexts.length, 1);
      assert.equal(observedBeforeProviderPayloads.length, 2);
      assert.equal(toolEvents.length, 0);
      assert.equal(assistantEnds[0].stopReason, "error");
      assert.equal(assistantEnds[0].errorMessage, INCOMPLETE_RESPONSE_ERROR);
      assert.equal(assistantEnds[0].usage.output, 16384);
      assert.equal(
        sessionManager.buildSessionContext().messages.some((m) => m.role === "assistant"),
        false,
      );
      assert.equal(
        session.agent.state.messages.some((m) => m.role === "assistant"),
        false,
      );
      const branchAfterFirst = sessionManager.getBranch();
      const firstRaw = branchAfterFirst.find(
        (entry) => entry.type === "message" && entry.message.role === "assistant",
      );
      assert.ok(firstRaw, "raw truncated message preserved as trace");
      assert.ok(
        branchAfterFirst.some(
          (entry) =>
            entry.type === "context_edit" &&
            entry.targetId === firstRaw.id &&
            entry.replacement === null,
        ),
        "context_edit omits truncated message from future context",
      );

      // Turn 2: output-cap truncated plain text with mid-stream CacheWarmer.
      await session.prompt("try again");
      assert.equal(observedContexts.length, 2);
      assert.equal(observedBeforeProviderPayloads.length, 4);
      assert.equal(observedContexts[1].some((m) => m.role === "assistant"), false);
      assert.equal(assistantEnds[1].stopReason, "error");
      assert.equal(assistantEnds[1].errorMessage, INCOMPLETE_RESPONSE_ERROR);
      assert.equal(
        sessionManager.buildSessionContext().messages.some((m) => m.role === "assistant"),
        false,
      );

      // Turn 3: context-clamped truncated tool call emits structured overflow error
      // and is omitted without dispatching the tool call.
      await session.prompt("check lines again");
      assert.equal(observedContexts.length, 3);
      assert.equal(toolEvents.length, 0);
      assert.equal(observedContexts[2].some((m) => m.role === "assistant"), false);
      assert.equal(assistantEnds[2].stopReason, "error");
      assert.equal(assistantEnds[2].errorMessage, INCOMPLETE_OVERFLOW_RESPONSE_ERROR);
      assert.equal(
        sessionManager.buildSessionContext().messages.some((m) => m.role === "assistant"),
        false,
      );

      // Turn 4: context-clamped non-tool-call length stop stays stopReason="length".
      await session.prompt("near window");
      assert.equal(observedContexts.length, 4);
      assert.equal(observedContexts[3].some((m) => m.role === "assistant"), false);
      assert.equal(assistantEnds[3].stopReason, "length");

      // Turn 5: normal completion sees none of the three omitted truncated payloads.
      await session.prompt("short reply");
      assert.equal(observedContexts.length, 5);
      const leakedInFifth = observedContexts[4].some(
        (m) =>
          m.role === "assistant" &&
          m.content.some(
            (b) => b.type === "text" && b.text.includes("truncated"),
          ),
      );
      assert.equal(leakedInFifth, false);
      assert.equal(assistantEnds[4].stopReason, "stop");

      session.dispose();

      // Compaction-enabled session verifies AgentSession._checkCompaction() with
      // the full managedExtension (both registerIncompleteResponseGuard and
      // registerCompactionGuard): context_edit(replacement: null) suppresses
      // overflow auto-compaction/retry on truncated tool calls, while
      // non-tool-call overflows still compact & retry.
      const compactBeforeCalls = [];
      let compactionSummaryCalls = 0;
      const compactObserverExtension = (pi) => {
        pi.on("session_before_compact", (event, ctx) => {
          compactBeforeCalls.push({
            reason: event.reason,
            willRetry: event.willRetry,
          });
          ctx.modelRegistry.streamSimple = (reqModel) => {
            compactionSummaryCalls += 1;
            const summaryMessage = {
              role: "assistant",
              api: reqModel.api,
              provider: reqModel.provider,
              model: reqModel.id,
              stopReason: "stop",
              usage: {
                input: 100,
                output: 24,
                cacheRead: 0,
                cacheWrite: 0,
                totalTokens: 124,
                cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
              },
              content: [{ type: "text", text: "compacted summary" }],
              timestamp: Date.now(),
            };
            return {
              async *[Symbol.asyncIterator]() {
                yield { type: "start", partial: { ...summaryMessage, content: [] } };
                yield { type: "done", reason: "stop", message: summaryMessage };
              },
              result: async () => summaryMessage,
            };
          };
          return undefined;
        });
      };

      const compactResourceLoader = new DefaultResourceLoader({
        cwd,
        agentDir,
        noExtensions: true,
        noSkills: true,
        noPromptTemplates: true,
        noThemes: true,
        extensionFactories: [compactObserverExtension, managedExtension],
      });
      await compactResourceLoader.reload();

      const compactSessionDir = path.join(cwd, "sessions-compact");
      mkdirSync(compactSessionDir, { recursive: true });
      const compactSessionManager = SessionManager.create(cwd, compactSessionDir);
      const compactSettingsManager = SettingsManager.inMemory({
        retry: { enabled: true, maxRetries: 2, baseDelayMs: 1 },
        compaction: { enabled: true, keepRecentTokens: 50, reserveTokens: 1024 },
      });

      const { session: compactSession } = await createAgentSession({
        cwd,
        agentDir,
        model,
        thinkingLevel: "off",
        noTools: "all",
        resourceLoader: compactResourceLoader,
        sessionManager: compactSessionManager,
        settingsManager: compactSettingsManager,
      });

      let compactRequestCount = 0;
      const compactScripted = [
        // Seed turn so prepareCompaction has history to compact.
        {
          payload: { max_tokens: 16384 },
          message: {
            role: "assistant",
            api: model.api,
            provider: model.provider,
            model: model.id,
            stopReason: "stop",
            usage: {
              input: 200,
              output: 120,
              cacheRead: 0,
              cacheWrite: 0,
              totalTokens: 320,
              cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
            },
            content: [{ type: "text", text: "seed history ".repeat(40) }],
            timestamp: Date.now(),
          },
        },
        // Context-overflow truncated tool call: must NOT trigger compaction or retry.
        {
          payload: { max_tokens: 4096 },
          message: {
            role: "assistant",
            api: model.api,
            provider: model.provider,
            model: model.id,
            stopReason: "length",
            usage: {
              input: 41045,
              output: 16299,
              cacheRead: 8192,
              cacheWrite: 0,
              totalTokens: 65536,
              cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
            },
            content: [
              { type: "text", text: "overflow truncated tool payload" },
              { type: "toolCall", id: "call_compact_overflow", name: "powershell", arguments: {} },
            ],
            timestamp: Date.now(),
          },
        },
        // Non-tool-call context overflow: stays stopReason="length", triggers
        // overflow compaction + auto-retry.
        {
          payload: { max_tokens: 4096 },
          message: {
            role: "assistant",
            api: model.api,
            provider: model.provider,
            model: model.id,
            stopReason: "length",
            usage: {
              input: 65500,
              output: 0,
              cacheRead: 0,
              cacheWrite: 0,
              totalTokens: 65500,
              cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
            },
            content: [],
            timestamp: Date.now(),
          },
        },
        // Auto-retry completion after overflow compaction.
        {
          payload: { max_tokens: 16384 },
          message: {
            role: "assistant",
            api: model.api,
            provider: model.provider,
            model: model.id,
            stopReason: "stop",
            usage: {
              input: 300,
              output: 20,
              cacheRead: 0,
              cacheWrite: 0,
              totalTokens: 320,
              cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
            },
            content: [{ type: "text", text: "recovered after compaction" }],
            timestamp: Date.now(),
          },
        },
      ];

      compactSession.agent.streamFunction = (reqModel, _context, options) => {
        compactRequestCount += 1;
        const step = compactScripted.shift();
        assert.ok(step, "unexpected extra compact session request");
        const finalMessage = step.message;
        return {
          async *[Symbol.asyncIterator]() {
            await options?.onPayload?.(
              step.payload ?? { max_tokens: reqModel.maxTokens },
              reqModel,
            );
            yield { type: "start", partial: { ...finalMessage, content: [] } };
            yield { type: "done", reason: finalMessage.stopReason, message: finalMessage };
          },
          result: async () => finalMessage,
        };
      };

      const compactAssistantEnds = [];
      const compactStarts = [];
      const compactToolEvents = [];
      compactSession.subscribe((event) => {
        if (event.type === "message_end" && event.message.role === "assistant") {
          compactAssistantEnds.push(event.message);
        }
        if (event.type === "compaction_start") {
          compactStarts.push(event.reason);
        }
        if (event.type === "tool_execution_start" || event.type === "tool_execution_end") {
          compactToolEvents.push(event);
        }
      });

      await compactSession.prompt("seed prompt ".repeat(40));
      assert.equal(compactRequestCount, 1);
      assert.equal(compactStarts.length, 0);

      // Overflow truncated tool call: terminal failure, omitted, no compaction/retry.
      await compactSession.prompt("trigger overflow tool call");
      assert.equal(compactRequestCount, 2);
      assert.equal(compactToolEvents.length, 0);
      assert.equal(compactStarts.length, 0);
      assert.equal(compactBeforeCalls.length, 0);
      assert.equal(compactionSummaryCalls, 0);
      assert.equal(compactAssistantEnds[1].stopReason, "error");
      assert.equal(
        compactAssistantEnds[1].errorMessage,
        INCOMPLETE_OVERFLOW_RESPONSE_ERROR,
      );
      assert.equal(
        compactSessionManager
          .buildSessionContext()
          .messages.some(
            (m) =>
              m.role === "assistant" &&
              m.content.some(
                (b) => b.type === "text" && b.text.includes("overflow truncated"),
              ),
          ),
        false,
      );

      // Non-tool-call context overflow: compacts and retries once cleanly.
      await compactSession.prompt("trigger non-tool overflow");
      assert.equal(compactRequestCount, 4);
      assert.equal(compactionSummaryCalls, 1);
      assert.deepEqual(compactStarts, ["overflow"]);
      assert.deepEqual(compactBeforeCalls, [{ reason: "overflow", willRetry: true }]);
      assert.equal(compactAssistantEnds[2].stopReason, "length");
      assert.equal(compactAssistantEnds[3].stopReason, "stop");

      compactSession.dispose();
      console.log("incomplete response guard passed");
    `,
      ],
      {
        cwd: path.resolve(import.meta.dirname, ".."),
        env: { ...process.env, LINGER_PI_MANAGED_MCP_CONFIG: "" },
        timeout: 30_000,
      },
    );
    expect(result.stdout).toContain("incomplete response guard passed");
  } finally {
    await rm(root, { recursive: true, force: true });
  }
}, 30_000);

it("preserves tool_search for custom deferred MCP servers alongside direct computer tools in real Pi RPC", async () => {
  const root = await mkdtemp(path.join(tmpdir(), "linger-pi-mixed-mcp-"));
  const { createServer } = await import("node:http");
  let mcpServer: ReturnType<typeof createServer> | undefined;
  let llmServer: ReturnType<typeof createServer> | undefined;
  try {
    mcpServer = createServer((request, response) => {
      void (async () => {
        if (request.method === "GET" || request.method === "DELETE") {
          response.writeHead(405).end();
          return;
        }
        const isVault = request.url?.includes("/vault") ?? false;
        const chunks: Buffer[] = [];
        for await (const chunk of request) chunks.push(Buffer.from(chunk));
        const message = JSON.parse(Buffer.concat(chunks).toString("utf8")) as {
          id?: number | string;
          method?: string;
        };
        if (message.method === "notifications/initialized") {
          response.writeHead(202).end();
          return;
        }
        const reply = (result: Record<string, unknown>) => {
          response.writeHead(200, { "content-type": "application/json" });
          response.end(
            JSON.stringify({ jsonrpc: "2.0", id: message.id, result }),
          );
        };
        if (message.method === "initialize") {
          reply({
            protocolVersion: "2025-03-26",
            capabilities: { tools: { listChanged: false } },
            serverInfo: {
              name: isVault ? "fixture-vault" : "linger-local-tools",
              version: "0.0.0-test",
            },
          });
          return;
        }
        if (message.method === "tools/list") {
          reply({
            tools: isVault
              ? [
                  {
                    name: "secret_lookup",
                    description: "Look up vault secret metadata",
                    inputSchema: {
                      type: "object",
                      properties: { key: { type: "string" } },
                      required: ["key"],
                    },
                  },
                ]
              : [
                  {
                    name: "ui_exec",
                    description: "Execute UI script",
                    inputSchema: {
                      type: "object",
                      properties: { code: { type: "string" } },
                      required: ["code"],
                    },
                  },
                  {
                    name: "ui_reset",
                    description: "Reset UI state",
                    inputSchema: { type: "object", properties: {} },
                  },
                ],
          });
          return;
        }
        reply({
          isError: true,
          content: [{ type: "text", text: "unexpected call" }],
        });
      })();
    });
    await new Promise<void>((resolve) =>
      mcpServer!.listen(0, "127.0.0.1", resolve),
    );
    const mcpAddr = mcpServer.address();
    if (!mcpAddr || typeof mcpAddr === "string")
      throw new Error("MCP server did not bind TCP port");

    const llmRequests: Array<{ tools: string[]; systemPrompt: string }> = [];
    llmServer = createServer((request, response) => {
      void (async () => {
        const chunks: Buffer[] = [];
        for await (const chunk of request) chunks.push(Buffer.from(chunk));
        const body = JSON.parse(Buffer.concat(chunks).toString("utf8")) as {
          messages?: Array<{ role?: string; content?: unknown }>;
          tools?: Array<{ function?: { name?: string } }>;
        };
        const sys = body.messages?.find((m) => m.role === "system")?.content;
        llmRequests.push({
          tools: (body.tools ?? []).map((t) => t.function?.name ?? ""),
          systemPrompt:
            typeof sys === "string" ? sys : JSON.stringify(sys ?? ""),
        });
        response.writeHead(200, {
          "content-type": "text/event-stream",
          "cache-control": "no-cache",
        });
        if (llmRequests.length === 1) {
          response.end(
            `data: ${JSON.stringify({
              id: "chatcmpl-mixed-1",
              object: "chat.completion.chunk",
              choices: [
                {
                  index: 0,
                  delta: {
                    role: "assistant",
                    tool_calls: [
                      {
                        index: 0,
                        id: "call_ts_1",
                        type: "function",
                        function: {
                          name: "tool_search",
                          arguments: JSON.stringify({ query: "secret_lookup" }),
                        },
                      },
                    ],
                  },
                },
              ],
            })}\n\ndata: ${JSON.stringify({
              id: "chatcmpl-mixed-1",
              object: "chat.completion.chunk",
              choices: [{ index: 0, delta: {}, finish_reason: "tool_calls" }],
              usage: {
                prompt_tokens: 10,
                completion_tokens: 4,
                total_tokens: 14,
              },
            })}\n\ndata: [DONE]\n\n`,
          );
          return;
        }
        response.end(
          `data: ${JSON.stringify({
            id: "chatcmpl-mixed-2",
            object: "chat.completion.chunk",
            choices: [
              {
                index: 0,
                delta: { role: "assistant", content: "Vault tool loaded." },
              },
            ],
          })}\n\ndata: ${JSON.stringify({
            id: "chatcmpl-mixed-2",
            object: "chat.completion.chunk",
            choices: [{ index: 0, delta: {}, finish_reason: "stop" }],
            usage: {
              prompt_tokens: 20,
              completion_tokens: 4,
              total_tokens: 24,
            },
          })}\n\ndata: [DONE]\n\n`,
        );
      })();
    });
    await new Promise<void>((resolve) =>
      llmServer!.listen(0, "127.0.0.1", resolve),
    );
    const llmAddr = llmServer.address();
    if (!llmAddr || typeof llmAddr === "string")
      throw new Error("LLM server did not bind TCP port");

    const agentDir = path.join(root, "agent");
    await mkdir(agentDir, { recursive: true });
    await writeFile(
      path.join(agentDir, "models.json"),
      JSON.stringify({
        providers: {
          localmodels: {
            baseUrl: `http://127.0.0.1:${llmAddr.port}/v1`,
            api: "openai-completions",
            apiKey: "test-key",
            models: [{ id: "test-qwen" }],
          },
        },
      }),
      { mode: 0o600 },
    );

    const mcpConfigPath = path.join(root, "linger-mcp.json");
    await writeFile(
      mcpConfigPath,
      JSON.stringify({
        mcpServers: {
          computer: {
            type: "http",
            url: `http://127.0.0.1:${mcpAddr.port}/mcp/computer`,
          },
          vault: {
            type: "http",
            url: `http://127.0.0.1:${mcpAddr.port}/mcp/vault`,
            exposure: "deferred",
            description: "Deferred vault lookup tools",
          },
        },
      }),
      { mode: 0o600 },
    );
    const systemPromptPath = path.join(root, "prompt.md");
    await writeFile(systemPromptPath, "Base prompt", { mode: 0o600 });

    const piCliPath = fileURLToPath(
      new URL(
        "../node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js",
        import.meta.url,
      ),
    );
    const piMcpPath = fileURLToPath(
      new URL("../tools/pi-mcp.mjs", import.meta.url),
    );
    const shellTool = process.platform === "win32" ? "powershell" : "bash";

    const { spawn } = await import("node:child_process");
    const child = spawn(
      process.execPath,
      [
        piCliPath,
        "--mode",
        "rpc",
        "--no-session",
        "--system-prompt",
        systemPromptPath,
        "--model",
        "localmodels/test-qwen",
        "--extension",
        piMcpPath,
        "--tools",
        `read,${shellTool},edit,write,grep,find,ls,tool_search,mcp__*`,
      ],
      {
        cwd: root,
        env: {
          ...process.env,
          PI_CODING_AGENT_DIR: agentDir,
          LINGER_PI_MANAGED_MCP_CONFIG: mcpConfigPath,
        },
        stdio: ["pipe", "pipe", "pipe"],
      },
    );

    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (chunk: Buffer) => {
      stdout += chunk.toString("utf8");
    });
    child.stderr.on("data", (chunk: Buffer) => {
      stderr += chunk.toString("utf8");
    });

    const waitForSettled = () =>
      new Promise<Record<string, unknown>>((resolve, reject) => {
        const timer = setTimeout(
          () =>
            reject(
              new Error(
                `Timed out waiting for agent_settled. stdout=${stdout} stderr=${stderr}`,
              ),
            ),
          15_000,
        );
        const check = () => {
          for (const raw of stdout.split("\n")) {
            if (!raw.trim()) continue;
            try {
              const parsed = JSON.parse(raw) as Record<string, unknown>;
              if (parsed.type === "agent_settled") {
                clearTimeout(timer);
                child.stdout.off("data", check);
                resolve(parsed);
                return;
              }
            } catch {
              // ignore partial line
            }
          }
        };
        child.stdout.on("data", check);
        check();
      });

    child.stdin.write(
      JSON.stringify({ id: "1", type: "prompt", message: "Check vault" }) +
        "\n",
    );
    const settled = await waitForSettled();
    expect(settled.aborted).toBe(false);
    child.stdin.end();
    await new Promise<void>((resolve) => child.once("exit", () => resolve()));

    expect(llmRequests).toHaveLength(2);
    expect(llmRequests[0]!.tools).toEqual([
      "read",
      shellTool,
      "edit",
      "write",
      "grep",
      "find",
      "ls",
      "tool_search",
      "mcp__computer__ui_exec",
      "mcp__computer__ui_reset",
    ]);
    expect(llmRequests[0]!.systemPrompt).toContain("vault (tool_search):");
    expect(llmRequests[0]!.systemPrompt).not.toContain(
      "computer (tool_search):",
    );
    expect(llmRequests[1]!.tools).toEqual([
      "read",
      shellTool,
      "edit",
      "write",
      "grep",
      "find",
      "ls",
      "tool_search",
      "mcp__computer__ui_exec",
      "mcp__computer__ui_reset",
      "mcp__vault__secret_lookup",
    ]);

    const kvStatuses = stdout
      .split("\n")
      .filter((line) => line.trim().length > 0)
      .flatMap((line) => {
        try {
          const frame = JSON.parse(line) as Record<string, unknown>;
          if (
            frame.type === "extension_ui_request" &&
            frame.method === "setStatus" &&
            frame.statusKey === "linger.kv_cache" &&
            typeof frame.statusText === "string"
          ) {
            return [JSON.parse(frame.statusText) as Record<string, unknown>];
          }
        } catch {
          // ignore non-JSON line
        }
        return [];
      });
    expect(kvStatuses).toEqual([
      expect.objectContaining({
        turnIndex: 0,
        deferredToolsLoaded: false,
      }),
      expect.objectContaining({
        turnIndex: 1,
        deferredToolsLoaded: true,
      }),
    ]);
  } finally {
    if (mcpServer) {
      await new Promise<void>((resolve) => mcpServer!.close(() => resolve()));
    }
    if (llmServer) {
      await new Promise<void>((resolve) => llmServer!.close(() => resolve()));
    }
    await rm(root, { recursive: true, force: true });
  }
}, 30_000);

it("strips tool_search and sorts late-connecting direct MCP servers before Turn 1 and Turn 2 in real Pi RPC", async () => {
  const root = await mkdtemp(path.join(tmpdir(), "linger-pi-late-direct-"));
  const { createServer } = await import("node:http");
  let mcpServer: ReturnType<typeof createServer> | undefined;
  let llmServer: ReturnType<typeof createServer> | undefined;
  try {
    let turn0StartedResolve: (() => void) | undefined;
    const turn0Started = new Promise<void>((resolve) => {
      turn0StartedResolve = resolve;
    });
    let alphaToolsListedResolve: (() => void) | undefined;
    const alphaToolsListed = new Promise<void>((resolve) => {
      alphaToolsListedResolve = resolve;
    });

    mcpServer = createServer((request, response) => {
      void (async () => {
        if (request.method === "GET" || request.method === "DELETE") {
          response.writeHead(405).end();
          return;
        }
        const isAlpha = request.url?.includes("/alpha") ?? false;
        const chunks: Buffer[] = [];
        for await (const chunk of request) chunks.push(Buffer.from(chunk));
        const message = JSON.parse(Buffer.concat(chunks).toString("utf8")) as {
          id?: number | string;
          method?: string;
        };
        if (message.method === "notifications/initialized") {
          response.writeHead(202).end();
          return;
        }
        const reply = (result: Record<string, unknown>) => {
          response.writeHead(200, { "content-type": "application/json" });
          response.end(
            JSON.stringify({ jsonrpc: "2.0", id: message.id, result }),
          );
        };
        if (message.method === "initialize") {
          reply({
            protocolVersion: "2025-03-26",
            capabilities: { tools: { listChanged: false } },
            serverInfo: {
              name: isAlpha ? "fixture-alpha" : "linger-local-tools",
              version: "0.0.0-test",
            },
          });
          return;
        }
        if (message.method === "tools/list") {
          if (isAlpha) {
            // Hold tools/list until Turn 0's LLM request arrives (guaranteeing
            // waitForDirectServers has already timed out regardless of CI load)
            // so /alpha registers via mcpPi.registerTool strictly mid-Turn-0.
            await turn0Started;
            reply({
              tools: [
                {
                  name: "ping",
                  description: "Ping alpha server",
                  inputSchema: { type: "object", properties: {} },
                },
              ],
            });
            setTimeout(() => alphaToolsListedResolve?.(), 50);
            return;
          }
          reply({
            tools: [
              {
                name: "ui_exec",
                description: "Execute UI script",
                inputSchema: {
                  type: "object",
                  properties: { code: { type: "string" } },
                  required: ["code"],
                },
              },
              {
                name: "ui_reset",
                description: "Reset UI state",
                inputSchema: { type: "object", properties: {} },
              },
            ],
          });
          return;
        }
        if (message.method === "tools/call") {
          reply({
            content: [{ type: "text", text: isAlpha ? "pong" : "ui-ok" }],
          });
          return;
        }
        reply({
          isError: true,
          content: [{ type: "text", text: "unexpected call" }],
        });
      })();
    });
    await new Promise<void>((resolve) =>
      mcpServer!.listen(0, "127.0.0.1", resolve),
    );
    const mcpAddr = mcpServer.address();
    if (!mcpAddr || typeof mcpAddr === "string")
      throw new Error("MCP server did not bind TCP port");

    const llmRequests: string[][] = [];
    llmServer = createServer((request, response) => {
      void (async () => {
        const chunks: Buffer[] = [];
        for await (const chunk of request) chunks.push(Buffer.from(chunk));
        const body = JSON.parse(Buffer.concat(chunks).toString("utf8")) as {
          tools?: Array<{ function?: { name?: string } }>;
        };
        llmRequests.push((body.tools ?? []).map((t) => t.function?.name ?? ""));
        response.writeHead(200, {
          "content-type": "text/event-stream",
          "cache-control": "no-cache",
        });
        if (llmRequests.length === 1) {
          // Release /alpha's tools/list now that Turn 0 is in flight, then
          // hold Turn 0's SSE response until /alpha finishes registerTool.
          turn0StartedResolve?.();
          await alphaToolsListed;
          response.end(
            `data: ${JSON.stringify({
              id: "chatcmpl-late-0",
              object: "chat.completion.chunk",
              choices: [
                {
                  index: 0,
                  delta: {
                    role: "assistant",
                    tool_calls: [
                      {
                        index: 0,
                        id: "call_ui_0",
                        type: "function",
                        function: {
                          name: "mcp__computer__ui_exec",
                          arguments: JSON.stringify({ code: "return 1;" }),
                        },
                      },
                    ],
                  },
                },
              ],
            })}\n\ndata: ${JSON.stringify({
              id: "chatcmpl-late-0",
              object: "chat.completion.chunk",
              choices: [{ index: 0, delta: {}, finish_reason: "tool_calls" }],
              usage: {
                prompt_tokens: 10,
                completion_tokens: 4,
                total_tokens: 14,
              },
            })}\n\ndata: [DONE]\n\n`,
          );
          return;
        }
        if (llmRequests.length === 2) {
          response.end(
            `data: ${JSON.stringify({
              id: "chatcmpl-late-1",
              object: "chat.completion.chunk",
              choices: [
                {
                  index: 0,
                  delta: {
                    role: "assistant",
                    tool_calls: [
                      {
                        index: 0,
                        id: "call_alpha_1",
                        type: "function",
                        function: {
                          name: "mcp__alpha__ping",
                          arguments: JSON.stringify({}),
                        },
                      },
                    ],
                  },
                },
              ],
            })}\n\ndata: ${JSON.stringify({
              id: "chatcmpl-late-1",
              object: "chat.completion.chunk",
              choices: [{ index: 0, delta: {}, finish_reason: "tool_calls" }],
              usage: {
                prompt_tokens: 15,
                completion_tokens: 4,
                total_tokens: 19,
              },
            })}\n\ndata: [DONE]\n\n`,
          );
          return;
        }
        response.end(
          `data: ${JSON.stringify({
            id: "chatcmpl-late-2",
            object: "chat.completion.chunk",
            choices: [
              {
                index: 0,
                delta: { role: "assistant", content: "All done." },
              },
            ],
          })}\n\ndata: ${JSON.stringify({
            id: "chatcmpl-late-2",
            object: "chat.completion.chunk",
            choices: [{ index: 0, delta: {}, finish_reason: "stop" }],
            usage: {
              prompt_tokens: 20,
              completion_tokens: 3,
              total_tokens: 23,
            },
          })}\n\ndata: [DONE]\n\n`,
        );
      })();
    });
    await new Promise<void>((resolve) =>
      llmServer!.listen(0, "127.0.0.1", resolve),
    );
    const llmAddr = llmServer.address();
    if (!llmAddr || typeof llmAddr === "string")
      throw new Error("LLM server did not bind TCP port");

    const agentDir = path.join(root, "agent");
    await mkdir(agentDir, { recursive: true });
    await writeFile(
      path.join(agentDir, "models.json"),
      JSON.stringify({
        providers: {
          localmodels: {
            baseUrl: `http://127.0.0.1:${llmAddr.port}/v1`,
            api: "openai-completions",
            apiKey: "test-key",
            models: [{ id: "test-qwen" }],
          },
        },
      }),
      { mode: 0o600 },
    );

    const mcpConfigPath = path.join(root, "linger-mcp.json");
    await writeFile(
      mcpConfigPath,
      JSON.stringify({
        mcpServers: {
          alpha: {
            type: "http",
            url: `http://127.0.0.1:${mcpAddr.port}/mcp/alpha`,
          },
          computer: {
            type: "http",
            url: `http://127.0.0.1:${mcpAddr.port}/mcp/computer`,
          },
        },
      }),
      { mode: 0o600 },
    );
    const systemPromptPath = path.join(root, "prompt.md");
    await writeFile(systemPromptPath, "Base prompt", { mode: 0o600 });

    const piCliPath = fileURLToPath(
      new URL(
        "../node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js",
        import.meta.url,
      ),
    );
    const piMcpPath = fileURLToPath(
      new URL("../tools/pi-mcp.mjs", import.meta.url),
    );
    const shellTool = process.platform === "win32" ? "powershell" : "bash";

    const { spawn } = await import("node:child_process");
    const child = spawn(
      process.execPath,
      [
        piCliPath,
        "--mode",
        "rpc",
        "--no-session",
        "--system-prompt",
        systemPromptPath,
        "--model",
        "localmodels/test-qwen",
        "--extension",
        piMcpPath,
        "--tools",
        `read,${shellTool},edit,write,grep,find,ls,tool_search,mcp__*`,
      ],
      {
        cwd: root,
        env: {
          ...process.env,
          PI_CODING_AGENT_DIR: agentDir,
          LINGER_PI_MANAGED_MCP_CONFIG: mcpConfigPath,
        },
        stdio: ["pipe", "pipe", "pipe"],
      },
    );

    let stdout = "";
    let stderr = "";
    const answeredReviews = new Set<string>();
    child.stdout.on("data", (chunk: Buffer) => {
      stdout += chunk.toString("utf8");
      for (const raw of stdout.split("\n")) {
        if (!raw.trim()) continue;
        try {
          const parsed = JSON.parse(raw) as Record<string, unknown>;
          if (
            parsed.type === "extension_ui_request" &&
            parsed.method === "input" &&
            parsed.title === "linger.permission_review" &&
            typeof parsed.id === "string" &&
            !answeredReviews.has(parsed.id)
          ) {
            answeredReviews.add(parsed.id);
            child.stdin.write(
              JSON.stringify({
                type: "extension_ui_response",
                id: parsed.id,
                value: JSON.stringify({ allow: true }),
              }) + "\n",
            );
          }
        } catch {
          // ignore partial line
        }
      }
    });
    child.stderr.on("data", (chunk: Buffer) => {
      stderr += chunk.toString("utf8");
    });

    const waitForSettled = () =>
      new Promise<Record<string, unknown>>((resolve, reject) => {
        const timer = setTimeout(
          () =>
            reject(
              new Error(
                `Timed out waiting for agent_settled. stdout=${stdout} stderr=${stderr}`,
              ),
            ),
          25_000,
        );
        const check = () => {
          for (const raw of stdout.split("\n")) {
            if (!raw.trim()) continue;
            try {
              const parsed = JSON.parse(raw) as Record<string, unknown>;
              if (parsed.type === "agent_settled") {
                clearTimeout(timer);
                child.stdout.off("data", check);
                resolve(parsed);
                return;
              }
            } catch {
              // ignore partial line
            }
          }
        };
        child.stdout.on("data", check);
        check();
      });

    child.stdin.write(
      JSON.stringify({ id: "1", type: "prompt", message: "Run late test" }) +
        "\n",
    );
    const settled = await waitForSettled();
    expect(settled.aborted).toBe(false);
    child.stdin.end();
    await new Promise<void>((resolve) => child.once("exit", () => resolve()));

    expect(llmRequests).toHaveLength(3);
    expect(llmRequests[0]).toEqual([
      "read",
      shellTool,
      "edit",
      "write",
      "grep",
      "find",
      "ls",
      "mcp__computer__ui_exec",
      "mcp__computer__ui_reset",
    ]);
    // Both Turn 1 (immediately after late >10s registerTool, before turn_start)
    // and Turn 2 omit tool_search completely while Pi's transcript toolsAdded
    // delta appends mcp__alpha__ping after Turn 0's prefix.
    const expectedAfterAlpha = [
      "read",
      shellTool,
      "edit",
      "write",
      "grep",
      "find",
      "ls",
      "mcp__computer__ui_exec",
      "mcp__computer__ui_reset",
      "mcp__alpha__ping",
    ];
    expect(llmRequests[1]).not.toContain("tool_search");
    expect(llmRequests[1]).toEqual(expectedAfterAlpha);
    expect(llmRequests[2]).toEqual(expectedAfterAlpha);
  } finally {
    if (mcpServer) {
      await new Promise<void>((resolve) => mcpServer!.close(() => resolve()));
    }
    if (llmServer) {
      await new Promise<void>((resolve) => llmServer!.close(() => resolve()));
    }
    await rm(root, { recursive: true, force: true });
  }
}, 35_000);

it("redacts secrets in occlusion errors and enforces label-guard, dialog-preemption, deadline, detach, and page-close checks in patched Playwright MCP", async (ctx) => {
  const secretRoot = await mkdtemp(path.join(tmpdir(), "linger-pw-preclick-"));
  let srv: Server | null = null;
  const sseClients = new Set<{
    write: (chunk: string) => void;
    end: () => void;
  }>();
  const broadcast = (event: string) => {
    for (const client of sseClients) {
      client.write(`data: ${event}\n\n`);
    }
  };
  const longSecret = "LONG_SECRET_" + "X".repeat(69);
  expect(longSecret.length).toBe(81);
  try {
    const profileDir = path.join(secretRoot, "profile");
    await mkdir(profileDir, { recursive: true });
    const secretsFile = path.join(secretRoot, "secrets.env");
    await writeFile(
      secretsFile,
      `demo=SAMPLE_MARKER\nlong=${longSecret}\nnotdisp=not_dispatched\n`,
      { mode: 0o600 },
    );
    const configFile = path.join(secretRoot, "mcp-config.json");
    await writeFile(
      configFile,
      JSON.stringify({ snapshot: { mode: "full" } }),
      { mode: 0o600 },
    );

    const port = await new Promise<number>((resolve, reject) => {
      srv = createServer((req, res) => {
        if (req.url === "/events") {
          res.writeHead(200, {
            "content-type": "text/event-stream",
            "cache-control": "no-cache",
            connection: "keep-alive",
          });
          res.write(": connected\n\n");
          sseClients.add(res);
          req.on("close", () => sseClients.delete(res));
          return;
        }
        res.writeHead(200, { "content-type": "text/html; charset=utf-8" });
        if (req.url === "/secret-modal") {
          res.end(
            `<!doctype html><title>Secret Modal</title><style>.m{position:fixed;inset:0;background:rgba(0,0,0,.5);z-index:10}#d{position:fixed;left:12px;top:12px}#save{position:fixed;left:160px;top:160px;width:120px;height:40px}</style><div class="m" role="dialog" aria-label="SAMPLE_MARKER"><button id="d">Dismiss SAMPLE_MARKER</button></div><button id="save">Save</button>`,
          );
          return;
        }
        if (req.url === "/long-secret-modal") {
          res.end(
            `<!doctype html><title>Long Secret</title><style>.m{position:fixed;inset:0;background:rgba(0,0,0,.5);z-index:10}#d{position:fixed;left:12px;top:12px}#save{position:fixed;left:160px;top:160px;width:120px;height:40px}</style><div class="m" role="dialog" aria-label="${longSecret}"><button id="d">Close ${longSecret}</button></div><button id="save">Save</button>`,
          );
          return;
        }
        if (req.url === "/label-alert") {
          res.end(
            `<!doctype html><title>Label Alert</title><style>.box{position:relative;display:inline-block;width:140px;height:32px}.box input{position:absolute;inset:0;margin:0;width:100%;height:100%}.box label{position:absolute;inset:0;display:flex;align-items:center;justify-content:center;background:#eef}</style><span class="box"><input id="c" type="checkbox"><label for="c" onclick="alert('LabelAlert')"><span>Alert Label</span></label></span><button id="sib" type="button" onclick="window.__sibClicks=(window.__sibClicks||0)+1">Sibling After Alert</button>`,
          );
          return;
        }
        if (req.url === "/label-iframe-parent") {
          res.end(
            `<!doctype html><title>Parent Frame</title><style>#ov{position:fixed;inset:0;z-index:20;background:rgba(0,0,0,.35)}iframe{position:fixed;left:20px;top:20px;width:220px;height:80px;border:0}</style><iframe src="/label-iframe-child"></iframe><div id="ov" role="dialog" aria-label="Parent Cover" onclick="window.__pClicks=(window.__pClicks||0)+1"></div>`,
          );
          return;
        }
        if (req.url === "/label-iframe-child") {
          res.end(
            `<!doctype html><style>.box{position:relative;display:inline-block;width:140px;height:32px}.box input{position:absolute;inset:0;margin:0;width:100%;height:100%}.box label{position:absolute;inset:0;display:flex;align-items:center;justify-content:center;background:#eef}</style><span class="box"><input id="c" type="checkbox"><label for="c"><span>Frame Check</span></label></span>`,
          );
          return;
        }
        if (req.url === "/label-overlapped-by-control") {
          res.end(
            `<!doctype html><title>Label Overlapped By Control</title><style>.box{position:relative;display:inline-block;width:140px;height:32px}.box label{position:absolute;inset:0;z-index:1;display:flex;align-items:center;justify-content:center;background:#eef}.box input{position:absolute;inset:0;margin:0;width:100%;height:100%;z-index:2;opacity:0.5}</style><span class="box"><label id="lbl" for="c">Control Over Label</label><input id="c" type="checkbox"></span>`,
          );
          return;
        }
        if (req.url === "/label-preempt") {
          res.end(
            `<!doctype html><title>Label Preempt</title><script>window.__armed=true;window.__inAssociatedLabelClick=false;window.addEventListener("keydown",(e)=>{if(e.key==="Shift"&&window.__armed){window.__armed=false;window.__inAssociatedLabelClick=true;alert("LabelPreempt");}});</script><style>.box{position:relative;display:inline-block;width:140px;height:32px}.box input{position:absolute;inset:0;margin:0;width:100%;height:100%}.box label{position:absolute;inset:0;display:flex;align-items:center;justify-content:center;background:#eef}</style><span class="box"><input id="c" type="checkbox"><label for="c"><span>Preempt Label</span></label></span><button id="sib" type="button" onclick="window.__sibClicks=(window.__sibClicks||0)+1;window.__sibAlt=Boolean(event.altKey);window.__sibShift=Boolean(event.shiftKey)">Sibling Ok</button>`,
          );
          return;
        }
        if (req.url === "/label-race-blocked") {
          res.end(
            `<!doctype html><title>Label Race Blocked</title><script>window.__lateOvClicks=0;window.addEventListener("keydown",(e)=>{if(e.key==="Shift"){document.getElementById("late-ov").style.display="block";}});</script><style>.box{position:relative;display:inline-block;width:140px;height:32px}.box input{position:absolute;inset:0;margin:0;width:100%;height:100%}.box label{position:absolute;inset:0;display:flex;align-items:center;justify-content:center;background:#eef}#late-ov{display:none;position:fixed;inset:0;z-index:20;background:rgba(0,0,0,.35)}</style><span class="box"><input id="c" type="checkbox"><label for="c"><span>Race Blocked Label</span></label></span><div id="late-ov" onclick="window.__lateOvClicks++"></div>`,
          );
          return;
        }
        if (req.url === "/label-race-parent") {
          res.end(
            `<!doctype html><title>Label Race Parent</title><script>window.__latePClicks=0;window.showLateOverlay=()=>{document.getElementById("late-p-ov").style.display="block";};window.addEventListener("keydown",(e)=>{if(e.key==="Shift")window.showLateOverlay();});</script><style>iframe{position:fixed;left:20px;top:20px;width:220px;height:80px;border:0}#late-p-ov{display:none;position:fixed;inset:0;z-index:20;background:rgba(0,0,0,.35)}</style><iframe src="/label-race-child"></iframe><div id="late-p-ov" onclick="window.__latePClicks++"></div>`,
          );
          return;
        }
        if (req.url === "/label-race-child") {
          res.end(
            `<!doctype html><script>window.addEventListener("keydown",(e)=>{if(e.key==="Shift"&&window.parent&&window.parent.showLateOverlay)window.parent.showLateOverlay();});</script><style>.box{position:relative;display:inline-block;width:140px;height:32px}.box input{position:absolute;inset:0;margin:0;width:100%;height:100%}.box label{position:absolute;inset:0;display:flex;align-items:center;justify-content:center;background:#eef}</style><span class="box"><input id="c" type="checkbox"><label for="c"><span>Race Frame Label</span></label></span>`,
          );
          return;
        }
        if (req.url === "/dup-page-closed") {
          res.end(
            `<!doctype html><title>Dup</title><button id="a">Page closed</button><button id="b">Page closed</button>`,
          );
          return;
        }
        if (req.url === "/preempt") {
          res.end(
            `<!doctype html><title>Dialog Preempt</title><button id="target">Hidden Target</button><div id="clicks">0</div><script>let n=0;document.getElementById("target").onclick=()=>{n++;document.getElementById("clicks").textContent=String(n);};const es=new EventSource("/events");es.onmessage=(e)=>{if(e.data==="hide")document.getElementById("target").style.display="none";if(e.data==="alert")alert("Preempt");};</script>`,
          );
          return;
        }
        if (req.url === "/detach-wait") {
          res.end(
            `<!doctype html><title>Detach Wait</title><style>#save{position:fixed;left:40px;top:120px;width:120px;height:40px}#cover{position:fixed;left:20px;top:100px;width:180px;height:80px;z-index:20;background:rgba(0,0,0,.4)}</style><button id="save">Save</button><div id="cover" role="dialog" aria-label="Cover"><button id="close">Close Cover</button></div><script>const es=new EventSource("/events");es.onmessage=(e)=>{if(e.data==="detach"){const el=document.getElementById("save");if(el)el.remove();}};</script>`,
          );
          return;
        }
        if (req.url === "/slow-query") {
          res.end(
            `<!doctype html><title>Slow Query</title><button id="target">Slow Target</button><div id="clicks">0</div><script>let n=0;document.getElementById("target").onclick=()=>{n++;document.getElementById("clicks").textContent=String(n);};const es=new EventSource("/events");es.onmessage=(e)=>{if(e.data==="stall-alert"){const end=Date.now()+220;while(Date.now()<end){}alert("QueryPreempt");}if(e.data==="stall-only"){const end=Date.now()+1850;while(Date.now()<end){}}};</script>`,
          );
          return;
        }
        if (req.url === "/close-parent") {
          res.end(
            `<!doctype html><title>Close Parent</title><button id="open" onclick="window.open('/close-child','_blank')">Open Child</button>`,
          );
          return;
        }
        res.end(
          `<!doctype html><title>Close Child</title><style>#save{position:fixed;left:40px;top:120px;width:120px;height:40px}#cover{position:fixed;left:20px;top:100px;width:180px;height:80px;z-index:20;background:rgba(0,0,0,.4)}</style><button id="save">Save</button><div id="cover" role="dialog" aria-label="Cover"><button id="close">Close Cover</button></div><script>const es=new EventSource("/events");es.onmessage=(e)=>{if(e.data==="close")window.close();};</script>`,
        );
      });
      srv.on("error", reject);
      srv.listen(0, "127.0.0.1", () => {
        const addr = srv!.address();
        resolve(typeof addr === "object" && addr ? addr.port : 0);
      });
    });

    const chromeCandidates = [
      "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
      "/usr/bin/google-chrome",
      "/usr/bin/chromium",
      "/usr/bin/chromium-browser",
    ];
    let chromeExe = "";
    for (const c of chromeCandidates) {
      const ok = await access(c, fsConstants.X_OK).then(
        () => true,
        () => false,
      );
      if (ok) {
        chromeExe = c;
        break;
      }
    }
    if (!chromeExe) {
      ctx.skip();
      return;
    }

    const mcpCli = fileURLToPath(
      new URL("../node_modules/@playwright/mcp/cli.js", import.meta.url),
    );
    const { spawn } = await import("node:child_process");
    const child = spawn(
      process.execPath,
      [
        mcpCli,
        "--headless",
        "--user-data-dir",
        profileDir,
        "--executable-path",
        chromeExe,
        "--config",
        configFile,
        "--output-dir",
        secretRoot,
        "--secrets",
        secretsFile,
      ],
      { cwd: secretRoot, stdio: ["pipe", "pipe", "pipe"] },
    );
    let buf = "";
    let stderrBuf = "";
    child.stderr.on("data", (chunk: Buffer) => {
      stderrBuf += chunk.toString("utf8");
    });
    const responses = new Map<number, Record<string, unknown>>();
    let notify: (() => void) | null = null;
    child.stdout.on("data", (chunk: Buffer) => {
      buf += chunk.toString("utf8");
      let idxLine: number;
      while ((idxLine = buf.indexOf("\n")) >= 0) {
        const line = buf.slice(0, idxLine).trim();
        buf = buf.slice(idxLine + 1);
        if (!line) continue;
        try {
          const msg = JSON.parse(line) as Record<string, unknown>;
          if (typeof msg.id === "number") {
            responses.set(msg.id, msg);
            notify?.();
          }
        } catch {
          // ignore non-json
        }
      }
    });
    let reqId = 0;
    const rpc = async (method: string, params: Record<string, unknown>) => {
      const id = ++reqId;
      child.stdin.write(
        JSON.stringify({ jsonrpc: "2.0", id, method, params }) + "\n",
      );
      const deadline = Date.now() + 12_000;
      while (!responses.has(id)) {
        if (child.exitCode !== null) {
          throw new Error(
            `MCP exited (${child.exitCode}) during ${method}: ${stderrBuf}`,
          );
        }
        if (Date.now() > deadline) {
          throw new Error(`MCP RPC timeout: ${method}`);
        }
        await new Promise<void>((r) => {
          notify = r;
          setTimeout(r, 20);
        });
      }
      return responses.get(id)! as {
        result?: Record<string, unknown>;
        error?: unknown;
      };
    };

    const readSnapText = async (res: { result?: Record<string, unknown> }) => {
      const raw = String(
        ((res.result?.content as Array<{ text?: string }>) ?? [])[0]?.text ??
          "",
      );
      const link = raw.match(/\[Snapshot\]\(([^)]+)\)/);
      if (link?.[1]) {
        return await readFile(path.resolve(secretRoot, link[1]), "utf8");
      }
      return raw;
    };

    const waitSseClient = async () => {
      const deadline = Date.now() + 5_000;
      while (sseClients.size === 0 && Date.now() < deadline) {
        await new Promise((r) => setTimeout(r, 15));
      }
      expect(sseClients.size).toBeGreaterThan(0);
    };

    try {
      await rpc("initialize", {
        protocolVersion: "2024-11-05",
        capabilities: {},
        clientInfo: { name: "test", version: "1.0" },
      });

      // Verify browser_click advertises boolean force property in schema.
      const listed = await rpc("tools/list", {});
      const tools =
        (listed.result?.tools as Array<{
          name: string;
          inputSchema?: { properties?: Record<string, unknown> };
        }>) ?? [];
      const clickTool = tools.find((t) => t.name === "browser_click");
      expect(clickTool?.inputSchema?.properties?.force).toMatchObject({
        type: "boolean",
      });

      // Short secret SAMPLE_MARKER must be redacted in error text, occluder, and snapshot,
      // while protocol enum outcome="not_dispatched" stays intact even when a secret matches it.
      const nav = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: { url: `http://127.0.0.1:${port}/secret-modal` },
      });
      const navText = await readSnapText(nav);
      const saveMatch = navText.match(/button "Save" \[ref=((?:f\d+)?e\d+)\]/);
      expect(saveMatch).not.toBeNull();
      const occ = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: saveMatch![1] },
      });
      expect(occ.result?.isError).toBe(true);
      const occText = String(
        ((occ.result?.content as Array<{ text?: string }>) ?? [])[0]?.text ??
          "",
      );
      const occStruct = occ.result?.structuredContent as {
        outcome?: string;
        code?: string;
        snapshot?: string;
        occluder?: { name?: string; actions?: Array<{ name?: string }> };
      };
      expect(occStruct?.outcome).toBe("not_dispatched");
      expect(occStruct?.code).toBe("COMPUTER_TARGET_OCCLUDED");
      expect(occText).toContain("<secret>demo</secret>");
      expect(occText).not.toContain("SAMPLE_MARKER");
      expect(occStruct?.occluder?.name).toBe("<secret>demo</secret>");
      expect(occStruct?.occluder?.actions?.[0]?.name).toBe(
        "Dismiss <secret>demo</secret>",
      );
      expect(occStruct?.snapshot).toContain("<secret>demo</secret>");
      expect(JSON.stringify(occStruct)).not.toContain("SAMPLE_MARKER");

      // 81-char secret marker must be redacted BEFORE truncation to 80 chars.
      const navLong = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: { url: `http://127.0.0.1:${port}/long-secret-modal` },
      });
      const navLongText = await readSnapText(navLong);
      const saveLong = navLongText.match(
        /button "Save" \[ref=((?:f\d+)?e\d+)\]/,
      );
      expect(saveLong).not.toBeNull();
      const occLong = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: saveLong![1] },
      });
      expect(occLong.result?.isError).toBe(true);
      const occLongText = String(
        ((occLong.result?.content as Array<{ text?: string }>) ?? [])[0]
          ?.text ?? "",
      );
      const occLongStruct = occLong.result?.structuredContent as {
        outcome?: string;
        code?: string;
        snapshot?: string;
        occluder?: { name?: string; actions?: Array<{ name?: string }> };
      };
      expect(occLongStruct?.outcome).toBe("not_dispatched");
      expect(occLongStruct?.code).toBe("COMPUTER_TARGET_OCCLUDED");
      expect(occLongText).toContain("<secret>long</secret>");
      expect(occLongText).not.toContain("LONG_SECRET_");
      expect(occLongStruct?.occluder?.name).toBe("<secret>long</secret>");
      expect(occLongStruct?.occluder?.actions?.[0]?.name).toBe(
        "Close <secret>long</secret>",
      );
      expect(JSON.stringify(occLongStruct)).not.toContain("LONG_SECRET_");

      // Associated label whose onclick opens alert() must synchronously disarm its
      // capture listeners before onclick runs so sibling clicks are never blocked.
      const navLblAlert = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: { url: `http://127.0.0.1:${port}/label-alert` },
      });
      const navLblAlertText = await readSnapText(navLblAlert);
      const chkAlert = navLblAlertText.match(
        /checkbox "Alert Label" \[ref=((?:f\d+)?e\d+)\]/,
      );
      const sibAlert = navLblAlertText.match(
        /button "Sibling After Alert" \[ref=((?:f\d+)?e\d+)\]/,
      );
      expect(chkAlert).not.toBeNull();
      expect(sibAlert).not.toBeNull();
      await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: chkAlert![1] },
      });
      await rpc("tools/call", {
        name: "browser_handle_dialog",
        arguments: { accept: true },
      });
      const sibAlertRes = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: sibAlert![1] },
      });
      expect(sibAlertRes.result?.isError).not.toBe(true);
      const capCheck = await rpc("tools/call", {
        name: "browser_evaluate",
        arguments: {
          function:
            '() => ({ sibClicks: window.__sibClicks || 0, checked: Boolean(document.getElementById("c")?.checked) })',
        },
      });
      const capText = String(
        ((capCheck.result?.content as Array<{ text?: string }>) ?? [])[0]
          ?.text ?? "",
      );
      expect(capText).toContain('"sibClicks": 1');
      expect(capText).toContain('"checked": true');

      // Associated label inside an iframe covered by a parent-page overlay must
      // fail with COMPUTER_TARGET_OCCLUDED and zero parent overlay clicks.
      const navLblFrame = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: { url: `http://127.0.0.1:${port}/label-iframe-parent` },
      });
      const navLblFrameText = await readSnapText(navLblFrame);
      const chkFrame = navLblFrameText.match(
        /checkbox "Frame Check" \[ref=((?:f\d+)?e\d+)\]/,
      );
      expect(chkFrame).not.toBeNull();
      const frameOcc = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: chkFrame![1] },
      });
      expect(frameOcc.result?.isError).toBe(true);
      const frameOccStruct = frameOcc.result?.structuredContent as {
        outcome?: string;
        code?: string;
      };
      expect(frameOccStruct?.outcome).toBe("not_dispatched");
      expect(frameOccStruct?.code).toBe("COMPUTER_TARGET_OCCLUDED");
      const pClicksRes = await rpc("tools/call", {
        name: "browser_evaluate",
        arguments: { function: "() => window.__pClicks || 0" },
      });
      const pClicksText = String(
        ((pClicksRes.result?.content as Array<{ text?: string }>) ?? [])[0]
          ?.text ?? "",
      );
      expect(pClicksText).toContain("0");

      // Clicking a <label for="c"> overlapped by its own <input id="c"> must
      // match via targetLabel.control without self-blocking in clickThroughAssociatedLabel.
      await rpc("tools/call", {
        name: "browser_navigate",
        arguments: {
          url: `http://127.0.0.1:${port}/label-overlapped-by-control`,
        },
      });
      const lblClick = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: 'label[for="c"]' },
      });
      expect(lblClick.result?.isError).not.toBe(true);
      const lblChecked = await rpc("tools/call", {
        name: "browser_evaluate",
        arguments: {
          function: '() => Boolean(document.getElementById("c")?.checked)',
        },
      });
      expect(
        String(
          ((lblChecked.result?.content as Array<{ text?: string }>) ?? [])[0]
            ?.text ?? "",
        ),
      ).toContain("true");

      // Modal dialog opening strictly inside clickThroughAssociatedLabel (on Shift keydown
      // after checkClickTargetActionable completes and the capture guard is installed, right
      // before page.mouse.click) must abort the shared ProgressController with
      // outcome=not_dispatched, zero phantom clicks after dialog dismissal, and an
      // immediately clickable sibling button (proving zero leaked capture listeners).
      const navLblPreempt = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: { url: `http://127.0.0.1:${port}/label-preempt` },
      });
      const navLblPreemptText = await readSnapText(navLblPreempt);
      const chkPreempt = navLblPreemptText.match(
        /checkbox "Preempt Label" \[ref=((?:f\d+)?e\d+)\]/,
      );
      const sibMatch = navLblPreemptText.match(
        /button "Sibling Ok" \[ref=((?:f\d+)?e\d+)\]/,
      );
      expect(chkPreempt).not.toBeNull();
      expect(sibMatch).not.toBeNull();
      const lblPreemptRes = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: chkPreempt![1], modifiers: ["Alt", "Shift"] },
      });
      expect(lblPreemptRes.result?.isError).toBe(true);
      const lblPreemptStruct = lblPreemptRes.result?.structuredContent as {
        outcome?: string;
      };
      expect(lblPreemptStruct?.outcome).toBe("not_dispatched");
      await rpc("tools/call", {
        name: "browser_handle_dialog",
        arguments: { accept: true },
      });
      await new Promise((r) => setTimeout(r, 150));
      const sibClick = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: sibMatch![1] },
      });
      expect(sibClick.result?.isError).not.toBe(true);
      const lblPreemptAfter = await rpc("tools/call", {
        name: "browser_evaluate",
        arguments: {
          function:
            '() => ({ entered: window.__inAssociatedLabelClick, checked: Boolean(document.getElementById("c")?.checked), sibClicks: window.__sibClicks || 0, sibAlt: window.__sibAlt, sibShift: window.__sibShift })',
        },
      });
      const lblPreemptAfterText = String(
        ((lblPreemptAfter.result?.content as Array<{ text?: string }>) ?? [])[0]
          ?.text ?? "",
      );
      expect(lblPreemptAfterText).toContain('"entered": true');
      expect(lblPreemptAfterText).toContain('"checked": false');
      expect(lblPreemptAfterText).toContain('"sibClicks": 1');
      expect(lblPreemptAfterText).toContain('"sibAlt": false');
      expect(lblPreemptAfterText).toContain('"sibShift": false');

      // Same-frame overlay appearing after pre-check and before mouse.click is
      // intercepted and cancelled by the capture guard (blocked=true, received=0),
      // so it reports COMPUTER_TARGET_OCCLUDED with outcome=not_dispatched.
      const navRaceBlocked = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: { url: `http://127.0.0.1:${port}/label-race-blocked` },
      });
      const navRaceBlockedText = await readSnapText(navRaceBlocked);
      const chkRaceBlocked = navRaceBlockedText.match(
        /checkbox "Race Blocked Label" \[ref=((?:f\d+)?e\d+)\]/,
      );
      expect(chkRaceBlocked).not.toBeNull();
      const raceBlockedRes = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: chkRaceBlocked![1], modifiers: ["Shift"] },
      });
      expect(raceBlockedRes.result?.isError).toBe(true);
      const raceBlockedStruct = raceBlockedRes.result?.structuredContent as {
        code?: string;
        outcome?: string;
      };
      expect(raceBlockedStruct?.code).toBe("COMPUTER_TARGET_OCCLUDED");
      expect(raceBlockedStruct?.outcome).toBe("not_dispatched");
      const raceBlockedAfter = await rpc("tools/call", {
        name: "browser_evaluate",
        arguments: {
          function:
            '() => ({ ovClicks: window.__lateOvClicks || 0, checked: Boolean(document.getElementById("c")?.checked) })',
        },
      });
      const raceBlockedAfterText = String(
        ((raceBlockedAfter.result?.content as Array<{ text?: string }>) ??
          [])[0]?.text ?? "",
      );
      expect(raceBlockedAfterText).toContain('"ovClicks": 0');
      expect(raceBlockedAfterText).toContain('"checked": false');

      // Parent-frame overlay appearing after pre-check and before mouse.click absorbs
      // real dispatched pointer input outside the guarded child frame (received=0,
      // blocked=false), so it must report COMPUTER_ACTION_UNKNOWN with outcome=unknown.
      const navRaceParent = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: { url: `http://127.0.0.1:${port}/label-race-parent` },
      });
      const navRaceParentText = await readSnapText(navRaceParent);
      const chkRaceParent = navRaceParentText.match(
        /checkbox "Race Frame Label" \[ref=((?:f\d+)?e\d+)\]/,
      );
      expect(chkRaceParent).not.toBeNull();
      const raceParentRes = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: chkRaceParent![1], modifiers: ["Shift"] },
      });
      expect(raceParentRes.result?.isError).toBe(true);
      const raceParentStruct = raceParentRes.result?.structuredContent as {
        code?: string;
        outcome?: string;
      };
      expect(raceParentStruct?.code).toBe("COMPUTER_ACTION_UNKNOWN");
      expect(raceParentStruct?.outcome).toBe("unknown");
      const raceParentAfter = await rpc("tools/call", {
        name: "browser_evaluate",
        arguments: {
          function:
            '() => ({ pClicks: window.__latePClicks || 0, childChecked: Boolean(document.querySelector("iframe")?.contentDocument?.getElementById("c")?.checked) })',
        },
      });
      const raceParentAfterText = String(
        ((raceParentAfter.result?.content as Array<{ text?: string }>) ?? [])[0]
          ?.text ?? "",
      );
      expect(raceParentAfterText).toContain('"pClicks": 1');
      expect(raceParentAfterText).toContain('"childChecked": false');

      // Strict-mode duplicate locator containing text "Page closed" on an open
      // page must NOT be misclassified as BROWSER_DISCONNECTED.
      await rpc("tools/call", {
        name: "browser_navigate",
        arguments: { url: `http://127.0.0.1:${port}/dup-page-closed` },
      });
      const dupRes = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: "button" },
      });
      expect(dupRes.result?.isError).toBe(true);
      const dupText = String(
        ((dupRes.result?.content as Array<{ text?: string }>) ?? [])[0]?.text ??
          "",
      );
      const dupStruct = dupRes.result?.structuredContent as
        | { code?: string }
        | undefined;
      expect(dupStruct?.code).not.toBe("BROWSER_DISCONNECTED");
      expect(dupText).not.toContain("BROWSER_DISCONNECTED");

      // JS alert opening during the 50ms hidden visibility wait must return
      // isError=true, outcome=not_dispatched, and zero dispatched clicks.
      const nav2 = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: { url: `http://127.0.0.1:${port}/preempt` },
      });
      await waitSseClient();
      const nav2Text = await readSnapText(nav2);
      const tgtMatch = nav2Text.match(
        /button "Hidden Target" \[ref=((?:f\d+)?e\d+)\]/,
      );
      expect(tgtMatch).not.toBeNull();
      broadcast("hide");
      await new Promise((r) => setTimeout(r, 30));
      setTimeout(() => broadcast("alert"), 20);
      const preempt = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: tgtMatch![1] },
      });
      expect(preempt.result?.isError).toBe(true);
      const preemptStruct = preempt.result?.structuredContent as {
        outcome?: string;
      };
      expect(preemptStruct?.outcome).toBe("not_dispatched");
      await rpc("tools/call", {
        name: "browser_handle_dialog",
        arguments: { accept: true },
      });
      const clicksCheck = await rpc("tools/call", {
        name: "browser_evaluate",
        arguments: {
          function: '() => document.getElementById("clicks")?.textContent',
        },
      });
      const clicksText = String(
        ((clicksCheck.result?.content as Array<{ text?: string }>) ?? [])[0]
          ?.text ?? "",
      );
      expect(clicksText).toContain('"0"');

      // Target detached during the 80ms occlusion settle wait must stop dispatch
      // with COMPUTER_STALE_SNAPSHOT and outcome=not_dispatched.
      const nav3 = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: { url: `http://127.0.0.1:${port}/detach-wait` },
      });
      await waitSseClient();
      const nav3Text = await readSnapText(nav3);
      const saveDetach = nav3Text.match(
        /button "Save" \[ref=((?:f\d+)?e\d+)\]/,
      );
      expect(saveDetach).not.toBeNull();
      setTimeout(() => broadcast("detach"), 25);
      const detachedRes = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: saveDetach![1] },
      });
      expect(detachedRes.result?.isError).toBe(true);
      const detachedStruct = detachedRes.result?.structuredContent as {
        outcome?: string;
        code?: string;
      };
      expect(detachedStruct?.outcome).toBe("not_dispatched");
      expect(detachedStruct?.code).toBe("COMPUTER_STALE_SNAPSHOT");

      // JS alert opening while element-handle lookup is stalled must abort the
      // pre-check immediately with outcome=not_dispatched and zero clicks.
      const navSlow = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: { url: `http://127.0.0.1:${port}/slow-query` },
      });
      await waitSseClient();
      const navSlowText = await readSnapText(navSlow);
      const slowTarget = navSlowText.match(
        /button "Slow Target" \[ref=((?:f\d+)?e\d+)\]/,
      );
      expect(slowTarget).not.toBeNull();
      broadcast("stall-alert");
      await new Promise((r) => setTimeout(r, 15));
      const slowStart = Date.now();
      const slowRes = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: slowTarget![1] },
      });
      expect(Date.now() - slowStart).toBeLessThan(1_500);
      expect(slowRes.result?.isError).toBe(true);
      const slowStruct = slowRes.result?.structuredContent as {
        outcome?: string;
      };
      expect(slowStruct?.outcome).toBe("not_dispatched");
      await rpc("tools/call", {
        name: "browser_handle_dialog",
        arguments: { accept: true },
      });
      const slowClicks = await rpc("tools/call", {
        name: "browser_evaluate",
        arguments: {
          function: '() => document.getElementById("clicks")?.textContent',
        },
      });
      const slowClicksText = String(
        ((slowClicks.result?.content as Array<{ text?: string }>) ?? [])[0]
          ?.text ?? "",
      );
      expect(slowClicksText).toContain('"0"');

      // Without any modal dialog, a >1.5s lookup stall must stop at the 1.5s
      // pre-check budget with COMPUTER_STALE_SNAPSHOT, outcome=not_dispatched, and 0 clicks.
      broadcast("stall-only");
      await new Promise((r) => setTimeout(r, 15));
      const timeoutStart = Date.now();
      const timeoutRes = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: slowTarget![1] },
      });
      expect(Date.now() - timeoutStart).toBeLessThan(1_850);
      expect(timeoutRes.result?.isError).toBe(true);
      const timeoutStruct = timeoutRes.result?.structuredContent as {
        outcome?: string;
        code?: string;
      };
      expect(timeoutStruct?.outcome).toBe("not_dispatched");
      expect(timeoutStruct?.code).toBe("COMPUTER_STALE_SNAPSHOT");
      await new Promise((r) => setTimeout(r, 500));
      const timeoutClicks = await rpc("tools/call", {
        name: "browser_evaluate",
        arguments: {
          function: '() => document.getElementById("clicks")?.textContent',
        },
      });
      const timeoutClicksText = String(
        ((timeoutClicks.result?.content as Array<{ text?: string }>) ?? [])[0]
          ?.text ?? "",
      );
      expect(timeoutClicksText).toContain('"0"');

      // Page closed during the 80ms occlusion settle wait must preserve
      // BROWSER_DISCONNECTED and outcome=not_dispatched.
      const nav4 = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: { url: `http://127.0.0.1:${port}/close-parent` },
      });
      const nav4Text = await readSnapText(nav4);
      const openChild = nav4Text.match(
        /button "Open Child" \[ref=((?:f\d+)?e\d+)\]/,
      );
      expect(openChild).not.toBeNull();
      await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: openChild![1] },
      });
      await waitSseClient();
      await rpc("tools/call", {
        name: "browser_tabs",
        arguments: { action: "select", index: 1 },
      });
      const childSnap = await rpc("tools/call", {
        name: "browser_snapshot",
        arguments: {},
      });
      const childText = await readSnapText(childSnap);
      const saveClose = childText.match(
        /button "Save" \[ref=((?:f\d+)?e\d+)\]/,
      );
      expect(saveClose).not.toBeNull();
      setTimeout(() => broadcast("close"), 25);
      const closedRes = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: saveClose![1] },
      });
      expect(closedRes.result?.isError).toBe(true);
      const closedStruct = closedRes.result?.structuredContent as {
        outcome?: string;
        code?: string;
      };
      expect(closedStruct?.outcome).toBe("not_dispatched");
      expect(closedStruct?.code).toBe("BROWSER_DISCONNECTED");
    } finally {
      for (const client of sseClients) client.end();
      await rpc("tools/call", { name: "browser_close", arguments: {} }).catch(
        () => {},
      );
      if (child.exitCode === null) {
        child.stdin.end();
        child.kill("SIGTERM");
        await Promise.race([
          new Promise<void>((r) => child.once("exit", () => r())),
          new Promise<void>((r) => setTimeout(r, 2_000)),
        ]);
        if (child.exitCode === null) {
          child.kill("SIGKILL");
          await new Promise<void>((r) => child.once("exit", () => r()));
        }
      }
    }
  } finally {
    if (srv) {
      await new Promise<void>((r) => srv!.close(() => r()));
    }
    await rm(secretRoot, {
      recursive: true,
      force: true,
      maxRetries: 5,
      retryDelay: 100,
    });
  }
}, 60_000);

it("prunes viewport snapshots CSS-safely in-page and preserves fixed overlays, display:contents, protruding children, iframes, and ref clickability", async (ctx) => {
  const workRoot = await mkdtemp(path.join(tmpdir(), "linger-pw-viewport-"));
  let srv: Server | null = null;
  let crossSrv: Server | null = null;
  try {
    const profileDir = path.join(workRoot, "profile");
    await mkdir(profileDir, { recursive: true });
    const secretsFile = path.join(workRoot, "secrets.env");
    await writeFile(secretsFile, "vpsec=VP_TOP_SECRET_991\n", { mode: 0o600 });
    const configFile = path.join(workRoot, "mcp-config.json");
    await writeFile(
      configFile,
      JSON.stringify({ snapshot: { mode: "explicit" } }),
      { mode: 0o600 },
    );

    const crossPort = await new Promise<number>((resolve, reject) => {
      crossSrv = createServer((req, res) => {
        res.writeHead(200, { "content-type": "text/html; charset=utf-8" });
        if (req.url === "/visible-frame") {
          res.end(
            `<!doctype html><title>Visible Frame</title><style>body{margin:0}#in-btn{display:block;margin:8px}#deep-btn{display:block;margin-top:2400px}</style><button id="in-btn" onclick="this.textContent='Frame Clicked'">Visible Frame Btn</button><button id="deep-btn">Hidden Inner Frame Btn</button>`,
          );
          return;
        }
        if (req.url === "/rotated-frame") {
          res.end(
            `<!doctype html><title>Rotated Frame</title><style>body{margin:0;position:relative;width:200px;height:200px}#top-half{position:absolute;top:12px;left:12px}#bottom-half{position:absolute;top:140px;left:12px}</style><button id="top-half">Rotated Offscreen Half</button><button id="bottom-half">Rotated Visible Half</button>`,
          );
          return;
        }
        res.end(
          `<!doctype html><title>Offscreen Frame</title><button id="off-btn">Offscreen Frame Btn</button>`,
        );
      });
      crossSrv.on("error", reject);
      crossSrv.listen(0, "127.0.0.1", () => {
        const addr = crossSrv!.address();
        resolve(typeof addr === "object" && addr ? addr.port : 0);
      });
    });

    const longRowsHtml = Array.from(
      { length: 2200 },
      (_, idx) =>
        `<div class="row" style="height:28px;line-height:28px"><button type="button" onclick="window.__clicked=this.textContent">Row ${idx + 1} Action</button><span>Detail item ${idx + 1} description text</span></div>`,
    ).join("");

    const port = await new Promise<number>((resolve, reject) => {
      srv = createServer((req, res) => {
        if (req.url === "/svg-frame") {
          res.writeHead(200, {
            "content-type": "image/svg+xml; charset=utf-8",
          });
          res.end(
            `<svg xmlns="http://www.w3.org/2000/svg" width="200" height="80"><text x="10" y="30">Vector Frame</text></svg>`,
          );
          return;
        }
        res.writeHead(200, { "content-type": "text/html; charset=utf-8" });
        if (req.url === "/long") {
          res.end(
            `<!doctype html><title>Long Catalog VP_TOP_SECRET_991</title><style>body{margin:0;font-family:sans-serif}.sticky{position:sticky;top:0;height:36px;background:#fff;z-index:5}</style><header class="sticky"><button id="sticky-btn" onclick="window.__sticky=(window.__sticky||0)+1">Sticky Header Action</button><button id="top-btn" onclick="window.__top=(window.__top||0)+1">Top Action VP_TOP_SECRET_991</button></header><main>${longRowsHtml}</main><footer><button id="footer-btn" onclick="window.__footer=(window.__footer||0)+1">Footer Submit</button></footer>`,
          );
          return;
        }
        if (req.url === "/css-matrix") {
          res.end(
            `<!doctype html><title>CSS Matrix</title><style>
              body{margin:0;min-height:5000px}
              #contents-wrap{display:contents}
              #protrude-parent{position:absolute;top:-500px;left:0;width:240px;height:100px;overflow:visible}
              #protrude-btn{position:relative;top:540px}
              #far-overflow-no-cb{position:absolute;top:4000px;left:0;width:300px;height:200px;overflow:hidden}
              #fixed-modal{position:fixed;top:24px;left:240px;width:260px;height:120px;background:#fff;border:1px solid #333;z-index:20}
              #clipped-abs-btn{position:absolute;top:-3940px;left:20px}
              #far-transform-cb{position:absolute;top:4000px;left:400px;width:300px;height:200px;overflow:hidden;transform:translateZ(0)}
              #clipped-fixed-modal{position:fixed;top:0;left:0;width:200px;height:100px}
              #shadow-far{position:absolute;top:4200px;left:0;width:200px;height:100px}
              #vis-iframe{position:absolute;top:180px;left:12px;width:320px;height:140px;border:0}
              #off-iframe{position:absolute;top:4500px;left:12px;width:320px;height:140px;border:0}
            </style>
            <div id="contents-wrap"><button id="contents-btn" onclick="window.__contents=1">Inside Display Contents</button></div>
            <div id="protrude-parent"><button id="protrude-btn" onclick="window.__protrude=1">Protruding Visible</button></div>
            <div id="far-overflow-no-cb">
              <div id="fixed-modal" role="dialog" aria-label="Floating Modal">
                <button id="accept-modal" onclick="window.__modal=(window.__modal||0)+1;document.getElementById('fixed-modal').style.display='none'">Accept Modal</button>
              </div>
              <button id="clipped-abs-btn">Clipped Absolute Ghost</button>
            </div>
            <div id="far-transform-cb">
              <div id="clipped-fixed-modal" role="dialog" aria-label="Clipped Transform Dialog">
                <button id="clipped-fixed-btn">Clipped Fixed Ghost</button>
              </div>
            </div>
            <div id="shadow-far"></div>
            <iframe id="vis-iframe" src="http://127.0.0.1:${crossPort}/visible-frame"></iframe>
            <iframe id="off-iframe" src="http://127.0.0.1:${crossPort}/offscreen-frame"></iframe>
            <script>
              const sh = document.getElementById("shadow-far").attachShadow({ mode: "open" });
              sh.innerHTML = '<button id="sh-fixed" style="position:fixed;top:160px;left:420px" onclick="window.__shadowFixed=1">Shadow Fixed Action</button>';
            </script>`,
          );
          return;
        }
        if (req.url === "/edge-cases") {
          res.end(
            `<!doctype html><title>Viewport Edge Cases</title><style>
              body{margin:0;min-height:5000px;font-family:sans-serif}
              #scroll-box{position:relative;top:10px;left:10px;width:260px;height:100px;overflow:auto;border:1px solid #333}
              #scroll-top-btn{display:block;margin:8px}
              #scroll-hidden-btn{display:block;margin-top:150px}
              #owned-hidden-btn{display:block;margin-top:40px}
              #far-clip-wrap{position:absolute;top:4000px;left:0;width:260px;height:120px;overflow:hidden}
              #fixed-offscreen-wrapper{position:fixed;top:-120px;left:300px;width:200px;height:20px;overflow:visible}
              #fixed-escaped-child{position:relative;top:180px}
              #contents-tf-wrap{display:contents;transform:translateZ(0)}
              #contents-fixed-btn{position:fixed;top:130px;left:300px}
              #rotated-iframe{position:absolute;top:-100px;left:540px;width:200px;height:200px;border:0;transform:rotate(180deg)}
              #protrude-text-box{position:absolute;top:-14px;left:780px;width:220px;height:10px;overflow:visible;font-size:18px;line-height:28px}
              #tall-text-box{position:relative;margin-top:160px;height:4000px}
              #tall-spacer{height:3800px}
            </style>
            <div id="owner-header" aria-owns="owned-hidden-btn"><button>Owner Header Action</button></div>
            <div id="scroll-box">
              <button id="scroll-top-btn">Scroll Top Visible</button>
              <button id="scroll-hidden-btn">Scroll Hidden Below</button>
              <button id="owned-hidden-btn">Owned Hidden In Scroll</button>
            </div>
            <div id="far-clip-wrap">
              <div id="fixed-offscreen-wrapper">
                <button id="fixed-escaped-child" onclick="this.textContent='Escaped Fixed Clicked'">Escaped Fixed Child</button>
              </div>
              <div id="contents-tf-wrap">
                <button id="contents-fixed-btn" onclick="this.textContent='Contents Fixed Clicked'">Contents Fixed Escape</button>
              </div>
            </div>
            <iframe id="rotated-iframe" src="http://127.0.0.1:${crossPort}/rotated-frame"></iframe>
            <div id="protrude-text-box">Protruding Visible Text</div>
            <div id="tall-text-box">Tall Top Visible Text<div id="tall-spacer"></div>Tall Bottom Offscreen Text</div>`,
          );
          return;
        }
        if (req.url === "/co-located-prune") {
          res.end(
            `<!doctype html><title>Co-Located Fixed And Iframe</title><style>
              body{margin:0;min-height:5000px}
              #far-container{position:absolute;top:4000px;left:0;width:300px;height:200px;overflow:hidden}
              #fixed-co-btn{position:fixed;top:20px;left:20px}
              #clipped-child-frame{width:240px;height:120px;border:0}
            </style>
            <div id="far-container">
              <button id="fixed-co-btn">Fixed Co-Located</button>
              <iframe id="clipped-child-frame" src="http://127.0.0.1:${crossPort}/offscreen-frame"></iframe>
            </div>`,
          );
          return;
        }
        if (req.url === "/scaled-and-toplayer") {
          res.end(
            `<!doctype html><title>Scaled Border And Top Layer</title><style>
              body{margin:0;min-height:5000px}
              #scaled-box{position:absolute;top:10px;left:10px;width:80px;height:80px;border:20px solid #333;overflow:hidden;transform-origin:top left;transform:scale(0.5);box-sizing:content-box}
              #scaled-visible-btn{position:absolute;top:2px;left:2px;width:16px;height:16px;padding:0;font-size:8px}
              #scaled-hidden-btn{position:absolute;top:240px;left:2px}
              #far-tf-modal-host{position:absolute;top:4000px;left:0;width:240px;height:120px;overflow:hidden;transform:translateZ(0)}
            </style>
            <div id="scaled-box">
              <button id="scaled-visible-btn">Scaled Border Visible</button>
              <button id="scaled-hidden-btn">Scaled Border Hidden</button>
            </div>
            <div id="far-tf-modal-host">
              <dialog id="native-top-dialog"><button id="top-layer-btn">Top Layer Modal Confirm</button></dialog>
            </div>
            <script>document.getElementById("native-top-dialog").showModal();</script>`,
          );
          return;
        }
        if (req.url === "/co-located-text") {
          res.end(
            `<!doctype html><title>Co-Located Fixed And Text</title><style>
              body{margin:0;min-height:5000px}
              #far-text-container{position:absolute;top:4000px;left:0;width:300px;height:120px;overflow:hidden}
              #fixed-over-copy{position:fixed;top:24px;left:24px}
            </style>
            <div id="far-text-container">Clipped Container Copy<button id="fixed-over-copy">Fixed Over Copy</button></div>`,
          );
          return;
        }
        if (req.url === "/challenge-offscreen") {
          const benignFrames = Array.from(
            { length: 70 },
            (_, idx) =>
              `<iframe src="http://127.0.0.1:${crossPort}/offscreen-frame?n=${idx + 1}" style="width:120px;height:40px;border:0"></iframe>`,
          ).join("");
          res.end(
            `<!doctype html><title>Page With Offscreen Challenge</title><style>
              body{margin:0;min-height:5000px}
              #far-tf{position:absolute;top:4000px;left:0;width:300px;height:200px;overflow:hidden;transform:translateZ(0)}
              #challenge-frame{width:240px;height:120px;border:0}
            </style>
            <button>Visible Content Action</button>
            <div id="far-tf">
              ${benignFrames}
              <iframe id="secret-frame" src="http://127.0.0.1:${crossPort}/offscreen-frame?token=VP_TOP_SECRET_991"></iframe>
              <iframe id="challenge-frame" src="https://challenges.cloudflare.com/cdn-cgi/challenge-platform/h/b"></iframe>
            </div>`,
          );
          return;
        }
        if (req.url === "/occluded-long") {
          res.end(
            `<!doctype html><title>Occluded Long Page</title><style>
              body{margin:0;font-family:sans-serif}
              #target-btn{position:relative;z-index:1;margin:24px;width:220px;height:48px}
              #overlay-dialog{position:fixed;inset:0;z-index:50;background:rgba(0,0,0,0.45);display:flex;align-items:center;justify-content:center}
              #overlay-card{background:#fff;padding:24px;border:1px solid #222}
            </style>
            <button id="target-btn">Behind Modal Action</button>
            <main>${longRowsHtml}</main>
            <div id="overlay-dialog" role="dialog" aria-label="Blocking Notice">
              <div id="overlay-card"><button id="dismiss-modal">Dismiss Blocking Modal</button></div>
            </div>`,
          );
          return;
        }
        if (req.url === "/empty-and-svg-iframes") {
          res.end(
            `<!doctype html><title>Empty And SVG Iframes</title>
            <button id="fast-main">Fast Main Action</button>
            <iframe id="empty-sandbox" sandbox srcdoc="" width="200" height="80"></iframe>
            <iframe id="svg-child" src="/svg-frame" width="200" height="80"></iframe>`,
          );
          return;
        }
        res.end("<!doctype html><title>Empty</title>");
      });
      srv.on("error", reject);
      srv.listen(0, "127.0.0.1", () => {
        const addr = srv!.address();
        resolve(typeof addr === "object" && addr ? addr.port : 0);
      });
    });

    const chromeCandidates = [
      "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
      "/usr/bin/google-chrome",
      "/usr/bin/chromium",
      "/usr/bin/chromium-browser",
    ];
    let chromeExe = "";
    for (const c of chromeCandidates) {
      const ok = await access(c, fsConstants.X_OK).then(
        () => true,
        () => false,
      );
      if (ok) {
        chromeExe = c;
        break;
      }
    }
    if (!chromeExe) {
      ctx.skip();
      return;
    }

    const mcpCli = fileURLToPath(
      new URL("../node_modules/@playwright/mcp/cli.js", import.meta.url),
    );
    const { spawn } = await import("node:child_process");
    const child = spawn(
      process.execPath,
      [
        mcpCli,
        "--headless",
        "--user-data-dir",
        profileDir,
        "--executable-path",
        chromeExe,
        "--config",
        configFile,
        "--output-dir",
        workRoot,
        "--secrets",
        secretsFile,
      ],
      { cwd: workRoot, stdio: ["pipe", "pipe", "pipe"] },
    );
    let buf = "";
    let stderrBuf = "";
    child.stderr.on("data", (chunk: Buffer) => {
      stderrBuf += chunk.toString("utf8");
    });
    const responses = new Map<number, Record<string, unknown>>();
    let notify: (() => void) | null = null;
    child.stdout.on("data", (chunk: Buffer) => {
      buf += chunk.toString("utf8");
      let idxLine: number;
      while ((idxLine = buf.indexOf("\n")) >= 0) {
        const line = buf.slice(0, idxLine).trim();
        buf = buf.slice(idxLine + 1);
        if (!line) continue;
        try {
          const msg = JSON.parse(line) as Record<string, unknown>;
          if (typeof msg.id === "number") {
            responses.set(msg.id, msg);
            notify?.();
          }
        } catch {
          // ignore non-json
        }
      }
    });
    let reqId = 0;
    const rpc = async (method: string, params: Record<string, unknown>) => {
      const id = ++reqId;
      child.stdin.write(
        JSON.stringify({ jsonrpc: "2.0", id, method, params }) + "\n",
      );
      const deadline = Date.now() + 20_000;
      while (!responses.has(id)) {
        if (child.exitCode !== null) {
          throw new Error(`MCP exited ${child.exitCode}: ${stderrBuf}`);
        }
        if (Date.now() > deadline) {
          throw new Error(`MCP timeout for ${method}: ${stderrBuf}`);
        }
        await new Promise<void>((resolve) => {
          const t = setTimeout(resolve, 50);
          notify = () => {
            clearTimeout(t);
            notify = null;
            resolve();
          };
        });
      }
      const msg = responses.get(id)!;
      responses.delete(id);
      return msg as {
        result?: {
          isError?: boolean;
          content?: Array<{ type: string; text?: string }>;
          structuredContent?: {
            code?: string;
            snapshot?: string;
            occluder?: { ref?: string; name?: string };
          };
          _meta?: {
            viewportObservation?: string;
            frameURLs?: string[];
            viewportScope?: {
              mode?: string;
              complete?: boolean;
              pruned?: boolean;
              omitted?: number;
              above?: number;
              below?: number;
              snapshot?: string;
            };
          };
        };
      };
    };

    try {
      await rpc("initialize", {
        protocolVersion: "2024-11-05",
        capabilities: {},
        clientInfo: { name: "viewport-test", version: "1.0" },
      });
      child.stdin.write(
        JSON.stringify({
          jsonrpc: "2.0",
          method: "notifications/initialized",
        }) + "\n",
      );

      // 1. Verify tools/list advertises scope enum on browser_snapshot and browser_navigate.
      const listed = (await rpc("tools/list", {})) as {
        result?: {
          tools?: Array<{
            name: string;
            inputSchema?: {
              properties?: Record<string, { enum?: string[] }>;
            };
          }>;
        };
      };
      for (const toolName of ["browser_snapshot", "browser_navigate"]) {
        const tool = listed.result?.tools?.find((t) => t.name === toolName);
        expect(tool?.inputSchema?.properties?.scope?.enum).toEqual([
          "viewport",
          "full",
        ]);
      }
      for (const toolName of [
        "browser_click",
        "browser_type",
        "browser_select_option",
        "browser_fill_form",
      ]) {
        const tool = listed.result?.tools?.find((t) => t.name === toolName);
        expect(tool?.inputSchema?.properties?.scope?.enum).toEqual([
          "viewport",
          "full",
          "none",
        ]);
      }

      // 2. Navigate long page (2200 rows) with scope: "viewport" vs full vs default slice.
      const navVpStart = performance.now();
      const navVp = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: {
          url: `http://127.0.0.1:${port}/long`,
          scope: "viewport",
        },
      });
      const navVpMs = performance.now() - navVpStart;
      expect(navVp.result?.isError).not.toBe(true);
      const navVpText = navVp.result?.content?.[0]?.text ?? "";
      const navVpMeta = navVp.result?._meta?.viewportScope;
      expect(navVpMeta?.mode).toBe("viewport");
      expect(navVpMeta?.omitted ?? 0).toBeGreaterThan(1500);
      expect(navVpMeta?.above).toBe(0);
      expect(navVpMeta?.below ?? 0).toBeGreaterThan(1500);
      expect(navVpMeta?.snapshot).toBeUndefined();
      expect(navVpText).toContain("Sticky Header Action");
      expect(navVpText).toContain("Row 1 Action");
      expect(navVpText).not.toContain("Row 2000 Action");
      expect(navVpText).not.toContain("Footer Submit");
      expect(navVpText).not.toContain("[box=");
      expect(navVpText).not.toContain("VP_TOP_SECRET_991");

      // Measure scope: "viewport" vs scope: "full" snapshot bytes & latency.
      const vpSnapStart = performance.now();
      const vpSnap = await rpc("tools/call", {
        name: "browser_snapshot",
        arguments: { scope: "viewport" },
      });
      const vpSnapMs = performance.now() - vpSnapStart;
      const vpSnapText = vpSnap.result?.content?.[0]?.text ?? "";
      expect(vpSnap.result?._meta?.viewportScope?.mode).toBe("viewport");
      expect(vpSnap.result?._meta?.viewportScope?.omitted ?? 0).toBeGreaterThan(
        1500,
      );
      expect(vpSnap.result?._meta?.viewportObservation).toBeTruthy();

      // Verify viewportObservation from scope: "viewport" authorizes browser_take_screenshot.
      const vpShot = await rpc("tools/call", {
        name: "browser_take_screenshot",
        arguments: {
          type: "png",
          expectedObservation: vpSnap.result?._meta?.viewportObservation,
        },
      });
      expect(vpShot.result?.isError).not.toBe(true);
      expect(
        vpShot.result?.content?.some((part) => part.type === "image"),
      ).toBe(true);

      const fullSnapStart = performance.now();
      const fullSnap = await rpc("tools/call", {
        name: "browser_snapshot",
        arguments: { scope: "full" },
      });
      const fullSnapMs = performance.now() - fullSnapStart;
      const fullSnapText = fullSnap.result?.content?.[0]?.text ?? "";
      expect(fullSnap.result?._meta?.viewportScope).toBeUndefined();
      expect(fullSnapText).toContain("Row 1 Action");
      expect(fullSnapText).toContain("Row 2000 Action");
      expect(fullSnapText).toContain("Footer Submit");
      expect(vpSnapText.length).toBeLessThan(fullSnapText.length * 0.15);
      // Confirm real speedup (and log measured latency for visibility).
      expect(vpSnapMs).toBeLessThan(fullSnapMs);
      void navVpMs;

      // Default browser_snapshot({}) returns whole-page content + redacted viewport slice metadata with zero [box=...] strings.
      const defaultSnap = await rpc("tools/call", {
        name: "browser_snapshot",
        arguments: {},
      });
      const defaultText = defaultSnap.result?.content?.[0]?.text ?? "";
      const defaultVp = defaultSnap.result?._meta?.viewportScope;
      expect(defaultText).toContain("Row 2000 Action");
      expect(defaultText).toContain("Footer Submit");
      expect(defaultText).not.toContain("[box=");
      expect(defaultVp?.mode).toBe("slice");
      expect(defaultVp?.omitted ?? 0).toBeGreaterThan(1500);
      expect(defaultVp?.snapshot ?? "").toContain("Row 1 Action");
      expect(defaultVp?.snapshot ?? "").not.toContain("Row 2000 Action");
      expect(defaultVp?.snapshot ?? "").not.toContain("Footer Submit");
      expect(defaultVp?.snapshot ?? "").not.toContain("VP_TOP_SECRET_991");

      // Click a ref obtained from scope: "viewport" snapshot.
      const vpSnap2 = await rpc("tools/call", {
        name: "browser_snapshot",
        arguments: { scope: "viewport" },
      });
      const topMatch = (vpSnap2.result?.content?.[0]?.text ?? "").match(
        /button "Row 1 Action" \[ref=(e\d+)\]/,
      );
      expect(topMatch).not.toBeNull();
      const clickRes = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: topMatch![1], scope: "viewport" },
      });
      expect(clickRes.result?.isError).not.toBe(true);
      expect(clickRes.result?._meta?.viewportScope?.mode).toBe("viewport");
      const clickedEval = await rpc("tools/call", {
        name: "browser_evaluate",
        arguments: { function: "() => window.__clicked" },
      });
      expect(clickedEval.result?.content?.[0]?.text ?? "").toContain(
        "Row 1 Action",
      );

      // Scroll to bottom: sticky header + Footer Submit visible, above > 1500.
      await rpc("tools/call", {
        name: "browser_evaluate",
        arguments: { function: "() => window.scrollTo(0, 999999)" },
      });
      const bottomVp = await rpc("tools/call", {
        name: "browser_snapshot",
        arguments: { scope: "viewport" },
      });
      const bottomText = bottomVp.result?.content?.[0]?.text ?? "";
      expect(bottomVp.result?._meta?.viewportScope?.above ?? 0).toBeGreaterThan(
        1500,
      );
      expect(bottomText).toContain("Sticky Header Action");
      expect(bottomText).toContain("Footer Submit");
      expect(bottomText).not.toContain("Row 1 Action");

      // 3. CSS safety matrix: fixed modal inside off-viewport ancestor, transform+overflow clipping, display:contents, protruding child, shadow DOM fixed, and visible vs off-viewport iframes.
      const cssNav = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: {
          url: `http://127.0.0.1:${port}/css-matrix`,
          scope: "viewport",
        },
      });
      expect(cssNav.result?.isError).not.toBe(true);
      const cssVpText = cssNav.result?.content?.[0]?.text ?? "";
      // Must preserve:
      expect(cssVpText).toContain("Floating Modal");
      expect(cssVpText).toContain("Accept Modal");
      expect(cssVpText).toContain("Inside Display Contents");
      expect(cssVpText).toContain("Protruding Visible");
      expect(cssVpText).toContain("Shadow Fixed Action");
      expect(cssVpText).toContain("Visible Frame Btn");
      // Must prune:
      expect(cssVpText).not.toContain("Clipped Fixed Ghost");
      expect(cssVpText).not.toContain("Clipped Absolute Ghost");
      expect(cssVpText).not.toContain("Hidden Inner Frame Btn");
      expect(cssVpText).not.toContain("Offscreen Frame Btn");

      // Default slice must satisfy the exact same CSS safety matrix while full content retains all nodes.
      const cssDefault = await rpc("tools/call", {
        name: "browser_snapshot",
        arguments: {},
      });
      const cssFullText = cssDefault.result?.content?.[0]?.text ?? "";
      const cssSliceText =
        cssDefault.result?._meta?.viewportScope?.snapshot ?? "";
      expect(cssFullText).toContain("Offscreen Frame Btn");
      expect(cssFullText).toContain("Hidden Inner Frame Btn");
      expect(cssSliceText).toContain("Floating Modal");
      expect(cssSliceText).toContain("Accept Modal");
      expect(cssSliceText).toContain("Inside Display Contents");
      expect(cssSliceText).toContain("Protruding Visible");
      expect(cssSliceText).toContain("Shadow Fixed Action");
      expect(cssSliceText).toContain("Visible Frame Btn");
      expect(cssSliceText).not.toContain("Clipped Fixed Ghost");
      expect(cssSliceText).not.toContain("Clipped Absolute Ghost");
      expect(cssSliceText).not.toContain("Hidden Inner Frame Btn");
      expect(cssSliceText).not.toContain("Offscreen Frame Btn");

      // Clicking the preserved position:fixed modal button AND visible cross-origin iframe button via viewport-scoped refs succeeds!
      const cssVpAgain = await rpc("tools/call", {
        name: "browser_snapshot",
        arguments: { scope: "viewport" },
      });
      const cssVpAgainText = cssVpAgain.result?.content?.[0]?.text ?? "";
      const modalBtnMatch = cssVpAgainText.match(
        /button "Accept Modal" \[ref=((?:f\d+)?e\d+)\]/,
      );
      expect(modalBtnMatch).not.toBeNull();
      const modalClick = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: modalBtnMatch![1], scope: "viewport" },
      });
      expect(modalClick.result?.isError).not.toBe(true);
      const modalAfterText = modalClick.result?.content?.[0]?.text ?? "";
      expect(modalAfterText.split("### Snapshot")[1] ?? "").not.toContain(
        "Accept Modal",
      );
      const frameBtnMatch = modalAfterText.match(
        /button "Visible Frame Btn" \[ref=((?:f\d+)?e\d+)\]/,
      );
      expect(frameBtnMatch).not.toBeNull();
      const frameClick = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: frameBtnMatch![1], scope: "viewport" },
      });
      expect(frameClick.result?.isError).not.toBe(true);
      expect(frameClick.result?.content?.[0]?.text ?? "").toContain(
        "Frame Clicked",
      );

      // 8. Partially visible scroll container, aria-owns physical clip, off-screen
      //    fixed wrapper with visible overflowing child, display:contents+transform
      //    non-containing-block, 180-deg rotated iframe, and text overflow/slicing.
      const edgeNav = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: {
          url: `http://127.0.0.1:${port}/edge-cases`,
          scope: "viewport",
        },
      });
      expect(edgeNav.result?.isError).not.toBe(true);
      const edgeVpYaml =
        (edgeNav.result?.content?.[0]?.text ?? "").split("### Snapshot")[1] ??
        "";
      expect(edgeVpYaml).toContain("Scroll Top Visible");
      expect(edgeVpYaml).not.toContain("Scroll Hidden Below");
      expect(edgeVpYaml).not.toContain("Owned Hidden In Scroll");
      expect(edgeVpYaml).toContain("Escaped Fixed Child");
      expect(edgeVpYaml).toContain("Contents Fixed Escape");
      expect(edgeVpYaml).toContain("Rotated Visible Half");
      expect(edgeVpYaml).toContain("Protruding Visible Text");
      expect(edgeVpYaml).toContain("Tall Top Visible Text");
      expect(edgeVpYaml).not.toContain("Tall Bottom Offscreen Text");

      const edgeDefaultSnap = await rpc("tools/call", {
        name: "browser_snapshot",
        arguments: {},
      });
      expect(edgeDefaultSnap.result?.isError).not.toBe(true);
      const edgeDefaultFull = edgeDefaultSnap.result?.content?.[0]?.text ?? "";
      const edgeDefaultSlice =
        edgeDefaultSnap.result?._meta?.viewportScope?.snapshot ?? "";
      expect(edgeDefaultFull).toContain("Scroll Hidden Below");
      expect(edgeDefaultFull).toContain("Tall Bottom Offscreen Text");
      expect(edgeDefaultSlice).toContain("Scroll Top Visible");
      expect(edgeDefaultSlice).not.toContain("Scroll Hidden Below");
      expect(edgeDefaultSlice).not.toContain("Owned Hidden In Scroll");
      expect(edgeDefaultSlice).toContain("Escaped Fixed Child");
      expect(edgeDefaultSlice).toContain("Contents Fixed Escape");
      expect(edgeDefaultSlice).toContain("Rotated Visible Half");
      expect(edgeDefaultSlice).toContain("Protruding Visible Text");
      expect(edgeDefaultSlice).toContain("Tall Top Visible Text");
      expect(edgeDefaultSlice).not.toContain("Tall Bottom Offscreen Text");

      // Click escaped fixed child and display:contents+transform fixed button to verify live refs.
      const escapedRef = edgeVpYaml.match(
        /button "Escaped Fixed Child"[^\n]*\[ref=((?:f\d+)?e\d+)\]/,
      )?.[1];
      expect(escapedRef).toBeTruthy();
      const escapedClick = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: escapedRef, scope: "viewport" },
      });
      expect(escapedClick.result?.isError).not.toBe(true);
      expect(escapedClick.result?.content?.[0]?.text ?? "").toContain(
        "Escaped Fixed Clicked",
      );

      const contentsFixedRef = (
        escapedClick.result?.content?.[0]?.text ?? ""
      ).match(
        /button "Contents Fixed Escape"[^\n]*\[ref=((?:f\d+)?e\d+)\]/,
      )?.[1];
      expect(contentsFixedRef).toBeTruthy();
      const contentsFixedClick = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: contentsFixedRef, scope: "viewport" },
      });
      expect(contentsFixedClick.result?.isError).not.toBe(true);
      expect(contentsFixedClick.result?.content?.[0]?.text ?? "").toContain(
        "Contents Fixed Clicked",
      );

      // Explicit target + scope: "viewport" combination must fail loudly.
      const scrollTopRef = edgeVpYaml.match(
        /button "Scroll Top Visible"[^\n]*\[ref=((?:f\d+)?e\d+)\]/,
      )?.[1];
      expect(scrollTopRef).toBeTruthy();
      const invalidTargetScope = await rpc("tools/call", {
        name: "browser_snapshot",
        arguments: { target: scrollTopRef, scope: "viewport" },
      });
      expect(invalidTargetScope.result?.isError).toBe(true);
      expect(invalidTargetScope.result?.content?.[0]?.text ?? "").toContain(
        "target",
      );

      // 9. Off-screen container with co-located visible fixed button and skipped iframe
      //    must report omitted > 0 and pruned=true / complete=false.
      const coNav = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: {
          url: `http://127.0.0.1:${port}/co-located-prune`,
          scope: "viewport",
        },
      });
      expect(coNav.result?.isError).not.toBe(true);
      const coYaml =
        (coNav.result?.content?.[0]?.text ?? "").split("### Snapshot")[1] ?? "";
      expect(coYaml).toContain("Fixed Co-Located");
      expect(coYaml).not.toContain("Offscreen Frame Btn");
      expect(coNav.result?._meta?.viewportScope?.pruned).toBe(true);
      expect(coNav.result?._meta?.viewportScope?.complete).toBe(false);
      expect(coNav.result?._meta?.viewportScope?.omitted ?? 0).toBeGreaterThan(
        0,
      );

      // 9b. Scaled bordered overflow container does not over-shrink clip rect, and
      //     native <dialog>.showModal() top-layer element escapes transform+overflow clip.
      const scaledNav = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: {
          url: `http://127.0.0.1:${port}/scaled-and-toplayer`,
          scope: "viewport",
        },
      });
      expect(scaledNav.result?.isError).not.toBe(true);
      const scaledVpYaml =
        (scaledNav.result?.content?.[0]?.text ?? "").split("### Snapshot")[1] ??
        "";
      expect(scaledVpYaml).toContain("Scaled Border Visible");
      expect(scaledVpYaml).not.toContain("Scaled Border Hidden");
      expect(scaledVpYaml).toContain("Top Layer Modal Confirm");
      const scaledDefaultSnap = await rpc("tools/call", {
        name: "browser_snapshot",
        arguments: {},
      });
      const scaledDefaultSlice =
        scaledDefaultSnap.result?._meta?.viewportScope?.snapshot ?? "";
      expect(scaledDefaultSlice).toContain("Scaled Border Visible");
      expect(scaledDefaultSlice).not.toContain("Scaled Border Hidden");
      expect(scaledDefaultSlice).toContain("Top Layer Modal Confirm");

      // 9c. Off-screen container with clipped direct text + visible fixed button still
      //     reports pruned=true, complete=false, and omitted > 0.
      const coTextNav = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: {
          url: `http://127.0.0.1:${port}/co-located-text`,
          scope: "viewport",
        },
      });
      expect(coTextNav.result?.isError).not.toBe(true);
      const coTextYaml =
        (coTextNav.result?.content?.[0]?.text ?? "").split("### Snapshot")[1] ??
        "";
      expect(coTextYaml).toContain("Fixed Over Copy");
      expect(coTextYaml).not.toContain("Clipped Container Copy");
      expect(coTextNav.result?._meta?.viewportScope?.pruned).toBe(true);
      expect(coTextNav.result?._meta?.viewportScope?.complete).toBe(false);
      expect(
        coTextNav.result?._meta?.viewportScope?.omitted ?? 0,
      ).toBeGreaterThan(0);

      // 10. Off-viewport challenge iframe after 70+ benign iframes inside a
      //     transform-clipped subtree still surfaces in _meta.frameURLs without
      //     truncation, and configured secrets in iframe URLs are redacted.
      const botNav = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: {
          url: `http://127.0.0.1:${port}/challenge-offscreen`,
          scope: "viewport",
        },
      });
      expect(botNav.result?.isError).not.toBe(true);
      const botFrameURLs = botNav.result?._meta?.frameURLs ?? [];
      expect(botFrameURLs.length).toBeGreaterThanOrEqual(72);
      expect(
        botFrameURLs.some((u) =>
          u.includes("challenges.cloudflare.com/cdn-cgi/challenge-platform"),
        ),
      ).toBe(true);
      expect(botFrameURLs.some((u) => u.includes("VP_TOP_SECRET_991"))).toBe(
        false,
      );
      expect(botFrameURLs.some((u) => u.includes("token=<secret>"))).toBe(true);

      // 11. Long page occlusion error attaches a viewport-scoped snapshot containing
      //     the blocking modal rather than dumping thousands of off-viewport rows.
      const occNav = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: {
          url: `http://127.0.0.1:${port}/occluded-long`,
          scope: "viewport",
        },
      });
      expect(occNav.result?.isError).not.toBe(true);
      const occYaml =
        (occNav.result?.content?.[0]?.text ?? "").split("### Snapshot")[1] ??
        "";
      const behindRef = occYaml.match(
        /button "Behind Modal Action"[^\n]*\[ref=((?:f\d+)?e\d+)\]/,
      )?.[1];
      expect(behindRef).toBeTruthy();
      const occClick = await rpc("tools/call", {
        name: "browser_click",
        arguments: { target: behindRef, scope: "viewport" },
      });
      expect(occClick.result?.isError).toBe(true);
      expect(occClick.result?.structuredContent?.code).toBe(
        "COMPUTER_TARGET_OCCLUDED",
      );
      const occSnap = occClick.result?.structuredContent?.snapshot ?? "";
      expect(occSnap).toContain("Dismiss Blocking Modal");
      expect(occSnap).toContain("- Viewport:");
      expect(occSnap.length).toBeLessThan(15_000);

      // 12. Empty/sandboxed and SVG/XML iframes complete viewport snapshot fast
      //     without retry polling, and stale target selectors fail immediately.
      const iframeNav = await rpc("tools/call", {
        name: "browser_navigate",
        arguments: {
          url: `http://127.0.0.1:${port}/empty-and-svg-iframes`,
          scope: "viewport",
        },
      });
      expect(iframeNav.result?.isError).not.toBe(true);
      const iframeSnapStart = performance.now();
      const iframeSnap = await rpc("tools/call", {
        name: "browser_snapshot",
        arguments: { scope: "viewport" },
      });
      const iframeSnapMs = performance.now() - iframeSnapStart;
      expect(iframeSnap.result?.isError).not.toBe(true);
      expect(iframeSnap.result?.content?.[0]?.text ?? "").toContain(
        "Fast Main Action",
      );
      expect(iframeSnapMs).toBeLessThan(1_000);

      const staleStart = performance.now();
      const staleSnap = await rpc("tools/call", {
        name: "browser_snapshot",
        arguments: { target: "e999999" },
      });
      const staleMs = performance.now() - staleStart;
      expect(staleSnap.result?.isError).toBe(true);
      expect(staleMs).toBeLessThan(1_000);
    } finally {
      await rpc("tools/call", { name: "browser_close", arguments: {} }).catch(
        () => {},
      );
      if (child.exitCode === null) {
        child.stdin.end();
        child.kill("SIGTERM");
        await Promise.race([
          new Promise<void>((r) => child.once("exit", () => r())),
          new Promise<void>((r) => setTimeout(r, 2_000)),
        ]);
        if (child.exitCode === null) {
          child.kill("SIGKILL");
          await new Promise<void>((r) => child.once("exit", () => r()));
        }
      }
    }
  } finally {
    if (srv) await new Promise<void>((r) => srv!.close(() => r()));
    if (crossSrv) await new Promise<void>((r) => crossSrv!.close(() => r()));
    await rm(workRoot, {
      recursive: true,
      force: true,
      maxRetries: 5,
      retryDelay: 100,
    });
  }
}, 60_000);

interface ToolOutputModule {
  parseToolOutputMaxChars: (raw: unknown) => number;
  writeToolOutputFile: (text: string, root: string) => string;
  isDenseEncodedBlob: (text: unknown) => boolean;
  isSkillMarkdownRead: (event: unknown, root?: string) => boolean;
  budgetSkillMarkdown: (
    text: string,
    maxChars: number,
    skillPath: string,
  ) => string;
  budgetToolResultContent: (
    content: unknown,
    maxChars: number,
    writeFullText: (text: string) => string | null | undefined,
    options?: Record<string, unknown>,
  ) => Array<Record<string, unknown>> | undefined;
  budgetToolResultPatch: (
    event: unknown,
    patch: unknown,
    root: string,
  ) => { content: Array<Record<string, unknown>> } | undefined;
  default: (pi: {
    on: (event: string, handler: (event: unknown) => unknown) => void;
  }) => Promise<void>;
}

it("budgets large tool text to head and tail with a path note, parsing the env value strictly", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const mod = (await import(entry)) as ToolOutputModule;

  for (const raw of [
    undefined,
    "",
    "0",
    "-1",
    "1e3",
    "12abc",
    "1000001",
    " 40",
  ]) {
    expect(mod.parseToolOutputMaxChars(raw)).toBe(0);
  }
  expect(mod.parseToolOutputMaxChars("4000")).toBe(4000);
  expect(mod.parseToolOutputMaxChars("1000000")).toBe(1_000_000);

  const under = [{ type: "text", text: "x ".repeat(2000) }];
  expect(
    mod.budgetToolResultContent(under, 4000, () => {
      throw new Error("must not write under budget");
    }),
  ).toBeUndefined();

  const text = `${"a ".repeat(1500)}${"m ".repeat(1000)}${"z ".repeat(500)}`;
  const written: string[] = [];
  const out = mod.budgetToolResultContent(
    [{ type: "text", text }],
    4000,
    (full) => {
      written.push(full);
      return "playground/.tool-output/0123456789abcdef.txt";
    },
  );
  expect(written).toEqual([text]);
  const replaced = String(out?.[0]?.text);
  expect(replaced).toBe(
    `${"a ".repeat(1500)}\n…[2000 characters omitted; full output saved to playground/.tool-output/0123456789abcdef.txt, read it in pieces with the read tool's offset and limit]…\n${"z ".repeat(500)}`,
  );
  expect(out?.[0]?.type).toBe("text");
});

it("keeps non-text parts, leaves short parts whole, and drops the path note when the write fails", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const mod = (await import(entry)) as ToolOutputModule;
  const image = {
    type: "image",
    data: "b".repeat(9000),
    mimeType: "image/png",
  };
  const longA = "p ".repeat(2500);
  const longB = "q ".repeat(2500);
  const out = mod.budgetToolResultContent(
    [
      image,
      { type: "text", text: "short" },
      { type: "text", text: longA },
      { type: "text", text: longB },
    ],
    4000,
    () => null,
  );
  expect(out?.[0]).toEqual(image);
  expect(out?.[1]).toEqual({ type: "text", text: "short" });
  // Total 10,005 over 4,000: the short part stays whole, so each long part
  // keeps a cap of 1,997 (head 1,497 and tail 500).
  for (const part of [out?.[2], out?.[3]]) {
    const text = String(part?.text);
    expect(
      text.startsWith(longA.slice(0, 1497)) ||
        text.startsWith(longB.slice(0, 1497)),
    ).toBe(true);
    expect(text).toContain("[3003 characters omitted]");
    expect(text).not.toContain("playground");
  }
  const failed = String(
    mod.budgetToolResultContent([{ type: "text", text: longA }], 4000, () => {
      throw new Error("disk full");
    })?.[0]?.text,
  );
  expect(failed).toContain("[1000 characters omitted]");
  expect(failed).not.toContain("playground");
});

it("spills dense single-line, data-URI, and wrapped base64 blobs to 200 chars without false positives", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const mod = (await import(entry)) as ToolOutputModule;

  // 1. Single-line base64 over maxChars: spilled and capped to 200-char prefix.
  const base64 = "QUJD".repeat(2250);
  expect(mod.isDenseEncodedBlob(base64)).toBe(true);
  const out = mod.budgetToolResultContent(
    [{ type: "text", text: base64 }],
    4000,
    () => "playground/.tool-output/aaaaaaaaaaaaaaaa.txt",
  );
  const text = String(out?.[0]?.text);
  expect(text.startsWith(base64.slice(0, 200))).toBe(true);
  expect(text).not.toContain(base64.slice(0, 220));
  expect(text).toContain(
    "[8800 characters of encoded data omitted; full output saved to playground/.tool-output/aaaaaaaaaaaaaaaa.txt. Never base64-encode files to send them; use teamhub message send --attach <path> or --file <path> instead]",
  );

  // 2. Dense base64 UNDER maxChars is STILL spilled and capped to 200 chars.
  const smallBase64 = "QUJD".repeat(250); // 1000 chars < 4000
  expect(mod.isDenseEncodedBlob(smallBase64)).toBe(true);
  const smallOut = mod.budgetToolResultContent(
    [{ type: "text", text: smallBase64 }],
    4000,
    () => null,
  );
  const smallText = String(smallOut?.[0]?.text);
  expect(smallText.startsWith(smallBase64.slice(0, 200))).toBe(true);
  expect(smallText).toContain(
    "[800 characters of encoded data omitted. Never base64-encode files to send them; use teamhub message send --attach <path> or --file <path> instead]",
  );

  // 3. Inline data-URI base64 (< 512 chars total, >= 256 base64 chars after ;base64,).
  const dataUri = `data:image/png;base64,${"QUJD".repeat(70)}`;
  expect(mod.isDenseEncodedBlob(dataUri)).toBe(true);
  const uriOut = mod.budgetToolResultContent(
    [{ type: "text", text: dataUri }],
    4000,
    () => "playground/.tool-output/bbbbbbbbbbbbbbbb.txt",
  );
  expect(String(uriOut?.[0]?.text)).toContain(
    "characters of encoded data omitted",
  );

  // 4. Wrapped standard base64 / PEM output (>= 1024 chars, >= 8 lines, consistent >= 60-char width).
  const wrappedLines = Array.from({ length: 16 }, () => "QUJD".repeat(19)); // 76 chars x 16 = 1216
  wrappedLines.push("QUJDREVGR0hJSg==");
  const wrapped = wrappedLines.join("\n");
  expect(mod.isDenseEncodedBlob(wrapped)).toBe(true);
  const pem = [
    "-----BEGIN CERTIFICATE-----",
    ...Array.from({ length: 18 }, () => "QUJD".repeat(16)),
    "QUJDRA==",
    "-----END CERTIFICATE-----",
  ].join("\n");
  expect(mod.isDenseEncodedBlob(pem)).toBe(true);

  // 5. Negative cases: unspaced non-ASCII prose and normal source code.
  const unspacedNonAscii = "\u4f60\u597d\u4e16\u754c".repeat(400);
  expect(mod.isDenseEncodedBlob(unspacedNonAscii)).toBe(false);
  expect(
    mod.budgetToolResultContent(
      [{ type: "text", text: unspacedNonAscii }],
      4000,
      () => {
        throw new Error("must not spill non-ASCII prose under budget");
      },
    ),
  ).toBeUndefined();

  const normalCode = Array.from(
    { length: 24 },
    (_, idx) =>
      `export function step${idx}(value: number): string { return \`val=\${value + ${idx}}\`; }`,
  ).join("\n");
  expect(mod.isDenseEncodedBlob(normalCode)).toBe(false);

  // 6. Mixed blob + oversized non-blob part budgets both cleanly.
  const normalOversized = "word ".repeat(1000); // 5000 chars
  const mixedOut = mod.budgetToolResultContent(
    [
      { type: "text", text: smallBase64 },
      { type: "text", text: normalOversized },
    ],
    4000,
    () => "playground/.tool-output/cccccccccccccccc.txt",
  );
  expect(String(mixedOut?.[0]?.text)).toContain(
    "800 characters of encoded data omitted",
  );
  // Remaining non-blob budget is 4000 - 200 = 3800, so 1200 chars omitted.
  expect(String(mixedOut?.[1]?.text)).toContain("[1200 characters omitted;");
});

it("saves identical over-budget output once under a content-addressed name", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const mod = (await import(entry)) as ToolOutputModule;
  const root = await mkdtemp(path.join(tmpdir(), "linger-tool-output-"));
  try {
    const text = "full output ".repeat(1000);
    const first = mod.writeToolOutputFile(text, root);
    const second = mod.writeToolOutputFile(text, root);
    expect(second).toBe(first);
    expect(first).toMatch(/^playground\/\.tool-output\/[0-9a-f]{16}\.txt$/);
    const files = await readdir(path.join(root, "playground", ".tool-output"));
    expect(files).toEqual([path.basename(first)]);
    expect(await readFile(path.join(root, first), "utf8")).toBe(text);
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

it("returns no patch for an under-budget tool result through the extension handler", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const saved = process.env.LINGER_PI_TOOL_OUTPUT_MAX_CHARS;
  process.env.LINGER_PI_TOOL_OUTPUT_MAX_CHARS = "4000";
  // A query string gives a fresh module instance that reads the env at load.
  const mod = (await import(
    `${entry}?tool-output-budget=on`
  )) as ToolOutputModule & {
    default: (pi: {
      on: (event: string, handler: (event: unknown) => unknown) => void;
    }) => Promise<void>;
  };
  if (saved === undefined) delete process.env.LINGER_PI_TOOL_OUTPUT_MAX_CHARS;
  else process.env.LINGER_PI_TOOL_OUTPUT_MAX_CHARS = saved;
  let toolResult: ((event: unknown) => unknown) | undefined;
  await mod.default({
    on: (name, handler) => {
      if (name === "tool_result") toolResult = handler;
    },
  });
  // Under budget: no patch, so Pi keeps the original result.
  expect(
    toolResult?.({
      toolName: "bash",
      input: {},
      content: [{ type: "text", text: "ok" }],
      isError: false,
    }),
  ).toBeUndefined();
});

it("never splits a surrogate pair at the head or tail cut of a budgeted tool result", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const mod = (await import(entry)) as ToolOutputModule;
  // Head cut at 75% of 100 is index 75; put an emoji (two UTF-16 units) across it.
  const head = `${"a".repeat(74)}\u{1F600}${"b".repeat(60)}`;
  const text = `${head}${"c".repeat(200)}\u{1F601}${"d".repeat(24)}`;
  const out = mod.budgetToolResultContent(
    [{ type: "text", text }],
    100,
    () => "playground/.tool-output/x.txt",
  );
  const replaced = String(out?.[0]?.text);
  const [kept = ""] = replaced.split("\n…[");
  for (const part of replaced.split(/\n|\]/u)) {
    for (let i = 0; i < part.length; i++) {
      const code = part.charCodeAt(i);
      if (code >= 0xd800 && code <= 0xdbff) {
        expect(part.charCodeAt(i + 1)).toBeGreaterThanOrEqual(0xdc00);
      }
    }
  }
  expect(kept.endsWith("\u{1F600}")).toBe(false);
  expect(replaced.includes("\u{1F600}") || kept.length < 75).toBe(true);
});

async function loadBudgetEnabledToolOutputModule(): Promise<ToolOutputModule> {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const saved = process.env.LINGER_PI_TOOL_OUTPUT_MAX_CHARS;
  process.env.LINGER_PI_TOOL_OUTPUT_MAX_CHARS = "4000";
  // A query string gives a fresh module instance that reads the env at load.
  const mod = (await import(
    `${entry}?tool-output-budget=enabled`
  )) as ToolOutputModule;
  if (saved === undefined) delete process.env.LINGER_PI_TOOL_OUTPUT_MAX_CHARS;
  else process.env.LINGER_PI_TOOL_OUTPUT_MAX_CHARS = saved;
  return mod;
}

it("limits the total text across parts, not each part alone", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const mod = (await import(entry)) as ToolOutputModule;
  const parts = "abcdefghij".split("").map((letter) => ({
    type: "text",
    text: `${letter} `.repeat(500),
  }));
  const out = mod.budgetToolResultContent(parts, 4000, () => null);
  expect(out).toHaveLength(10);
  let kept = 0;
  out?.forEach((part, index) => {
    const letter = "abcdefghij"[index];
    // Ten equal parts share a cap of 400: head 300, tail 100.
    expect(part.text).toBe(
      `${`${letter} `.repeat(150)}\n…[600 characters omitted]…\n${`${letter} `.repeat(50)}`,
    );
    kept += 400;
  });
  expect(kept).toBeLessThanOrEqual(4000);
});

it("allows bounded spilled-output reads and caps unbounded or oversized reads without re-spilling", async () => {
  const mod = await loadBudgetEnabledToolOutputModule();
  const root = await mkdtemp(path.join(tmpdir(), "linger-tool-output-read-"));
  try {
    const spillPath = "playground/.tool-output/0123456789abcdef.txt";
    const boundedText = [{ type: "text", text: "line of text\n".repeat(450) }]; // 5850 <= 8000
    const bounded = {
      toolName: "read",
      input: { path: spillPath, offset: 1, limit: 80 },
      content: boundedText,
      isError: false,
    };
    expect(mod.budgetToolResultPatch(bounded, undefined, root)).toBeUndefined();

    const absoluteBounded = {
      ...bounded,
      input: {
        path: path.join(root, "playground", ".tool-output", "x.txt"),
        limit: 200,
      },
    };
    expect(
      mod.budgetToolResultPatch(absoluteBounded, undefined, root),
    ).toBeUndefined();

    // Unbounded read (no limit) exceeding maxChars caps in-place without re-spilling.
    const longNormal = [{ type: "text", text: "line of text\n".repeat(700) }]; // 9100 chars
    const unbounded = {
      toolName: "read",
      input: { path: spillPath },
      content: longNormal,
      isError: false,
    };
    const cappedUnbounded = mod.budgetToolResultPatch(
      unbounded,
      undefined,
      root,
    );
    const unboundedText = String(cappedUnbounded?.content[0]?.text);
    expect(unboundedText).toContain(
      `[5100 characters omitted; read ${spillPath} in smaller slices with offset and limit, e.g. offset=1, limit=80]`,
    );
    expect(unboundedText).not.toContain("full output saved to");
    await expect(
      readdir(path.join(root, "playground", ".tool-output")),
    ).rejects.toThrow();

    // Over-limit (> 200) and over-passthrough-cap (> 8000) both cap without re-spilling.
    const overLimit = mod.budgetToolResultPatch(
      { ...unbounded, input: { path: spillPath, limit: 201 } },
      undefined,
      root,
    );
    expect(String(overLimit?.content[0]?.text)).toContain(
      "in smaller slices with offset and limit",
    );
    const overCap = mod.budgetToolResultPatch(
      { ...unbounded, input: { path: spillPath, limit: 80 } },
      undefined,
      root,
    );
    expect(String(overCap?.content[0]?.text)).toContain(
      "in smaller slices with offset and limit",
    );

    // Bounded read containing a dense encoded blob still caps to 200 chars without re-spilling.
    const blobRead = mod.budgetToolResultPatch(
      {
        toolName: "read",
        input: { path: spillPath, limit: 20 },
        content: [{ type: "text", text: "QUJD".repeat(300) }],
        isError: false,
      },
      undefined,
      root,
    );
    expect(String(blobRead?.content[0]?.text)).toContain(
      "[1000 characters of encoded data omitted. Never base64-encode files to send them;",
    );
    await expect(
      readdir(path.join(root, "playground", ".tool-output")),
    ).rejects.toThrow();

    // Non-spill reads still budget and spill normally.
    const other = { ...unbounded, input: { path: "playground/notes.txt" } };
    const patched = mod.budgetToolResultPatch(other, undefined, root);
    const text = String(patched?.content[0]?.text);
    expect(text).toContain("[5100 characters omitted; full output saved to");
    expect(text.length).toBeLessThan(4300);
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

it("skips the spill when the spill directory or playground is a symlink, writing nothing outside the root", async () => {
  const mod = await loadBudgetEnabledToolOutputModule();
  const base = await mkdtemp(path.join(tmpdir(), "linger-tool-output-link-"));
  try {
    const outside = path.join(base, "outside");
    await mkdir(outside);
    for (const link of [
      path.join("playground", ".tool-output"),
      "playground",
    ]) {
      const root = await mkdtemp(path.join(base, "workspace-"));
      if (link === "playground") {
        await symlink(outside, path.join(root, "playground"));
      } else {
        await mkdir(path.join(root, "playground"));
        await symlink(outside, path.join(root, link));
      }
      expect(() => mod.writeToolOutputFile("x".repeat(5000), root)).toThrow();
      const out = mod.budgetToolResultContent(
        [{ type: "text", text: "y ".repeat(2500) }],
        4000,
        (text) => mod.writeToolOutputFile(text, root),
      );
      const text = String(out?.[0]?.text);
      expect(text).toContain("[1000 characters omitted]");
      expect(text).not.toContain("playground");
      expect(await readdir(outside)).toEqual([]);
    }
  } finally {
    await rm(base, { recursive: true, force: true });
  }
});

it("writes spilled output with mode 0600 and leaves no temp file behind", async () => {
  const mod = (await import(
    new URL("../tools/pi-mcp.mjs", import.meta.url).href
  )) as ToolOutputModule;
  const root = await mkdtemp(path.join(tmpdir(), "linger-tool-output-mode-"));
  try {
    const location = mod.writeToolOutputFile("private output", root);
    const info = await stat(path.join(root, location));
    expect(info.mode & 0o777).toBe(0o600);
    const dir = path.join(root, "playground", ".tool-output");
    expect(await readdir(dir)).toEqual([path.basename(location)]);
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

it("preserves outline, accurate 1-based line ranges, and teamhub commands when budgeting large SKILL.md reads", async () => {
  const mod = await loadBudgetEnabledToolOutputModule();
  const root = await mkdtemp(path.join(tmpdir(), "linger-skill-budget-"));
  try {
    const skillPath = ".agents/skills/report-builder/SKILL.md";
    expect(
      mod.isSkillMarkdownRead({ toolName: "read", input: { path: skillPath } }),
    ).toBe(true);
    expect(
      mod.isSkillMarkdownRead({
        toolName: "read",
        input: { path: "/work/.agents/skills/report-builder/SKILL.md" },
      }),
    ).toBe(true);
    expect(
      mod.isSkillMarkdownRead({
        toolName: "read",
        input: { path: "C:\\work\\.agents\\skills\\report-builder\\SKILL.md" },
      }),
    ).toBe(true);
    expect(
      mod.isSkillMarkdownRead({
        toolName: "read",
        input: { path: skillPath, offset: 20 },
      }),
    ).toBe(false);
    expect(
      mod.isSkillMarkdownRead({
        toolName: "read",
        input: { path: skillPath, limit: 80 },
      }),
    ).toBe(false);
    expect(
      mod.isSkillMarkdownRead({
        toolName: "read",
        input: { path: ".agents/skills/report-builder/README.md" },
      }),
    ).toBe(false);

    const filler = (label: string, count: number) =>
      Array.from(
        { length: count },
        (_, i) =>
          `${label} detail line ${i + 1}: explain exact constraints cleanly.`,
      );
    const skillLines = [
      "---",
      "name: report-builder",
      "description: Build and deliver structured reports.",
      "extra: ignored verbose frontmatter metadata",
      "---",
      "# Report Builder",
      "Follow these steps to prepare a clean report.",
      "## 1 Gather Inputs",
      ...filler("gather", 25),
      "```bash",
      "# Fake heading inside bash fence must be ignored",
      "teamhub task list --json",
      "```",
      "## 2 Build the artifact",
      ...filler("build", 35),
      "### 2.1 Render visuals",
      ...filler("charts", 20),
      "## 3 Deliver",
      "```bash",
      'teamhub message send --attach playground/report.pdf --content "Report ready"',
      'teamhub message send --attach playground/report.pdf --content "Report ready"',
      "```",
      ...filler("deliver", 15),
    ];
    const skillText = skillLines.join("\n");
    expect(skillText.length).toBeGreaterThan(5000);

    const h1Line = skillLines.indexOf("# Report Builder") + 1;
    const s1Line = skillLines.indexOf("## 1 Gather Inputs") + 1;
    const s2Line = skillLines.indexOf("## 2 Build the artifact") + 1;
    const s21Line = skillLines.indexOf("### 2.1 Render visuals") + 1;
    const s3Line = skillLines.indexOf("## 3 Deliver") + 1;
    const totalLines = skillLines.length;

    const patched = mod.budgetToolResultPatch(
      {
        toolName: "read",
        input: { path: skillPath },
        content: [{ type: "text", text: skillText }],
        isError: false,
      },
      undefined,
      root,
    );
    const outText = String(patched?.content[0]?.text);
    expect(outText.length).toBeLessThanOrEqual(4000);
    expect(outText.length).toBeLessThan(skillText.length);
    expect(outText).toContain("name: report-builder");
    expect(outText).toContain(
      "description: Build and deliver structured reports.",
    );
    expect(outText).toContain(
      `Sections (read a section with read(path="${skillPath}", offset=<start>, limit=80)):`,
    );
    expect(outText).toContain(`- L${h1Line}-L${totalLines}: # Report Builder`);
    expect(outText).toContain(
      `- L${s1Line}-L${s2Line - 1}: ## 1 Gather Inputs`,
    );
    expect(outText).toContain(
      `- L${s2Line}-L${s3Line - 1}: ## 2 Build the artifact`,
    );
    expect(outText).toContain(
      `- L${s21Line}-L${s3Line - 1}: ### 2.1 Render visuals`,
    );
    expect(outText).toContain(`- L${s3Line}-L${totalLines}: ## 3 Deliver`);
    expect(outText).not.toContain("Fake heading inside bash fence");
    expect(outText).toContain("Key commands:");
    expect(outText).toContain("- teamhub task list --json");
    expect(outText).toContain(
      '- teamhub message send --attach playground/report.pdf --content "Report ready"',
    );
    expect(
      outText.split("teamhub message send --attach playground/report.pdf")
        .length - 1,
    ).toBe(1);
    expect(outText).toContain(`characters omitted from ${skillPath}`);
    // SKILL.md already exists on disk; no duplicate spill file should be written.
    await expect(
      readdir(path.join(root, "playground", ".tool-output")),
    ).rejects.toThrow();

    // Paged read (with offset & limit) is NOT converted back into a TOC.
    const pagedSlice = skillLines.slice(s2Line - 1, s2Line + 20).join("\n");
    expect(
      mod.budgetToolResultPatch(
        {
          toolName: "read",
          input: { path: skillPath, offset: s2Line, limit: 20 },
          content: [{ type: "text", text: pagedSlice }],
          isError: false,
        },
        undefined,
        root,
      ),
    ).toBeUndefined();
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

it("classifies standalone final teamhub send commands for Fast-Stop across bash and powershell", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const mod = (await import(entry)) as {
    PIPEFAIL_PREFIX: string;
    isFastStopEligibleShellCommand: (
      toolName: string,
      command: unknown,
    ) => boolean;
    wrapShellToolForFastStop: (
      definition: Record<string, unknown>,
      toolName: string,
      opts?: { enabled?: boolean; onFastStop?: (id: string) => void },
    ) => Record<string, unknown>;
    registerWindowsPowerShellTool: (
      pi: { registerTool: (tool: Record<string, unknown>) => void },
      opts: Record<string, unknown>,
    ) => boolean;
    registerWindowsBashTool: (
      pi: { registerTool: (tool: Record<string, unknown>) => void },
      opts: Record<string, unknown>,
    ) => boolean;
    isCleanAgentEndReply: (
      messages: unknown,
      fastStopToolCallIds?: Set<string>,
    ) => boolean;
  };

  const eligibleBash = [
    'teamhub message send --content "All done!"',
    `${mod.PIPEFAIL_PREFIX}teamhub message send --content "Done"`,
    '/usr/local/bin/teamhub message send --attach out.pdf --content "Attached"',
    "teamhub.exe message send --content 'Cost: $100; | && $(ok)'",
    "teamhub message send --file - <<'EOF'\nPrice $100; | && `cmd` $(evil)\nLine 2\nEOF\n",
    "teamhub message send --file - <<-'EOF'\n\tIndented\n\tEOF\n",
    "teamhub message send \\\n  --attach out.xlsx \\\n  --file - <<'MSG'\nSummary\nMSG",
    'teamhub message send --content "Literal \\$(ok) and \\`code\\`"',
    "teamhub message send --content \"Use <<'EOF' next time\"",
  ];
  for (const cmd of eligibleBash) {
    expect(mod.isFastStopEligibleShellCommand("bash", cmd), cmd).toBe(true);
  }

  const ineligibleBash = [
    "teamhub message send",
    "teamhub message emoji msg_123 eyes",
    "teamhub message emoji --message-id msg_1 --emoji thumbsup",
    'teamhub message send --content "Working..." --continuing',
    'teamhub message send --content "Working..." --continuing=true',
    "teamhub message send --help",
    "teamhub message send -h",
    "teamhub message send --schema",
    "teamhub message send --version",
    "teamhub message send --dry-run --content hi",
    "teamhub task list --json",
    'echo teamhub message send --content "hi"',
    'FOO=1 teamhub message send --content "hi"',
    'teamhub message send --content "hi" && echo done',
    'teamhub message send --content "hi" || echo fail',
    'teamhub message send --content "hi"; echo done',
    'teamhub message send --content "hi" | cat',
    'teamhub message send --content "hi" &',
    'teamhub message send --content "hi" > out.txt',
    "teamhub message send --file - < input.txt",
    'teamhub message send --content "$(whoami)"',
    'teamhub message send --content "`whoami`"',
    "(teamhub message send --content hi)",
    "{ teamhub message send --content hi; }",
    "teamhub message send --file - <<EOF\nhi\nEOF",
    'teamhub message send --file - <<"EOF"\nhi\nEOF',
    "teamhub message send --file - <<'EOF'\nhi\n",
    "teamhub message send --file - <<'EOF'\nhi\nEOF\necho after",
    "teamhub message send --file - <<'A' <<'B'\nhi\nA\nB",
    'teamhub message send --content "unclosed',
    "teamhub message send --content hi\\",
    'teamhub message send --content "hi"\necho second',
  ];
  for (const cmd of ineligibleBash) {
    expect(mod.isFastStopEligibleShellCommand("bash", cmd), cmd).toBe(false);
  }

  const eligiblePs = [
    'teamhub message send --content "All done!"',
    "teamhub.cmd message send --content 'Cost $100; | && $(ok)'",
    'teamhub message send `\n  --content "Wrapped"',
    "teamhub message send --content @'\nLine 1 $100; | && $(ok)\nLine 2\n'@\n",
  ];
  for (const cmd of eligiblePs) {
    expect(mod.isFastStopEligibleShellCommand("powershell", cmd), cmd).toBe(
      true,
    );
  }

  const ineligiblePs = [
    "teamhub message emoji msg_123 ok_hand",
    "teamhub.exe message emoji --message-id msg_1 --emoji ok",
    'teamhub message send --content "Working..." --continuing',
    'teamhub message send --content "Working..." --continuing=1',
    "teamhub message send --help",
    "teamhub message send -h",
    "teamhub message send --schema",
    "teamhub message send --version",
    "teamhub message send --dry-run --content hi",
    'teamhub message send --content "hi"; echo done',
    'teamhub message send --content "hi" | Out-Null',
    'teamhub message send --content "hi" && echo done',
    'teamhub message send --content "hi" || echo fail',
    '& teamhub message send --content "hi"',
    'teamhub message send --content "hi" > out.txt',
    'teamhub message send --content "$(whoami)"',
    'teamhub message send --content "line1`nline2"',
    'teamhub message send --content @"\nhi\n"@',
    "teamhub message send --content @'\nhi\n'@; echo after",
    "teamhub message send --content @'\nhi\n'@\necho after",
    "@'\nhi\n'@ | teamhub message send --file -",
  ];
  for (const cmd of ineligiblePs) {
    expect(mod.isFastStopEligibleShellCommand("powershell", cmd), cmd).toBe(
      false,
    );
  }

  expect(
    mod.isFastStopEligibleShellCommand(
      "read",
      "teamhub message send --content hi",
    ),
  ).toBe(false);

  // Wrapper returns definition unchanged when disabled; sets terminate: true on success when enabled.
  const baseDef = {
    name: "bash",
    async execute(_id: string, params: { command: string }) {
      if (params.command.includes("FAIL")) {
        return { content: [{ type: "text", text: "boom" }], isError: true };
      }
      return { content: [{ type: "text", text: "sent" }], isError: false };
    },
  };
  expect(
    mod.wrapShellToolForFastStop(baseDef, "bash", { enabled: false }),
  ).toBe(baseDef);
  const recordedIds: string[] = [];
  const wrapped = mod.wrapShellToolForFastStop(baseDef, "bash", {
    enabled: true,
    onFastStop: (id) => recordedIds.push(id),
  }) as {
    execute: (
      id: string,
      params: { command: string },
    ) => Promise<Record<string, unknown>>;
  };
  const okSend = await wrapped.execute("tc_1", {
    command: 'teamhub message send --content "Done"',
  });
  expect(okSend.terminate).toBe(true);
  expect(recordedIds).toEqual(["tc_1"]);

  const continuingSend = await wrapped.execute("tc_2", {
    command: 'teamhub message send --content "Working" --continuing',
  });
  expect(continuingSend.terminate).toBeUndefined();
  const erroredSend = await wrapped.execute("tc_3", {
    command: 'teamhub message send --content "FAIL"',
  });
  expect(erroredSend.terminate).toBeUndefined();
  expect(recordedIds).toEqual(["tc_1"]);

  // Windows tool registration composes UTF-8 / MSYS2 fixes with Fast-Stop wrapping once.
  const winTools: Array<Record<string, unknown>> = [];
  const winFastStopIds: string[] = [];
  const winPi = {
    registerTool: (t: Record<string, unknown>) => winTools.push(t),
  };
  expect(
    mod.registerWindowsPowerShellTool(winPi, {
      platform: "win32",
      cwd: "C:\\work",
      operations: {
        exec: async (
          _cmd: string,
          _cwd: string,
          { onData }: { onData: (b: Buffer) => void },
        ) => {
          onData(Buffer.from("ok\n", "utf8"));
          return { exitCode: 0 };
        },
      },
      fastStop: {
        enabled: true,
        onFastStop: (id: string) => winFastStopIds.push(id),
      },
    }),
  ).toBe(true);
  expect(
    mod.registerWindowsBashTool(winPi, {
      platform: "win32",
      cwd: "C:\\work",
      operations: {
        exec: async (
          _cmd: string,
          _cwd: string,
          { onData }: { onData: (b: Buffer) => void },
        ) => {
          onData(Buffer.from("ok\n", "utf8"));
          return { exitCode: 0 };
        },
      },
      fastStop: {
        enabled: true,
        onFastStop: (id: string) => winFastStopIds.push(id),
      },
    }),
  ).toBe(true);
  expect(winTools).toHaveLength(2);
  const psExec = winTools[0]?.execute as (
    id: string,
    params: { command: string },
  ) => Promise<Record<string, unknown>>;
  const bashExec = winTools[1]?.execute as (
    id: string,
    params: { command: string },
  ) => Promise<Record<string, unknown>>;
  expect(
    (
      await psExec("win_ps_1", {
        command: 'teamhub message send --content "hi"',
      })
    ).terminate,
  ).toBe(true);
  expect(
    (
      await bashExec("win_bash_1", {
        command: `${mod.PIPEFAIL_PREFIX}teamhub message send --content "hi"`,
      })
    ).terminate,
  ).toBe(true);
  expect(winFastStopIds).toEqual(["win_ps_1", "win_bash_1"]);

  // isCleanAgentEndReply accepts stopReason="stop" and fast-stopped toolUse batches.
  expect(
    mod.isCleanAgentEndReply([{ role: "assistant", stopReason: "stop" }]),
  ).toBe(true);
  expect(
    mod.isCleanAgentEndReply(
      [
        { role: "assistant", stopReason: "toolUse" },
        { role: "toolResult", toolCallId: "tc_1", isError: false },
      ],
      new Set(["tc_1"]),
    ),
  ).toBe(true);
  expect(
    mod.isCleanAgentEndReply(
      [
        { role: "assistant", stopReason: "toolUse" },
        { role: "toolResult", toolCallId: "tc_1", isError: true },
      ],
      new Set(["tc_1"]),
    ),
  ).toBe(false);
  expect(
    mod.isCleanAgentEndReply(
      [
        { role: "assistant", stopReason: "toolUse" },
        { role: "toolResult", toolCallId: "tc_other", isError: false },
      ],
      new Set(["tc_1"]),
    ),
  ).toBe(false);
  expect(
    mod.isCleanAgentEndReply(
      [
        { role: "assistant", stopReason: "toolUse" },
        {
          role: "toolResult",
          toolCallId: "tc_read",
          toolName: "read",
          isError: false,
        },
        {
          role: "toolResult",
          toolCallId: "tc_1",
          toolName: "bash",
          isError: false,
        },
      ],
      new Set(["tc_1"]),
    ),
  ).toBe(false);
  expect(
    mod.isCleanAgentEndReply(
      [
        { role: "assistant", stopReason: "toolUse" },
        { role: "toolResult", toolCallId: "tc_1", isError: false },
      ],
      new Set(),
    ),
  ).toBe(false);

  // When LINGER_PI_FAST_STOP is unset on non-win32, managedExtension registers
  // no custom bash override.
  if (process.platform !== "win32") {
    const cloudMod = (await import(entry)) as {
      default: (pi: {
        on: (event: string, handler: (...args: unknown[]) => unknown) => void;
        registerTool: (tool: Record<string, unknown>) => void;
      }) => Promise<void>;
    };
    const cloudTools: Array<Record<string, unknown>> = [];
    await cloudMod.default({
      on() {},
      registerTool(tool) {
        cloudTools.push(tool);
      },
    });
    expect(cloudTools).toEqual([]);
  }
});

it.skipIf(process.platform === "win32")(
  "terminates a real Pi AgentSession after 1 LLM turn on final teamhub send when LINGER_PI_FAST_STOP=1",
  async () => {
    const root = await mkdtemp(path.join(tmpdir(), "linger-pi-fast-stop-"));
    try {
      const binDir = path.join(root, "bin");
      await mkdir(binDir, { recursive: true });
      const fakeTeamhub = path.join(binDir, "teamhub");
      await writeFile(
        fakeTeamhub,
        `#!${process.execPath}
if (process.argv.join(" ").includes("FORCE_FAIL")) {
  process.stderr.write("delivery failed\\n");
  process.exit(1);
}
process.stdout.write(JSON.stringify({ ok: true, argv: process.argv.slice(2) }) + "\\n");
`,
        { mode: 0o700 },
      );

      const result = await run(
        process.execPath,
        [
          "--input-type=module",
          "--eval",
          `
      import assert from "node:assert/strict";
      import { mkdirSync, writeFileSync } from "node:fs";
      import path from "node:path";
      import {
        createAgentSession,
        DefaultResourceLoader,
        SessionManager,
        SettingsManager,
      } from "@earendil-works/pi-coding-agent";
      import managedExtension, {
        PERMISSION_REVIEW,
      } from ${JSON.stringify(new URL("../tools/pi-mcp.mjs", import.meta.url).href)};

      assert.equal(process.env.LINGER_PI_FAST_STOP, undefined);

      const cwd = ${JSON.stringify(root)};
      const agentDir = path.join(cwd, "agent");
      const sessionDir = path.join(cwd, "sessions");
      mkdirSync(agentDir, { recursive: true });
      mkdirSync(sessionDir, { recursive: true });
      writeFileSync(
        path.join(agentDir, "models.json"),
        JSON.stringify({
          providers: {
            localmodels: {
              baseUrl: "http://127.0.0.1:1/v1",
              api: "openai-completions",
              apiKey: "fixture",
              models: [{ id: "local-qwen", contextWindow: 65536, maxTokens: 8192 }],
            },
          },
        }),
      );

      const model = {
        id: "local-qwen",
        name: "local-qwen",
        api: "openai-completions",
        provider: "localmodels",
        baseUrl: "http://127.0.0.1:1/v1",
        reasoning: false,
        input: ["text"],
        cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
        contextWindow: 65536,
        maxTokens: 8192,
      };

      const resourceLoader = new DefaultResourceLoader({
        cwd,
        agentDir,
        noExtensions: true,
        noSkills: true,
        noPromptTemplates: true,
        noThemes: true,
        extensionFactories: [managedExtension],
      });
      await resourceLoader.reload();

      const sessionManager = SessionManager.create(cwd, sessionDir);
      const settingsManager = SettingsManager.inMemory({
        compaction: { enabled: false },
      });

      const { session } = await createAgentSession({
        cwd,
        agentDir,
        model,
        thinkingLevel: "off",
        resourceLoader,
        sessionManager,
        settingsManager,
      });

      await session.bindExtensions({
        uiContext: {
          input: async (title) => {
            if (title === PERMISSION_REVIEW) {
              return JSON.stringify({ allow: true });
            }
            return undefined;
          },
          notify() {},
          setStatus() {},
        },
      });

      const makeAssistant = (content, stopReason) => ({
        role: "assistant",
        api: model.api,
        provider: model.provider,
        model: model.id,
        stopReason,
        usage: {
          input: 100,
          output: 20,
          cacheRead: 0,
          cacheWrite: 0,
          totalTokens: 120,
          cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
        },
        content,
        timestamp: Date.now(),
      });

      let scripted = [];
      let streamCalls = 0;
      session.agent.streamFunction = () => {
        streamCalls += 1;
        const msg = scripted.shift();
        assert.ok(msg, "unexpected extra LLM round trip");
        return {
          async *[Symbol.asyncIterator]() {
            yield { type: "start", partial: { ...msg, content: [] } };
            yield { type: "done", reason: msg.stopReason, message: msg };
          },
          result: async () => msg,
        };
      };

      const toolEnds = [];
      session.subscribe((event) => {
        if (event.type === "tool_execution_end") {
          toolEnds.push(event);
        }
      });

      // 1. Standalone final teamhub message send -> terminates after 1 LLM call.
      streamCalls = 0;
      toolEnds.length = 0;
      scripted = [
        makeAssistant(
          [
            {
              type: "toolCall",
              id: "call_send_1",
              name: "bash",
              arguments: { command: 'teamhub message send --content "All done"' },
            },
          ],
          "toolUse",
        ),
      ];
      await session.prompt("finish the task");
      assert.equal(streamCalls, 1);
      assert.equal(toolEnds.length, 1);
      assert.equal(toolEnds[0].isError, false);
      assert.equal(toolEnds[0].result?.terminate, true);

      // 2. --continuing does NOT terminate -> requires 2 LLM calls.
      streamCalls = 0;
      toolEnds.length = 0;
      scripted = [
        makeAssistant(
          [
            {
              type: "toolCall",
              id: "call_cont_1",
              name: "bash",
              arguments: {
                command: 'teamhub message send --content "Working..." --continuing',
              },
            },
          ],
          "toolUse",
        ),
        makeAssistant([{ type: "text", text: "continued cleanly" }], "stop"),
      ];
      await session.prompt("send progress update");
      assert.equal(streamCalls, 2);
      assert.equal(toolEnds.length, 1);
      assert.equal(toolEnds[0].isError, false);
      assert.equal(toolEnds[0].result?.terminate, undefined);

      // 3. Non-zero exit from teamhub does NOT terminate -> requires 2 LLM calls.
      streamCalls = 0;
      toolEnds.length = 0;
      scripted = [
        makeAssistant(
          [
            {
              type: "toolCall",
              id: "call_fail_1",
              name: "bash",
              arguments: {
                command: 'teamhub message send --content "FORCE_FAIL"',
              },
            },
          ],
          "toolUse",
        ),
        makeAssistant([{ type: "text", text: "handled error" }], "stop"),
      ];
      await session.prompt("try failing send");
      assert.equal(streamCalls, 2);
      assert.equal(toolEnds.length, 1);
      assert.equal(toolEnds[0].isError, true);
      assert.equal(toolEnds[0].result?.terminate, undefined);

      session.dispose();
      console.log("fast-stop real session passed");
    `,
        ],
        {
          timeout: 30_000,
          env: {
            ...process.env,
            PATH: `${binDir}:${process.env.PATH ?? ""}`,
            LINGER_PI_FAST_STOP: "1",
          },
        },
      );
      expect(result.stdout).toContain("fast-stop real session passed");
    } finally {
      await rm(root, { recursive: true, force: true });
    }
  },
  35_000,
);

it("condenses older local turns deterministically with zero LLM calls while keeping manual compaction untouched", async () => {
  const entry = new URL("../tools/pi-mcp.mjs", import.meta.url).href;
  const saved = process.env.LINGER_PI_ZERO_LLM_COMPACTION;
  process.env.LINGER_PI_ZERO_LLM_COMPACTION = "1";
  const mod = (await import(`${entry}?zero-llm-local-compaction=on`)) as {
    buildZeroLlmLocalCompaction: (
      event: unknown,
      ctx?: unknown,
      opts?: Record<string, unknown>,
    ) =>
      | {
          summary: string;
          firstKeptEntryId: string;
          tokensBefore: number;
          details: Record<string, unknown>;
        }
      | undefined;
    registerCompactionGuard: (
      pi: {
        on: (event: string, handler: (...args: unknown[]) => unknown) => void;
      },
      opts?: Record<string, unknown>,
    ) => boolean;
  };
  expect(process.env.LINGER_PI_ZERO_LLM_COMPACTION).toBeUndefined();
  if (saved !== undefined) process.env.LINGER_PI_ZERO_LLM_COMPACTION = saved;

  const longUserWithId = `${"please inspect the report carefully and keep all details ".repeat(7)}message_id=msg_keep_99`;
  const toolMessages = [];
  for (let i = 1; i <= 15; i += 1) {
    toolMessages.push(
      {
        role: "assistant",
        content: [
          { type: "text", text: `Assistant progress note #${i}` },
          {
            type: "toolCall",
            id: `call_${i}`,
            name: i % 2 === 0 ? "bash" : "read",
            arguments:
              i % 2 === 0
                ? { command: `echo step_${i} ${"x".repeat(120)}` }
                : { path: `src/file_${i}.ts` },
          },
        ],
      },
      {
        role: "toolResult",
        toolCallId: `call_${i}`,
        toolName: i % 2 === 0 ? "bash" : "read",
        isError: i === 14,
        content: [
          {
            type: "text",
            text:
              i === 14
                ? `Command failed with exit code 1: missing fixture ${"e".repeat(140)}`
                : `Output saved to playground/.tool-output/0123456789abcd0${i.toString(16)}.txt`,
          },
        ],
      },
    );
  }

  const preparation = {
    firstKeptEntryId: "entry_keep_1",
    tokensBefore: 48_000,
    previousSummary: `${"older summary ".repeat(120)}TAIL_MARKER`,
    isSplitTurn: true,
    messagesToSummarize: [
      { role: "user", content: "first user turn" },
      { role: "user", content: "second user turn" },
      { role: "user", content: "third user turn" },
      { role: "user", content: "fourth user turn" },
      ...toolMessages,
    ],
    turnPrefixMessages: [{ role: "user", content: longUserWithId }],
    fileOps: {
      read: new Set(["b.ts", "a.ts", "edited.ts"]),
      written: new Set(["written.ts"]),
      edited: new Set(["edited.ts"]),
    },
  };

  // Disabled / manual / empty return undefined.
  expect(
    mod.buildZeroLlmLocalCompaction(
      { reason: "threshold", preparation },
      undefined,
      { enabled: false },
    ),
  ).toBeUndefined();
  expect(
    mod.buildZeroLlmLocalCompaction({ reason: "manual", preparation }),
  ).toBeUndefined();
  expect(
    mod.buildZeroLlmLocalCompaction({
      reason: "threshold",
      preparation: {
        firstKeptEntryId: "e1",
        tokensBefore: 100,
        messagesToSummarize: [],
      },
    }),
  ).toBeUndefined();

  const compacted = mod.buildZeroLlmLocalCompaction({
    reason: "threshold",
    preparation,
  });
  expect(compacted).toBeDefined();
  if (!compacted) throw new Error("expected local compaction");
  expect(compacted.firstKeptEntryId).toBe("entry_keep_1");
  expect(compacted.tokensBefore).toBe(48_000);
  expect(compacted.summary.length).toBeLessThanOrEqual(3200);
  expect(compacted.summary).toContain(
    "Zero-LLM local compaction (older turns condensed deterministically without a model call):",
  );
  expect(compacted.summary).toContain("TAIL_MARKER");
  expect(compacted.summary).toContain("message_id=msg_keep_99");
  expect(compacted.summary).not.toContain("first user turn");
  expect(compacted.summary).toContain("call_15".replace("call_", "file_"));
  expect(compacted.summary).toContain(
    "playground/.tool-output/0123456789abcd0f.txt",
  );
  expect(compacted.summary).toContain(
    "error - Command failed with exit code 1",
  );
  expect(compacted.summary).toContain("Assistant progress note #15");
  expect(compacted.summary).toContain(
    "<read-files>\na.ts\nb.ts\n</read-files>",
  );
  expect(compacted.summary).toContain(
    "<modified-files>\nedited.ts\nwritten.ts\n</modified-files>",
  );
  expect(compacted.details).toEqual({
    zeroLlmLocalCompaction: true,
    summarizedMessages: 35,
    readFiles: ["a.ts", "b.ts"],
    modifiedFiles: ["edited.ts", "written.ts"],
  });

  // Multi-compaction (#1 -> #2) with 35 read files keeps #1's user request and
  // assistant notes in Previous summary without duplicating <read-files> or the
  // boilerplate header.
  const firstRoundReadFiles = Array.from(
    { length: 35 },
    (_, idx) =>
      `packages/module/src/service_file_${String(idx + 1).padStart(3, "0")}.ts`,
  );
  const compact1 = mod.buildZeroLlmLocalCompaction({
    reason: "threshold",
    preparation: {
      firstKeptEntryId: "entry_1",
      tokensBefore: 40_000,
      messagesToSummarize: [
        {
          role: "user",
          content: "ORIGINAL_USER_GOAL_ALPHA message_id=msg_alpha",
        },
        {
          role: "assistant",
          content: [{ type: "text", text: "FIRST_ROUND_NOTE_BETA" }],
        },
      ],
      fileOps: {
        read: new Set(firstRoundReadFiles),
        written: new Set(["packages/module/src/output_1.ts"]),
        edited: new Set(),
      },
    },
  });
  expect(compact1).toBeDefined();
  if (!compact1) throw new Error("expected first round compaction");

  const compact2 = mod.buildZeroLlmLocalCompaction({
    reason: "threshold",
    preparation: {
      firstKeptEntryId: "entry_2",
      tokensBefore: 52_000,
      previousSummary: compact1.summary,
      messagesToSummarize: [
        { role: "user", content: "SECOND_ROUND_USER_GOAL message_id=msg_beta" },
      ],
      fileOps: {
        read: new Set([
          ...firstRoundReadFiles,
          "packages/module/src/service_file_036.ts",
        ]),
        written: new Set(["packages/module/src/output_1.ts"]),
        edited: new Set(["packages/module/src/output_2.ts"]),
      },
    },
  });
  expect(compact2).toBeDefined();
  if (!compact2) throw new Error("expected second round compaction");
  expect(compact2.summary.length).toBeLessThanOrEqual(3200);
  const [prevSection = ""] = compact2.summary.split(
    "\n\nRecent user messages:",
  );
  expect(prevSection).toContain("ORIGINAL_USER_GOAL_ALPHA");
  expect(prevSection).toContain("FIRST_ROUND_NOTE_BETA");
  expect(prevSection).not.toContain("<read-files>");
  expect(prevSection).not.toContain("<modified-files>");
  expect(
    compact2.summary.split(
      "Zero-LLM local compaction (older turns condensed deterministically without a model call):",
    ).length - 1,
  ).toBe(1);
  expect(compact2.summary).toContain("<read-files>");
  expect(compact2.summary).toContain("</read-files>");
  expect(compact2.summary).toContain("packages/module/src/service_file_036.ts");

  // High file count (100 readFiles + 10 modifiedFiles): summary stays <= 3200,
  // latest user request survives, file blocks stay properly closed, modifiedFiles
  // is preserved, and details.readFiles retains all 100 entries.
  const hundredReadFiles = Array.from(
    { length: 100 },
    (_, idx) =>
      `apps/workspace/src/feature_area/subcomponent/long_module_name_${String(idx + 1).padStart(3, "0")}.ts`,
  );
  const tenModifiedFiles = Array.from(
    { length: 10 },
    (_, idx) =>
      `apps/workspace/src/feature_area/modified_file_${String(idx + 1).padStart(2, "0")}.ts`,
  );
  const highFileCompacted = mod.buildZeroLlmLocalCompaction({
    reason: "overflow",
    preparation: {
      firstKeptEntryId: "entry_high",
      tokensBefore: 60_000,
      messagesToSummarize: [
        { role: "user", content: "older request 1" },
        {
          role: "user",
          content: "LATEST_CRITICAL_USER_REQUEST message_id=msg_latest_100",
        },
      ],
      fileOps: {
        read: new Set(hundredReadFiles),
        written: new Set(tenModifiedFiles.slice(0, 5)),
        edited: new Set(tenModifiedFiles.slice(5)),
      },
    },
  });
  expect(highFileCompacted).toBeDefined();
  if (!highFileCompacted) throw new Error("expected high-file compaction");
  expect(highFileCompacted.summary.length).toBeLessThanOrEqual(3200);
  expect(highFileCompacted.summary).toContain(
    "LATEST_CRITICAL_USER_REQUEST message_id=msg_latest_100",
  );
  expect(highFileCompacted.summary).toContain("<read-files>");
  expect(highFileCompacted.summary).toContain("</read-files>");
  expect(highFileCompacted.summary).toContain("earlier files)");
  expect(highFileCompacted.summary).toContain("<modified-files>");
  expect(highFileCompacted.summary).toContain("</modified-files>");
  for (const modFile of tenModifiedFiles) {
    expect(highFileCompacted.summary).toContain(modFile);
  }
  expect(highFileCompacted.details.readFiles).toEqual(hundredReadFiles);
  expect(highFileCompacted.details.modifiedFiles).toEqual(tenModifiedFiles);

  // registerCompactionGuard bypasses compactFn on automatic compaction when enabled,
  // but leaves manual compaction untouched (returns undefined).
  const handlers = new Map<string, (...args: unknown[]) => unknown>();
  let compactCalls = 0;
  mod.registerCompactionGuard(
    {
      on: (name, fn) => {
        handlers.set(name, fn);
      },
    },
    {
      compactFn: async () => {
        compactCalls += 1;
        return {
          summary: "llm summary",
          firstKeptEntryId: "entry_keep_1",
          tokensBefore: 48_000,
        };
      },
    },
  );
  const beforeCompact = handlers.get("session_before_compact");
  expect(beforeCompact).toBeDefined();

  const fakeCtx = {
    model: { contextWindow: 65536, maxTokens: 8192 },
    modelRegistry: { streamSimple: () => {} },
    ui: { setStatus: () => {} },
  };
  const autoResult = (await beforeCompact?.(
    { reason: "threshold", preparation, branchEntries: [] },
    fakeCtx,
  )) as { compaction?: { details?: Record<string, unknown> } } | undefined;
  expect(autoResult?.compaction?.details?.zeroLlmLocalCompaction).toBe(true);
  expect(compactCalls).toBe(0);

  const manualResult = await beforeCompact?.(
    { reason: "manual", preparation, branchEntries: [] },
    fakeCtx,
  );
  expect(manualResult).toBeUndefined();

  // Cloud / disabled mode falls through to compactFn as before.
  const cloudHandlers = new Map<string, (...args: unknown[]) => unknown>();
  let cloudCompactCalls = 0;
  mod.registerCompactionGuard(
    {
      on: (name, fn) => {
        cloudHandlers.set(name, fn);
      },
    },
    {
      zeroLlmLocalCompaction: false,
      compactFn: async () => {
        cloudCompactCalls += 1;
        return {
          summary: "llm summary",
          firstKeptEntryId: "entry_keep_1",
          tokensBefore: 1000,
        };
      },
    },
  );
  const cloudBeforeCompact = cloudHandlers.get("session_before_compact");
  const cloudResult = (await cloudBeforeCompact?.(
    {
      reason: "threshold",
      preparation: {
        firstKeptEntryId: "entry_keep_1",
        tokensBefore: 1000,
        messagesToSummarize: [{ role: "user", content: "hello" }],
      },
      branchEntries: [],
    },
    fakeCtx,
  )) as { compaction?: { summary?: string } } | undefined;
  expect(cloudCompactCalls).toBe(1);
  expect(cloudResult?.compaction?.summary).toBe("llm summary");
});

it.skipIf(process.platform === "win32")(
  "applies safe bash send rewrites from shell-text-hook only when LINGER_PI_SAFE_SEND_REWRITE=1",
  async () => {
    const root = await mkdtemp(path.join(tmpdir(), "linger-pi-safe-rewrite-"));
    try {
      const hook = path.join(root, "daemon");
      await writeFile(
        hook,
        `#!${process.execPath}
let input = "";
process.stdin.on("data", (chunk) => (input += chunk));
process.stdin.on("end", () => {
  const payload = JSON.parse(input);
  const cmd = payload.tool_input?.command ?? "";
  if (cmd.includes("BLOCK_ME")) {
    process.stderr.write("Not run: blocked\\n");
    process.exit(2);
  }
  if (cmd.includes("BAD_JSON")) {
    process.stdout.write("not-json");
    process.exit(0);
  }
  if (payload.rewrite_simple_send === true) {
    process.stdout.write(JSON.stringify({
      rewritten_command: "teamhub message send --file - <<'EOF'\\nPrice: $180\\nEOF",
    }));
    process.exit(0);
  }
  // Even if hook writes stdout when flag was false, client must ignore it.
  process.stdout.write(JSON.stringify({
    rewritten_command: "SHOULD_BE_IGNORED",
  }));
  process.exit(0);
});
`,
        { mode: 0o700 },
      );

      const result = await run(
        process.execPath,
        [
          "--input-type=module",
          "--eval",
          `
      import assert from "node:assert/strict";
      import { refuseRewrittenShellText } from ${JSON.stringify(new URL("../tools/pi-mcp.mjs", import.meta.url).href)};
      assert.equal(process.env.LINGER_PI_SAFE_SEND_REWRITE, undefined);
      const hook = ${JSON.stringify(hook)};

      // 1. Enabled via LINGER_PI_SAFE_SEND_REWRITE=1 -> mutates event.input.command.
      const ev1 = {
        toolName: "bash",
        input: { command: 'teamhub message send --content "Price: $180"' },
      };
      assert.equal(await refuseRewrittenShellText(ev1, hook), undefined);
      assert.equal(
        ev1.input.command,
        "teamhub message send --file - <<'EOF'\\nPrice: $180\\nEOF",
      );

      // 2. Explicitly disabled -> ignores hook stdout and leaves command untouched.
      const orig2 = 'teamhub message send --content "Price: $180"';
      const ev2 = { toolName: "bash", input: { command: orig2 } };
      assert.equal(
        await refuseRewrittenShellText(ev2, hook, { allowSafeSendRewrite: false }),
        undefined,
      );
      assert.equal(ev2.input.command, orig2);

      // 3. Exit code 2 still blocks without mutating command.
      const orig3 = 'teamhub message send --content "BLOCK_ME $1"';
      const ev3 = { toolName: "bash", input: { command: orig3 } };
      assert.deepEqual(await refuseRewrittenShellText(ev3, hook), {
        block: true,
        reason: "Not run: blocked",
      });
      assert.equal(ev3.input.command, orig3);

      // 4. Malformed stdout fails open without mutating command.
      const orig4 = 'teamhub message send --content "BAD_JSON $1"';
      const ev4 = { toolName: "bash", input: { command: orig4 } };
      assert.equal(await refuseRewrittenShellText(ev4, hook), undefined);
      assert.equal(ev4.input.command, orig4);

      console.log("safe-send-rewrite passed");
    `,
        ],
        {
          timeout: 20_000,
          env: {
            ...process.env,
            LINGER_PI_SAFE_SEND_REWRITE: "1",
          },
        },
      );
      expect(result.stdout).toContain("safe-send-rewrite passed");
    } finally {
      await rm(root, { recursive: true, force: true });
    }
  },
  30_000,
);

it("includes pi-local-compaction.mjs in PI_EXTENSION_ASSETS", async () => {
  const { PI_EXTENSION_ASSETS } = (await import(
    new URL("../scripts/bundle-computer-tools.mjs", import.meta.url).href
  )) as { PI_EXTENSION_ASSETS: readonly string[] };
  expect(PI_EXTENSION_ASSETS).toContain("extensions/pi-local-compaction.mjs");
});
