import { runPriorities, RunPriority } from "../../../src/model-tasks.js";
import { describe, expect, it, vi } from "vitest";
import type {
  AgentToDaemonEnvelope,
  DaemonToAgentEnvelope,
  OperationStart,
} from "@linger/wire-contracts/runner-gateway/types";
import { LocalComputerOfflineError } from "../../../src/agent/runner-gateway/local-computer-management.js";
import {
  RunnerGatewayProtocolError,
  type RunnerGateway,
  type RunnerGatewayConnection,
} from "../../../src/agent/runner-gateway/runner-gateway.js";
import { INTERACTIVE_STALL_MS } from "../../../src/agent/runner-gateway/model-queue.js";
import { setAgentLogOptions } from "../../../src/agent/observability/agent-log.js";
import { OPERATION_OUTCOME_UNKNOWN } from "../../../src/agent/runner-gateway/runner-operation.js";
import {
  STATIC_PREFIX_END_MARKER,
  STATIC_PREFIX_SHARED_SLOT_MARKER,
} from "../../../src/agent/prompt/index.js";
import { createTestRunnerGateway } from "../test-support/runner-gateway.js";
import { readyContextScope } from "../test-support/ready-context-view.js";
import { runtimeDiagnostics } from "./runtime-diagnostics-fixture.js";

import {
  hello,
  contextHello,
  authenticatedPrincipal,
  RecordingPeer,
  placeAgent,
  defaultAgentPlacement,
  localContextViewIdentity,
  acknowledgeEnsuredAgent,
  acceptReadyConnection,
  FailingStartPeer,
  FailingTerminalAckPeer,
  sessionTarget,
  runTarget,
  contextRunTarget,
  event,
  sequenceIds,
  settlesWithin,
  deferred,
} from "./runner-gateway-fixtures.js";

