import { randomUUID } from "node:crypto";
import { asError } from "@linger/service-kit";
import type { ASRProvider, ASRStream } from "./asr.js";
import type { CascadedLlmStreamFn } from "./cascaded-llm.js";
import {
  CascadedInputPipeline,
  type CascadedInputCommit,
} from "./cascaded-live-input.js";
import {
  CascadedLlmController,
  formatInterruptionNote,
  formatToolResultSummary,
  type CascadedContextCompactionConfig,
  type CommittedReplyRound,
  type ConsumeTurnLlmResult,
  type ConversationMessage,
  type FormattedTurnInput,
} from "./cascaded-live-llm.js";
import {
  CascadedTtsPlayer,
  safeLogInfo,
  type CascadedTtsConfig,
  type TtsTurnPlaybackState,
} from "./cascaded-live-tts.js";
import {
  truncateSpokenLedger,
  type EmittedSpeechClause,
  type IncrementalTtsChunker,
  type SpokenClauseLedgerEntry,
} from "./incremental-tts-chunker.js";
import {
  LiveSessionError,
  type LiveAudioFrameMeta,
  type LiveEvent,
  type LiveSession,
  type LiveSetup,
} from "./live-session.js";
import { cascadedInstructions, localTimeRule } from "./realtime.js";
import {
  LocalInferenceEotDetector,
  type EndOfTurnDetector,
  type TurnControllerOptions,
} from "./turn-controller.js";
import { joinSpeechSegments } from "./tts-text.js";
import {
  SileroSpeechActivityDetector,
  type SpeechActivityDetector,
} from "./voice-activity.js";

export type { CascadedTtsConfig } from "./cascaded-live-tts.js";
export type { CascadedContextCompactionConfig } from "./cascaded-live-llm.js";

export interface CascadedLiveTurnMetrics {
  readonly turnId: string;
  readonly update: boolean;
  readonly eouWaitMs: number;
  readonly eotInferenceMs: number;
  readonly asrTailMs: number;
  readonly llmTtftMs: number;
  readonly firstClauseMs: number;
  readonly ttsTtfaMs: number;
  readonly v2vLatencyMs: number;
  readonly canceled: boolean;
  readonly bargeInStopMs?: number;
}

export interface CascadedLiveSessionOptions {
  readonly voiceSessionId?: string;
  readonly asr: ASRProvider;
  readonly llmStream: CascadedLlmStreamFn;
  readonly tts: CascadedTtsConfig;
  readonly setup: LiveSetup | Promise<LiveSetup>;
  readonly vad?: SpeechActivityDetector;
  /**
   * When true, `LiveVoiceWorker` owns the single Silero VAD and resampler and
   * forwards 16 kHz PCM + VAD observations via `appendAudio(frame, meta)` so
   * Cascaded Live does not load a duplicate Silero ONNX session.
   */
  readonly externalVad?: boolean;
  readonly eotDetector?: EndOfTurnDetector;
  readonly turnControllerOptions?: Omit<TurnControllerOptions, "eotDetector">;
  /**
   * When true (Cascaded Live Voice sessions), silently pre-warms the stateful
   * foreground LLM session and prompt prefix cache as soon as the call opens so
   * the user's first spoken turn hits a warm cache instead of paying cold
   * process/prefill latency.
   */
  readonly warmUpLlm?: boolean;
  /** Maximum total wall time from session open that Turn 1 waits to join an in-flight LLM warm-up. */
  readonly llmWarmupJoinTimeoutMs?: number;
  /** Async watermark summarization and history tool-result bounding settings. */
  readonly contextCompaction?: CascadedContextCompactionConfig;
  readonly onTurnMetrics?: (metrics: CascadedLiveTurnMetrics) => void;
}

interface ReplyTurnParams {
  readonly buildInput: () => FormattedTurnInput;
  readonly userText?: string;
  readonly userHistoryEntry?: ConversationMessage;
  readonly eouWaitMs: number;
  readonly eotInferenceMs: number;
  readonly update: boolean;
  readonly updateId?: string;
  readonly allowTools: boolean;
  readonly afterTool?: boolean;
  readonly previousSpokenTail?: string;
}

