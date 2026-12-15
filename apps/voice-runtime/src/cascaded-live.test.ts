import { once } from "node:events";
import { describe, expect, it, vi } from "vitest";
import { WebSocketServer } from "ws";
import type { ASREvent, ASRProvider, ASRStream } from "./asr.js";
import {
  CascadedLiveSession,
  type CascadedLiveTurnMetrics,
} from "./cascaded-live.js";
import { buildCascadedLocalAsrOptions } from "./live-agent.js";
import { LocalASRProvider } from "./local-asr.js";
import { SonioxASRProvider } from "./soniox.js";
import type {
  CascadedLlmStreamEvent,
  CascadedLlmTurnInput,
} from "./cascaded-llm.js";
import { LiveSessionError, type LiveEvent } from "./live-session.js";
import {
  SileroSpeechActivityDetector,
  type SpeechActivity,
  type SpeechActivityDetector,
} from "./voice-activity.js";

interface Deferred<T = void> {
  readonly promise: Promise<T>;
  readonly resolve: (value: T) => void;
}

function createDeferred<T = void>(): Deferred<T> {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

async function flushMicrotasks(turns = 6): Promise<void> {
  for (let i = 0; i < turns; i += 1) {
    await Promise.resolve();
  }
}

function createFakeAsr() {
  const queue: Array<{ event: ASREvent; consumed: Deferred }> = [];
  let waiter: (() => void) | undefined;
  let closed = false;
  let finalizeWaiter: (() => void) | undefined;

  const push = (event: ASREvent): Promise<void> => {
    const consumed = createDeferred();
    queue.push({ event, consumed });
    waiter?.();
    waiter = undefined;
    return consumed.promise;
  };

  let discardCount = 0;
  let finalizeCount = 0;

  const stream: ASRStream = {
    sendPCM: async () => undefined,
    finalize: async () => {
      finalizeCount += 1;
      finalizeWaiter?.();
      finalizeWaiter = undefined;
    },
    discardPending: () => {
      discardCount += 1;
    },
    finish: async () => undefined,
    close: async () => {
      closed = true;
      waiter?.();
      waiter = undefined;
      while (queue.length > 0) {
        queue.shift()!.consumed.resolve();
      }
    },
    async *events() {
      while (true) {
        if (queue.length > 0) {
          const entry = queue.shift()!;
          yield entry.event;
          // Consumer processed the yielded event synchronously before pulling
          // the next iteration.
          entry.consumed.resolve();
          continue;
        }
        if (closed) return;
        await new Promise<void>((resolve) => {
          waiter = resolve;
        });
      }
    },
  };

  const provider: ASRProvider = {
    open: async () => stream,
  };

  return {
    provider,
    push,
    getDiscardCount: () => discardCount,
    getFinalizeCount: () => finalizeCount,
    waitForFinalize: () =>
      finalizeCount > 0
        ? Promise.resolve()
        : new Promise<void>((resolve) => {
            finalizeWaiter = resolve;
          }),
  };
}

function createScriptedVad(speechSchedule: boolean[]): SpeechActivityDetector {
  let cursor = 0;
  let throughSample = 0;
  return {
    async pushPCM(frame: Int16Array): Promise<SpeechActivity[]> {
      const windows = Math.max(1, Math.floor(frame.length / 512));
      const out: SpeechActivity[] = [];
      for (let i = 0; i < windows; i += 1) {
        const speech = speechSchedule[cursor] ?? false;
        cursor += 1;
        throughSample += 512;
        out.push({
          throughSample,
          speech,
          levelDb: speech ? -20 : -60,
          probability: speech ? 0.92 : 0.05,
        });
      }
      return out;
    },
    close() {
      // no-op
    },
  };
}

async function collectUntil(
  iterator: AsyncIterator<LiveEvent>,
  predicate: (event: LiveEvent) => boolean,
  timeoutMs = 3_000,
): Promise<LiveEvent[]> {
  const collected: LiveEvent[] = [];
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const next = await Promise.race([
      iterator.next(),
      new Promise<never>((_, reject) =>
        setTimeout(
          () => reject(new Error("Timed out waiting for LiveEvent")),
          2_000,
        ),
      ),
    ]);
    if (next.done) break;
    collected.push(next.value);
    if (predicate(next.value)) return collected;
  }
  throw new Error(
    `Condition not met; saw events: ${collected.map((e) => e.type).join(", ")}`,
  );
}

function syntheticSpeechPcm(durationSec: number): Int16Array {
  const samples = Math.round(24_000 * durationSec);
  const pcm = new Int16Array(samples);
  for (let i = 0; i < samples; i += 1) {
    pcm[i] = Math.round(Math.sin((i / 24_000) * Math.PI * 2 * 220) * 6000);
  }
  return pcm;
}