describe("RunnerGateway", () => {
  it("starts a trusted Context Turn naming its Context View", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const placement = defaultAgentPlacement({
      workspaceGrantId: "grant-owner",
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(
      gateway,
      peer,
      contextHello(),
      placement,
    );
    const context = localContextViewIdentity();
    const operation = await gateway.startOperation(contextRunTarget(context));
    const start = peer.sent
      .filter((command) => command.type === "operation.start")
      .at(-1);
    if (start?.type !== "operation.start") {
      throw new Error("Expected operation.start");
    }
    expect(start).toMatchObject({
      protocol_version: "2",
      host_access: "trusted",
    });
    expect(start).toMatchObject({
      protocol_version: "2",
      host_access: "trusted",
      workspace_grant_id: "grant-owner",
      context_view_ref: { view_digest: context.viewDigest },
      request: {
        kind: "run.start",
        run_context: {
          execution_run_ref: "local-run-context-1",
        },
      },
    });
    await connection.receive(
      event(start, 1, {
        type: "operation.accepted",
        command_id: start.command_id,
        runner_pid: 100,
      }),
    );
    await connection.receive(
      event(start, 2, {
        type: "operation.completed",
        result: {
          type: "run",
          final_response: "done",
          session: { thread_id: "thread-1" },
        },
      }),
    );
    await expect(operation.result).resolves.toMatchObject({ type: "run" });
  });

  it.each(["task", "routine"] as const)(
    "waits for confirmed %s cleanup before starting chat",
    async (runKind) => {
      const gateway = createTestRunnerGateway({
        createId: sequenceIds(),
        operationCancelTimeoutMs: 10,
      });
      const peer = new RecordingPeer();
      const connection = await acceptReadyConnection(gateway, peer, {
        ...hello(),
        runtime_diagnostics: runtimeDiagnostics({ link: "api" }),
      });
      try {
        const task = await gateway.startOperation({
          ...runTarget(),
          runKind,
        });
        const start = peer.sent.find(
          (command) => command.type === "operation.start",
        )!;
        const chat = gateway.startOperation({
          ...runTarget(),
          ...readyContextScope("chat"),
          runKind: "chat",
        });
        await connection.receive(
          event(start, 1, {
            type: "operation.accepted",
            command_id: start.command_id,
            runner_pid: 100,
          }),
        );
        expect(await settlesWithin(chat, 10)).toBe(false);
        expect(peer.sent.some((command) => command.type === "cancel")).toBe(
          false,
        );
        await connection.receive(
          event(start, 2, {
            type: "operation.event",
            event: {
              type: "run.started",
              turn_id: "turn-task",
              session: { threadId: "task-session", canYield: true },
            },
          }),
        );
        expect(peer.sent.some((command) => command.type === "cancel")).toBe(
          false,
        );
        await connection.receive(
          event(start, 3, {
            type: "operation.event",
            event: {
              type: "tool.called",
              call_id: "read",
              tool_name: "read",
              input: {},
            },
          }),
        );
        await vi.waitFor(() =>
          expect(
            peer.sent.filter((command) => command.type === "cancel"),
          ).toHaveLength(1),
        );
        expect(
          peer.sent.find((command) => command.type === "cancel"),
        ).toMatchObject({
          operation_id: start.operation_id,
          reason: "scheduler_yield",
        });
        expect(await settlesWithin(chat, 25)).toBe(false);
        await connection.receive(
          event(start, 4, {
            type: "operation.event",
            event: {
              type: "human_interaction.requested",
              request: { request_id: "late" },
            },
          }),
        );
        const yielded = expect(task.result).rejects.toMatchObject({
          session: { threadId: "task-session" },
        });
        await connection.receive(
          event(start, 5, {
            type: "operation.cancelled",
            reason: "scheduler_yield",
          }),
        );
        await yielded;
        const events = [];
        for await (const item of task.events) events.push(item.type);
        expect(events).toEqual(["run.started", "tool.called"]);
        const interactive = await chat;
        expect(interactive.operationId).not.toBe(start.operation_id);
        void interactive.result.catch(() => undefined);
      } finally {
        connection.disconnect();
      }
    },
  );

  it("swaps out a running Task for a waiting Meta Run", async () => {
    const gateway = createTestRunnerGateway({ createId: sequenceIds() });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer, {
      ...hello(),
      runtime_diagnostics: runtimeDiagnostics({ link: "api" }),
    });
    try {
      const task = await gateway.startOperation({
        ...runTarget(),
        runKind: "task",
      });
      const start = peer.sent.find(
        (command) => command.type === "operation.start",
      )!;
      await connection.receive(
        event(start, 1, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
      );
      await connection.receive(
        event(start, 2, {
          type: "operation.event",
          event: {
            type: "run.started",
            turn_id: "turn-task",
            session: { threadId: "task-session", canYield: true },
          },
        }),
      );
      await connection.receive(
        event(start, 3, {
          type: "operation.event",
          event: {
            type: "tool.called",
            call_id: "read",
            tool_name: "read",
            input: {},
          },
        }),
      );
      // A progress follow-up the Meta was claimed for while the Task ran.
      const followUp = gateway.startOperation({
        ...runTarget(),
        ...readyContextScope("meta"),
        runKind: "follow_up",
      });
      await vi.waitFor(() =>
        expect(
          peer.sent.find((command) => command.type === "cancel"),
        ).toMatchObject({
          operation_id: start.operation_id,
          reason: "scheduler_yield",
        }),
      );
      const yielded = expect(task.result).rejects.toMatchObject({
        session: { threadId: "task-session" },
      });
      await connection.receive(
        event(start, 4, {
          type: "operation.cancelled",
          reason: "scheduler_yield",
        }),
      );
      await yielded;
      const meta = await followUp;
      expect(meta.operationId).not.toBe(start.operation_id);
      void meta.result.catch(() => undefined);
    } finally {
      connection.disconnect();
    }
  });

  it("swaps out a Meta Run for one raised to chat while waiting on the endpoint", async () => {
    const gateway = createTestRunnerGateway({ createId: sequenceIds() });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer, {
      ...hello(),
      runtime_diagnostics: runtimeDiagnostics({ link: "api" }),
    });
    try {
      const routine = await gateway.startOperation({
        ...runTarget(),
        runKind: "routine",
      });
      const start = peer.sent.find(
        (command) => command.type === "operation.start",
      )!;
      await connection.receive(
        event(start, 1, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
      );
      await connection.receive(
        event(start, 2, {
          type: "operation.event",
          event: {
            type: "run.started",
            turn_id: "turn-routine",
            session: { threadId: "routine-session", canYield: true },
          },
        }),
      );
      await connection.receive(
        event(start, 3, {
          type: "operation.event",
          event: {
            type: "tool.called",
            call_id: "read",
            tool_name: "read",
            input: {},
          },
        }),
      );
      const priority = new RunPriority(runPriorities.follow_up);
      const followUp = gateway.startOperation({
        ...runTarget(),
        ...readyContextScope("other"),
        runKind: "follow_up",
        priority,
      });
      expect(await settlesWithin(followUp, 25)).toBe(false);
      expect(peer.sent.some((command) => command.type === "cancel")).toBe(
        false,
      );
      // A Human's chat queued behind the waiting Run.
      priority.raise(runPriorities.chat);
      await vi.waitFor(() =>
        expect(
          peer.sent.find((command) => command.type === "cancel"),
        ).toMatchObject({
          operation_id: start.operation_id,
          reason: "scheduler_yield",
        }),
      );
      const yielded = expect(routine.result).rejects.toMatchObject({
        session: { threadId: "routine-session" },
      });
      await connection.receive(
        event(start, 4, {
          type: "operation.cancelled",
          reason: "scheduler_yield",
        }),
      );
      await yielded;
      const meta = await followUp;
      void meta.result.catch(() => undefined);
    } finally {
      connection.disconnect();
    }
  });

  it.each([
    ["thinking", { type: "status.changed", status: "thinking" }],
    [
      "streaming its answer",
      { type: "message.delta", message_id: "answer", delta: "Hel" },
    ],
  ] as const)(
    "lets a Codex Run yield to chat once it is %s",
    async (_, work) => {
      const gateway = createTestRunnerGateway({
        createId: sequenceIds(),
        operationCancelTimeoutMs: 10,
      });
      const peer = new RecordingPeer();
      const connection = await acceptReadyConnection(gateway, peer, {
        ...hello([], 1),
        runtime_diagnostics: runtimeDiagnostics({ link: "api" }),
      });
      try {
        const task = await gateway.startOperation({
          ...runTarget(),
          runKind: "task",
        });
        task.result.catch(() => undefined);
        const start = peer.sent.find(
          (command) => command.type === "operation.start",
        )!;
        const chat = gateway.startOperation({
          ...runTarget(),
          ...readyContextScope("chat"),
          runKind: "chat",
        });
        // The chat never starts here; the disconnect ends its wait.
        chat.then(
          (interactive) => interactive.result.catch(() => undefined),
          () => undefined,
        );
        await connection.receive(
          event(start, 1, {
            type: "operation.accepted",
            command_id: start.command_id,
            runner_pid: 100,
          }),
        );
        for (const [index, stage] of (
          ["retrying_model", "compacting_context"] as const
        ).entries()) {
          await connection.receive(
            event(start, index + 2, {
              type: "operation.event",
              event: { type: "status.changed", status: "queued", stage },
            }),
          );
        }
        await connection.receive(
          event(start, 4, {
            type: "operation.event",
            event: {
              type: "run.started",
              turn_id: "turn-task",
              session: { threadId: "task-session", canYield: true },
            },
          }),
        );
        await connection.receive(
          event(start, 5, {
            type: "operation.event",
            event: { type: "status.changed", status: "working" },
          }),
        );
        expect(await settlesWithin(chat, 10)).toBe(false);
        expect(peer.sent.some((command) => command.type === "cancel")).toBe(
          false,
        );
        await connection.receive(
          event(start, 6, { type: "operation.event", event: work }),
        );
        await vi.waitFor(() =>
          expect(
            peer.sent.find((command) => command.type === "cancel"),
          ).toMatchObject({
            operation_id: start.operation_id,
            reason: "scheduler_yield",
          }),
        );
      } finally {
        connection.disconnect();
      }
    },
  );

  it("yields an Antigravity Run only after native work, keeping its session as a thread", async () => {
    const gateway = createTestRunnerGateway({
      createId: sequenceIds(),
      operationCancelTimeoutMs: 10,
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(
      gateway,
      peer,
      {
        ...hello([], 1),
        runtimes: ["antigravity"],
        runtime_diagnostics: runtimeDiagnostics({
          link: "api",
          ready: ["antigravity"],
        }),
      },
      { ...defaultAgentPlacement(), runtime: { type: "antigravity" } },
    );
    try {
      const target = runTarget();
      const task = await gateway.startOperation({
        ...target,
        request: { ...target.request, runtime: { type: "antigravity" } },
        runKind: "task",
      });
      const start = peer.sent.find(
        (command) => command.type === "operation.start",
      )!;
      const chat = gateway.startOperation({
        ...target,
        ...readyContextScope("chat"),
        request: { ...target.request, runtime: { type: "antigravity" } },
        runKind: "chat",
      });
      chat.then(
        (interactive) => interactive.result.catch(() => undefined),
        () => undefined,
      );
      await connection.receive(
        event(start, 1, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
      );
      await connection.receive(
        event(start, 2, {
          type: "operation.event",
          event: {
            type: "run.started",
            turn_id: "turn-task",
            session: { threadId: "task-session", canYield: true },
          },
        }),
      );
      // The session exists before its prompt, which Antigravity cannot load.
      expect(await settlesWithin(chat, 10)).toBe(false);
      expect(peer.sent.some((command) => command.type === "cancel")).toBe(
        false,
      );
      await connection.receive(
        event(start, 3, {
          type: "operation.event",
          event: {
            type: "tool.called",
            call_id: "read",
            tool_name: "read",
            input: {},
          },
        }),
      );
      await vi.waitFor(() =>
        expect(
          peer.sent.find((command) => command.type === "cancel"),
        ).toMatchObject({
          operation_id: start.operation_id,
          reason: "scheduler_yield",
        }),
      );
      const yielded = task.result.then(
        () => undefined,
        (error: unknown) => error,
      );
      await connection.receive(
        event(start, 4, {
          type: "operation.cancelled",
          reason: "scheduler_yield",
        }),
      );
      expect(await yielded).toMatchObject({
        session: { threadId: "task-session" },
      });
      expect(await yielded).not.toHaveProperty("session.sessionId");
    } finally {
      connection.disconnect();
    }
  });

  it("stops a Run whose Computer declined a yield", async () => {
    const gateway = createTestRunnerGateway({
      createId: sequenceIds(),
      operationCancelTimeoutMs: 1_000,
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(
      gateway,
      peer,
      {
        ...hello([], 1),
        runtimes: ["antigravity"],
        runtime_diagnostics: runtimeDiagnostics({
          link: "api",
          ready: ["antigravity"],
        }),
      },
      { ...defaultAgentPlacement(), runtime: { type: "antigravity" } },
    );
    try {
      const target = runTarget();
      const task = await gateway.startOperation({
        ...target,
        request: { ...target.request, runtime: { type: "antigravity" } },
        runKind: "task",
      });
      const start = peer.sent.find(
        (command) => command.type === "operation.start",
      )!;
      const chat = gateway.startOperation({
        ...target,
        ...readyContextScope("chat"),
        request: { ...target.request, runtime: { type: "antigravity" } },
        runKind: "chat",
      });
      chat.then(
        (interactive) => interactive.result.catch(() => undefined),
        () => undefined,
      );
      await connection.receive(
        event(start, 1, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
      );
      await connection.receive(
        event(start, 2, {
          type: "operation.event",
          event: {
            type: "run.started",
            turn_id: "turn-task",
            session: { threadId: "task-session", canYield: true },
          },
        }),
      );
      await connection.receive(
        event(start, 3, {
          type: "operation.event",
          event: {
            type: "tool.called",
            call_id: "read",
            tool_name: "read",
            input: {},
          },
        }),
      );
      const cancels = () =>
        peer.sent.flatMap((command) =>
          command.type === "cancel" && command.target === "operation"
            ? [command]
            : [],
        );
      await vi.waitFor(() =>
        expect(cancels().map((command) => command.reason)).toEqual([
          "scheduler_yield",
        ]),
      );
      // The Computer declined the yield and the Run goes on; Stop must
      // reach it as a Stop, not as the same yield again.
      const stopped = expect(task.result).rejects.toMatchObject({
        code: "cancelled",
      });
      const stopping = task.cancel("user_stop");
      await vi.waitFor(() =>
        expect(cancels().map((command) => command.reason)).toEqual([
          "scheduler_yield",
          "user_stop",
        ]),
      );
      expect(cancels()[1]!.command_id).not.toBe(cancels()[0]!.command_id);
      await connection.receive(
        event(start, 4, { type: "operation.cancelled", reason: "user_stop" }),
      );
      await stopping;
      await stopped;
    } finally {
      connection.disconnect();
    }
  });

  it("keeps a user-stopped Task's place through the cancel timeout and a later chat", async () => {
    const gateway = createTestRunnerGateway({
      createId: sequenceIds(),
      operationCancelTimeoutMs: 10,
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer, {
      ...hello([], 1),
      runtime_diagnostics: runtimeDiagnostics({ link: "api" }),
    });
    try {
      const task = await gateway.startOperation({
        ...runTarget(),
        runKind: "task",
      });
      const start = peer.sent.find(
        (command) => command.type === "operation.start",
      )!;
      await connection.receive(
        event(start, 1, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
      );
      const stopped = expect(task.result).rejects.toMatchObject({
        code: "cancelled",
      });
      await task.cancel("user_stop");
      await connection.receive(
        event(start, 2, {
          type: "operation.event",
          event: { type: "status.changed", status: "working" },
        }),
      );
      const chat = gateway.startOperation({
        ...runTarget(),
        ...readyContextScope("chat"),
        runKind: "chat",
      });
      expect(await settlesWithin(task.result, 15)).toBe(false);
      expect(await settlesWithin(chat, 15)).toBe(false);
      expect(
        peer.sent
          .filter(
            (command) =>
              command.type === "cancel" && command.target === "operation",
          )
          .map((command) => command.reason),
      ).toEqual(["user_stop"]);
      await connection.receive(
        event(start, 3, { type: "operation.cancelled", reason: "user_stop" }),
      );
      await stopped;
      void (await chat).result.catch(() => undefined);
    } finally {
      connection.disconnect();
    }
  });

  it("yields a Claude Run only after it has done model work", async () => {
    const gateway = createTestRunnerGateway({
      createId: sequenceIds(),
      operationCancelTimeoutMs: 10,
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(
      gateway,
      peer,
      {
        ...hello([], 1),
        runtimes: ["claude"],
        runtime_diagnostics: runtimeDiagnostics({
          link: "api",
          ready: ["claude"],
        }),
      },
      { ...defaultAgentPlacement(), runtime: { type: "claude" } },
    );
    try {
      const target = runTarget();
      const task = await gateway.startOperation({
        ...target,
        request: { ...target.request, runtime: { type: "claude" } },
        runKind: "task",
      });
      void task.result.catch(() => undefined);
      const start = peer.sent.find(
        (command) => command.type === "operation.start",
      )!;
      const chat = gateway.startOperation({
        ...target,
        ...readyContextScope("chat"),
        request: { ...target.request, runtime: { type: "claude" } },
        runKind: "chat",
      });
      chat.then(
        (interactive) => interactive.result.catch(() => undefined),
        () => undefined,
      );
      await connection.receive(
        event(start, 1, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
      );
      await connection.receive(
        event(start, 2, {
          type: "operation.event",
          event: {
            type: "run.started",
            turn_id: "turn-task",
            session: { threadId: "task-session", canYield: true },
          },
        }),
      );
      // A resumable session alone does not make the Run give up its place.
      expect(await settlesWithin(chat, 10)).toBe(false);
      expect(peer.sent.some((command) => command.type === "cancel")).toBe(
        false,
      );
      await connection.receive(
        event(start, 3, {
          type: "operation.event",
          event: { type: "status.changed", status: "thinking" },
        }),
      );
      await vi.waitFor(() =>
        expect(
          peer.sent.find((command) => command.type === "cancel"),
        ).toMatchObject({
          operation_id: start.operation_id,
          reason: "scheduler_yield",
        }),
      );
    } finally {
      connection.disconnect();
    }
  });

  it("asks another Run once a yield is overdue", async () => {
    const gateway = createTestRunnerGateway({
      createId: sequenceIds(),
      operationYieldDeadlineMs: 20,
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer, {
      ...hello([], 3),
      runtime_diagnostics: runtimeDiagnostics({ link: "subscription" }),
    });
    const startTask = async (name: string, firstSequence: number) => {
      const task = await gateway.startOperation({
        ...runTarget(),
        ...readyContextScope(name),
        runKind: "task",
      });
      void task.result.catch(() => undefined);
      const start = peer.sent
        .filter((command) => command.type === "operation.start")
        .at(-1)!;
      await connection.receive(
        event(start, firstSequence, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
      );
      await connection.receive(
        event(start, firstSequence + 1, {
          type: "operation.event",
          event: {
            type: "run.started",
            turn_id: `turn-${name}`,
            session: { threadId: `session-${name}`, canYield: true },
          },
        }),
      );
      await connection.receive(
        event(start, firstSequence + 2, {
          type: "operation.event",
          event: {
            type: "tool.called",
            call_id: `read-${name}`,
            tool_name: "read",
            input: {},
          },
        }),
      );
      return start;
    };
    const held = await Promise.all(
      Array.from({ length: 7 }, (_, index) =>
        gateway.acquireModelCall(
          { computerId: "runner-local", runtimeType: "codex" },
          { priority: 0, kind: "approval", key: String(index) },
          new AbortController().signal,
        ),
      ),
    );
    try {
      const first = await startTask("task-a", 1);
      const second = await startTask("task-b", 1);
      const routine = await gateway.startOperation({
        ...runTarget(),
        ...readyContextScope("routine"),
        runKind: "routine",
      });
      void routine.result.catch(() => undefined);
      const chat = gateway.startOperation({
        ...runTarget(),
        ...readyContextScope("chat"),
        runKind: "chat",
      });
      chat.then(
        (interactive) => interactive.result.catch(() => undefined),
        () => undefined,
      );
      const yields = () =>
        peer.sent.flatMap((command) =>
          command.type === "cancel" &&
          command.target === "operation" &&
          command.reason === "scheduler_yield"
            ? [command.operation_id]
            : [],
        );
      await vi.waitFor(() => expect(yields()).toHaveLength(1));
      // The first Computer never finishes its yield; after the deadline the
      // other Task is asked instead of the stuck one again.
      await vi.waitFor(() => expect(yields()).toHaveLength(2));
      const [stuck, asked] = yields();
      expect(new Set([stuck, asked])).toEqual(
        new Set([first.operation_id, second.operation_id]),
      );
      const yielded = asked === first.operation_id ? first : second;
      await connection.receive(
        event(yielded, 4, {
          type: "operation.cancelled",
          reason: "scheduler_yield",
        }),
      );
      await expect(chat).resolves.toBeDefined();
      expect(yields()).toHaveLength(2);
    } finally {
      for (const lease of held) lease.release({ outcome: "completed" });
      connection.disconnect();
    }
  });

  it("frees a stopped Task's place once its Computer stays silent past the grace", async () => {
    const cancelTimeoutMs = 10;
    const gateway = createTestRunnerGateway({
      createId: sequenceIds(),
      operationCancelTimeoutMs: cancelTimeoutMs,
      stoppedTaskGraceMs: 1_000,
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer, {
      ...hello([], 1),
      runtime_diagnostics: runtimeDiagnostics({ link: "api" }),
    });
    try {
      const task = await gateway.startOperation({
        ...runTarget(),
        runKind: "task",
      });
      const start = peer.sent.find(
        (command) => command.type === "operation.start",
      )!;
      await connection.receive(
        event(start, 1, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
      );
      let taskSettled = false;
      const stopped = expect(
        task.result.finally(() => {
          taskSettled = true;
        }),
      ).rejects.toMatchObject({ code: "cancelled" });
      await task.cancel("user_stop");
      let chatStarted = false;
      const chat = gateway
        .startOperation({
          ...runTarget(),
          ...readyContextScope("chat"),
          runKind: "chat",
        })
        .then((interactive) => {
          chatStarted = true;
          return interactive;
        });
      const starts = () =>
        peer.sent
          .filter((command) => command.type === "operation.start")
          .map((command) => command.execution_context_key);
      // Past the cancel timeout but inside the grace, the stopped Task still
      // holds its places.
      await new Promise((resolve) => setTimeout(resolve, cancelTimeoutMs * 5));
      expect(taskSettled).toBe(false);
      expect(chatStarted).toBe(false);
      expect(starts()).toEqual([start.execution_context_key]);
      // The Computer never confirms the stop, so the Task's model and
      // Computer places go to the chat after the grace.
      await stopped;
      const interactive = await chat;
      void interactive.result.catch(() => undefined);
      expect(starts()).toEqual([start.execution_context_key, "context-chat"]);
      // A late terminal for the released Task is acknowledged and dropped.
      await connection.receive(
        event(start, 2, { type: "operation.cancelled", reason: "user_stop" }),
      );
      expect(peer.sent.at(-1)).toMatchObject({
        type: "operation.ack",
        operation_id: start.operation_id,
        through_seq: 2,
      });
    } finally {
      connection.disconnect();
    }
  });

  it("records the Runtime turn a Run's Operation started as soon as it starts", async () => {
    const recordRunOperation = vi.fn(async () => {});
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
      recordRunOperation,
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(
      gateway,
      peer,
      contextHello(),
      defaultAgentPlacement({ workspaceGrantId: "grant-owner" }),
    );
    const operation = await gateway.startOperation({
      ...contextRunTarget(localContextViewIdentity()),
      executionEpoch: "epoch-1",
    });
    const start = peer.sent
      .filter((command) => command.type === "operation.start")
      .at(-1);
    if (start?.type !== "operation.start") {
      throw new Error("Expected operation.start");
    }
    const identity = {
      contextKey: start.execution_context_key,
      epoch: "epoch-1",
      runId: "local-run-context-1",
      operationId: start.operation_id,
      runtimeType: "codex",
    };
    expect(recordRunOperation).toHaveBeenLastCalledWith(identity);
    await connection.receive(
      event(start, 1, {
        type: "operation.accepted",
        command_id: start.command_id,
        runner_pid: 100,
      }),
    );
    await connection.receive(
      event(start, 2, {
        type: "operation.event",
        event: { type: "run.started", turn_id: "turn-1" },
      }),
    );
    expect(recordRunOperation).toHaveBeenLastCalledWith({
      ...identity,
      turnId: "turn-1",
    });
    const usage = [
      {
        model: "gpt-test",
        provider: "openai",
        input: 1,
        cache_read: 0,
        cache_write: 0,
        output: 1,
      },
    ];
    await connection.receive(
      event(start, 3, {
        type: "operation.completed",
        result: {
          type: "run",
          final_response: "done",
          session: { thread_id: "thread-1" },
          usage,
        },
      }),
    );
    await expect(operation.result).resolves.toMatchObject({ type: "run" });
    expect(recordRunOperation).toHaveBeenLastCalledWith({ ...identity, usage });
    expect(recordRunOperation).toHaveBeenCalledTimes(3);
  });

  it("reserves capacity atomically and cancels waiters", async () => {
    const gateway = createTestRunnerGateway({ createId: sequenceIds() });
    await gateway.acceptConnection(
      authenticatedPrincipal(),
      hello([], 1),
      new RecordingPeer(),
    );
    const target = {
      runnerId: "runner-local",
      tenantId: "tenant-acme",
      agentId: "agent-a",
      executionContextKey: "context-a",
    };
    const first = await gateway.acquireOperationCapacity(
      target,
      new AbortController().signal,
    );
    const waiting = new AbortController();
    const second = gateway.acquireOperationCapacity(target, waiting.signal);
    const rejected = expect(second).rejects.toThrow();
    waiting.abort(new Error("cancel waiting Run"));
    await rejected;
    first.release();
    const next = await gateway.acquireOperationCapacity(
      target,
      new AbortController().signal,
    );
    next.release();
  });

  it("aborts a waiting startOperation on preemptSignal without sending operation.start, and ignores it once sent", async () => {
    const gateway = createTestRunnerGateway({ createId: sequenceIds() });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(
      gateway,
      peer,
      {
        ...hello([], 1),
        runtime_diagnostics: runtimeDiagnostics({
          link: "api",
          ready: ["codex"],
        }),
      },
      defaultAgentPlacement(),
    );
    try {
      const target = runTarget();
      const first = await gateway.startOperation({
        ...target,
        runKind: "routine",
      });
      first.result.catch(() => undefined);
      expect(
        peer.sent.filter((command) => command.type === "operation.start"),
      ).toHaveLength(1);

      const stop = new AbortController();
      const preempt = new AbortController();
      const waiting = gateway.startOperation({
        ...target,
        ...readyContextScope("waiting"),
        runKind: "follow_up",
        signal: stop.signal,
        preemptSignal: preempt.signal,
      });
      const reason = new Error("preempted");
      preempt.abort(reason);
      await expect(waiting).rejects.toBe(reason);
      expect(
        peer.sent.filter((command) => command.type === "operation.start"),
      ).toHaveLength(1);

      // Once start is sent, aborting preemptSignal does not cancel it.
      const firstStart = peer.sent.find(
        (command) => command.type === "operation.start",
      )!;
      await connection.receive(
        event(firstStart, 1, {
          type: "operation.accepted",
          command_id: firstStart.command_id,
          runner_pid: 100,
        }),
      );
      await connection.receive(
        event(firstStart, 2, {
          type: "operation.completed",
          result: {
            type: "run",
            final_response: "done",
            session: { thread_id: "thread-1" },
          },
        }),
      );
      const latePreempt = new AbortController();
      const started = await gateway.startOperation({
        ...target,
        ...readyContextScope("started"),
        runKind: "follow_up",
        preemptSignal: latePreempt.signal,
      });
      started.result.catch(() => undefined);
      expect(
        peer.sent.filter((command) => command.type === "operation.start"),
      ).toHaveLength(2);
      latePreempt.abort(new Error("late preempt"));
      expect(peer.sent.some((command) => command.type === "cancel")).toBe(
        false,
      );
    } finally {
      connection.disconnect();
    }
  });

  it("rejects a capacity reservation for an offline Computer instead of waiting", async () => {
    const gateway = createTestRunnerGateway({ createId: sequenceIds() });
    await expect(
      gateway.acquireOperationCapacity(
        {
          runnerId: "runner-local",
          tenantId: "tenant-acme",
          agentId: "agent-a",
          executionContextKey: "context-a",
        },
        new AbortController().signal,
      ),
    ).rejects.toBeInstanceOf(LocalComputerOfflineError);
  });

  it("does not count bound Agent Runners against active Operation capacity", async () => {
    const gateway = createTestRunnerGateway();
    for (const agentId of ["agent-reviewer", "agent-second", "agent-third"])
      placeAgent(gateway, defaultAgentPlacement({ agentId }));
    const peer = new RecordingPeer();
    const connection = await gateway.acceptConnection(
      authenticatedPrincipal(),
      {
        ...hello([], 1),
        workspace_grants: [
          {
            grant_id: "grant-repo",
            tenant_id: "tenant-acme",
            label: "Linger workspace",
            mode: "workspace-write",
            scope: "owner",
          },
        ],
      },
      peer,
    );
    for (let ensured = 0; ensured < 3; ensured++)
      await acknowledgeEnsuredAgent(connection, peer, true);

    const permit = await gateway.acquireOperationCapacity(
      {
        runnerId: "runner-local",
        tenantId: "tenant-acme",
        agentId: "agent-third",
        executionContextKey: "context-third",
      },
      new AbortController().signal,
    );
    permit.release();
    connection.disconnect();
  });

  it("admits more than two active Operations across distinct Contexts", async () => {
    const agentIds = ["agent-a", "agent-b", "agent-c"];
    const gateway = createTestRunnerGateway({
      createId: sequenceIds(),
    });
    const peer = new RecordingPeer();
    for (const agentId of agentIds) {
      placeAgent(gateway, defaultAgentPlacement({ agentId }));
    }
    const connection = await gateway.acceptConnection(
      authenticatedPrincipal(),
      {
        ...hello([], null),
        workspace_grants: [
          {
            grant_id: "grant-repo",
            tenant_id: "tenant-acme",
            label: "Linger workspace",
            mode: "workspace-write",
            scope: "owner",
          },
        ],
      },
      peer,
    );
    for (const _agentId of agentIds) {
      await acknowledgeEnsuredAgent(connection, peer, true);
    }

    await expect(
      Promise.all(
        agentIds.map((agentId) =>
          gateway.startOperation({
            ...sessionTarget(),
            ...readyContextScope(agentId),
            agentId,
            ownerActorId: "actor-alice",
          }),
        ),
      ),
    ).resolves.toHaveLength(3);
  });

  it("starts a late chat when ordinary work has filled the model endpoint soft limit", async () => {
    const gateway = createTestRunnerGateway({ createId: sequenceIds() });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer, {
      ...hello([], 2),
      runtime_diagnostics: runtimeDiagnostics({ link: "subscription" }),
    });
    const endpoint = {
      computerId: "runner-local",
      runtimeType: "codex" as const,
    };
    const stop = new AbortController();
    const wiki = (index: number) =>
      gateway.acquireModelCall(
        endpoint,
        { kind: "wiki", priority: 70, key: String(index) },
        stop.signal,
      );
    // Eight wiki chains and one routine occupy all nine ordinary endpoint places.
    const chains = await Promise.all(
      Array.from({ length: 8 }, (_, i) => wiki(i)),
    );
    const start = (runKind: "routine" | "document" | "chat") =>
      gateway.startOperation({
        ...sessionTarget(),
        ...readyContextScope(runKind),
        runKind,
        signal: stop.signal,
      });
    try {
      const routine = await start("routine");
      const document = start("document");
      const waitingWiki = wiki(8);
      const chat = await start("chat");
      expect(
        peer.sent
          .filter((command) => command.type === "operation.start")
          .map((command) => command.execution_context_key),
      ).toEqual(["context-routine", "context-chat"]);
      expect(await settlesWithin(waitingWiki, 10)).toBe(false);
      const canceled = Promise.all([
        expect(document).rejects.toThrow(),
        expect(waitingWiki).rejects.toThrow(),
      ]);
      stop.abort();
      await canceled;
      void routine.result.catch(() => undefined);
      void chat.result.catch(() => undefined);
    } finally {
      stop.abort();
      for (const chain of chains) chain.release({ outcome: "completed" });
      connection.disconnect();
    }
  });

  it("queues a Run's whole Operation as one unit of its endpoint", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 60_000,
      createId: sequenceIds(),
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer, {
      ...hello(),
      runtime_diagnostics: runtimeDiagnostics({ link: "api" }),
    });
    const codex = { computerId: "runner-local", runtimeType: "codex" as const };
    try {
      const wiki = await gateway.acquireModelCall(
        codex,
        { priority: 70, kind: "wiki", key: "wiki:test" },
        new AbortController().signal,
      );
      // A running unit is never interrupted: the Run waits for it.
      let sent = false;
      const started = gateway.startOperation(sessionTarget()).then((value) => {
        sent = true;
        return value;
      });
      await new Promise((resolve) => setImmediate(resolve));
      expect(sent).toBe(false);
      expect(
        peer.sent.some((command) => command.type === "operation.start"),
      ).toBe(false);
      const memory = gateway.acquireModelCall(
        codex,
        { priority: 40, kind: "memory", key: "memory:test" },
        new AbortController().signal,
      );
      wiki.release({ outcome: "completed" });
      const operation = await started;
      const start = peer.sent.find(
        (command) => command.type === "operation.start",
      );
      if (start?.type !== "operation.start")
        throw new Error("Expected operation.start");
      let admitted = false;
      void memory.then(() => (admitted = true));
      await connection.receive(
        event(start, 1, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
      );
      expect(admitted).toBe(false);
      await connection.receive(
        event(start, 2, {
          type: "operation.completed",
          result: {
            type: "run",
            final_response: "done",
            session: { thread_id: "thread-1" },
          },
        }),
      );
      await operation.result;
      (await memory).release({ outcome: "completed" });
      expect(admitted).toBe(true);
    } finally {
      connection.disconnect();
    }
  });

  describe("a Run's model requests move its endpoint's limit", () => {
    const codex = { computerId: "runner-local", runtimeType: "codex" as const };
    /** Foreground work, so the place it waits for is not held back. */
    const approval = { priority: 0, kind: "approval", key: "approval:test" };
    const memory = { priority: 40, kind: "memory", key: "memory:test" };

    const connectApi = async () => {
      let now = 10_000;
      const gateway = createTestRunnerGateway({
        heartbeatIntervalMs: 60_000,
        createId: sequenceIds(),
        now: () => now,
      });
      const peer = new RecordingPeer();
      const connection = await acceptReadyConnection(gateway, peer, {
        ...hello(),
        runtime_diagnostics: runtimeDiagnostics({ link: "api" }),
      });
      return {
        gateway,
        peer,
        connection,
        advance: (ms: number) => {
          now += ms;
        },
      };
    };

    /** Promotes an API endpoint to confirmed limit two via a fast background probe. */
    const promoteToTwo = async (
      gateway: RunnerGateway,
      peer: RecordingPeer,
      connection: RunnerGatewayConnection,
      advance: (ms: number) => void,
    ) => {
      const usage = {
        input_tokens: 4_000,
        cached_input_tokens: 0,
        output_tokens: 100,
      };
      const answer = async (index: number) => {
        await vi.waitFor(() =>
          expect(
            peer.sent.filter(
              (envelope) =>
                envelope.type === "execute" && envelope.kind === "model_invoke",
            ).length,
          ).toBeGreaterThanOrEqual(index + 1),
        );
        const invoke = peer.sent.filter(
          (envelope) =>
            envelope.type === "execute" && envelope.kind === "model_invoke",
        )[index]!;
        if (invoke.type !== "execute" || invoke.kind !== "model_invoke")
          throw new Error("Expected model_invoke");
        await connection.receive({
          type: "executed",
          kind: "model_invoke",
          command_id: invoke.command_id,
          runner_id: "runner-local",
          invoke_id: invoke.invoke_id,
          outcome: "completed",
          text: '{"summary":"ok"}',
          duration_ms: 900,
          usage,
        });
      };
      const invokeMemory = (input: string) =>
        gateway.invokeModel("runner-local", {
          tenantId: "tenant-acme",
          ownerActorId: "human-alice",
          agentId: "agent-another-me",
          runtimeType: "codex",
          mode: "structured",
          reasoningEffort: "low",
          input,
          timeoutMs: 60_000,
          queue: memory,
          signal: new AbortController().signal,
        });
      for (let i = 0; i < 3; i++) {
        const call = invokeMemory(`base ${i}`);
        await vi.waitFor(() =>
          expect(
            peer.sent.filter(
              (envelope) =>
                envelope.type === "execute" && envelope.kind === "model_invoke",
            ).length,
          ).toBeGreaterThanOrEqual(i + 1),
        );
        advance(900);
        await answer(i);
        await call;
      }
      const p1 = invokeMemory("probe 1");
      const p2 = invokeMemory("probe 2");
      await vi.waitFor(() =>
        expect(
          peer.sent.filter(
            (envelope) =>
              envelope.type === "execute" && envelope.kind === "model_invoke",
          ),
        ).toHaveLength(5),
      );
      advance(900);
      await answer(3);
      await answer(4);
      await Promise.all([p1, p2]);
    };

    const startRun = async (
      gateway: RunnerGateway,
      peer: RecordingPeer,
      connection: RunnerGatewayConnection,
    ) => {
      const operation = await gateway.startOperation(sessionTarget());
      operation.result.catch(() => undefined);
      const start = peer.sent.find(
        (command) => command.type === "operation.start",
      );
      if (start?.type !== "operation.start")
        throw new Error("Expected operation.start");
      await connection.receive(
        event(start, 1, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
      );
      return { operation, start };
    };

    const respond = async (
      connection: RunnerGatewayConnection,
      start: OperationStart,
      seq: number,
      firstItemMs: number,
    ) => {
      await connection.receive(
        event(start, seq, {
          type: "operation.event",
          event: {
            type: "model.responded",
            started_at_unix_ms: 1_000,
            first_item_at_unix_ms: 1_000 + firstItemMs,
            responded_at_unix_ms: 1_000 + firstItemMs,
            granularity: "item",
            usage: {
              input: 4_000,
              cache_read: 0,
              cache_write: 0,
              output: 50,
            },
          },
        }),
      );
    };

    const admittedLater = (lease: Promise<unknown>) => {
      const state = { admitted: false };
      void lease.then(
        () => (state.admitted = true),
        () => undefined,
      );
      return state;
    };

    it("does not raise an unconfirmed limit on a Run alone, and lowers a confirmed limit when concurrent Run requests slow down", async () => {
      const { gateway, peer, connection } = await connectApi();
      try {
        const { operation, start } = await startRun(gateway, peer, connection);
        const waiting = admittedLater(
          gateway.acquireModelCall(
            codex,
            approval,
            new AbortController().signal,
          ),
        );
        for (let seq = 2; seq <= 5; seq++)
          await respond(connection, start, seq, 2_000);
        await new Promise((resolve) => setImmediate(resolve));
        expect(waiting.admitted).toBe(false);
        await connection.receive(
          event(start, 6, {
            type: "operation.completed",
            result: {
              type: "run",
              final_response: "done",
              session: { thread_id: "thread-1" },
            },
          }),
        );
        await operation.result;
        await vi.waitFor(() => expect(waiting.admitted).toBe(true));
      } finally {
        connection.disconnect();
      }

      // On a confirmed limit of two, slow Run responses at concurrency 2 lower it back to one.
      const promoted = await connectApi();
      try {
        await promoteToTwo(
          promoted.gateway,
          promoted.peer,
          promoted.connection,
          promoted.advance,
        );
        const { start } = await startRun(
          promoted.gateway,
          promoted.peer,
          promoted.connection,
        );
        // Three lone Run responses set the Run baseline at 2 ms.
        for (let seq = 2; seq <= 4; seq++) {
          promoted.advance(2);
          await respond(promoted.connection, start, seq, 2);
        }
        const alongside = await promoted.gateway.acquireModelCall(
          codex,
          approval,
          new AbortController().signal,
        );
        // Advance clock past each 8 ms response so every sample runs at concurrency 2.
        promoted.advance(15);
        for (let seq = 5; seq <= 8; seq++)
          await respond(promoted.connection, start, seq, 8);
        alongside.release({ outcome: "completed" });
        // Limit is back to one: a new foreground call waits while the Run holds it.
        const blocked = admittedLater(
          promoted.gateway.acquireModelCall(
            codex,
            approval,
            new AbortController().signal,
          ),
        );
        await new Promise((resolve) => setImmediate(resolve));
        expect(blocked.admitted).toBe(false);
      } finally {
        promoted.connection.disconnect();
      }
    });

    it("halves a confirmed limit when the Run fails rate limited", async () => {
      const { gateway, peer, connection, advance } = await connectApi();
      try {
        await promoteToTwo(gateway, peer, connection, advance);
        const { start } = await startRun(gateway, peer, connection);
        const lease = await gateway.acquireModelCall(
          codex,
          approval,
          new AbortController().signal,
        );
        await connection.receive(
          event(start, 2, {
            type: "operation.failed",
            stage: "runtime_execution",
            error: {
              code: "RUNTIME_EXECUTION_FAILED",
              message: "Runtime execution failed",
              retryable: false,
              failure: { code: "rate_limited", runtime_type: "codex" },
            },
          }),
        );
        // Two places would admit it beside the running chain; one does not.
        const next = admittedLater(
          gateway.acquireModelCall(
            codex,
            approval,
            new AbortController().signal,
          ),
        );
        await new Promise((resolve) => setImmediate(resolve));
        expect(next.admitted).toBe(false);
        lease.release({ outcome: "completed" });
        await vi.waitFor(() => expect(next.admitted).toBe(true));
      } finally {
        connection.disconnect();
      }
    });
  });

  it.each(["disconnect", "replacement", "removal"] as const)(
    "rejects a start whose capacity permit predates a %s",
    async (change) => {
      const gateway = createTestRunnerGateway({
        heartbeatIntervalMs: 60_000,
        createId: sequenceIds(),
      });
      const peer = new RecordingPeer();
      const connection = await acceptReadyConnection(gateway, peer);
      const permit = await gateway.acquireOperationCapacity(
        sessionTarget(),
        new AbortController().signal,
      );
      let replacement: RunnerGatewayConnection | undefined;
      let removal: Promise<unknown> | undefined;
      try {
        if (change === "disconnect") connection.disconnect();
        if (change === "replacement")
          replacement = await acceptReadyConnection(
            gateway,
            new RecordingPeer(),
          );
        if (change === "removal") {
          removal = gateway.finalizeDeletedLocalAgentRunner("agent-reviewer");
          await vi.waitFor(() =>
            expect(peer.sent.at(-1)?.type).toBe("agent_runner.remove"),
          );
        }
        await expect(
          gateway.startOperation({
            ...sessionTarget(),
            capacityPermit: permit,
          }),
        ).rejects.toThrow();
        expect(
          peer.sent.some((command) => command.type === "operation.start"),
        ).toBe(false);
      } finally {
        replacement?.disconnect();
        connection.disconnect();
        await removal;
      }
    },
  );

  it("routes one operation to the exact Runner and deduplicates replayed events", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer);

    const operation = await gateway.startOperation({
      tenantId: "tenant-acme",
      ownerActorId: "actor-alice",
      runnerId: "runner-local",
      ...readyContextScope(),
      agentId: "agent-reviewer",
      workspaceGrantId: "grant-repo",
      request: {
        kind: "run.start",
        runtime: { type: "codex", model: "codex-default" },
        session_options: {
          thread_name: "Reviewer",
        },
        session: { threadId: "" },
        input: { type: "text", text: "hello" },
        run_context: { execution_run_ref: "run-1", source_inbox_ids: [] },
        run_resources: { mcp_servers: [] },
      },
    });

    expect(peer.sent[0]).toMatchObject({
      type: "runner.welcome",
      runner_id: "runner-local",
      reconcile_operation_ids: [],
    });
    const start = peer.sent[1] as OperationStart;
    expect(start).toMatchObject({
      type: "operation.start",
      tenant_id: "tenant-acme",
      runner_id: "runner-local",
      execution_context_key: readyContextScope().executionContextKey,
      context_view_ref: readyContextScope().contextViewRef,
      agent_id: "agent-reviewer",
      workspace_grant_id: "grant-repo",
      generation: 1,
    });

    await connection.receive(
      event(start, 1, {
        type: "operation.accepted",
        command_id: start.command_id,
        runner_pid: 100,
      }),
    );
    await connection.receive(
      event(start, 1, {
        type: "operation.accepted",
        command_id: start.command_id,
        runner_pid: 100,
      }),
    );
    await connection.receive(
      event(start, 2, {
        type: "operation.completed",
        result: {
          type: "run",
          final_response: "",
          session: { thread_id: "thread-1" },
        },
      }),
    );

    await expect(operation.result).resolves.toEqual({
      type: "run",
      final_response: "",
      session: { thread_id: "thread-1" },
    });
    const acks = peer.sent.filter(
      (envelope) => envelope.type === "operation.ack",
    );
    expect(acks.map((ack) => ack.through_seq)).toEqual([1, 1, 2]);
  });

  it("reconciles and resends the same command after reconnect", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const firstPeer = new RecordingPeer();
    const first = await acceptReadyConnection(gateway, firstPeer);
    const operation = await gateway.startOperation({
      tenantId: "tenant-acme",
      ownerActorId: "actor-alice",
      runnerId: "runner-local",
      ...readyContextScope(),
      agentId: "agent-reviewer",
      workspaceGrantId: "grant-repo",
      request: {
        kind: "run.start",
        runtime: { type: "codex" },
        session_options: {
          thread_name: "Reviewer",
        },
        session: { threadId: "" },
        input: { type: "text", text: "hello" },
        run_context: { execution_run_ref: "run-1", source_inbox_ids: [] },
        run_resources: { mcp_servers: [] },
      },
    });
    const start = firstPeer.sent[1] as OperationStart;
    first.disconnect();

    const secondPeer = new RecordingPeer();
    const second = await acceptReadyConnection(
      gateway,
      secondPeer,
      hello([
        {
          tenant_id: start.tenant_id,
          runner_id: start.runner_id,
          protocol_version: start.protocol_version,
          host_access: start.host_access,
          registration_id: start.registration_id,
          assignment_revision: start.assignment_revision,
          execution_context_key: start.execution_context_key,
          runtime_instance_id: start.runtime_instance_id,
          context_view_ref: start.context_view_ref,
          agent_id: start.agent_id,
          operation_id: start.operation_id,
          connection_epoch: start.connection_epoch,
          runner_revision: start.runner_revision,
          generation: start.generation,
          execution_lease_id: start.execution_lease_id,
          workspace_grant_id: start.workspace_grant_id,
          runtime_type: start.runtime_type,
          kind: start.request.kind,
          last_emitted_seq: 0,
          last_acked_seq: 0,
        },
      ]),
    );

    expect(secondPeer.sent[0]).toMatchObject({
      type: "runner.welcome",
      reconcile_operation_ids: [start.operation_id],
    });
    expect(secondPeer.sent[1]).toEqual(start);
    await second.receive(
      event(start, 1, {
        type: "operation.accepted",
        command_id: start.command_id,
        runner_pid: 101,
      }),
    );
    await second.receive(
      event(start, 2, {
        type: "operation.completed",
        result: {
          type: "run",
          final_response: "",
          session: { thread_id: "thread-1" },
        },
      }),
    );
    await expect(operation.result).resolves.toMatchObject({ type: "run" });

    second.disconnect();
    const thirdPeer = new RecordingPeer();
    const third = await acceptReadyConnection(gateway, thirdPeer);
    // The ended Operation is gone; its replayed terminal is acknowledged and
    // dropped.
    expect(thirdPeer.sent[0]).toMatchObject({
      type: "runner.welcome",
      reconcile_operation_ids: [],
    });
    expect(thirdPeer.sent.map((frame) => frame.type)).toEqual([
      "runner.welcome",
    ]);
    await third.receive(
      event(start, 2, {
        type: "operation.completed",
        result: {
          type: "run",
          final_response: "",
          session: { thread_id: "thread-1" },
        },
      }),
    );
    expect(thirdPeer.sent.at(-1)).toMatchObject({
      type: "operation.ack",
      through_seq: 2,
    });
  });

  it("ends an Operation with the terminal a restarted Daemon numbers from 1", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const firstPeer = new RecordingPeer();
    const first = await acceptReadyConnection(gateway, firstPeer);
    const operation = await gateway.startOperation(sessionTarget());
    void operation.result.catch(() => undefined);
    const start = firstPeer.sent[1] as OperationStart;
    for (const seq of [1, 2])
      await first.receive(
        seq === 1
          ? event(start, 1, {
              type: "operation.accepted",
              command_id: start.command_id,
              runner_pid: 100,
            })
          : event(start, 2, {
              type: "operation.event",
              event: { type: "message.delta", message_id: "m-1", delta: "x" },
            }),
      );
    first.disconnect();

    // The restarted Daemon reports nothing active; the resent start is
    // answered with an interruption it numbers from 1.
    const secondPeer = new RecordingPeer();
    const second = await acceptReadyConnection(gateway, secondPeer);
    expect(secondPeer.sent).toContainEqual(start);
    const interrupted = event(start, 1, {
      type: "operation.failed",
      stage: "runtime_execution",
      error: {
        code: "DAEMON_RESTARTED",
        message: "Local Computer Daemon restarted",
        retryable: false,
      },
    });
    await second.receive(interrupted);
    await expect(operation.result).rejects.toMatchObject({
      code: "DAEMON_RESTARTED",
      retryable: false,
    });
    expect(secondPeer.sent.at(-1)).toMatchObject({
      type: "operation.ack",
      through_seq: 1,
    });
    // Its replay is acknowledged at the same sequence.
    await second.receive(interrupted);
    expect(secondPeer.sent.at(-1)).toMatchObject({
      type: "operation.ack",
      through_seq: 1,
    });
  });

  it("rebases an unaccepted start that the daemon never received", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const firstPeer = new RecordingPeer();
    const first = await acceptReadyConnection(gateway, firstPeer);
    const operation = await gateway.startOperation(sessionTarget());
    const original = firstPeer.sent[1] as OperationStart;
    expect(original.connection_epoch).toBe(1);
    first.disconnect();

    const secondPeer = new RecordingPeer();
    const second = await acceptReadyConnection(gateway, secondPeer);
    const replay = secondPeer.sent[1];
    expect(replay).toMatchObject({
      type: "operation.start",
      operation_id: original.operation_id,
      command_id: original.command_id,
      connection_epoch: 2,
    });
    if (replay?.type !== "operation.start") {
      throw new Error("Expected rebased operation.start");
    }
    await second.receive(
      event(replay, 1, {
        type: "operation.accepted",
        command_id: replay.command_id,
        runner_pid: 101,
      }),
    );
    await second.receive(
      event(replay, 2, {
        type: "operation.completed",
        result: {
          type: "run",
          final_response: "",
          session: { thread_id: "thread-rebased" },
        },
      }),
    );
    await expect(operation.result).resolves.toMatchObject({
      type: "run",
      final_response: "",
      session: { thread_id: "thread-rebased" },
    });
    second.disconnect();
  });

  it("ends a rebased start with the terminal the daemon recorded on its first epoch", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const firstPeer = new RecordingPeer();
    const first = await acceptReadyConnection(gateway, firstPeer);
    const operation = await gateway.startOperation(sessionTarget());
    void operation.result.catch(() => undefined);
    const original = firstPeer.sent[1] as OperationStart;
    first.disconnect();

    const secondPeer = new RecordingPeer();
    const second = await acceptReadyConnection(gateway, secondPeer);
    expect(secondPeer.sent[1]).toMatchObject({
      type: "operation.start",
      connection_epoch: 2,
    });
    // The Daemon failed it on the first connection and replays that terminal.
    await second.receive(
      event(original, 1, {
        type: "operation.failed",
        stage: "operation_admission",
        error: {
          code: "EXECUTION_FAILED",
          message: "Operation acceptance delivery failed",
          retryable: false,
        },
      }),
    );
    await expect(operation.result).rejects.toMatchObject({
      code: "EXECUTION_FAILED",
    });
    expect(secondPeer.sent.at(-1)).toMatchObject({
      type: "operation.ack",
      through_seq: 1,
      connection_epoch: 1,
    });
    expect(secondPeer.closed).toEqual([]);
  });

  it("rejects a frame stamped with an epoch the start was never sent with", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const firstPeer = new RecordingPeer();
    const first = await acceptReadyConnection(gateway, firstPeer);
    const operation = await gateway.startOperation(sessionTarget());
    void operation.result.catch(() => undefined);
    const original = firstPeer.sent[1] as OperationStart;
    first.disconnect();

    const secondPeer = new RecordingPeer();
    const second = await acceptReadyConnection(gateway, secondPeer);
    await expect(
      second.receive(
        event({ ...original, connection_epoch: 7 }, 1, {
          type: "operation.failed",
          stage: "operation_admission",
          error: { code: "EXECUTION_FAILED", message: "x", retryable: false },
        }),
      ),
    ).rejects.toThrow("identity mismatch at connection_epoch");
  });

  it("ends an unaccepted start with an unknown outcome after three re-sends", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    let peer = new RecordingPeer();
    let connection = await acceptReadyConnection(gateway, peer);
    const operation = await gateway.startOperation(sessionTarget());
    void operation.result.catch(() => undefined);
    const original = peer.sent[1] as OperationStart;
    for (let resend = 1; resend <= 3; resend++) {
      connection.disconnect();
      peer = new RecordingPeer();
      connection = await acceptReadyConnection(gateway, peer);
      expect(peer.sent).toContainEqual(
        expect.objectContaining({
          type: "operation.start",
          operation_id: original.operation_id,
        }),
      );
    }
    connection.disconnect();
    peer = new RecordingPeer();
    await acceptReadyConnection(gateway, peer);
    expect(peer.sent).not.toContainEqual(
      expect.objectContaining({ type: "operation.start" }),
    );
    await expect(operation.result).rejects.toMatchObject({
      code: OPERATION_OUTCOME_UNKNOWN,
      retryable: false,
    });
  });

  it("keeps re-sending an unaccepted start the daemon reports active", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    let peer = new RecordingPeer();
    let connection = await acceptReadyConnection(gateway, peer);
    const operation = await gateway.startOperation(sessionTarget());
    void operation.result.catch(() => undefined);
    const start = peer.sent[1] as OperationStart;
    const retained = hello([
      {
        tenant_id: start.tenant_id,
        runner_id: start.runner_id,
        protocol_version: start.protocol_version,
        host_access: start.host_access,
        registration_id: start.registration_id,
        assignment_revision: start.assignment_revision,
        execution_context_key: start.execution_context_key,
        runtime_instance_id: start.runtime_instance_id,
        context_view_ref: start.context_view_ref,
        agent_id: start.agent_id,
        operation_id: start.operation_id,
        connection_epoch: start.connection_epoch,
        runner_revision: start.runner_revision,
        generation: start.generation,
        execution_lease_id: start.execution_lease_id,
        workspace_grant_id: start.workspace_grant_id,
        runtime_type: start.runtime_type,
        kind: start.request.kind,
        last_emitted_seq: 0,
        last_acked_seq: 0,
      },
    ]);
    for (let reconnect = 1; reconnect <= 5; reconnect++) {
      connection.disconnect();
      peer = new RecordingPeer();
      connection = await acceptReadyConnection(gateway, peer, retained);
      expect(peer.sent).toContainEqual(start);
    }
    await expect(
      Promise.race([operation.result, Promise.resolve("pending")]),
    ).resolves.toBe("pending");
  });

  it("retires terminal state when acknowledgement delivery is indeterminate", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const firstPeer = new FailingTerminalAckPeer();
    const first = await acceptReadyConnection(gateway, firstPeer);
    const operation = await gateway.startOperation(sessionTarget());
    const start = firstPeer.sent[1] as OperationStart;
    await first.receive(
      event(start, 1, {
        type: "operation.accepted",
        command_id: start.command_id,
        runner_pid: 100,
      }),
    );

    await expect(
      first.receive(
        event(start, 2, {
          type: "operation.completed",
          result: {
            type: "run",
            final_response: "",
            session: { thread_id: "thread-1" },
          },
        }),
      ),
    ).rejects.toThrow("terminal acknowledgement send failed");
    await expect(operation.result).resolves.toMatchObject({ type: "run" });

    const recoveryPeer = new RecordingPeer();
    const recovery = await acceptReadyConnection(gateway, recoveryPeer);
    // The terminal ended the Operation here; a replay of it is only
    // acknowledged.
    expect(recoveryPeer.sent).toEqual([
      expect.objectContaining({
        type: "runner.welcome",
        reconcile_operation_ids: [],
      }),
    ]);
    await recovery.receive(
      event(start, 2, {
        type: "operation.completed",
        result: {
          type: "run",
          final_response: "",
          session: { thread_id: "thread-1" },
        },
      }),
    );
    expect(recoveryPeer.sent.at(-1)).toMatchObject({
      type: "operation.ack",
      through_seq: 2,
    });
  });

  it.each([false, true])(
    "resends an unconfirmed input after reconnect (submitted offline: %s)",
    async (submittedOffline) => {
      const gateway = createTestRunnerGateway({
        heartbeatIntervalMs: 1_000,
        createId: sequenceIds(),
      });
      const firstPeer = new RecordingPeer();
      const first = await acceptReadyConnection(gateway, firstPeer);
      const operation = await gateway.startOperation({
        tenantId: "tenant-acme",
        ownerActorId: "actor-alice",
        runnerId: "runner-local",
        ...readyContextScope(),
        agentId: "agent-reviewer",
        workspaceGrantId: "grant-repo",
        request: {
          kind: "run.start",
          runtime: { type: "codex" },
          session_options: {
            thread_name: "Reviewer",
          },
          session: { thread_id: "thread-1" },
          input: { type: "text", text: "Review" },
          run_context: {
            execution_run_ref: "run-1",
            source_inbox_ids: ["room:room-main"],
          },
          run_resources: { mcp_servers: [] },
        },
      });
      const start = firstPeer.sent[1] as OperationStart;
      await first.receive(
        event(start, 1, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
      );
      if (submittedOffline) first.disconnect();
      const inputOutcome = operation.input({
        expectedTurnId: "turn-1",
        input: { type: "text", text: "Inspect the tests" },
      });
      if (!submittedOffline) {
        await vi.waitFor(() =>
          expect(firstPeer.sent.at(-1)).toMatchObject({
            type: "operation.input",
          }),
        );
        first.disconnect();
      }
      const originalInput = submittedOffline
        ? undefined
        : firstPeer.sent.at(-1);

      const secondPeer = new RecordingPeer();
      const second = await acceptReadyConnection(
        gateway,
        secondPeer,
        hello([
          {
            tenant_id: start.tenant_id,
            runner_id: start.runner_id,
            protocol_version: start.protocol_version,
            host_access: start.host_access,
            registration_id: start.registration_id,
            assignment_revision: start.assignment_revision,
            execution_context_key: start.execution_context_key,
            runtime_instance_id: start.runtime_instance_id,
            context_view_ref: start.context_view_ref,
            agent_id: start.agent_id,
            operation_id: start.operation_id,
            connection_epoch: start.connection_epoch,
            runner_revision: start.runner_revision,
            generation: start.generation,
            execution_lease_id: start.execution_lease_id,
            workspace_grant_id: start.workspace_grant_id,
            runtime_type: start.runtime_type,
            kind: start.request.kind,
            last_emitted_seq: 1,
            last_acked_seq: 1,
          },
        ]),
      );

      const input = secondPeer.sent.at(-1);
      expect(input).toMatchObject({
        type: "operation.input",
        input: { type: "text", text: "Inspect the tests" },
      });
      expect(secondPeer.sent.slice(1)).toEqual([start, originalInput ?? input]);
      await second.receive(
        event(start, 2, {
          type: "operation.input_result",
          outcome: "accepted",
          command_id:
            input?.type === "operation.input" ? input.command_id : "invalid",
          turn_id: "turn-1",
        }),
      );
      await expect(inputOutcome).resolves.toEqual({ turnId: "turn-1" });
    },
  );

  it("settles late input without disconnecting or extending the completed Run sequence", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer);
    const operation = await gateway.startOperation(runTarget());
    const start = peer.sent[1] as OperationStart;
    await connection.receive(
      event(start, 1, {
        type: "operation.accepted",
        command_id: start.command_id,
        runner_pid: 100,
      }),
    );
    const outcome = operation
      .input({
        expectedTurnId: "turn-1",
        input: { type: "text", text: "follow-up" },
      })
      .catch((error) => error);
    await vi.waitFor(() =>
      expect(peer.sent.at(-1)).toMatchObject({
        type: "operation.input",
      }),
    );
    const command = peer.sent.at(-1)!;
    if (command.type !== "operation.input") throw new Error("missing input");
    const {
      type: _type,
      input: _input,
      input_context_view_ref: _view,
      ...identity
    } = command;
    const receipt = {
      ...identity,
      type: "operation.input_result" as const,
      outcome: "closed" as const,
      effect: "definitely_not_applied" as const,
    };
    await connection.receive(receipt);
    expect(await outcome).toMatchObject({ effect: "definitely_not_applied" });
    await connection.receive(
      event(start, 2, {
        type: "operation.completed",
        result: { type: "run", final_response: "done", session: {} },
      }),
    );
    await expect(operation.result).resolves.toMatchObject({
      final_response: "done",
    });
    await connection.receive(receipt);
    expect(peer.closed).toEqual([]);
    expect(peer.sent.at(-1)).toMatchObject({
      type: "operation.ack",
      through_seq: 2,
    });
  });

  it("rejects an input acknowledgement for another turn", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer);
    const operation = await gateway.startOperation(runTarget());
    const start = peer.sent[1] as OperationStart;
    await connection.receive(
      event(start, 1, {
        type: "operation.accepted",
        command_id: start.command_id,
        runner_pid: 100,
      }),
    );
    const inputOutcome = operation.input({
      expectedTurnId: "turn-expected",
      input: { type: "text", text: "Inspect the tests" },
    });
    await vi.waitFor(() =>
      expect(peer.sent.at(-1)).toMatchObject({ type: "operation.input" }),
    );
    const input = peer.sent.at(-1);
    if (input?.type !== "operation.input") {
      throw new Error("Expected an operation.input command");
    }

    await expect(
      connection.receive(
        event(start, 2, {
          type: "operation.input_result",
          outcome: "accepted",
          command_id: input.command_id,
          turn_id: "turn-other",
        }),
      ),
    ).rejects.toBeInstanceOf(RunnerGatewayProtocolError);
    expect(peer.closed).toEqual([
      { code: 1002, reason: "Runner protocol violation" },
    ]);

    const recoveryPeer = new RecordingPeer();
    const recovery = await acceptReadyConnection(gateway, recoveryPeer);
    await recovery.receive(
      event(start, 2, {
        type: "operation.input_result",
        outcome: "accepted",
        command_id: input.command_id,
        turn_id: "turn-expected",
      }),
    );
    await expect(inputOutcome).resolves.toEqual({ turnId: "turn-expected" });
  });

  it("serializes concurrent events before committing their sequence", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer);
    const operation = await gateway.startOperation(sessionTarget());
    const start = peer.sent[1] as OperationStart;

    await Promise.all([
      connection.receive(
        event(start, 1, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
      ),
      connection.receive(
        event(start, 2, {
          type: "operation.completed",
          result: {
            type: "run",
            final_response: "",
            session: { thread_id: "thread-1" },
          },
        }),
      ),
    ]);

    await expect(operation.result).resolves.toMatchObject({ type: "run" });
    expect(
      peer.sent
        .filter((frame) => frame.type === "operation.ack")
        .map((frame) => frame.through_seq),
    ).toEqual([1, 2]);
  });

  it("cancels an Operation whose start send was indeterminate when the Computer reports it", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const failingPeer = new FailingStartPeer();
    await acceptReadyConnection(gateway, failingPeer);

    await expect(gateway.startOperation(sessionTarget())).rejects.toThrow(
      "start send failed",
    );
    const start = failingPeer.sent.find(
      (frame) => frame.type === "operation.start",
    );
    if (start?.type !== "operation.start")
      throw new Error("Expected operation.start");

    const recoveryPeer = new RecordingPeer();
    await acceptReadyConnection(
      gateway,
      recoveryPeer,
      hello([
        {
          tenant_id: start.tenant_id,
          runner_id: start.runner_id,
          protocol_version: start.protocol_version,
          host_access: start.host_access,
          registration_id: start.registration_id,
          assignment_revision: start.assignment_revision,
          execution_context_key: start.execution_context_key,
          runtime_instance_id: start.runtime_instance_id,
          context_view_ref: start.context_view_ref,
          agent_id: start.agent_id,
          operation_id: start.operation_id,
          connection_epoch: start.connection_epoch,
          runner_revision: start.runner_revision,
          generation: start.generation,
          execution_lease_id: start.execution_lease_id,
          workspace_grant_id: start.workspace_grant_id,
          runtime_type: start.runtime_type,
          kind: start.request.kind,
          last_emitted_seq: 0,
          last_acked_seq: 0,
        },
      ]),
    );
    expect(recoveryPeer.sent.map((frame) => frame.type)).toEqual([
      "runner.welcome",
      "cancel",
    ]);
    expect(recoveryPeer.sent[1]).toMatchObject({
      target: "operation",
      operation_id: start.operation_id,
    });
  });

  it("rejects stale generations without publishing them", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer);
    await gateway.startOperation({
      tenantId: "tenant-acme",
      ownerActorId: "actor-alice",
      runnerId: "runner-local",
      ...readyContextScope(),
      agentId: "agent-reviewer",
      workspaceGrantId: "grant-repo",
      request: {
        kind: "run.start",
        runtime: { type: "codex" },
        session_options: {
          thread_name: "Reviewer",
        },
        session: { threadId: "" },
        input: { type: "text", text: "hello" },
        run_context: { execution_run_ref: "run-1", source_inbox_ids: [] },
        run_resources: { mcp_servers: [] },
      },
    });
    const start = peer.sent[1] as OperationStart;

    await expect(
      connection.receive({
        ...event(start, 1, {
          type: "operation.accepted",
          command_id: start.command_id,
          runner_pid: 100,
        }),
        generation: 2,
      } as DaemonToAgentEnvelope),
    ).rejects.toBeInstanceOf(RunnerGatewayProtocolError);
    expect(peer.closed).toEqual([
      { code: 1002, reason: "Runner protocol violation" },
    ]);
  });

  it("does not acknowledge beyond its bounded event consumer", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      createId: sequenceIds(),
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer);
    const operation = await gateway.startOperation({
      tenantId: "tenant-acme",
      ownerActorId: "actor-alice",
      runnerId: "runner-local",
      ...readyContextScope(),
      agentId: "agent-reviewer",
      workspaceGrantId: "grant-repo",
      request: {
        kind: "run.start",
        runtime: { type: "codex" },
        session_options: {
          thread_name: "Reviewer",
        },
        session: { thread_id: "thread-1" },
        input: { type: "text", text: "Review" },
        run_context: {
          execution_run_ref: "run-1",
          source_inbox_ids: ["room:room-main"],
        },
        run_resources: { mcp_servers: [] },
      },
    });
    const start = peer.sent[1] as OperationStart;
    await connection.receive(
      event(start, 1, {
        type: "operation.accepted",
        command_id: start.command_id,
        runner_pid: 100,
      }),
    );
    for (let index = 0; index < 64; index += 1) {
      await connection.receive(
        event(start, index + 2, {
          type: "operation.event",
          event: {
            type: "message.delta",
            message_id: "message-1",
            delta: "x",
          },
        }),
      );
    }
    const blocked = connection.receive(
      event(start, 66, {
        type: "operation.event",
        event: {
          type: "message.delta",
          message_id: "message-1",
          delta: "y",
        },
      }),
    );

    await expect(settlesWithin(blocked, 20)).resolves.toBe(false);
    const iterator = operation.events[Symbol.asyncIterator]();
    await expect(iterator.next()).resolves.toMatchObject({ done: false });
    await expect(blocked).resolves.toBeUndefined();
    expect(
      peer.sent.filter((frame) => frame.type === "operation.ack").at(-1),
    ).toMatchObject({ through_seq: 66 });
    await iterator.return?.();
  });

  it("locally terminates an unconfirmed cancellation so reconnect does not replay it", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 1_000,
      operationCancelTimeoutMs: 20,
      createId: sequenceIds(),
    });
    const firstPeer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, firstPeer);
    const operation = await gateway.startOperation({
      tenantId: "tenant-acme",
      ownerActorId: "actor-alice",
      runnerId: "runner-local",
      ...readyContextScope(),
      agentId: "agent-reviewer",
      workspaceGrantId: "grant-repo",
      request: {
        kind: "run.start",
        runtime: { type: "codex" },
        session_options: {
          thread_name: "Reviewer",
        },
        session: { thread_id: "thread-1" },
        input: { type: "text", text: "Review" },
        run_context: {
          execution_run_ref: "run-1",
          source_inbox_ids: ["room:room-main"],
        },
        run_resources: { mcp_servers: [] },
      },
    });
    connection.disconnect();

    await expect(operation.cancel("stop requested")).resolves.toBeUndefined();
    await expect(operation.result).rejects.toMatchObject({
      name: "RunnerOperationError",
      code: "cancelled",
    });

    const secondPeer = new RecordingPeer();
    await acceptReadyConnection(gateway, secondPeer);
    expect(secondPeer.sent.map((frame) => frame.type)).toEqual([
      "runner.welcome",
    ]);
  });
});

