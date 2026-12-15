import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { LocalModelsSnapshot } from "@linger/wire-contracts/runner-gateway/types";
import { Occupancy } from "../../../src/agent/runner-gateway/adaptive-limit.js";
import {
  CHAIN_NEXT_STEP_MS,
  CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
  CONSTRAINED_LOCAL_PRESENCE_HOLD_MS,
  CONSTRAINED_LOCAL_WARMUP_HOLD_MS,
  endpointConcurrency,
  endpointLocality,
  INTERACTIVE_STALL_MS,
  ModelQueue,
  resolveQueueEndpoint,
  sameModelEndpoint,
  type ModelEndpoint,
} from "../../../src/agent/runner-gateway/model-queue.js";
import { modelSignal } from "../../../src/agent/runner-gateway/runner-model-invocation.js";
import { setAgentLogOptions } from "../../../src/agent/observability/agent-log.js";
import {
  COMPACTION_PRIORITY,
  INTERACTIVE_PRIORITY,
  modelCallPolicies,
  runPriorities,
  RunPriority,
  type ModelCallKind,
  type ModelLease,
} from "../../../src/model-tasks.js";

const codex: ModelEndpoint = {
  computerId: "runner-local",
  runtimeType: "codex",
};
const claude: ModelEndpoint = {
  computerId: "runner-local",
  runtimeType: "claude",
};
const done = { outcome: "completed" };

const call = (kind: ModelCallKind, key: string = kind) => ({
  priority: modelCallPolicies[kind].priority,
  kind,
  key,
});
const run = (key = "run") => ({
  priority: runPriorities.chat,
  kind: "chat",
  key,
});
const task = { kind: "task", priority: runPriorities.task, key: "task" };
const documentRun = {
  kind: "document",
  priority: runPriorities.document,
  key: "document",
};
const compaction = {
  priority: COMPACTION_PRIORITY,
  kind: "compaction",
  key: "context",
};

/** Tracks whether an acquire has resolved without awaiting it. */
function track<T>(promise: Promise<T>) {
  const state: { value?: T; error?: unknown } = {};
  void promise.then(
    (value) => (state.value = value),
    (error: unknown) => (state.error = error),
  );
  return state;
}

const flush = () => vi.advanceTimersByTimeAsync(0);
const fixed = (limit: number) => ({ initial: limit, max: limit });
/** One finished Run request: so many ms per thousand prompt tokens. Time
 * stands still, so it is judged by the units running when it reports. */
const latency = (
  msPerThousand: number,
  source: "run" | "call" = "run",
  endedMsAgo = 0,
) => ({
  type: "latency" as const,
  source,
  latencyMs: msPerThousand * 4,
  endedMsAgo,
  workTokens: 4_000,
});
const callLatency = (msPerThousand: number) => latency(msPerThousand, "call");
const signal = new AbortController().signal;