interface ActiveReplyTurn {
  readonly abort: AbortController;
  readonly update: boolean;
  readonly updateId: string | undefined;
  readonly userText: string | undefined;
  readonly userHistoryEntry: ConversationMessage | undefined;
  readonly spokenLedger: SpokenClauseLedgerEntry[];
  readonly pendingToolSummaries: string[];
  llmStarted: boolean;
  llmCompleted: boolean;
  committedToHistory: boolean;
  audioStarted: boolean;
  pendingToolReply: boolean;
}

interface PendingToolFollowup {
  readonly update: boolean;
  readonly updateId: string | undefined;
  spokenTail: string;
}

interface ReplyTurnRunState {
  readonly params: ReplyTurnParams;
  readonly active: ActiveReplyTurn;
  readonly epoch: number;
  readonly turnId: string;
  readonly commitAtMs: number;
  readonly basePlaybackOffsetMs: number;
  readonly chunker: IncrementalTtsChunker;
  readonly tts: TtsTurnPlaybackState;
  readonly pendingClauses: EmittedSpeechClause[];
  clauseWaiter: (() => void) | undefined;
  llmFinished: boolean;
  firstTokenAtMs: number | undefined;
  firstClauseAtMs: number | undefined;
}

class AsyncEventChannel<T> {
  readonly #queue: T[] = [];
  readonly #waiters: Array<(result: IteratorResult<T>) => void> = [];
  #closed = false;
  #error: Error | undefined;

  get closed(): boolean {
    return this.#closed;
  }