it("accepts duplicate closed-input after definitive result and 512-entry cache eviction", async () => {
  const gateway = createTestRunnerGateway({
    heartbeatIntervalMs: 60_000,
    createId: sequenceIds(),
  });
  const peer = new RecordingPeer();
  const connection = await acceptReadyConnection(gateway, peer);
  const operation = await gateway.startOperation(runTarget());
  const start = peer.sent.at(-1)!;
  if (start.type !== "operation.start") throw new Error("missing start");
  await connection.receive(
    event(start, 1, {
      type: "operation.accepted",
      command_id: start.command_id,
      runner_pid: 100,
    }),
  );
  const inputOutcome = operation
    .input({
      expectedTurnId: "turn-1",
      input: { type: "text", text: "late" },
    })
    .catch((error) => error);
  await vi.waitFor(() =>
    expect(peer.sent.at(-1)?.type).toBe("operation.input"),
  );
  const input = peer.sent.at(-1)!;
  if (input.type !== "operation.input") throw new Error("missing input");
  const {
    type: _type,
    input: _input,
    input_context_view_ref: _view,
    ...identity
  } = input;
  const closed = {
    ...identity,
    type: "operation.input_result" as const,
    outcome: "closed" as const,
    effect: "definitely_not_applied" as const,
  };
  await connection.receive(closed);
  expect(await inputOutcome).toMatchObject({
    effect: "definitely_not_applied",
  });
  await connection.receive(
    event(start, 2, {
      type: "operation.completed",
      result: { type: "run", final_response: "done", session: {} },
    }),
  );
  await operation.result;

  // Exceed the 512-entry cache of retired Operations.
  for (let completed = 0; completed < 513; completed++) {
    const later = await gateway.startOperation(runTarget());
    const laterStart = peer.sent.at(-1)!;
    if (laterStart.type !== "operation.start")
      throw new Error("missing later start");
    await connection.receive(
      event(laterStart, 1, {
        type: "operation.accepted",
        command_id: laterStart.command_id,
        runner_pid: 100,
      }),
    );
    await connection.receive(
      event(laterStart, 2, {
        type: "operation.completed",
        result: { type: "run", final_response: "done", session: {} },
      }),
    );
    await later.result;
  }
  expect(peer.closed).toEqual([]);

  await expect(connection.receive(closed)).resolves.toBeUndefined();
  expect(peer.closed).toEqual([]);
  connection.disconnect();
});