describe("CascadedLiveSession", () => {
  it("runs a full turn with acoustic EOT commit, incremental TTS, and metrics", async () => {
    const asr = createFakeAsr();
    // 10 speech windows (320 ms) followed by 8 silence windows (256 ms).
    const vad = createScriptedVad([
      ...Array<boolean>(10).fill(true),
      ...Array<boolean>(8).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];
    const metricsList: CascadedLiveTurnMetrics[] = [];

    const firstDeltaReady = createDeferred();
    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_test_1",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.86 },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
        agentActorId: "agent_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        await firstDeltaReady.promise;
        yield { type: "delta", text: "It is Friday today, " };
        await Promise.resolve();
        yield { type: "delta", text: "and your afternoon is clear." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.4), // 400 ms voiced tone @ 24 kHz
          sampleRate: 24_000,
        }),
      },
      onTurnMetrics: (m) => metricsList.push(m),
    });

    const iter = session.events()[Symbol.asyncIterator]();
    // 24 kHz frame of 768 samples downsamples to 512 samples (32 ms @ 16 kHz).
    const frame32ms = new Int16Array(768);
    for (let i = 0; i < 10; i += 1) {
      await session.appendAudio(frame32ms);
      if (i === 5) {
        await asr.push({
          kind: "partial",
          text: "What day is it today?",
          startOffsetMs: 0,
          endOffsetMs: 200,
        });
      }
    }
    for (let i = 0; i < 8; i += 1) {
      await session.appendAudio(frame32ms);
    }
    firstDeltaReady.resolve();

    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );

    expect(events.some((e) => e.type === "speech_started")).toBe(true);
    expect(events.some((e) => e.type === "transcript_completed")).toBe(true);
    expect(events.some((e) => e.type === "audio_started")).toBe(true);
    expect(events.some((e) => e.type === "audio_delta")).toBe(true);
    expect(events.some((e) => e.type === "audio_done")).toBe(true);
    expect(llmCalls).toHaveLength(1);
    expect(metricsList).toHaveLength(1);
    expect(metricsList[0]?.eouWaitMs).toBeLessThanOrEqual(220);

    await session.close();
  });

  it("aborts in-flight LLM and TTS on barge-in and truncates history to playedMs", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const receivedInputs: string[] = [];
    const synthSpy = vi.fn(async ({ text }: { text: string }) => ({
      pcm: syntheticSpeechPcm(1.0), // 1000 ms voiced tone @ 24 kHz
      sampleRate: 24_000,
      model: text,
    }));

    const releaseSecondSentence = createDeferred();
    const secondSentenceYielded = createDeferred();
    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_barge",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [{ role: "user", text: "Tell me the whole status update." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        receivedInputs.push(input.input);
        yield {
          type: "delta",
          text: "First sentence played in full. ",
        };
        if (receivedInputs.length === 1) {
          await releaseSecondSentence.promise;
          if (input.signal.aborted) return;
          yield {
            type: "delta",
            text: "Second sentence cut short by barge-in. ",
          };
          secondSentenceYielded.resolve();
          await new Promise<void>((resolve) => {
            if (input.signal.aborted) {
              resolve();
              return;
            }
            input.signal.addEventListener("abort", () => resolve(), {
              once: true,
            });
          });
          if (input.signal.aborted) return;
          yield { type: "delta", text: "Third sentence never spoken." };
        }
        yield { type: "done" };
      },
      tts: { synthesize: synthSpy },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();

    // Wait until audio starts streaming for clause 1, let clause 2 enter the
    // stream while clause 3 is blocked, then interrupt at 600 ms.
    await collectUntil(iter, (ev) => ev.type === "audio_started");
    releaseSecondSentence.resolve();
    await secondSentenceYielded.promise;
    await flushMicrotasks();
    session.cancel({ playedMs: 600, localSpeech: true });

    const cancelEvents = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.canceled === true,
    );
    expect(cancelEvents.some((e) => e.type === "response_finished")).toBe(true);

    // Next turn's prompt should contain truncated spoken text + [interrupted]
    // and MUST NOT contain the unplayed third sentence.
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(receivedInputs.length).toBeGreaterThanOrEqual(2);
    const secondPrompt = receivedInputs[1] ?? "";
    expect(secondPrompt).toContain("[interrupted]");
    expect(secondPrompt).not.toContain("Third sentence never spoken.");

    await session.close();
  });

  it("forwards tool calls and resumes cleanly on sendToolResults and tell()", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    let callCount = 0;

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_tools",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Coordinate tasks.",
        tools: [
          {
            name: "start_task",
            description: "Start background task",
            parameters: { type: "object" },
          },
        ],
        history: [{ role: "user", text: "Research top five TTS models." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (): AsyncIterable<CascadedLlmStreamEvent> {
        callCount += 1;
        if (callCount === 1) {
          yield { type: "delta", text: "On it, starting that deep dive now." };
          yield {
            type: "tool_calls",
            calls: [
              {
                callId: "call_1",
                name: "start_task",
                arguments: '{"goal":"Research top five TTS models"}',
              },
            ],
          };
          yield { type: "done" };
          return;
        }
        yield {
          type: "delta",
          text: "Your research task finished with Kokoro at the top.",
        };
        yield { type: "done" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.2),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    const turn1 = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );
    const toolEv = turn1.find((e) => e.type === "function_calls");
    expect(toolEv).toBeDefined();
    if (toolEv?.type === "function_calls") {
      expect(toolEv.calls[0]?.name).toBe("start_task");
    }

    // Background task finishes later -> note() + tell()
    session.note("Task t1 finished: Kokoro v1.0 INT8 ranked #1.");
    session.tell("Task t1 ended its turn.", false, "upd_1");
    const updateEvents = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.updateId === "upd_1",
    );
    expect(updateEvents.some((e) => e.type === "update_accepted")).toBe(true);
    expect(
      updateEvents.some((e) => e.type === "audio_started" && e.update === true),
    ).toBe(true);

    await session.close();
  });

  it("asks for the result itself on the turn that answers tool results", async () => {
    const seenInputs: string[] = [];
    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_after_tool",
      asr: createFakeAsr().provider,
      vad: createScriptedVad([]),
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Browse with the user.",
        tools: [
          {
            name: "computer_browser",
            description: "Use the browser",
            parameters: { type: "object" },
          },
        ],
        history: [{ role: "user", text: "Search the latest AI news." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (
        input,
      ): AsyncIterable<CascadedLlmStreamEvent> {
        seenInputs.push(input.input);
        if (seenInputs.length === 1) {
          yield {
            type: "tool_calls",
            calls: [
              {
                callId: "call_search",
                name: "computer_browser",
                arguments: '{"action":"search"}',
              },
            ],
          };
          yield { type: "done" };
          return;
        }
        yield { type: "delta", text: "Two new models shipped today." };
        yield { type: "done" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");
    expect(seenInputs[0]).not.toContain("## Current Response");

    session.sendToolResults([
      { callId: "call_search", output: '{"headlines":["Two new models"]}' },
    ]);
    await collectUntil(iter, (ev) => ev.type === "response_finished");
    expect(seenInputs[1]).toContain("[tool_result call_id=call_search]");
    expect(seenInputs[1]).toContain("## Current Response");
    expect(seenInputs[1]).toContain("the final result itself");

    await session.close();
  });

  it("discards buffered ASR state on commit and ignores late finals after the reply finishes", async () => {
    const asr = createFakeAsr();
    // 10 speech windows (320 ms) followed by 8 silence windows (256 ms).
    const vad = createScriptedVad([
      ...Array<boolean>(10).fill(true),
      ...Array<boolean>(8).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_no_dup",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "delta", text: "Sure, I know your background." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.2),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    for (let i = 0; i < 10; i += 1) {
      await session.appendAudio(frame32ms);
      if (i === 5) {
        await asr.push({
          kind: "partial",
          text: "Do you have some background of me.",
          startOffsetMs: 0,
          endOffsetMs: 200,
        });
      }
    }
    for (let i = 0; i < 8; i += 1) {
      await session.appendAudio(frame32ms);
    }

    await collectUntil(iter, (ev) => ev.type === "response_finished");
    expect(llmCalls).toHaveLength(1);
    expect(asr.getDiscardCount()).toBe(1);

    // Even if a provider emits a stale post-commit final after playback ends,
    // it must NOT re-trigger a duplicate turn.
    await asr.push({
      kind: "final",
      text: "Do you have some background of me.",
      startOffsetMs: 0,
      endOffsetMs: 400,
    });
    await flushMicrotasks();
    expect(llmCalls).toHaveLength(1);

    await session.close();
  });

  it("waits for a complete final instead of truncating on an early partial when requireFinalForCommit is enabled", async () => {
    const asr = createFakeAsr();
    // 10 speech windows (320 ms) followed by 16 silence windows (512 ms).
    const vad = createScriptedVad([
      ...Array<boolean>(10).fill(true),
      ...Array<boolean>(16).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_local_final",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.92 },
      turnControllerOptions: {
        requireFinalForCommit: true,
        preemptSilenceMs: 280,
        fastCommitSilenceMs: 480,
        shortUtteranceSilenceMs: 480,
      },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "delta", text: "You have one meeting at three." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.2),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    for (let i = 0; i < 10; i += 1) {
      await session.appendAudio(frame32ms);
      if (i === 5) {
        await asr.push({
          kind: "partial",
          text: "Do you know.",
          startOffsetMs: 0,
          endOffsetMs: 200,
        });
      }
    }
    for (let i = 0; i < 16; i += 1) {
      await session.appendAudio(frame32ms);
    }

    // Silence exceeded 480 ms without a final: must have nudged finalize()
    // and MUST NOT have launched LLM with the truncated partial "Do you know.".
    await asr.waitForFinalize();
    await flushMicrotasks();
    expect(asr.getFinalizeCount()).toBe(1);
    expect(llmCalls).toHaveLength(0);

    // Local ASR finishes decoding the complete utterance -> commits full text!
    await asr.push({
      kind: "final",
      text: "Do you know what meetings I have today?",
      startOffsetMs: 0,
      endOffsetMs: 900,
    });
    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );
    const completed = events.find((ev) => ev.type === "transcript_completed");
    expect(completed).toMatchObject({
      type: "transcript_completed",
      text: "Do you know what meetings I have today?",
    });
    expect(llmCalls).toHaveLength(1);
    expect(llmCalls[0]?.input).toContain(
      "Do you know what meetings I have today?",
    );

    await session.close();
  });

  it("preserves the warm LLM sessionKey across mid-sentence pauses on local ASR", async () => {
    const asr = createFakeAsr();
    // Turn 1: 8 speech windows (256 ms) + 12 silence windows (384 ms -> commits).
    // Turn 2: 8 speech windows, 11 silence windows (352 ms breath pause < 560 ms medium),
    //         8 resumed speech windows, 18 silence windows (576 ms -> commits).
    const vad = createScriptedVad([
      ...Array<boolean>(8).fill(true),
      ...Array<boolean>(12).fill(false),
      ...Array<boolean>(8).fill(true),
      ...Array<boolean>(11).fill(false),
      ...Array<boolean>(8).fill(true),
      ...Array<boolean>(18).fill(false),
    ]);
    const eotScores = [0.9, 0.55, 0.55];
    let eotIndex = 0;
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_keep_cache",
      asr: asr.provider,
      vad,
      eotDetector: {
        predict: async () =>
          eotScores[Math.min(eotIndex++, eotScores.length - 1)]!,
      },
      turnControllerOptions: {
        requireFinalForCommit: true,
        preemptSilenceMs: 240,
        fastCommitSilenceMs: 360,
        mediumCommitSilenceMs: 560,
        shortUtteranceSilenceMs: 360,
      },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "delta", text: "Got it." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.15),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);

    // Turn 1 seeds sessionKey epoch 0.
    for (let i = 0; i < 8; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "final",
      text: "Hello there.",
      startOffsetMs: 0,
      endOffsetMs: 256,
    });
    for (let i = 0; i < 12; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await collectUntil(iter, (ev) => ev.type === "response_finished");
    expect(llmCalls).toHaveLength(1);

    // Turn 2: speak first clause, take a 352 ms breath pause where local ASR
    // emits a final, then resume speaking the second clause.
    for (let i = 0; i < 8; i += 1) {
      await session.appendAudio(frame32ms);
    }
    for (let i = 0; i < 11; i += 1) {
      await session.appendAudio(frame32ms);
      if (i === 8) {
        await asr.push({
          kind: "final",
          text: "Yeah, by the way,",
          startOffsetMs: 640,
          endOffsetMs: 900,
        });
      }
    }
    // No throwaway speculative LLM call should have fired during the breath pause.
    expect(llmCalls).toHaveLength(1);

    // Resume speaking clause 2 and then finish cleanly.
    for (let i = 0; i < 8; i += 1) {
      await session.appendAudio(frame32ms);
    }
    for (let i = 0; i < 18; i += 1) {
      await session.appendAudio(frame32ms);
      if (i === 9) {
        await asr.push({
          kind: "final",
          text: "search for recent AI news.",
          startOffsetMs: 1_248,
          endOffsetMs: 1_550,
        });
      }
    }
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    // Still exactly 2 LLM calls total and BOTH share epoch 0 (warm cache preserved!).
    expect(llmCalls).toHaveLength(2);
    expect(llmCalls[0]?.sessionKey).toMatch(
      /^voice-live:vs_keep_cache:[0-9a-f]{8}:0$/,
    );
    expect(llmCalls[1]?.sessionKey).toBe(llmCalls[0]?.sessionKey);
    expect(llmCalls[1]?.input).toContain(
      "Yeah, by the way, search for recent AI news.",
    );

    await session.close();
  });

  it("keeps the warm LLM sessionKey on barge-in during TTS playout after LLM finishes", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];
    let releaseSecondClause!: () => void;
    let synthCount = 0;

    const firstLlmDone = createDeferred();
    const secondClauseBlocked = createDeferred();
    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_barge_keep_cache",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [{ role: "user", text: "Give me a detailed briefing." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          yield {
            type: "delta",
            text: "Sure thing, here is the first point. And here is the second point that takes longer to play.",
          };
          yield { type: "done", effort: "none", statefulSession: true };
          firstLlmDone.resolve();
          return;
        }
        yield { type: "delta", text: "Okay, switching topics." };
        yield { type: "done", effort: "none", statefulSession: true };
      },
      tts: {
        synthesize: async () => {
          synthCount += 1;
          if (synthCount === 2) {
            secondClauseBlocked.resolve();
            await new Promise<void>((resolve) => {
              releaseSecondClause = resolve;
            });
          }
          return {
            pcm: syntheticSpeechPcm(1.0),
            sampleRate: 24_000,
          };
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();

    // Wait for first clause audio while LLM has already completed and clause 2
    // is still synthesizing, then interrupt mid-playback.
    await collectUntil(iter, (ev) => ev.type === "audio_started");
    await Promise.all([firstLlmDone.promise, secondClauseBlocked.promise]);
    await flushMicrotasks();
    session.cancel({ playedMs: 500, localSpeech: true });
    releaseSecondClause?.();

    await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.canceled === true,
    );

    // Next turn reuses the SAME warm sessionKey (no cache wipe!) and carries
    // the incremental interruption note.
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(2);
    expect(llmCalls[0]?.sessionKey).toMatch(
      /^voice-live:vs_barge_keep_cache:[0-9a-f]{8}:0$/,
    );
    expect(llmCalls[1]?.sessionKey).toBe(llmCalls[0]?.sessionKey);
    expect(llmCalls[1]?.input).toContain("[interrupted]");

    await session.close();
  });

  it("merges short opening fragments for MOSS streaming TTS and caps runaway audio duration", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const synthesizedClauses: string[] = [];
    let firstStreamSignal: AbortSignal | undefined;

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_moss_guard",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [{ role: "user", text: "Introduce yourself." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* () {
        // Short openers below MOSS firstClauseMinWeight (80) merge through
        // complete sentences before the first synthesis starts.
        yield {
          type: "delta",
          text: "\u5f53\u7136\u5440\u3002\u6211\u662f Linger\uff0c\u4f60\u7684\u529e\u516c\u642d\u5b50\u3002\u6bd4\u5982\u4f60\u5f00\u5b8c\u4f1a\uff0c\u6211\u53ef\u4ee5\u5e2e\u4f60\u7ffb\u4e00\u4e0b\u8bb0\u5f55\u3002\u6709\u9700\u8981\u968f\u65f6\u53eb\u6211\u5c31\u884c\u3002",
        };
        yield { type: "done", effort: "none" };
      },
      tts: {
        modelId: "moss-tts-nano-100m",
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.2),
          sampleRate: 24_000,
        }),
        synthesizeStream: async function* (input) {
          const isFirst = synthesizedClauses.length === 0;
          if (isFirst) firstStreamSignal = input.signal;
          synthesizedClauses.push(input.text);
          // Simulate a missed-EOS runaway stream emitting 25 seconds of audio
          // on the first clause, and normal 0.5 s audio on subsequent clauses.
          const chunks = isFirst ? 50 : 1;
          for (let i = 0; i < chunks; i += 1) {
            if (input.signal.aborted) return;
            yield {
              pcm: syntheticSpeechPcm(0.5),
              sampleRate: 24_000,
            };
          }
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );

    // Must merge short opening sentences below the 80-weight MOSS floor into
    // one coherent opening clause before splitting the trailing sentence.
    expect(synthesizedClauses).toHaveLength(2);
    expect(synthesizedClauses[0]).toBe(
      "\u5f53\u7136\u5440\u3002\u6211\u662f Linger\uff0c\u4f60\u7684\u529e\u516c\u642d\u5b50\u3002\u6bd4\u5982\u4f60\u5f00\u5b8c\u4f1a\uff0c\u6211\u53ef\u4ee5\u5e2e\u4f60\u7ffb\u4e00\u4e0b\u8bb0\u5f55\u3002",
    );
    expect(synthesizedClauses[1]).toBe(
      "\u6709\u9700\u8981\u968f\u65f6\u53eb\u6211\u5c31\u884c\u3002",
    );

    // Runaway 25 s stream on clause 1 must be capped cleanly and aborted
    // upstream without failing the turn.
    const totalSamples = events.reduce(
      (sum, ev) => (ev.type === "audio_delta" ? sum + ev.pcm.length : sum),
      0,
    );
    const totalSeconds = totalSamples / 24_000;
    expect(totalSeconds).toBeGreaterThan(2);
    expect(totalSeconds).toBeLessThan(19);
    expect(firstStreamSignal?.aborted).toBe(true);
    expect(events.some((ev) => ev.type === "provider_error")).toBe(false);

    await session.close();
  });

  it("aborts MOSS post-speech silence runaways before phantom speech plays and advances to the next clause", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const synthesizedClauses: string[] = [];
    let firstStreamSignal: AbortSignal | undefined;
    let activeStreams = 0;
    let maxConcurrentStreams = 0;
    let phantomChunkEmitted = false;

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_moss_silence_breaker",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [{ role: "user", text: "Check meetings." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* () {
        // Long run-on exceeding MOSS firstClauseForceWeight (210) hits a forced
        // comma split so TTS closes the trailing comma with a period while UI
        // preserves the original comma.
        yield {
          type: "delta",
          text: "\u597d\u5440\uff0c\u6211\u7ffb\u4e00\u4e0b\u4f60\u6700\u8fd1\u7684\u4f1a\u8bae\u8bb0\u5f55\uff0c\u770b\u770b\u5927\u5bb6\u804a\u4e86\u4ec0\u4e48\u5185\u5bb9\uff0c\u6709\u6ca1\u6709\u9700\u8981\u4f60\u4eb2\u81ea\u8ddf\u8fdb\u7684\u91cd\u70b9\u4e8b\u9879\uff0c\u8fd8\u6709\u4e0a\u5468\u5b9a\u4e0b\u6765\u7684\u4ea4\u4ed8\u65f6\u95f4\u8868\u548c\u98ce\u9669\u6e05\u5355\uff0c\u7b49\u4f1a\u513f\u4e00\u8d77\u544a\u8bc9\u4f60\u3002",
        };
        yield { type: "done", effort: "none" };
      },
      tts: {
        modelId: "moss-tts-nano-100m",
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.2),
          sampleRate: 24_000,
        }),
        synthesizeStream: async function* (input) {
          activeStreams += 1;
          maxConcurrentStreams = Math.max(maxConcurrentStreams, activeStreams);
          const isFirst = synthesizedClauses.length === 0;
          if (isFirst) firstStreamSignal = input.signal;
          synthesizedClauses.push(input.text);
          try {
            if (isFirst) {
              // 4.0 s real speech (covers clause length), then 3.0 s dead
              // silence (missed EOS), then phantom speech that must NEVER play.
              yield { pcm: syntheticSpeechPcm(4.0), sampleRate: 24_000 };
              for (let i = 0; i < 6; i += 1) {
                if (input.signal.aborted) return;
                yield { pcm: new Int16Array(24_000 * 0.5), sampleRate: 24_000 };
              }
              if (!input.signal.aborted) {
                phantomChunkEmitted = true;
                yield { pcm: syntheticSpeechPcm(1.0), sampleRate: 24_000 };
              }
            } else {
              yield { pcm: syntheticSpeechPcm(0.4), sampleRate: 24_000 };
            }
          } finally {
            activeStreams -= 1;
          }
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );

    // MOSS serializes synthesis (never queues concurrent streams behind the lock).
    expect(maxConcurrentStreams).toBe(1);
    expect(synthesizedClauses).toHaveLength(2);
    // Forced trailing comma is closed with a fullwidth period for MOSS TTS only.
    expect(synthesizedClauses[0]?.endsWith("\u3002")).toBe(true);
    // UI text_delta preserves the original LLM punctuation and delivers BOTH clauses.
    const displayedText = events
      .filter((ev) => ev.type === "text_delta")
      .map((ev) => ev.text)
      .join("");
    expect(displayedText).toContain(
      "\u6709\u6ca1\u6709\u9700\u8981\u4f60\u4eb2\u81ea\u8ddf\u8fdb\u7684\u91cd\u70b9\u4e8b\u9879\uff0c",
    );
    expect(displayedText).toContain(
      "\u7b49\u4f1a\u513f\u4e00\u8d77\u544a\u8bc9\u4f60\u3002",
    );

    // Clause 0 aborted on the 2.5 s post-speech silence stretch before phantom speech.
    expect(firstStreamSignal?.aborted).toBe(true);
    expect(phantomChunkEmitted).toBe(false);
    expect(events.some((ev) => ev.type === "provider_error")).toBe(false);

    await session.close();
  });

  it("does not prematurely cut a MOSS sentence on an opening interjection pause", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const synthesizedClauses: string[] = [];
    let firstStreamSignal: AbortSignal | undefined;
    let tailSpeechEmitted = false;

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_moss_interjection_pause",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [{ role: "user", text: "Can you hear me?" }],
        tenantId: "tenant_1",
      },
      llmStream: async function* () {
        // 50-char single sentence (weight 175 <= MOSS firstClauseForceWeight 210)
        // must stay intact as one clause without mid-sentence comma splitting.
        yield {
          type: "delta",
          text: "\u55ef\uff0c\u4f60\u8bf4\u7684\u8bdd\u6211\u542c\u5f97\u6e05\uff0c\u4f46\u5149\u51ed\u8fd9\u6bb5\u901a\u8bdd\uff0c\u6211\u5206\u8fa8\u4e0d\u51fa\u5916\u9762\u6709\u4ec0\u4e48\u58f0\u97f3\uff0c\u4f60\u53ef\u4ee5\u628a\u9ea6\u514b\u98ce\u62ff\u8fd1\u4e00\u70b9\u518d\u8bd5\u8bd5\u3002",
        };
        yield { type: "done", effort: "none" };
      },
      tts: {
        modelId: "moss-tts-nano-100m",
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.2),
          sampleRate: 24_000,
        }),
        synthesizeStream: async function* (input) {
          firstStreamSignal = input.signal;
          synthesizedClauses.push(input.text);
          // Opening interjection ("en,") = 440 ms voiced, followed by a 2.0 s
          // pause, followed by 3.0 s for the rest of the sentence.
          yield { pcm: syntheticSpeechPcm(0.44), sampleRate: 24_000 };
          for (let i = 0; i < 4; i += 1) {
            if (input.signal.aborted) return;
            yield { pcm: new Int16Array(24_000 * 0.5), sampleRate: 24_000 };
          }
          if (!input.signal.aborted) {
            tailSpeechEmitted = true;
            yield { pcm: syntheticSpeechPcm(3.0), sampleRate: 24_000 };
          }
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );

    expect(synthesizedClauses).toHaveLength(1);
    expect(firstStreamSignal?.aborted).toBe(false);
    expect(tailSpeechEmitted).toBe(true);
    const totalSamples = events
      .filter((ev) => ev.type === "audio_delta")
      .reduce((sum, ev) => sum + ev.pcm.length, 0);
    // All 3.44 s of speech (plus capped pause) must play completely.
    expect(totalSamples / 24_000).toBeGreaterThan(3.5);
    expect(events.some((ev) => ev.type === "provider_error")).toBe(false);

    await session.close();
  });

  it("drains multi-clause LLM replies immediately so barge-in keeps the warm prompt cache", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: Array<{ sessionKey?: string; input: string }> = [];
    let releaseFirstAudio: (() => void) | undefined;
    const firstLlmDrained = createDeferred();

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_long_barge_cache",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [{ role: "user", text: "Give me a full summary." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push({ sessionKey: input.sessionKey, input: input.input });
        if (llmCalls.length === 1) {
          // 5 distinct sentences (more than lookahead + 1).
          yield {
            type: "delta",
            text: "Sentence one is complete here. Sentence two adds more details. Sentence three continues the list. Sentence four adds context. Sentence five wraps everything up.",
          };
          yield { type: "done", effort: "none", statefulSession: true };
          firstLlmDrained.resolve();
          return;
        } else {
          yield { type: "delta", text: "Got it, moving on." };
        }
        yield { type: "done", effort: "none", statefulSession: true };
      },
      tts: {
        modelId: "moss-tts-nano-100m",
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.2),
          sampleRate: 24_000,
        }),
        synthesizeStream: async function* (input) {
          yield { pcm: syntheticSpeechPcm(0.4), sampleRate: 24_000 };
          if (llmCalls.length === 1 && !input.signal.aborted) {
            await new Promise<void>((resolve) => {
              releaseFirstAudio = resolve;
              input.signal.addEventListener("abort", () => resolve(), {
                once: true,
              });
            });
          }
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "audio_started");
    // Wait until the producer finishes draining the 5-sentence LLM stream while
    // clause 0 is still streaming audio.
    await firstLlmDrained.promise;
    await flushMicrotasks();
    session.cancel({ playedMs: 300, localSpeech: true });
    releaseFirstAudio?.();
    await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.canceled === true,
    );

    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(2);
    expect(llmCalls[0]?.sessionKey).toMatch(
      /^voice-live:vs_long_barge_cache:[0-9a-f]{8}:0$/,
    );
    expect(llmCalls[1]?.sessionKey).toBe(llmCalls[0]?.sessionKey);
    expect(llmCalls[1]?.input).toContain("[interrupted]");

    await session.close();
  });

  it("keeps listening while the LLM is thinking and merges continued speech into one turn", async () => {
    const asr = createFakeAsr();
    // Utterance part 1: 6 speech + 12 silence -> commits -> slow cold LLM starts.
    // While LLM is still thinking (zero audio yet), user continues speaking:
    // 6 speech + 12 silence -> cancels silent LLM and merges part 1 + part 2.
    const vad = createScriptedVad([
      ...Array<boolean>(6).fill(true),
      ...Array<boolean>(12).fill(false),
      ...Array<boolean>(6).fill(true),
      ...Array<boolean>(12).fill(false),
    ]);
    const llmCalls: Array<{ input: string; aborted: boolean }> = [];
    let firstLlmSignal: AbortSignal | undefined;

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_continue_while_thinking",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.85 },
      turnControllerOptions: {
        requireFinalForCommit: true,
        preemptSilenceMs: 160,
        fastCommitSilenceMs: 320,
        mediumCommitSilenceMs: 480,
        shortUtteranceSilenceMs: 320,
      },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        const entry = { input: input.input, aborted: false };
        llmCalls.push(entry);
        if (llmCalls.length === 1) {
          firstLlmSignal = input.signal;
          await new Promise<void>((resolve) => {
            if (input.signal.aborted) {
              entry.aborted = true;
              resolve();
              return;
            }
            input.signal.addEventListener(
              "abort",
              () => {
                entry.aborted = true;
                resolve();
              },
              { once: true },
            );
          });
          if (input.signal.aborted) return;
        }
        yield { type: "delta", text: "Good evening, tomorrow will be sunny." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.2),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);

    // Part 1 commits and starts the slow cold LLM call.
    for (let i = 0; i < 6; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "final",
      text: "Hello, good evening.",
      startOffsetMs: 0,
      endOffsetMs: 192,
    });
    for (let i = 0; i < 12; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await collectUntil(iter, (ev) => ev.type === "response_started");
    expect(llmCalls).toHaveLength(1);

    // User keeps speaking while the cold LLM has not emitted any audio yet.
    // CascadedLiveSession emits speech_started FIRST without premature abort;
    // the caller (LiveVoiceWorker) owns calling cancel() to abort and carry Turn 1.
    for (let i = 0; i < 6; i += 1) {
      await session.appendAudio(frame32ms);
    }
    const speechEvent = await collectUntil(
      iter,
      (ev) => ev.type === "speech_started",
    );
    expect(speechEvent.some((ev) => ev.type === "response_finished")).toBe(
      false,
    );
    expect(firstLlmSignal?.aborted).toBe(false);
    session.cancel();
    expect(firstLlmSignal?.aborted).toBe(true);
    await asr.push({
      kind: "final",
      text: "Can you check tomorrow's weather?",
      startOffsetMs: 600,
      endOffsetMs: 800,
    });
    for (let i = 0; i < 12; i += 1) {
      await session.appendAudio(frame32ms);
    }

    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.canceled === false,
    );

    expect(llmCalls).toHaveLength(2);
    const completed = events.find((ev) => ev.type === "transcript_completed");
    expect(completed).toMatchObject({
      type: "transcript_completed",
      text: "Hello, good evening. Can you check tomorrow's weather?",
    });
    expect(llmCalls[1]?.input).toContain(
      "Hello, good evening. Can you check tomorrow's weather?",
    );

    await session.close();
  });

  it("preserves an active barge-in utterance when cancel() stops playback", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([
      ...Array<boolean>(6).fill(true),
      ...Array<boolean>(12).fill(false),
    ]);
    const llmCalls: string[] = [];
    let releaseSecondClause: (() => void) | undefined;
    let synthCount = 0;

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_barge_preserve_input",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      turnControllerOptions: {
        requireFinalForCommit: true,
        preemptSilenceMs: 160,
        fastCommitSilenceMs: 320,
        shortUtteranceSilenceMs: 320,
      },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [{ role: "user", text: "Read the whole summary." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input.input);
        if (llmCalls.length === 1) {
          yield {
            type: "delta",
            text: "First sentence playing now. Second sentence waiting.",
          };
        } else {
          yield {
            type: "delta",
            text: "Stopped, listening to your new topic.",
          };
        }
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => {
          synthCount += 1;
          if (synthCount === 2) {
            await new Promise<void>((resolve) => {
              releaseSecondClause = resolve;
            });
          }
          return {
            pcm: syntheticSpeechPcm(0.8),
            sampleRate: 24_000,
          };
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "audio_started");

    // LiveVoiceWorker admits barge-in audio and forwards pre-roll + speech.
    for (let i = 0; i < 6; i += 1) {
      await session.appendAudio(frame32ms);
    }
    // LiveVoiceWorker sees speech_started and cancels the playing reply.
    await collectUntil(iter, (ev) => ev.type === "speech_started");
    session.cancel({ playedMs: 400, localSpeech: false });
    releaseSecondClause?.();
    await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.canceled === true,
    );

    // The barge-in utterance opened before cancel() must finish and commit intact.
    await asr.push({
      kind: "final",
      text: "Wait, check my calendar instead.",
      startOffsetMs: 0,
      endOffsetMs: 192,
    });
    for (let i = 0; i < 12; i += 1) {
      await session.appendAudio(frame32ms);
    }

    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.canceled === false,
    );
    const completed = events.find((ev) => ev.type === "transcript_completed");
    expect(completed).toMatchObject({
      type: "transcript_completed",
      text: "Wait, check my calendar instead.",
    });
    expect(llmCalls).toHaveLength(2);
    expect(llmCalls[1]).toContain("Wait, check my calendar instead.");

    await session.close();
  });

  it("deducts trailing clause silence from inter-clause pauses instead of stacking both", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    let synthIndex = 0;

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_deduct_pause",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [{ role: "user", text: "Give me two short sentences." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* () {
        yield {
          type: "delta",
          text: "First sentence ends. Second sentence follows right after.",
        };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => {
          synthIndex += 1;
          if (synthIndex === 1) {
            // 200 ms voiced + 200 ms trailing silence -> only 160 ms extra pause needed for 360 ms total.
            const voiced = syntheticSpeechPcm(0.2);
            const trailingSilence = new Int16Array(24_000 * 0.2);
            const combined = new Int16Array(
              voiced.length + trailingSilence.length,
            );
            combined.set(voiced);
            return { pcm: combined, sampleRate: 24_000 };
          }
          return { pcm: syntheticSpeechPcm(0.2), sampleRate: 24_000 };
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );

    const totalSamples = events
      .filter((ev) => ev.type === "audio_delta")
      .reduce((sum, ev) => sum + ev.pcm.length, 0);
    // Expected: 200 ms voiced + 200 ms trailing silence + 160 ms deducted pause + 200 ms voiced = 760 ms
    // (NOT 960 ms from stacking 200 ms + 360 ms).
    expect(synthIndex).toBe(2);
    expect(totalSamples).toBe(Math.round(24_000 * 0.76));

    await session.close();
  });

  it("merges consecutive short sentences for MOSS into continuous synthesis calls", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const synthesizedClauses: string[] = [];

    const llmStreamDone = createDeferred();
    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_moss_merge_short",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [{ role: "user", text: "Summarize my afternoon." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* () {
        // Stream 5 short CJK sentences token-by-token like real LLM output.
        yield {
          type: "delta",
          text: "\u597d\u7684\u3002\u6211\u5e2e\u4f60\u770b\u4e86\u4e00\u4e0b\u4eca\u5929\u4e0b\u5348\u7684\u5b89\u6392\u3002",
        };
        await Promise.resolve();
        yield {
          type: "delta",
          text: "\u4e09\u70b9\u6709\u4e2a\u4ea7\u54c1\u8bc4\u5ba1\u3002",
        };
        await Promise.resolve();
        yield {
          type: "delta",
          text: "\u56db\u70b9\u534a\u8981\u548c\u8bbe\u8ba1\u5bf9\u4e00\u4e0b\u7a3f\u5b50\u3002",
        };
        await Promise.resolve();
        yield {
          type: "delta",
          text: "\u53e6\u5916\u6709\u4e00\u5c01\u90ae\u4ef6\u9700\u8981\u4f60\u786e\u8ba4\u3002",
        };
        await Promise.resolve();
        yield {
          type: "delta",
          text: "\u9700\u8981\u6211\u5148\u8d77\u8349\u56de\u590d\u5417\uff1f",
        };
        yield { type: "done", effort: "none" };
        llmStreamDone.resolve();
      },
      tts: {
        modelId: "moss-tts-nano-100m",
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.2),
          sampleRate: 24_000,
        }),
        synthesizeStream: async function* (input) {
          synthesizedClauses.push(input.text);
          // Let the LLM finish streaming while clause 0 is synthesizing.
          await llmStreamDone.promise;
          await flushMicrotasks();
          yield { pcm: syntheticSpeechPcm(0.4), sampleRate: 24_000 };
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    // Clause 0 absorbs the short opening sentences up to the 80-weight MOSS
    // prosody floor; the remaining buffered sentences merge into ONE continuous
    // MOSS synthesis call.
    expect(synthesizedClauses).toHaveLength(2);
    expect(synthesizedClauses[0]).toBe(
      "\u597d\u7684\u3002\u6211\u5e2e\u4f60\u770b\u4e86\u4e00\u4e0b\u4eca\u5929\u4e0b\u5348\u7684\u5b89\u6392\u3002\u4e09\u70b9\u6709\u4e2a\u4ea7\u54c1\u8bc4\u5ba1\u3002",
    );
    expect(synthesizedClauses[1]).toBe(
      "\u56db\u70b9\u534a\u8981\u548c\u8bbe\u8ba1\u5bf9\u4e00\u4e0b\u7a3f\u5b50\u3002\u53e6\u5916\u6709\u4e00\u5c01\u90ae\u4ef6\u9700\u8981\u4f60\u786e\u8ba4\u3002\u9700\u8981\u6211\u5148\u8d77\u8349\u56de\u590d\u5417\uff1f",
    );

    await session.close();
  });

  it("pre-warms the stateful LLM session on open so Turn 1 reuses the seeded thread and sends incremental input", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([
      ...Array<boolean>(8).fill(true),
      ...Array<boolean>(12).fill(false),
      ...Array<boolean>(8).fill(true),
      ...Array<boolean>(12).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];
    let releaseWarmup!: () => void;
    let activeCalls = 0;
    let maxConcurrentCalls = 0;

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_llm_warmup",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      warmUpLlm: true,
      turnControllerOptions: {
        requireFinalForCommit: true,
        preemptSilenceMs: 200,
        fastCommitSilenceMs: 320,
        shortUtteranceSilenceMs: 320,
      },
      setup: {
        instructions: "Speak concisely.",
        tools: [
          {
            name: "check_reminders",
            description: "Check reminders",
            parameters: { type: "object" },
          },
        ],
        history: [{ role: "user", text: "Earlier room history context." }],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        activeCalls += 1;
        maxConcurrentCalls = Math.max(maxConcurrentCalls, activeCalls);
        try {
          if (llmCalls.length === 1) {
            await new Promise<void>((resolve) => {
              releaseWarmup = resolve;
            });
            yield {
              type: "done",
              effort: "none",
              statefulSession: true,
              sessionInstanceId: "inst_warmup",
            };
            return;
          }
          yield {
            type: "delta",
            text:
              llmCalls.length === 2 ? "Here and ready." : "Got your follow-up.",
          };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_warmup",
          };
        } finally {
          activeCalls -= 1;
        }
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.15),
          sampleRate: 24_000,
        }),
      },
    });

    // Warm-up started immediately on open with explicit warmup: true, the exact
    // same tools and sessionKey, warming only the stable prefix without history.
    expect(llmCalls).toHaveLength(1);
    expect(llmCalls[0]?.warmup).toBe(true);
    expect(llmCalls[0]?.turnKey).toMatch(/^vs_llm_warmup:[0-9a-f]{8}:warmup$/);
    expect(llmCalls[0]?.sessionKey).toMatch(
      /^voice-live:vs_llm_warmup:[0-9a-f]{8}:0$/,
    );
    expect(llmCalls[0]?.tools).toHaveLength(1);
    expect(llmCalls[0]?.input).not.toContain("Earlier room history context.");
    expect(llmCalls[0]?.input).toContain('{"speech":"ready","tool_calls":[]}');
    expect(llmCalls[0]?.input).not.toContain('{"speech":"","tool_calls":[]}');

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    // User speaks while warm-up is still running; Turn 1 must join warm-up
    // serially rather than colliding on the same sessionKey.
    for (let i = 0; i < 8; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "final",
      text: "Hello there.",
      startOffsetMs: 0,
      endOffsetMs: 256,
    });
    for (let i = 0; i < 12; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await collectUntil(iter, (ev) => ev.type === "response_started");
    await flushMicrotasks();
    expect(llmCalls).toHaveLength(1);

    releaseWarmup();
    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );

    expect(maxConcurrentCalls).toBe(1);
    expect(llmCalls).toHaveLength(2);
    // Turn 1 reuses epoch 0 (with expectedSessionInstanceId from warm-up) and
    // delivers the deferred Room history once alongside the first user turn.
    expect(llmCalls[1]?.warmup).toBeUndefined();
    expect(llmCalls[1]?.sessionKey).toBe(llmCalls[0]?.sessionKey);
    expect(llmCalls[1]?.expectedSessionInstanceId).toBe("inst_warmup");
    expect(llmCalls[1]?.input).toContain("Earlier room history context.");
    expect(llmCalls[1]?.input).toContain("USER: Hello there.");
    expect(events.some((ev) => ev.type === "provider_error")).toBe(false);

    // Turn 2 reuses the same epoch 0 thread and switches to incremental delta input.
    for (let i = 0; i < 8; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "final",
      text: "And a second question.",
      startOffsetMs: 640,
      endOffsetMs: 900,
    });
    for (let i = 0; i < 12; i += 1) {
      await session.appendAudio(frame32ms);
    }
    const turn2Events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );

    expect(llmCalls).toHaveLength(3);
    expect(llmCalls[2]?.sessionKey).toBe(llmCalls[0]?.sessionKey);
    expect(llmCalls[2]?.expectedSessionInstanceId).toBe("inst_warmup");
    expect(llmCalls[2]?.input).toContain("USER: And a second question.");
    expect(llmCalls[2]?.input).not.toContain("Earlier room history context.");
    expect(llmCalls[2]?.input).not.toContain("USER: Hello there.");
    expect(turn2Events.some((ev) => ev.type === "provider_error")).toBe(false);

    await session.close();
  });

  it("preserves deferred Room history across session_stale reseed on Turn 1 after warm-up", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([
      ...Array<boolean>(6).fill(true),
      ...Array<boolean>(12).fill(false),
      ...Array<boolean>(6).fill(true),
      ...Array<boolean>(12).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];
    const warmupDone = createDeferred();

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_warmup_stale_turn1",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      warmUpLlm: true,
      turnControllerOptions: {
        requireFinalForCommit: true,
        preemptSilenceMs: 200,
        fastCommitSilenceMs: 320,
        shortUtteranceSilenceMs: 320,
      },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [{ role: "user", text: "Unanswered earlier room request." }],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (input.warmup === true) {
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_old",
          };
          warmupDone.resolve();
          return;
        }
        if (input.expectedSessionInstanceId === "inst_old") {
          yield {
            type: "error",
            code: "session_stale",
            message: "Resident session expired before Turn 1",
          };
          return;
        }
        yield {
          type: "delta",
          text: input.turnKey.endsWith(":reseed")
            ? "Reseeded answer."
            : "Incremental follow-up.",
        };
        yield {
          type: "done",
          effort: "none",
          statefulSession: true,
          sessionInstanceId: "inst_fresh",
        };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.15),
          sampleRate: 24_000,
        }),
      },
    });

    await warmupDone.promise;
    await flushMicrotasks();

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    // Turn 1 hits session_stale on epoch 0 and transparently reseeds on epoch 1.
    for (let i = 0; i < 6; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "final",
      text: "Hello after stale.",
      startOffsetMs: 0,
      endOffsetMs: 192,
    });
    for (let i = 0; i < 12; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    // Turn 2 continues incrementally on epoch 1.
    for (let i = 0; i < 6; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "final",
      text: "Next question.",
      startOffsetMs: 576,
      endOffsetMs: 800,
    });
    for (let i = 0; i < 12; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(4);
    expect(llmCalls[0]?.input).not.toContain(
      "Unanswered earlier room request.",
    );
    expect(llmCalls[1]?.sessionKey).toMatch(
      /^voice-live:vs_warmup_stale_turn1:[0-9a-f]{8}:0$/,
    );
    expect(llmCalls[1]?.input).toContain("Unanswered earlier room request.");
    const reseedKey = llmCalls[1]!.sessionKey!.replace(/:0$/, ":1");
    expect(llmCalls[2]?.sessionKey).toBe(reseedKey);
    expect(llmCalls[2]?.expectedSessionInstanceId).toBeUndefined();
    expect(llmCalls[2]?.input).toContain("Unanswered earlier room request.");
    expect(llmCalls[2]?.input).toContain("USER: Hello after stale.");
    expect(llmCalls[3]?.sessionKey).toBe(reseedKey);
    expect(llmCalls[3]?.expectedSessionInstanceId).toBe("inst_fresh");
    expect(llmCalls[3]?.input).toContain("USER: Next question.");
    expect(llmCalls[3]?.input).not.toContain(
      "Unanswered earlier room request.",
    );

    await session.close();
  });

  it("rotates sessionKey and proceeds cleanly if background LLM warm-up stalls past budget", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];
    let warmupSignal: AbortSignal | undefined;

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_llm_warmup_timeout",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      warmUpLlm: true,
      llmWarmupJoinTimeoutMs: 30,
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [{ role: "user", text: "Prior context to preserve." }],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          warmupSignal = input.signal;
          await new Promise<void>((resolve) => {
            input.signal.addEventListener("abort", () => resolve(), {
              once: true,
            });
          });
          return;
        }
        yield { type: "delta", text: "Recovered cleanly." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.15),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );

    expect(warmupSignal?.aborted).toBe(true);
    expect(llmCalls).toHaveLength(2);
    expect(llmCalls[0]?.sessionKey).toMatch(
      /^voice-live:vs_llm_warmup_timeout:[0-9a-f]{8}:0$/,
    );
    expect(llmCalls[1]?.sessionKey).toBe(
      llmCalls[0]!.sessionKey!.replace(/:0$/, ":1"),
    );
    expect(llmCalls[1]?.input).toContain("Prior context to preserve.");
    expect(events.some((ev) => ev.type === "provider_error")).toBe(false);

    await session.close();
  });

  it("keeps full conversation history across warm-up and turns on stateless runtimes", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([
      ...Array<boolean>(6).fill(true),
      ...Array<boolean>(12).fill(false),
      ...Array<boolean>(6).fill(true),
      ...Array<boolean>(12).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const warmupDone = createDeferred();
    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_stateless_runtime",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      warmUpLlm: true,
      turnControllerOptions: {
        requireFinalForCommit: true,
        preemptSilenceMs: 200,
        fastCommitSilenceMs: 320,
        shortUtteranceSilenceMs: 320,
      },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [{ role: "user", text: "Room background context." }],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          // Stateless runtime (Claude Code / local or BYOK Pi): statefulSession=false.
          yield { type: "done", effort: "none", statefulSession: false };
          warmupDone.resolve();
          return;
        }
        if (llmCalls.length === 2) {
          yield { type: "delta", text: "First answer." };
          yield { type: "done", effort: "none", statefulSession: false };
          return;
        }
        yield { type: "delta", text: "Second answer." };
        // Omitted statefulSession also defaults conservatively to stateless.
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.15),
          sampleRate: 24_000,
        }),
      },
    });

    await warmupDone.promise;
    await flushMicrotasks();
    expect(llmCalls).toHaveLength(1);

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    // Turn 1
    for (let i = 0; i < 6; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "final",
      text: "My favorite color is blue.",
      startOffsetMs: 0,
      endOffsetMs: 192,
    });
    for (let i = 0; i < 12; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    // Turn 2
    for (let i = 0; i < 6; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "final",
      text: "What color did I mention?",
      startOffsetMs: 600,
      endOffsetMs: 800,
    });
    for (let i = 0; i < 12; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(3);
    // Turn 1 must still include pre-call room history because warm-up was stateless.
    expect(llmCalls[1]?.input).toContain("Room background context.");
    expect(llmCalls[1]?.input).toContain("USER: My favorite color is blue.");
    // Turn 2 must include full conversation history (room history + Turn 1 + Turn 2).
    expect(llmCalls[2]?.input).toContain("Room background context.");
    expect(llmCalls[2]?.input).toContain("USER: My favorite color is blue.");
    expect(llmCalls[2]?.input).toContain("ASSISTANT: First answer.");
    expect(llmCalls[2]?.input).toContain("USER: What color did I mention?");

    await session.close();
  });

  it("shares one TTS contextId across clauses of an autoregressive MOSS turn and stages 20 ms frames", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const seenContexts: Array<string | undefined> = [];
    const seenTexts: string[] = [];

    const firstClauseStarted = createDeferred();
    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_moss_ctx",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak naturally.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* () {
        yield {
          type: "delta",
          text: "First complete sentence that reaches the opening weight floor right away for steady prosody. ",
        };
        await firstClauseStarted.promise;
        yield {
          type: "delta",
          text: "Second sentence follows in the same turn.",
        };
        yield { type: "done", effort: "none" };
      },
      tts: {
        modelId: "moss-tts-nano-100m",
        voice: "Weiguo",
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.15),
          sampleRate: 24_000,
        }),
        synthesizeStream: async function* (input) {
          seenContexts.push(input.contextId);
          seenTexts.push(input.text);
          firstClauseStarted.resolve();
          // Emit non-480-aligned chunks (300 + 300 + 360 = 960 samples = 2x20ms)
          // so frame staging merges ragged chunks cleanly into 480-sample frames.
          yield { pcm: new Int16Array(300).fill(1200), sampleRate: 24_000 };
          yield { pcm: new Int16Array(300).fill(1200), sampleRate: 24_000 };
          yield { pcm: new Int16Array(360).fill(1200), sampleRate: 24_000 };
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );

    expect(seenTexts).toHaveLength(2);
    expect(seenContexts[0]).toBeTruthy();
    expect(seenContexts[1]).toBe(seenContexts[0]);

    const audioFrames = events.filter(
      (ev): ev is Extract<LiveEvent, { type: "audio_delta" }> =>
        ev.type === "audio_delta",
    );
    expect(audioFrames.length).toBeGreaterThanOrEqual(4);
    for (const frame of audioFrames) {
      expect(frame.pcm.length).toBe(480);
    }

    await session.close();
  });

  it("dispatches function_calls in parallel with opening speech TTS and chains fast tool results without cutting off intro audio", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    let releaseIntroTts!: () => void;
    let llmCallIndex = 0;
    const seenInputs: string[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_parallel_tools",
      asr: asr.provider,
      vad,
      setup: {
        instructions: "Speak naturally.",
        tools: [
          {
            name: "read_document",
            description: "Read a document",
            parameters: { type: "object" },
          },
        ],
        history: [],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        seenInputs.push(input.input);
        llmCallIndex += 1;
        if (llmCallIndex === 1) {
          yield {
            type: "delta",
            text: "Let me check the draft right now.",
          };
          yield {
            type: "tool_calls",
            calls: [
              {
                callId: "call_parallel_1",
                name: "read_document",
                arguments: "{}",
              },
            ],
          };
          yield { type: "done", effort: "none" };
          return;
        }
        yield {
          type: "delta",
          text: "It is ready to send.",
        };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async ({ text }) => {
          if (text.includes("check the draft")) {
            await new Promise<void>((resolve) => {
              releaseIntroTts = resolve;
            });
          }
          return {
            pcm: syntheticSpeechPcm(0.12),
            sampleRate: 24_000,
          };
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();

    // function_calls MUST arrive while intro TTS is still blocked.
    const beforeTts = await collectUntil(
      iter,
      (ev) => ev.type === "function_calls",
    );
    expect(beforeTts.some((ev) => ev.type === "function_calls")).toBe(true);
    expect(beforeTts.some((ev) => ev.type === "audio_done")).toBe(false);
    expect(beforeTts.some((ev) => ev.type === "response_finished")).toBe(false);

    // Deliver the tool result BEFORE intro TTS finishes; intro speech must
    // finish cleanly and chain directly into the follow-up answer without
    // emitting a premature response_finished in between.
    session.sendToolResults([
      { callId: "call_parallel_1", output: '{"title":"Draft"}' },
    ]);
    releaseIntroTts();

    const afterTool = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );
    const spoken = afterTool
      .filter(
        (ev): ev is Extract<LiveEvent, { type: "text_delta" }> =>
          ev.type === "text_delta",
      )
      .map((ev) => ev.text)
      .join("");
    expect(spoken).toContain("Let me check the draft right now.");
    expect(spoken).toContain("It is ready to send.");
    expect(
      afterTool.filter((ev) => ev.type === "response_finished"),
    ).toHaveLength(1);
    expect(seenInputs[1]).toContain(
      "ASSISTANT: Let me check the draft right now.",
    );
    expect(seenInputs[1]).toContain("[tool_result call_id=call_parallel_1]");
    expect(seenInputs[1]).toContain("## Current Response");

    await session.close();
  });

  it("does not preempt an active user turn when tell() arrives mid-turn", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    let releaseUserLlm!: () => void;
    let llmCallIndex = 0;

    const userLlmStarted = createDeferred();
    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_update_guard",
      asr: asr.provider,
      vad,
      setup: {
        instructions: "Speak naturally.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* () {
        llmCallIndex += 1;
        if (llmCallIndex === 1) {
          userLlmStarted.resolve();
          await new Promise<void>((resolve) => {
            releaseUserLlm = resolve;
          });
          yield { type: "delta", text: "User turn finished." };
          yield { type: "done", effort: "none" };
          return;
        }
        yield { type: "delta", text: "Background update announced." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await userLlmStarted.promise;

    // A background update arrives mid-turn; it must NOT cancel the user turn
    // or maintain a duplicate session-level update queue (LiveVoiceWorker owns queueing).
    session.tell("Task done.", false, "upd_1");
    releaseUserLlm();

    const firstTurn = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );
    const firstFinished = firstTurn.find(
      (ev): ev is Extract<LiveEvent, { type: "response_finished" }> =>
        ev.type === "response_finished",
    );
    expect(firstFinished?.canceled).toBe(false);
    expect(firstFinished?.updateId).toBeUndefined();
    expect(firstTurn.some((ev) => ev.type === "update_accepted")).toBe(false);
    expect(
      firstTurn
        .filter(
          (ev): ev is Extract<LiveEvent, { type: "text_delta" }> =>
            ev.type === "text_delta",
        )
        .map((ev) => ev.text)
        .join(""),
    ).toContain("User turn finished.");

    // Once the user turn completes, LiveVoiceWorker tells the update cleanly.
    session.tell("Task done.", false, "upd_1");
    const updateTurn = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.updateId === "upd_1",
    );
    expect(
      updateTurn.some(
        (ev) => ev.type === "update_accepted" && ev.id === "upd_1",
      ),
    ).toBe(true);
    expect(
      updateTurn
        .filter(
          (ev): ev is Extract<LiveEvent, { type: "text_delta" }> =>
            ev.type === "text_delta",
        )
        .map((ev) => ev.text)
        .join(""),
    ).toContain("Background update announced.");

    await session.close();
  });

  it("keeps the warm stateful LLM thread intact across mid-sentence pauses", async () => {
    const asr = createFakeAsr();
    // 10 speech -> 8 silence (below medium commit) -> 4 speech -> 10 silence (commits)
    const vad = createScriptedVad([
      ...Array<boolean>(10).fill(true),
      ...Array<boolean>(8).fill(false),
      ...Array<boolean>(4).fill(true),
      ...Array<boolean>(10).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const warmupDone = createDeferred();
    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_pause_cache",
      asr: asr.provider,
      vad,
      warmUpLlm: true,
      eotDetector: { predict: async () => 0.45 },
      turnControllerOptions: {
        preemptSilenceMs: 200,
        fastCommitSilenceMs: 280,
        mediumCommitSilenceMs: 320,
        patientCommitSilenceMs: 320,
        shortUtteranceSilenceMs: 320,
      },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [{ role: "user", text: "Seeded history." }],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (input.warmup === true) {
          yield { type: "done", effort: "none", statefulSession: true };
          warmupDone.resolve();
          return;
        }
        yield { type: "delta", text: "Final committed answer." };
        yield { type: "done", effort: "none", statefulSession: true };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    // Wait for background warm-up to seed epoch 0.
    await warmupDone.promise;
    await flushMicrotasks();
    expect(llmCalls).toHaveLength(1);
    expect(llmCalls[0]?.warmup).toBe(true);
    expect(llmCalls[0]?.sessionKey).toMatch(
      /^voice-live:vs_pause_cache:[0-9a-f]{8}:0$/,
    );

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    // Initial phrase + short pause (below medium commit target).
    for (let i = 0; i < 10; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "partial",
      text: "Check my calendar",
      startOffsetMs: 0,
      endOffsetMs: 320,
    });
    for (let i = 0; i < 8; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await flushMicrotasks();

    // User resumes speaking and finishes the turn; no throwaway mid-pause LLM call fired.
    expect(llmCalls).toHaveLength(1);
    for (let i = 0; i < 4; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "final",
      text: "Check my calendar for tomorrow afternoon.",
      startOffsetMs: 0,
      endOffsetMs: 700,
    });
    for (let i = 0; i < 10; i += 1) {
      await session.appendAudio(frame32ms);
    }

    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(2);
    const finalCall = llmCalls.at(-1);
    expect(llmCalls[0]?.input).not.toContain("Seeded history.");
    expect(finalCall?.sessionKey).toBe(llmCalls[0]?.sessionKey);
    expect(finalCall?.input).toContain("Seeded history.");
    expect(finalCall?.input).toContain(
      "USER: Check my calendar for tomorrow afternoon.",
    );

    await session.close();
  });

  it("places transient Latest Context Notes after Conversation so stateless history keeps a stable cache prefix", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_notes_after_history",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [
          { role: "user", text: "Earlier user message." },
          { role: "assistant", text: "Earlier assistant reply." },
        ],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "delta", text: "Got it." };
        yield { type: "done", effort: "none", statefulSession: false };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.note("Background task finished.");
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(2);
    const first = llmCalls[0]!.input;
    const second = llmCalls[1]!.input;
    const convIdx = first.indexOf("## Conversation");
    const notesIdx = first.indexOf("## Latest Context Notes");
    expect(convIdx).toBe(0);
    expect(notesIdx).toBeGreaterThan(convIdx);
    const stablePrefix =
      "## Conversation\nUSER: Earlier user message.\nASSISTANT: Earlier assistant reply.";
    expect(first.startsWith(stablePrefix)).toBe(true);
    expect(second.startsWith(stablePrefix)).toBe(true);
    expect(second).not.toContain("## Latest Context Notes");

    await session.close();
  });

  it("enriches instructions once per session with holistic recall routing and local time so cache prefix stays stable", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_holistic_routing",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Base voice persona.",
        tools: [
          { name: "recall_memory", description: "Recall", parameters: {} },
          { name: "check_reminders", description: "Reminders", parameters: {} },
          { name: "start_task", description: "Task", parameters: {} },
        ],
        history: [],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "delta", text: "Checked." };
        yield { type: "done", effort: "none", statefulSession: true };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(2);
    expect(llmCalls[0]!.instructions).toContain("Base voice persona.");
    expect(llmCalls[0]!.instructions).toContain(
      "Holistic recall and personal lookups",
    );
    expect(llmCalls[0]!.instructions).toContain(
      "Never use start_task for personal memory recall",
    );
    expect(llmCalls[0]!.instructions).not.toContain("Current local time:");
    expect(llmCalls[0]!.input).toContain("## Local Time");
    expect(llmCalls[0]!.input).toContain("Current local time:");
    expect(llmCalls[1]!.instructions).toBe(llmCalls[0]!.instructions);

    await session.close();
  });

  it("flushes and commits an in-progress utterance when muted instead of hanging indefinitely", async () => {
    const asr = createFakeAsr();
    let finalizeCalls = 0;
    const origOpen = asr.provider.open;
    const providerWithFinalize: ASRProvider = {
      open: async (signal) => {
        const stream = await origOpen(signal);
        return {
          ...stream,
          finalize: async () => {
            finalizeCalls += 1;
            await asr.push({
              kind: "final",
              text: "Hello after mute",
              startOffsetMs: 0,
              endOffsetMs: 500,
            });
          },
        };
      },
    };
    // Only a single speech frame arrives before the user hits Mute; no silence frames follow.
    const vad = createScriptedVad([true, true, true, true]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_mute_flush",
      asr: providerWithFinalize,
      vad,
      eotDetector: { predict: async () => 0.9 },
      turnControllerOptions: {
        requireFinalForCommit: true,
      },
      setup: {
        instructions: "Speak briefly.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "delta", text: "Heard you before mute." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    await session.appendAudio(new Int16Array(2400).fill(500));
    await asr.push({
      kind: "partial",
      text: "Hello after",
      startOffsetMs: 0,
      endOffsetMs: 300,
    });

    // Muting mid-utterance must immediately finalize ASR and commit the turn.
    session.mute();
    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );

    expect(finalizeCalls).toBe(1);
    expect(llmCalls).toHaveLength(1);
    expect(llmCalls[0]!.input).toContain("Hello after mute");
    expect(events).toContainEqual(
      expect.objectContaining({
        type: "transcript_completed",
        text: "Hello after mute",
      }),
    );

    await session.close();
  });

  it("keeps tools constant on tell(..., allowTools: false) to preserve the stateful session and suppresses unexpected tool calls", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_tell_no_tools",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Coordinate tasks.",
        tools: [
          {
            name: "start_task",
            description: "Start task",
            parameters: { type: "object" },
          },
        ],
        history: [{ role: "user", text: "Kick off the build." }],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          yield { type: "delta", text: "Started." };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_1",
          };
          return;
        }
        yield { type: "delta", text: "The build finished." };
        yield {
          type: "tool_calls",
          calls: [
            { callId: "unexpected_1", name: "start_task", arguments: "{}" },
          ],
        };
        yield {
          type: "done",
          effort: "none",
          statefulSession: true,
          sessionInstanceId: "inst_1",
        };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    session.tell("Build finished.", false, "upd_no_tools");
    const updateEvents = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.updateId === "upd_no_tools",
    );

    expect(llmCalls).toHaveLength(2);
    expect(llmCalls[1]!.tools).toHaveLength(1);
    expect(llmCalls[1]!.sessionKey).toMatch(
      /^voice-live:vs_tell_no_tools:[0-9a-f]{8}:0$/,
    );
    expect(llmCalls[1]!.sessionKey).toBe(llmCalls[0]!.sessionKey);
    expect(llmCalls[1]!.expectedSessionInstanceId).toBe("inst_1");
    expect(llmCalls[1]!.input).toContain("Do not call any tools on this turn");
    expect(updateEvents.some((ev) => ev.type === "function_calls")).toBe(false);

    await session.close();
  });

  it("preserves concurrent note() calls arriving mid-turn for the following turn", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];
    const turn1Entered = createDeferred();
    const releaseTurn1 = createDeferred();

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_concurrent_note",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak briefly.",
        tools: [],
        history: [{ role: "user", text: "Check status." }],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          turn1Entered.resolve();
          await releaseTurn1.promise;
          yield { type: "delta", text: "First reply." };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_notes",
          };
          return;
        }
        yield { type: "delta", text: "Second reply." };
        yield {
          type: "done",
          effort: "none",
          statefulSession: true,
          sessionInstanceId: "inst_notes",
        };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.note("Before turn 1.");
    session.respond();
    await turn1Entered.promise;

    // A second note arrives while turn 1 is still streaming.
    session.note("Arrived mid-turn 1.");
    releaseTurn1.resolve();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(2);
    expect(llmCalls[0]!.input).toContain("Before turn 1.");
    expect(llmCalls[0]!.input).not.toContain("Arrived mid-turn 1.");
    expect(llmCalls[1]!.input).not.toContain("Before turn 1.");
    expect(llmCalls[1]!.input).toContain("Arrived mid-turn 1.");

    await session.close();
  });

  it("resets the seeded LLM session after a non-speculative LLM error so the next turn re-seeds full history", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_err_reset",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak briefly.",
        tools: [],
        history: [{ role: "user", text: "Important initial context." }],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          yield { type: "delta", text: "Seeded reply." };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_a",
          };
          return;
        }
        if (llmCalls.length === 2) {
          yield { type: "error", code: "runtime_failed", message: "boom" };
          return;
        }
        yield { type: "delta", text: "Recovered reply." };
        yield {
          type: "done",
          effort: "none",
          statefulSession: true,
          sessionInstanceId: "inst_b",
        };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    session.respond();
    const errTurn = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );
    expect(
      errTurn.some(
        (ev) => ev.type === "provider_error" && ev.code === "runtime_failed",
      ),
    ).toBe(true);

    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(3);
    expect(llmCalls[0]!.sessionKey).toMatch(
      /^voice-live:vs_err_reset:[0-9a-f]{8}:0$/,
    );
    expect(llmCalls[1]!.sessionKey).toBe(llmCalls[0]!.sessionKey);
    expect(llmCalls[1]!.expectedSessionInstanceId).toBe("inst_a");
    expect(llmCalls[2]!.sessionKey).toBe(
      llmCalls[0]!.sessionKey!.replace(/:0$/, ":1"),
    );
    expect(llmCalls[2]!.expectedSessionInstanceId).toBeUndefined();
    expect(llmCalls[2]!.input).toContain("Important initial context.");
    expect(llmCalls[2]!.input).toContain("ASSISTANT: Seeded reply.");

    await session.close();
  });

  it("transparently re-seeds full history on session_stale and clears seeded state when statefulSession becomes false", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_stale_reseed",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak briefly.",
        tools: [],
        history: [{ role: "user", text: "My project is Apollo." }],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          yield { type: "delta", text: "Noted Apollo." };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_1",
          };
          return;
        }
        if (llmCalls.length === 2) {
          // Resident session was evicted on daemon before Turn 2 ran.
          yield {
            type: "error",
            code: "session_stale",
            message: "session instance changed",
          };
          return;
        }
        if (llmCalls.length === 3) {
          // Transparent re-seed succeeds, then retires session (statefulSession: false).
          yield { type: "delta", text: "Apollo is on track." };
          yield { type: "done", effort: "none", statefulSession: false };
          return;
        }
        yield { type: "delta", text: "Still tracking Apollo." };
        yield {
          type: "done",
          effort: "none",
          statefulSession: true,
          sessionInstanceId: "inst_3",
        };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    session.respond();
    const turn2 = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );
    expect(turn2.some((ev) => ev.type === "provider_error")).toBe(false);
    expect(
      turn2
        .filter(
          (ev): ev is Extract<LiveEvent, { type: "text_delta" }> =>
            ev.type === "text_delta",
        )
        .map((ev) => ev.text)
        .join(""),
    ).toContain("Apollo is on track.");

    // Turn 3 must proactively send full history because Turn 2 returned statefulSession: false.
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(4);
    expect(llmCalls[1]!.expectedSessionInstanceId).toBe("inst_1");
    expect(llmCalls[2]!.sessionKey).toBe(
      llmCalls[0]!.sessionKey!.replace(/:0$/, ":1"),
    );
    expect(llmCalls[2]!.expectedSessionInstanceId).toBeUndefined();
    expect(llmCalls[2]!.input).toContain("My project is Apollo.");
    expect(llmCalls[2]!.input).toContain("ASSISTANT: Noted Apollo.");
    expect(llmCalls[3]!.expectedSessionInstanceId).toBeUndefined();
    expect(llmCalls[3]!.input).toContain("ASSISTANT: Apollo is on track.");

    await session.close();
  });

  it("ignores in-flight appendAudio frames when mute() arrives while awaiting VAD", async () => {
    const asr = createFakeAsr();
    const vadEntered = createDeferred();
    const releaseVad = createDeferred();
    const vad: SpeechActivityDetector = {
      async pushPCM(): Promise<SpeechActivity[]> {
        vadEntered.resolve();
        await releaseVad.promise;
        return [
          {
            throughSample: 512,
            speech: true,
            levelDb: -20,
            probability: 0.95,
          },
        ];
      },
      close() {
        // no-op
      },
    };

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_mute_race",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak briefly.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* () {
        yield { type: "done" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const received: LiveEvent[] = [];
    const reader = (async () => {
      for await (const ev of session.events()) {
        received.push(ev);
      }
    })();

    const appendPromise = session.appendAudio(new Int16Array(768).fill(500));
    await vadEntered.promise;
    session.mute();
    releaseVad.resolve();
    await appendPromise;
    await flushMicrotasks();

    await session.close();
    await reader;
    expect(received.some((ev) => ev.type === "speech_started")).toBe(false);
  });

  it("rotates sessionKey epoch when a seeded delta turn finishes with statefulSession: false so full history never enters a dirty session", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_epoch_rotate_on_unseed",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak briefly.",
        tools: [],
        history: [{ role: "user", text: "Seeded context alpha." }],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          yield { type: "delta", text: "Turn one." };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_0",
          };
          return;
        }
        if (llmCalls.length === 2) {
          yield { type: "delta", text: "Turn two." };
          yield { type: "done", effort: "none", statefulSession: false };
          return;
        }
        yield { type: "delta", text: "Turn three." };
        yield {
          type: "done",
          effort: "none",
          statefulSession: true,
          sessionInstanceId: "inst_1",
        };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(3);
    expect(llmCalls[0]!.sessionKey).toMatch(
      /^voice-live:vs_epoch_rotate_on_unseed:[0-9a-f]{8}:0$/,
    );
    expect(llmCalls[1]!.sessionKey).toBe(llmCalls[0]!.sessionKey);
    expect(llmCalls[1]!.expectedSessionInstanceId).toBe("inst_0");
    // Turn 2 transitioned seeded -> unseeded, so Turn 3 MUST rotate to epoch 1.
    expect(llmCalls[2]!.sessionKey).toBe(
      llmCalls[0]!.sessionKey!.replace(/:0$/, ":1"),
    );
    expect(llmCalls[2]!.expectedSessionInstanceId).toBeUndefined();
    expect(llmCalls[2]!.input).toContain("Seeded context alpha.");
    expect(llmCalls[2]!.input).toContain("ASSISTANT: Turn two.");

    await session.close();
  });

  it("rotates sessionKey epoch when an initial unseeded turn finishes with statefulSession: false", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_epoch_rotate_on_initial_drift",
      asr: asr.provider,
      vad,
      setup: {
        instructions: "Be concise.",
        tools: [],
        history: [{ role: "user", text: "Hello there." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          yield { type: "delta", text: "Drifted first reply." };
          yield { type: "done", statefulSession: false };
          return;
        }
        yield { type: "delta", text: "Clean second reply." };
        yield {
          type: "done",
          statefulSession: true,
          sessionInstanceId: "inst_clean",
        };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(2);
    expect(llmCalls[0]!.sessionKey).toMatch(
      /^voice-live:vs_epoch_rotate_on_initial_drift:[0-9a-f]{8}:0$/,
    );
    expect(llmCalls[1]!.sessionKey).toBe(
      llmCalls[0]!.sessionKey!.replace(/:0$/, ":1"),
    );
    expect(llmCalls[1]!.expectedSessionInstanceId).toBeUndefined();

    await session.close();
  });

  it("carries plannedSpeech on opening tool calls and suppresses intermediate post-tool speech before chaining", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];
    const synthesizedTexts: string[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_after_tool_suppress",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak briefly.",
        tools: [
          {
            name: "search_meetings",
            description: "Search meetings",
            parameters: { type: "object", properties: {} },
          },
          {
            name: "check_reminders",
            description: "Check reminders",
            parameters: { type: "object", properties: {} },
          },
        ],
        history: [{ role: "user", text: "What is on my schedule?" }],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          yield { type: "delta", text: "Let me check your meetings." };
          yield {
            type: "tool_calls",
            calls: [
              {
                callId: "call_1",
                name: "search_meetings",
                arguments: "{}",
              },
            ],
          };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_1",
          };
          return;
        }
        if (llmCalls.length === 2) {
          // Simulate a small model violating AFTER_TOOL_RULE by speaking
          // while chaining another tool call.
          yield {
            type: "delta",
            text: "Calendar is disconnected, checking reminders next.",
          };
          yield {
            type: "tool_calls",
            calls: [
              {
                callId: "call_2",
                name: "check_reminders",
                arguments: "{}",
              },
            ],
          };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_1",
          };
          return;
        }
        yield {
          type: "delta",
          text: "Calendar is disconnected, and you have one reminder today.",
        };
        yield {
          type: "done",
          effort: "none",
          statefulSession: true,
          sessionInstanceId: "inst_1",
        };
      },
      tts: {
        synthesize: async ({ text }) => {
          synthesizedTexts.push(text);
          return {
            pcm: syntheticSpeechPcm(0.08),
            sampleRate: 24_000,
          };
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    const round1 = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );
    const call1Event = round1.find((ev) => ev.type === "function_calls");
    expect(call1Event).toEqual({
      type: "function_calls",
      calls: [{ callId: "call_1", name: "search_meetings", arguments: "{}" }],
      update: false,
      plannedSpeech: "Let me check your meetings.",
    });

    session.sendToolResults(
      [{ callId: "call_1", output: '{"status":"app_not_connected"}' }],
      { reply: true },
    );
    const round2 = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );
    const call2Event = round2.find((ev) => ev.type === "function_calls");
    expect(call2Event).toEqual({
      type: "function_calls",
      calls: [{ callId: "call_2", name: "check_reminders", arguments: "{}" }],
      update: false,
    });
    expect(round2.some((ev) => ev.type === "audio_started")).toBe(false);
    expect(round2.some((ev) => ev.type === "text_delta")).toBe(false);

    session.sendToolResults(
      [{ callId: "call_2", output: '{"reminders":["Buy coffee"]}' }],
      { reply: true },
    );
    const round3 = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );
    const round3Texts = round3
      .filter(
        (ev): ev is Extract<LiveEvent, { type: "text_delta" }> =>
          ev.type === "text_delta",
      )
      .map((ev) => ev.text);
    expect(round3Texts.join("")).toBe(
      "Calendar is disconnected, and you have one reminder today.",
    );
    expect(synthesizedTexts.join(" ")).toBe(
      "Let me check your meetings. Calendar is disconnected, and you have one reminder today.",
    );
    expect(synthesizedTexts.join(" ")).not.toContain("checking reminders next");
    // Stateful session is told the suppressed round-2 speech was not spoken.
    expect(llmCalls[2]!.input).toContain(
      "intermediate speech while calling another tool was not spoken",
    );

    await session.close();
  });

  it("closes events() with a retryable LiveSessionError on unexpected ASR EOF or stream error", async () => {
    const closeEof = vi.fn(async () => undefined);
    const sendAfterEof = vi.fn(async () => undefined);
    const eofRelease = createDeferred();
    const eofSession = await CascadedLiveSession.open({
      voiceSessionId: "vs_asr_eof",
      asr: {
        open: async () => ({
          sendPCM: sendAfterEof,
          finish: async () => undefined,
          close: closeEof,
          events: (): AsyncIterable<ASREvent> => ({
            [Symbol.asyncIterator]: () => ({
              async next() {
                await eofRelease.promise;
                return { value: undefined, done: true };
              },
            }),
          }),
        }),
      },
      vad: createScriptedVad([]),
      eotDetector: { predict: async () => 0.9 },
      setup: { instructions: "Speak briefly.", tools: [], history: [] },
      llmStream: async function* () {
        yield { type: "done" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const eofPromise = (async () => {
      for await (const _ev of eofSession.events()) {
        // drain
      }
    })();
    eofRelease.resolve();
    const eofErr = await eofPromise.catch((err: unknown) => err);
    expect(eofErr).toBeInstanceOf(LiveSessionError);
    expect((eofErr as LiveSessionError).code).toBe("cascaded_asr_error");
    expect((eofErr as LiveSessionError).transient).toBe(true);
    expect(closeEof).toHaveBeenCalledTimes(1);
    // Subsequent appendAudio after EOF must be a no-op (cleared #asrStream).
    await eofSession.appendAudio(new Int16Array(768));
    expect(sendAfterEof).not.toHaveBeenCalled();
    await eofSession.close();

    const errRelease = createDeferred();
    const errSession = await CascadedLiveSession.open({
      voiceSessionId: "vs_asr_err",
      asr: {
        open: async () => ({
          sendPCM: async () => undefined,
          finish: async () => undefined,
          close: async () => undefined,
          events: (): AsyncIterable<ASREvent> => ({
            [Symbol.asyncIterator]: () => ({
              async next() {
                await errRelease.promise;
                throw new Error("socket reset by peer");
              },
            }),
          }),
        }),
      },
      vad: createScriptedVad([]),
      eotDetector: { predict: async () => 0.9 },
      setup: { instructions: "Speak briefly.", tools: [], history: [] },
      llmStream: async function* () {
        yield { type: "done" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const errPromise = (async () => {
      for await (const _ev of errSession.events()) {
        // drain
      }
    })();
    errRelease.resolve();
    const streamErr = await errPromise.catch((err: unknown) => err);
    expect(streamErr).toBeInstanceOf(LiveSessionError);
    expect((streamErr as LiveSessionError).code).toBe("cascaded_asr_error");
    expect((streamErr as LiveSessionError).transient).toBe(true);
    expect((streamErr as LiveSessionError).detail).toContain(
      "socket reset by peer",
    );
    await errSession.close();
  });

  it("guards sendPCM and vad.pushPCM errors in appendAudio by failing events() with LiveSessionError", async () => {
    const asrEventsClosed = createDeferred();
    const asrWriteSession = await CascadedLiveSession.open({
      voiceSessionId: "vs_send_err",
      asr: {
        open: async () => ({
          sendPCM: async () => {
            throw new Error("asr pipe broken");
          },
          finish: async () => undefined,
          close: async () => {
            asrEventsClosed.resolve();
          },
          events: (): AsyncIterable<ASREvent> => ({
            [Symbol.asyncIterator]: () => ({
              async next() {
                await asrEventsClosed.promise;
                return { value: undefined, done: true };
              },
            }),
          }),
        }),
      },
      vad: createScriptedVad([]),
      eotDetector: { predict: async () => 0.9 },
      setup: { instructions: "Speak briefly.", tools: [], history: [] },
      llmStream: async function* () {
        yield { type: "done" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const sendErrPromise = (async () => {
      for await (const _ev of asrWriteSession.events()) {
        // drain
      }
    })();
    // Must NOT reject out of appendAudio.
    await expect(
      asrWriteSession.appendAudio(new Int16Array(768)),
    ).resolves.toBeUndefined();
    const sendErr = await sendErrPromise.catch((err: unknown) => err);
    expect(sendErr).toBeInstanceOf(LiveSessionError);
    expect((sendErr as LiveSessionError).code).toBe("cascaded_asr_error");
    expect((sendErr as LiveSessionError).transient).toBe(true);
    expect((sendErr as LiveSessionError).detail).toContain("asr pipe broken");
    await asrWriteSession.close();

    const vadErrSession = await CascadedLiveSession.open({
      voiceSessionId: "vs_vad_err",
      asr: createFakeAsr().provider,
      vad: {
        pushPCM: async () => {
          throw new Error("silero native fault");
        },
        close: () => undefined,
      },
      eotDetector: { predict: async () => 0.9 },
      setup: { instructions: "Speak briefly.", tools: [], history: [] },
      llmStream: async function* () {
        yield { type: "done" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const vadErrPromise = (async () => {
      for await (const _ev of vadErrSession.events()) {
        // drain
      }
    })();
    await expect(
      vadErrSession.appendAudio(new Int16Array(768)),
    ).resolves.toBeUndefined();
    const vadErr = await vadErrPromise.catch((err: unknown) => err);
    expect(vadErr).toBeInstanceOf(LiveSessionError);
    expect((vadErr as LiveSessionError).code).toBe("cascaded_vad_error");
    expect((vadErr as LiveSessionError).transient).toBe(true);
    expect((vadErr as LiveSessionError).detail).toContain(
      "silero native fault",
    );
    await vadErrSession.close();
  });

  it("isolates itemId, sessionKey, turnKey, fallback callId, and ttsContextId per connection across reconnects", async () => {
    const runOneConnection = async () => {
      const asr = createFakeAsr();
      const vad = createScriptedVad([
        ...Array<boolean>(6).fill(true),
        ...Array<boolean>(10).fill(false),
      ]);
      const llmCalls: CascadedLlmTurnInput[] = [];
      const ttsContexts: Array<string | undefined> = [];
      const session = await CascadedLiveSession.open({
        voiceSessionId: "vs_reconnect_shared",
        asr: asr.provider,
        vad,
        eotDetector: { predict: async () => 0.9 },
        turnControllerOptions: {
          requireFinalForCommit: true,
          preemptSilenceMs: 160,
          fastCommitSilenceMs: 200,
          shortUtteranceSilenceMs: 200,
        },
        setup: {
          instructions: "Speak briefly.",
          tools: [
            {
              name: "ping",
              description: "Ping",
              parameters: { type: "object" },
            },
          ],
          history: [],
          tenantId: "tenant_1",
        },
        llmStream: async function* (input) {
          llmCalls.push(input);
          yield {
            type: "delta",
            text: "Checking that right now for you today.",
          };
          yield {
            type: "tool_calls",
            calls: [{ callId: "", name: "ping", arguments: "{}" }],
          };
          yield { type: "done", effort: "none" };
        },
        tts: {
          modelId: "moss-tts-nano-100m",
          synthesize: async () => ({
            pcm: syntheticSpeechPcm(0.2),
            sampleRate: 24_000,
          }),
          synthesizeStream: async function* (input) {
            ttsContexts.push(input.contextId);
            yield { pcm: syntheticSpeechPcm(0.2), sampleRate: 24_000 };
          },
        },
      });

      const iter = session.events()[Symbol.asyncIterator]();
      const frame32ms = new Int16Array(768);
      for (let i = 0; i < 6; i += 1) {
        await session.appendAudio(frame32ms);
      }
      await asr.push({
        kind: "final",
        text: "Ping now.",
        startOffsetMs: 0,
        endOffsetMs: 256,
      });
      for (let i = 0; i < 10; i += 1) {
        await session.appendAudio(frame32ms);
      }
      const events = await collectUntil(
        iter,
        (ev) => ev.type === "response_finished",
      );
      await session.close();

      const completed = events.find(
        (ev): ev is Extract<LiveEvent, { type: "transcript_completed" }> =>
          ev.type === "transcript_completed",
      );
      const fnCall = events.find(
        (ev): ev is Extract<LiveEvent, { type: "function_calls" }> =>
          ev.type === "function_calls",
      );
      return {
        itemId: completed?.itemId,
        sessionKey: llmCalls[0]?.sessionKey,
        turnKey: llmCalls[0]?.turnKey,
        callId: fnCall?.calls[0]?.callId,
        ttsContextId: ttsContexts[0],
      };
    };

    const conn1 = await runOneConnection();
    const conn2 = await runOneConnection();

    expect(conn1.itemId).toBeTruthy();
    expect(conn1.sessionKey).toBeTruthy();
    expect(conn1.turnKey).toBeTruthy();
    expect(conn1.callId).toBeTruthy();
    expect(conn1.ttsContextId).toBeTruthy();
    expect(conn1.itemId).not.toBe(conn2.itemId);
    expect(conn1.sessionKey).not.toBe(conn2.sessionKey);
    expect(conn1.turnKey).not.toBe(conn2.turnKey);
    expect(conn1.callId).not.toBe(conn2.callId);
    expect(conn1.ttsContextId).not.toBe(conn2.ttsContextId);
  });

  it("truncates committed history and notifies warm stateful LLM on post-TTS playback barge-in", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_post_tts_barge",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak briefly.",
        tools: [],
        history: [{ role: "user", text: "Give me two updates." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          yield {
            type: "delta",
            text: "First update is ready. Second update never reached your ears.",
          };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_post",
          };
          return;
        }
        if (llmCalls.length === 2) {
          // Force a session_stale reseed on Turn 2 so we verify BOTH the
          // warm-thread interruption delta AND the rewritten #history entry!
          yield {
            type: "error",
            code: "session_stale",
            message: "expired",
          };
          return;
        }
        yield { type: "delta", text: "Understood." };
        yield {
          type: "done",
          effort: "none",
          statefulSession: true,
          sessionInstanceId: "inst_post_2",
        };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(1.0), // 1000 ms per clause
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    // Wait until TTS generation COMPLETELY finishes (#activeTurnRunning === false).
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    // User barges in at 1,100 ms while LiveVoiceWorker is still playing clause 1/2.
    session.cancel({ playedMs: 1_100, localSpeech: true });
    // Repeated cancel must be idempotent (no double note / double rewrite).
    session.cancel({ playedMs: 500, localSpeech: true });

    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(3);
    // Attempt 1 (seeded thread): received incremental [interrupted] note with clause 1 only.
    expect(llmCalls[1]!.input).toContain("First update is ready.");
    expect(llmCalls[1]!.input).toContain("[interrupted]");
    expect(llmCalls[1]!.input).not.toContain("Second update never reached");
    // Attempt 2 (full-history reseed): #history entry itself was rewritten to truncated text!
    expect(llmCalls[2]!.input).toContain(
      "ASSISTANT: First update is ready. [interrupted]",
    );
    expect(llmCalls[2]!.input).not.toContain("Second update never reached");

    await session.close();
  });

  it("drops committed history entry completely when post-TTS barge-in occurs at playedMs = 0", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_post_tts_zero",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak briefly.",
        tools: [],
        history: [{ role: "user", text: "Hello." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "delta", text: "Unheard opening reply." };
        yield { type: "done", effort: "none", statefulSession: false };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(1.0),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    session.cancel({ playedMs: 0, localSpeech: true });
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(2);
    expect(llmCalls[1]!.input).not.toContain("Unheard opening reply.");

    await session.close();
  });

  it("carries cumulative playback offset across tool-chained rounds for accurate post-TTS barge-in truncation", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_multi_round_offset",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak briefly.",
        tools: [
          {
            name: "lookup_weather",
            description: "Lookup weather",
            parameters: { type: "object" },
          },
        ],
        history: [{ role: "user", text: "How is the weather?" }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          yield { type: "delta", text: "Let me check that." };
          yield {
            type: "tool_calls",
            calls: [
              { callId: "c_weather", name: "lookup_weather", arguments: "{}" },
            ],
          };
          yield { type: "done", effort: "none", statefulSession: false };
          return;
        }
        if (llmCalls.length === 2) {
          yield {
            type: "delta",
            text: "Sunny all morning. Rain arrives late tonight after dinner.",
          };
          yield { type: "done", effort: "none", statefulSession: false };
          return;
        }
        yield { type: "delta", text: "Okay." };
        yield { type: "done", effort: "none", statefulSession: false };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(1.0), // 1000 ms per clause
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    // Round 1 played 1,000 ms ("Let me check that.").
    // Round 2 starts at offset 1,000 ms: Clause 0 is 1,000..2,000 ms, pause 360 ms, Clause 1 is 2,360..3,360 ms.
    session.sendToolResults([
      { callId: "c_weather", output: '{"forecast":"sunny then rain"}' },
    ]);
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    // Barge-in at cumulative 2,100 ms: Round 1 (0..1000) was fully heard,
    // Round 2 Clause 0 (1000..2000) was fully heard, Clause 1 (2360..3360) was NEVER heard!
    session.cancel({ playedMs: 2_100, localSpeech: true });
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(3);
    const prompt = llmCalls[2]!.input;
    expect(prompt).toContain("ASSISTANT: Let me check that.");
    expect(prompt).not.toContain("Let me check that. [interrupted]");
    expect(prompt).toContain("ASSISTANT: Sunny all morning. [interrupted]");
    expect(prompt).not.toContain("Rain arrives late tonight");

    await session.close();
  });

  it("does not prematurely commit on a delayed final from an earlier local ASR segment", async () => {
    const asr = createFakeAsr();
    // Seg 1: 6 speech (192 ms) + 6 pause (192 ms) + Seg 2: 8 speech (through 640 ms) + 12 silence (384 ms -> awaits final)
    const vad = createScriptedVad([
      ...Array<boolean>(6).fill(true),
      ...Array<boolean>(6).fill(false),
      ...Array<boolean>(8).fill(true),
      ...Array<boolean>(12).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_delayed_seg_final",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      turnControllerOptions: {
        requireFinalForCommit: true,
        preemptSilenceMs: 200,
        fastCommitSilenceMs: 320,
        shortUtteranceSilenceMs: 320,
      },
      setup: { instructions: "Speak briefly.", tools: [], history: [] },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "delta", text: "Got both parts." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    for (let i = 0; i < 32; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.waitForFinalize();

    // Delayed final from Segment 1 (endOffsetMs 192 < 640 ms latest speech)
    // must NOT commit prematurely!
    await asr.push({
      kind: "final",
      text: "First part",
      startOffsetMs: 0,
      endOffsetMs: 192,
    });
    await flushMicrotasks();
    expect(llmCalls).toHaveLength(0);

    // Covering final from Segment 2 (endOffsetMs 680 >= 640 ms) commits the merged text!
    await asr.push({
      kind: "final",
      text: "and second part.",
      startOffsetMs: 384,
      endOffsetMs: 680,
    });
    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );
    expect(llmCalls).toHaveLength(1);
    expect(events).toContainEqual(
      expect.objectContaining({
        type: "transcript_completed",
        text: "First part and second part.",
      }),
    );

    await session.close();
  });

  it("does not truncate or double-commit when mute() arrives while already awaiting local ASR final", async () => {
    const asr = createFakeAsr();
    // 6 speech (192 ms) + 12 silence (384 ms -> enters awaitingTranscript + request_final)
    const vad = createScriptedVad([
      ...Array<boolean>(6).fill(true),
      ...Array<boolean>(12).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_mute_awaiting_final",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      turnControllerOptions: {
        requireFinalForCommit: true,
        preemptSilenceMs: 200,
        fastCommitSilenceMs: 320,
        shortUtteranceSilenceMs: 320,
      },
      setup: { instructions: "Speak briefly.", tools: [], history: [] },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "delta", text: "Single clean reply." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    for (let i = 0; i < 6; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "partial",
      text: "Truncated partial",
      startOffsetMs: 0,
      endOffsetMs: 160,
    });
    for (let i = 0; i < 12; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.waitForFinalize();

    // User clicks Mute while local ASR is still finalizing: must NOT commit the
    // truncated partial early or double-commit when the final arrives.
    session.mute();
    await flushMicrotasks();
    expect(llmCalls).toHaveLength(0);

    await asr.push({
      kind: "final",
      text: "Complete final sentence.",
      startOffsetMs: 0,
      endOffsetMs: 256,
    });
    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );
    await flushMicrotasks();

    expect(llmCalls).toHaveLength(1);
    expect(llmCalls[0]!.input).toContain("Complete final sentence.");
    expect(
      events.filter((ev) => ev.type === "transcript_completed"),
    ).toHaveLength(1);

    await session.close();
  });

  it("delivers silent tool summaries once on warm stateful sessions and clears them on reseed", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];
    const blockRound1Tts = createDeferred();
    const round1TtsStarted = createDeferred();
    const blockRound2Tts = createDeferred();
    const round2LlmDone = createDeferred();
    const round2AudioStarted = createDeferred();
    let synthIndex = 0;

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_silent_tools_delta",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Coordinate tasks.",
        tools: [
          {
            name: "start_task",
            description: "Start task",
            parameters: { type: "object" },
          },
        ],
        history: [{ role: "user", text: "Kick off work." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        const idx = llmCalls.length;
        if (idx === 1) {
          yield { type: "delta", text: "Started task one." };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_s",
          };
          return;
        }
        if (idx === 2) {
          yield {
            type: "delta",
            text: "First clause plays now. Second clause blocks.",
          };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_s",
          };
          round2LlmDone.resolve();
          return;
        }
        if (idx === 3) {
          // Force session_stale on Turn 3 to verify reset clears seeded deltas
          // without duplicating summaries already in #history.
          yield {
            type: "error",
            code: "session_stale",
            message: "stale",
          };
          return;
        }
        yield { type: "delta", text: "All caught up." };
        yield {
          type: "done",
          effort: "none",
          statefulSession: true,
          sessionInstanceId: "inst_s2",
        };
      },
      tts: {
        synthesize: async () => {
          synthIndex += 1;
          if (synthIndex === 1) {
            round1TtsStarted.resolve();
            await blockRound1Tts.promise;
          } else if (synthIndex === 3) {
            round2AudioStarted.resolve();
            await blockRound2Tts.promise;
          }
          return {
            pcm: syntheticSpeechPcm(0.2),
            sampleRate: 24_000,
          };
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    // Turn 1 seeds stateful thread; queue a reply:false tool result mid-TTS so it
    // drains into seeded deltas on Turn 1 finish!
    session.respond();
    await round1TtsStarted.promise;
    session.sendToolResults(
      [{ callId: "call_queued_finish", output: '{"task_id":"t_queued"}' }],
      { reply: false },
    );
    blockRound1Tts.resolve();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    // Silent tool result while idle must also be queued into warm seeded deltas.
    session.sendToolResults(
      [{ callId: "call_idle", output: '{"task_id":"t_idle"}' }],
      { reply: false },
    );

    // Turn 2 starts and consumes call_queued_finish + call_idle; while Round 2
    // TTS is blocked after LLM finishes, another silent tool result arrives and
    // Turn 2 is barged in!
    session.respond();
    await Promise.all([round2LlmDone.promise, round2AudioStarted.promise]);
    await flushMicrotasks();
    session.sendToolResults(
      [{ callId: "call_aborted", output: '{"task_id":"t_aborted"}' }],
      { reply: false },
    );
    session.cancel({ playedMs: 100, localSpeech: true });
    blockRound2Tts.resolve();
    await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.canceled === true,
    );

    // Turn 3 hits session_stale on seeded attempt (carrying call_aborted), then
    // reseeds cleanly from #history with NO duplicated summaries.
    session.respond();
    await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.canceled === false,
    );

    expect(llmCalls).toHaveLength(4);
    expect(llmCalls[1]!.input).toContain(
      "[tool_result call_id=call_queued_finish]",
    );
    expect(llmCalls[1]!.input).toContain("[tool_result call_id=call_idle]");
    // Turn 3 seeded attempt carries call_aborted (and NOT already-delivered results).
    expect(llmCalls[2]!.input).toContain("[tool_result call_id=call_aborted]");
    expect(llmCalls[2]!.input).not.toContain(
      "[tool_result call_id=call_queued_finish]",
    );
    expect(llmCalls[2]!.input).not.toContain("[tool_result call_id=call_idle]");
    // Turn 3 reseed has all three in #history exactly once each!
    const reseedInput = llmCalls[3]!.input;
    expect(reseedInput.match(/call_id=call_queued_finish/gu)).toHaveLength(1);
    expect(reseedInput.match(/call_id=call_idle/gu)).toHaveLength(1);
    expect(reseedInput.match(/call_id=call_aborted/gu)).toHaveLength(1);

    await session.close();
  });

  it("persists external notes into history and clears consumed notes upon LLM completion so mid-TTS barge-in never duplicates them", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const llmCalls: CascadedLlmTurnInput[] = [];
    const turn1LlmDone = createDeferred();
    const blockClause2 = createDeferred();
    const clause2Reached = createDeferred();
    let synthCount = 0;

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_notes_durable",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak briefly.",
        tools: [],
        history: [{ role: "user", text: "Any updates?" }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          yield {
            type: "delta",
            text: "Clause one done. Clause two stays blocked.",
          };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_n1",
          };
          turn1LlmDone.resolve();
          return;
        }
        if (llmCalls.length === 2) {
          yield {
            type: "delta",
            text: "Got mid-turn note.",
          };
          yield {
            type: "done",
            effort: "none",
            statefulSession: false, // transition to stateless/reseed on Turn 3
          };
          return;
        }
        yield { type: "delta", text: "Turn three remembers everything." };
        yield { type: "done", effort: "none", statefulSession: false };
      },
      tts: {
        synthesize: async () => {
          synthCount += 1;
          if (synthCount === 2) {
            clause2Reached.resolve();
            await blockClause2.promise;
          }
          return {
            pcm: syntheticSpeechPcm(0.2),
            sampleRate: 24_000,
          };
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.note("Note before turn 1.");
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "audio_started");
    await Promise.all([turn1LlmDone.promise, clause2Reached.promise]);
    await flushMicrotasks();

    // Note arrives mid-turn (after Turn 1 LLM already completed), followed by mid-TTS barge-in!
    session.note("Note arriving during TTS.");
    session.cancel({ playedMs: 150, localSpeech: true });
    blockClause2.resolve();
    await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.canceled === true,
    );

    // Turn 2 (warm seeded): must NOT repeat "Note before turn 1." (already ingested!),
    // MUST deliver "Note arriving during TTS.".
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    // Turn 3 (full history after statefulSession became false): BOTH consumed notes
    // must still be durable in #history!
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(llmCalls).toHaveLength(3);
    expect(llmCalls[0]!.input).toContain("Note before turn 1.");
    expect(llmCalls[1]!.input).not.toContain("Note before turn 1.");
    expect(llmCalls[1]!.input).toContain("Note arriving during TTS.");
    expect(llmCalls[2]!.input).toContain("SYSTEM: Note before turn 1.");
    expect(llmCalls[2]!.input).toContain("SYSTEM: Note arriving during TTS.");

    await session.close();
  });

  it("cleans up ASR, TTS warmup, and VAD resources on abandon()", async () => {
    let asrSignal: AbortSignal | undefined;
    let ttsWarmupSignal: AbortSignal | undefined;
    const asrClose = vi.fn(async () => undefined);
    const vadClose = vi.fn();

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_abandon_cleanup",
      asr: {
        open: async (signal) => {
          asrSignal = signal;
          return {
            sendPCM: async () => undefined,
            finish: async () => undefined,
            close: asrClose,
            events: (): AsyncIterable<ASREvent> => ({
              [Symbol.asyncIterator]: () => ({
                async next() {
                  await new Promise<void>((resolve) => {
                    signal.addEventListener("abort", () => resolve(), {
                      once: true,
                    });
                  });
                  return { value: undefined, done: true };
                },
              }),
            }),
          };
        },
      },
      vad: {
        pushPCM: async () => [],
        close: vadClose,
      },
      eotDetector: { predict: async () => 0.9 },
      setup: { instructions: "Speak briefly.", tools: [], history: [] },
      llmStream: async function* () {
        yield { type: "done" };
      },
      tts: {
        warmUp: true,
        synthesize: async (input) => {
          ttsWarmupSignal = input.signal;
          await new Promise<void>((resolve) => {
            input.signal?.addEventListener("abort", () => resolve(), {
              once: true,
            });
          });
          return { pcm: new Int16Array(0), sampleRate: 24_000 };
        },
      },
    });

    const eventsPromise = (async () => {
      for await (const _ev of session.events()) {
        // drain
      }
    })();

    session.abandon("live_input_timeout");

    expect(asrSignal?.aborted).toBe(true);
    expect(ttsWarmupSignal?.aborted).toBe(true);
    expect(vadClose).toHaveBeenCalledTimes(1);
    expect(asrClose).toHaveBeenCalledTimes(1);
    const abandonErr = await eventsPromise.catch((err: unknown) => err);
    expect(abandonErr).toBeInstanceOf(LiveSessionError);
    expect((abandonErr as LiveSessionError).code).toBe("live_input_timeout");
    expect((abandonErr as LiveSessionError).transient).toBe(true);

    // Calling close() after abandon() must not double-close VAD.
    await session.close();
    expect(vadClose).toHaveBeenCalledTimes(1);
  });

  it("closes prewarmed VAD when open() fails and commits carried user text on asr_timeout", async () => {
    const prewarmedVadClose = vi.fn();
    const openPrewarmedSpy = vi
      .spyOn(SileroSpeechActivityDetector, "openPrewarmed")
      .mockResolvedValueOnce({
        pushPCM: async () => [],
        close: prewarmedVadClose,
      });

    try {
      await expect(
        CascadedLiveSession.open({
          voiceSessionId: "vs_open_fail",
          asr: {
            open: async () => {
              throw new Error("asr unavailable");
            },
          },
          eotDetector: { predict: async () => 0.9 },
          setup: { instructions: "Speak briefly.", tools: [], history: [] },
          llmStream: async function* () {
            yield { type: "done" };
          },
          tts: {
            synthesize: async () => ({
              pcm: syntheticSpeechPcm(0.1),
              sampleRate: 24_000,
            }),
          },
        }),
      ).rejects.toThrow("asr unavailable");
      expect(prewarmedVadClose).toHaveBeenCalledTimes(1);
    } finally {
      openPrewarmedSpy.mockRestore();
    }

    // Verify asr_timeout commits #carriedUserText instead of stranding it silently.
    const asr = createFakeAsr();
    // Utterance 1: 6 speech + 12 silence -> commits and launches slow LLM.
    // Interruption/noise while LLM thinks: 4 speech + 40 silence (exceeds maxAsrWaitMs = 800 ms) with NO ASR text.
    const vad = createScriptedVad([
      ...Array<boolean>(6).fill(true),
      ...Array<boolean>(12).fill(false),
      ...Array<boolean>(4).fill(true),
      ...Array<boolean>(40).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];
    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_carried_timeout",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      turnControllerOptions: {
        requireFinalForCommit: true,
        preemptSilenceMs: 160,
        fastCommitSilenceMs: 200,
        shortUtteranceSilenceMs: 200,
        maxAsrWaitMs: 600,
      },
      setup: { instructions: "Speak briefly.", tools: [], history: [] },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          await new Promise<void>((resolve) => {
            if (input.signal.aborted) {
              resolve();
              return;
            }
            input.signal.addEventListener("abort", () => resolve(), {
              once: true,
            });
          });
          return;
        }
        yield { type: "delta", text: "Recovered carried utterance." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    for (let i = 0; i < 6; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "final",
      text: "Check my inbox.",
      startOffsetMs: 0,
      endOffsetMs: 256,
    });
    for (let i = 0; i < 12; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await collectUntil(iter, (ev) => ev.type === "response_started");
    expect(llmCalls).toHaveLength(1);

    // Brief cough/noise triggers speech_started; caller cancels silent LLM
    // (carrying "Check my inbox."), and ASR stays silent until maxAsrWaitMs fires.
    for (let i = 0; i < 4; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await collectUntil(iter, (ev) => ev.type === "speech_started");
    session.cancel();
    for (let i = 0; i < 40; i += 1) {
      await session.appendAudio(frame32ms);
    }
    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.canceled === false,
    );
    expect(llmCalls).toHaveLength(2);
    expect(llmCalls[1]!.input).toContain("USER: Check my inbox.");
    expect(events).toContainEqual(
      expect.objectContaining({
        type: "transcript_completed",
        text: "Check my inbox.",
      }),
    );

    await session.close();
  });

  it("shares CascadedLiveSession VAD with LocalASRProvider(externalVad: true) so VAD runs once per frame", async () => {
    let vadPushCount = 0;
    const schedule = [
      ...Array.from({ length: 10 }, () => true),
      ...Array.from({ length: 18 }, () => false),
    ];
    const baseVad = createScriptedVad(schedule);
    const countingVad: SpeechActivityDetector = {
      async pushPCM(frame: Int16Array) {
        vadPushCount += 1;
        return baseVad.pushPCM(frame);
      },
      close() {
        baseVad.close();
      },
    };

    const localAsr = new LocalASRProvider({
      mode: "chat_dictation",
      preRollMs: 0,
      segmentCloseMs: 160,
      turnEndMs: 500,
      partialIntervalMs: 10_000,
      externalVad: true,
      transcribe: async () => ({ text: "Shared VAD transcript" }),
    });

    const llmInputs: string[] = [];
    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_shared_vad",
      asr: localAsr,
      vad: countingVad,
      eotDetector: { predict: async () => 0.9 },
      turnControllerOptions: {
        requireFinalForCommit: true,
        preemptSilenceMs: 160,
        fastCommitSilenceMs: 256,
      },
      setup: { instructions: "Speak briefly.", tools: [], history: [] },
      llmStream: async function* (input) {
        llmInputs.push(input.input);
        yield { type: "delta", text: "Got it." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    for (let i = 0; i < 28; i += 1) {
      await session.appendAudio(frame32ms);
    }

    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.canceled === false,
    );
    expect(vadPushCount).toBe(28);
    expect(llmInputs).toHaveLength(1);
    expect(llmInputs[0]).toContain("USER: Shared VAD transcript");
    expect(events).toContainEqual(
      expect.objectContaining({
        type: "transcript_completed",
        text: "Shared VAD transcript",
      }),
    );

    await session.close();
  });

  it("scopes autoregressive live tuning options to qwen3-asr and cohere-transcribe models and leaves SenseVoice untouched", () => {
    const qwen = buildCascadedLocalAsrOptions({
      modelId: "qwen3-asr-0.6b",
      language: "auto",
    });
    expect(qwen.externalVad).toBe(true);
    expect(qwen.shortSegmentCloseMs).toBe(650);
    expect(qwen.shortSegmentMaxSpeechMs).toBe(1_200);
    expect(qwen.durationAwarePacing).toBe(true);
    expect(qwen.firstPartialMs).toBe(500);
    expect(qwen.firstPartialCapMs).toBe(750);
    expect(qwen.partialIntervalCapMs).toBe(1_100);
    expect(qwen.postPartialCooldownCapMs).toBe(350);
    expect(qwen.softCutMinMs).toBe(2_800);
    expect(qwen.softCutPauseMs).toBe(140);
    expect(qwen.maxSegmentMs).toBe(5_500);
    expect(qwen.reusePartialMaxNewSpeechMs).toBe(64);

    const cohere = buildCascadedLocalAsrOptions({
      modelId: "cohere-transcribe-2.0-nano",
      language: "auto",
    });
    expect(cohere.externalVad).toBe(true);
    expect(cohere.shortSegmentCloseMs).toBe(650);
    expect(cohere.shortSegmentMaxSpeechMs).toBe(1_200);
    expect(cohere.durationAwarePacing).toBe(true);
    expect(cohere.firstPartialMs).toBe(450);
    expect(cohere.firstPartialCapMs).toBe(650);
    expect(cohere.partialIntervalMs).toBe(700);
    expect(cohere.partialIntervalCapMs).toBe(950);
    expect(cohere.postPartialCooldownCapMs).toBe(250);
    expect(cohere.softCutMinMs).toBe(4_000);
    expect(cohere.softCutPauseMs).toBe(160);
    expect(cohere.maxSegmentMs).toBe(8_000);
    expect(cohere.reusePartialMaxNewSpeechMs).toBe(64);

    const senseVoice = buildCascadedLocalAsrOptions({
      modelId: "sensevoice-small",
      language: "auto",
    });
    expect(senseVoice.externalVad).toBe(true);
    expect(senseVoice.shortSegmentCloseMs).toBe(650);
    expect(senseVoice.shortSegmentMaxSpeechMs).toBe(1_200);
    expect(senseVoice.firstPartialMs).toBe(450);
    expect(senseVoice.partialIntervalMs).toBe(700);
    expect(senseVoice.durationAwarePacing).toBeUndefined();
    expect(senseVoice.firstPartialCapMs).toBeUndefined();
    expect(senseVoice.partialIntervalCapMs).toBeUndefined();
    expect(senseVoice.postPartialCooldownCapMs).toBeUndefined();
    expect(senseVoice.softCutMinMs).toBeUndefined();
    expect(senseVoice.softCutPauseMs).toBeUndefined();
    expect(senseVoice.maxSegmentMs).toBeUndefined();
    expect(senseVoice.reusePartialMaxNewSpeechMs).toBeUndefined();
  });

  it("synthesizes Kokoro clauses serially via whole-clause requests with progressive sizing so later clauses cannot steal the worker lock", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const synthesizedClauses: string[] = [];
    let streamCalls = 0;
    let activeSynthesizes = 0;
    let maxConcurrentSynthesizes = 0;
    const llmDone = createDeferred();

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_kokoro_serial_progressive",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak naturally.",
        tools: [],
        history: [{ role: "user", text: "Hey Bella, how are you?" }],
        tenantId: "tenant_1",
      },
      llmStream: async function* () {
        yield {
          type: "delta",
          text: "Hey! I'm Linger, not Bella \u2014 though I'll take it if the name's easier to say. I'm good, all caught up on my end.",
        };
        yield { type: "done", effort: "none" };
        llmDone.resolve();
      },
      tts: {
        modelId: "kokoro-v1.0-int8",
        voice: "af_bella",
        synthesize: async (input) => {
          activeSynthesizes += 1;
          maxConcurrentSynthesizes = Math.max(
            maxConcurrentSynthesizes,
            activeSynthesizes,
          );
          synthesizedClauses.push(input.text);
          await llmDone.promise;
          await flushMicrotasks();
          activeSynthesizes -= 1;
          return {
            pcm: syntheticSpeechPcm(0.4),
            sampleRate: 24_000,
          };
        },
        synthesizeStream: async function* () {
          streamCalls += 1;
          yield { pcm: syntheticSpeechPcm(0.2), sampleRate: 24_000 };
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    expect(streamCalls).toBe(0);
    expect(maxConcurrentSynthesizes).toBe(1);
    expect(synthesizedClauses).toEqual([
      "Hey! I'm Linger, not Bella \u2014 though I'll take it if the name's easier to say.",
      "I'm good, all caught up on my end.",
    ]);

    await session.close();
  });

  it("softens exclamation marks and drawl tildes before MOSS synthesis while keeping the emitted transcript unchanged", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const synthesizedClauses: string[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_moss_soften_punct",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak calmly.",
        tools: [],
        history: [{ role: "user", text: "Check my afternoon schedule." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* () {
        yield {
          type: "delta",
          text: "\u306f\u3044\uff01\u5348\u5f8c3~5\u6642\u306b\u4f1a\u8b70\u304c\u3042\u308a\u307e\u3059\uff01\u30ea\u30de\u30a4\u30f3\u30c9\u3057\u307e\u3057\u3087\u3046\u304b\uff1f\uff01\u4e86\u89e3\uff5e",
        };
        yield { type: "done", effort: "none" };
      },
      tts: {
        modelId: "moss-tts-nano-100m",
        voice: "Bella",
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.2),
          sampleRate: 24_000,
        }),
        synthesizeStream: async function* (input) {
          synthesizedClauses.push(input.text);
          yield { pcm: syntheticSpeechPcm(0.25), sampleRate: 24_000 };
        },
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );

    expect(synthesizedClauses).toEqual([
      "\u306f\u3044\u3002\u5348\u5f8c3~5\u6642\u306b\u4f1a\u8b70\u304c\u3042\u308a\u307e\u3059\u3002\u30ea\u30de\u30a4\u30f3\u30c9\u3057\u307e\u3057\u3087\u3046\u304b\uff1f",
      "\u4e86\u89e3",
    ]);
    const replyText = events
      .filter(
        (ev): ev is Extract<LiveEvent, { type: "text_delta" }> =>
          ev.type === "text_delta",
      )
      .map((ev) => ev.text)
      .join("");
    expect(replyText).toContain("\uff01");
    expect(replyText).toContain("\uff5e");

    await session.close();
  });

  it("emits empty transcript_completed when cough or empty ASR clears an active speech item without committing", async () => {
    const asr = createFakeAsr();
    let finalizeCalls = 0;
    const origOpen = asr.provider.open;
    const providerWithEmptyFinalize: ASRProvider = {
      open: async (signal) => {
        const stream = await origOpen(signal);
        return {
          ...stream,
          finalize: async () => {
            finalizeCalls += 1;
            await asr.push({
              kind: "finalization_ack",
              startOffsetMs: 600,
              endOffsetMs: 600,
            });
          },
        };
      },
    };
    // Cough (4 speech frames = 128 ms) followed by 12 silence frames (384 ms -> request_final -> empty ack).
    const vad = createScriptedVad([
      ...Array<boolean>(4).fill(true),
      ...Array<boolean>(12).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_cough_unblock",
      asr: providerWithEmptyFinalize,
      vad,
      eotDetector: { predict: async () => 0.9 },
      turnControllerOptions: {
        requireFinalForCommit: true,
        preemptSilenceMs: 160,
        fastCommitSilenceMs: 280,
        shortUtteranceSilenceMs: 280,
      },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    for (let i = 0; i < 16; i += 1) {
      await session.appendAudio(frame32ms);
    }

    const events = await collectUntil(
      iter,
      (ev) => ev.type === "transcript_completed",
    );
    const started = events.find(
      (ev): ev is Extract<LiveEvent, { type: "speech_started" }> =>
        ev.type === "speech_started",
    );
    const completed = events.find(
      (ev): ev is Extract<LiveEvent, { type: "transcript_completed" }> =>
        ev.type === "transcript_completed",
    );
    expect(finalizeCalls).toBe(1);
    expect(started?.itemId).toBeTruthy();
    expect(completed).toEqual({
      type: "transcript_completed",
      itemId: started!.itemId,
      text: "",
    });
    expect(llmCalls).toHaveLength(0);

    await session.close();
  });

  it("discards delayed Cloud Soniox finals from an already-committed Turn 1 instead of prepending them to Turn 2", async () => {
    const asr = createFakeAsr();
    // Turn 1: 8 speech (256 ms) + 10 silence (320 ms -> commits at 576 ms via partial).
    // Turn 2: 8 speech (256 ms, 576..832 ms) + 10 silence (320 ms -> commits at 1152 ms).
    const vad = createScriptedVad([
      ...Array<boolean>(8).fill(true),
      ...Array<boolean>(10).fill(false),
      ...Array<boolean>(8).fill(true),
      ...Array<boolean>(10).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_soniox_watermark",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      turnControllerOptions: {
        requireFinalForCommit: false,
        preemptSilenceMs: 160,
        fastCommitSilenceMs: 250,
        shortUtteranceSilenceMs: 250,
      },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "delta", text: "Got it." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    // Turn 1 speech + partial + silence commit.
    for (let i = 0; i < 8; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "partial",
      text: "Check my weather",
      startOffsetMs: 0,
      endOffsetMs: 256,
    });
    for (let i = 0; i < 10; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    // Turn 2 starts speaking, and Turn 1's delayed Soniox final arrives right after.
    for (let i = 0; i < 4; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "final",
      text: "Check my weather",
      startOffsetMs: 0,
      endOffsetMs: 300,
    });
    await asr.push({
      kind: "partial",
      text: "Old partial",
      startOffsetMs: 0,
      endOffsetMs: 576,
    });
    for (let i = 0; i < 4; i += 1) {
      await session.appendAudio(frame32ms);
    }
    await asr.push({
      kind: "final",
      text: "What time is my standup?",
      startOffsetMs: 600,
      endOffsetMs: 832,
    });
    for (let i = 0; i < 10; i += 1) {
      await session.appendAudio(frame32ms);
    }
    const turn2Events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );

    const turn2Completed = turn2Events.find(
      (ev): ev is Extract<LiveEvent, { type: "transcript_completed" }> =>
        ev.type === "transcript_completed",
    );
    expect(turn2Completed?.text).toBe("What time is my standup?");
    expect(llmCalls).toHaveLength(2);
    expect(llmCalls[1]!.input).toContain("USER: What time is my standup?");
    expect(llmCalls[1]!.input).not.toContain(
      "USER: Check my weather What time is my standup?",
    );

    await session.close();
  });

  it("flushes Cloud Soniox speech on mute() via finalize() even when requireFinalForCommit is false", async () => {
    const asr = createFakeAsr();
    let finalizeCalls = 0;
    const origOpen = asr.provider.open;
    const cloudProvider: ASRProvider = {
      open: async (signal) => {
        const stream = await origOpen(signal);
        return {
          ...stream,
          finalize: async () => {
            finalizeCalls += 1;
            await asr.push({
              kind: "final",
              text: "Send the summary now.",
              startOffsetMs: 0,
              endOffsetMs: 400,
            });
            await asr.push({
              kind: "finalization_ack",
              startOffsetMs: 400,
              endOffsetMs: 400,
            });
          },
        };
      },
    };
    const vad = createScriptedVad([true, true, true, true]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_soniox_mute_flush",
      asr: cloudProvider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      turnControllerOptions: {
        requireFinalForCommit: false,
      },
      setup: {
        instructions: "Speak briefly.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "delta", text: "On it." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    // User speaks and immediately mutes before any Soniox partial arrives.
    const frame32ms = new Int16Array(768);
    for (let i = 0; i < 4; i += 1) {
      await session.appendAudio(frame32ms);
    }
    session.mute();

    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );
    expect(finalizeCalls).toBe(1);
    expect(events).toContainEqual(
      expect.objectContaining({
        type: "transcript_completed",
        text: "Send the summary now.",
      }),
    );
    expect(llmCalls).toHaveLength(1);
    expect(llmCalls[0]!.input).toContain("Send the summary now.");

    await session.close();
  });

  it("tears down VAD, ASR, and in-flight LLM/TTS streams on abnormal ASR failure", async () => {
    let asrSignal: AbortSignal | undefined;
    let llmSignal: AbortSignal | undefined;
    let ttsSignal: AbortSignal | undefined;
    const asrClose = vi.fn(async () => undefined);
    const vadClose = vi.fn();
    const failAsr = createDeferred();
    const ttsStarted = createDeferred();

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_abnormal_asr_cleanup",
      asr: {
        open: async (signal) => {
          asrSignal = signal;
          return {
            sendPCM: async () => undefined,
            finish: async () => undefined,
            close: asrClose,
            events: () => ({
              [Symbol.asyncIterator]: () => ({
                next: async () => {
                  await failAsr.promise;
                  throw new Error("upstream socket reset");
                },
              }),
            }),
          };
        },
      },
      vad: {
        pushPCM: async () => [],
        close: vadClose,
      },
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak briefly.",
        tools: [],
        history: [{ role: "user", text: "Start a long explanation." }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmSignal = input.signal;
        yield { type: "delta", text: "First sentence ready here. " };
        await new Promise<void>((resolve) => {
          input.signal.addEventListener("abort", () => resolve(), {
            once: true,
          });
        });
      },
      tts: {
        synthesize: async (input) => {
          ttsSignal = input.signal;
          ttsStarted.resolve();
          await new Promise<void>((resolve) => {
            input.signal.addEventListener("abort", () => resolve(), {
              once: true,
            });
          });
          return { pcm: new Int16Array(0), sampleRate: 24_000 };
        },
      },
    });

    const eventsPromise = (async () => {
      const seen: LiveEvent[] = [];
      for await (const ev of session.events()) {
        seen.push(ev);
      }
      return seen;
    })();

    session.respond();
    await ttsStarted.promise;

    failAsr.resolve();
    const err = await eventsPromise.catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LiveSessionError);
    expect((err as LiveSessionError).code).toBe("cascaded_asr_error");
    expect((err as LiveSessionError).transient).toBe(true);
    expect(asrSignal?.aborted).toBe(true);
    expect(llmSignal?.aborted).toBe(true);
    expect(ttsSignal?.aborted).toBe(true);
    expect(vadClose).toHaveBeenCalledTimes(1);
    expect(asrClose).toHaveBeenCalledTimes(1);

    await session.close();
    expect(vadClose).toHaveBeenCalledTimes(1);
  });

  it("defers round-2 cancellation until cancel({ playedMs }) when round-1 audio was emitted so speech_started precedes response_finished", async () => {
    const asr = createFakeAsr();
    // Barge-in speech while round 2 LLM is thinking (after round 1 emitted audio).
    const vad = createScriptedVad([true, true, true]);
    const llmCalls: CascadedLlmTurnInput[] = [];
    const round2Started = createDeferred();
    let round2Signal: AbortSignal | undefined;

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_round2_barge_order",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak concisely.",
        tools: [
          {
            name: "lookup_calendar",
            description: "Lookup calendar",
            parameters: { type: "object" },
          },
        ],
        history: [{ role: "user", text: "What is on my calendar?" }],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          yield {
            type: "delta",
            text: "Let me check your calendar right now.",
          };
          yield {
            type: "tool_calls",
            calls: [
              { callId: "c_cal", name: "lookup_calendar", arguments: "{}" },
            ],
          };
          yield { type: "done", effort: "none", statefulSession: false };
          return;
        }
        if (llmCalls.length === 2) {
          round2Signal = input.signal;
          round2Started.resolve();
          await new Promise<void>((resolve) => {
            input.signal.addEventListener("abort", () => resolve(), {
              once: true,
            });
          });
          return;
        }
        yield { type: "delta", text: "Sure, skipping that." };
        yield { type: "done", effort: "none", statefulSession: false };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(1.0),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");

    // Start round 2 (thinking; zero round-2 audio yet, while round-1 audio plays).
    session.sendToolResults([{ callId: "c_cal", output: '{"events":[]}' }]);
    await round2Started.promise;
    await collectUntil(iter, (ev) => ev.type === "response_started");

    // User barges in while round-1 audio is still playing and round-2 is thinking.
    await session.appendAudio(new Int16Array(768));
    const nextEvent = await iter.next();
    expect(nextEvent.done).toBe(false);
    // speech_started MUST arrive before any response_finished(canceled: true).
    expect(nextEvent.value.type).toBe("speech_started");
    expect(round2Signal?.aborted).toBe(false);

    // LiveVoiceWorker now cancels with actual playedMs (300 ms of the 1,000 ms round 1).
    session.cancel({ playedMs: 300, localSpeech: true });
    expect(round2Signal?.aborted).toBe(true);
    const canceled = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished" && ev.canceled === true,
    );
    expect(canceled.some((ev) => ev.type === "response_finished")).toBe(true);

    // Next turn's prompt shows Round 1 was truncated to playedMs (~300 ms).
    session.respond();
    await collectUntil(iter, (ev) => ev.type === "response_finished");
    expect(llmCalls).toHaveLength(3);
    expect(llmCalls[2]!.input).toContain("[interrupted]");
    expect(llmCalls[2]!.input).not.toContain("right now.");

    await session.close();
  });

  it("accepts forwarded 16 kHz PCM and VAD observations when externalVad is true without loading a duplicate Silero VAD", async () => {
    const openSpy = vi.spyOn(SileroSpeechActivityDetector, "openPrewarmed");
    const asr = createFakeAsr();
    const llmCalls: CascadedLlmTurnInput[] = [];
    const sentPcmLengths: number[] = [];
    const receivedVadCounts: number[] = [];

    const origOpen = asr.provider.open;
    const trackingAsr: ASRProvider = {
      open: async (signal) => {
        const stream = await origOpen(signal);
        return {
          ...stream,
          sendPCM: async (pcm, vadActivities) => {
            sentPcmLengths.push(pcm.length);
            receivedVadCounts.push(vadActivities?.length ?? 0);
            await stream.sendPCM(pcm, vadActivities);
          },
        };
      },
    };

    try {
      const session = await CascadedLiveSession.open({
        voiceSessionId: "vs_external_vad",
        asr: trackingAsr,
        externalVad: true,
        eotDetector: { predict: async () => 0.9 },
        turnControllerOptions: {
          requireFinalForCommit: false,
          preemptSilenceMs: 160,
          fastCommitSilenceMs: 250,
          shortUtteranceSilenceMs: 250,
        },
        setup: {
          instructions: "Speak briefly.",
          tools: [],
          history: [],
          tenantId: "tenant_1",
        },
        llmStream: async function* (input) {
          llmCalls.push(input);
          yield { type: "delta", text: "Shared VAD works." };
          yield { type: "done", effort: "none" };
        },
        tts: {
          synthesize: async () => ({
            pcm: syntheticSpeechPcm(0.1),
            sampleRate: 24_000,
          }),
        },
      });

      // Must NOT load a second Silero ONNX instance when externalVad is true.
      expect(openSpy).not.toHaveBeenCalled();

      const iter = session.events()[Symbol.asyncIterator]();
      const frame24k = new Int16Array(768);
      const pcm16k = new Int16Array(512);

      // Leading gated silence frame emits silence window with zero resampling.
      await session.appendAudio(frame24k, {
        pcm16k: new Int16Array(512),
        gatedSilence: true,
      });

      // 6 speech windows forwarded from LiveVoiceWorker's single Silero VAD.
      for (let i = 1; i <= 6; i += 1) {
        await session.appendAudio(frame24k, {
          pcm16k,
          vadActivities: [
            {
              throughSample: i * 512,
              speech: true,
              levelDb: -20,
              probability: 0.9,
            },
          ],
        });
      }
      await asr.push({
        kind: "final",
        text: "Testing shared VAD.",
        startOffsetMs: 0,
        endOffsetMs: 256,
      });
      // 10 silence windows to commit.
      for (let i = 7; i <= 16; i += 1) {
        await session.appendAudio(frame24k, {
          pcm16k: new Int16Array(512),
          vadActivities: [
            {
              throughSample: i * 512,
              speech: false,
              levelDb: -60,
              probability: 0.05,
            },
          ],
        });
      }

      const events = await collectUntil(
        iter,
        (ev) => ev.type === "response_finished",
      );
      expect(openSpy).not.toHaveBeenCalled();
      expect(sentPcmLengths.every((len) => len === 512)).toBe(true);
      expect(receivedVadCounts.every((count) => count === 1)).toBe(true);
      expect(events).toContainEqual(
        expect.objectContaining({
          type: "transcript_completed",
          text: "Testing shared VAD.",
        }),
      );
      expect(llmCalls).toHaveLength(1);

      await session.close();
    } finally {
      openSpy.mockRestore();
    }
  });

  it("flushes Cloud Soniox on mute() after a >=180 ms pause before any partial arrives", async () => {
    const asr = createFakeAsr();
    let finalizeCalls = 0;
    const origOpen = asr.provider.open;
    const cloudProvider: ASRProvider = {
      open: async (signal) => {
        const stream = await origOpen(signal);
        return {
          ...stream,
          finalize: async () => {
            finalizeCalls += 1;
            await asr.push({
              kind: "final",
              text: "Mute after brief pause.",
              startOffsetMs: 0,
              endOffsetMs: 256,
            });
            await asr.push({
              kind: "finalization_ack",
              startOffsetMs: 256,
              endOffsetMs: 256,
            });
          },
        };
      },
    };
    // 4 speech frames (128 ms) + 7 silence frames (224 ms >= 180 ms -> enters awaiting_any).
    const vad = createScriptedVad([
      ...Array<boolean>(4).fill(true),
      ...Array<boolean>(7).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_soniox_mute_after_pause",
      asr: cloudProvider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      turnControllerOptions: {
        requireFinalForCommit: false,
        preemptSilenceMs: 160,
        fastCommitSilenceMs: 180,
      },
      setup: {
        instructions: "Speak briefly.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "delta", text: "Done." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    const iter = session.events()[Symbol.asyncIterator]();
    const frame32ms = new Int16Array(768);
    for (let i = 0; i < 11; i += 1) {
      await session.appendAudio(frame32ms);
    }
    expect(finalizeCalls).toBe(0);
    // Clicking mute while awaiting_any must trigger finalize() and commit.
    session.mute();

    const events = await collectUntil(
      iter,
      (ev) => ev.type === "response_finished",
    );
    expect(finalizeCalls).toBe(1);
    expect(events).toContainEqual(
      expect.objectContaining({
        type: "transcript_completed",
        text: "Mute after brief pause.",
      }),
    );
    expect(llmCalls).toHaveLength(1);
    expect(llmCalls[0]!.input).toContain("Mute after brief pause.");

    await session.close();
  });

  it("discards unfinalized Cloud Soniox pendingFinals on Turn 1 commit so fast Turn 2 is never concatenated", async () => {
    const server = new WebSocketServer({ port: 0, host: "127.0.0.1" });
    await once(server, "listening");
    const address = server.address();
    if (!address || typeof address === "string") {
      throw new Error("missing listener");
    }
    let serverSocket: import("ws").WebSocket | undefined;
    server.on("connection", (socket) => {
      serverSocket = socket;
    });

    // Turn 1: 8 speech (256 ms) + 10 silence (320 ms -> commits at 576 ms).
    // Turn 2: 8 speech (576..832 ms) + 10 silence (832..1,152 ms -> commits).
    const vad = createScriptedVad([
      ...Array<boolean>(8).fill(true),
      ...Array<boolean>(10).fill(false),
      ...Array<boolean>(8).fill(true),
      ...Array<boolean>(10).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];
    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_soniox_discard_pending_e2e",
      asr: new SonioxASRProvider({
        apiKey: "test",
        model: "stt-rt-v6",
        webSocketUrl: `ws://127.0.0.1:${address.port}`,
        dictation: true,
      }),
      vad,
      eotDetector: { predict: async () => 0.9 },
      turnControllerOptions: {
        requireFinalForCommit: false,
        preemptSilenceMs: 160,
        fastCommitSilenceMs: 250,
        shortUtteranceSilenceMs: 250,
      },
      setup: {
        instructions: "Speak briefly.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        yield { type: "delta", text: "Got it." };
        yield { type: "done", effort: "none" };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    try {
      const iter = session.events()[Symbol.asyncIterator]();
      const frame32ms = new Int16Array(768);
      for (let i = 0; i < 8; i += 1) {
        await session.appendAudio(frame32ms);
      }
      await vi.waitFor(() => expect(serverSocket).toBeDefined());
      // Soniox holds "Check" in pendingFinals + non-final " weather" (no <end>).
      serverSocket!.send(
        JSON.stringify({
          total_audio_proc_ms: 256,
          final_audio_proc_ms: 128,
          tokens: [
            { text: "Check", is_final: true, start_ms: 0, end_ms: 128 },
            { text: " weather", is_final: false, start_ms: 128, end_ms: 256 },
          ],
        }),
      );
      await collectUntil(iter, (ev) => ev.type === "transcript_delta");
      for (let i = 0; i < 10; i += 1) {
        await session.appendAudio(frame32ms);
      }
      await collectUntil(iter, (ev) => ev.type === "response_finished");

      // Turn 2 starts within 1.8 s before any Soniox <end>; Soniox finalizes
      // Turn 1's tail and streams Turn 2 together in the same session.
      for (let i = 0; i < 8; i += 1) {
        await session.appendAudio(frame32ms);
      }
      serverSocket!.send(
        JSON.stringify({
          total_audio_proc_ms: 832,
          final_audio_proc_ms: 832,
          tokens: [
            { text: " weather", is_final: true, start_ms: 128, end_ms: 256 },
            {
              text: "What time is it?",
              is_final: true,
              start_ms: 600,
              end_ms: 832,
            },
            { text: "<end>", is_final: true },
          ],
        }),
      );
      await collectUntil(iter, (ev) => ev.type === "transcript_delta");
      for (let i = 0; i < 10; i += 1) {
        await session.appendAudio(frame32ms);
      }
      const turn2Events = await collectUntil(
        iter,
        (ev) => ev.type === "response_finished",
      );
      const turn2Completed = turn2Events.find(
        (ev): ev is Extract<LiveEvent, { type: "transcript_completed" }> =>
          ev.type === "transcript_completed",
      );
      expect(turn2Completed?.text).toBe("What time is it?");
      expect(llmCalls).toHaveLength(2);
      expect(llmCalls[1]!.input).toContain("USER: What time is it?");
      expect(llmCalls[1]!.input).not.toContain(
        "Check weather What time is it?",
      );
    } finally {
      await session.close();
      await new Promise<void>((resolve) => server.close(() => resolve()));
    }
  });

  it("still triggers async compaction after a quiet mid-TTS tool settlement (reply: false)", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([]);
    const ttsGate = createDeferred<void>();
    let summaryCalls = 0;
    let turnNumber = 0;

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_quiet_tool_compaction",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      contextCompaction: {
        maxContextTokens: 1_000,
        minConversationTokensBeforeCompaction: 250,
        maxUnsummarizedMessages: 4,
        minRecentMessagesToKeep: 2,
      },
      setup: {
        instructions: "Speak briefly.",
        tools: [
          {
            name: "start_task",
            description: "Start a task.",
            parameters: { type: "object", properties: {} },
          },
        ],
        history: [
          { role: "user", text: "Earlier question one." },
          { role: "assistant", text: "Earlier answer one." },
          { role: "user", text: "Earlier question two." },
          { role: "assistant", text: "Earlier answer two." },
        ],
        tenantId: "tenant_1",
      },
      llmStream: async function* (input) {
        if (input.turnKey.includes(":summary:")) {
          summaryCalls += 1;
          yield {
            type: "delta",
            text: "Summary of earlier questions and started task.",
          };
          yield { type: "done", statefulSession: false };
          return;
        }
        turnNumber += 1;
        if (turnNumber === 1) {
          yield { type: "delta", text: "Starting that task now." };
          yield {
            type: "tool_calls",
            calls: [
              {
                callId: "call_start_1",
                name: "start_task",
                arguments: '{"goal":"research"}',
              },
            ],
          };
          yield {
            type: "done",
            statefulSession: true,
            sessionInstanceId: "inst_1",
          };
          return;
        }
        yield { type: "delta", text: "All set." };
        yield {
          type: "done",
          statefulSession: true,
          sessionInstanceId: "inst_1",
        };
      },
      tts: {
        synthesize: async () => {
          if (turnNumber === 1) {
            await ttsGate.promise;
          }
          return { pcm: syntheticSpeechPcm(0.1), sampleRate: 24_000 };
        },
      },
    });

    try {
      const iter = session.events()[Symbol.asyncIterator]();
      // Turn 1 emits start_task while opening speech TTS is still blocked.
      session.respond();
      await collectUntil(iter, (ev) => ev.type === "function_calls");

      // Quiet tool settlement arrives mid-TTS before opening speech completes.
      session.sendToolResults(
        [{ callId: "call_start_1", output: '{"status":"started"}' }],
        { reply: false },
      );
      ttsGate.resolve();
      await collectUntil(iter, (ev) => ev.type === "response_finished");

      // Turn 2 completes normally; cleared #pendingToolFollowup allows compaction.
      session.respond();
      await collectUntil(iter, (ev) => ev.type === "response_finished");
      await flushMicrotasks(12);
      expect(summaryCalls).toBe(1);
    } finally {
      await session.close();
    }
  });

  it("removes unanswered user history entry when an LLM turn errors with zero speech and zero tool calls", async () => {
    const asr = createFakeAsr();
    // 5 turns, each 8 speech windows (256 ms) + 12 silence windows (384 ms).
    const vad = createScriptedVad(
      Array.from({ length: 5 }, () => [
        ...Array<boolean>(8).fill(true),
        ...Array<boolean>(12).fill(false),
      ]).flat(),
    );
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_err_rollback",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          yield { type: "delta", text: "You have standup at ten." };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_ok_1",
          };
          return;
        }
        if (llmCalls.length === 2) {
          // Turn 2 errors via provider error event with zero speech and zero tool calls.
          yield {
            type: "error",
            code: "invalid_output",
            message: "Model output was not JSON",
          };
          return;
        }
        if (llmCalls.length === 3) {
          yield { type: "delta", text: "Standup is at ten sharp." };
          yield {
            type: "done",
            effort: "none",
            statefulSession: true,
            sessionInstanceId: "inst_ok_2",
          };
          return;
        }
        if (llmCalls.length === 4) {
          // Turn 4 errors via thrown exception with zero speech and zero tool calls.
          throw new Error("upstream stream reset");
        }
        yield { type: "delta", text: "Your afternoon is free." };
        yield { type: "done", effort: "none", statefulSession: false };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    try {
      const iter = session.events()[Symbol.asyncIterator]();
      const frame32ms = new Int16Array(768);
      let offsetMs = 0;

      const speakTurn = async (text: string): Promise<LiveEvent[]> => {
        for (let i = 0; i < 8; i += 1) {
          await session.appendAudio(frame32ms);
        }
        await asr.push({
          kind: "final",
          text,
          startOffsetMs: offsetMs,
          endOffsetMs: offsetMs + 256,
        });
        offsetMs += 640;
        for (let i = 0; i < 12; i += 1) {
          await session.appendAudio(frame32ms);
        }
        return collectUntil(iter, (ev) => ev.type === "response_finished");
      };

      // Turn 1 succeeds and seeds epoch 0.
      await speakTurn("What is on my schedule?");
      expect(llmCalls).toHaveLength(1);
      expect(llmCalls[0]?.sessionKey).toMatch(/:0$/);

      // Turn 2 fails with invalid_output (0 speech, 0 tool calls).
      const turn2Events = await speakTurn("Check my pending follow-ups.");
      expect(
        turn2Events.some(
          (ev) => ev.type === "provider_error" && ev.code === "invalid_output",
        ),
      ).toBe(true);
      expect(llmCalls).toHaveLength(2);

      // Turn 3 re-seeds on epoch 1 WITHOUT Turn 2's orphaned USER entry.
      await speakTurn("What time is standup again?");
      expect(llmCalls).toHaveLength(3);
      expect(llmCalls[2]?.sessionKey).toMatch(/:1$/);
      expect(llmCalls[2]?.expectedSessionInstanceId).toBeUndefined();
      expect(llmCalls[2]?.input).toContain("## Conversation");
      expect(llmCalls[2]?.input).toContain("USER: What is on my schedule?");
      expect(llmCalls[2]?.input).toContain(
        "ASSISTANT: You have standup at ten.",
      );
      expect(llmCalls[2]?.input).toContain("USER: What time is standup again?");
      expect(llmCalls[2]?.input).not.toContain("Check my pending follow-ups.");

      // Turn 4 throws an exception (0 speech, 0 tool calls).
      const turn4Events = await speakTurn("Check something broken.");
      expect(
        turn4Events.some(
          (ev) =>
            ev.type === "provider_error" && ev.code === "cascaded_llm_error",
        ),
      ).toBe(true);
      expect(llmCalls).toHaveLength(4);

      // Turn 5 re-seeds on epoch 2 WITHOUT Turn 4's orphaned USER entry.
      await speakTurn("How is my afternoon?");
      expect(llmCalls).toHaveLength(5);
      expect(llmCalls[4]?.sessionKey).toMatch(/:2$/);
      expect(llmCalls[4]?.input).toContain("USER: How is my afternoon?");
      expect(llmCalls[4]?.input).not.toContain("Check something broken.");
    } finally {
      await session.close();
    }
  });

  it("keeps both user and spoken assistant entries intact when an LLM turn errors after speaking partial speech", async () => {
    const asr = createFakeAsr();
    const vad = createScriptedVad([
      ...Array<boolean>(8).fill(true),
      ...Array<boolean>(12).fill(false),
      ...Array<boolean>(8).fill(true),
      ...Array<boolean>(12).fill(false),
    ]);
    const llmCalls: CascadedLlmTurnInput[] = [];

    const session = await CascadedLiveSession.open({
      voiceSessionId: "vs_partial_err_keep",
      asr: asr.provider,
      vad,
      eotDetector: { predict: async () => 0.9 },
      setup: {
        instructions: "Speak concisely.",
        tools: [],
        history: [],
        tenantId: "tenant_1",
        liveEngine: "cascaded",
      },
      llmStream: async function* (input) {
        llmCalls.push(input);
        if (llmCalls.length === 1) {
          yield {
            type: "delta",
            text: "The launch is on track for Friday. ",
          };
          yield {
            type: "error",
            code: "invalid_output",
            message: "truncated json tail",
          };
          return;
        }
        yield { type: "delta", text: "Tuesday looks clear as well." };
        yield { type: "done", effort: "none", statefulSession: false };
      },
      tts: {
        synthesize: async () => ({
          pcm: syntheticSpeechPcm(0.1),
          sampleRate: 24_000,
        }),
      },
    });

    try {
      const iter = session.events()[Symbol.asyncIterator]();
      const frame32ms = new Int16Array(768);

      // Turn 1 speaks partial speech before erroring.
      for (let i = 0; i < 8; i += 1) {
        await session.appendAudio(frame32ms);
      }
      await asr.push({
        kind: "final",
        text: "Give me the project update.",
        startOffsetMs: 0,
        endOffsetMs: 256,
      });
      for (let i = 0; i < 12; i += 1) {
        await session.appendAudio(frame32ms);
      }
      const turn1Events = await collectUntil(
        iter,
        (ev) => ev.type === "response_finished",
      );
      expect(turn1Events.some((ev) => ev.type === "audio_started")).toBe(true);
      expect(turn1Events.some((ev) => ev.type === "provider_error")).toBe(true);

      // Turn 2 re-seeds with BOTH Turn 1's user message AND the partial spoken reply.
      for (let i = 0; i < 8; i += 1) {
        await session.appendAudio(frame32ms);
      }
      await asr.push({
        kind: "final",
        text: "And what about Tuesday?",
        startOffsetMs: 640,
        endOffsetMs: 900,
      });
      for (let i = 0; i < 12; i += 1) {
        await session.appendAudio(frame32ms);
      }
      await collectUntil(iter, (ev) => ev.type === "response_finished");

      expect(llmCalls).toHaveLength(2);
      expect(llmCalls[1]?.sessionKey).toMatch(/:1$/);
      expect(llmCalls[1]?.input).toContain("## Conversation");
      expect(llmCalls[1]?.input).toContain("USER: Give me the project update.");
      expect(llmCalls[1]?.input).toContain(
        "ASSISTANT: The launch is on track for Friday.",
      );
      expect(llmCalls[1]?.input).toContain("USER: And what about Tuesday?");
    } finally {
      await session.close();
    }
  });
});