describe("ModelQueue", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  describe("warm places", () => {
    const pi: ModelEndpoint = { computerId: "runner-local", runtimeType: "pi" };
    // Short window so these timing tests stay readable; the 10-minute default is pinned by endpointLocality tests.
    const quietMs = 20_000;
    const createQueue = (windowMs = () => quietMs, capacity = 1) =>
      new ModelQueue(
        () => ({ ...fixed(capacity), pinned: true }),
        Date.now,
        undefined,
        undefined,
        undefined,
        windowMs,
      );

    it("wakes queued maintenance in priority order when the window expires", async () => {
      const queue = createQueue();
      const chat = await queue.acquire(pi, run(), signal);
      const wiki = track(queue.acquire(pi, call("wiki"), signal));
      const memory = track(queue.acquire(pi, call("memory"), signal));
      chat.release(done);

      await vi.advanceTimersByTimeAsync(quietMs - 1);
      expect(memory.value).toBeUndefined();
      expect(wiki.value).toBeUndefined();
      expect(vi.getTimerCount()).toBe(1);
      await vi.advanceTimersByTimeAsync(1);
      expect(memory.value).toBeDefined();
      expect(wiki.value).toBeUndefined();
      memory.value!.release(done);
      await flush();
      expect(wiki.value).toBeDefined();
      wiki.value!.release(done);
      expect(vi.getTimerCount()).toBe(0);
    });

    it("expires an idle warm place at its original deadline", async () => {
      const queue = createQueue();
      const chat = await queue.acquire(pi, run(), signal);
      chat.release(done);
      expect(vi.getTimerCount()).toBe(1);

      await vi.advanceTimersByTimeAsync(5_000);
      const memory = track(queue.acquire(pi, call("memory"), signal));
      await vi.advanceTimersByTimeAsync(14_999);
      expect(memory.value).toBeUndefined();
      await vi.advanceTimersByTimeAsync(1);
      expect(memory.value).toBeDefined();
      memory.value!.release(done);
    });

    it("bounds a wait across repeated chat releases", async () => {
      const queue = createQueue();
      const chat = await queue.acquire(pi, run(), signal);
      const waiting = track(queue.acquire(pi, task, signal));
      chat.release(done);
      for (let turn = 1; turn <= 3; turn++) {
        await vi.advanceTimersByTimeAsync(5_000);
        const peer = await queue.acquire(
          pi,
          { ...run(), affinity: `chat-${turn}` },
          signal,
        );
        peer.release(done);
        expect(waiting.value).toBeUndefined();
      }
      await vi.advanceTimersByTimeAsync(4_999);
      expect(waiting.value).toBeUndefined();
      await vi.advanceTimersByTimeAsync(1);
      expect(waiting.value).toBeDefined();
      waiting.value!.release(done);
    });

    it("counts time behind an active chat toward the switching deadline", async () => {
      const queue = createQueue();
      const chat = await queue.acquire(pi, run(), signal);
      const pending = track(queue.acquire(pi, task, signal));
      await vi.advanceTimersByTimeAsync(quietMs + 1);
      expect(pending.value).toBeUndefined();
      chat.release(done);
      await flush();
      expect(pending.value).toBeDefined();
      pending.value!.release(done);
    });

    it("discards excess warmth before shrinking past an active task", async () => {
      let capacity = 2;
      const queue = new ModelQueue(
        () => ({ ...fixed(capacity), pinned: true }),
        Date.now,
        undefined,
        undefined,
        undefined,
        () => quietMs,
      );
      const chat = await queue.acquire(pi, run(), signal);
      const active = await queue.acquire(pi, task, signal);
      chat.release(done);
      capacity = 1;
      queue.refreshEndpoint(pi);
      const waiting = track(queue.acquire(pi, task, signal));
      await flush();
      expect(waiting.value).toBeUndefined();
      expect(vi.getTimerCount()).toBe(0);
      active.release(done);
      await flush();
      expect(waiting.value).toBeDefined();
      waiting.value!.release(done);
    });

    it("invalidates a conversation and an active chain across model unload and replacement", async () => {
      const modelId = "localmodels-lib-test/test";
      const models = [{ id: modelId, isDefault: true, link: "api" as const }];
      const row = baseModel({ id: "test", pi_model: modelId, pool: "gpu:0" });
      const snapshot = localModelsSnapshot([row]);
      snapshot.pools.push(gpuPool(8));
      const endpoint = { ...pi, model: modelId };
      const queue = new ModelQueue(
        () => ({ ...fixed(2), pinned: true }),
        Date.now,
        undefined,
        undefined,
        undefined,
        () => endpointLocality(models, snapshot, modelId),
      );
      const chain = new AbortController();
      const step = await queue.acquire(
        endpoint,
        { ...call("wiki"), chain: chain.signal },
        signal,
      );
      const chat = await queue.acquire(endpoint, run(), signal);
      chat.release(done);
      expect(vi.getTimerCount()).toBe(1);
      row.state = "idle";
      queue.refreshEndpoint(pi);
      row.state = "loaded";
      queue.refreshEndpoint(pi);
      step.release(done);
      expect(vi.getTimerCount()).toBe(0);
      const first = await queue.acquire(endpoint, run(), signal);
      const second = await queue.acquire(endpoint, run("other"), signal);
      first.release(done);
      second.release(done);
      expect(vi.getTimerCount()).toBe(1);
      row.endpoint = { base_url: "http://localhost:9876" };
      queue.refreshEndpoint(pi);
      expect(vi.getTimerCount()).toBe(0);
    });

    it.each([task, documentRun, compaction, call("memory")])(
      "protects a chat place from $kind for at most 20 seconds",
      async (work) => {
        const queue = createQueue();
        const chat = await queue.acquire(
          pi,
          { ...run(), key: compaction.key, affinity: "room/session" },
          signal,
        );
        chat.release({ outcome: "operation.completed" });
        const next = track(queue.acquire(pi, work, signal));
        await vi.advanceTimersByTimeAsync(quietMs - 1);
        expect(next.value).toBeUndefined();
        await vi.advanceTimersByTimeAsync(1);
        expect(next.value).toBeDefined();
        next.value!.release(done);
      },
    );

    it("admits task to a cold place and preserves the warm conversation", async () => {
      const queue = createQueue(undefined, 2);
      const conversation = { ...run(), affinity: "chat-session" };
      const first = await queue.acquire(pi, conversation, signal);
      first.release(done);
      const cold = track(queue.acquire(pi, task, signal));
      const switching = track(queue.acquire(pi, task, signal));
      await flush();
      expect(cold.value).toBeDefined();
      expect(switching.value).toBeUndefined();
      const same = track(queue.acquire(pi, conversation, signal));
      await flush();
      expect(same.value).toBeDefined();
      same.value!.release(done);
      cold.value!.release(done);
      await flush();
      expect(switching.value).toBeDefined();
      switching.value!.release(done);
    });

    it.each([2, 3])(
      "blocks background calls from entering a free cold slot while a foreground chat is active on a constrained %d-slot endpoint",
      async (capacity) => {
        const queue = createQueue(undefined, capacity);
        const chat = await queue.acquire(pi, run(), signal);
        const memory = track(queue.acquire(pi, call("memory"), signal));
        const agentMemory = track(
          queue.acquire(pi, call("agent_memory"), signal),
        );
        await flush();
        expect(memory.value).toBeUndefined();
        expect(agentMemory.value).toBeUndefined();

        chat.release(done);
        await vi.advanceTimersByTimeAsync(quietMs - 1);
        expect(agentMemory.value).toBeUndefined();
        expect(memory.value).toBeUndefined();

        await vi.advanceTimersByTimeAsync(1);
        expect(agentMemory.value).toBeDefined();
        if (capacity === 2) {
          expect(memory.value).toBeUndefined();
          agentMemory.value!.release(done);
          await flush();
        } else {
          agentMemory.value!.release(done);
        }
        expect(memory.value).toBeDefined();
        memory.value!.release(done);
      },
    );

    it("does not let an older blocked background waiter trigger early warm-slot takeover on a constrained 3-slot endpoint", async () => {
      const queue = createQueue(undefined, 3);
      const chat1 = await queue.acquire(
        pi,
        { ...run("chat-1"), affinity: "chat-1" },
        signal,
      );
      const chat2 = await queue.acquire(
        pi,
        { ...run("chat-2"), affinity: "chat-2" },
        signal,
      );
      const chat3 = await queue.acquire(
        pi,
        { ...run("chat-3"), affinity: "chat-3" },
        signal,
      );
      const memory = track(queue.acquire(pi, call("memory"), signal));

      await vi.advanceTimersByTimeAsync(15_000);
      chat2.release(done);
      chat3.release(done);

      // Advance past memory's own deadline while chat1 stays active and chat2/chat3 stay warm.
      await vi.advanceTimersByTimeAsync(6_000);
      expect(memory.value).toBeUndefined();
      const pendingTask = track(queue.acquire(pi, task, signal));
      await flush();
      expect(pendingTask.value).toBeUndefined();

      // Task waits until chat2/chat3 warm windows expire at t=35s rather than evicting early.
      await vi.advanceTimersByTimeAsync(13_999);
      expect(pendingTask.value).toBeUndefined();
      await vi.advanceTimersByTimeAsync(1);
      expect(pendingTask.value).toBeDefined();
      expect(memory.value).toBeUndefined();

      chat1.release(done);
      await flush();
      expect(memory.value).toBeUndefined();
      pendingTask.value!.release(done);
      await flush();
      expect(memory.value).toBeDefined();
      memory.value!.release(done);
    });

    it("blocks background calls across all slots during foreground quiet windows, including staggered expiries", async () => {
      const queue = createQueue(undefined, 2);
      const chat = await queue.acquire(
        pi,
        { ...run(), affinity: "chat-1" },
        signal,
      );
      chat.release(done);

      const agentMemory = track(
        queue.acquire(pi, call("agent_memory"), signal),
      );
      const memory = track(queue.acquire(pi, call("memory"), signal));
      await vi.advanceTimersByTimeAsync(quietMs - 1);
      expect(agentMemory.value).toBeUndefined();
      expect(memory.value).toBeUndefined();
      await vi.advanceTimersByTimeAsync(1);
      expect(agentMemory.value).toBeDefined();
      expect(memory.value).toBeUndefined();
      agentMemory.value!.release(done);
      await flush();
      expect(memory.value).toBeDefined();
      memory.value!.release(done);

      // Staggered warm expiry across two foreground chats: waits until the later expiry.
      const a = await queue.acquire(pi, { ...run(), affinity: "a" }, signal);
      const b = await queue.acquire(pi, { ...run(), affinity: "b" }, signal);
      a.release(done);
      await vi.advanceTimersByTimeAsync(5_000);
      b.release(done);
      await vi.advanceTimersByTimeAsync(5_000);
      const deferred = track(queue.acquire(pi, call("memory"), signal));

      // Place a expires at t=20s leaving a free cold slot, but place b is still warm until t=25s.
      await vi.advanceTimersByTimeAsync(quietMs - 10_000);
      expect(deferred.value).toBeUndefined();
      await vi.advanceTimersByTimeAsync(4_999);
      expect(deferred.value).toBeUndefined();
      await vi.advanceTimersByTimeAsync(1);
      expect(deferred.value).toBeDefined();
      deferred.value!.release(done);
      expect(vi.getTimerCount()).toBe(0);
    });

    it("bounds starvation for a waiting background call into the cold slot without evicting the warm conversation", async () => {
      const queue = createQueue(undefined, 2);
      const conversation = { ...run(), affinity: "chat-session" };
      const first = await queue.acquire(pi, conversation, signal);
      first.release(done);
      const memory = track(queue.acquire(pi, call("memory"), signal));

      for (let turn = 1; turn <= 3; turn++) {
        await vi.advanceTimersByTimeAsync(5_000);
        const turnLease = await queue.acquire(pi, conversation, signal);
        expect(memory.value).toBeUndefined();
        turnLease.release(done);
        expect(memory.value).toBeUndefined();
      }
      await vi.advanceTimersByTimeAsync(4_999);
      expect(memory.value).toBeUndefined();
      await vi.advanceTimersByTimeAsync(1);
      expect(memory.value).toBeDefined();

      // The warm conversation stays protected on slot 1 while memory runs in the cold slot.
      const switching = track(queue.acquire(pi, task, signal));
      await flush();
      expect(switching.value).toBeUndefined();
      const same = track(queue.acquire(pi, conversation, signal));
      await flush();
      expect(same.value).toBeDefined();
      same.value!.release(done);
      memory.value!.release(done);
      await flush();
      expect(switching.value).toBeDefined();
      switching.value!.release(done);

      // If foreground stays active past memory's own deadline, memory waits until foreground is idle.
      const heldChat = await queue.acquire(pi, conversation, signal);
      const deferred = track(queue.acquire(pi, call("memory"), signal));
      await vi.advanceTimersByTimeAsync(quietMs + 1);
      expect(deferred.value).toBeUndefined();
      heldChat.release(done);
      await flush();
      expect(deferred.value).toBeDefined();
      deferred.value!.release(done);
    });

    it.each([1, 2])(
      "preserves background priority order when an older lower-priority background waiter expires during a foreground quiet window on a constrained %d-slot endpoint",
      async (capacity) => {
        const queue = createQueue(undefined, capacity);
        const chatA = await queue.acquire(
          pi,
          { ...run("chat-a"), affinity: "room-a" },
          signal,
        );
        // wiki (rank 70) queues at t=0 -> deadline = 20s.
        const wiki = track(queue.acquire(pi, call("wiki", "wiki-1"), signal));
        await flush();
        expect(wiki.value).toBeUndefined();

        // agent_memory (rank 30) queues at t=15s -> deadline = 35s.
        await vi.advanceTimersByTimeAsync(15_000);
        const agentMemory = track(
          queue.acquire(pi, call("agent_memory", "am-1"), signal),
        );
        await flush();
        expect(agentMemory.value).toBeUndefined();

        // chatA releases at t=25s leaving a warm slot until 45s.
        // wiki's deadline (20s) has expired, so agent_memory (rank 30) must admit ahead of wiki (rank 70).
        await vi.advanceTimersByTimeAsync(10_000);
        chatA.release(done);
        await flush();
        expect(agentMemory.value).toBeDefined();
        expect(wiki.value).toBeUndefined();

        agentMemory.value!.release(done);
        await flush();
        expect(wiki.value).toBeDefined();
        wiki.value!.release(done);
      },
    );

    it.each([run(), task])(
      "requests yielding all active background calls in one pass during a constrained probe wave for $kind",
      async (foregroundWork) => {
        const asked = vi.fn();
        const queue = new ModelQueue(
          () => ({ initial: 2, max: 8 }),
          Date.now,
          asked,
          undefined,
          () => true,
          () => quietMs,
        );
        for (let i = 0; i < 3; i++) {
          const sample = await queue.acquire(
            pi,
            call("memory", `seed-${i}`),
            signal,
          );
          await vi.advanceTimersByTimeAsync(2_000);
          queue.observe(pi, callLatency(500));
          sample.release(done);
        }

        const b1 = await queue.acquire(pi, call("memory", "b1"), signal);
        const b2 = track(queue.acquire(pi, call("wiki", "b2"), signal));
        const b3 = track(queue.acquire(pi, call("wiki", "b3"), signal));
        await flush();
        expect(b2.value).toBeDefined();
        expect(b3.value).toBeDefined();

        const fg = track(queue.acquire(pi, foregroundWork, signal));
        await flush();
        expect(fg.value).toBeUndefined();
        expect(asked).toHaveBeenCalledTimes(1);
        expect(asked).toHaveBeenCalledWith(pi, foregroundWork.priority, 3);

        b1.release({ outcome: "yielded" });
        await flush();
        expect(fg.value).toBeUndefined();
        b2.value!.release({ outcome: "yielded" });
        await flush();
        expect(fg.value).toBeUndefined();
        b3.value!.release({ outcome: "yielded" });
        await flush();
        expect(fg.value).toBeDefined();
        fg.value!.release(done);
      },
    );

    it.each([run(), task])(
      "preempts active background work for $kind on a constrained 2-slot endpoint when yieldable, and falls back to the cold slot when not",
      async (foregroundWork) => {
        const asked = vi.fn();
        const preemptingQueue = new ModelQueue(
          () => ({ ...fixed(2), pinned: true }),
          Date.now,
          asked,
          undefined,
          () => true,
          () => quietMs,
        );
        const bg = await preemptingQueue.acquire(
          pi,
          call("agent_memory"),
          signal,
        );
        const fg = track(preemptingQueue.acquire(pi, foregroundWork, signal));
        await flush();
        expect(fg.value).toBeUndefined();
        expect(asked).toHaveBeenCalledWith(pi, foregroundWork.priority, 1);

        bg.release({ outcome: "yielded" });
        await flush();
        expect(fg.value).toBeDefined();
        fg.value!.release(done);

        const nonYieldAsked = vi.fn();
        const fallbackQueue = new ModelQueue(
          () => ({ ...fixed(2), pinned: true }),
          Date.now,
          nonYieldAsked,
          undefined,
          () => false,
          () => quietMs,
        );
        const uncancelableBg = await fallbackQueue.acquire(
          pi,
          call("agent_memory"),
          signal,
        );
        const fallbackFg = track(
          fallbackQueue.acquire(pi, foregroundWork, signal),
        );
        await flush();
        expect(fallbackFg.value).toBeDefined();
        expect(nonYieldAsked).not.toHaveBeenCalled();
        uncancelableBg.release(done);
        fallbackFg.value!.release(done);
      },
    );

    it("runs memory and chat concurrently on an unconstrained 2-slot endpoint", async () => {
      const asked = vi.fn();
      const queue = new ModelQueue(
        () => ({ ...fixed(2), pinned: true }),
        Date.now,
        asked,
        undefined,
        () => true,
        () => 0,
      );
      const memory = await queue.acquire(pi, call("memory"), signal);
      const chat = track(queue.acquire(pi, run(), signal));
      await flush();
      expect(chat.value).toBeDefined();
      expect(asked).not.toHaveBeenCalled();
      chat.value!.release(done);
      memory.release(done);
    });

    it("advances background chain steps normally on an idle constrained 2-slot endpoint", async () => {
      const queue = createQueue(undefined, 2);
      const chain = new AbortController();
      const step1 = await queue.acquire(
        pi,
        { ...call("memory", "s1"), chain: chain.signal },
        signal,
      );
      step1.release(done);
      const step2 = track(
        queue.acquire(
          pi,
          { ...call("memory", "s2"), chain: chain.signal },
          signal,
        ),
      );
      await flush();
      expect(step2.value).toBeDefined();
      step2.value!.release(done);

      // A background chain warm hold does not contribute to foregroundWarmUntil.
      const other = track(queue.acquire(pi, call("wiki"), signal));
      await flush();
      expect(other.value).toBeDefined();
      other.value!.release(done);
      chain.abort();
    });

    it("wakes each place at its own expiry using one endpoint timer", async () => {
      const queue = createQueue(undefined, 2);
      const a = await queue.acquire(pi, { ...run(), affinity: "a" }, signal);
      const b = await queue.acquire(pi, { ...run(), affinity: "b" }, signal);
      a.release(done);
      await vi.advanceTimersByTimeAsync(5_000);
      b.release(done);
      const first = track(queue.acquire(pi, task, signal));
      const second = track(queue.acquire(pi, task, signal));
      expect(vi.getTimerCount()).toBe(1);
      await vi.advanceTimersByTimeAsync(quietMs - 5_001);
      expect(first.value).toBeUndefined();
      await vi.advanceTimersByTimeAsync(1);
      expect(first.value).toBeDefined();
      expect(second.value).toBeUndefined();
      expect(vi.getTimerCount()).toBe(1);
      await vi.advanceTimersByTimeAsync(5_000);
      expect(second.value).toBeDefined();
      first.value!.release(done);
      second.value!.release(done);
      expect(vi.getTimerCount()).toBe(0);
    });

    it("takes a matching warm place before a free one, including on resume", async () => {
      const queue = createQueue(undefined, 2);
      const conversation = { ...run(), affinity: "room-a" };
      const holder = await queue.acquire(pi, conversation, signal);
      holder.suspend();
      (await queue.acquire(pi, conversation, signal)).release(done);
      await holder.resume();
      const cold = track(queue.acquire(pi, task, signal));
      await flush();
      expect(cold.value).toBeDefined();
      cold.value!.release(done);
      holder.release(done);
    });

    it.each([
      "not_sent",
      "operation.cancelled",
      "yielded",
      "lost",
      "failed",
      "output_limited",
    ])("leaves a cold place after %s", async (outcome) => {
      const queue = createQueue();
      const holder = await queue.acquire(pi, run(), signal);
      const next = track(queue.acquire(pi, task, signal));
      holder.release({ outcome });
      await flush();
      expect(next.value).toBeDefined();
      next.value!.release(done);
    });

    it("releases cold when a borrowed call outlives its owner", async () => {
      const queue = createQueue();
      const chat = await queue.acquire(pi, run(), signal);
      const approval = chat.borrow();
      const waiting = track(queue.acquire(pi, task, signal));
      chat.release(done);
      await flush();
      expect(waiting.value).toBeUndefined();
      approval.release({ outcome: "lost" });
      await flush();
      expect(waiting.value).toBeDefined();
      waiting.value!.release(done);
    });

    it.each(["latency", "batch_tps"] as const)(
      "waits until expiry to start a %s probe or cohort",
      async (strategy) => {
        const queue = new ModelQueue(
          () => ({ initial: 1, max: 2, strategy }),
          Date.now,
          undefined,
          undefined,
          undefined,
          () => quietMs,
        );
        for (let i = 0; i < 3; i++) {
          const sample = await queue.acquire(
            pi,
            call("memory", `sample-${i}`),
            signal,
          );
          await vi.advanceTimersByTimeAsync(2_000);
          queue.observe(pi, callLatency(500));
          sample.release(done);
        }
        const chat = await queue.acquire(pi, run(), signal);
        const background = { ...call("memory"), batchKey: "memory" };
        const first = track(queue.acquire(pi, background, signal));
        const second = track(queue.acquire(pi, background, signal));
        chat.release(done);
        await vi.advanceTimersByTimeAsync(quietMs - 1);
        expect(first.value).toBeUndefined();
        expect(second.value).toBeUndefined();

        await vi.advanceTimersByTimeAsync(1);
        expect(first.value).toBeDefined();
        if (strategy === "batch_tps") {
          // A new cohort measures the confirmed slot before trying two.
          expect(second.value).toBeUndefined();
          first.value!.release(done);
          await flush();
        } else {
          expect(second.value).toBeDefined();
          first.value!.release(done);
        }
        expect(second.value).toBeDefined();
        second.value!.release(done);
      },
    );

    it.each(["completed", "operation.cancelled"])(
      "releases a suspended interactive lease cold on %s",
      async (outcome) => {
        const queue = createQueue();
        const chat = await queue.acquire(pi, run(), signal);
        chat.suspend();
        chat.release({ outcome });
        const memory = track(queue.acquire(pi, call("memory"), signal));
        await flush();
        expect(memory.value).toBeDefined();
        memory.value!.release(done);
      },
    );

    it.each([false, true])(
      "clears the window on disconnect with a queued waiter: %s",
      async (withWaiter) => {
        const queue = createQueue();
        const chat = await queue.acquire(pi, run(), signal);
        chat.release(done);
        const memory = withWaiter
          ? track(queue.acquire(pi, call("memory"), signal))
          : undefined;
        expect(vi.getTimerCount()).toBe(1);

        const error = new Error("offline");
        queue.rejectWaiters(pi.computerId, error);
        expect(vi.getTimerCount()).toBe(0);
        const reconnected = track(queue.acquire(pi, call("wiki"), signal));
        await flush();
        if (memory) expect(memory.error).toBe(error);
        expect(reconnected.value).toBeDefined();
        reconnected.value!.release(done);
      },
    );

    it.each([false, true])(
      "clears the window when the endpoint becomes ineligible with a queued waiter: %s",
      async (withWaiter) => {
        let windowMs = quietMs;
        const queue = createQueue(() => windowMs);
        const chat = await queue.acquire(pi, run(), signal);
        chat.release(done);
        const memory = withWaiter
          ? track(queue.acquire(pi, call("memory"), signal))
          : undefined;
        expect(vi.getTimerCount()).toBe(1);

        windowMs = 0;
        queue.refreshEndpoint(pi);
        expect(vi.getTimerCount()).toBe(0);
        const next = memory ?? track(queue.acquire(pi, call("memory"), signal));
        await flush();
        expect(next.value).toBeDefined();
        next.value!.release(done);
      },
    );
  });

  describe("foreground presence hold", () => {
    const pi: ModelEndpoint = { computerId: "runner-local", runtimeType: "pi" };

    it("holds a constrained endpoint for min(holdMs, foregroundHoldMs), blocks expired background waiters, admits chat, and wakes at expiry", async () => {
      // Hold is capped by locality.foregroundHoldMs when holdMs is larger.
      const cappedQueue = new ModelQueue(
        () => ({ ...fixed(2), pinned: true }),
        Date.now,
        undefined,
        undefined,
        undefined,
        () => 20_000,
      );
      const activeChat = await cappedQueue.acquire(pi, run("c0"), signal);
      const staleBg = track(
        cappedQueue.acquire(pi, call("memory", "stale"), signal),
      );
      // Wait past staleBg's own 20s locality deadline while chat is active.
      await vi.advanceTimersByTimeAsync(25_000);
      expect(staleBg.value).toBeUndefined();
      // Reserve presence (60s requested, capped to 20s foregroundHoldMs) before chat releases.
      cappedQueue.reserveForegroundPresence(
        pi,
        CONSTRAINED_LOCAL_PRESENCE_HOLD_MS,
      );
      activeChat.release(done);
      const freshBg = track(
        cappedQueue.acquire(pi, call("agent_memory", "fresh"), signal),
      );
      await flush();
      // Both stale (expired deadline) and fresh background calls stay blocked during the presence hold.
      expect(staleBg.value).toBeUndefined();
      expect(freshBg.value).toBeUndefined();

      // Interactive chat admits immediately during the presence hold.
      const chatDuringHold = track(cappedQueue.acquire(pi, run("c1"), signal));
      await flush();
      expect(chatDuringHold.value).toBeDefined();
      chatDuringHold.value!.release(done);

      await vi.advanceTimersByTimeAsync(19_999);
      expect(staleBg.value).toBeUndefined();
      expect(freshBg.value).toBeUndefined();

      // At 20s (capped hold expiry), background wakes automatically (agent_memory before memory).
      await vi.advanceTimersByTimeAsync(1);
      expect(freshBg.value).toBeDefined();
      expect(staleBg.value).toBeUndefined();
      freshBg.value!.release(done);
      await flush();
      expect(staleBg.value).toBeDefined();
      staleBg.value!.release(done);

      // When foregroundHoldMs exceeds holdMs (default 10m vs 60s), hold lasts holdMs.
      const normalQueue = new ModelQueue(
        () => ({ ...fixed(2), pinned: true }),
        Date.now,
        undefined,
        undefined,
        undefined,
        () => CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
      );
      normalQueue.reserveForegroundPresence(
        pi,
        CONSTRAINED_LOCAL_PRESENCE_HOLD_MS,
      );
      const queuedBg = track(normalQueue.acquire(pi, call("wiki"), signal));
      await vi.advanceTimersByTimeAsync(CONSTRAINED_LOCAL_PRESENCE_HOLD_MS - 1);
      expect(queuedBg.value).toBeUndefined();
      await vi.advanceTimersByTimeAsync(1);
      expect(queuedBg.value).toBeDefined();
      queuedBg.value!.release(done);
      expect(vi.getTimerCount()).toBe(0);
    });

    it("yields active background calls at priority > INTERACTIVE_PRIORITY without preempting Runs and rechecks on empty waiting queue", async () => {
      const asked = vi.fn();
      const queue = new ModelQueue(
        () => ({ ...fixed(2), pinned: true }),
        Date.now,
        asked,
        undefined,
        () => true,
        () => CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
      );
      const bg = await queue.acquire(pi, call("agent_memory"), signal);

      queue.reserveForegroundPresence(pi, CONSTRAINED_LOCAL_PRESENCE_HOLD_MS);
      expect(asked).toHaveBeenCalledTimes(1);
      expect(asked).toHaveBeenCalledWith(pi, INTERACTIVE_PRIORITY + 1, 1);

      // recheckInteractiveWait re-triggers yield while presenceHoldUntil is active even with no waiters.
      asked.mockClear();
      queue.recheckInteractiveWait(pi);
      expect(asked).toHaveBeenCalledTimes(1);
      expect(asked).toHaveBeenCalledWith(pi, INTERACTIVE_PRIORITY + 1, 1);

      bg.release({ outcome: "yielded" });
      asked.mockClear();

      // An active Run Operation (non-background) is never asked to yield for presence.
      const activeRun = await queue.acquire(pi, task, signal);
      queue.reserveForegroundPresence(pi, CONSTRAINED_LOCAL_PRESENCE_HOLD_MS);
      expect(asked).not.toHaveBeenCalled();
      activeRun.release(done);
      await vi.advanceTimersByTimeAsync(CONSTRAINED_LOCAL_PRESENCE_HOLD_MS);
      expect(vi.getTimerCount()).toBe(0);
    });

    it("retains an idle endpoint's presence hold until expiry and then prunes cleanly with 0 timers", async () => {
      const queue = new ModelQueue(
        () => ({ ...fixed(2), pinned: true }),
        Date.now,
        undefined,
        undefined,
        undefined,
        () => CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
      );
      queue.reserveForegroundPresence(pi, CONSTRAINED_LOCAL_PRESENCE_HOLD_MS);
      expect(vi.getTimerCount()).toBe(1);

      await vi.advanceTimersByTimeAsync(30_000);
      const lateBg = track(queue.acquire(pi, call("memory"), signal));
      await flush();
      expect(lateBg.value).toBeUndefined();

      await vi.advanceTimersByTimeAsync(29_999);
      expect(lateBg.value).toBeUndefined();
      await vi.advanceTimersByTimeAsync(1);
      expect(lateBg.value).toBeDefined();
      lateBg.value!.release(done);
      expect(vi.getTimerCount()).toBe(0);

      // A purely idle presence hold with no arrivals at all prunes at expiry.
      queue.reserveForegroundPresence(pi, CONSTRAINED_LOCAL_PRESENCE_HOLD_MS);
      expect(vi.getTimerCount()).toBe(1);
      await vi.advanceTimersByTimeAsync(CONSTRAINED_LOCAL_PRESENCE_HOLD_MS);
      expect(vi.getTimerCount()).toBe(0);
    });

    it("is a complete no-op on unconstrained or cloud endpoints (foregroundHoldMs === 0)", async () => {
      const asked = vi.fn();
      const queue = new ModelQueue(
        () => ({ ...fixed(2), pinned: true }),
        Date.now,
        asked,
        undefined,
        () => true,
        () => 0,
      );
      // Idle endpoint: allocates no timers or hold.
      queue.reserveForegroundPresence(pi, CONSTRAINED_LOCAL_PRESENCE_HOLD_MS);
      expect(vi.getTimerCount()).toBe(0);
      const bg1 = track(queue.acquire(pi, call("memory", "m1"), signal));
      await flush();
      expect(bg1.value).toBeDefined();

      // Active background call: no yield requested, no hold set.
      queue.reserveForegroundPresence(pi, CONSTRAINED_LOCAL_PRESENCE_HOLD_MS);
      expect(asked).not.toHaveBeenCalled();
      expect(vi.getTimerCount()).toBe(0);
      bg1.value!.release(done);

      const bg2 = track(queue.acquire(pi, call("memory", "m2"), signal));
      await flush();
      expect(bg2.value).toBeDefined();
      bg2.value!.release(done);
      expect(vi.getTimerCount()).toBe(0);
    });

    it("clears presenceHoldUntil on rejectWaiters and refreshEndpoint model/eligibility changes", async () => {
      // 1. rejectWaiters clears an idle or busy endpoint's presence hold and timers.
      const disconnectQueue = new ModelQueue(
        () => ({ ...fixed(2), pinned: true }),
        Date.now,
        undefined,
        undefined,
        undefined,
        () => CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
      );
      disconnectQueue.reserveForegroundPresence(
        pi,
        CONSTRAINED_LOCAL_PRESENCE_HOLD_MS,
      );
      expect(vi.getTimerCount()).toBe(1);
      disconnectQueue.rejectWaiters(pi.computerId, new Error("offline"));
      expect(vi.getTimerCount()).toBe(0);
      const afterReconnect = track(
        disconnectQueue.acquire(pi, call("memory"), signal),
      );
      await flush();
      expect(afterReconnect.value).toBeDefined();
      afterReconnect.value!.release(done);

      // 2. refreshEndpoint clears presenceHoldUntil when endpoint becomes unconstrained.
      let holdMs = CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS;
      let modelIdentity = "model-a";
      const refreshQueue = new ModelQueue(
        () => ({ ...fixed(2), pinned: true }),
        Date.now,
        undefined,
        undefined,
        undefined,
        () => ({ foregroundHoldMs: holdMs, modelIdentity }),
      );
      refreshQueue.reserveForegroundPresence(
        pi,
        CONSTRAINED_LOCAL_PRESENCE_HOLD_MS,
      );
      const blocked = track(refreshQueue.acquire(pi, call("wiki"), signal));
      await flush();
      expect(blocked.value).toBeUndefined();
      holdMs = 0;
      refreshQueue.refreshEndpoint(pi);
      await flush();
      expect(blocked.value).toBeDefined();
      blocked.value!.release(done);
      expect(vi.getTimerCount()).toBe(0);

      // 3. refreshEndpoint clears presenceHoldUntil when the loaded model changes.
      holdMs = CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS;
      refreshQueue.reserveForegroundPresence(
        pi,
        CONSTRAINED_LOCAL_PRESENCE_HOLD_MS,
      );
      const blockedByModel = track(
        refreshQueue.acquire(pi, call("memory"), signal),
      );
      await flush();
      expect(blockedByModel.value).toBeUndefined();
      modelIdentity = "model-b";
      refreshQueue.refreshEndpoint(pi);
      await flush();
      expect(blockedByModel.value).toBeDefined();
      blockedByModel.value!.release(done);
      expect(vi.getTimerCount()).toBe(0);
    });

    it("yields an active background half-open probe on a constrained BYOK endpoint so foreground work proceeds", async () => {
      const byok: ModelEndpoint = {
        computerId: "runner-local",
        runtimeType: "pi",
        model: "localmodels-byok/local-qwen",
      };
      const asked = vi.fn();
      const queue = new ModelQueue(
        () => ({ ...fixed(1), fixed: true }),
        Date.now,
        asked,
        undefined,
        () => true,
        () => CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
      );
      const seed = await queue.acquire(byok, run("seed"), signal);
      queue.observe(byok, { type: "overload", reason: "rate_limit" });
      seed.release({ outcome: "rate_limited" });

      const bgProbe = track(queue.acquire(byok, call("memory"), signal));
      await vi.advanceTimersByTimeAsync(5_000);
      expect(bgProbe.value).toBeDefined();

      queue.reserveForegroundPresence(byok, CONSTRAINED_LOCAL_PRESENCE_HOLD_MS);
      expect(asked).toHaveBeenCalledTimes(1);
      expect(asked).toHaveBeenCalledWith(byok, INTERACTIVE_PRIORITY + 1, 1);

      const foreground = track(queue.acquire(byok, run("chat"), signal));
      await flush();
      expect(foreground.value).toBeUndefined();

      bgProbe.value!.release({ outcome: "yielded" });
      await flush();
      expect(foreground.value).toBeDefined();
      foreground.value!.release({ outcome: "operation.completed" });
      await vi.advanceTimersByTimeAsync(CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS);
      expect(vi.getTimerCount()).toBe(0);
    });

    it("ignores non-finite holdMs values without leaking state or timers", async () => {
      const queue = new ModelQueue(
        () => ({ ...fixed(2), pinned: true }),
        Date.now,
        undefined,
        undefined,
        undefined,
        () => CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
      );
      queue.reserveForegroundPresence(pi, Number.NaN);
      expect(vi.getTimerCount()).toBe(0);
      queue.reserveForegroundPresence(pi, Number.POSITIVE_INFINITY);
      expect(vi.getTimerCount()).toBe(0);

      const bg = track(queue.acquire(pi, call("memory"), signal));
      await flush();
      expect(bg.value).toBeDefined();
      bg.value!.release(done);
      expect(vi.getTimerCount()).toBe(0);
    });

    it("clears presenceHoldUntil when a shared byok lane switches to an unconstrained model", async () => {
      const constrainedByok: ModelEndpoint = {
        computerId: "runner-local",
        runtimeType: "pi",
        model: "localmodels-byok/constrained",
      };
      const unconstrainedByok: ModelEndpoint = {
        computerId: "runner-local",
        runtimeType: "pi",
        model: "localmodels-byok/cloud",
      };
      const queue = new ModelQueue(
        () => ({ ...fixed(2), fixed: true }),
        Date.now,
        undefined,
        undefined,
        undefined,
        (endpoint) =>
          endpoint.model === constrainedByok.model
            ? CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS
            : 0,
      );

      queue.reserveForegroundPresence(
        constrainedByok,
        CONSTRAINED_LOCAL_PRESENCE_HOLD_MS,
      );
      expect(vi.getTimerCount()).toBe(1);

      const chat = await queue.acquire(unconstrainedByok, run(), signal);
      chat.release(done);
      expect(vi.getTimerCount()).toBe(0);

      const bg = track(
        queue.acquire(unconstrainedByok, call("memory"), signal),
      );
      await flush();
      expect(bg.value).toBeDefined();
      bg.value!.release(done);
      expect(vi.getTimerCount()).toBe(0);

      // Switching back on an idle shared lane sets the hold cleanly for the constrained model.
      queue.reserveForegroundPresence(
        constrainedByok,
        CONSTRAINED_LOCAL_PRESENCE_HOLD_MS,
      );
      expect(vi.getTimerCount()).toBe(1);
      const blocked = track(
        queue.acquire(constrainedByok, call("memory"), signal),
      );
      await flush();
      expect(blocked.value).toBeUndefined();
      await vi.advanceTimersByTimeAsync(CONSTRAINED_LOCAL_PRESENCE_HOLD_MS);
      expect(blocked.value).toBeDefined();
      blocked.value!.release(done);
      expect(vi.getTimerCount()).toBe(0);
    });

    it("cancels the one-shot wake timer when refreshEndpoint clears a presence hold during cooldown", async () => {
      const byok: ModelEndpoint = {
        computerId: "runner-local",
        runtimeType: "pi",
        model: "localmodels-byok/local-qwen",
      };
      let holdMs = CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS;
      const queue = new ModelQueue(
        () => ({ ...fixed(1), fixed: true }),
        Date.now,
        undefined,
        undefined,
        undefined,
        () => holdMs,
      );
      const seed = await queue.acquire(byok, run("seed"), signal);
      queue.observe(byok, { type: "overload", reason: "rate_limit" });
      seed.release({ outcome: "rate_limited" });
      expect(vi.getTimerCount()).toBe(0);

      queue.reserveForegroundPresence(byok, CONSTRAINED_LOCAL_PRESENCE_HOLD_MS);
      expect(vi.getTimerCount()).toBe(1);

      holdMs = 0;
      queue.refreshEndpoint(byok);
      expect(vi.getTimerCount()).toBe(0);
    });

    it("normalizes legacy localmodels-library prefixes and whitespace in endpointLocality modelIdentity", () => {
      const canonical = "localmodels-lib-qwen3-4b/Qwen3-4B";
      const legacyPadded = ` localmodels-library/${canonical} `;
      const makeSnapshot = (piModel: string): LocalModelsSnapshot => ({
        available: true,
        observed_at: "2026-12-15T06:00:00.000Z",
        tool_version: "0.9.0",
        pools: [
          {
            id: "unified",
            kind: "unified",
            total_bytes: 16 * 1024 ** 3,
            used_bytes: 6 * 1024 ** 3,
            holders: [],
          },
        ],
        models: [
          {
            id: "qwen3-4b:Q4_K_M",
            name: "Qwen3 4B",
            description: "",
            quant: "Q4_K_M",
            vision: false,
            fit: "unified",
            pool: "unified",
            state: "loaded",
            pi_model: piModel,
            engine: "polystrata",
            concurrency: 2,
            endpoint: { base_url: "http://127.0.0.1:41001" },
            download_bytes: 1,
            memory_bytes: 1,
            context_tokens: 32_768,
            recommended: true,
            availability: { downloadable: true },
          },
        ],
      });

      const beforeCatalog = endpointLocality(
        [],
        makeSnapshot(legacyPadded),
        legacyPadded,
      );
      const afterNormalizedTarget = endpointLocality(
        [],
        makeSnapshot(legacyPadded),
        canonical,
      );
      const afterCatalogLegacy = endpointLocality(
        [{ id: legacyPadded, link: "api", isDefault: true }],
        makeSnapshot(legacyPadded),
        canonical,
      );
      const afterCatalogCanonical = endpointLocality(
        [{ id: canonical, link: "api", isDefault: true }],
        makeSnapshot(canonical),
        canonical,
      );

      expect(beforeCatalog.foregroundHoldMs).toBe(
        CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
      );
      expect(beforeCatalog.hasLoadedModel).toBe(true);
      expect(afterNormalizedTarget).toEqual(beforeCatalog);
      expect(afterCatalogLegacy).toEqual(beforeCatalog);
      expect(afterCatalogCanonical).toEqual(beforeCatalog);
    });

    it("invalidates stale warm places and replaces a longer hold on endpoint restart when reserveForegroundPresence runs before refreshEndpoint", async () => {
      const pi: ModelEndpoint = {
        computerId: "runner-local",
        runtimeType: "pi",
        model: "localmodels-lib-qwen3-4b/Qwen3-4B",
      };
      let baseUrl = "http://127.0.0.1:41001";
      const queue = new ModelQueue(
        () => fixed(2),
        Date.now,
        undefined,
        undefined,
        undefined,
        () => ({
          foregroundHoldMs: CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
          hasLoadedModel: true,
          modelIdentity: `qwen3@${baseUrl}`,
        }),
      );

      // Interactive turn warms a foreground place for 10 minutes on :41001.
      const chat = await queue.acquire(
        pi,
        { ...run("chat-1"), affinity: "room-1" },
        signal,
      );
      chat.release(done);

      // Cold presence adds a 60s hold on :41001, and a background call queues behind it.
      queue.reserveForegroundPresence(pi, CONSTRAINED_LOCAL_PRESENCE_HOLD_MS);
      const bg = track(queue.acquire(pi, call("agent_memory", "am-1"), signal));
      await flush();
      expect(bg.value).toBeUndefined();

      // Engine restarts onto :41002: receiveSnapshot calls reserveForegroundPresence(45s) then refreshEndpoint.
      baseUrl = "http://127.0.0.1:41002";
      queue.reserveForegroundPresence(pi, CONSTRAINED_LOCAL_WARMUP_HOLD_MS);
      queue.refreshEndpoint({ computerId: "runner-local", runtimeType: "pi" });
      await flush();
      expect(bg.value).toBeUndefined();

      // Blocked for the fresh 45s warm-up hold, then admits immediately without waiting for
      // :41001's stale 60s presence hold or 10-minute warm foreground place.
      await vi.advanceTimersByTimeAsync(CONSTRAINED_LOCAL_WARMUP_HOLD_MS - 1);
      expect(bg.value).toBeUndefined();
      await vi.advanceTimersByTimeAsync(1);
      expect(bg.value).toBeDefined();
      bg.value!.release(done);
    });

    it("invalidates warm places and replaces a longer hold when an idle shared BYOK lane switches models", async () => {
      const modelA: ModelEndpoint = {
        computerId: "runner-local",
        runtimeType: "pi",
        model: "localmodels-byok/local-a",
      };
      const modelB: ModelEndpoint = {
        computerId: "runner-local",
        runtimeType: "pi",
        model: "localmodels-byok/local-b",
      };
      const queue = new ModelQueue(
        () => ({ ...fixed(1), fixed: true }),
        Date.now,
        undefined,
        undefined,
        undefined,
        (endpoint) => ({
          foregroundHoldMs: CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
          hasLoadedModel: true,
          modelIdentity: endpoint.model,
        }),
      );

      const chatA = await queue.acquire(
        modelA,
        { ...run("chat-a"), affinity: "room-a" },
        signal,
      );
      chatA.release(done);
      queue.reserveForegroundPresence(
        modelA,
        CONSTRAINED_LOCAL_PRESENCE_HOLD_MS,
      );

      queue.reserveForegroundPresence(modelB, CONSTRAINED_LOCAL_WARMUP_HOLD_MS);
      const bgB = track(
        queue.acquire(modelB, call("agent_memory", "am-b"), signal),
      );
      await flush();
      expect(bgB.value).toBeUndefined();

      await vi.advanceTimersByTimeAsync(CONSTRAINED_LOCAL_WARMUP_HOLD_MS - 1);
      expect(bgB.value).toBeUndefined();
      await vi.advanceTimersByTimeAsync(1);
      expect(bgB.value).toBeDefined();
      bgB.value!.release(done);
    });
  });

  it("starts queued units by priority, then arrival, one at a time on a gateway endpoint", async () => {
    const queue = new ModelQueue(() => fixed(1));
    const first = await queue.acquire(codex, call("wiki", "w1"), signal);
    const wiki = track(queue.acquire(codex, call("wiki", "w2"), signal));
    const memory = track(queue.acquire(codex, call("memory"), signal));
    const pack = track(queue.acquire(codex, compaction, signal));
    const chat = track(queue.acquire(codex, run(), signal));
    await flush();
    expect([wiki, memory, pack, chat].map(({ value }) => value)).toEqual([
      undefined,
      undefined,
      undefined,
      undefined,
    ]);

    // A running unit is never interrupted; the Run goes next.
    first.release(done);
    await flush();
    expect(chat.value).toBeDefined();
    expect(pack.value).toBeUndefined();

    for (const [next, after] of [
      [chat, pack],
      [pack, memory],
      [memory, wiki],
    ] as const) {
      next.value!.release(done);
      await flush();
      expect(after.value).toBeDefined();
    }
  });

  it("runs as many units at once as the endpoint's concurrency, each endpoint on its own", async () => {
    const queue = new ModelQueue((endpoint) =>
      fixed(endpoint.runtimeType === "claude" ? 2 : 1),
    );
    await queue.acquire(codex, run("a"), signal);
    const codexWaits = track(queue.acquire(codex, run("b"), signal));
    const both = [
      track(queue.acquire(claude, run("c"), signal)),
      track(queue.acquire(claude, run("d"), signal)),
    ];
    const third = track(queue.acquire(claude, call("wiki"), signal));
    await flush();
    expect(codexWaits.value).toBeUndefined();
    expect(both.every(({ value }) => value)).toBe(true);
    expect(third.value).toBeUndefined();
  });

  it("drops a waiter whose caller stops waiting", async () => {
    const queue = new ModelQueue(() => fixed(1));
    const first = await queue.acquire(codex, call("memory"), signal);
    const stop = new AbortController();
    const dropped = track(queue.acquire(codex, call("memory"), stop.signal));
    const kept = track(queue.acquire(codex, call("wiki"), signal));
    stop.abort(new Error("caller left"));
    await flush();
    expect(dropped.error).toEqual(new Error("caller left"));

    first.release(done);
    await flush();
    expect(kept.value).toBeDefined();
  });

  it("rejects every waiter of a Computer that disconnects", async () => {
    const queue = new ModelQueue(() => fixed(1));
    await queue.acquire(codex, call("memory"), signal);
    await queue.acquire(claude, call("memory"), signal);
    const waiting = [
      track(queue.acquire(codex, run(), signal)),
      track(queue.acquire(claude, compaction, signal)),
    ];
    queue.rejectWaiters(codex.computerId, new Error("offline"));
    await flush();
    expect(waiting.map(({ error }) => error)).toEqual([
      new Error("offline"),
      new Error("offline"),
    ]);
  });

  it("frees a place once however often it is released", async () => {
    const queue = new ModelQueue(() => fixed(1));
    const first: ModelLease = await queue.acquire(codex, run(), signal);
    const second = track(queue.acquire(codex, call("wiki"), signal));
    const third = track(queue.acquire(codex, call("wiki"), signal));
    first.release(done);
    first.release(done);
    await flush();
    expect(second.value).toBeDefined();
    expect(third.value).toBeUndefined();
  });

  it("waits for a place at the hard limit and asks lower-priority work to yield", async () => {
    const asked = vi.fn();
    const queue = new ModelQueue(() => fixed(2), Date.now, asked);
    const occupancy = vi.spyOn(Occupancy.prototype, "record");
    try {
      const background = await queue.acquire(codex, call("wiki"), signal);
      const first = await queue.acquire(codex, run("first"), signal);
      const replacement = queue.acquire(codex, run("replacement"), signal);
      first.suspend();
      first.suspend();
      const third = await replacement;

      const next = track(queue.acquire(codex, run("next"), signal));
      asked.mockClear();
      const resuming = first.resume();
      const resumed = track(resuming.then(() => true));
      await flush();
      expect(resumed.value).toBeUndefined();
      expect(asked).toHaveBeenCalledWith(codex, runPriorities.chat, 1);
      expect(occupancy.mock.calls.map(([, active]) => active)).toEqual([
        1, 2, 1, 2,
      ]);

      background.release({ outcome: "yielded" });
      await resuming;
      await flush();
      expect(next.value).toBeUndefined();

      first.release(done);
      await flush();
      expect(next.value).toBeDefined();
      next.value!.release(done);
      third.release(done);
      expect(occupancy.mock.calls.map(([, active]) => active)).toEqual([
        1, 2, 1, 2, 1, 2, 1, 2, 1, 0,
      ]);
    } finally {
      occupancy.mockRestore();
    }
  });

  it("uses a Run's soft limit until its priority is raised", async () => {
    const queue = new ModelQueue(() => fixed(2));
    const priority = new RunPriority(runPriorities.task);
    const task = await queue.acquire(
      codex,
      { kind: "task", key: "task", priority },
      signal,
    );
    const chat = await queue.acquire(codex, run(), signal);
    task.suspend();
    const resuming = task.resume();
    const resumed = track(resuming.then(() => true));
    await flush();
    expect(resumed.value).toBeUndefined();
    priority.raise(runPriorities.chat);
    await resuming;
    task.release(done);
    chat.release(done);
  });

  it("settles a released lease's pending resume and prunes the idle endpoint", async () => {
    const queue = new ModelQueue(() => fixed(1));
    const occupancy = vi.spyOn(Occupancy.prototype, "record");
    try {
      const first = await queue.acquire(codex, run("first"), signal);
      first.suspend();
      const borrower = first.borrow();
      const holder = await queue.acquire(codex, run("holder"), signal);
      const controller = new AbortController();
      const resuming = first.resume(controller.signal);
      const next = queue.acquire(codex, run("next"), signal);
      first.release(done);
      await resuming;
      controller.abort();
      await first.resume();

      holder.release(done);
      (await next).release(done);
      borrower.release(done);
      const idleOccupancy = occupancy.mock.contexts.at(-1);
      expect(occupancy.mock.calls.at(-1)?.[1]).toBe(0);

      const fresh = await queue.acquire(codex, run("fresh"), signal);
      expect(occupancy.mock.contexts.at(-1)).not.toBe(idleOccupancy);
      fresh.release(done);
    } finally {
      occupancy.mockRestore();
    }
  });

  it.each(["suspend", "abort", "disconnect"] as const)(
    "clears a shared pending resume on %s and lets the lease try again",
    async (action) => {
      const queue = new ModelQueue(() => fixed(1));
      const first = await queue.acquire(codex, run("first"), signal);
      first.suspend();
      const holder = await queue.acquire(codex, run("holder"), signal);
      const stop = new AbortController();
      const duplicate = new AbortController();
      const resuming = first.resume(stop.signal);
      expect(first.resume(duplicate.signal)).toBe(resuming);
      const resumed = track(resuming.then(() => true));
      duplicate.abort();
      await flush();
      expect(resumed).toEqual({});

      const reason = new Error(action);
      if (action === "suspend") {
        first.suspend();
        await resuming;
      } else {
        if (action === "abort") stop.abort(reason);
        else queue.rejectWaiters(codex.computerId, reason);
        await expect(resuming).rejects.toBe(reason);
      }

      holder.release(done);
      const next = await queue.acquire(codex, run("next"), signal);
      const retry = first.resume();
      next.release(done);
      await retry;
      first.release(done);
    },
  );

  it("rejects an already aborted resume without taking a free place", async () => {
    const queue = new ModelQueue(() => fixed(1));
    const first = await queue.acquire(codex, run("first"), signal);
    first.suspend();
    const reason = new Error("stopped");
    await expect(first.resume(AbortSignal.abort(reason))).rejects.toBe(reason);
    const next = await queue.acquire(codex, run("next"), signal);
    next.release(done);
    await first.resume();
    first.release(done);
  });

  it("rejects a resume if asking the holder to yield throws", async () => {
    const reason = new Error("yield failed");
    const asked = vi.fn().mockImplementationOnce(() => {
      throw reason;
    });
    const queue = new ModelQueue(() => fixed(1), Date.now, asked);
    const first = await queue.acquire(codex, run("first"), signal);
    first.suspend();
    const holder = await queue.acquire(codex, call("wiki"), signal);
    await expect(first.resume()).rejects.toBe(reason);

    holder.release(done);
    const next = await queue.acquire(codex, run("next"), signal);
    const retry = first.resume();
    next.release(done);
    await retry;
    first.release(done);
  });

  it("keeps a resumed lease admitted if a later waiter triggers a yield error", async () => {
    let now = Date.now();
    const asked = vi.fn(() => {
      throw new Error("yield failed");
    });
    const queue = new ModelQueue(
      () => ({ ...fixed(1), fixed: true }),
      () => now,
      asked,
    );
    const first = await queue.acquire(codex, run("first"), signal);
    first.suspend();
    queue.observe(codex, { type: "overload", reason: "rate_limit" });
    const next = track(queue.acquire(codex, run("next"), signal));

    // Expire the cooldown before its timer runs so resume drives admission.
    now += 5_000;
    await expect(first.resume()).resolves.toBeUndefined();
    expect(asked).toHaveBeenCalledWith(codex, runPriorities.chat, 1);
    expect(next).toEqual({});

    first.release({ outcome: "operation.completed" });
    await flush();
    expect(next.value).toBeDefined();
    next.value!.release(done);
  });

  it("waits through cooldown and holds the half-open place under the original lease", async () => {
    const queue = new ModelQueue(() => ({ ...fixed(2), fixed: true }));
    const first = await queue.acquire(codex, run("first"), signal);
    first.suspend();
    queue.observe(codex, { type: "overload", reason: "rate_limit" });

    const resuming = first.resume();
    const resumed = track(resuming.then(() => true));
    const next = track(queue.acquire(codex, run("next"), signal));
    await vi.advanceTimersByTimeAsync(4_999);
    expect(resumed.value).toBeUndefined();
    expect(next.value).toBeUndefined();
    await vi.advanceTimersByTimeAsync(1);
    expect(resumed.value).toBe(true);
    expect(next.value).toBeUndefined();

    first.release({ outcome: "operation.completed" });
    await flush();
    expect(next.value).toBeDefined();
    next.value!.release(done);
  });
});