it.each(["release", "disconnect"] as const)(
  "wakes a capacity waiter at once on a %s",
  async (change) => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 60_000,
      createId: sequenceIds(),
    });
    const connection = await acceptReadyConnection(
      gateway,
      new RecordingPeer(),
      { ...hello(), capacity: 1 },
    );
    const permit = await gateway.acquireOperationCapacity(
      runTarget(),
      new AbortController().signal,
    );
    const waiting = gateway
      .acquireOperationCapacity(runTarget(), new AbortController().signal)
      .then(
        (acquired) => ({ acquired, error: undefined }),
        (error: unknown) => ({ acquired: undefined, error }),
      );
    try {
      await new Promise((resolve) => setTimeout(resolve, 20));
      const changedAt = Date.now();
      if (change === "release") permit.release();
      else connection.disconnect();
      const outcome = await waiting;
      expect(Date.now() - changedAt).toBeLessThan(500);
      if (change === "release") expect(outcome.acquired).toBeDefined();
      else expect(outcome.error).toBeInstanceOf(LocalComputerOfflineError);
      outcome.acquired?.release();
    } finally {
      permit.release();
      connection.disconnect();
    }
  },
);

it("loses no capacity wake while many waiters acquire, release and leave", async () => {
  const gateway = createTestRunnerGateway({
    heartbeatIntervalMs: 60_000,
    createId: sequenceIds(),
  });
  const greeting = hello([], 2);
  const connection = await acceptReadyConnection(gateway, new RecordingPeer(), {
    ...greeting,
  });
  const startedAt = Date.now();
  try {
    const outcomes = await Promise.allSettled(
      Array.from({ length: 30 }, async (_, index) => {
        const controller = new AbortController();
        // Every fifth waiter leaves the queue before it is served.
        if (index % 5 === 4) setTimeout(() => controller.abort(), 1);
        const permit = await gateway.acquireOperationCapacity(
          { ...runTarget(), executionContextKey: `context-${index % 3}` },
          controller.signal,
        );
        await new Promise((resolve) => setTimeout(resolve, 1 + (index % 3)));
        permit.release();
      }),
    );
    expect(
      outcomes.filter(({ status }) => status === "fulfilled").length,
    ).toBeGreaterThanOrEqual(24);
    expect(Date.now() - startedAt).toBeLessThan(5_000);
  } finally {
    connection.disconnect();
  }
});

