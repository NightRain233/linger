import { mkdtemp, rm } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { describe, expect, it, vi } from "vitest";
import {
  allowsPresencePreparation,
  createAgentManagerApplication,
  createSessionRevisionTracker,
  supportsRoomContextPreparation,
} from "../../../src/agent/executor/application.js";
import { createContextViewSessions } from "../../../src/agent/executor/activation.js";
import { ContextExecutor } from "../../../src/agent/executor/context-executor.js";
import { encodeExecutionContextRef } from "../../../src/agent/executor/context-ref.js";
import { createAgentContextHost } from "../../../src/agent/executor/workspace.js";
import type { LocalRuntimeSettings } from "../../../src/agent/runtime-settings.js";
import { createInMemoryTeamHubRuntimeState } from "../test-support/teamhub-runtime-state-client.js";

describe("Room preparation Runtime eligibility", () => {
  const local: LocalRuntimeSettings = {
    type: "local",
    placement: {
      type: "local",
      computerId: "computer-ready",
      tenantId: "tenant-1",
      ownerActorId: "owner-1",
      runtimeType: "codex",
      workspaceGrantId: "grant-1",
      assignmentRevision: 1,
    },
  };

  it("prepares Local Codex only when its connected daemon guarantees durable empty sessions", () => {
    expect(supportsRoomContextPreparation(local)).toBe(false);
    expect(supportsRoomContextPreparation(local, {})).toBe(false);
    const supportsDurableCodexSession = vi.fn(() => false);
    expect(
      supportsRoomContextPreparation(local, { supportsDurableCodexSession }),
    ).toBe(false);
    supportsDurableCodexSession.mockReturnValue(true);
    expect(
      supportsRoomContextPreparation(local, { supportsDurableCodexSession }),
    ).toBe(true);
    expect(supportsDurableCodexSession).toHaveBeenLastCalledWith(
      "computer-ready",
    );
    expect(
      supportsRoomContextPreparation(
        { ...local, placement: { ...local.placement, runtimeType: "claude" } },
        { supportsDurableCodexSession },
      ),
    ).toBe(false);
  });

  it("allows presence activation only for Meta Contexts on an execution-ready Computer", () => {
    const meta = {
      kind: "meta",
      agentId: "agent-1",
      roomId: "room-1",
    } as const;
    const claude = {
      ...local,
      placement: { ...local.placement, runtimeType: "claude" as const },
    };
    const isLocalComputerExecutionReady = vi.fn(() => true);
    const gateway = { isLocalComputerExecutionReady };

    expect(
      allowsPresencePreparation({ ref: meta, runtime: claude }, gateway),
    ).toBe(true);
    expect(isLocalComputerExecutionReady).toHaveBeenLastCalledWith(
      "computer-ready",
    );
    // A non-Meta Context is never pre-activated.
    expect(
      allowsPresencePreparation(
        {
          ref: { kind: "alter_ego", agentId: "agent-1", taskId: "task-1" },
          runtime: claude,
        },
        gateway,
      ),
    ).toBe(false);
    // Codex defers its thread to the first run.start like every Runtime.
    expect(
      allowsPresencePreparation({ ref: meta, runtime: local }, gateway),
    ).toBe(true);
    // An offline Computer, or a gateway without the readiness check, is never woken.
    isLocalComputerExecutionReady.mockReturnValue(false);
    expect(
      allowsPresencePreparation({ ref: meta, runtime: claude }, gateway),
    ).toBe(false);
    expect(allowsPresencePreparation({ ref: meta, runtime: claude })).toBe(
      false,
    );
  });

  it("tracks session revisions only for Meta Contexts with owner-checked cleanup", () => {
    const tracker = createSessionRevisionTracker();
    const meta = {
      kind: "meta",
      agentId: "agent-1",
      roomId: "room-1",
    } as const;
    const alterEgo = {
      kind: "alter_ego",
      agentId: "agent-1",
      taskId: "task-1",
    } as const;

    const nonMetaBinding = tracker.bindOwner(alterEgo);
    nonMetaBinding.update("9");
    expect(tracker.read(alterEgo)).toBeUndefined();
    nonMetaBinding.release();

    const first = tracker.bindOwner(meta);
    first.update("1");
    expect(tracker.read(meta)).toBe("1");

    // Rebinding the key transfers ownership; closing the older instance must not evict it.
    const second = tracker.bindOwner(meta);
    second.update("2");
    first.release();
    expect(tracker.read(meta)).toBe("2");

    second.release();
    expect(tracker.read(meta)).toBeUndefined();

    const third = tracker.bindOwner(meta);
    third.update("3");
    tracker.clear();
    expect(tracker.read(meta)).toBeUndefined();
  });

  it("handles a cold work wake with one getContext, zero ensureContext, and no ensure_binding activation", async () => {
    const root = await mkdtemp(path.join(os.tmpdir(), "linger-app-cold-wake-"));
    const inMemory = createInMemoryTeamHubRuntimeState();
    inMemory.putConfig({
      agent_id: "agent-1",
      tenant_id: "tenant-1",
      actor_id: "actor-1",
      configuration_revision: "1",
      runtime_configuration_revision: "1",
      content_hash: "app-cold-wake-test",
      permission_review: false,
      agent: {
        name: "Task Agent",
        instructions: "Complete assigned tasks.",
      },
      runtime: {
        type: "local",
        model: "pi-default",
        placement: {
          computer_id: "computer-1",
          tenant_id: "tenant-1",
          owner_actor_id: "owner-1",
          runtime_type: "pi",
          workspace_grant_id: "grant-1",
          assignment_revision: "1",
        },
      },
      resources: {
        skills: [],
        mcp_servers: [],
      },
    });
    const alterEgoRef = {
      kind: "alter_ego",
      agentId: "agent-1",
      taskId: "task-cold-1",
    } as const;
    const alterEgoKey = encodeExecutionContextRef(alterEgoRef);
    await inMemory.client.ensureContext({
      ref: { kind: "alter_ego", agent_id: "agent-1", task_id: "task-cold-1" },
      target_residency: "active",
    });

    let getContextCalls = 0;
    let ensureContextCalls = 0;
    const client = new Proxy(inMemory.client, {
      get(target, property, receiver) {
        if (property === "getContext") {
          return async (contextKey: string) => {
            getContextCalls += 1;
            return target.getContext(contextKey);
          };
        }
        if (property === "ensureContext") {
          return async (body: Parameters<typeof target.ensureContext>[0]) => {
            ensureContextCalls += 1;
            return target.ensureContext(body);
          };
        }
        if (property === "listWaitingContexts") {
          return async () => [alterEgoKey];
        }
        return Reflect.get(target, property, receiver);
      },
    });

    const activationReasons: string[] = [];
    const requestActiveSpy = vi
      .spyOn(ContextExecutor.prototype, "requestActive")
      .mockImplementation(async (reason: string) => {
        activationReasons.push(reason);
      });
    const notifyQueuedInputSpy = vi
      .spyOn(ContextExecutor.prototype, "notifyQueuedInput")
      .mockImplementation(() => undefined);

    const application = createAgentManagerApplication({
      identityResolver: {
        resolveIdentity: async () => ({
          actorId: "actor-1",
          agentType: "general",
          sponsor: { actorId: "owner-1", displayName: "Owner" },
        }),
      },
      stateBackend: { kind: "teamhub", client },
      contextHost: await createAgentContextHost({ rootPath: root }),
      contextViewSessions: createContextViewSessions(),
    });
    try {
      await application.agentManager.restore();

      application.runWakes!.wake(alterEgoKey, "queued");

      await vi.waitFor(async () =>
        expect(
          await application.agentManager.getContextStatus(alterEgoRef),
        ).not.toBeNull(),
      );
      await vi.waitFor(() =>
        expect(notifyQueuedInputSpy).toHaveBeenCalledWith("queued"),
      );
      expect(getContextCalls).toBe(1);
      expect(ensureContextCalls).toBe(0);
      expect(activationReasons).toContain("queued_input");
      expect(activationReasons).not.toContain("ensure_binding");
    } finally {
      requestActiveSpy.mockRestore();
      notifyQueuedInputSpy.mockRestore();
      await application.agentManager.close();
      await application.closeRuntimeHosts();
      await rm(root, { recursive: true, force: true });
    }
  });

  it("materializes an already-held alter_ego Context on work wake recovery without extra network reads", async () => {
    const root = await mkdtemp(path.join(os.tmpdir(), "linger-app-wake-"));
    const inMemory = createInMemoryTeamHubRuntimeState();
    inMemory.putConfig({
      agent_id: "agent-1",
      tenant_id: "tenant-1",
      actor_id: "actor-1",
      configuration_revision: "1",
      runtime_configuration_revision: "1",
      content_hash: "app-wake-test",
      permission_review: false,
      agent: {
        name: "Task Agent",
        instructions: "Complete assigned tasks.",
      },
      runtime: {
        type: "local",
        model: "pi-default",
        placement: {
          computer_id: "computer-1",
          tenant_id: "tenant-1",
          owner_actor_id: "owner-1",
          runtime_type: "pi",
          workspace_grant_id: "grant-1",
          assignment_revision: "1",
        },
      },
      resources: {
        skills: [],
        mcp_servers: [],
      },
    });
    const alterEgoRef = {
      kind: "alter_ego",
      agentId: "agent-1",
      taskId: "task-1",
    } as const;
    const alterEgoKey = encodeExecutionContextRef(alterEgoRef);
    await inMemory.client.ensureContext({
      ref: { kind: "alter_ego", agent_id: "agent-1", task_id: "task-1" },
      target_residency: "active",
    });

    let failConfigRefresh = false;
    let configCalls = 0;
    let failedConfigRefreshes = 0;
    let getContextCalls = 0;
    let ensureContextCalls = 0;
    const client = new Proxy(inMemory.client, {
      get(target, property, receiver) {
        if (property === "getConfig") {
          return async (agentId: string, revision?: string) => {
            configCalls += 1;
            // Fail refreshes inside #createContext while simulating a
            // transient materialization failure after contextStore holds the key.
            if (failConfigRefresh && configCalls >= 2) {
              failedConfigRefreshes += 1;
              throw new Error("transient config refresh failure");
            }
            return target.getConfig(agentId, revision);
          };
        }
        if (property === "getContext") {
          return async (contextKey: string) => {
            getContextCalls += 1;
            return target.getContext(contextKey);
          };
        }
        if (property === "ensureContext") {
          return async (body: Parameters<typeof target.ensureContext>[0]) => {
            ensureContextCalls += 1;
            return target.ensureContext(body);
          };
        }
        if (property === "listWaitingContexts") {
          return async () => [alterEgoKey];
        }
        return Reflect.get(target, property, receiver);
      },
    });

    const activationReasons: string[] = [];
    const requestActiveSpy = vi
      .spyOn(ContextExecutor.prototype, "requestActive")
      .mockImplementation(async (reason: string) => {
        activationReasons.push(reason);
      });
    const notifyQueuedInputSpy = vi
      .spyOn(ContextExecutor.prototype, "notifyQueuedInput")
      .mockImplementation(() => undefined);

    const application = createAgentManagerApplication({
      identityResolver: {
        resolveIdentity: async () => ({
          actorId: "actor-1",
          agentType: "general",
          sponsor: { actorId: "owner-1", displayName: "Owner" },
        }),
      },
      stateBackend: { kind: "teamhub", client },
      contextHost: await createAgentContextHost({ rootPath: root }),
      contextViewSessions: createContextViewSessions(),
    });
    try {
      await application.agentManager.restore();

      // Initial binding caches the Context as held in contextStore, then fails
      // materialization before any ContextExecutor or wake target exists.
      failConfigRefresh = true;
      await expect(
        application.agentManager.ensureBinding(alterEgoRef),
      ).rejects.toThrow("transient config refresh failure");
      // Drain the background store-sync turn queued by ensure() through the
      // per-Context lifecycle queue while config refreshes still fail, so no
      // stale materialization attempt can run after config reads recover.
      await expect(
        application.agentManager.resumeContext(alterEgoRef),
      ).rejects.toThrow("transient config refresh failure");
      expect(failedConfigRefreshes).toBeGreaterThanOrEqual(2);
      expect(
        await application.agentManager.getContextStatus(alterEgoRef),
      ).toBeNull();

      failConfigRefresh = false;
      getContextCalls = 0;
      ensureContextCalls = 0;

      // Fallback scan wakes the already-held alter_ego Context: claimByKey
      // re-emits the cached record without another getContext/ensureContext
      // call so #reconcileStoredContext materializes the executor, registers
      // its inbox-source wake target, drains the early wake, and takes up work.
      await application.runWakes!.scanNow();

      await vi.waitFor(async () =>
        expect(
          await application.agentManager.getContextStatus(alterEgoRef),
        ).not.toBeNull(),
      );
      await vi.waitFor(() =>
        expect(notifyQueuedInputSpy).toHaveBeenCalledWith("steered"),
      );
      expect(getContextCalls).toBe(0);
      expect(ensureContextCalls).toBe(0);
      expect(activationReasons).toContain("queued_input");
      expect(activationReasons).not.toContain("ensure_binding");
    } finally {
      requestActiveSpy.mockRestore();
      notifyQueuedInputSpy.mockRestore();
      await application.agentManager.close();
      await application.closeRuntimeHosts();
      await rm(root, { recursive: true, force: true });
    }
  });
});