describe("ModelQueue chain steps", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  const step = (chain: AbortController, key: string) => ({
    ...call("memory", key),
    chain: chain.signal,
  });

  it("starts a chain's next step before waiting work of its priority on a one-place endpoint", async () => {
    const queue = new ModelQueue(() => fixed(1));
    const a = new AbortController();
    const b = new AbortController();
    const a1 = await queue.acquire(codex, step(a, "a1"), signal);
    const b1 = track(queue.acquire(codex, step(b, "b1"), signal));
    const lower = track(queue.acquire(codex, call("wiki"), signal));
    await flush();

    // The place waits for the step the chain asks for after reading a1.
    a1.release(done);
    await flush();
    expect(b1.value).toBeUndefined();
    const a2 = track(queue.acquire(codex, step(a, "a2"), signal));
    await flush();
    expect(a2.value).toBeDefined();
    expect(b1.value).toBeUndefined();

    // The ended chain keeps nothing; the others follow in their order.
    a2.value!.release(done);
    a.abort();
    await flush();
    expect(b1.value).toBeDefined();
    expect(lower.value).toBeUndefined();
    b1.value!.release(done);
    b.abort();
    await flush();
    expect(lower.value).toBeDefined();
  });

  it("scans past a warm-blocked peer for a matching BYOK chain", async () => {
    const queue = new ModelQueue(() => ({
      initial: 1,
      max: 8,
      strategy: "batch_tps",
    }));
    const a = new AbortController(),
      b = new AbortController();
    const first = await queue.acquire(codex, step(a, "first"), signal);
    const peer = track(queue.acquire(codex, step(b, "other"), signal));
    const continuation = track(queue.acquire(codex, step(a, "next"), signal));
    first.release(done);
    await flush();
    expect(peer.value).toBeUndefined();
    expect(continuation.value).toBeDefined();
    continuation.value!.release(done);
    await vi.advanceTimersByTimeAsync(CHAIN_NEXT_STEP_MS);
    expect(peer.value).toBeDefined();
    peer.value!.release(done);
  });

  it("returns peers to FIFO after a chat takes over a chain's warm place", async () => {
    const queue = new ModelQueue(() => fixed(1));
    const a = new AbortController();
    const a1 = await queue.acquire(codex, step(a, "a1"), signal);
    const other = track(queue.acquire(codex, call("memory", "other"), signal));
    const chat = track(queue.acquire(codex, run(), signal));
    await flush();
    a1.release(done);
    await flush();
    expect(chat.value).toBeDefined();
    const a2 = track(queue.acquire(codex, step(a, "a2"), signal));
    // The chat runs longer than the place is kept for a step not yet asked.
    await vi.advanceTimersByTimeAsync(CHAIN_NEXT_STEP_MS * 5);
    chat.value!.release(done);
    await flush();
    expect(other.value).toBeDefined();
    expect(a2.value).toBeUndefined();
    other.value!.release(done);
    await flush();
    expect(a2.value).toBeDefined();
    a2.value!.release(done);
  });

  it("removes an aborted chain waiter after another chat takes over", async () => {
    const queue = new ModelQueue(() => fixed(1));
    const a = new AbortController();
    const a1 = await queue.acquire(codex, step(a, "a1"), signal);
    const other = track(queue.acquire(codex, call("memory", "other"), signal));
    const chat = track(queue.acquire(codex, run(), signal));
    await flush();
    a1.release(done);
    const stop = new AbortController();
    const a2 = track(queue.acquire(codex, step(a, "a2"), stop.signal));
    await vi.advanceTimersByTimeAsync(CHAIN_NEXT_STEP_MS * 5);
    stop.abort(new Error("stopped"));
    chat.value!.release(done);
    await flush();
    expect(a2.error).toBeDefined();
    expect(other.value).toBeDefined();
  });

  it("frees the kept place when the Computer disconnects", async () => {
    const queue = new ModelQueue(() => fixed(1));
    const a = new AbortController();
    const a1 = await queue.acquire(codex, step(a, "a1"), signal);
    a1.release(done);
    queue.rejectWaiters(codex.computerId, new Error("offline"));
    const other = track(queue.acquire(codex, call("memory", "other"), signal));
    await flush();
    expect(other.value).toBeDefined();
  });

  it("admits a peer to the cold place while the chain keeps its warm place", async () => {
    const queue = new ModelQueue(() => fixed(2));
    const a = new AbortController();
    const a1 = await queue.acquire(codex, step(a, "a1"), signal);
    const other = track(queue.acquire(codex, call("memory", "other"), signal));
    await flush();
    expect(other.value).toBeUndefined();
    a1.release(done);
    const a2 = track(queue.acquire(codex, step(a, "a2"), signal));
    await flush();
    expect(other.value).toBeDefined();
    expect(a2.value).toBeUndefined();
    other.value!.release(done);
    await flush();
    expect(a2.value).toBeDefined();
    a2.value!.release(done);
  });

  it("frees the kept place when the chain does not ask for a step in time", async () => {
    const queue = new ModelQueue(() => fixed(1));
    const a = new AbortController();
    const a1 = await queue.acquire(codex, step(a, "a1"), signal);
    const other = track(queue.acquire(codex, call("memory", "other"), signal));
    a1.release(done);
    await vi.advanceTimersByTimeAsync(CHAIN_NEXT_STEP_MS - 1);
    expect(other.value).toBeUndefined();
    await vi.advanceTimersByTimeAsync(1);
    expect(other.value).toBeDefined();
  });

  it("keeps no place after a step that did not complete, or beside a second background place", async () => {
    const one = new ModelQueue(() => fixed(1));
    const a = new AbortController();
    const failed = await one.acquire(codex, step(a, "a1"), signal);
    const afterFailure = track(one.acquire(codex, call("memory", "w"), signal));
    failed.release({ outcome: "failed" });
    await flush();
    expect(afterFailure.value).toBeDefined();

    const two = new ModelQueue(() => fixed(3));
    const first = await two.acquire(codex, step(a, "a1"), signal);
    const second = await two.acquire(codex, step(a, "a1b"), signal);
    const waiting = track(two.acquire(codex, call("memory", "w"), signal));
    await flush();
    expect(waiting.value).toBeUndefined();
    first.release(done);
    await flush();
    expect(waiting.value).toBeDefined();
    second.release(done);
  });

  it("waits for a protected chain place before starting a latency probe", async () => {
    let now = 0;
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 4 }),
      () => now,
    );
    // Establish lone-unit baseline so the next pair of background waiters triggers a probe.
    for (let i = 0; i < 3; i += 1) {
      const bg = await queue.acquire(
        codex,
        call("memory", `base-${i}`),
        signal,
      );
      now += 10_000;
      queue.observe(codex, callLatency(500));
      bg.release(done);
    }

    const a = new AbortController();
    const a1 = await queue.acquire(codex, step(a, "a1"), signal);
    a1.release(done);
    await flush();

    // Both calls are ready for a probe once the chain's warm place expires.
    const p1 = track(queue.acquire(codex, call("memory", "p1"), signal));
    const p2 = track(queue.acquire(codex, call("memory", "p2"), signal));
    await flush();
    expect(p1.value).toBeUndefined();
    expect(p2.value).toBeUndefined();
    now += CHAIN_NEXT_STEP_MS;
    await vi.advanceTimersByTimeAsync(CHAIN_NEXT_STEP_MS);
    expect(p1.value).toBeDefined();
    expect(p2.value).toBeDefined();
    p1.value!.release(done);
    p2.value!.release(done);
  });

  it("never keeps a place for an interactive chain", async () => {
    const queue = new ModelQueue(() => fixed(1));

    const askChain = new AbortController();
    const ask1 = await queue.acquire(
      codex,
      { ...call("voice_ask", "ask-1"), chain: askChain.signal },
      signal,
    );
    const waitingChat = track(queue.acquire(codex, run("chat-wait"), signal));
    await flush();
    expect(waitingChat.value).toBeUndefined();

    // Interactive chains release immediately so waiting chat is never delayed by CHAIN_NEXT_STEP_MS.
    ask1.release(done);
    await flush();
    expect(waitingChat.value).toBeDefined();
    waitingChat.value!.release(done);
    await flush();

    const chatChain = new AbortController();
    const chat1 = await queue.acquire(
      codex,
      { ...run("chat-1"), chain: chatChain.signal },
      signal,
    );
    const chat2 = track(queue.acquire(codex, run("chat-2"), signal));
    await flush();
    expect(chat2.value).toBeUndefined();

    chat1.release(done);
    await flush();
    expect(chat2.value).toBeDefined();
    chat2.value!.release(done);
  });

  it("releases a kept place when BYOK overload activates a cooldown gate", async () => {
    const pi: ModelEndpoint = { computerId: "runner-local", runtimeType: "pi" };
    const queue = new ModelQueue(() => ({ initial: 1, max: 1, fixed: true }));
    const a = new AbortController();
    const a1 = await queue.acquire(pi, step(a, "a1"), signal);
    a1.release(done);
    await flush();

    // Overload during the kept-place window clears the kept place and opens cooldown.
    queue.observe(pi, { type: "overload", reason: "rate_limit" });
    const peer = track(queue.acquire(pi, call("memory", "peer"), signal));
    await flush();
    expect(peer.value).toBeUndefined();

    // Once the 5s cooldown expires, peer runs immediately as the half-open recovery probe.
    await vi.advanceTimersByTimeAsync(5_000);
    expect(peer.value).toBeDefined();
    peer.value!.release(done);
  });

  it("starts BYOK baseline and trial cohorts after chain protection expires", async () => {
    const pi: ModelEndpoint = { computerId: "runner-local", runtimeType: "pi" };
    const queue = new ModelQueue(() => ({
      initial: 1,
      max: 4,
      strategy: "batch_tps",
    }));
    const batchKey = "memory|localmodels-byok/demo|chain";
    const batchWork = (key: string) => ({
      ...call("memory", key),
      batchKey,
    });
    const batchSignal = (latencyMs: number) => ({
      type: "latency" as const,
      source: "call" as const,
      latencyMs,
      endedMsAgo: 0,
      workTokens: 1_500,
      batchKey,
      inputTokens: 500,
      outputTokens: 100,
    });

    // Chain a holds a kept place at L=1, then a comparable baseline pair arrives immediately.
    const a = new AbortController();
    const a1 = await queue.acquire(pi, step(a, "a1"), signal);
    a1.release(done);
    await flush();

    const b1 = track(queue.acquire(pi, batchWork("b1"), signal));
    const b2 = track(queue.acquire(pi, batchWork("b2"), signal));
    await flush();
    expect(b1.value).toBeUndefined();
    expect(b2.value).toBeUndefined();
    await vi.advanceTimersByTimeAsync(CHAIN_NEXT_STEP_MS);
    expect(b1.value).toBeDefined();
    expect(b2.value).toBeUndefined();

    await vi.advanceTimersByTimeAsync(1_000);
    queue.observe(pi, batchSignal(1_000), { deferDrain: true });
    b1.value!.release(done);
    await flush();
    expect(b2.value).toBeDefined();

    await vi.advanceTimersByTimeAsync(1_000);
    queue.observe(pi, batchSignal(1_000), { deferDrain: true });
    b2.value!.release(done);
    await flush();

    // Re-arm kept place for chain a, then a comparable trial pair arrives and runs concurrently at L=2.
    const a2 = await queue.acquire(pi, step(a, "a2"), signal);
    a2.release(done);
    await flush();

    const t1 = track(queue.acquire(pi, batchWork("t1"), signal));
    const t2 = track(queue.acquire(pi, batchWork("t2"), signal));
    await flush();
    expect(t1.value).toBeUndefined();
    expect(t2.value).toBeUndefined();
    await vi.advanceTimersByTimeAsync(CHAIN_NEXT_STEP_MS);
    expect(t1.value).toBeDefined();
    expect(t2.value).toBeDefined();
    t1.value!.release(done);
    t2.value!.release(done);
  });

  it("does not admit a waiter sharing an aborting parent signal when the kept chain aborts first", async () => {
    const queue = new ModelQueue(() => fixed(1));
    const parent = new AbortController();
    const chainA = new AbortController();
    parent.signal.addEventListener(
      "abort",
      () => chainA.abort(parent.signal.reason),
      {
        once: true,
      },
    );

    // Register chainA's kept-place abort listener before the waiter listens to parent.signal.
    const a1 = await queue.acquire(codex, step(chainA, "a1"), parent.signal);
    a1.release(done);
    await flush();

    const waiter = track(
      queue.acquire(codex, call("memory", "shared-waiter"), parent.signal),
    );
    await flush();
    expect(waiter.value).toBeUndefined();

    const reason = new Error("parent canceled");
    parent.abort(reason);
    await flush();
    expect(waiter.value).toBeUndefined();
    expect(waiter.error).toBe(reason);

    // Endpoint stays idle with no leaked slot; a fresh waiter is admitted immediately.
    const fresh = track(queue.acquire(codex, call("memory", "fresh"), signal));
    await flush();
    expect(fresh.value).toBeDefined();
    fresh.value!.release(done);
  });

  it("does not admit sibling chains or start a phantom probe wave when a shared generation aborts", async () => {
    vi.stubEnv("AGENT_LOG_LEVEL", "info");
    setAgentLogOptions({ format: "json" });
    const output = vi.spyOn(console, "log").mockImplementation(() => {});
    try {
      let now = 0;
      const queue = new ModelQueue(
        () => ({ initial: 1, max: 4 }),
        () => now,
      );
      // Establish baseline, then fail one probe to put probing on a 5-minute ceiling cooldown.
      for (let i = 0; i < 3; i += 1) {
        const bg = await queue.acquire(codex, call("memory", `b-${i}`), signal);
        now += 10_000;
        queue.observe(codex, callLatency(500));
        bg.release(done);
      }
      const p1 = await queue.acquire(codex, call("memory", "fail-1"), signal);
      const p2 = track(queue.acquire(codex, call("memory", "fail-2"), signal));
      await flush();
      expect(p2.value).toBeDefined();
      now += 20_000;
      queue.observe(codex, callLatency(1_000));
      p1.release(done);
      p2.value!.release(done);
      await flush();
      output.mockClear();

      // Move to 10ms before the 5-minute ceiling cooldown expires.
      now += 300_000 - 10;
      const generation = new AbortController();
      const chainA = new AbortController();
      const chainB = new AbortController();
      const chainC = new AbortController();
      generation.signal.addEventListener(
        "abort",
        () => chainA.abort(generation.signal.reason),
        { once: true },
      );
      generation.signal.addEventListener(
        "abort",
        () => chainB.abort(generation.signal.reason),
        { once: true },
      );
      generation.signal.addEventListener(
        "abort",
        () => chainC.abort(generation.signal.reason),
        { once: true },
      );

      const a1 = await queue.acquire(codex, step(chainA, "a1"), chainA.signal);
      a1.release(done);
      await flush();

      // Both sibling chains wait behind chainA while probing is still 10ms away.
      const b1 = track(queue.acquire(codex, step(chainB, "b1"), chainB.signal));
      const c1 = track(queue.acquire(codex, step(chainC, "c1"), chainC.signal));
      await flush();
      expect(b1.value).toBeUndefined();
      expect(c1.value).toBeUndefined();

      // Advance past probe eligibility (still well within CHAIN_NEXT_STEP_MS), then abort generation.
      now += 20;
      const reason = new Error("generation replaced");
      generation.abort(reason);
      await flush();

      expect(b1.value).toBeUndefined();
      expect(c1.value).toBeUndefined();
      expect(b1.error).toBe(reason);
      expect(c1.error).toBe(reason);

      const events = output.mock.calls
        .map(([line]) => JSON.parse(String(line)) as { event?: string })
        .filter((entry) => entry.event === "model_queue.probe_started");
      expect(events).toEqual([]);

      // Fresh background work still runs cleanly with no leaked probe or slot.
      const fresh = track(
        queue.acquire(codex, call("memory", "after"), signal),
      );
      await flush();
      expect(fresh.value).toBeDefined();
      fresh.value!.release(done);
    } finally {
      setAgentLogOptions();
      vi.unstubAllEnvs();
      output.mockRestore();
    }
  });

  it("does not admit a sibling chain's step whose own signal aborts after its chain's", async () => {
    const queue = new ModelQueue(() => ({ initial: 1, max: 1 }));
    const generation = new AbortController();
    const chainA = new AbortController();
    const chainB = new AbortController();
    const chainC = new AbortController();
    // As a chain's later steps do, each step waits on its own signal, which
    // aborts a microtask after the chain's.
    const stepSignal = (chain: AbortController) => {
      const own = new AbortController();
      chain.signal.addEventListener(
        "abort",
        () => queueMicrotask(() => own.abort(chain.signal.reason)),
        { once: true },
      );
      return own.signal;
    };
    for (const chain of [chainA, chainB, chainC]) {
      generation.signal.addEventListener(
        "abort",
        () => chain.abort(generation.signal.reason),
        { once: true },
      );
    }
    const wait = (chain: AbortController, id: string) =>
      track(queue.acquire(codex, step(chain, id), stepSignal(chain)));

    const a1 = await queue.acquire(codex, step(chainA, "a1"), chainA.signal);
    a1.release(done);
    await flush();
    const b2 = wait(chainB, "b2");
    const c2 = wait(chainC, "c2");
    await flush();
    expect(b2.value).toBeUndefined();
    expect(c2.value).toBeUndefined();

    const reason = new Error("generation replaced");
    generation.abort(reason);
    await flush();

    expect(b2.value).toBeUndefined();
    expect(c2.value).toBeUndefined();
    expect(b2.error).toBe(reason);
    expect(c2.error).toBe(reason);

    const fresh = track(queue.acquire(codex, call("memory", "after"), signal));
    await flush();
    expect(fresh.value).toBeDefined();
    fresh.value!.release(done);
  });

  it("prunes an idle BYOK endpoint state when overload clears its kept place", async () => {
    const pi: ModelEndpoint = { computerId: "runner-local", runtimeType: "pi" };
    const queue = new ModelQueue(() => ({ initial: 1, max: 1, fixed: true }));
    const a = new AbortController();
    const a1 = await queue.acquire(pi, step(a, "a1"), signal);
    a1.release(done);
    await flush();

    // No waiters exist; overload clears kept place and prunes idle state while retaining the cooldown gate.
    queue.observe(pi, { type: "overload", reason: "rate_limit" });
    await vi.advanceTimersByTimeAsync(CHAIN_NEXT_STEP_MS);

    // A waiter arriving during the remaining 4s cooldown is still held by the gate.
    const peer = track(queue.acquire(pi, call("memory", "peer"), signal));
    await flush();
    expect(peer.value).toBeUndefined();

    // Once the 5s cooldown expires, peer runs immediately as the half-open probe.
    await vi.advanceTimersByTimeAsync(4_000);
    expect(peer.value).toBeDefined();
    peer.value!.release(done);
  });
});