it("reserves capacity from fresh occupancy for concurrent waiters", async () => {
  const gateway = createTestRunnerGateway({
    heartbeatIntervalMs: 60_000,
    createId: sequenceIds(),
  });
  const peer = new RecordingPeer();
  const connection = await acceptReadyConnection(gateway, peer, {
    ...hello(),
    capacity: 1,
  });
  let secondAcquired = false;
  const first = gateway.acquireOperationCapacity(
    runTarget(),
    new AbortController().signal,
  );
  const second = gateway
    .acquireOperationCapacity(runTarget(), new AbortController().signal)
    .then((permit) => {
      secondAcquired = true;
      return permit;
    });
  const firstPermit = await first;
  await new Promise((resolve) => setTimeout(resolve, 20));
  expect(secondAcquired).toBe(false);
  firstPermit.release();
  const secondPermit = await second;
  secondPermit.release();
  connection.disconnect();
});

describe("an input still in flight at the terminal", () => {
  const inFlightInput = async (
    options: { operationCancelTimeoutMs?: number; capacity?: number } = {},
  ) => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 60_000,
      createId: sequenceIds(),
      ...(options.operationCancelTimeoutMs === undefined
        ? {}
        : { operationCancelTimeoutMs: options.operationCancelTimeoutMs }),
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(
      gateway,
      peer,
      hello([], options.capacity ?? 2),
    );
    const operation = await gateway.startOperation(runTarget());
    const start = peer.sent.at(-1)!;
    if (start.type !== "operation.start") throw new Error("missing start");
    await connection.receive(
      event(start, 1, {
        type: "operation.accepted",
        command_id: start.command_id,
        runner_pid: 100,
      }),
    );
    const outcome = operation
      .input({
        expectedTurnId: "turn-1",
        input: { type: "text", text: "follow-up" },
      })
      .catch((error: unknown) => error);
    await vi.waitFor(() =>
      expect(peer.sent.at(-1)?.type).toBe("operation.input"),
    );
    const input = peer.sent.at(-1)!;
    if (input.type !== "operation.input") throw new Error("missing input");
    const {
      type: _type,
      input: _input,
      input_context_view_ref: _view,
      ...identity
    } = input;
    const closed = (effect: "definitely_not_applied" | "uncertain") => ({
      ...identity,
      type: "operation.input_result" as const,
      outcome: "closed" as const,
      effect,
    });
    const complete = async () => {
      await connection.receive(
        event(start, 2, {
          type: "operation.completed",
          result: { type: "run", final_response: "done", session: {} },
        }),
      );
      await operation.result;
    };
    return {
      gateway,
      peer,
      connection,
      operation,
      start,
      outcome,
      closed,
      complete,
    };
  };

  it.each(["definitely_not_applied", "uncertain"] as const)(
    "settles from a %s closed receipt that arrives after the terminal",
    async (effect) => {
      const { peer, connection, outcome, closed, complete } =
        await inFlightInput();
      await complete();
      let settled = false;
      void outcome.then(() => (settled = true));
      await Promise.resolve();
      expect(settled).toBe(false);

      await connection.receive(closed(effect));
      expect(await outcome).toMatchObject({
        name: "RunnerOperationInputError",
        effect,
        reason: "no_active_turn",
      });
      // Replays of the receipt after the input settled are ignored.
      await expect(
        connection.receive(closed("definitely_not_applied")),
      ).resolves.toBeUndefined();
      expect(peer.closed).toEqual([]);
      connection.disconnect();
    },
  );

  it("is uncertain when no receipt arrives within the cancel timeout", async () => {
    const { peer, connection, outcome, closed, complete } = await inFlightInput(
      { operationCancelTimeoutMs: 20 },
    );
    await complete();
    expect(await outcome).toMatchObject({
      name: "RunnerOperationInputError",
      effect: "uncertain",
      reason: "transport",
    });
    // A receipt after the timeout neither reopens the input nor fails the
    // connection.
    await expect(
      connection.receive(closed("definitely_not_applied")),
    ).resolves.toBeUndefined();
    expect(peer.closed).toEqual([]);
    connection.disconnect();
  });

  it("is uncertain after the connection is lost and is never resent", async () => {
    const { gateway, connection, outcome, complete } = await inFlightInput();
    await complete();
    connection.disconnect();
    const recoveryPeer = new RecordingPeer();
    await acceptReadyConnection(gateway, recoveryPeer);
    expect(await outcome).toMatchObject({
      name: "RunnerOperationInputError",
      effect: "uncertain",
      reason: "transport",
    });
    expect(
      recoveryPeer.sent.filter((frame) => frame.type === "operation.input"),
    ).toEqual([]);
  });

  it("frees capacity at the terminal while it still routes the receipt", async () => {
    const { gateway, peer, connection, outcome, closed, complete } =
      await inFlightInput({ capacity: 1 });
    const next = gateway.acquireOperationCapacity(
      {
        runnerId: "runner-local",
        tenantId: "tenant-acme",
        agentId: "agent-reviewer",
        executionContextKey: runTarget().executionContextKey,
      },
      new AbortController().signal,
    );
    expect(await settlesWithin(next, 20)).toBe(false);
    await complete();
    expect(await settlesWithin(next, 1_000)).toBe(true);
    (await next).release();

    await connection.receive(closed("definitely_not_applied"));
    expect(await outcome).toMatchObject({ effect: "definitely_not_applied" });
    expect(peer.closed).toEqual([]);
    connection.disconnect();
  });

  it("is uncertain at once when the Gateway ends the Operation itself", async () => {
    const { operation, outcome } = await inFlightInput({
      operationCancelTimeoutMs: 20,
    });
    // The Daemon never confirms the cancellation, so the Gateway ends the
    // Operation locally while the Daemon may still run the input.
    await operation.cancel("stop requested");
    expect(await settlesWithin(outcome, 5)).toBe(true);
    expect(await outcome).toMatchObject({
      effect: "uncertain",
      reason: "transport",
    });
  });

  it("keeps waiting for a receipt of an input resent on the new connection", async () => {
    const { gateway, connection, start, outcome, closed } =
      await inFlightInput();
    connection.disconnect();
    const resent = deferred<void>();
    const release = deferred<void>();
    class GatedPeer extends RecordingPeer {
      override async send(envelope: AgentToDaemonEnvelope): Promise<void> {
        await super.send(envelope);
        if (envelope.type === "operation.input") {
          resent.resolve();
          await release.promise;
        }
      }
    }
    const recoveryPeer = new GatedPeer();
    placeAgent(gateway, defaultAgentPlacement());
    const recovery = await gateway.acceptConnection(
      authenticatedPrincipal(),
      hello([], 2),
      recoveryPeer,
    );
    const reconciled = acknowledgeEnsuredAgent(recovery, recoveryPeer, true);
    await resent.promise;
    // The Daemon replays its terminal while reconciliation is still running.
    await recovery.receive(
      event(start, 2, {
        type: "operation.completed",
        result: { type: "run", final_response: "done", session: {} },
      }),
    );
    release.resolve();
    await reconciled;
    await recovery.receive(closed("definitely_not_applied"));
    expect(await outcome).toMatchObject({ effect: "definitely_not_applied" });
    expect(recoveryPeer.closed).toEqual([]);
    recovery.disconnect();
  });

  it("is uncertain at once when the connection that carried it is replaced", async () => {
    const { gateway, outcome, complete } = await inFlightInput();
    await complete();
    const replacementPeer = new RecordingPeer();
    const replacement = await acceptReadyConnection(gateway, replacementPeer);
    expect(await settlesWithin(outcome, 5)).toBe(true);
    expect(await outcome).toMatchObject({
      effect: "uncertain",
      reason: "transport",
    });
    expect(
      replacementPeer.sent.filter((frame) => frame.type === "operation.input"),
    ).toEqual([]);
    replacement.disconnect();
  });

  it("ignores the late close of a connection replaced before the input was sent", async () => {
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 60_000,
      createId: sequenceIds(),
    });
    const stalePeer = new RecordingPeer();
    const stale = await acceptReadyConnection(gateway, stalePeer);
    const operation = await gateway.startOperation(runTarget());
    const start = stalePeer.sent.at(-1)!;
    if (start.type !== "operation.start") throw new Error("missing start");
    await stale.receive(
      event(start, 1, {
        type: "operation.accepted",
        command_id: start.command_id,
        runner_pid: 100,
      }),
    );
    const currentPeer = new RecordingPeer();
    const current = await acceptReadyConnection(gateway, currentPeer);
    const outcome = operation
      .input({
        expectedTurnId: "turn-1",
        input: { type: "text", text: "follow-up" },
      })
      .catch((error: unknown) => error);
    await vi.waitFor(() =>
      expect(currentPeer.sent.at(-1)?.type).toBe("operation.input"),
    );
    const input = currentPeer.sent.at(-1)!;
    if (input.type !== "operation.input") throw new Error("missing input");
    const {
      type: _type,
      input: _input,
      input_context_view_ref: _view,
      ...identity
    } = input;
    await current.receive(
      event(start, 2, {
        type: "operation.completed",
        result: { type: "run", final_response: "done", session: {} },
      }),
    );
    await operation.result;
    stale.disconnect();
    await current.receive({
      ...identity,
      type: "operation.input_result",
      outcome: "closed",
      effect: "definitely_not_applied",
    });
    expect(await outcome).toMatchObject({ effect: "definitely_not_applied" });
    expect(currentPeer.closed).toEqual([]);
    current.disconnect();
  });

  it.each(["receipt", "timeout"] as const)(
    "stops routing receipts to the Operation once its input settles by %s",
    async (settledBy) => {
      const { peer, connection, outcome, closed, complete } =
        await inFlightInput({ operationCancelTimeoutMs: 20 });
      await complete();
      if (settledBy === "receipt")
        await connection.receive(closed("definitely_not_applied"));
      await outcome;
      // A routed receipt is checked against the Operation identity; one that
      // reaches no Operation is dropped without a check.
      await expect(
        connection.receive({
          ...closed("definitely_not_applied"),
          execution_lease_id: "lease-other",
        }),
      ).resolves.toBeUndefined();
      expect(peer.closed).toEqual([]);
      connection.disconnect();
    },
  );

  it.each([
    "slot opens",
    "run ends",
    "runner reconnects",
    "the replaced connection closes late",
  ] as const)(
    "acknowledges run.background_resumed while the slot is full, then %s",
    async (whileWaiting) => {
      const gateway = createTestRunnerGateway({ createId: sequenceIds() });
      const apiHello = {
        ...hello([], null),
        runtime_diagnostics: runtimeDiagnostics({ link: "api" }),
      };
      let peer = new RecordingPeer();
      let connection = await acceptReadyConnection(gateway, peer, apiHello);
      try {
        const run1 = await gateway.startOperation({
          ...runTarget(),
          ...readyContextScope("first"),
        });
        const start1 = peer.sent.find(
          (command) => command.type === "operation.start",
        )!;
        await connection.receive(
          event(start1, 1, {
            type: "operation.accepted",
            command_id: start1.command_id,
            runner_pid: 100,
          }),
        );
        await connection.receive(
          event(start1, 2, {
            type: "operation.event",
            event: {
              type: "run.started",
              turn_id: "turn-1",
              session: { threadId: "thread-1" },
            },
          }),
        );

        const run2Promise = gateway.startOperation({
          ...runTarget(),
          ...readyContextScope("second"),
        });
        expect(await settlesWithin(run2Promise, 10)).toBe(false);

        // Entering background wait frees the API endpoint slot so run2 starts immediately.
        await connection.receive(
          event(start1, 3, {
            type: "operation.event",
            event: {
              type: "run.background_waiting",
              observed_at_unix_ms: 1000,
              tools: [
                {
                  call_id: "call-1",
                  tool_name: "schedule",
                  started_at_unix_ms: 1000,
                },
              ],
            },
          }),
        );
        const run2 = await run2Promise;
        const startsAfterRun2 = peer.sent.filter(
          (command): command is OperationStart =>
            command.type === "operation.start",
        );
        expect(startsAfterRun2).toHaveLength(2);
        const start2 = startsAfterRun2[1]!;
        await connection.receive(
          event(start2, 1, {
            type: "operation.accepted",
            command_id: start2.command_id,
            runner_pid: 101,
          }),
        );

        expect(
          await settlesWithin(
            connection.receive(
              event(start1, 4, {
                type: "operation.event",
                event: {
                  type: "run.background_resumed",
                  observed_at_unix_ms: 1100,
                  trigger: "user_input",
                },
              }),
            ),
            1_000,
          ),
        ).toBe(true);
        expect(peer.sent.at(-1)).toMatchObject({
          type: "operation.ack",
          operation_id: start1.operation_id,
          through_seq: 4,
        });

        if (whileWaiting === "runner reconnects") {
          connection.disconnect();
          peer = new RecordingPeer();
          connection = await acceptReadyConnection(gateway, peer, apiHello);
        }
        if (whileWaiting === "the replaced connection closes late") {
          const stale = connection;
          const stalePeer = peer;
          peer = new RecordingPeer();
          connection = await acceptReadyConnection(gateway, peer, apiHello);
          expect(stalePeer.closed).toEqual([
            { code: 1012, reason: "Runner connection replaced" },
          ]);
          stale.disconnect();
        }
        const run3Promise = gateway.startOperation({
          ...runTarget(),
          ...readyContextScope("third"),
        });
        expect(await settlesWithin(run3Promise, 10)).toBe(false);

        const complete = (start: OperationStart, seq: number, thread: string) =>
          connection.receive(
            event(start, seq, {
              type: "operation.completed",
              result: {
                type: "run",
                final_response: "done",
                session: { thread_id: thread },
              },
            }),
          );
        if (whileWaiting === "run ends") {
          await complete(start1, 5, "thread-1");
          await expect(run1.result).resolves.toMatchObject({ type: "run" });
          expect(await settlesWithin(run3Promise, 10)).toBe(false);
        }
        await complete(start2, 2, "thread-2");
        await expect(run2.result).resolves.toMatchObject({ type: "run" });
        if (whileWaiting !== "run ends") {
          expect(await settlesWithin(run3Promise, 10)).toBe(false);
          await complete(start1, 5, "thread-1");
          await expect(run1.result).resolves.toMatchObject({ type: "run" });
        }
        const run3 = await run3Promise;
        const start3 = peer.sent
          .filter(
            (command): command is OperationStart =>
              command.type === "operation.start",
          )
          .at(-1)!;
        await connection.receive(
          event(start3, 1, {
            type: "operation.accepted",
            command_id: start3.command_id,
            runner_pid: 102,
          }),
        );
        await complete(start3, 2, "thread-3");
        await expect(run3.result).resolves.toMatchObject({ type: "run" });
      } finally {
        connection.disconnect();
      }
    },
  );

  it("includes phase waiting_background and background_tools in stalled holder diagnostics", async () => {
    vi.useFakeTimers();
    vi.stubEnv("AGENT_LOG_LEVEL", "info");
    setAgentLogOptions({ format: "json" });
    const output = vi.spyOn(console, "warn").mockImplementation(() => {});
    const gateway = createTestRunnerGateway({
      heartbeatIntervalMs: 120_000,
      createId: sequenceIds(),
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(gateway, peer, {
      ...hello([], 1),
      runtime_diagnostics: runtimeDiagnostics({ link: "api" }),
    });
    try {
      const run1 = await gateway.startOperation({
        ...runTarget(),
        ...readyContextScope("first"),
        runKind: "chat",
      });
      const start1 = peer.sent.find(
        (command) => command.type === "operation.start",
      )!;
      await connection.receive(
        event(start1, 1, {
          type: "operation.accepted",
          command_id: start1.command_id,
          runner_pid: 100,
        }),
      );
      await connection.receive(
        event(start1, 2, {
          type: "operation.event",
          event: {
            type: "run.background_waiting",
            observed_at_unix_ms: 1000,
            tools: [
              {
                call_id: "call-bg-1",
                tool_name: "schedule",
                started_at_unix_ms: 1000,
              },
            ],
          },
        }),
      );

      const modelLease = await gateway.acquireModelCall(
        { computerId: "runner-local", runtimeType: "codex" },
        { kind: "approval", priority: 0, key: "review" },
        new AbortController().signal,
      );
      const run2Promise = gateway.startOperation({
        ...runTarget(),
        ...readyContextScope("second"),
        runKind: "chat",
      });
      void run2Promise.catch(() => undefined);
      await vi.advanceTimersByTimeAsync(INTERACTIVE_STALL_MS + 1);

      const stalls = output.mock.calls
        .map(([line]) => JSON.parse(String(line)))
        .filter((entry) => entry.event === "model_queue.interactive_waiting");
      expect(stalls).toHaveLength(1);
      expect(stalls[0]).toMatchObject({
        holders: [
          expect.objectContaining({
            operation_id: start1.operation_id,
            phase: "waiting_background",
            background_tools: [
              {
                call_id: "call-bg-1",
                tool_name: "schedule",
                started_at_unix_ms: 1000,
              },
            ],
          }),
        ],
      });

      await connection.receive(
        event(start1, 3, {
          type: "operation.completed",
          result: {
            type: "run",
            final_response: "done-1",
            session: { thread_id: "thread-1" },
          },
        }),
      );
      await expect(run1.result).resolves.toMatchObject({ type: "run" });
      modelLease.release({ outcome: "completed" });
      const run2 = await run2Promise;
      const start2 = peer.sent
        .filter(
          (command): command is OperationStart =>
            command.type === "operation.start",
        )
        .at(-1)!;
      await connection.receive(
        event(start2, 1, {
          type: "operation.accepted",
          command_id: start2.command_id,
          runner_pid: 101,
        }),
      );
      await connection.receive(
        event(start2, 2, {
          type: "operation.completed",
          result: {
            type: "run",
            final_response: "done-2",
            session: { thread_id: "thread-2" },
          },
        }),
      );
      await expect(run2.result).resolves.toMatchObject({ type: "run" });
    } finally {
      setAgentLogOptions();
      vi.unstubAllEnvs();
      output.mockRestore();
      vi.useRealTimers();
      connection.disconnect();
    }
  });

  it("logs outcome yielded for scheduler_yield and operation.cancelled for user cancellation on model_queue.finished", async () => {
    vi.stubEnv("AGENT_LOG_LEVEL", "info");
    setAgentLogOptions({ format: "json" });
    const output = vi.spyOn(console, "log").mockImplementation(() => undefined);
    const gateway = createTestRunnerGateway({
      createId: sequenceIds(),
      operationCancelTimeoutMs: 50,
    });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(
      gateway,
      peer,
      {
        ...hello([], 1),
        runtimes: ["pi"],
        runtime_diagnostics: runtimeDiagnostics({
          link: "api",
          ready: ["pi"],
        }),
      },
      { ...defaultAgentPlacement(), runtime: { type: "pi" } },
    );
    try {
      const target = runTarget();
      const piTarget = {
        ...target,
        request: { ...target.request, runtime: { type: "pi" as const } },
      };

      // 1. Accepted scheduler_yield retires lease with outcome: "yielded".
      const yieldedTask = await gateway.startOperation({
        ...piTarget,
        runKind: "task",
      });
      const taskStart = peer.sent.find(
        (command): command is OperationStart =>
          command.type === "operation.start",
      )!;
      const chatPromise = gateway.startOperation({
        ...piTarget,
        ...readyContextScope("chat"),
        runKind: "chat",
      });
      await connection.receive(
        event(taskStart, 1, {
          type: "operation.accepted",
          command_id: taskStart.command_id,
          runner_pid: 100,
        }),
      );
      await connection.receive(
        event(taskStart, 2, {
          type: "operation.event",
          event: {
            type: "run.started",
            turn_id: "turn-task",
            session: { threadId: "pi-session-1", canYield: true },
          },
        }),
      );
      await connection.receive(
        event(taskStart, 3, {
          type: "operation.event",
          event: { type: "status.changed", status: "working" },
        }),
      );
      await vi.waitFor(() =>
        expect(
          peer.sent.find((command) => command.type === "cancel"),
        ).toMatchObject({
          operation_id: taskStart.operation_id,
          reason: "scheduler_yield",
        }),
      );
      const yieldedRejection = expect(yieldedTask.result).rejects.toMatchObject(
        {
          session: {
            provider: "pi",
            sessionId: "pi-session-1",
            lingerMaterialized: true,
          },
        },
      );
      await connection.receive(
        event(taskStart, 4, {
          type: "operation.cancelled",
          reason: "scheduler_yield",
        }),
      );
      await yieldedRejection;

      // 2. Genuine user cancellation retires lease with outcome: "operation.cancelled".
      const chatRun = await chatPromise;
      const chatStart = peer.sent
        .filter(
          (command): command is OperationStart =>
            command.type === "operation.start",
        )
        .at(-1)!;
      await connection.receive(
        event(chatStart, 1, {
          type: "operation.accepted",
          command_id: chatStart.command_id,
          runner_pid: 101,
        }),
      );
      const cancelPromise = chatRun.cancel("user_stop");
      const chatRejection = expect(chatRun.result).rejects.toMatchObject({
        code: "cancelled",
        message: "user_stop",
      });
      await connection.receive(
        event(chatStart, 2, {
          type: "operation.cancelled",
          reason: "user_stop",
        }),
      );
      await cancelPromise;
      await chatRejection;

      const finishedLogs = output.mock.calls
        .map(([line]) => JSON.parse(String(line)))
        .filter((entry) => entry.event === "model_queue.finished");
      expect(finishedLogs).toContainEqual(
        expect.objectContaining({
          event: "model_queue.finished",
          kind: "task",
          outcome: "yielded",
        }),
      );
      expect(finishedLogs).toContainEqual(
        expect.objectContaining({
          event: "model_queue.finished",
          kind: "chat",
          outcome: "operation.cancelled",
        }),
      );
    } finally {
      setAgentLogOptions();
      vi.unstubAllEnvs();
      output.mockRestore();
      connection.disconnect();
    }
  });

  it("clears no_native_work on status.changed working for Pi, while keeping Claude blocked until real model output", async () => {
    // Pi: status.changed: working clears yieldBlocker and triggers yield immediately.
    const piGateway = createTestRunnerGateway({
      createId: sequenceIds(),
      operationCancelTimeoutMs: 10,
    });
    const piPeer = new RecordingPeer();
    const piConnection = await acceptReadyConnection(
      piGateway,
      piPeer,
      {
        ...hello([], 1),
        runtimes: ["pi"],
        runtime_diagnostics: runtimeDiagnostics({
          link: "api",
          ready: ["pi"],
        }),
      },
      { ...defaultAgentPlacement(), runtime: { type: "pi" } },
    );
    try {
      const target = runTarget();
      const piTask = await piGateway.startOperation({
        ...target,
        request: { ...target.request, runtime: { type: "pi" } },
        runKind: "task",
      });
      void piTask.result.catch(() => undefined);
      const piStart = piPeer.sent.find(
        (command): command is OperationStart =>
          command.type === "operation.start",
      )!;
      const piChat = piGateway.startOperation({
        ...target,
        ...readyContextScope("chat"),
        request: { ...target.request, runtime: { type: "pi" } },
        runKind: "chat",
      });
      piChat.then(
        (interactive) => interactive.result.catch(() => undefined),
        () => undefined,
      );
      await piConnection.receive(
        event(piStart, 1, {
          type: "operation.accepted",
          command_id: piStart.command_id,
          runner_pid: 100,
        }),
      );
      await piConnection.receive(
        event(piStart, 2, {
          type: "operation.event",
          event: {
            type: "run.started",
            turn_id: "turn-pi",
            session: { threadId: "pi-session", canYield: true },
          },
        }),
      );
      expect(await settlesWithin(piChat, 10)).toBe(false);
      expect(piPeer.sent.some((command) => command.type === "cancel")).toBe(
        false,
      );
      await piConnection.receive(
        event(piStart, 3, {
          type: "operation.event",
          event: { type: "status.changed", status: "working" },
        }),
      );
      await vi.waitFor(() =>
        expect(
          piPeer.sent.find((command) => command.type === "cancel"),
        ).toMatchObject({
          operation_id: piStart.operation_id,
          reason: "scheduler_yield",
        }),
      );
    } finally {
      piConnection.disconnect();
    }

    // Claude: status.changed: working keeps no_native_work until real model output arrives.
    const claudeGateway = createTestRunnerGateway({
      createId: sequenceIds(),
      operationCancelTimeoutMs: 10,
    });
    const claudePeer = new RecordingPeer();
    const claudeConnection = await acceptReadyConnection(
      claudeGateway,
      claudePeer,
      {
        ...hello([], 1),
        runtimes: ["claude"],
        runtime_diagnostics: runtimeDiagnostics({
          link: "api",
          ready: ["claude"],
        }),
      },
      { ...defaultAgentPlacement(), runtime: { type: "claude" } },
    );
    try {
      const target = runTarget();
      const claudeTask = await claudeGateway.startOperation({
        ...target,
        request: { ...target.request, runtime: { type: "claude" } },
        runKind: "task",
      });
      void claudeTask.result.catch(() => undefined);
      const claudeStart = claudePeer.sent.find(
        (command): command is OperationStart =>
          command.type === "operation.start",
      )!;
      const claudeChat = claudeGateway.startOperation({
        ...target,
        ...readyContextScope("chat"),
        request: { ...target.request, runtime: { type: "claude" } },
        runKind: "chat",
      });
      claudeChat.then(
        (interactive) => interactive.result.catch(() => undefined),
        () => undefined,
      );
      await claudeConnection.receive(
        event(claudeStart, 1, {
          type: "operation.accepted",
          command_id: claudeStart.command_id,
          runner_pid: 100,
        }),
      );
      await claudeConnection.receive(
        event(claudeStart, 2, {
          type: "operation.event",
          event: {
            type: "run.started",
            turn_id: "turn-claude",
            session: { threadId: "claude-session", canYield: true },
          },
        }),
      );
      await claudeConnection.receive(
        event(claudeStart, 3, {
          type: "operation.event",
          event: { type: "status.changed", status: "working" },
        }),
      );
      // Claude must stay blocked by no_native_work after status.changed: working.
      expect(await settlesWithin(claudeChat, 10)).toBe(false);
      expect(claudePeer.sent.some((command) => command.type === "cancel")).toBe(
        false,
      );
      await claudeConnection.receive(
        event(claudeStart, 4, {
          type: "operation.event",
          event: { type: "status.changed", status: "thinking" },
        }),
      );
      await vi.waitFor(() =>
        expect(
          claudePeer.sent.find((command) => command.type === "cancel"),
        ).toMatchObject({
          operation_id: claudeStart.operation_id,
          reason: "scheduler_yield",
        }),
      );
    } finally {
      claudeConnection.disconnect();
    }
  });
});