  push(item: T): void {
    if (this.#closed) return;
    const waiter = this.#waiters.shift();
    if (waiter) {
      waiter({ value: item, done: false });
      return;
    }
    this.#queue.push(item);
  }

  close(error?: unknown): void {
    if (this.#closed) return;
    this.#closed = true;
    this.#error = error === undefined ? undefined : asError(error);
    while (this.#waiters.length > 0) {
      const waiter = this.#waiters.shift()!;
      waiter({ value: undefined as T, done: true });
    }
  }

  async *[Symbol.asyncIterator](): AsyncIterableIterator<T> {
    while (true) {
      if (this.#queue.length > 0) {
        yield this.#queue.shift()!;
        continue;
      }
      if (this.#closed) {
        if (this.#error !== undefined) throw this.#error;
        return;
      }
      const next = await new Promise<IteratorResult<T>>((resolve) => {
        this.#waiters.push(resolve);
      });
      if (next.done) {
        if (this.#error !== undefined) throw this.#error;
        return;
      }
      yield next.value;
    }
  }
}

/**
 * Full-duplex cascaded Live session implementing `LiveSession` via a
 * concurrent pipeline:
 *   24 kHz mic -> 16 kHz Streaming ASR + Silero VAD + Acoustic EOT
 *              -> Low-reasoning LLM (effort: "none")
 *              -> Asymmetric incremental clause chunker
 *              -> Streaming Local TTS (Kokoro INT8 / MOSS)
 *              -> 24 kHz audio_delta + spoken-text truncation ledger.
 */
export class CascadedLiveSession implements LiveSession {
  readonly #sessionId: string;
  readonly #connectionId = randomUUID().slice(0, 8);
  readonly #hasTools: boolean;
  readonly #onTurnMetrics?: (metrics: CascadedLiveTurnMetrics) => void;
  readonly #events = new AsyncEventChannel<LiveEvent>();
  readonly #input: CascadedInputPipeline;
  readonly #llm: CascadedLlmController;
  readonly #tts: CascadedTtsPlayer;

  #closed = false;
  #turnEpoch = 0;
  #turnSeq = 0;
  #activeTurn: ActiveReplyTurn | undefined;
  #pendingToolFollowup: PendingToolFollowup | undefined;
  #lastReplyRounds: CommittedReplyRound[] = [];
  #lastReplyPlayedCursorMs = 0;
  #lastUpdateCue: { readonly id: string; readonly cue: string } | undefined;

  static async open(
    options: CascadedLiveSessionOptions,
  ): Promise<CascadedLiveSession> {
    const ownedVadPromise =
      options.vad || options.externalVad
        ? undefined
        : SileroSpeechActivityDetector.openPrewarmed();
    let ownedVad: SpeechActivityDetector | undefined;
    try {
      const [setup, vad] = await Promise.all([
        options.setup,
        ownedVadPromise ?? Promise.resolve(options.vad),
      ]);
      if (ownedVadPromise && vad) {
        ownedVad = vad;
      }
      let eotDetector = options.eotDetector;
      if (!eotDetector) {
        try {
          eotDetector = LocalInferenceEotDetector.open();
        } catch {
          eotDetector = undefined;
        }
      }
      const session = new CascadedLiveSession(options, setup, vad, eotDetector);
      await session.#input.start();
      session.#tts.startWarmup(() => session.#closed);
      session.#llm.startWarmup(() => session.#closed);
      return session;
    } catch (error) {
      if (ownedVad) {
        ownedVad.close();
      } else if (ownedVadPromise) {
        void ownedVadPromise.then((vad) => vad.close()).catch(() => undefined);
      }
      throw error;
    }
  }

  private constructor(
    options: CascadedLiveSessionOptions,
    setup: LiveSetup,
    vad: SpeechActivityDetector | undefined,
    eotDetector: EndOfTurnDetector | undefined,
  ) {
    this.#sessionId = options.voiceSessionId ?? `cascaded_${randomUUID()}`;
    this.#hasTools = setup.tools.length > 0;
    this.#onTurnMetrics = options.onTurnMetrics;

    const instructions = cascadedInstructions(setup.instructions, setup.tools);
    this.#llm = new CascadedLlmController({
      sessionId: this.#sessionId,
      connectionId: this.#connectionId,
      llmStream: options.llmStream,
      setup,
      instructions,
      localTimeRule: () => localTimeRule(new Date()),
      warmUpLlm: options.warmUpLlm ?? false,
      llmWarmupJoinTimeoutMs: options.llmWarmupJoinTimeoutMs,
      contextCompaction: options.contextCompaction,
    });
    this.#tts = new CascadedTtsPlayer(
      this.#sessionId,
      this.#connectionId,
      options.tts,
    );
    this.#input = new CascadedInputPipeline({
      asr: options.asr,
      vad,
      eotDetector,
      turnControllerOptions: options.turnControllerOptions,
      callbacks: {
        isClosed: () => this.#closed,
        isEventChannelClosed: () => this.#events.closed,
        nextItemId: () => `item_${this.#connectionId}_${++this.#turnSeq}`,
        emitEvent: (event) => this.#events.push(event),
        onCommit: (commit) => this.#onUserTurnCommitted(commit),
        onFatalError: (error, failedAsrStream) =>
          this.#failSession(error, failedAsrStream),
      },
    });
  }

  async appendAudio(
    frame: Int16Array,
    meta?: LiveAudioFrameMeta,
  ): Promise<void> {
    await this.#input.appendAudio(frame, meta);
  }

  mute(): void {
    this.#input.mute();
  }

  unmute(): void {
    this.#input.unmute();
  }

  cancel(options?: { playedMs?: number; localSpeech?: boolean }): void {
    // Preserve an active barge-in utterance already opened in the turn
    // controller when LiveVoiceWorker interrupts the active reply.
    const continuingTurn = this.#input.inTurn;
    if (!continuingTurn) {
      this.#input.resetInputState();
    }
    const active = this.#activeTurn;
    let forceResetLlmSession = false;
    if (
      continuingTurn &&
      active &&
      !active.audioStarted &&
      this.#lastReplyRounds.length === 0 &&
      !this.#pendingToolFollowup &&
      active.pendingToolSummaries.length === 0 &&
      !active.update &&
      active.userText
    ) {
      // User resumed speaking before any reply audio played: carry the unheard
      // user utterance into the active turn so both parts merge cleanly.
      this.#input.setCarriedUserText(active.userText);
      this.#llm.removeUserHistoryEntry(
        active.userHistoryEntry,
        active.userText,
      );
      forceResetLlmSession = true;
    }
    this.#abortActiveReply(
      forceResetLlmSession
        ? { ...options, forceResetLlmSession: true }
        : options,
    );
  }

  respond(): void {
    if (this.#closed) return;
    void this.#runReplyTurn({
      buildInput: () => this.#llm.formatTurnInput({}),
      eouWaitMs: 0,
      eotInferenceMs: 0,
      update: false,
      allowTools: true,
    });
  }

  tell(cue: string, allowTools: boolean, id: string): void {
    if (this.#closed) return;
    this.#lastUpdateCue = { id, cue };
    // Never preempt an active user turn for an incoming background update;
    // LiveVoiceWorker owns update queueing and retries.
    if (this.#activeTurn && !this.#activeTurn.update) {
      return;
    }
    this.#events.push({ type: "update_accepted", id });
    void this.#runReplyTurn({
      buildInput: () =>
        this.#llm.formatTurnInput({
          updateCue: cue,
          disallowTools: !allowTools && this.#hasTools,
        }),
      eouWaitMs: 0,
      eotInferenceMs: 0,
      update: true,
      updateId: id,
      allowTools,
    });
  }

  repeatUpdate(id: string, allowTools: boolean): void {
    if (this.#closed || !this.#lastUpdateCue || this.#lastUpdateCue.id !== id) {
      return;
    }
    this.tell(this.#lastUpdateCue.cue, allowTools, id);
  }

  abandon(code: string): void {
    this.#failSession(new LiveSessionError(code, true));
  }

  note(text: string): void {
    this.#llm.addNote(text);
  }

  sendToolResults(
    results: Array<{ callId: string; output: string }>,
    options?: { reply?: boolean },
  ): void {
    if (this.#closed) return;
    const summary = formatToolResultSummary(results);
    // Tools launch in parallel with opening speech TTS; if the opening turn is
    // still streaming audio, queue the tool result so it commits after the
    // opening speech and chains seamlessly without cutting off the intro.
    if (this.#activeTurn) {
      if (summary) {
        this.#activeTurn.pendingToolSummaries.push(summary);
      }
      if (options?.reply === false) {
        this.#pendingToolFollowup = undefined;
      } else {
        this.#activeTurn.pendingToolReply = true;
      }
      return;
    }
    if (summary) {
      this.#llm.pushToolResultHistory(summary, {
        compactImmediately: options?.reply === false,
      });
      if (options?.reply === false) {
        this.#llm.queueSeededDeltaLine(`SYSTEM: ${summary}`);
      }
    }
    const followup = this.#pendingToolFollowup;
    this.#pendingToolFollowup = undefined;
    const continueUpdate = followup?.update ?? false;
    const continueUpdateId = followup?.updateId;
    const previousSpokenTail = followup?.spokenTail ?? "";
    if (options?.reply !== false) {
      void this.#runReplyTurn({
        buildInput: () =>
          this.#llm.formatTurnInput({
            deltaLines: summary ? [`SYSTEM: ${summary}`] : [],
            afterTool: true,
          }),
        eouWaitMs: 0,
        eotInferenceMs: 0,
        update: continueUpdate,
        ...(continueUpdate && continueUpdateId
          ? { updateId: continueUpdateId }
          : {}),
        allowTools: true,
        afterTool: true,
        previousSpokenTail,
      });
    }
  }

  setSpeed(speed: number): boolean {
    return this.#tts.setSpeed(speed);
  }

  events(): AsyncIterable<LiveEvent> {
    return this.#events;
  }

  async close(): Promise<void> {
    if (this.#closed) {
      await this.#input.waitClosed();
      return;
    }
    this.#closed = true;
    this.#tts.abortWarmup();
    this.#llm.abortWarmup();
    this.#llm.abortCompaction();
    this.#abortActiveReply();
    await this.#input.close();
    this.#events.close();
  }

  #onUserTurnCommitted(commit: CascadedInputCommit): void {
    const userHistoryEntry: ConversationMessage = {
      role: "user",
      text: commit.text,
    };
    this.#llm.pushHistory(userHistoryEntry);
    void this.#runReplyTurn({
      buildInput: () =>
        this.#llm.formatTurnInput({
          deltaLines: [`USER: ${commit.text}`],
        }),
      userText: commit.text,
      userHistoryEntry,
      eouWaitMs: commit.eouWaitMs,
      eotInferenceMs: commit.eotInferenceMs,
      update: false,
      allowTools: true,
    });
  }

  #failSession(error: LiveSessionError, failedAsrStream?: ASRStream): void {
    if (this.#closed) return;
    this.#closed = true;
    this.#tts.abortWarmup();
    this.#llm.abortWarmup();
    this.#llm.abortCompaction();
    this.#input.stop(failedAsrStream);
    this.#abortActiveReply();
    this.#events.close(error);
  }

  #abortActiveReply(options?: {
    playedMs?: number;
    localSpeech?: boolean;
    forceResetLlmSession?: boolean;
  }): void {
    const cancelStartedAt = performance.now();
    this.#turnEpoch += 1;

    const active = this.#activeTurn;
    this.#activeTurn = undefined;
    this.#pendingToolFollowup = undefined;
    const priorRounds = this.#lastReplyRounds.splice(0);
    const totalCommittedEndMs = this.#lastReplyPlayedCursorMs;
    this.#lastReplyPlayedCursorMs = 0;

    active?.abort.abort();

    if (active && !active.committedToHistory) {
      const pendingToolSummaries = active.pendingToolSummaries.splice(0);
      if (options?.playedMs !== undefined && priorRounds.length > 0) {
        this.#llm.applyInterruptionToCommittedRounds(
          priorRounds,
          options.playedMs,
        );
      }
      const activeHeardText =
        options?.playedMs !== undefined
          ? truncateSpokenLedger(active.spokenLedger, options.playedMs)
          : "";
      const combinedHeardText =
        options?.playedMs !== undefined
          ? truncateSpokenLedger(
              [
                ...priorRounds.flatMap((round) => round.ledger),
                ...active.spokenLedger,
              ],
              options.playedMs,
            )
          : "";
      if (activeHeardText) {
        this.#llm.pushHistory({
          role: "assistant",
          text: `${activeHeardText} [interrupted]`,
        });
      }
      for (const summary of pendingToolSummaries) {
        this.#llm.pushToolResultHistory(summary, { compactImmediately: true });
      }
      if (!active.llmStarted) {
        // Turn was canceled before sending any input to the LLM (for example
        // continued user speech while joining background warm-up): keep the
        // warm session thread intact so the merged turn still hits cache.
        for (const summary of pendingToolSummaries) {
          this.#llm.queueSeededDeltaLine(`SYSTEM: ${summary}`);
        }
        if (
          options?.playedMs !== undefined &&
          !options.forceResetLlmSession &&
          this.#llm.isSeeded &&
          priorRounds.some((round) => options.playedMs! < round.endMs)
        ) {
          this.#llm.queueSeededDeltaLine(
            formatInterruptionNote(combinedHeardText),
          );
        }
      } else if (
        !options?.forceResetLlmSession &&
        active.llmCompleted &&
        this.#llm.isSeeded
      ) {
        // Keep the warm stateful LLM thread (and its prompt prefix cache)
        // alive when the LLM already finished cleanly and only TTS playout
        // was interrupted; report pending tool results and truncation
        // incrementally instead.
        for (const summary of pendingToolSummaries) {
          this.#llm.queueSeededDeltaLine(`SYSTEM: ${summary}`);
        }
        this.#llm.queueSeededDeltaLine(
          formatInterruptionNote(combinedHeardText),
        );
      } else {
        // An in-flight LLM turn was aborted mid-stream (or an unheard user
        // turn is being continued): rotate the thread so the next turn starts
        // cleanly from history.
        this.#llm.resetSession();
      }
      if (active.audioStarted) {
        active.audioStarted = false;
        if (!this.#closed) {
          this.#events.push({ type: "audio_done" });
        }
      }
      if (!this.#closed) {
        this.#events.push({
          type: "response_finished",
          canceled: true,
          ...(active.update && active.updateId
            ? { updateId: active.updateId }
            : {}),
        });
      }
      const bargeInStopMs = Math.round(performance.now() - cancelStartedAt);
      safeLogInfo(
        {
          voiceSessionId: this.#sessionId,
          bargeInStopMs,
          playedMs: options?.playedMs ?? 0,
        },
        "Voice cascaded live turn canceled on barge-in",
      );
    } else if (
      !active &&
      options?.playedMs !== undefined &&
      priorRounds.length > 0 &&
      options.playedMs < totalCommittedEndMs
    ) {
      // TTS generation already finished, but the user barged in while the
      // reply audio was still playing out on LiveVoiceWorker.
      this.#llm.applyInterruptionToCommittedRounds(
        priorRounds,
        options.playedMs,
      );
      const combinedHeardText = truncateSpokenLedger(
        priorRounds.flatMap((round) => round.ledger),
        options.playedMs,
      );
      if (!options.forceResetLlmSession && this.#llm.isSeeded) {
        this.#llm.queueSeededDeltaLine(
          formatInterruptionNote(combinedHeardText),
        );
      }
      safeLogInfo(
        {
          voiceSessionId: this.#sessionId,
          playedMs: options.playedMs,
          totalDurationMs: Math.round(totalCommittedEndMs),
        },
        "Voice cascaded live reply truncated on post-TTS barge-in",
      );
    }
  }

  async #runReplyTurn(params: ReplyTurnParams): Promise<void> {
    if (this.#closed) return;
    // Defensive guard: a background update never preempts an active user turn.
    if (params.update && this.#activeTurn && !this.#activeTurn.update) {
      return;
    }
    // Cancel any background warm-up still holding the local TTS worker lock.
    this.#tts.abortWarmup();
    // Preempt any prior active turn cleanly.
    if (this.#activeTurn) {
      this.#abortActiveReply();
    }
    if (!params.afterTool) {
      this.#pendingToolFollowup = undefined;
      this.#lastReplyRounds = [];
      this.#lastReplyPlayedCursorMs = 0;
    }

    const epoch = ++this.#turnEpoch;
    const turnId = `turn_${++this.#turnSeq}`;
    const basePlaybackOffsetMs = params.afterTool
      ? this.#lastReplyPlayedCursorMs
      : 0;
    const commitAtMs = performance.now();
    const abort = new AbortController();

    const active: ActiveReplyTurn = {
      abort,
      update: params.update,
      updateId: params.updateId,
      userText: params.userText,
      userHistoryEntry: params.userHistoryEntry,
      spokenLedger: [],
      pendingToolSummaries: [],
      llmStarted: false,
      llmCompleted: false,
      committedToHistory: false,
      audioStarted: false,
      pendingToolReply: false,
    };
    this.#activeTurn = active;

    if (!params.update) {
      this.#events.push({ type: "response_started" });
    }

    const state: ReplyTurnRunState = {
      params,
      active,
      epoch,
      turnId,
      commitAtMs,
      basePlaybackOffsetMs,
      chunker: this.#tts.createClauseChunker(),
      tts: this.#tts.createTurnState({
        turnId,
        basePlaybackOffsetMs,
        update: params.update,
        previousSpokenTail: params.previousSpokenTail,
        spokenLedger: active.spokenLedger,
      }),
      pendingClauses: [],
      clauseWaiter: undefined,
      llmFinished: false,
      firstTokenAtMs: undefined,
      firstClauseAtMs: undefined,
    };

    const prepared = await this.#llm.prepareTurnStream({
      buildInput: params.buildInput,
      turnId,
      signal: abort.signal,
      isStillCurrent: () => epoch === this.#turnEpoch,
      onLlmStarted: () => {
        active.llmStarted = true;
      },
    });
    if (!prepared) return;

    const [llmResult] = await Promise.all([
      this.#llm.consumeTurnStream({
        prepared,
        turnId,
        buildInput: params.buildInput,
        allowTools: params.allowTools,
        afterTool: Boolean(params.afterTool),
        signal: abort.signal,
        isActive: () => epoch === this.#turnEpoch,
        canStartCompaction: () =>
          !this.#closed &&
          !active.pendingToolReply &&
          !this.#pendingToolFollowup,
        onFirstToken: (atMs) => {
          if (state.firstTokenAtMs === undefined) {
            state.firstTokenAtMs = atMs;
          }
        },
        onSpeechDelta: (text) => {
          for (const clause of state.chunker.push(text)) {
            this.#enqueueSpeechClause(state, clause);
          }
        },
        onToolCalls: (calls, plannedSpeech) => {
          this.#pendingToolFollowup = {
            update: params.update,
            updateId: params.updateId,
            spokenTail: "",
          };
          this.#events.push({
            type: "function_calls",
            calls: calls.map((call) =>
              call.callId
                ? call
                : {
                    ...call,
                    callId: `call_${this.#connectionId}_${++this.#turnSeq}`,
                  },
            ),
            update: params.update,
            ...(plannedSpeech ? { plannedSpeech } : {}),
          });
        },
        onProviderError: (code, detail) => {
          this.#events.push({ type: "provider_error", code, detail });
        },
        onLlmCompleted: () => {
          active.llmCompleted = true;
        },
        onFlushSpeech: () => {
          for (const clause of state.chunker.flush()) {
            this.#enqueueSpeechClause(state, clause);
          }
        },
        onFinally: () => {
          state.llmFinished = true;
          state.clauseWaiter?.();
          state.clauseWaiter = undefined;
        },
      }),
      this.#tts.consumeClauses({
        turnState: state.tts,
        pendingClauses: state.pendingClauses,
        isLlmFinished: () => state.llmFinished,
        waitForClause: () => this.#waitForClause(state),
        isActive: () => state.epoch === this.#turnEpoch,
        signal: abort.signal,
        onAudioStarted: () => {
          active.audioStarted = true;
          this.#events.push({
            type: "audio_started",
            update: params.update,
          });
        },
        onTextDelta: (text) => {
          this.#events.push({
            type: "text_delta",
            text,
            update: params.update,
          });
        },
        onAudioDelta: (pcm) => {
          this.#events.push({ type: "audio_delta", pcm });
        },
        onProviderError: (detail) => {
          this.#events.push({
            type: "provider_error",
            code: "cascaded_tts_error",
            detail,
          });
        },
      }),
    ]);

    if (epoch !== this.#turnEpoch || abort.signal.aborted) {
      return;
    }

    this.#finalizeReplyTurn(state, llmResult);
  }

  #enqueueSpeechClause(
    state: ReplyTurnRunState,
    clause: EmittedSpeechClause,
  ): void {
    if (state.active.abort.signal.aborted || state.epoch !== this.#turnEpoch) {
      return;
    }
    if (state.firstClauseAtMs === undefined) {
      state.firstClauseAtMs = performance.now();
    }
    state.pendingClauses.push(clause);
    state.clauseWaiter?.();
    state.clauseWaiter = undefined;
  }

  #waitForClause(state: ReplyTurnRunState): Promise<void> {
    return new Promise<void>((resolve) => {
      const finish = () => {
        state.active.abort.signal.removeEventListener("abort", finish);
        if (state.clauseWaiter === finish) state.clauseWaiter = undefined;
        resolve();
      };
      state.clauseWaiter = finish;
      state.active.abort.signal.addEventListener("abort", finish, {
        once: true,
      });
    });
  }

  #finalizeReplyTurn(
    state: ReplyTurnRunState,
    llmResult: ConsumeTurnLlmResult,
  ): void {
    if (state.tts.audioStarted) {
      state.active.audioStarted = false;
      this.#events.push({ type: "audio_done" });
    }

    const fullSpoken = state.tts.spokenTexts
      .reduce((acc, part) => joinSpeechSegments(acc, part), "")
      .trim();
    let assistantHistoryEntry: ConversationMessage | undefined;
    if (fullSpoken) {
      assistantHistoryEntry = { role: "assistant", text: fullSpoken };
      this.#llm.pushHistory(assistantHistoryEntry);
    } else if (
      llmResult.llmErrored &&
      !llmResult.emittedToolCalls &&
      !state.params.update &&
      !state.params.afterTool &&
      (state.active.userHistoryEntry !== undefined ||
        Boolean(state.active.userText))
    ) {
      // Roll back the unanswered user turn so an errored empty turn never
      // leaves orphaned USER entries that poison subsequent reseeded turns.
      this.#llm.removeUserHistoryEntry(
        state.active.userHistoryEntry,
        state.active.userText ?? "",
      );
    }
    if (state.active.spokenLedger.length > 0) {
      this.#lastReplyRounds.push({
        ...(assistantHistoryEntry
          ? { historyEntry: assistantHistoryEntry }
          : {}),
        ledger: [...state.active.spokenLedger],
        startMs: state.basePlaybackOffsetMs,
        endMs: state.tts.playedCursorMs,
      });
      this.#lastReplyPlayedCursorMs = state.tts.playedCursorMs;
    }
    if (!llmResult.llmErrored && llmResult.suppressedAfterToolChars > 0) {
      safeLogInfo(
        {
          voiceSessionId: this.#sessionId,
          turnId: state.turnId,
          suppressedAfterToolChars: llmResult.suppressedAfterToolChars,
        },
        "Voice cascaded live suppressed intermediate post-tool speech",
      );
      if (llmResult.statefulSession) {
        this.#llm.queueSeededDeltaLine(
          "SYSTEM: Your previous intermediate speech while calling another tool was not spoken to the user; include any needed facts in your final spoken reply.",
        );
      }
    }
    const queuedToolSummaries = state.active.pendingToolSummaries.splice(0);
    const queuedToolReply = state.active.pendingToolReply;
    for (const summary of queuedToolSummaries) {
      this.#llm.pushToolResultHistory(summary, {
        compactImmediately: !queuedToolReply,
      });
      if (!queuedToolReply) {
        this.#llm.queueSeededDeltaLine(`SYSTEM: ${summary}`);
      }
    }
    state.active.committedToHistory = true;
    this.#activeTurn = undefined;
    if (
      llmResult.emittedToolCalls &&
      !queuedToolReply &&
      this.#pendingToolFollowup
    ) {
      this.#pendingToolFollowup.spokenTail = fullSpoken;
    }

    if (queuedToolReply) {
      // Tools already completed before opening speech finished; chain directly
      // into the follow-up turn without emitting a premature response_finished.
      this.#pendingToolFollowup = undefined;
      void this.#runReplyTurn({
        buildInput: () =>
          this.#llm.formatTurnInput({
            deltaLines: queuedToolSummaries.map((item) => `SYSTEM: ${item}`),
            afterTool: true,
          }),
        eouWaitMs: 0,
        eotInferenceMs: 0,
        update: state.params.update,
        ...(state.params.update && state.params.updateId
          ? { updateId: state.params.updateId }
          : {}),
        allowTools: true,
        afterTool: true,
        previousSpokenTail: fullSpoken,
      });
    } else {
      this.#events.push({
        type: "response_finished",
        canceled: false,
        ...(state.params.update && state.params.updateId
          ? { updateId: state.params.updateId }
          : {}),
      });
    }

    this.#reportTurnMetrics(state);
  }

  #reportTurnMetrics(state: ReplyTurnRunState): void {
    const llmTtftMs =
      state.firstTokenAtMs !== undefined
        ? Math.max(0, Math.round(state.firstTokenAtMs - state.commitAtMs))
        : 0;
    const firstClauseMs =
      state.firstClauseAtMs !== undefined && state.firstTokenAtMs !== undefined
        ? Math.max(0, Math.round(state.firstClauseAtMs - state.firstTokenAtMs))
        : 0;
    const ttsTtfaMs =
      state.tts.firstAudioAtMs !== undefined &&
      state.tts.firstClauseSynthStartedAtMs !== undefined
        ? Math.max(
            0,
            Math.round(
              state.tts.firstAudioAtMs - state.tts.firstClauseSynthStartedAtMs,
            ),
          )
        : 0;
    const v2vLatencyMs =
      state.tts.firstAudioAtMs !== undefined
        ? Math.max(
            0,
            Math.round(
              state.params.eouWaitMs +
                (state.tts.firstAudioAtMs - state.commitAtMs),
            ),
          )
        : 0;

    const metrics: CascadedLiveTurnMetrics = {
      turnId: state.turnId,
      update: state.params.update,
      eouWaitMs: state.params.eouWaitMs,
      eotInferenceMs: Math.round(state.params.eotInferenceMs),
      asrTailMs: 0,
      llmTtftMs,
      firstClauseMs,
      ttsTtfaMs,
      v2vLatencyMs,
      canceled: false,
    };
    this.#onTurnMetrics?.(metrics);
    safeLogInfo(
      {
        voiceSessionId: this.#sessionId,
        ...metrics,
      },
      "Voice cascaded live turn metrics",
    );
  }
}