describe("ModelQueue limit", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  const pinnedTwo = () => ({ ...fixed(2), pinned: true });

  it("admits a task beside chat even behind a cap-blocked document of the same rank", async () => {
    const queue = new ModelQueue(pinnedTwo);
    const chat = await queue.acquire(codex, run(), signal);
    const doc = track(queue.acquire(codex, documentRun, signal));
    const delegated = track(queue.acquire(codex, task, signal));
    await flush();
    expect(doc.value).toBeUndefined();
    expect(delegated.value).toBeDefined();
    delegated.value!.release(done);
    await flush();
    expect(doc.value).toBeUndefined();
    chat.release(done);
    await flush();
    expect(doc.value).toBeDefined();
    doc.value!.release(done);
  });

  it.each(["chat", "routine", "follow_up"] as const)(
    "fills two verified places with tasks and yields one for %s",
    async (kind) => {
      const yieldFor = vi.fn();
      const queue = new ModelQueue(pinnedTwo, Date.now, yieldFor);
      const first = await queue.acquire(codex, task, signal);
      const second = track(queue.acquire(codex, task, signal));
      await flush();
      expect(second.value).toBeDefined();
      expect(yieldFor).not.toHaveBeenCalled();
      const peer = track(queue.acquire(codex, task, signal));
      const priority = runPriorities[kind];
      const incoming = track(
        queue.acquire(codex, { kind, priority, key: kind }, signal),
      );
      await flush();
      expect(priority).toBeLessThan(task.priority);
      expect(yieldFor).toHaveBeenCalledExactlyOnceWith(codex, priority, 1);
      expect(incoming.value).toBeUndefined();
      first.release({ outcome: "operation.cancelled" });
      await flush();
      expect(incoming.value).toBeDefined();
      expect(peer.value).toBeUndefined();
      second.value!.release(done);
      incoming.value!.release(done);
      await flush();
      peer.value!.release(done);
    },
  );

  it("keeps the tenth subscription place available for interactive work", async () => {
    const queue = new ModelQueue(() =>
      endpointConcurrency([{ link: "subscription" }]),
    );
    const tasks = await Promise.all(
      Array.from({ length: 9 }, () => queue.acquire(codex, task, signal)),
    );
    const tenth = track(queue.acquire(codex, task, signal));
    const chat = track(queue.acquire(codex, run(), signal));
    await flush();
    expect(tenth.value).toBeUndefined();
    expect(chat.value).toBeDefined();
    for (const lease of tasks) lease.release(done);
    chat.value!.release(done);
    await flush();
    tenth.value!.release(done);
  });

  it("retains the interactive reserve for tasks on an adaptive BYOK lane", async () => {
    const queue = new ModelQueue(() => ({
      initial: 2,
      max: 8,
      strategy: "batch_tps",
    }));
    const active = await queue.acquire(codex, task, signal);
    const waiting = track(queue.acquire(codex, task, signal));
    const chat = track(queue.acquire(codex, run(), signal));
    await flush();
    expect(waiting.value).toBeUndefined();
    expect(chat.value).toBeDefined();
    active.release(done);
    chat.value!.release(done);
    await flush();
    expect(waiting.value).toBeDefined();
    waiting.value!.release(done);
  });

  it("leaves the last place to a Run once background work could take it", async () => {
    const queue = new ModelQueue(() => fixed(2));
    await queue.acquire(codex, call("wiki", "w1"), signal);
    const wiki = track(queue.acquire(codex, call("wiki", "w2"), signal));
    const chat = track(queue.acquire(codex, run(), signal));
    await flush();
    expect(wiki.value).toBeUndefined();
    expect(chat.value).toBeDefined();

    // With one place, background work still runs.
    const single = new ModelQueue(() => fixed(1));
    expect(await single.acquire(claude, call("wiki"), signal)).toBeDefined();
  });

  it("admits only interactive work above soft, including when chat occupies an ordinary place", async () => {
    const queue = new ModelQueue(() => fixed(3));
    const routine = await queue.acquire(
      codex,
      { kind: "routine", priority: runPriorities.routine, key: "r" },
      signal,
    );
    const chat = await queue.acquire(codex, run(), signal);
    const task = track(
      queue.acquire(
        codex,
        { kind: "task", priority: runPriorities.task, key: "t" },
        signal,
      ),
    );
    const doc = track(
      queue.acquire(
        codex,
        { kind: "document", priority: runPriorities.document, key: "d" },
        signal,
      ),
    );
    const ask = await queue.acquire(codex, call("voice_ask"), signal);
    const next = track(queue.acquire(codex, run(), signal));
    await flush();
    expect([task.value, doc.value, next.value]).toEqual([
      undefined,
      undefined,
      undefined,
    ]);
    ask.release(done);
    await flush();
    expect(next.value).toBeDefined();
    chat.release(done);
    await flush();
    expect(task.value).toBeUndefined();
    routine.release(done);
    await flush();
    expect(task.value).toBeDefined();
    expect(doc.value).toBeUndefined();
  });

  it("asks a lower Run to yield whenever interactive work first in line cannot start", async () => {
    const asked = vi.fn();
    const queue = new ModelQueue(() => fixed(2), Date.now, asked);
    const task = await queue.acquire(
      codex,
      { kind: "task", priority: runPriorities.task, key: "t" },
      signal,
    );
    const chat = await queue.acquire(codex, run(), signal);
    const wiki = track(queue.acquire(codex, call("wiki"), signal));
    await flush();
    expect(asked).not.toHaveBeenCalled();
    const notes = track(queue.acquire(codex, call("meeting_notes"), signal));
    await flush();
    expect(asked).toHaveBeenLastCalledWith(
      codex,
      modelCallPolicies.meeting_notes.priority,
      1,
    );
    task.release(done);
    await flush();
    expect(notes.value).toBeDefined();
    expect(wiki.value).toBeUndefined();
    asked.mockClear();
    notes.value!.release(done);
    chat.release(done);
    await flush();
    expect(wiki.value).toBeDefined();
    expect(asked).not.toHaveBeenCalled();
  });

  it("lets every Meta Run take the last place before Tasks and Documents", async () => {
    const asked = vi.fn();
    const queue = new ModelQueue(() => fixed(2), Date.now, asked);
    await queue.acquire(
      codex,
      { kind: "task", priority: runPriorities.task, key: "t1" },
      signal,
    );
    const task = track(
      queue.acquire(
        codex,
        { kind: "task", priority: runPriorities.task, key: "t2" },
        signal,
      ),
    );
    const followUp = track(
      queue.acquire(
        codex,
        { kind: "follow_up", priority: runPriorities.follow_up, key: "f" },
        signal,
      ),
    );
    await flush();
    expect(task.value).toBeUndefined();
    expect(followUp.value).toBeDefined();
    const routine = track(
      queue.acquire(
        codex,
        { kind: "routine", priority: runPriorities.routine, key: "r" },
        signal,
      ),
    );
    await flush();
    expect(routine.value).toBeUndefined();
    // Waiting Meta work asks for a yield; only a lower Run gives one.
    expect(asked).toHaveBeenLastCalledWith(codex, runPriorities.routine, 1);
  });

  it("moves a waiting Run up when its priority rises, in arrival order within it", async () => {
    const asked = vi.fn();
    const queue = new ModelQueue(() => fixed(1), Date.now, asked);
    const holder = await queue.acquire(
      codex,
      { kind: "proactive", priority: runPriorities.proactive, key: "p" },
      signal,
    );
    const routine = track(
      queue.acquire(
        codex,
        { kind: "routine", priority: runPriorities.routine, key: "r" },
        signal,
      ),
    );
    const priority = new RunPriority(runPriorities.follow_up);
    const followUp = track(
      queue.acquire(codex, { kind: "follow_up", priority, key: "f" }, signal),
    );
    const chat = track(queue.acquire(codex, run("c"), signal));
    await flush();
    expect(asked).toHaveBeenLastCalledWith(codex, runPriorities.chat, 1);
    asked.mockClear();

    priority.raise(runPriorities.chat);
    expect(asked).toHaveBeenLastCalledWith(codex, runPriorities.chat, 1);
    holder.release(done);
    await flush();
    expect(followUp.value).toBeDefined();
    expect([routine.value, chat.value]).toEqual([undefined, undefined]);
    followUp.value!.release(done);
    await flush();
    expect(chat.value).toBeDefined();
    expect(routine.value).toBeUndefined();

    // A raise after admission changes nothing in the queue.
    priority.raise(0);
    chat.value!.release(done);
    await flush();
    expect(routine.value).toBeDefined();
  });

  it("logs once who holds the places when interactive work waits too long", async () => {
    vi.stubEnv("AGENT_LOG_LEVEL", "info");
    setAgentLogOptions({ format: "json" });
    const output = vi.spyOn(console, "warn").mockImplementation(() => {});
    const holders = [{ operation_id: "op-task", yield_blocker: "interaction" }];
    const queue = new ModelQueue(
      () => fixed(1),
      Date.now,
      () => undefined,
      () => holders,
    );
    try {
      const task = await queue.acquire(
        codex,
        { kind: "task", priority: runPriorities.task, key: "t" },
        signal,
      );
      const priority = new RunPriority(runPriorities.task);
      const waiting = track(
        queue.acquire(codex, { kind: "task", priority, key: "w" }, signal),
      );
      await vi.advanceTimersByTimeAsync(INTERACTIVE_STALL_MS);
      const stalls = () =>
        output.mock.calls
          .map(([line]) => JSON.parse(String(line)))
          .filter((entry) => entry.event === "model_queue.interactive_waiting");
      expect(stalls()).toEqual([]);
      priority.raise(runPriorities.chat);
      await vi.advanceTimersByTimeAsync(INTERACTIVE_STALL_MS * 3);
      expect(stalls()).toEqual([
        expect.objectContaining({
          kind: "task",
          priority: runPriorities.chat,
          waited_ms: INTERACTIVE_STALL_MS * 2,
          active: 1,
          holders,
        }),
      ]);
      task.release(done);
      await flush();
      waiting.value!.release(done);
    } finally {
      setAgentLogOptions();
      vi.unstubAllEnvs();
      output.mockRestore();
    }
  });

  it("promotes confirmed concurrency only through silent background probes, never on interactive work alone", async () => {
    let now = 0;
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 3 }),
      () => now,
    );
    // Interactive work alone stays at the confirmed limit of one.
    const chatA = await queue.acquire(codex, run("a"), signal);
    const chatB = track(queue.acquire(codex, run("b"), signal));
    for (let i = 0; i < 4; i++) {
      now += 10_000;
      queue.observe(codex, latency(500));
    }
    await flush();
    expect(chatB.value).toBeUndefined();
    chatA.release(done);
    await flush();
    chatB.value!.release(done);
    await flush();

    // Three lone background calls establish the baseline.
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(codex, call("wiki", `b${i}`), signal);
      now += 10_000;
      queue.observe(codex, callLatency(500));
      bg.release(done);
    }

    // Two waiting background calls trigger a silent probe for two and promote
    // once both stay within 1.3x of the baseline.
    const p1 = await queue.acquire(codex, call("wiki", "p1"), signal);
    const p2 = track(queue.acquire(codex, call("wiki", "p2"), signal));
    await flush();
    expect(p2.value).toBeDefined();
    now += 10_000;
    queue.observe(codex, callLatency(550));
    p1.release(done);
    queue.observe(codex, callLatency(580));
    p2.value!.release(done);
    await flush();

    // Confirmed limit is now two: background alone still leaves the last place
    // free for chat, and chat starts right alongside one running background call.
    const bg1 = await queue.acquire(codex, call("wiki", "s1"), signal);
    const bg2 = track(queue.acquire(codex, call("wiki", "s2"), signal));
    const chat = track(queue.acquire(codex, run("c"), signal));
    await flush();
    expect(bg2.value).toBeUndefined();
    expect(chat.value).toBeDefined();
    bg1.release(done);
    await flush();
    // While chat holds the single slot at confirmed limit 2, background waits.
    expect(bg2.value).toBeUndefined();
    chat.value!.release(done);
    await flush();
    expect(bg2.value).toBeDefined();
    bg2.value!.release(done);
  });

  it("fast-fails a slow probe and keeps confirmed concurrency at one for a single-concurrency endpoint", async () => {
    let now = 0;
    const asked = vi.fn();
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 4 }),
      () => now,
      asked,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(codex, call("memory", `b${i}`), signal);
      now += 10_000;
      queue.observe(codex, callLatency(500));
      bg.release(done);
    }

    // Probe for two starts with two background calls.
    const p1 = await queue.acquire(codex, call("memory", "p1"), signal);
    const p2 = track(queue.acquire(codex, call("memory", "p2"), signal));
    const p3 = track(queue.acquire(codex, call("memory", "p3"), signal));
    await flush();
    expect(p2.value).toBeDefined();
    expect(p3.value).toBeUndefined();

    // First sample > 1.8x fails the probe immediately without waiting for more.
    now += 20_000;
    queue.observe(codex, callLatency(1_000));
    p1.release(done);
    await flush();
    // p3 does not start while p2 drains because the probe failed back to one.
    expect(p3.value).toBeUndefined();
    p2.value!.release(done);
    await flush();
    expect(p3.value).toBeDefined();

    // Chat arriving while p3 runs sees confirmed limit 1 and asks p3 to yield.
    const chat = track(queue.acquire(codex, run("chat"), signal));
    await flush();
    expect(chat.value).toBeUndefined();
    expect(asked).toHaveBeenLastCalledWith(codex, runPriorities.chat, 1);
  });

  it("records a ceiling on a two-call FIFO burst where the second call drains alone at mean 1.5", async () => {
    let now = 0;
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 3 }),
      () => now,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(codex, call("memory", `b${i}`), signal);
      now += 3_000;
      queue.observe(codex, {
        type: "latency",
        source: "call",
        latencyMs: 3_000,
        endedMsAgo: 0,
        workTokens: 3_000,
      });
      bg.release(done);
    }

    // Two calls start together on a single-slot FIFO server: the first finishes
    // fast at t=3s (mean 2.0), the second waits 3s then runs alone 3s (mean 1.5, 2.0x).
    const p1 = await queue.acquire(codex, call("memory", "p1"), signal);
    const p2 = track(queue.acquire(codex, call("memory", "p2"), signal));
    await flush();
    expect(p2.value).toBeDefined();
    now += 3_000;
    queue.observe(codex, {
      type: "latency",
      source: "call",
      latencyMs: 3_000,
      endedMsAgo: 0,
      workTokens: 3_000,
    });
    p1.release(done);
    now += 3_000;
    queue.observe(codex, {
      type: "latency",
      source: "call",
      latencyMs: 6_000,
      endedMsAgo: 0,
      workTokens: 3_000,
    });
    p2.value!.release(done);
    await flush();

    // Ceiling 2 must be recorded so the very next burst does not immediately re-probe.
    const next1 = await queue.acquire(codex, call("memory", "n1"), signal);
    const next2 = track(queue.acquire(codex, call("memory", "n2"), signal));
    await flush();
    expect(next2.value).toBeUndefined();
    next1.release(done);
  });

  it("rejects a gray-zone probe (1.3x to 1.8x) so confirmed concurrency stays at one", async () => {
    let now = 0;
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 3 }),
      () => now,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(codex, call("memory", `b${i}`), signal);
      now += 10_000;
      queue.observe(codex, callLatency(500));
      bg.release(done);
    }

    const p1 = await queue.acquire(codex, call("memory", "p1"), signal);
    const p2 = track(queue.acquire(codex, call("memory", "p2"), signal));
    await flush();
    expect(p2.value).toBeDefined();
    // Both samples are 1.5x slower (between 1.3 and 1.8): probe fails.
    now += 15_000;
    queue.observe(codex, callLatency(750));
    p1.release(done);
    queue.observe(codex, callLatency(750));
    p2.value!.release(done);
    await flush();

    // Confirmed limit stays one: two chats serialize.
    const c1 = await queue.acquire(codex, run("c1"), signal);
    const c2 = track(queue.acquire(codex, run("c2"), signal));
    await flush();
    expect(c2.value).toBeUndefined();
    c1.release(done);
  });

  it("aborts a probe when interactive work resumes and asks the probing calls to yield", async () => {
    let now = 0;
    const asked = vi.fn();
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 3 }),
      () => now,
      asked,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(codex, call("memory", `b${i}`), signal);
      now += 10_000;
      queue.observe(codex, callLatency(500));
      bg.release(done);
    }

    const chat = await queue.acquire(codex, run("chat"), signal);
    chat.suspend();
    const p1 = await queue.acquire(codex, call("memory", "p1"), signal);
    const p2 = track(queue.acquire(codex, call("memory", "p2"), signal));
    await flush();
    expect(p2.value).toBeDefined();

    const resuming = chat.resume();
    const resumed = track(resuming.then(() => true));
    await flush();
    expect(resumed.value).toBeUndefined();
    expect(asked).toHaveBeenLastCalledWith(codex, runPriorities.chat, 2);

    p1.release(done);
    await flush();
    expect(resumed.value).toBeUndefined();
    p2.value!.release(done);
    await flush();
    expect(resumed.value).toBe(true);
    chat.release(done);
    await flush();

    // Aborting for interactive work sets no ceiling, so background can probe right after.
    const q1 = await queue.acquire(codex, call("memory", "q1"), signal);
    const q2 = track(queue.acquire(codex, call("memory", "q2"), signal));
    await flush();
    expect(q2.value).toBeDefined();
    q1.release(done);
    q2.value!.release(done);
  });

  it("aborts a probe and trims calls above the confirmed limit when a Task or compaction arrives", async () => {
    let now = 0;
    const asked = vi.fn();
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 3 }),
      () => now,
      asked,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(codex, call("memory", `b${i}`), signal);
      now += 10_000;
      queue.observe(codex, callLatency(500));
      bg.release(done);
    }

    const p1 = await queue.acquire(codex, call("memory", "p1"), signal);
    const p2 = track(queue.acquire(codex, call("memory", "p2"), signal));
    await flush();
    expect(p2.value).toBeDefined();

    // Task (priority 12) aborts the probe and trims the one excess probing call,
    // leaving one call at the confirmed limit of one.
    const task = track(
      queue.acquire(
        codex,
        { kind: "task", priority: runPriorities.task, key: "t1" },
        signal,
      ),
    );
    await flush();
    expect(task.value).toBeUndefined();
    expect(asked).toHaveBeenLastCalledWith(codex, runPriorities.task, 1);

    asked.mockClear();
    p2.value!.release(done);
    await flush();
    // At the confirmed limit of one, Task waits for the remaining call without yielding it.
    expect(task.value).toBeUndefined();
    expect(asked).not.toHaveBeenCalled();

    p1.release(done);
    await flush();
    expect(task.value).toBeDefined();
    task.value!.release(done);
    await flush();

    // Promote confirmed limit to 2, then abort a probe for 3 with a Task:
    // steady-state cap at confirmed 2 is softLimit(2) = 1, so two excess
    // probing calls are trimmed and Task enters once the single remaining call finishes.
    const a1 = await queue.acquire(codex, call("memory", "a1"), signal);
    const a2 = track(queue.acquire(codex, call("memory", "a2"), signal));
    await flush();
    now += 10_000;
    queue.observe(codex, callLatency(500));
    a1.release(done);
    queue.observe(codex, callLatency(500));
    a2.value!.release(done);
    await flush();

    const r1 = await queue.acquire(codex, call("wiki", "r1"), signal);
    const r2 = track(queue.acquire(codex, call("wiki", "r2"), signal));
    const r3 = track(queue.acquire(codex, call("wiki", "r3"), signal));
    await flush();
    expect(r2.value).toBeDefined();
    expect(r3.value).toBeDefined();

    asked.mockClear();
    const task2 = track(
      queue.acquire(
        codex,
        { kind: "task", priority: runPriorities.task, key: "t2" },
        signal,
      ),
    );
    await flush();
    expect(task2.value).toBeUndefined();
    expect(asked).toHaveBeenLastCalledWith(codex, runPriorities.task, 2);

    asked.mockClear();
    r3.value!.release(done);
    await flush();
    expect(asked).toHaveBeenLastCalledWith(codex, runPriorities.task, 1);

    asked.mockClear();
    r2.value!.release(done);
    await flush();
    expect(task2.value).toBeUndefined();
    expect(asked).not.toHaveBeenCalled();

    r1.release(done);
    await flush();
    expect(task2.value).toBeDefined();
    task2.value!.release(done);
  });

  it("scales past two on pure background work via sequential probes and skips probing when calls cannot yield", async () => {
    let now = 0;
    const cannotYield = new ModelQueue(
      () => ({ initial: 1, max: 4 }),
      () => now,
      undefined,
      undefined,
      () => false,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await cannotYield.acquire(
        codex,
        call("wiki", `n${i}`),
        signal,
      );
      now += 10_000;
      cannotYield.observe(codex, callLatency(500));
      bg.release(done);
    }
    const n1 = await cannotYield.acquire(codex, call("wiki", "x1"), signal);
    const n2 = track(cannotYield.acquire(codex, call("wiki", "x2"), signal));
    await flush();
    expect(n2.value).toBeUndefined();
    n1.release(done);

    // When background calls can yield, pure background probes 1 -> 2 -> 3.
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 4 }),
      () => now,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(codex, call("wiki", `b${i}`), signal);
      now += 10_000;
      queue.observe(codex, callLatency(500));
      bg.release(done);
    }
    // Probe 2 passes.
    const w1 = await queue.acquire(codex, call("wiki", "w1"), signal);
    const w2 = track(queue.acquire(codex, call("wiki", "w2"), signal));
    await flush();
    expect(w2.value).toBeDefined();
    now += 10_000;
    queue.observe(codex, callLatency(520));
    w1.release(done);
    queue.observe(codex, callLatency(520));
    w2.value!.release(done);
    await flush();

    // Probe 3 starts with three background calls and passes.
    const t1 = await queue.acquire(codex, call("wiki", "t1"), signal);
    const t2 = track(queue.acquire(codex, call("wiki", "t2"), signal));
    const t3 = track(queue.acquire(codex, call("wiki", "t3"), signal));
    await flush();
    expect(t2.value).toBeDefined();
    expect(t3.value).toBeDefined();
    now += 10_000;
    queue.observe(codex, callLatency(540));
    t1.release(done);
    queue.observe(codex, callLatency(540));
    t2.value!.release(done);
    queue.observe(codex, callLatency(540));
    t3.value!.release(done);
    await flush();

    // Confirmed limit is now 3: three interactive Runs start at once.
    const r1 = await queue.acquire(codex, run("r1"), signal);
    const r2 = track(queue.acquire(codex, run("r2"), signal));
    const r3 = track(queue.acquire(codex, run("r3"), signal));
    await flush();
    expect(r2.value).toBeDefined();
    expect(r3.value).toBeDefined();
    r1.release(done);
    r2.value!.release(done);
    r3.value!.release(done);
  });

  it("gives a place back when confirmed concurrency slows down and halves it when refused", async () => {
    let now = 0;
    const queue = new ModelQueue(
      () => ({ initial: 2, max: 8 }),
      () => now,
    );
    // Establish run baseline at concurrency 1.
    const first = await queue.acquire(codex, run("a"), signal);
    for (let i = 0; i < 3; i++) {
      now += 10_000;
      queue.observe(codex, latency(500));
    }
    const second = await queue.acquire(codex, run("b"), signal);
    // Two at once take three times as long: back to one.
    for (let i = 0; i < 4; i++) {
      now += 10_000;
      queue.observe(codex, latency(1_500));
    }
    first.release(done);
    const third = track(queue.acquire(codex, run("c"), signal));
    await flush();
    expect(third.value).toBeUndefined();

    second.release(done);
    await flush();
    expect(third.value).toBeDefined();

    const busy = new ModelQueue(() => fixed(10));
    const held = await Promise.all(
      Array.from({ length: 5 }, (_, i) =>
        busy.acquire(claude, run(`h${i}`), signal),
      ),
    );
    busy.observe(claude, { type: "overload" });
    const refused = track(busy.acquire(claude, run("r"), signal));
    await flush();
    // Halved to five, all of them running.
    expect(refused.value).toBeUndefined();
    held[0]!.release(done);
    await flush();
    expect(refused.value).toBeDefined();
  });

  it("judges a lower limit only once the units above it have finished, placing each Run sample by when it was timed", async () => {
    let now = 0;
    const queue = new ModelQueue(
      () => ({ initial: 3, max: 4 }),
      () => now,
    );
    const a = await queue.acquire(codex, run("a"), signal);
    for (let i = 0; i < 3; i++) {
      now += 10_000;
      queue.observe(codex, latency(500));
    }
    const b = await queue.acquire(codex, run("b"), signal);
    const c = await queue.acquire(codex, run("c"), signal);
    // A late-reporting Run timed before b and c started does not count at 3.
    now += 10_000;
    queue.observe(codex, latency(1_500, "run", 10_000));
    // Three at once are slow: drops to two. Three still run, so later slow
    // samples at concurrency 3 say nothing about two.
    for (let i = 0; i < 8; i++) {
      now += 10_000;
      queue.observe(codex, latency(1_500));
    }
    a.release(done);
    b.release(done);
    const d = track(queue.acquire(codex, run("d"), signal));
    await flush();
    expect(d.value).toBeDefined();
    c.release(done);
    d.value!.release(done);
  });

  it("keeps a failed probe as the ceiling and retries it later, waiting longer after each failed retry", async () => {
    let now = 0;
    const minutes = (count: number) => (now += count * 60_000);
    const seconds = (count: number) => (now += count * 1_000);
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 4 }),
      () => now,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(codex, call("wiki", `b${i}`), signal);
      seconds(10);
      queue.observe(codex, callLatency(500));
      bg.release(done);
    }

    // First probe of two is slow -> ceiling = 2, wait 5 minutes.
    const a = await queue.acquire(codex, call("wiki", "a"), signal);
    const b = track(queue.acquire(codex, call("wiki", "b"), signal));
    await flush();
    expect(b.value).toBeDefined();
    seconds(10);
    queue.observe(codex, callLatency(1_500));
    a.release(done);
    b.value!.release(done);
    await flush();

    // Before five minutes, waiting background calls stay at one.
    const c1 = await queue.acquire(codex, call("wiki", "c1"), signal);
    const c2 = track(queue.acquire(codex, call("wiki", "c2"), signal));
    await flush();
    expect(c2.value).toBeUndefined();
    minutes(5);
    seconds(10);
    queue.observe(codex, callLatency(500));
    await flush();
    expect(c2.value).toBeDefined();

    // Retry fails too: the next retry waits ten minutes.
    seconds(10);
    queue.observe(codex, callLatency(1_500));
    c1.release(done);
    c2.value!.release(done);
    await flush();

    const d1 = await queue.acquire(codex, call("wiki", "d1"), signal);
    const d2 = track(queue.acquire(codex, call("wiki", "d2"), signal));
    minutes(5);
    seconds(10);
    queue.observe(codex, callLatency(500));
    await flush();
    expect(d2.value).toBeUndefined();
    minutes(5);
    seconds(10);
    queue.observe(codex, callLatency(500));
    await flush();
    expect(d2.value).toBeDefined();

    // This retry holds: ceiling clears, confirmed becomes 2, and 3 can be probed.
    seconds(10);
    queue.observe(codex, callLatency(500));
    d1.release(done);
    queue.observe(codex, callLatency(500));
    d2.value!.release(done);
    await flush();

    const e1 = await queue.acquire(codex, call("wiki", "e1"), signal);
    const e2 = track(queue.acquire(codex, call("wiki", "e2"), signal));
    const e3 = track(queue.acquire(codex, call("wiki", "e3"), signal));
    await flush();
    expect(e2.value).toBeDefined();
    expect(e3.value).toBeDefined();
    e1.release(done);
    e2.value!.release(done);
    e3.value!.release(done);
  });

  it("keeps a learned limit while the endpoint is idle and starts over when its link changes", async () => {
    let now = 0;
    let range = { initial: 1, max: 4 };
    const queue = new ModelQueue(
      () => range,
      () => now,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(codex, call("wiki", `b${i}`), signal);
      now += 10_000;
      queue.observe(codex, callLatency(500));
      bg.release(done);
    }
    const first = await queue.acquire(codex, call("wiki", "p1"), signal);
    const second = track(queue.acquire(codex, call("wiki", "p2"), signal));
    await flush();
    now += 10_000;
    queue.observe(codex, callLatency(500));
    first.release(done);
    queue.observe(codex, callLatency(500));
    second.value!.release(done);
    await flush();

    const again = await queue.acquire(codex, run("c"), signal);
    const alongside = track(queue.acquire(codex, run("d"), signal));
    await flush();
    expect(alongside.value).toBeDefined();
    again.release(done);
    alongside.value!.release(done);

    range = { initial: 1, max: 8 };
    await queue.acquire(codex, run("e"), signal);
    const reset = track(queue.acquire(codex, run("f"), signal));
    await flush();
    expect(reset.value).toBeUndefined();
  });

  it("refreshes waiters when refreshEndpoint raises endpoint concurrency and skips background probing when fixed at 1", async () => {
    const minutes = (n: number) => vi.advanceTimersByTime(n * 60_000);
    const seconds = (n: number) => vi.advanceTimersByTime(n * 1_000);
    const pi: ModelEndpoint = { computerId: "runner-local", runtimeType: "pi" };
    let range = { initial: 1, max: 1 };
    const queue = new ModelQueue(
      () => range,
      () => Date.now(),
    );

    // Fast background calls with fixed range { initial: 1, max: 1 } never probe above 1.
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(pi, call("wiki", `b${i}`), signal);
      seconds(10);
      queue.observe(pi, callLatency(200));
      bg.release(done);
    }

    const first = await queue.acquire(pi, call("wiki", "w1"), signal);
    const second = track(queue.acquire(pi, run("r2"), signal));
    await flush();
    expect(second.value).toBeUndefined();

    // Even after waiting longer than probe idle time, probing remains disabled when max is 1.
    minutes(1);
    expect(second.value).toBeUndefined();

    // Once probed concurrency rises to 2 and refreshEndpoint fires, interactive waiter is admitted at once.
    range = { initial: 2, max: 8 };
    queue.refreshEndpoint(pi);
    await flush();
    expect(second.value).toBeDefined();
    first.release(done);
    second.value!.release(done);
  });

  it("keeps two verified local slots through background load, slow requests, and overload", async () => {
    const seconds = (n: number) => vi.advanceTimersByTime(n * 1_000);
    const pi: ModelEndpoint = { computerId: "runner-local", runtimeType: "pi" };
    const piModelA = "localmodels-library/qwen3/Qwen3-4B";
    const piModelB = "localmodels-library/qwen3/Qwen3-8B";
    let snapshot = localModelsSnapshot([
      baseModel({ pi_model: piModelA, state: "loaded", concurrency: 2 }),
      baseModel({
        id: "qwen3-8b:Q4_K_M",
        pi_model: piModelB,
        state: "idle",
      }),
    ]);
    const queue = new ModelQueue(
      () =>
        endpointConcurrency(
          [
            { id: piModelA, link: "api", concurrency: 2 },
            { id: piModelB, link: "api" },
          ],
          snapshot,
        ),
      () => Date.now(),
    );

    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(pi, call("wiki", `b${i}`), signal);
      seconds(10);
      queue.observe(pi, callLatency(500));
      bg.release(done);
    }

    const background = await queue.acquire(pi, call("wiki", "b1"), signal);
    const waiting = new AbortController();
    const b2 = track(queue.acquire(pi, call("wiki", "b2"), waiting.signal));
    const b3 = track(queue.acquire(pi, call("wiki", "b3"), waiting.signal));
    await flush();
    expect(b2.value).toBeUndefined();
    expect(b3.value).toBeUndefined();
    waiting.abort();
    background.release(done);

    snapshot = localModelsSnapshot([
      baseModel({ pi_model: piModelA, state: "loaded", concurrency: 2 }),
      baseModel({
        id: "qwen3-8b:Q4_K_M",
        pi_model: piModelB,
        state: "loading",
        concurrency_probing: true,
      }),
    ]);
    queue.refreshEndpoint(pi);

    const r1 = await queue.acquire(pi, run("r1"), signal);
    for (let i = 0; i < 3; i++) {
      seconds(10);
      queue.observe(pi, latency(500));
    }
    const r2 = await queue.acquire(pi, run("r2"), signal);
    const r3 = track(queue.acquire(pi, run("r3"), signal));
    await flush();
    expect(r3.value).toBeUndefined();
    for (let i = 0; i < 4; i++) {
      seconds(10);
      queue.observe(pi, latency(1_500));
    }
    queue.observe(pi, { type: "overload", reason: "rate_limit" });
    r1.release(done);
    await flush();
    expect(r3.value).toBeDefined();
    r2.release(done);
    r3.value!.release(done);
  });

  it("reports queue-ahead positions to waiting acquires without notifying immediate admissions", async () => {
    const queue = new ModelQueue(() => fixed(1));
    const immediateCounts: number[] = [];
    const first = await queue.acquire(codex, run("r1"), signal, (ahead) =>
      immediateCounts.push(ahead),
    );
    expect(immediateCounts).toEqual([]);

    const secondCounts: number[] = [];
    const thirdCounts: number[] = [];
    const thirdAc = new AbortController();
    const second = track(
      queue.acquire(codex, run("r2"), signal, (ahead) =>
        secondCounts.push(ahead),
      ),
    );
    const third = track(
      queue.acquire(codex, call("wiki", "w1"), thirdAc.signal, (ahead) =>
        thirdCounts.push(ahead),
      ),
    );
    await flush();
    expect(secondCounts).toEqual([1]);
    expect(thirdCounts).toEqual([2]);

    first.release(done);
    await flush();
    expect(second.value).toBeDefined();
    expect(secondCounts).toEqual([1, 0]);
    expect(thirdCounts).toEqual([2, 1]);

    thirdAc.abort();
    await flush();
    expect(third.error).toBeDefined();
    second.value!.release(done);
  });

  it("never false-promotes a two-slot local model past two when fast slots finish before a queued third background call", async () => {
    let now = 0;
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 8 }),
      () => now,
    );
    const sample = (latencyMs: number, workTokens: number) => ({
      type: "latency" as const,
      source: "call" as const,
      latencyMs,
      endedMsAgo: 0,
      workTokens,
    });

    // Establish lone-unit baseline of 1,000 ms per 1k tokens.
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(
        codex,
        call("memory", `base-${i}`),
        signal,
      );
      now += 10_000;
      queue.observe(codex, sample(10_000, 10_000));
      bg.release(done);
    }

    // Two real slots pass the concurrency-2 probe cleanly.
    const p1 = await queue.acquire(codex, call("memory", "p1"), signal);
    const p2 = track(queue.acquire(codex, call("wiki", "p2"), signal));
    await flush();
    expect(p2.value).toBeDefined();
    now += 10_000;
    queue.observe(codex, sample(10_500, 10_000));
    p1.release(done);
    queue.observe(codex, sample(10_500, 10_000));
    p2.value!.release(done);
    await flush();

    // Confirmed limit is 2. A burst of four background Memory/Wiki calls starts
    // probing 3 on the two-slot server: m1 and m2 take the two real slots (10s),
    // while w1 queues behind them (waits 10s, then runs 18s alone = 28s = 1.56x).
    const m1 = await queue.acquire(codex, call("memory", "m1"), signal);
    const m2 = track(queue.acquire(codex, call("memory", "m2"), signal));
    const w1 = track(queue.acquire(codex, call("wiki", "w1"), signal));
    const w2 = track(queue.acquire(codex, call("wiki", "w2"), signal));
    await flush();
    expect(m2.value).toBeDefined();
    expect(w1.value).toBeDefined();
    expect(w2.value).toBeUndefined();

    // Fast slots finish at t=10s. The fourth queued call must NOT refill the
    // probe wave before w1 settles, so fast slots cannot promote past w1.
    now += 10_000;
    queue.observe(codex, sample(10_000, 10_000));
    m1.release(done);
    queue.observe(codex, sample(10_000, 10_000));
    m2.value!.release(done);
    await flush();
    expect(w2.value).toBeUndefined();

    // w1 finishes at t=28s after queueing 10s behind m1/m2 (1.56x, mean 1.71, peak 3).
    // Probe 3 must fail and record ceiling 3 instead of promoting to 3.
    now += 18_000;
    queue.observe(codex, sample(28_000, 18_000));
    w1.value!.release(done);
    await flush();
    expect(w2.value).toBeDefined();

    // Confirmed limit remains 2: only one background call runs in steady state,
    // leaving the second slot free for an interactive Room Run with zero wait.
    const wikiLong = track(queue.acquire(codex, call("wiki", "long"), signal));
    const chat = track(queue.acquire(codex, run("room-chat"), signal));
    await flush();
    expect(wikiLong.value).toBeUndefined();
    expect(chat.value).toBeDefined();

    w2.value!.release(done);
    chat.value!.release(done);
    await flush();
    expect(wikiLong.value).toBeDefined();
    wikiLong.value!.release(done);
  });

  it("fails a concurrency-3 probe when one of three colliding calls slows past 1.3x instead of hiding it behind the median", async () => {
    let now = 0;
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 8 }),
      () => now,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(codex, call("memory", `b${i}`), signal);
      now += 10_000;
      queue.observe(codex, callLatency(500));
      bg.release(done);
    }

    // Promote confirmed limit to 2.
    const p1 = await queue.acquire(codex, call("memory", "p1"), signal);
    const p2 = track(queue.acquire(codex, call("memory", "p2"), signal));
    await flush();
    now += 10_000;
    queue.observe(codex, callLatency(500));
    p1.release(done);
    queue.observe(codex, callLatency(500));
    p2.value!.release(done);
    await flush();

    // Probe 3: two calls finish fast (1.0x), third slows to 1.56x (below 1.8x).
    const q1 = await queue.acquire(codex, call("wiki", "q1"), signal);
    const q2 = track(queue.acquire(codex, call("wiki", "q2"), signal));
    const q3 = track(queue.acquire(codex, call("wiki", "q3"), signal));
    await flush();
    expect(q2.value).toBeDefined();
    expect(q3.value).toBeDefined();
    now += 10_000;
    queue.observe(codex, callLatency(500));
    q1.release(done);
    queue.observe(codex, callLatency(500));
    q2.value!.release(done);
    queue.observe(codex, callLatency(780));
    q3.value!.release(done);
    await flush();

    // Confirmed limit must stay at 2: two background calls serialize and leave
    // the second slot free for interactive work.
    const bg1 = await queue.acquire(codex, call("memory", "s1"), signal);
    const bg2 = track(queue.acquire(codex, call("wiki", "s2"), signal));
    const chat = track(queue.acquire(codex, run("chat"), signal));
    await flush();
    expect(bg2.value).toBeUndefined();
    expect(chat.value).toBeDefined();
    bg1.release(done);
    chat.value!.release(done);
    await flush();
    expect(bg2.value).toBeDefined();
    bg2.value!.release(done);
  });

  it("aborts an inconclusive probe wave cleanly when its last call completes without a valid concurrent sample", async () => {
    let now = 0;
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 8 }),
      () => now,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(codex, call("memory", `b${i}`), signal);
      now += 10_000;
      queue.observe(codex, callLatency(500));
      bg.release(done);
    }

    // Promote to 2.
    const p1 = await queue.acquire(codex, call("memory", "p1"), signal);
    const p2 = track(queue.acquire(codex, call("memory", "p2"), signal));
    await flush();
    now += 10_000;
    queue.observe(codex, callLatency(500));
    p1.release(done);
    queue.observe(codex, callLatency(500));
    p2.value!.release(done);
    await flush();

    // Start probe 3: first two finish fast, third fails without reporting usage.
    const q1 = await queue.acquire(codex, call("wiki", "q1"), signal);
    const q2 = track(queue.acquire(codex, call("wiki", "q2"), signal));
    const q3 = track(queue.acquire(codex, call("wiki", "q3"), signal));
    await flush();
    now += 10_000;
    queue.observe(codex, callLatency(500));
    q1.release(done);
    queue.observe(codex, callLatency(500));
    q2.value!.release(done);
    q3.value!.release({ outcome: "failed" });
    await flush();

    // Confirmed limit stays 2 (did not promote on two samples).
    const bg1 = await queue.acquire(codex, call("memory", "after1"), signal);
    const bg2 = track(queue.acquire(codex, call("wiki", "after2"), signal));
    await flush();
    expect(bg2.value).toBeUndefined();
    bg1.release(done);
    await flush();
    expect(bg2.value).toBeDefined();
    bg2.value!.release(done);
  });

  it("promotes a fixed probe wave with uneven call lengths when every colliding call stays at baseline speed", async () => {
    let now = 0;
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 4 }),
      () => now,
    );
    const sample = (latencyMs: number, workTokens: number) => ({
      type: "latency" as const,
      source: "call" as const,
      latencyMs,
      endedMsAgo: 0,
      workTokens,
    });

    // Establish lone-unit baseline of 1,000 ms per 1k tokens.
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(
        codex,
        call("memory", `base-${i}`),
        signal,
      );
      now += 10_000;
      queue.observe(codex, sample(10_000, 10_000));
      bg.release(done);
    }

    // Fixed wave of two uneven calls starts together while a third queues.
    const p1 = await queue.acquire(codex, call("memory", "p1"), signal);
    const p2 = track(queue.acquire(codex, call("wiki", "p2"), signal));
    const p3 = track(queue.acquire(codex, call("wiki", "p3"), signal));
    await flush();
    expect(p2.value).toBeDefined();
    expect(p3.value).toBeUndefined();

    // p1 finishes at 10s (1.0x); p3 does not refill the fixed wave.
    now += 10_000;
    queue.observe(codex, sample(10_000, 10_000));
    p1.release(done);
    await flush();
    expect(p3.value).toBeUndefined();

    // p2 drains alone for 20s and finishes at 30s at 1.0x (mean 1.33, peak 2).
    // Even though mean concurrency dropped below 1.5, the wave collided cleanly
    // at 2 and must promote the confirmed limit to 2.
    now += 20_000;
    queue.observe(codex, sample(30_000, 30_000));
    p2.value!.release(done);
    await flush();
    expect(p3.value).toBeDefined();

    // Confirmed limit is now 2: chat runs immediately alongside p3 while a
    // second background call waits for the soft limit of 1.
    const bgExtra = track(
      queue.acquire(codex, call("memory", "extra"), signal),
    );
    const chat = track(queue.acquire(codex, run("chat"), signal));
    await flush();
    expect(bgExtra.value).toBeUndefined();
    expect(chat.value).toBeDefined();
    p3.value!.release(done);
    chat.value!.release(done);
    await flush();
    expect(bgExtra.value).toBeDefined();
    bgExtra.value!.release(done);
  });

  it("fails a fixed probe wave with uneven call lengths when the longer tail call slows past 1.3x", async () => {
    let now = 0;
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 4 }),
      () => now,
    );
    const sample = (latencyMs: number, workTokens: number) => ({
      type: "latency" as const,
      source: "call" as const,
      latencyMs,
      endedMsAgo: 0,
      workTokens,
    });

    // Establish lone-unit baseline of 1,000 ms per 1k tokens.
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(
        codex,
        call("memory", `base-${i}`),
        signal,
      );
      now += 10_000;
      queue.observe(codex, sample(10_000, 10_000));
      bg.release(done);
    }

    // Two uneven calls collide on a single-slot server while a third waits.
    const p1 = await queue.acquire(codex, call("memory", "p1"), signal);
    const p2 = track(queue.acquire(codex, call("wiki", "p2"), signal));
    const p3 = track(queue.acquire(codex, call("wiki", "p3"), signal));
    await flush();
    expect(p2.value).toBeDefined();
    expect(p3.value).toBeUndefined();

    // p1 finishes at 10s (1.0x).
    now += 10_000;
    queue.observe(codex, sample(10_000, 10_000));
    p1.release(done);
    await flush();
    expect(p3.value).toBeUndefined();

    // p2 waited 10s behind p1, then ran 18s alone (28s for 18k tokens = 1.56x,
    // mean 1.36, peak 2): probe fails and records ceiling 2.
    now += 18_000;
    queue.observe(codex, sample(28_000, 18_000));
    p2.value!.release(done);
    await flush();
    expect(p3.value).toBeDefined();

    // Ceiling 2 is recorded: a second queued background call does not re-probe,
    // and confirmed limit remains 1 (two chats serialize).
    const p4 = track(queue.acquire(codex, call("memory", "p4"), signal));
    await flush();
    expect(p4.value).toBeUndefined();
    p3.value!.release(done);
    await flush();
    expect(p4.value).toBeDefined();
    p4.value!.release(done);
    await flush();

    const c1 = await queue.acquire(codex, run("c1"), signal);
    const c2 = track(queue.acquire(codex, run("c2"), signal));
    await flush();
    expect(c2.value).toBeUndefined();
    c1.release(done);
  });

  it("stays conservative and backs off when a noisy API endpoint exceeds 1.3x during a probe wave", async () => {
    let now = 0;
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 8 }),
      () => now,
    );
    const sample = (latencyMs: number) => ({
      type: "latency" as const,
      source: "call" as const,
      latencyMs,
      endedMsAgo: 0,
      workTokens: 1_000,
    });

    // Noisy lone baseline [800, 1000, 1250] ms/1k -> median 1000 ms/1k.
    for (const [idx, latencyMs] of [800, 1_000, 1_250].entries()) {
      const lease = await queue.acquire(codex, call("wiki", `b${idx}`), signal);
      now += latencyMs;
      queue.observe(codex, sample(latencyMs));
      lease.release(done);
      await flush();
    }

    // Probe wave at P=2: one call finishes at 1350 ms/1k (1.35x median), which
    // intentionally fails the probe and records a ceiling with 5-minute backoff.
    const p1 = await queue.acquire(codex, call("wiki", "p1"), signal);
    const p2 = track(queue.acquire(codex, call("wiki", "p2"), signal));
    await flush();
    expect(p2.value).toBeDefined();

    now += 1_000;
    queue.observe(codex, sample(1_000));
    p1.release(done);
    await flush();

    now += 350;
    queue.observe(codex, sample(1_350));
    p2.value!.release(done);
    await flush();

    // Limit stays at 1 and does not immediately re-probe while backed off.
    const c1 = await queue.acquire(codex, call("wiki", "c1"), signal);
    const c2 = track(queue.acquire(codex, call("wiki", "c2"), signal));
    await flush();
    expect(c2.value).toBeUndefined();
    c1.release(done);
    await flush();
    c2.value!.release(done);
    await flush();

    // After the 5-minute ceiling retry wait, a clean wave promotes to 2.
    now += 5 * 60_000;
    const r1 = await queue.acquire(codex, call("wiki", "r1"), signal);
    const r2 = track(queue.acquire(codex, call("wiki", "r2"), signal));
    await flush();
    expect(r2.value).toBeDefined();
    now += 1_000;
    queue.observe(codex, sample(1_000));
    r1.release(done);
    now += 100;
    queue.observe(codex, sample(1_100));
    r2.value!.release(done);
    await flush();

    const g1 = await queue.acquire(codex, run("g1"), signal);
    const g2 = track(queue.acquire(codex, run("g2"), signal));
    await flush();
    expect(g2.value).toBeDefined();
    g1.release(done);
    g2.value!.release(done);
  });

  it("aborts a staggered probe wave with brief overlap instead of false-promoting a two-slot server", async () => {
    let now = 0;
    const queue = new ModelQueue(
      () => ({ initial: 2, max: 8 }),
      () => now,
    );
    const sample = (latencyMs: number, workTokens: number) => ({
      type: "latency" as const,
      source: "call" as const,
      latencyMs,
      endedMsAgo: 0,
      workTokens,
    });

    // Establish lone-unit baseline of 1,000 ms per 1k tokens.
    for (let i = 0; i < 3; i++) {
      const bg = await queue.acquire(
        codex,
        call("memory", `base-${i}`),
        signal,
      );
      now += 10_000;
      queue.observe(codex, sample(10_000, 10_000));
      bg.release(done);
    }

    // w1 (10k tokens, 10s) starts on slot 1 at t=0.
    const w1 = await queue.acquire(codex, call("wiki", "w1"), signal);
    now += 8_000;

    // At t=8s (only 2s left on w1), m1 and m2 arrive and sweep w1 into a P=3 wave.
    const m1 = track(queue.acquire(codex, call("memory", "m1"), signal));
    const m2 = track(queue.acquire(codex, call("memory", "m2"), signal));
    await flush();
    expect(m1.value).toBeDefined();
    expect(m2.value).toBeDefined();

    // w1 finishes at t=10s (1.00x, 20% overlap at concurrency 3).
    now += 2_000;
    queue.observe(codex, sample(10_000, 10_000));
    w1.release(done);
    await flush();

    // m1 runs on slot 2 for 10s (1.00x, 20% overlap at concurrency 3).
    now += 8_000;
    queue.observe(codex, sample(10_000, 10_000));
    m1.value!.release(done);
    await flush();

    // m2 queued 2s behind w1 then ran 10s on slot 1 (1.20x <= 1.3x, 16.7% overlap).
    // Brief overlap must abort inconclusively instead of promoting to 3.
    now += 2_000;
    queue.observe(codex, sample(12_000, 10_000));
    m2.value!.release(done);
    await flush();

    // Confirmed limit stays 2: only one steady-state background call runs,
    // leaving slot 2 free for an interactive Room Run.
    const bg1 = await queue.acquire(codex, call("wiki", "s1"), signal);
    const bg2 = track(queue.acquire(codex, call("wiki", "s2"), signal));
    const chat = track(queue.acquire(codex, run("room-chat"), signal));
    await flush();
    expect(bg2.value).toBeUndefined();
    expect(chat.value).toBeDefined();
    bg1.release(done);
    chat.value!.release(done);
    await flush();
    expect(bg2.value).toBeDefined();
    bg2.value!.release(done);
    await flush();

    // Because the brief wave aborted without setting a ceiling, a clean
    // full-overlap wave of 3 can still probe immediately (e.g. if 3 slots exist).
    const c1 = await queue.acquire(codex, call("wiki", "c1"), signal);
    const c2 = track(queue.acquire(codex, call("wiki", "c2"), signal));
    const c3 = track(queue.acquire(codex, call("wiki", "c3"), signal));
    await flush();
    expect(c2.value).toBeDefined();
    expect(c3.value).toBeDefined();
    c1.release(done);
    c2.value!.release(done);
    c3.value!.release(done);
  });

  it("aborts simultaneous short-plus-long probe waves instead of false-promoting single- and multi-slot servers", async () => {
    const sample = (latencyMs: number, workTokens: number) => ({
      type: "latency" as const,
      source: "call" as const,
      latencyMs,
      endedMsAgo: 0,
      workTokens,
    });

    // 1-slot server probing 2 with 3s + 20s simultaneous calls (queued call waits 3s -> 1.15x).
    let now1 = 0;
    const single = new ModelQueue(
      () => ({ initial: 1, max: 4 }),
      () => now1,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await single.acquire(codex, call("memory", `b1-${i}`), signal);
      now1 += 10_000;
      single.observe(codex, sample(10_000, 10_000));
      bg.release(done);
    }

    const s1 = await single.acquire(codex, call("memory", "short"), signal);
    const l1 = track(single.acquire(codex, call("wiki", "long"), signal));
    await flush();
    expect(l1.value).toBeDefined();

    now1 += 3_000;
    single.observe(codex, sample(3_000, 3_000));
    s1.release(done);
    await flush();

    now1 += 20_000;
    single.observe(codex, sample(23_000, 20_000));
    l1.value!.release(done);
    await flush();

    // Confirmed limit stays 1: two interactive Runs still serialize.
    const r1 = await single.acquire(codex, run("r1"), signal);
    const r2 = track(single.acquire(codex, run("r2"), signal));
    await flush();
    expect(r2.value).toBeUndefined();
    r1.release(done);
    await flush();
    expect(r2.value).toBeDefined();
    r2.value!.release(done);

    // 2-slot server probing 3 with 3s + 20s + 20s simultaneous calls (queued call waits 3s -> 1.15x).
    let now2 = 0;
    const dual = new ModelQueue(
      () => ({ initial: 2, max: 8 }),
      () => now2,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await dual.acquire(codex, call("memory", `b2-${i}`), signal);
      now2 += 10_000;
      dual.observe(codex, sample(10_000, 10_000));
      bg.release(done);
    }

    const dShort = await dual.acquire(codex, call("memory", "d-short"), signal);
    const dLong1 = track(dual.acquire(codex, call("wiki", "d-long-1"), signal));
    const dLong2 = track(dual.acquire(codex, call("wiki", "d-long-2"), signal));
    await flush();
    expect(dLong1.value).toBeDefined();
    expect(dLong2.value).toBeDefined();

    now2 += 3_000;
    dual.observe(codex, sample(3_000, 3_000));
    dShort.release(done);
    await flush();

    now2 += 17_000;
    dual.observe(codex, sample(20_000, 20_000));
    dLong1.value!.release(done);
    await flush();

    now2 += 3_000;
    dual.observe(codex, sample(23_000, 20_000));
    dLong2.value!.release(done);
    await flush();

    // Confirmed limit stays 2: steady-state soft limit holds at 1 while interactive takes slot 2.
    const bgA = await dual.acquire(codex, call("wiki", "after-1"), signal);
    const bgB = track(dual.acquire(codex, call("wiki", "after-2"), signal));
    const chat = track(dual.acquire(codex, run("chat"), signal));
    await flush();
    expect(bgB.value).toBeUndefined();
    expect(chat.value).toBeDefined();
    bgA.release(done);
    chat.value!.release(done);
    await flush();
    expect(bgB.value).toBeDefined();
    bgB.value!.release(done);
  });

  it("defers launching a new probe wave on observe({ deferDrain: true }) until the finishing lease releases", async () => {
    const sample = (latencyMs: number, workTokens: number) => ({
      type: "latency" as const,
      source: "call" as const,
      latencyMs,
      endedMsAgo: 0,
      workTokens,
    });

    // Scenario A: queued backlog across the 3rd baseline call and across 1 -> 2
    // promotion with exactly 2 waiters (must NOT start a phantom P=3 wave).
    let nowA = 0;
    const queueA = new ModelQueue(
      () => ({ initial: 1, max: 8 }),
      () => nowA,
    );
    for (let i = 0; i < 2; i++) {
      const bg = await queueA.acquire(codex, call("memory", `b${i}`), signal);
      nowA += 10_000;
      queueA.observe(codex, sample(10_000, 10_000), { deferDrain: true });
      bg.release(done);
    }
    const base3 = await queueA.acquire(codex, call("memory", "b2"), signal);
    const p1 = track(queueA.acquire(codex, call("memory", "p1"), signal));
    const p2 = track(queueA.acquire(codex, call("memory", "p2"), signal));
    const t1 = track(queueA.acquire(codex, call("wiki", "t1"), signal));
    const t2 = track(queueA.acquire(codex, call("wiki", "t2"), signal));
    await flush();
    expect(p1.value).toBeUndefined();

    // Completing the 3rd baseline with deferDrain: true must not sweep base3
    // into a P=2 wave; releasing base3 admits BOTH p1 and p2 as a full wave.
    nowA += 10_000;
    queueA.observe(codex, sample(10_000, 10_000), { deferDrain: true });
    await flush();
    expect(p1.value).toBeUndefined();
    expect(p2.value).toBeUndefined();

    base3.release(done);
    await flush();
    expect(p1.value).toBeDefined();
    expect(p2.value).toBeDefined();
    expect(t1.value).toBeUndefined();

    // p1 and p2 promote 1 -> 2 while only 2 waiters [t1, t2] are queued.
    // Releasing p2 must NOT launch a phantom P=3 wave: only t1 starts under
    // softLimit(2) = 1 while t2 stays queued and chat gets slot 2 immediately.
    nowA += 10_000;
    queueA.observe(codex, sample(10_000, 10_000), { deferDrain: true });
    p1.value!.release(done);
    queueA.observe(codex, sample(10_000, 10_000), { deferDrain: true });
    await flush();
    expect(t1.value).toBeUndefined();
    expect(t2.value).toBeUndefined();

    p2.value!.release(done);
    await flush();
    expect(t1.value).toBeDefined();
    expect(t2.value).toBeUndefined();

    const chat = track(queueA.acquire(codex, run("chat"), signal));
    await flush();
    expect(chat.value).toBeDefined();
    t1.value!.release(done);
    chat.value!.release(done);
    await flush();
    expect(t2.value).toBeDefined();
    t2.value!.release(done);

    // Scenario B: 3 waiters [q1, q2, q3] queued across 1 -> 2 promotion must
    // ALL enter a genuine P=3 probe wave once p2 releases, promoting to 3.
    let nowB = 0;
    const queueB = new ModelQueue(
      () => ({ initial: 1, max: 8 }),
      () => nowB,
    );
    for (let i = 0; i < 3; i++) {
      const bg = await queueB.acquire(codex, call("memory", `b${i}`), signal);
      nowB += 10_000;
      queueB.observe(codex, sample(10_000, 10_000), { deferDrain: true });
      bg.release(done);
    }
    const w1 = await queueB.acquire(codex, call("memory", "w1"), signal);
    const w2 = track(queueB.acquire(codex, call("memory", "w2"), signal));
    const q1 = track(queueB.acquire(codex, call("wiki", "q1"), signal));
    const q2 = track(queueB.acquire(codex, call("wiki", "q2"), signal));
    const q3 = track(queueB.acquire(codex, call("wiki", "q3"), signal));
    await flush();
    expect(w2.value).toBeDefined();
    expect(q1.value).toBeUndefined();

    nowB += 10_000;
    queueB.observe(codex, sample(10_000, 10_000), { deferDrain: true });
    w1.release(done);
    queueB.observe(codex, sample(10_000, 10_000), { deferDrain: true });
    w2.value!.release(done);
    await flush();
    expect(q1.value).toBeDefined();
    expect(q2.value).toBeDefined();
    expect(q3.value).toBeDefined();

    nowB += 10_000;
    queueB.observe(codex, sample(10_000, 10_000), { deferDrain: true });
    q1.value!.release(done);
    queueB.observe(codex, sample(10_000, 10_000), { deferDrain: true });
    q2.value!.release(done);
    queueB.observe(codex, sample(10_000, 10_000), { deferDrain: true });
    q3.value!.release(done);
    await flush();

    // Confirmed limit is now 3: three interactive Runs start concurrently.
    const r1 = await queueB.acquire(codex, run("r1"), signal);
    const r2 = track(queueB.acquire(codex, run("r2"), signal));
    const r3 = track(queueB.acquire(codex, run("r3"), signal));
    await flush();
    expect(r2.value).toBeDefined();
    expect(r3.value).toBeDefined();
    r1.release(done);
    r2.value!.release(done);
    r3.value!.release(done);
  });
});