describe("background model slots", () => {
  const apiHello = () => ({
    ...hello([], null),
    runtime_diagnostics: runtimeDiagnostics({ link: "api" }),
  });

  async function acceptRun(
    connection: RunnerGatewayConnection,
    peer: RecordingPeer,
    operationId: string,
  ): Promise<OperationStart> {
    const start = peer.sent.find(
      (command): command is OperationStart =>
        command.type === "operation.start" &&
        command.operation_id === operationId,
    );
    if (!start) throw new Error("Expected operation.start");
    await connection.receive(
      event(start, 1, {
        type: "operation.accepted",
        command_id: start.command_id,
        runner_pid: 100,
      }),
    );
    await connection.receive(
      event(start, 2, {
        type: "operation.event",
        event: {
          type: "run.started",
          turn_id: operationId,
          session: { threadId: operationId, canYield: true },
        },
      }),
    );
    return start;
  }

  function waitInBackground(
    connection: RunnerGatewayConnection,
    start: OperationStart,
    seq: number,
  ) {
    return connection.receive(
      event(start, seq, {
        type: "operation.event",
        event: {
          type: "run.background_waiting",
          observed_at_unix_ms: 1000,
          tools: [
            {
              call_id: "call-1",
              tool_name: "schedule",
              started_at_unix_ms: 1000,
            },
          ],
        },
      }),
    );
  }

  function resumeFromBackground(
    connection: RunnerGatewayConnection,
    start: OperationStart,
    seq: number,
  ) {
    return connection.receive(
      event(start, seq, {
        type: "operation.event",
        event: {
          type: "run.background_resumed",
          observed_at_unix_ms: 1100,
          trigger: "user_input",
        },
      }),
    );
  }

  function completeRun(
    connection: RunnerGatewayConnection,
    start: OperationStart,
    seq: number,
  ) {
    return connection.receive(
      event(start, seq, {
        type: "operation.completed",
        result: { type: "run", final_response: "done", session: {} },
      }),
    );
  }

  it("retries retained Runs in priority order before waking new work at reconnect", async () => {
    const gateway = createTestRunnerGateway({ createId: sequenceIds() });
    const initialPeer = new RecordingPeer();
    let connection = await acceptReadyConnection(
      gateway,
      initialPeer,
      apiHello(),
    );
    const stop = new AbortController();
    try {
      const low = await gateway.startOperation({
        ...runTarget(),
        runKind: "task",
      });
      const lowStart = await acceptRun(
        connection,
        initialPeer,
        low.operationId,
      );
      await waitInBackground(connection, lowStart, 3);
      const high = await gateway.startOperation({
        ...runTarget(),
        ...readyContextScope("high"),
      });
      const highStart = await acceptRun(
        connection,
        initialPeer,
        high.operationId,
      );
      await waitInBackground(connection, highStart, 3);
      const holder = await gateway.startOperation({
        ...runTarget(),
        ...readyContextScope("holder"),
      });
      const holderStart = await acceptRun(
        connection,
        initialPeer,
        holder.operationId,
      );
      await resumeFromBackground(connection, lowStart, 4);
      await resumeFromBackground(connection, highStart, 4);
      connection.disconnect();

      const reconciledSent = deferred<void>();
      const finishSend = deferred<void>();
      const recoveryPeer = new (class extends RecordingPeer {
        override async send(envelope: AgentToDaemonEnvelope): Promise<void> {
          await super.send(envelope);
          if (envelope.type === "runner.reconciled") {
            reconciledSent.resolve();
            await finishSend.promise;
          }
        }
      })();
      const freshQueueWait = vi.fn();
      const fresh = gateway
        .awaitLocalComputerReconnect("runner-local", stop.signal)
        .then(() =>
          gateway.startOperation({
            ...runTarget(),
            ...readyContextScope("fresh"),
            priority: new RunPriority(0),
            signal: stop.signal,
            onQueueWait: freshQueueWait,
          }),
        );
      void fresh.catch(() => undefined);
      connection = await gateway.acceptConnection(
        authenticatedPrincipal(),
        apiHello(),
        recoveryPeer,
      );
      // The holder's terminal replay opens a single slot before the runner is ready.
      await completeRun(connection, holderStart, 3);
      await holder.result;

      const reconciling = acknowledgeEnsuredAgent(
        connection,
        recoveryPeer,
        true,
      );
      try {
        await reconciledSent.promise;
        await new Promise((resolve) => setImmediate(resolve));
        expect(freshQueueWait.mock.calls).toEqual([[1]]);

        // If the first retained Run took the slot, its terminal would admit
        // the new, higher-priority caller while the other retained Run waits.
        await completeRun(connection, lowStart, 5);
        await low.result;
        expect(freshQueueWait.mock.calls).toEqual([[1]]);
      } finally {
        finishSend.resolve();
        await reconciling;
      }

      await completeRun(connection, highStart, 5);
      await high.result;
      const freshRun = await fresh;
      const freshStart = await acceptRun(
        connection,
        recoveryPeer,
        freshRun.operationId,
      );
      await completeRun(connection, freshStart, 3);
      await freshRun.result;
    } finally {
      stop.abort();
      connection.disconnect();
    }
  });

  it.each(["waiting in background", "waiting to resume"] as const)(
    "yields the slot holder while an earlier task is %s",
    async (state) => {
      const gateway = createTestRunnerGateway({ createId: sequenceIds() });
      const peer = new RecordingPeer();
      const connection = await acceptReadyConnection(gateway, peer, apiHello());
      const stop = new AbortController();
      const startTask = async (name: string) => {
        const operation = await gateway.startOperation({
          ...runTarget(),
          ...readyContextScope(name),
          runKind: "task",
        });
        const start = await acceptRun(connection, peer, operation.operationId);
        await connection.receive(
          event(start, 3, {
            type: "operation.event",
            event: {
              type: "tool.called",
              call_id: name,
              tool_name: "read",
              input: {},
            },
          }),
        );
        return { operation, start };
      };
      try {
        const first = await startTask("first");
        await waitInBackground(connection, first.start, 4);
        const second = await startTask("second");
        if (state === "waiting to resume") {
          await resumeFromBackground(connection, first.start, 5);
        }
        const queued = deferred<number>();
        const chat = gateway.startOperation({
          ...runTarget(),
          ...readyContextScope("chat"),
          signal: stop.signal,
          onQueueWait: queued.resolve,
        });
        void chat.catch(() => undefined);
        expect(await queued.promise).toBe(1);
        expect(
          peer.sent.filter((command) => command.type === "cancel"),
        ).toMatchObject([
          {
            operation_id: second.operation.operationId,
            reason: "scheduler_yield",
          },
        ]);

        const yielded = expect(second.operation.result).rejects.toMatchObject({
          session: { threadId: second.operation.operationId },
        });
        await connection.receive(
          event(second.start, 4, {
            type: "operation.cancelled",
            reason: "scheduler_yield",
          }),
        );
        await yielded;
        const chatRun = await chat;
        const chatStart = await acceptRun(
          connection,
          peer,
          chatRun.operationId,
        );
        await completeRun(
          connection,
          first.start,
          state === "waiting to resume" ? 6 : 5,
        );
        await completeRun(connection, chatStart, 3);
        await Promise.all([first.operation.result, chatRun.result]);
      } finally {
        stop.abort();
        connection.disconnect();
      }
    },
  );
});