const localModelsSnapshot = (
  models: LocalModelsSnapshot["models"],
): LocalModelsSnapshot => ({
  available: true,
  observed_at: "2026-11-24T00:00:00.000Z",
  pools: [],
  models,
});

const baseModel = (
  overrides: Partial<LocalModelsSnapshot["models"][number]>,
): LocalModelsSnapshot["models"][number] => ({
  id: "qwen3-4b:Q4_K_M",
  name: "Qwen3 4B",
  description: "",
  quant: "Q4_K_M",
  context_tokens: 32_768,
  vision: false,
  download_bytes: 4_000,
  memory_bytes: 5_000,
  fit: "gpu",
  recommended: false,
  availability: { downloadable: true },
  state: "loaded",
  ...overrides,
});

const gpuPool = (totalGiB: number, index = 0) => ({
  id: `gpu:${index}`,
  kind: "gpu" as const,
  gpu_index: index,
  total_bytes: totalGiB * 1024 ** 3,
  used_bytes: 0,
  holders: [],
});

describe("endpointLocality.foregroundHoldMs", () => {
  const gib = 1024 ** 3;
  const modelId = "localmodels-lib-qwen3-4b/Qwen3-4B";
  const models = [{ id: modelId, link: "api" }] as const;
  const snapshot = (totalGiB: number): LocalModelsSnapshot => ({
    ...localModelsSnapshot([
      baseModel({ pi_model: `localmodels-library/${modelId}`, pool: "gpu:0" }),
    ]),
    pools: [gpuPool(totalGiB)],
  });

  it.each([
    [8, CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS],
    [16, CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS],
    [24, 0],
    [32, 0],
    [0, 0],
  ])(
    "returns the configured window for a loaded model in a %d GiB pool",
    (totalGiB, expected) => {
      expect(
        endpointLocality(models, snapshot(totalGiB)).foregroundHoldMs,
      ).toBe(expected);
    },
  );

  it("uses the loaded model's own pool over smaller GPUs elsewhere on the host", () => {
    const library = snapshot(24);
    library.pools.unshift(gpuPool(8, 1));
    expect(endpointLocality(models, library).foregroundHoldMs).toBe(0);
    library.pools[1] = { ...gpuPool(16), id: "unified", kind: "unified" };
    library.models[0] = { ...library.models[0]!, pool: "unified" };
    library.pools[0] = gpuPool(24, 1);
    expect(endpointLocality(models, library).foregroundHoldMs).toBe(
      CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
    );
  });

  it("falls back to GPU pool or host GPU capacity when placement data is missing", () => {
    const library = snapshot(8);
    delete library.models[0]!.pool;
    expect(endpointLocality(models, library).foregroundHoldMs).toBe(
      CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
    );

    library.pools = [];
    library.host = {
      platform: "linux",
      arch: "x86_64",
      os_label: "Linux",
      engine_label: "llama.cpp",
      ram_total_bytes: 32 * gib,
      disk_free_bytes: 0,
      gpus: [
        { index: 0, name: "GPU 0", total_bytes: 24 * gib, free_bytes: 0 },
        { index: 1, name: "GPU 1", total_bytes: 16 * gib, free_bytes: 0 },
      ],
    };
    library.models[0]!.pool = "gpu:1";
    expect(endpointLocality(models, library).foregroundHoldMs).toBe(
      CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
    );
    library.models[0]!.pool = "gpu:0";
    expect(endpointLocality(models, library).foregroundHoldMs).toBe(0);
  });

  it("enables the quiet window from host GPU capacity when the pool reports zero", () => {
    const library = snapshot(0);
    library.host = {
      platform: "linux",
      arch: "x86_64",
      os_label: "Linux",
      engine_label: "llama.cpp",
      ram_total_bytes: 32 * gib,
      disk_free_bytes: 0,
      gpus: [{ index: 0, name: "GPU 0", total_bytes: 16 * gib, free_bytes: 0 }],
    };
    expect(endpointLocality(models, library).foregroundHoldMs).toBe(
      CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
    );
  });

  it.each([
    { id: "localmodels-byok/provider/model", link: "api" },
    { id: modelId, link: "subscription" },
    { id: "provider/model", link: "api" },
  ] as const)(
    "ignores a loaded local model when the default endpoint is $id ($link)",
    (model) => {
      expect(
        endpointLocality(
          [...models, { ...model, isDefault: true }],
          snapshot(8),
        ).foregroundHoldMs,
      ).toBe(0);
    },
  );

  it("requires an available snapshot and a loaded model", () => {
    const library = snapshot(8);
    expect(endpointLocality(models).foregroundHoldMs).toBe(0);
    expect(
      endpointLocality(models, { ...library, available: false })
        .foregroundHoldMs,
    ).toBe(0);
    library.models[0]!.state = "loading";
    expect(endpointLocality(models, library).foregroundHoldMs).toBe(0);
  });

  it("finds another loaded local model when the default library model is unloaded", () => {
    const library = snapshot(8);
    library.models[0]!.state = "idle";
    library.models.push(baseModel({ id: "other", pool: "gpu:0" }));
    expect(endpointLocality(models, library).foregroundHoldMs).toBe(
      CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
    );
  });

  it("enables the foreground quiet window for single-slot fixed BYOK on a constrained local host", () => {
    const byokId = "localmodels-byok/local/qwen3-4b";
    const fixedSingleSlot = [
      {
        id: byokId,
        link: "api" as const,
        isDefault: true,
        concurrency: 1,
        concurrencyFixed: true,
      },
    ];
    const unifiedHost = (totalGiB: number): LocalModelsSnapshot => ({
      ...localModelsSnapshot([]),
      pools: [
        {
          id: "unified",
          kind: "unified",
          total_bytes: totalGiB * gib,
          used_bytes: 0,
          holders: [],
        },
      ],
    });

    // 16 GiB unified Apple Silicon host with empty managed models gets quiet window.
    expect(
      endpointLocality(fixedSingleSlot, unifiedHost(16), byokId)
        .foregroundHoldMs,
    ).toBe(CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS);
    expect(
      endpointLocality(fixedSingleSlot, unifiedHost(16)).foregroundHoldMs,
    ).toBe(CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS);

    // 128 GiB host stays at 0.
    expect(
      endpointLocality(fixedSingleSlot, unifiedHost(128), byokId)
        .foregroundHoldMs,
    ).toBe(0);

    // Multi-slot fixed BYOK stays at 0 even on a 16 GiB host.
    expect(
      endpointLocality(
        [{ ...fixedSingleSlot[0]!, concurrency: 2 }],
        unifiedHost(16),
        byokId,
      ).foregroundHoldMs,
    ).toBe(0);

    // Unfixed BYOK (concurrencyFixed false or omitted) and generic/remote BYOK stay at 0.
    expect(
      endpointLocality(
        [{ ...fixedSingleSlot[0]!, concurrencyFixed: false }],
        unifiedHost(16),
        byokId,
      ).foregroundHoldMs,
    ).toBe(0);
    expect(
      endpointLocality(
        [{ id: byokId, link: "api", isDefault: true, concurrency: 1 }],
        unifiedHost(16),
        byokId,
      ).foregroundHoldMs,
    ).toBe(0);
    expect(
      endpointLocality(
        [{ id: byokId, link: "api", isDefault: true }],
        unifiedHost(16),
        byokId,
      ).foregroundHoldMs,
    ).toBe(0);

    // Dual-GPU host (24 GiB + 16 GiB) uses max GPU capacity and stays at 0.
    const dualGpuPools: LocalModelsSnapshot = {
      ...localModelsSnapshot([]),
      pools: [gpuPool(24, 0), gpuPool(16, 1)],
    };
    expect(
      endpointLocality(fixedSingleSlot, dualGpuPools, byokId).foregroundHoldMs,
    ).toBe(0);
    const dualGpuHostFallback: LocalModelsSnapshot = {
      ...localModelsSnapshot([]),
      pools: [],
      host: {
        platform: "linux",
        arch: "x86_64",
        os_label: "Linux",
        engine_label: "llama.cpp",
        ram_total_bytes: 64 * gib,
        disk_free_bytes: 0,
        gpus: [
          { index: 0, name: "GPU 0", total_bytes: 24 * gib, free_bytes: 0 },
          { index: 1, name: "GPU 1", total_bytes: 16 * gib, free_bytes: 0 },
        ],
      },
    };
    expect(
      endpointLocality(fixedSingleSlot, dualGpuHostFallback, byokId)
        .foregroundHoldMs,
    ).toBe(0);

    // Host RAM fallback when neither pools nor GPUs report capacity.
    const ramFallbackHost = (ramGiB: number): LocalModelsSnapshot => ({
      ...localModelsSnapshot([]),
      pools: [],
      host: {
        platform: "darwin",
        arch: "arm64",
        os_label: "macOS",
        engine_label: "llama.cpp",
        ram_total_bytes: ramGiB * gib,
        disk_free_bytes: 0,
        gpus: [],
      },
    });
    expect(
      endpointLocality(fixedSingleSlot, ramFallbackHost(16), byokId)
        .foregroundHoldMs,
    ).toBe(CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS);
    expect(
      endpointLocality(fixedSingleSlot, ramFallbackHost(32), byokId)
        .foregroundHoldMs,
    ).toBe(0);

    // Unavailable or absent snapshot stays at 0.
    expect(
      endpointLocality(fixedSingleSlot, undefined, byokId).foregroundHoldMs,
    ).toBe(0);
    expect(
      endpointLocality(
        fixedSingleSlot,
        { ...unifiedHost(16), available: false },
        byokId,
      ).foregroundHoldMs,
    ).toBe(0);
  });
});

describe("endpointConcurrency", () => {
  it("starts high only when every model is on the signed-in account", () => {
    const subscription = { initial: 10, max: 10 };
    const api = { initial: 1, max: 8 };
    expect(
      endpointConcurrency([{ link: "subscription" }, { link: "subscription" }]),
    ).toEqual(subscription);
    expect(
      endpointConcurrency([{ link: "subscription" }, { link: "api" }]),
    ).toEqual(api);
    expect(endpointConcurrency([{}])).toEqual(api);
    expect(endpointConcurrency([])).toEqual(api);
    expect(endpointConcurrency(undefined)).toEqual(api);
  });

  it("pins verified local slots from the catalog or a loaded snapshot", () => {
    const piModel = "localmodels-library/qwen3/Qwen3-4B";
    expect(
      endpointConcurrency([{ id: piModel, link: "api", concurrency: 2 }]),
    ).toEqual({ initial: 2, max: 2, pinned: true });
    expect(
      endpointConcurrency([
        {
          id: "localmodels-lib-qwen/qwen",
          link: "api",
          concurrency: 2,
          concurrencyFixed: true,
        },
        { id: "account", link: "subscription", concurrency: 1 },
      ]),
    ).toEqual({ initial: 2, max: 2, pinned: true });
    expect(
      endpointConcurrency([
        { id: piModel, link: "api", concurrency: 2 },
        { id: "other", link: "api", concurrency: 1 },
      ]),
    ).toEqual({ initial: 1, max: 1, pinned: true });

    const probingSnapshot = localModelsSnapshot([
      baseModel({
        pi_model: piModel,
        state: "loading",
        concurrency_probing: true,
      }),
    ]);
    expect(
      endpointConcurrency([{ id: piModel, link: "api" }], probingSnapshot),
    ).toEqual({ initial: 1, max: 8 });
    expect(
      endpointConcurrency(
        [{ id: "byok/gpt-4o", link: "api" }],
        probingSnapshot,
      ),
    ).toEqual({ initial: 1, max: 8 });
    expect(endpointConcurrency(undefined, probingSnapshot)).toEqual({
      initial: 1,
      max: 8,
    });

    const mixedSnapshot = localModelsSnapshot([
      baseModel({
        pi_model: piModel,
        state: "loaded",
        concurrency: 2,
      }),
      baseModel({
        id: "qwen3-8b:Q4_K_M",
        pi_model: "localmodels-library/qwen3/Qwen3-8B",
        state: "loading",
      }),
    ]);
    expect(
      endpointConcurrency(
        [
          { id: piModel, link: "api", concurrency: 2 },
          { id: "localmodels-library/qwen3/Qwen3-8B", link: "api" },
        ],
        mixedSnapshot,
      ),
    ).toEqual({ initial: 2, max: 2, pinned: true });
    expect(endpointConcurrency(undefined, mixedSnapshot)).toEqual({
      initial: 2,
      max: 2,
      pinned: true,
    });

    const loadedTwoSnapshot = localModelsSnapshot([
      baseModel({
        pi_model: piModel,
        state: "loaded",
        concurrency: 2,
      }),
    ]);
    expect(endpointConcurrency(undefined, loadedTwoSnapshot)).toEqual({
      initial: 2,
      max: 2,
      pinned: true,
    });
    expect(
      endpointConcurrency([{ id: piModel, link: "api" }], loadedTwoSnapshot),
    ).toEqual({ initial: 2, max: 2, pinned: true });
    expect(
      endpointConcurrency([{ id: "external", link: "api" }], loadedTwoSnapshot),
    ).toEqual({ initial: 1, max: 8 });

    const legacyLoadedSnapshot = localModelsSnapshot([
      baseModel({
        pi_model: piModel,
        state: "loaded",
      }),
    ]);
    expect(
      endpointConcurrency([{ id: piModel, link: "api" }], legacyLoadedSnapshot),
    ).toEqual({ initial: 1, max: 8 });
  });

  it("classifies BYOK endpoints into fixed and batch_tps buckets without hijacking coexisting local models", () => {
    expect(
      endpointConcurrency([
        {
          id: "localmodels-byok/demo",
          link: "api",
          isDefault: true,
          concurrency: 4,
          concurrencyFixed: true,
        },
      ]),
    ).toEqual({ initial: 4, max: 4, fixed: true });

    expect(
      endpointConcurrency([
        { id: "localmodels-byok/demo", link: "api", isDefault: true },
      ]),
    ).toEqual({ initial: 1, max: 8, strategy: "batch_tps" });

    // Coexisting BYOK entry must never override a local default model's concurrency.
    expect(
      endpointConcurrency([
        {
          id: "localmodels/qwen",
          link: "api",
          isDefault: true,
          concurrency: 1,
        },
        {
          id: "localmodels-byok/demo",
          link: "api",
          isDefault: false,
          concurrency: 8,
          concurrencyFixed: true,
        },
      ]),
    ).toEqual({ initial: 1, max: 1, pinned: true });

    // Coexisting BYOK at index 0 must not hijack local concurrency when no model is marked isDefault.
    expect(
      endpointConcurrency([
        {
          id: "localmodels-byok/demo",
          link: "api",
          isDefault: false,
          concurrency: 8,
          concurrencyFixed: true,
        },
        {
          id: "localmodels-library/qwen3/Qwen3-4B",
          link: "api",
          isDefault: false,
          concurrency: 1,
        },
      ]),
    ).toEqual({ initial: 1, max: 1, pinned: true });

    // A pure-BYOK catalog without an explicit isDefault still resolves to BYOK concurrency.
    expect(
      endpointConcurrency([
        {
          id: "localmodels-byok/demo",
          link: "api",
          concurrency: 3,
          concurrencyFixed: true,
        },
      ]),
    ).toEqual({ initial: 3, max: 3, fixed: true });
  });
});