describe("Pi tool execution model slot release", () => {
  const piSingleSlotHello = () => ({
    ...hello([], null),
    runtimes: ["pi" as const],
    runtime_diagnostics: runtimeDiagnostics({ link: "api", ready: ["pi"] }),
  });

  const piMultiSlotHello = (concurrency = 2) => {
    const diagnostics = runtimeDiagnostics({ link: "api", ready: ["pi"] });
    const withSlots = diagnostics.map((diag) =>
      diag.type === "pi"
        ? {
            ...diag,
            models: [
              {
                id: "localmodels-byok/qwen4",
                label: "Qwen4",
                allowed_reasoning_effort: ["none", "low", "high"],
                is_default: true,
                link: "api" as const,
                concurrency,
              },
            ],
          }
        : diag,
    ) as typeof diagnostics;
    return {
      ...hello([], null),
      runtimes: ["pi" as const],
      runtime_diagnostics: withSlots,
    };
  };

  const piRunTarget = (room: string, model?: string) => {
    const base = runTarget();
    return {
      ...base,
      ...readyContextScope(room),
      request: {
        ...base.request,
        runtime: { type: "pi" as const, ...(model ? { model } : {}) },
      },
    };
  };

  async function acceptPiRun(
    connection: RunnerGatewayConnection,
    peer: RecordingPeer,
    operationId: string,
  ): Promise<OperationStart> {
    const start = peer.sent.find(
      (command): command is OperationStart =>
        command.type === "operation.start" &&
        command.operation_id === operationId,
    );
    if (!start) throw new Error("Expected operation.start");
    await connection.receive(
      event(start, 1, {
        type: "operation.accepted",
        command_id: start.command_id,
        runner_pid: 100,
      }),
    );
    await connection.receive(
      event(start, 2, {
        type: "operation.event",
        event: {
          type: "run.started",
          turn_id: operationId,
          session: { threadId: operationId, canYield: true },
        },
      }),
    );
    return start;
  }

  it("does NOT suspend Pi tool leases on single-slot endpoints (16 GiB overshoot guard)", async () => {
    const gateway = createTestRunnerGateway({ createId: sequenceIds() });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(
      gateway,
      peer,
      piSingleSlotHello(),
      {
        ...defaultAgentPlacement(),
        runtime: { type: "pi" },
      },
    );
    try {
      const roomA = await gateway.startOperation(piRunTarget("room-single-a"));
      const startA = await acceptPiRun(connection, peer, roomA.operationId);

      const roomBPromise = gateway.startOperation(piRunTarget("room-single-b"));
      expect(await settlesWithin(roomBPromise, 15)).toBe(false);

      // Single-slot endpoint must NOT release GPU during short tool execution.
      await connection.receive(
        event(startA, 3, {
          type: "operation.event",
          event: {
            type: "tool.called",
            call_id: "call-single",
            tool_name: "bash",
            input: {},
          },
        }),
      );
      expect(await settlesWithin(roomBPromise, 20)).toBe(false);

      await connection.receive(
        event(startA, 4, {
          type: "operation.completed",
          result: { type: "run", final_response: "A done", session: {} },
        }),
      );
      await expect(roomA.result).resolves.toMatchObject({
        final_response: "A done",
      });
      const roomB = await roomBPromise;
      const startB = await acceptPiRun(connection, peer, roomB.operationId);
      await connection.receive(
        event(startB, 3, {
          type: "operation.completed",
          result: { type: "run", final_response: "B done", session: {} },
        }),
      );
      await expect(roomB.result).resolves.toMatchObject({
        final_response: "B done",
      });
    } finally {
      connection.disconnect();
    }
  });

  it("lets waiting Room C proceed immediately on a multi-slot Pi endpoint while Room A runs parallel tools", async () => {
    const gateway = createTestRunnerGateway({ createId: sequenceIds() });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(
      gateway,
      peer,
      piMultiSlotHello(2),
      {
        ...defaultAgentPlacement(),
        runtime: { type: "pi", model: "localmodels-byok/qwen4" },
      },
    );
    const model = "localmodels-byok/qwen4";
    try {
      // Fill both GPU slots with Room A and Room B.
      const roomA = await gateway.startOperation(piRunTarget("room-a", model));
      const startA = await acceptPiRun(connection, peer, roomA.operationId);
      const roomB = await gateway.startOperation(piRunTarget("room-b", model));
      const startB = await acceptPiRun(connection, peer, roomB.operationId);

      // Room C queues behind the 2 active GPU runs.
      const roomCPromise = gateway.startOperation(piRunTarget("room-c", model));
      expect(await settlesWithin(roomCPromise, 15)).toBe(false);

      // Room A enters parallel tool execution (call-1 and call-2) -> suspends its GPU slot immediately!
      await connection.receive(
        event(startA, 3, {
          type: "operation.event",
          event: {
            type: "tool.called",
            call_id: "call-1",
            tool_name: "bash",
            input: { command: "sleep 1" },
          },
        }),
      );
      // Duplicate seq replay of tool.called must be idempotent.
      await connection.receive(
        event(startA, 3, {
          type: "operation.event",
          event: {
            type: "tool.called",
            call_id: "call-1",
            tool_name: "bash",
            input: { command: "sleep 1" },
          },
        }),
      );
      await connection.receive(
        event(startA, 4, {
          type: "operation.event",
          event: {
            type: "tool.called",
            call_id: "call-2",
            tool_name: "read",
            input: {},
          },
        }),
      );

      // Room C immediately receives the freed GPU slot while Room A runs tools!
      const roomC = await roomCPromise;
      const startC = await acceptPiRun(connection, peer, roomC.operationId);

      // Finishing only call-1 keeps Room A suspended while call-2 is still active.
      await connection.receive(
        event(startA, 5, {
          type: "operation.event",
          event: {
            type: "tool.returned",
            call_id: "call-1",
            tool_name: "bash",
            output: "ok",
            is_error: false,
          },
        }),
      );

      // Room C completes; Room D can STILL enter because call-2 has not finished yet!
      await connection.receive(
        event(startC, 3, {
          type: "operation.completed",
          result: { type: "run", final_response: "C done", session: {} },
        }),
      );
      await expect(roomC.result).resolves.toMatchObject({
        final_response: "C done",
      });

      const roomD = await gateway.startOperation(piRunTarget("room-d", model));
      const startD = await acceptPiRun(connection, peer, roomD.operationId);

      // Once call-2 finishes (or status.changed: working arrives), Room A requests resume.
      await connection.receive(
        event(startA, 6, {
          type: "operation.event",
          event: {
            type: "tool.returned",
            call_id: "call-2",
            tool_name: "read",
            output: "data",
            is_error: false,
          },
        }),
      );

      // Complete Room D, Room B, and Room A cleanly with zero slot leaks.
      await connection.receive(
        event(startD, 3, {
          type: "operation.completed",
          result: { type: "run", final_response: "D done", session: {} },
        }),
      );
      await expect(roomD.result).resolves.toMatchObject({
        final_response: "D done",
      });
      await connection.receive(
        event(startA, 7, {
          type: "operation.completed",
          result: { type: "run", final_response: "A done", session: {} },
        }),
      );
      await expect(roomA.result).resolves.toMatchObject({
        final_response: "A done",
      });
      await connection.receive(
        event(startB, 3, {
          type: "operation.completed",
          result: { type: "run", final_response: "B done", session: {} },
        }),
      );
      await expect(roomB.result).resolves.toMatchObject({
        final_response: "B done",
      });

      // Both slots remain healthy for fresh Rooms E and F.
      const [roomE, roomF] = await Promise.all([
        gateway.startOperation(piRunTarget("room-e", model)),
        gateway.startOperation(piRunTarget("room-f", model)),
      ]);
      const startE = await acceptPiRun(connection, peer, roomE.operationId);
      const startF = await acceptPiRun(connection, peer, roomF.operationId);
      await connection.receive(
        event(startE, 3, {
          type: "operation.completed",
          result: { type: "run", final_response: "E done", session: {} },
        }),
      );
      await connection.receive(
        event(startF, 3, {
          type: "operation.completed",
          result: { type: "run", final_response: "F done", session: {} },
        }),
      );
      await expect(roomE.result).resolves.toMatchObject({
        final_response: "E done",
      });
      await expect(roomF.result).resolves.toMatchObject({
        final_response: "F done",
      });
    } finally {
      connection.disconnect();
    }
  });

  it("clears stuck active tool state on status.changed: working and releases suspended leases cleanly on cancel", async () => {
    const gateway = createTestRunnerGateway({ createId: sequenceIds() });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(
      gateway,
      peer,
      piMultiSlotHello(2),
      {
        ...defaultAgentPlacement(),
        runtime: { type: "pi", model: "localmodels-byok/qwen4" },
      },
    );
    const model = "localmodels-byok/qwen4";
    try {
      const roomA = await gateway.startOperation(
        piRunTarget("room-working-a", model),
      );
      const startA = await acceptPiRun(connection, peer, roomA.operationId);
      const roomB = await gateway.startOperation(
        piRunTarget("room-working-b", model),
      );
      const startB = await acceptPiRun(connection, peer, roomB.operationId);

      // Room A enters tool execution (suspends), then emits status.changed: working without tool.returned.
      await connection.receive(
        event(startA, 3, {
          type: "operation.event",
          event: {
            type: "tool.called",
            call_id: "call-dropped-end",
            tool_name: "bash",
            input: {},
          },
        }),
      );
      await connection.receive(
        event(startA, 4, {
          type: "operation.event",
          event: {
            type: "status.changed",
            status: "working",
          },
        }),
      );
      // Room A resumed its slot on status.changed: working, so both slots are held and Room C queues.
      const roomCPromise = gateway.startOperation(
        piRunTarget("room-working-c", model),
      );
      expect(await settlesWithin(roomCPromise, 15)).toBe(false);

      // Re-suspend Room A and cancel while suspended: slot frees immediately for Room C.
      await connection.receive(
        event(startA, 5, {
          type: "operation.event",
          event: {
            type: "tool.called",
            call_id: "call-cancel",
            tool_name: "bash",
            input: {},
          },
        }),
      );
      const roomC = await roomCPromise;
      const startC = await acceptPiRun(connection, peer, roomC.operationId);
      const cancelled = expect(roomA.result).rejects.toBeDefined();
      await connection.receive(
        event(startA, 6, {
          type: "operation.cancelled",
          reason: "user_cancelled",
        }),
      );
      await cancelled;

      await connection.receive(
        event(startB, 3, {
          type: "operation.completed",
          result: { type: "run", final_response: "B ok", session: {} },
        }),
      );
      await connection.receive(
        event(startC, 3, {
          type: "operation.completed",
          result: { type: "run", final_response: "C ok", session: {} },
        }),
      );
      await Promise.all([roomB.result, roomC.result]);
    } finally {
      connection.disconnect();
    }
  });

  it("does not borrow a suspended Pi tool lease when other Rooms hold every GPU slot", async () => {
    const gateway = createTestRunnerGateway({ createId: sequenceIds() });
    const peer = new RecordingPeer();
    const connection = await acceptReadyConnection(
      gateway,
      peer,
      piMultiSlotHello(2),
      {
        ...defaultAgentPlacement(),
        runtime: { type: "pi", model: "localmodels-byok/qwen4" },
      },
    );
    const model = "localmodels-byok/qwen4";
    try {
      const roomA = await gateway.startOperation(
        piRunTarget("room-a-borrow", model),
      );
      const startA = await acceptPiRun(connection, peer, roomA.operationId);
      const roomB = await gateway.startOperation(
        piRunTarget("room-b-borrow", model),
      );
      const startB = await acceptPiRun(connection, peer, roomB.operationId);
      await connection.receive(
        event(startA, 3, {
          type: "operation.event",
          event: {
            type: "tool.called",
            call_id: "call-approval",
            tool_name: "bash",
            input: {},
          },
        }),
      );
      // Room C takes the GPU slot freed by Room A (both 2 slots are now held by B and C).
      const roomC = await gateway.startOperation(
        piRunTarget("room-c-borrow", model),
      );
      const startC = await acceptPiRun(connection, peer, roomC.operationId);

      // Approval model call referencing suspended Room A must NOT bypass B & C.
      const approval = gateway.invokeModel("runner-local", {
        tenantId: "tenant-acme",
        ownerActorId: "actor-alice",
        agentId: "agent-reviewer",
        runtimeType: "pi",
        model,
        mode: "text",
        reasoningEffort: "low",
        input: "approve?",
        timeoutMs: 5_000,
        queue: {
          priority: 1,
          kind: "approval",
          key: "approval-check",
          runOperationId: roomA.operationId,
        },
        signal: new AbortController().signal,
      });
      expect(await settlesWithin(approval, 15)).toBe(false);
      expect(
        peer.sent.some(
          (frame) => frame.type === "execute" && frame.kind === "model_invoke",
        ),
      ).toBe(false);

      // Completing Room C frees a slot so the approval model call dispatches immediately.
      await connection.receive(
        event(startC, 3, {
          type: "operation.completed",
          result: { type: "run", final_response: "C done", session: {} },
        }),
      );
      await expect(roomC.result).resolves.toMatchObject({
        final_response: "C done",
      });
      await vi.waitFor(() =>
        expect(
          peer.sent.some(
            (frame) =>
              frame.type === "execute" && frame.kind === "model_invoke",
          ),
        ).toBe(true),
      );
      const invokeFrame = peer.sent.find(
        (frame) => frame.type === "execute" && frame.kind === "model_invoke",
      );
      if (
        invokeFrame?.type !== "execute" ||
        invokeFrame.kind !== "model_invoke"
      ) {
        throw new Error("Expected model_invoke");
      }
      await connection.receive({
        type: "executed",
        kind: "model_invoke",
        command_id: invokeFrame.command_id,
        runner_id: invokeFrame.runner_id,
        invoke_id: invokeFrame.invoke_id,
        outcome: "completed",
        text: "approved",
        duration_ms: 5,
      });
      await expect(approval).resolves.toMatchObject({
        outcome: "completed",
        text: "approved",
      });

      await connection.receive(
        event(startB, 3, {
          type: "operation.completed",
          result: { type: "run", final_response: "B done", session: {} },
        }),
      );
      await connection.receive(
        event(startA, 4, {
          type: "operation.completed",
          result: { type: "run", final_response: "A done", session: {} },
        }),
      );
      await Promise.all([roomB.result, roomA.result]);
    } finally {
      connection.disconnect();
    }
  });

  it.each([
    { daemonVersion: "0.79.0", preserveMarker: false },
    { daemonVersion: "0.80.0", preserveMarker: true },
    { daemonVersion: "dev", preserveMarker: true },
  ])(
    "gates STATIC_PREFIX_SHARED_SLOT_MARKER in operation.start session_options by Computer version ($daemonVersion)",
    async ({ daemonVersion, preserveMarker }) => {
      const gateway = createTestRunnerGateway({
        heartbeatIntervalMs: 1_000,
        createId: sequenceIds(),
      });
      const peer = new RecordingPeer();
      const connection = await acceptReadyConnection(
        gateway,
        peer,
        { ...contextHello(), daemon_version: daemonVersion },
        defaultAgentPlacement({ workspaceGrantId: "grant-owner" }),
      );
      try {
        const context = localContextViewIdentity();
        const baseInstructions = [
          "<execution-responsibility>\nCarry work through verification.\n</execution-responsibility>",
          STATIC_PREFIX_SHARED_SLOT_MARKER,
          "Static base rules",
          STATIC_PREFIX_END_MARKER,
          "Dynamic base tail",
        ].join("\n\n");
        const developerInstructions = [
          STATIC_PREFIX_SHARED_SLOT_MARKER,
          "Static developer rules",
          STATIC_PREFIX_END_MARKER,
          "Dynamic developer tail",
        ].join("\n\n");
        const baseTarget = contextRunTarget(context);
        const sessionOptions = {
          thread_name: "Reviewer",
          base_instructions: baseInstructions,
          developer_instructions: developerInstructions,
        };
        const operation = await gateway.startOperation({
          ...baseTarget,
          request: {
            ...baseTarget.request,
            session_options: sessionOptions,
          },
        });
        const start = peer.sent.find(
          (command) => command.type === "operation.start",
        );
        if (start?.type !== "operation.start") {
          throw new Error("Expected operation.start");
        }
        // Caller-owned session_options are never mutated in place.
        expect(sessionOptions.base_instructions).toBe(baseInstructions);
        expect(sessionOptions.developer_instructions).toBe(
          developerInstructions,
        );
        if (preserveMarker) {
          expect(start.request.session_options.base_instructions).toBe(
            baseInstructions,
          );
          expect(start.request.session_options.developer_instructions).toBe(
            developerInstructions,
          );
        } else {
          expect(start.request.session_options.base_instructions).toBe(
            [
              "<execution-responsibility>\nCarry work through verification.\n</execution-responsibility>",
              "Static base rules",
              STATIC_PREFIX_END_MARKER,
              "Dynamic base tail",
            ].join("\n\n"),
          );
          expect(start.request.session_options.developer_instructions).toBe(
            [
              "Static developer rules",
              STATIC_PREFIX_END_MARKER,
              "Dynamic developer tail",
            ].join("\n\n"),
          );
        }
        await connection.receive(
          event(start, 1, {
            type: "operation.accepted",
            command_id: start.command_id,
            runner_pid: 100,
          }),
        );
        await connection.receive(
          event(start, 2, {
            type: "operation.completed",
            result: {
              type: "run",
              final_response: "done",
              session: { thread_id: "thread-1" },
            },
          }),
        );
        await operation.result;
      } finally {
        connection.disconnect();
      }
    },
  );
});