describe("ModelQueue BYOK scheduling", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it("holds BYOK admissions in a shared 429 cooldown and admits one high-priority half-open probe", async () => {
    const pi: ModelEndpoint = { computerId: "runner-local", runtimeType: "pi" };
    const queue = new ModelQueue(() => ({ initial: 4, max: 4, fixed: true }));

    const active1 = await queue.acquire(pi, run("chat-0"), signal);
    const active2 = await queue.acquire(pi, call("memory", "m0"), signal);

    queue.observe(pi, { type: "overload", reason: "rate_limit" });
    active1.release({ outcome: "failed" });

    const bgWait = track(queue.acquire(pi, call("memory", "m1"), signal));
    const chatWait = track(queue.acquire(pi, run("chat-1"), signal));
    await flush();
    expect(bgWait.value).toBeUndefined();
    expect(chatWait.value).toBeUndefined();

    // A stale already-in-flight sibling succeeding during cooldown must not clear the gate.
    await vi.advanceTimersByTimeAsync(1_000);
    queue.observe(pi, callLatency(200), { deferDrain: true });
    active2.release(done);
    await flush();
    expect(chatWait.value).toBeUndefined();
    expect(bgWait.value).toBeUndefined();

    // Once the 5s cooldown expires, only the highest-priority waiter (chat) runs as half-open probe.
    await vi.advanceTimersByTimeAsync(4_000);
    expect(chatWait.value).toBeDefined();
    expect(bgWait.value).toBeUndefined();

    // A failed half-open probe doubles the backoff to 10s.
    queue.observe(pi, { type: "overload", reason: "rate_limit" });
    chatWait.value!.release({ outcome: "failed" });
    const chatRetry = track(queue.acquire(pi, run("chat-2"), signal));
    await flush();
    await vi.advanceTimersByTimeAsync(5_000);
    expect(chatRetry.value).toBeUndefined();
    expect(bgWait.value).toBeUndefined();

    await vi.advanceTimersByTimeAsync(5_000);
    expect(chatRetry.value).toBeDefined();
    expect(bgWait.value).toBeUndefined();

    // Once the half-open probe succeeds, fixed=4 concurrency resumes immediately.
    queue.observe(pi, latency(200), { deferDrain: true });
    chatRetry.value!.release(done);
    const extra1 = track(queue.acquire(pi, run("chat-3"), signal));
    const extra2 = track(queue.acquire(pi, run("chat-4"), signal));
    const extra3 = track(queue.acquire(pi, run("chat-5"), signal));
    await flush();
    expect(bgWait.value).toBeDefined();
    expect(extra1.value).toBeDefined();
    expect(extra2.value).toBeDefined();
    expect(extra3.value).toBeDefined();
    bgWait.value!.release(done);
    extra1.value!.release(done);
    extra2.value!.release(done);
    extra3.value!.release(done);
  });

  it("promotes unfixed BYOK concurrency via comparable batch TPS cohorts and aborts on resuming chat", async () => {
    const pi: ModelEndpoint = { computerId: "runner-local", runtimeType: "pi" };
    const yields: number[] = [];
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 4, strategy: "batch_tps" }),
      Date.now,
      (_endpoint, _priority, count) => yields.push(count),
    );
    const batchKey = "memory|localmodels-byok/demo|low";
    const bgWork = (key: string) => ({
      ...call("memory", key),
      batchKey,
    });
    const batchSignal = (latencyMs: number) => ({
      type: "latency" as const,
      source: "call" as const,
      latencyMs,
      endedMsAgo: 0,
      workTokens: 1_500,
      batchKey,
      inputTokens: 500,
      outputTokens: 100,
    });

    // Baseline cohort at L=1: 2 calls serialized, 1000ms each => 2000ms wall, 100 tok/s.
    const b1 = track(queue.acquire(pi, bgWork("b1"), signal));
    const b2 = track(queue.acquire(pi, bgWork("b2"), signal));
    await flush();
    expect(b1.value).toBeDefined();
    expect(b2.value).toBeUndefined();

    await vi.advanceTimersByTimeAsync(1_000);
    queue.observe(pi, batchSignal(1_000), { deferDrain: true });
    b1.value!.release(done);
    await flush();
    expect(b2.value).toBeDefined();

    await vi.advanceTimersByTimeAsync(1_000);
    queue.observe(pi, batchSignal(1_000), { deferDrain: true });
    b2.value!.release(done);
    await flush();

    const chat = await queue.acquire(pi, run("chat-interrupt"), signal);
    chat.suspend();
    // Resuming chat during an active trial cohort aborts the cohort without setting a ceiling.
    const abortA = track(queue.acquire(pi, bgWork("a1"), signal));
    const abortB = track(queue.acquire(pi, bgWork("a2"), signal));
    await flush();
    expect(abortA.value).toBeDefined();
    expect(abortB.value).toBeDefined();

    const chatInterrupt = track(chat.resume().then(() => true));
    await flush();
    expect(chatInterrupt.value).toBeUndefined();
    expect(yields.length).toBeGreaterThan(0);
    abortA.value!.release({ outcome: "canceled" });
    abortB.value!.release({ outcome: "canceled" });
    await flush();
    expect(chatInterrupt.value).toBe(true);
    chat.release(done);
    await flush();

    // Two winning trial cohorts at L=2 (1.6x slower per call: 1600ms each => 125 tok/s, +25%) promote 1 -> 2.
    for (let round = 1; round <= 2; round += 1) {
      const t1 = track(queue.acquire(pi, bgWork(`t${round}-1`), signal));
      const t2 = track(queue.acquire(pi, bgWork(`t${round}-2`), signal));
      await flush();
      expect(t1.value).toBeDefined();
      expect(t2.value).toBeDefined();

      await vi.advanceTimersByTimeAsync(1_600);
      queue.observe(pi, batchSignal(1_600), { deferDrain: true });
      t1.value!.release(done);
      queue.observe(pi, batchSignal(1_600), { deferDrain: true });
      t2.value!.release(done);
      await flush();
    }

    // Confirmed limit is now 2, so two chats run concurrently.
    const chat1 = track(queue.acquire(pi, run("c1"), signal));
    const chat2 = track(queue.acquire(pi, run("c2"), signal));
    const chat3 = track(queue.acquire(pi, run("c3"), signal));
    await flush();
    expect(chat1.value).toBeDefined();
    expect(chat2.value).toBeDefined();
    expect(chat3.value).toBeUndefined();
    chat1.value!.release(done);
    chat2.value!.release(done);
    await flush();
    expect(chat3.value).toBeDefined();
    chat3.value!.release(done);
  });

  it("clears the half-open gate on operation.completed, compacted, and nothing_to_compact without a latency signal", async () => {
    const pi: ModelEndpoint = { computerId: "runner-local", runtimeType: "pi" };
    for (const successOutcome of [
      "operation.completed",
      "compacted",
      "nothing_to_compact",
    ]) {
      const queue = new ModelQueue(() => ({ initial: 3, max: 3, fixed: true }));
      const initial = await queue.acquire(pi, run("seed"), signal);
      queue.observe(pi, { type: "overload", reason: "rate_limit" });
      initial.release({ outcome: "rate_limited" });

      const isRunProbe = successOutcome === "operation.completed";
      const probe = track(
        queue.acquire(
          pi,
          isRunProbe
            ? run("probe-run")
            : {
                kind: "compaction",
                priority: COMPACTION_PRIORITY,
                key: "probe-compact",
              },
          signal,
        ),
      );
      const follower1 = track(
        queue.acquire(
          pi,
          isRunProbe ? run("f1") : call("memory", "f1"),
          signal,
        ),
      );
      const follower2 = track(
        queue.acquire(
          pi,
          isRunProbe ? run("f2") : call("memory", "f2"),
          signal,
        ),
      );
      await flush();
      expect(probe.value).toBeUndefined();

      await vi.advanceTimersByTimeAsync(5_000);
      expect(probe.value).toBeDefined();
      expect(follower1.value).toBeUndefined();

      // Release with the real Run / Compaction terminal outcome without observing latency first.
      probe.value!.release({ outcome: successOutcome });
      await flush();
      expect(follower1.value).toBeDefined();
      expect(follower2.value).toBeDefined();
      follower1.value!.release({ outcome: "operation.completed" });
      follower2.value!.release({ outcome: "operation.completed" });
    }
  });

  it("releases halfOpenLeaseId on suspend so a suspended probe never deadlocks drain", async () => {
    const pi: ModelEndpoint = { computerId: "runner-local", runtimeType: "pi" };
    const queue = new ModelQueue(() => ({ initial: 2, max: 2, fixed: true }));
    const initial = await queue.acquire(pi, run("seed"), signal);
    queue.observe(pi, { type: "overload", reason: "rate_limit" });
    initial.release({ outcome: "rate_limited" });

    const probe1 = track(queue.acquire(pi, run("probe-1"), signal));
    const probe2 = track(queue.acquire(pi, run("probe-2"), signal));
    const follower = track(queue.acquire(pi, run("follower"), signal));
    await flush();

    await vi.advanceTimersByTimeAsync(5_000);
    expect(probe1.value).toBeDefined();
    expect(probe2.value).toBeUndefined();

    // Suspending the half-open probe lets the next waiter become the half-open probe.
    probe1.value!.suspend();
    await flush();
    expect(probe2.value).toBeDefined();
    expect(follower.value).toBeUndefined();

    // Finishing probe1 while suspended does not deadlock or corrupt gate state.
    probe1.value!.release({ outcome: "operation.canceled" });
    await flush();
    expect(follower.value).toBeUndefined();

    // Once probe2 completes, the gate clears and follower runs.
    probe2.value!.release({ outcome: "operation.completed" });
    await flush();
    expect(follower.value).toBeDefined();
    follower.value!.release({ outcome: "operation.completed" });
  });

  it("maps rate_limited model_invoke outcomes to rate_limit overload and holds back trial retries", async () => {
    expect(
      modelSignal({ outcome: "rate_limited", duration_ms: 120 }, "pi"),
    ).toEqual({ type: "overload", reason: "rate_limit" });

    const pi: ModelEndpoint = { computerId: "runner-local", runtimeType: "pi" };
    const queue = new ModelQueue(() => ({
      initial: 1,
      max: 8,
      strategy: "batch_tps",
    }));
    const batchKey = "wiki|localmodels-byok/demo|chain";
    const chainWork = (key: string) => ({ ...call("wiki", key), batchKey });
    const batchSignal = (latencyMs: number) => ({
      type: "latency" as const,
      source: "call" as const,
      latencyMs,
      endedMsAgo: 0,
      workTokens: 1_500,
      batchKey,
      inputTokens: 500,
      outputTokens: 100,
    });

    // Establish baseline at L=1 via borrowed chain leases.
    const b1 = track(queue.acquire(pi, chainWork("b1"), signal));
    const b2 = track(queue.acquire(pi, chainWork("b2"), signal));
    await flush();
    const borrow1 = b1.value!.borrow();
    await vi.advanceTimersByTimeAsync(1_000);
    queue.observe(pi, batchSignal(1_000), { deferDrain: true });
    borrow1.release(done);
    b1.value!.release(done);
    await flush();
    expect(b2.value).toBeDefined();
    const borrow2 = b2.value!.borrow();
    await vi.advanceTimersByTimeAsync(1_000);
    queue.observe(pi, batchSignal(1_000), { deferDrain: true });
    borrow2.release(done);
    b2.value!.release(done);
    await flush();

    // Trial cohort at L=2 hits rate_limited -> activates 5s gate cooldown & 60s probe cooldown.
    const t1 = track(queue.acquire(pi, chainWork("t1"), signal));
    const t2 = track(queue.acquire(pi, chainWork("t2"), signal));
    await flush();
    expect(t1.value).toBeDefined();
    expect(t2.value).toBeDefined();
    queue.observe(
      pi,
      modelSignal({ outcome: "rate_limited", duration_ms: 50 }, "pi")!,
      { deferDrain: true },
    );
    t1.value!.release({ outcome: "rate_limited" });
    t2.value!.release({ outcome: "rate_limited" });
    await flush();

    // During cooldown, waiters are held; after 5s, only 1 half-open waiter runs.
    const w1 = track(queue.acquire(pi, chainWork("w1"), signal));
    const w2 = track(queue.acquire(pi, chainWork("w2"), signal));
    await flush();
    expect(w1.value).toBeUndefined();
    expect(w2.value).toBeUndefined();

    await vi.advanceTimersByTimeAsync(5_000);
    expect(w1.value).toBeDefined();
    expect(w2.value).toBeUndefined();

    // Half-open waiter hitting rate_limited doubles cooldown to 10s instead of admitting w2 immediately.
    queue.observe(
      pi,
      modelSignal({ outcome: "rate_limited", duration_ms: 50 }, "pi")!,
      { deferDrain: true },
    );
    w1.value!.release({ outcome: "rate_limited" });
    await flush();
    await vi.advanceTimersByTimeAsync(5_000);
    expect(w2.value).toBeUndefined();
    await vi.advanceTimersByTimeAsync(5_000);
    expect(w2.value).toBeDefined();
    w2.value!.release(done);
  });

  it("pins local PolyStrata concurrency by targetModel even when defaultModel is BYOK", async () => {
    const byokId = "localmodels-byok/grok-4.20-0309-non-reasoning";
    const localId =
      "localmodels-lib-qwen4-35b-a3b-gsq-iq3s-poly-gsq-rco-iq3-s/qwen4-35b-a3b-gsq-rco-iq3_s";
    const models = [
      { id: byokId, isDefault: true },
      { id: localId, concurrency: 2, concurrencyFixed: true },
    ];
    const snapshot: LocalModelsSnapshot = {
      ...localModelsSnapshot([
        baseModel({
          id: "qwen4-35b-a3b-gsq-iq3s-poly:GSQ-RCO-IQ3_S",
          pi_model: localId,
          state: "loaded",
          pool: "gpu:0",
          concurrency: 2,
        }),
      ]),
      pools: [
        {
          id: "gpu:0",
          kind: "gpu",
          gpu_index: 0,
          total_bytes: 8 * 1024 ** 3,
          used_bytes: 0,
          holders: [],
        },
      ],
    };

    // Unspecified targetModel keeps existing BYOK default behavior.
    expect(endpointConcurrency(models, snapshot)).toEqual({
      initial: 1,
      max: 8,
      strategy: "batch_tps",
    });
    // Explicit BYOK targetModel resolves BYOK concurrency.
    expect(endpointConcurrency(models, snapshot, byokId)).toEqual({
      initial: 1,
      max: 8,
      strategy: "batch_tps",
    });
    // Explicit local targetModel bypasses BYOK defaultModel and stays pinned to 2 serving slots.
    expect(endpointConcurrency(models, snapshot, localId)).toEqual({
      initial: 2,
      max: 2,
      pinned: true,
    });
    // Also works via loaded localModels snapshot when runtime catalog lacks explicit concurrency.
    expect(
      endpointConcurrency(
        [{ id: byokId, isDefault: true }, { id: localId }],
        snapshot,
        localId,
      ),
    ).toEqual({
      initial: 2,
      max: 2,
      pinned: true,
    });

    // Foreground quiet window follows targetModel as well.
    expect(endpointLocality(models, snapshot, byokId).foregroundHoldMs).toBe(0);
    expect(endpointLocality(models, snapshot, localId).foregroundHoldMs).toBe(
      CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
    );

    // Queue runs two local chats concurrently while isolating BYOK traffic in its own lane.
    let loadedSlots = 1;
    const queue = new ModelQueue((ep) =>
      endpointConcurrency(
        [{ id: byokId, isDefault: true }, { id: localId }],
        {
          ...snapshot,
          models: [{ ...snapshot.models[0]!, concurrency: loadedSlots }],
        },
        ep.model,
      ),
    );
    const localEp: ModelEndpoint = {
      computerId: "runner-win234",
      runtimeType: "pi",
      model: localId,
    };
    const byokEp: ModelEndpoint = {
      computerId: "runner-win234",
      runtimeType: "pi",
      model: byokId,
    };

    const local1 = track(queue.acquire(localEp, run("local-1"), signal));
    const local2 = track(queue.acquire(localEp, run("local-2"), signal));
    const byok1 = track(queue.acquire(byokEp, run("byok-1"), signal));
    await flush();
    expect(local1.value).toBeDefined();
    expect(local2.value).toBeUndefined();
    expect(byok1.value).toBeDefined();

    // Runtime-wide refreshEndpoint without model refreshes the per-model local lane and admits local2.
    loadedSlots = 2;
    queue.refreshEndpoint({ computerId: "runner-win234", runtimeType: "pi" });
    await flush();
    expect(local2.value).toBeDefined();

    local1.value!.release(done);
    local2.value!.release(done);
    byok1.value!.release(done);
  });

  it("does not inherit another loaded local model's pin for an unmeasured local model and preserves configured BYOK concurrency under a local default", () => {
    const modelA = "localmodels-lib-model-a/model-a";
    const modelB = "localmodels-lib-model-b/model-b";
    const byokPrimary = "localmodels-byok/grok-4";
    const byokStale = "localmodels-byok/grok-3-old";

    const models = [
      { id: modelA, isDefault: true, concurrency: 4, concurrencyFixed: true },
      { id: modelB },
      { id: byokPrimary, concurrency: 3, concurrencyFixed: true },
    ];
    const snapshot = localModelsSnapshot([
      baseModel({
        id: "model-a:Q4",
        pi_model: modelA,
        state: "loaded",
        concurrency: 4,
      }),
      baseModel({
        id: "model-b:Q4",
        pi_model: modelB,
        state: "loading",
        concurrency_probing: true,
      }),
    ]);

    // Loaded Model A stays pinned to its own 4 slots.
    expect(endpointConcurrency(models, snapshot, modelA)).toEqual({
      initial: 4,
      max: 4,
      pinned: true,
    });
    // Unmeasured Model B must not inherit Model A's 4-slot pin (would disable adaptive backoff).
    expect(endpointConcurrency(models, snapshot, modelB)).toEqual({
      initial: 1,
      max: 8,
    });
    // Legacy generic local sentinel still falls back to the loaded local summary.
    expect(
      endpointConcurrency(models, snapshot, "localmodels/localmodels-agent"),
    ).toEqual({
      initial: 4,
      max: 4,
      pinned: true,
    });
    // BYOK lookup still finds configured concurrency when defaultModel is local and targetModel is legacy or stale.
    expect(endpointConcurrency(models, snapshot, byokPrimary)).toEqual({
      initial: 3,
      max: 3,
      fixed: true,
    });
    expect(endpointConcurrency(models, snapshot, byokStale)).toEqual({
      initial: 3,
      max: 3,
      fixed: true,
    });
    expect(
      endpointConcurrency(models, snapshot, "localmodels/localmodels-byok"),
    ).toEqual({
      initial: 3,
      max: 3,
      fixed: true,
    });

    // resolveQueueEndpoint maps pi-default and legacy local/BYOK aliases onto concrete lanes.
    const catalog = {
      codex: [],
      claude: [],
      antigravity: [],
      pi: [
        {
          id: modelA,
          label: "Model A",
          runtimeModel: modelA,
          allowedReasoningEffort: [],
          isDefault: true,
        },
        {
          id: byokPrimary,
          label: "Grok",
          runtimeModel: byokPrimary,
          allowedReasoningEffort: [],
          isDefault: false,
        },
      ],
    };
    const concreteLocal = resolveQueueEndpoint(
      "runner-1",
      "pi",
      modelA,
      catalog,
    );
    const defaultLocal = resolveQueueEndpoint(
      "runner-1",
      "pi",
      "pi-default",
      catalog,
    );
    const legacyLocal = resolveQueueEndpoint(
      "runner-1",
      "pi",
      "localmodels/localmodels-agent",
      catalog,
    );
    const legacyByok = resolveQueueEndpoint(
      "runner-1",
      "pi",
      "localmodels/localmodels-byok",
      catalog,
    );
    const unmodeledPi: ModelEndpoint = {
      computerId: "runner-1",
      runtimeType: "pi",
    };

    expect(sameModelEndpoint(concreteLocal, defaultLocal)).toBe(true);
    expect(sameModelEndpoint(concreteLocal, legacyLocal)).toBe(true);
    expect(sameModelEndpoint(concreteLocal, legacyByok)).toBe(false);
    expect(sameModelEndpoint(unmodeledPi, concreteLocal)).toBe(false);
    expect(sameModelEndpoint(unmodeledPi, legacyByok)).toBe(false);
    expect(
      sameModelEndpoint(
        { computerId: "runner-1", runtimeType: "codex", model: "gpt-5" },
        { computerId: "runner-1", runtimeType: "codex" },
      ),
    ).toBe(true);
  });

  it("defers suspend while a borrowed GPU call is active and cancels deferred suspend on resume", async () => {
    const endpoint: ModelEndpoint = {
      computerId: "runner-local",
      runtimeType: "pi",
      model: "localmodels-byok/qwen4",
    };
    const queue = new ModelQueue(() => ({ initial: 1, max: 1, fixed: true }));
    const signal = new AbortController().signal;

    // Case 1: borrow() -> suspend() -> borrower.release()
    // Active count must stay at 1 while borrower runs; waiter B admits ONLY after borrower releases.
    const leaseA = await queue.acquire(endpoint, run("room-a"), signal);
    const borrower1 = leaseA.borrow();
    const waiterB = track(queue.acquire(endpoint, run("room-b"), signal));
    await flush();
    expect(waiterB.value).toBeUndefined();

    leaseA.suspend();
    expect(leaseA.suspended).toBe(true);
    await flush();
    // Waiter B MUST NOT be admitted while borrower1 still holds the GPU slot.
    expect(waiterB.value).toBeUndefined();

    // Once borrower1 releases, the deferred suspension applies and waiter B admits immediately.
    borrower1.release(done);
    await flush();
    expect(waiterB.value).toBeDefined();

    // Complete waiter B and resume + release lease A cleanly.
    waiterB.value!.release(done);
    await leaseA.resume();
    leaseA.release(done);
    await flush();

    // Case 2: borrow() -> suspend() -> resume() -> borrower.release()
    // resume() cancels the deferred suspension so waiter C stays blocked until lease C releases.
    const leaseC = await queue.acquire(endpoint, run("room-c"), signal);
    const borrower2 = leaseC.borrow();
    const waiterD = track(queue.acquire(endpoint, run("room-d"), signal));
    await flush();

    leaseC.suspend();
    expect(leaseC.suspended).toBe(true);
    await leaseC.resume();
    expect(leaseC.suspended).toBe(false);
    borrower2.release(done);
    await flush();
    // Deferred suspension was cancelled, so lease C still owns the single slot.
    expect(waiterD.value).toBeUndefined();

    leaseC.release(done);
    await flush();
    expect(waiterD.value).toBeDefined();
    waiterD.value!.release(done);
  });

  it("gates allowsToolExecutionSuspend to non-constrained multi-slot endpoints", () => {
    const ep: ModelEndpoint = {
      computerId: "runner-local",
      runtimeType: "pi",
      model: "localmodels-byok/qwen4",
    };
    const singleSlot = new ModelQueue(
      () => ({ initial: 1, max: 1, fixed: true }),
      Date.now,
      undefined,
      undefined,
      undefined,
      () => 0,
    );
    expect(singleSlot.allowsToolExecutionSuspend(ep)).toBe(false);

    const constrainedMultiSlot = new ModelQueue(
      () => ({ initial: 2, max: 2, pinned: true }),
      Date.now,
      undefined,
      undefined,
      undefined,
      () => CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
    );
    expect(constrainedMultiSlot.allowsToolExecutionSuspend(ep)).toBe(false);

    const unconstrainedMultiSlot = new ModelQueue(
      () => ({ initial: 2, max: 2, fixed: true }),
      Date.now,
      undefined,
      undefined,
      undefined,
      () => 0,
    );
    expect(unconstrainedMultiSlot.allowsToolExecutionSuspend(ep)).toBe(true);
  });
});

describe("ModelQueue per-place warm slots and shared lanes", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("does not warm a background chain place during a batch_tps baseline cohort", async () => {
    const signal = new AbortController().signal;
    const byok: ModelEndpoint = {
      computerId: "runner-byok",
      runtimeType: "pi",
      model: "localmodels-byok/test",
    };
    const queue = new ModelQueue(() => ({
      initial: 1,
      max: 8,
      strategy: "batch_tps",
    }));
    const chainA = new AbortController().signal;
    const chainB = new AbortController().signal;

    const first = track(
      queue.acquire(
        byok,
        { ...call("wiki", "b1"), chain: chainA, batchKey: "wiki:1" },
        signal,
      ),
    );
    const second = track(
      queue.acquire(
        byok,
        { ...call("wiki", "b2"), chain: chainB, batchKey: "wiki:1" },
        signal,
      ),
    );
    await flush();
    expect(first.value).toBeDefined();
    expect(second.value).toBeUndefined();

    // Completing the first chained call in a baseline cohort must admit the peer immediately (0ms warm wait).
    first.value!.release(done);
    await flush();
    expect(second.value).toBeDefined();
    second.value!.release(done);
  });

  it("keeps warm protection against lower-priority cross-model calls on shared lanes and preserves warm places across concurrent models", async () => {
    const signal = new AbortController().signal;
    const modelA: ModelEndpoint = {
      computerId: "runner-shared",
      runtimeType: "codex",
      model: "model-a",
    };
    const modelB: ModelEndpoint = {
      computerId: "runner-shared",
      runtimeType: "codex",
      model: "model-b",
    };

    // 1-slot shared lane: lower-priority cross-model wiki must not bypass memory chain's warm place.
    const singleQueue = new ModelQueue(() => ({ initial: 1, max: 1 }));
    const chainA = new AbortController().signal;
    const mem = track(
      singleQueue.acquire(
        modelA,
        { ...call("memory", "m1"), chain: chainA },
        signal,
      ),
    );
    await flush();
    expect(mem.value).toBeDefined();
    mem.value!.release(done);

    const wikiB = track(
      singleQueue.acquire(modelB, { ...call("wiki"), key: "w1" }, signal),
    );
    await flush();
    expect(wikiB.value).toBeUndefined();
    await vi.advanceTimersByTimeAsync(CHAIN_NEXT_STEP_MS - 1);
    expect(wikiB.value).toBeUndefined();
    await vi.advanceTimersByTimeAsync(1);
    expect(wikiB.value).toBeDefined();
    wikiB.value!.release(done);

    // Multi-slot shared lane: admitting modelB into a free slot must not invalidate modelA's warm place.
    const multiQueue = new ModelQueue(
      () => ({ initial: 2, max: 2, pinned: true }),
      undefined,
      undefined,
      undefined,
      undefined,
      () => CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
    );
    const chatA = track(
      multiQueue.acquire(
        modelA,
        { ...run("chat-a"), affinity: "room-a" },
        signal,
      ),
    );
    await flush();
    expect(chatA.value).toBeDefined();
    chatA.value!.release(done);

    const chatB = track(
      multiQueue.acquire(
        modelB,
        { ...run("chat-b"), affinity: "room-b" },
        signal,
      ),
    );
    await flush();
    expect(chatB.value).toBeDefined();

    // With pinned=true (task cap=2), taskB is blocked solely because modelA's warm slot 1 stayed warm.
    const taskB = track(
      multiQueue.acquire(
        modelB,
        { priority: runPriorities.task, kind: "task", key: "task-b" },
        signal,
      ),
    );
    await flush();
    expect(taskB.value).toBeUndefined();

    // Same-affinity follow-up for modelA hits its preserved warm slot 1 immediately!
    const followA = track(
      multiQueue.acquire(
        modelA,
        { ...run("chat-a-2"), affinity: "room-a" },
        signal,
      ),
    );
    await flush();
    expect(followA.value).toBeDefined();
    chatB.value!.release(done);
    followA.value!.release(done);
    await vi.advanceTimersByTimeAsync(CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS);
    taskB.value?.release(done);
  });

  it("drops free places before live warm places when capacity shrinks", async () => {
    const signal = new AbortController().signal;
    let slots = 2;
    const ep: ModelEndpoint = {
      computerId: "runner-shrink",
      runtimeType: "pi",
      model: "localmodels-lib-test/test",
    };
    const queue = new ModelQueue(
      () => ({ initial: slots, max: slots, pinned: true }),
      undefined,
      undefined,
      undefined,
      undefined,
      () => CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS,
    );

    // Warm slot 1 while slot 2 remains free.
    const chat1 = track(
      queue.acquire(ep, { ...run("chat-1"), affinity: "room-1" }, signal),
    );
    await flush();
    chat1.value!.release(done);

    // Shrink capacity 2 -> 1: free slot 2 is dropped, warm slot 1 stays protected!
    slots = 1;
    queue.refreshEndpoint(ep);

    const task = track(
      queue.acquire(
        ep,
        { priority: runPriorities.task, kind: "task", key: "t1" },
        signal,
      ),
    );
    await flush();
    expect(task.value).toBeUndefined();

    await vi.advanceTimersByTimeAsync(
      CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS - 1,
    );
    expect(task.value).toBeUndefined();
    await vi.advanceTimersByTimeAsync(1);
    expect(task.value).toBeDefined();
    task.value!.release(done);
  });

  it("never lets a lower-priority waiter's expired locality deadline jump ahead of a higher-priority eligible waiter", async () => {
    const signal = new AbortController().signal;
    const ep: ModelEndpoint = {
      computerId: "runner-prio-deadline",
      runtimeType: "pi",
      model: "localmodels-lib-test/test",
    };
    const queue = new ModelQueue(
      () => ({ initial: 1, max: 1, pinned: true }),
      undefined,
      undefined,
      undefined,
      undefined,
      () => 20_000,
    );

    const chatA = track(
      queue.acquire(ep, { ...run("chat-a"), affinity: "room-a" }, signal),
    );
    await flush();
    expect(chatA.value).toBeDefined();

    // Background wiki (rank 70) queues at t=0 -> locality deadline = 20s.
    const wiki = track(queue.acquire(ep, call("wiki", "wiki-1"), signal));
    await flush();
    expect(wiki.value).toBeUndefined();

    // Task (rank 12) queues at t=15s -> locality deadline = 35s.
    await vi.advanceTimersByTimeAsync(15_000);
    const task = track(
      queue.acquire(
        ep,
        { priority: runPriorities.task, kind: "task", key: "task-1" },
        signal,
      ),
    );
    await flush();
    expect(task.value).toBeUndefined();

    // chatA finishes at t=25s leaving slot 1 warm until 45s.
    // wiki's deadline (20s) has passed, so the warm slot is taken over—by task (rank 12), NOT wiki (rank 70).
    await vi.advanceTimersByTimeAsync(10_000);
    chatA.value!.release(done);
    await flush();
    expect(task.value).toBeDefined();
    expect(wiki.value).toBeUndefined();

    task.value!.release(done);
    await flush();
    expect(wiki.value).toBeDefined();
    wiki.value!.release(done);
  });

  it("starts a probe immediately when #drain consumes the last warm place with waiters remaining", async () => {
    const signal = new AbortController().signal;
    const ep: ModelEndpoint = {
      computerId: "runner-warm-probe",
      runtimeType: "codex",
      model: "gpt-5.4",
    };
    const queue = new ModelQueue(() => ({ initial: 1, max: 4 }), Date.now);

    // Seed baseline latency samples so canStartProbe(now) is ready immediately.
    for (let i = 0; i < 3; i++) {
      const seed = await queue.acquire(ep, call("wiki", `seed-${i}`), signal);
      await vi.advanceTimersByTimeAsync(2_000);
      queue.observe(ep, callLatency(500));
      seed.release(done);
    }

    // Chain A Step 1 completes and warms Slot 1 for CHAIN_NEXT_STEP_MS (1s).
    const chainA = new AbortController().signal;
    const step1 = await queue.acquire(
      ep,
      { ...call("memory", "step-1"), chain: chainA },
      signal,
    );
    await vi.advanceTimersByTimeAsync(200);
    queue.observe(ep, callLatency(500));
    step1.release(done);

    // Peer B queues and blocks on Chain A's warm place.
    const peerB = track(queue.acquire(ep, call("memory", "peer-b"), signal));
    await flush();
    expect(peerB.value).toBeUndefined();

    // Chain A Step 2 arrives 10ms later, consuming warm Slot 1 inside #drain.
    // Clearing the last warm place must re-run #prepareProbe so Peer B is admitted into the probe immediately.
    await vi.advanceTimersByTimeAsync(10);
    const step2 = track(
      queue.acquire(ep, { ...call("memory", "step-2"), chain: chainA }, signal),
    );
    await flush();
    expect(step2.value).toBeDefined();
    expect(peerB.value).toBeDefined();

    step2.value!.release(done);
    peerB.value!.release(done);
  });

  it("resolves #warmHoldMs from the releasing lease's endpoint when concurrent models share a lane", async () => {
    const signal = new AbortController().signal;
    const localDefaultEp: ModelEndpoint = {
      computerId: "runner-shared-hold",
      runtimeType: "pi",
    };
    const externalEp: ModelEndpoint = {
      computerId: "runner-shared-hold",
      runtimeType: "pi",
      model: "custom-cloud/fast",
    };
    const queue = new ModelQueue(
      () => ({ initial: 2, max: 2, pinned: true }),
      undefined,
      undefined,
      undefined,
      undefined,
      (endpoint) =>
        endpoint.model === undefined
          ? CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS
          : 0,
    );

    // Admit local default chat (20s hold) into Slot 1, then external chat (0ms hold) into Slot 2 on the same base lane.
    const localChat = track(
      queue.acquire(
        localDefaultEp,
        { ...run("local-chat"), affinity: "room-local" },
        signal,
      ),
    );
    await flush();
    const externalChat = track(
      queue.acquire(
        externalEp,
        { ...run("ext-chat"), affinity: "room-ext" },
        signal,
      ),
    );
    await flush();
    expect(localChat.value).toBeDefined();
    expect(externalChat.value).toBeDefined();

    // Releasing localChat while externalChat is active must still warm Slot 1 for 20s (not 0ms from externalEp).
    localChat.value!.release(done);
    const task1 = track(
      queue.acquire(
        localDefaultEp,
        { priority: runPriorities.task, kind: "task", key: "t-after-local" },
        signal,
      ),
    );
    await flush();
    expect(task1.value).toBeUndefined();

    // Releasing externalChat (0ms hold) must release Slot 2 cold, admitting task1 immediately without warming Slot 2.
    externalChat.value!.release(done);
    await flush();
    expect(task1.value).toBeDefined();

    // A second task still waits for localChat's 20s warm protection on Slot 1.
    const task2 = track(
      queue.acquire(
        localDefaultEp,
        { priority: runPriorities.task, kind: "task", key: "t-after-ext" },
        signal,
      ),
    );
    await flush();
    expect(task2.value).toBeUndefined();

    await vi.advanceTimersByTimeAsync(
      CONSTRAINED_LOCAL_FOREGROUND_QUIET_MS - 1,
    );
    expect(task2.value).toBeUndefined();
    await vi.advanceTimersByTimeAsync(1);
    expect(task2.value).toBeDefined();

    task1.value!.release(done);
    task2.value!.release(done);
  });
});
