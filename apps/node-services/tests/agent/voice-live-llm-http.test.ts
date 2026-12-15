import { Hono } from "hono";
import { describe, expect, it, vi } from "vitest";
import {
  buildLiveToolInstructions,
  buildVoiceLiveTurnOutputSchema,
  parseVoiceLiveTurnOutput,
  parseVoiceLiveTurnXmlFallback,
  registerVoiceLiveLlmRoute,
  remainingStreamSuffix,
  StreamingJsonStringFieldExtractor,
  VOICE_LIVE_LLM_STREAM_PATH,
  type VoiceLiveLlmRouteDeps,
} from "../../src/agent/executor/http/voice-live-llm-http.js";
import {
  ModelCallError,
  type ModelCall,
} from "../../src/runtime-model-call.js";

function createApp(
  modelCall?: ModelCall,
  logEvent?: VoiceLiveLlmRouteDeps["logEvent"],
) {
  const app = new Hono();
  registerVoiceLiveLlmRoute(app, {
    modelCall,
    readJsonBody: async (ctx) => ctx.req.json(),
    writeError: (ctx, status, code, message) =>
      ctx.json({ error: { code, message } }, status),
    ...(logEvent ? { logEvent } : {}),
  });
  return app;
}

describe("StreamingJsonStringFieldExtractor", () => {
  it("matches JSON.parse exactly across all valid escapes, unicode, surrogate pairs, and lone high surrogates", () => {
    const rawPayloads = [
      '{"speech":"Hello, \\"world\\"!\\\\/\\b\\f\\n\\r\\t\\u4f60\\u597d \\uD83D\\uDE00","tool_calls":[]}',
      '{"speech":"Lone high \\uD83D then text and end \\uD83D","tool_calls":[]}',
      '{"\\u0073peech":"Escaped key name","tool_calls":[]}',
      '```json\n{"speech":"Fenced \\"reply\\"\\nLine 2","tool_calls":[]}\n```',
    ];
    for (const raw of rawPayloads) {
      const extractor = new StreamingJsonStringFieldExtractor("speech");
      let streamed = "";
      for (let i = 0; i < raw.length; i += 1) {
        streamed += extractor.push(raw[i]!);
      }
      const parsed = parseVoiceLiveTurnOutput(raw, new Set());
      expect(parsed).toBeDefined();
      expect(streamed).toBe(parsed!.speech);
    }
  });

  it("stops emitting on invalid JSON escapes and unescaped control characters, matching JSON.parse rejection", () => {
    const invalidEscape = new StreamingJsonStringFieldExtractor("speech");
    expect(invalidEscape.push('{"speech":"ok\\xbad","tool_calls":[]}')).toBe(
      "ok",
    );
    expect(
      parseVoiceLiveTurnOutput(
        '{"speech":"ok\\xbad","tool_calls":[]}',
        new Set(),
      ),
    ).toBeUndefined();

    const controlChar = new StreamingJsonStringFieldExtractor("speech");
    expect(controlChar.push('{"speech":"ok\nnewline","tool_calls":[]}')).toBe(
      "ok",
    );
    expect(
      parseVoiceLiveTurnOutput(
        '{"speech":"ok\nnewline","tool_calls":[]}',
        new Set(),
      ),
    ).toBeUndefined();
  });

  it("never streams nested speech keys inside tool_calls or nested objects", () => {
    const cases = [
      {
        raw: '{"tool_calls":[{"name":"say","arguments_json":"{\\"speech\\":\\"nested in args\\"}"}],"speech":"Top level spoken reply."}',
        expected: "Top level spoken reply.",
      },
      {
        raw: '{"tool_calls":[{"name":"say","speech":"nested object key","arguments_json":"{}"}],"meta":{"speech":"nested meta"},"speech":"Real speech."}',
        expected: "Real speech.",
      },
      {
        raw: '{"speech":"","tool_calls":[{"name":"say","arguments_json":"{\\"speech\\":\\"never speak\\"}"}]}',
        expected: "",
      },
      {
        raw: '{"tool_calls":[{"name":"say","arguments_json":"{\\"speech\\":\\"never speak\\"}"}]}',
        expected: "",
      },
    ];
    for (const testCase of cases) {
      const extractor = new StreamingJsonStringFieldExtractor("speech");
      let out = "";
      for (let i = 0; i < testCase.raw.length; i += 3) {
        out += extractor.push(testCase.raw.slice(i, i + 3));
      }
      expect(out).toBe(testCase.expected);
    }
  });

  it("ignores non-JSON prose and XML markup preambles without hunting for braces", () => {
    const prose = new StreamingJsonStringFieldExtractor("speech");
    expect(prose.push('Sure! {"speech":"Do not extract"}')).toBe("");

    const xml = new StreamingJsonStringFieldExtractor("speech");
    expect(
      xml.push(
        '<tool_call>{"speech":"Do not extract"}</tool_call>{"speech":"Also ignored"}',
      ),
    ).toBe("");

    const nullVal = new StreamingJsonStringFieldExtractor("speech");
    expect(nullVal.push('{"speech":null,"tool_calls":[]}')).toBe("");
  });
});

describe("remainingStreamSuffix", () => {
  it("uses strict prefix comparison without mid-word indexOf corruption", () => {
    expect(remainingStreamSuffix("Hello world.", "")).toBe("Hello world.");
    expect(remainingStreamSuffix("Hello world.", "Hello ")).toBe("world.");
    expect(remainingStreamSuffix("Hello world.", "Hello world.")).toBe("");
    // Mid-string substring match must NOT slice from indexOf.
    expect(remainingStreamSuffix("Wait, I found it today.", "it")).toBe("");
    expect(
      remainingStreamSuffix("Calendar is not connected yet!", "connected"),
    ).toBe("");
    // Whitespace drift does not trigger fuzzy replay.
    expect(remainingStreamSuffix("Hello world.", "Hello  world.")).toBe("");
  });
});

describe("parseVoiceLiveTurnOutput", () => {
  const allowed = new Set(["recall_memory", "list_calendar"]);

  it("accepts strictly valid schema objects (raw or markdown-fenced)", () => {
    expect(
      parseVoiceLiveTurnOutput(
        '{"speech":"Checking now.","tool_calls":[{"name":"list_calendar","arguments_json":"{\\"range\\":\\"today\\"}"}]}',
        allowed,
      ),
    ).toEqual({
      speech: "Checking now.",
      tool_calls: [
        { name: "list_calendar", arguments_json: '{"range":"today"}' },
      ],
    });
    expect(
      parseVoiceLiveTurnOutput(
        '```json\n{"speech":"All set.","tool_calls":[]}\n```',
        allowed,
      ),
    ).toEqual({
      speech: "All set.",
      tool_calls: [],
    });
  });

  it("rejects prose, XML tool calls, truncated JSON, unknown keys, missing fields, and unlisted tools", () => {
    expect(
      parseVoiceLiveTurnOutput("Plain spoken answer without JSON.", allowed),
    ).toBeUndefined();
    expect(
      parseVoiceLiveTurnOutput(
        "<tool_call><function=recall_memory><parameter=query>notes</parameter></function></tool_call>",
        allowed,
      ),
    ).toBeUndefined();
    expect(
      parseVoiceLiveTurnOutput('{"speech":"cut off mid-way', allowed),
    ).toBeUndefined();
    expect(parseVoiceLiveTurnOutput("{}", allowed)).toBeUndefined();
    expect(
      parseVoiceLiveTurnOutput('{"speech":"missing tool_calls"}', allowed),
    ).toBeUndefined();
    expect(
      parseVoiceLiveTurnOutput(
        '{"tool_calls":[{"name":"recall_memory","arguments_json":"{}"}]}',
        allowed,
      ),
    ).toBeUndefined();
    expect(
      parseVoiceLiveTurnOutput(
        '{"speech":"ok","tool_calls":[],"extra":"nope"}',
        allowed,
      ),
    ).toBeUndefined();
    expect(
      parseVoiceLiveTurnOutput(
        '{"speech":"","tool_calls":[{"name":"unknown_tool","arguments_json":"{}"}]}',
        allowed,
      ),
    ).toBeUndefined();
  });

  it("rejects malformed or non-object tool_calls[].arguments_json", () => {
    const invalidArgs = [
      "",
      "{bad",
      '{"range":',
      "[1,2]",
      "null",
      '"text"',
      "42",
      "true",
    ];
    for (const argsJson of invalidArgs) {
      expect(
        parseVoiceLiveTurnOutput(
          JSON.stringify({
            speech: "Checking now.",
            tool_calls: [{ name: "list_calendar", arguments_json: argsJson }],
          }),
          allowed,
        ),
      ).toBeUndefined();
    }
  });

  it("rejects non-empty tool_calls when allowedToolNames is empty", () => {
    expect(
      parseVoiceLiveTurnOutput(
        '{"speech":"Checking now.","tool_calls":[{"name":"list_calendar","arguments_json":"{}"}]}',
        new Set(),
      ),
    ).toBeUndefined();
    expect(
      parseVoiceLiveTurnOutput(
        '{"speech":"All set.","tool_calls":[]}',
        new Set(),
      ),
    ).toEqual({
      speech: "All set.",
      tool_calls: [],
    });
  });

  it("stays strictly JSON-only and rejects JSON-inside-<tool_call> as well as Qwen XML", () => {
    expect(
      parseVoiceLiveTurnOutput(
        '<tool_call>{"name":"recall_memory","arguments":{"query":"foo"}}</tool_call>',
        allowed,
      ),
    ).toBeUndefined();
    expect(
      parseVoiceLiveTurnOutput(
        "<think>plan</think>Checking.<tool_call><function=recall_memory><parameter=query>foo</parameter></function></tool_call>",
        allowed,
      ),
    ).toBeUndefined();
  });
});

describe("parseVoiceLiveTurnXmlFallback", () => {
  const allowed = new Set([
    "recall_memory",
    "list_calendar",
    "check_reminders",
    "search_messages",
    "create_room",
  ]);

  it("parses Qwen XML function/parameter blocks with and without think blocks and leading speech", () => {
    expect(
      parseVoiceLiveTurnXmlFallback(
        "<tool_call><function=recall_memory><parameter=query>pending follow-ups</parameter></function></tool_call>",
        allowed,
      ),
    ).toEqual({
      speech: "",
      tool_calls: [
        {
          name: "recall_memory",
          arguments_json: '{"query":"pending follow-ups"}',
        },
      ],
    });

    expect(
      parseVoiceLiveTurnXmlFallback(
        [
          "<think>The user asked about pending follow-ups. Call recall_memory.</think>",
          "Let me check your memory for that.",
          "<tool_call>",
          "<function=recall_memory>",
          "<parameter=query>",
          "pending follow-ups",
          "</parameter>",
          "</function>",
          "</tool_call>",
        ].join("\n"),
        allowed,
      ),
    ).toEqual({
      speech: "Let me check your memory for that.",
      tool_calls: [
        {
          name: "recall_memory",
          arguments_json: '{"query":"pending follow-ups"}',
        },
      ],
    });

    // Unclosed trailing <think> and leading orphan </think> never leak into speech.
    expect(
      parseVoiceLiveTurnXmlFallback(
        "Prefilled chain of thought.</think>\nChecking now.\n<TOOL_CALL><FUNCTION=check_reminders></FUNCTION></TOOL_CALL><think>trailing unclosed reasoning",
        allowed,
      ),
    ).toEqual({
      speech: "Checking now.",
      tool_calls: [{ name: "check_reminders", arguments_json: "{}" }],
    });
  });

  it("strips repeated orphan </think> tags before <tool_call> while preserving literal </think> inside parameter values", () => {
    expect(
      parseVoiceLiveTurnXmlFallback(
        "First thought </think> Second private thought </think> Sure, checking now. <tool_call><function=list_calendar></function></tool_call>",
        allowed,
      ),
    ).toEqual({
      speech: "Sure, checking now.",
      tool_calls: [{ name: "list_calendar", arguments_json: "{}" }],
    });

    expect(
      parseVoiceLiveTurnXmlFallback(
        "First thought </think> Second private thought </think> Sure, saving that. <tool_call><function=recall_memory><parameter=query>Check </think> and <think>literal</think> handling</parameter></function></tool_call>",
        allowed,
      ),
    ).toEqual({
      speech: "Sure, saving that.",
      tool_calls: [
        {
          name: "recall_memory",
          arguments_json:
            '{"query":"Check </think> and <think>literal</think> handling"}',
        },
      ],
    });
  });

  it("supports multiple tool_call blocks and schema-aware parameter typing", () => {
    const schemas = new Map<string, Readonly<Record<string, unknown>>>([
      [
        "recall_memory",
        {
          type: "object",
          properties: {
            query: { type: "string" },
          },
        },
      ],
      [
        "search_messages",
        {
          type: "object",
          properties: {
            query: { type: "string" },
            all_rooms: { type: "boolean" },
          },
        },
      ],
      [
        "create_room",
        {
          type: "object",
          properties: {
            name: { type: "string" },
            members: { type: "array", items: { type: "string" } },
          },
        },
      ],
    ]);

    const parsed = parseVoiceLiveTurnXmlFallback(
      [
        "Checking both now.",
        "<tool_call><function=recall_memory><parameter=query>1583</parameter></function></tool_call>",
        "<tool_call><function=search_messages><parameter=query>true</parameter><parameter=all_rooms>true</parameter></function></tool_call>",
        '<tool_call><function=create_room><parameter=name>Alpha</parameter><parameter=members>["Alice","Bob"]</parameter></function></tool_call>',
      ].join("\n"),
      allowed,
      schemas,
    );
    expect(parsed).toEqual({
      speech: "Checking both now.",
      tool_calls: [
        { name: "recall_memory", arguments_json: '{"query":"1583"}' },
        {
          name: "search_messages",
          arguments_json: '{"query":"true","all_rooms":true}',
        },
        {
          name: "create_room",
          arguments_json: '{"name":"Alpha","members":["Alice","Bob"]}',
        },
      ],
    });
  });

  it("parses JSON-inside-<tool_call> with object arguments or JSON-object string arguments", () => {
    expect(
      parseVoiceLiveTurnXmlFallback(
        '<think>Look it up.</think>Sure, checking now.\n<tool_call>{"name": "recall_memory", "arguments": {"query": "pending follow-ups"}}</tool_call>',
        allowed,
      ),
    ).toEqual({
      speech: "Sure, checking now.",
      tool_calls: [
        {
          name: "recall_memory",
          arguments_json: '{"query":"pending follow-ups"}',
        },
      ],
    });

    expect(
      parseVoiceLiveTurnXmlFallback(
        '<tool_call>{"name":"list_calendar","arguments":"{\\"range\\":\\"today\\"}"}</tool_call>',
        allowed,
      ),
    ).toEqual({
      speech: "",
      tool_calls: [
        {
          name: "list_calendar",
          arguments_json: '{"range":"today"}',
        },
      ],
    });
  });

  it("rejects unlisted tools, malformed XML, non-object arguments, and prose without tool_call", () => {
    const rejectedInputs = [
      // Plain prose or broken JSON without <tool_call> (or broken JSON containing literal <tool_call>)
      "Plain spoken reply without any tool call.",
      '{"speech":"truncated json',
      '{"speech":"Literal <tool_call><function=recall_memory><parameter=query>x</parameter></function></tool_call>',
      "<think>Thinking about <tool_call><function=recall_memory><parameter=query>x</parameter></function></tool_call></think>Just prose.",
      // Unlisted tool (single or alongside a valid one)
      "<tool_call><function=delete_everything><parameter=force>true</parameter></function></tool_call>",
      "<tool_call><function=recall_memory><parameter=query>ok</parameter></function></tool_call><tool_call><function=unknown_tool></function></tool_call>",
      '<tool_call>{"name":"unknown_tool","arguments":{}}</tool_call>',
      // Malformed XML
      "<tool_call></tool_call>",
      "<tool_call><function=recall_memory><parameter=query>unclosed</function></tool_call>",
      "<tool_call><function=recall_memory><parameter=query>ok</parameter></tool_call>",
      "<tool_call><function=recall_memory><parameter=>val</parameter></function></tool_call>",
      "<tool_call><function=recall_memory>stray text</function></tool_call>",
      "<tool_call><function=recall_memory><parameter=query>ok</parameter></function></tool_call><tool_call><function=list_calendar><parameter=range>trunc",
      "<tool_call><function=recall_memory><parameter=a>1<parameter=b>2</parameter></function></tool_call>",
      // Non-object or malformed JSON arguments
      '<tool_call>{"name":"recall_memory","arguments":[1,2]}</tool_call>',
      '<tool_call>{"name":"recall_memory","arguments":null}</tool_call>',
      '<tool_call>{"name":"recall_memory","arguments":42}</tool_call>',
      '<tool_call>{"name":"recall_memory","arguments":"not json"}</tool_call>',
      '<tool_call>{"name":"recall_memory","arguments":"[1,2]"}</tool_call>',
      '<tool_call>{"name":"recall_memory"}</tool_call>',
      "<tool_call>{bad json}</tool_call>",
    ];
    for (const raw of rejectedInputs) {
      expect(parseVoiceLiveTurnXmlFallback(raw, allowed)).toBeUndefined();
    }
    expect(
      parseVoiceLiveTurnXmlFallback(
        "<tool_call><function=recall_memory><parameter=query>foo</parameter></function></tool_call>",
        new Set(),
      ),
    ).toBeUndefined();
  });
});

describe("voice-live-llm-http", () => {
  it("enforces strict JSON Schema with allowed tool name enum and forces effort none", async () => {
    const callSpy = vi.fn().mockResolvedValue({
      model: "gpt-5-mini",
      output: {
        speech: "Checking your calendar now.",
        tool_calls: [
          {
            name: "list_calendar",
            arguments_json: '{"range":"today"}',
          },
        ],
      },
    });
    const app = createApp({
      call: callSpy,
      text: vi.fn(),
    } as unknown as ModelCall);

    const response = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        agent_actor_id: "agent_1",
        turn_key: "turn_1",
        session_key: "voice-live:vs_1",
        instructions: "Be warm and brief.",
        input: "What is on my calendar today?",
        tools: [
          {
            name: "list_calendar",
            description: "List calendar events",
            parameters: { type: "object", properties: {} },
          },
          {
            name: "recall_memory",
            description: "Recall memory",
            parameters: { type: "object", properties: {} },
          },
        ],
      }),
    });

    expect(response.status).toBe(200);
    expect(response.headers.get("content-type")).toContain("text/event-stream");
    const body = await response.text();
    expect(body).toContain("event: delta");
    expect(body).toContain("Checking your calendar now.");
    expect(body).toContain("event: tool_calls");
    expect(body).toContain("list_calendar");
    expect(body).toContain("event: done");
    expect(body).toContain('"effort":"none"');

    expect(callSpy).toHaveBeenCalledTimes(1);
    const args = callSpy.mock.calls[0]?.[0];
    expect(args.kind).toBe("voice_live");
    expect(args.effort).toBe("none");
    expect(args.anotherMe).toEqual({
      tenantId: "tenant_1",
      agentActorId: "agent_1",
    });
    expect(args.sessionKey).toBe("voice-live:vs_1");
    expect(args.outputSchema).toEqual(
      buildVoiceLiveTurnOutputSchema(["list_calendar", "recall_memory"]),
    );
    const toolCallsSchema = (
      args.outputSchema.properties as {
        readonly tool_calls: {
          readonly items: {
            readonly properties: { readonly name: { readonly enum: string[] } };
          };
        };
      }
    ).tool_calls;
    expect(toolCallsSchema.items.properties.name.enum).toEqual([
      "list_calendar",
      "recall_memory",
    ]);
  });

  it("streams structured speech deltas before modelCall.call settles without duplicating speech", async () => {
    let releaseCall!: () => void;
    const gate = new Promise<void>((resolve) => {
      releaseCall = resolve;
    });
    const callSpy = vi.fn().mockImplementation(async (req) => {
      req.onDelta?.('{"speech":"First clause, ');
      req.onDelta?.(
        'second clause.","tool_calls":[{"name":"ping","arguments_json":"{}"}]}',
      );
      await gate;
      return {
        model: "gpt-5-mini",
        statefulSession: true,
        output: {
          speech: "First clause, second clause.",
          tool_calls: [{ name: "ping", arguments_json: "{}" }],
        },
      };
    });
    const app = createApp({
      call: callSpy,
      text: vi.fn(),
    } as unknown as ModelCall);

    const response = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        turn_key: "turn_stream_1",
        instructions: "Be brief.",
        input: "Ping it.",
        tools: [
          {
            name: "ping",
            description: "Ping",
            parameters: { type: "object", properties: {} },
          },
        ],
      }),
    });

    const reader = response.body!.getReader();
    const decoder = new TextDecoder();
    let seenBeforeFinish = "";
    while (!seenBeforeFinish.includes("second clause.")) {
      const chunk = await reader.read();
      expect(chunk.done).toBe(false);
      seenBeforeFinish += decoder.decode(chunk.value, { stream: true });
    }
    expect(seenBeforeFinish).toContain('{"text":"First clause, "}');
    expect(seenBeforeFinish).toContain('{"text":"second clause."}');
    expect(seenBeforeFinish).not.toContain("event: done");

    releaseCall();
    let rest = "";
    while (true) {
      const chunk = await reader.read();
      if (chunk.done) break;
      rest += decoder.decode(chunk.value, { stream: true });
    }
    const full = seenBeforeFinish + rest;
    const deltaMatches = [
      ...full.matchAll(/event: delta\ndata: (.+)\n\n/g),
    ].map((match) => (JSON.parse(match[1]!) as { text: string }).text);
    expect(deltaMatches.join("")).toBe("First clause, second clause.");
    expect(full).toContain("event: tool_calls");
    expect(full).toContain("event: done");
    expect(full).toContain('"stateful_session":true');
  });

  it("emits event: error (never done with forged empty tool_calls and never retries) when JSON is truncated after streamed speech", async () => {
    const rawTruncated =
      '{"speech":"Let me check that for you.","tool_calls":[{"name":"list_calendar","arguments_json":"{\\"range\\":';
    const callSpy = vi.fn().mockImplementation(async (req) => {
      req.onDelta?.(rawTruncated);
      throw new ModelCallError("invalid_output", "truncated json", {
        output: rawTruncated,
        model: "localmodels-byok/inkling-2-mini",
        statefulSession: true,
        sessionInstanceId: "inst-trunc-1",
      });
    });
    const app = createApp({
      call: callSpy,
      text: vi.fn(),
    } as unknown as ModelCall);

    const response = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        session_key: "voice-live:vs_trunc",
        turn_key: "turn_truncated",
        instructions: "Be brief.",
        input: "Check my calendar.",
        tools: [
          {
            name: "list_calendar",
            description: "List calendar",
            parameters: { type: "object", properties: {} },
          },
        ],
      }),
    });

    const body = await response.text();
    expect(body).toContain("Let me check that for you.");
    expect(body).toContain("event: error");
    expect(body).toContain('"code":"invalid_output"');
    expect(body).not.toContain("event: done");
    expect(callSpy).toHaveBeenCalledTimes(1);
  });

  it("runs format retry stateless without sessionKey or expectedSessionInstanceId even when attempt 1 was stateful", async () => {
    const callSpy = vi
      .fn()
      .mockRejectedValueOnce(
        new ModelCallError("invalid_output", "empty object", {
          output: "{}",
          model: "localmodels-byok/inkling-2-mini",
          statefulSession: true,
          sessionInstanceId: "inst-corrupted-1",
        }),
      )
      .mockResolvedValueOnce({
        model: "localmodels-byok/inkling-2-mini",
        statefulSession: false,
        output: {
          speech: "Got it, I can help with that.",
          tool_calls: [],
        },
      });
    const app = createApp({
      call: callSpy,
      text: vi.fn(),
    } as unknown as ModelCall);

    const response = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        turn_key: "turn_retry_stateless",
        session_key: "voice-live:vs_retry",
        instructions: "Be brief.",
        input: "Help me.",
        tools: [
          {
            name: "recall_memory",
            description: "Recall memory",
            parameters: { type: "object", properties: {} },
          },
        ],
      }),
    });

    const body = await response.text();
    expect(body).not.toContain("event: error");
    expect(body).toContain("Got it, I can help with that.");
    expect(body).toContain("event: done");
    expect(body).toContain('"stateful_session":false');
    expect(callSpy).toHaveBeenCalledTimes(2);
    expect(callSpy.mock.calls[1]?.[0]?.key).toBe("turn_retry_stateless:retry1");
    expect(callSpy.mock.calls[1]?.[0]?.sessionKey).toBeUndefined();
    expect(
      callSpy.mock.calls[1]?.[0]?.expectedSessionInstanceId,
    ).toBeUndefined();
    expect(callSpy.mock.calls[1]?.[0]?.input).toContain(
      "## Required Format Correction",
    );
  });

  it("emits session_stale instead of reusing a corrupted stateful session on a delta turn", async () => {
    const callSpy = vi.fn().mockRejectedValueOnce(
      new ModelCallError("invalid_output", "empty object", {
        output: "{}",
        model: "localmodels-byok/inkling-2-mini",
        statefulSession: true,
        sessionInstanceId: "inst-live-1",
      }),
    );
    const app = createApp({
      call: callSpy,
      text: vi.fn(),
    } as unknown as ModelCall);

    const response = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        session_key: "live-sess-1",
        expected_session_instance_id: "inst-live-1",
        turn_key: "turn_2_corrupted",
        instructions: "Be brief.",
        input: "USER: Do what we just discussed",
        tools: [
          {
            name: "recall_memory",
            description: "Recall memory",
            parameters: { type: "object", properties: {} },
          },
        ],
      }),
    });

    const body = await response.text();
    expect(callSpy).toHaveBeenCalledTimes(1);
    expect(body).toContain("event: error");
    expect(body).toContain('"code":"session_stale"');
    expect(body).not.toContain("event: done");
  });

  it("retries empty non-warmup turns statelessly (ignoring :warmup turn_key suffix) while accepting warmup: true turns", async () => {
    const callSpy = vi
      .fn()
      .mockResolvedValueOnce({
        model: "localmodels-byok/inkling-2-mini",
        statefulSession: true,
        sessionInstanceId: "inst-live-2",
        output: { speech: "", tool_calls: [] },
      })
      .mockResolvedValueOnce({
        model: "localmodels-byok/inkling-2-mini",
        statefulSession: false,
        output: { speech: "I can hear you clearly.", tool_calls: [] },
      })
      .mockResolvedValueOnce({
        model: "localmodels-byok/inkling-2-mini",
        statefulSession: true,
        sessionInstanceId: "inst-live-2",
        output: { speech: "", tool_calls: [] },
      });
    const app = createApp({
      call: callSpy,
      text: vi.fn(),
    } as unknown as ModelCall);

    // Even a turn_key ending with ":warmup" must still retry when warmup !== true.
    const turnRes = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        session_key: "live-sess-empty",
        turn_key: "vs_1:warmup",
        instructions: "Be brief.",
        input: "USER: Can you hear me?",
        tools: [
          {
            name: "recall_memory",
            description: "Recall memory",
            parameters: { type: "object", properties: {} },
          },
        ],
      }),
    });
    const turnBody = await turnRes.text();
    expect(turnBody).toContain("I can hear you clearly.");
    expect(turnBody).not.toContain("event: error");
    expect(callSpy).toHaveBeenCalledTimes(2);
    expect(callSpy.mock.calls[1]![0].key).toBe("vs_1:warmup:retry1");
    expect(callSpy.mock.calls[1]![0].sessionKey).toBeUndefined();
    expect(callSpy.mock.calls[1]![0].expectedSessionInstanceId).toBeUndefined();

    // Explicit warmup: true accepts an empty turn regardless of turn_key naming.
    const warmupRes = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        session_key: "live-sess-empty",
        turn_key: "vs_1:probe",
        warmup: true,
        instructions: "Be brief.",
        input: "## Session Readiness\nProbe",
        tools: [
          {
            name: "recall_memory",
            description: "Recall memory",
            parameters: { type: "object", properties: {} },
          },
        ],
      }),
    });
    const warmupBody = await warmupRes.text();
    expect(warmupBody).toContain("event: done");
    expect(warmupBody).not.toContain("event: error");
    expect(callSpy).toHaveBeenCalledTimes(3);

    // Non-boolean warmup is rejected with 400.
    const badWarmupRes = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        turn_key: "vs_1:bad_warmup",
        warmup: "true",
        instructions: "Be brief.",
        input: "Probe",
      }),
    });
    expect(badWarmupRes.status).toBe(400);
    expect(callSpy).toHaveBeenCalledTimes(3);
  });

  it("skips format retry when remaining timeout budget is exhausted", async () => {
    const nowSpy = vi.spyOn(Date, "now");
    let fakeNow = 10_000;
    nowSpy.mockImplementation(() => fakeNow);
    try {
      const exhaustedSpy = vi.fn().mockImplementationOnce(async () => {
        fakeNow += 5_500;
        throw new ModelCallError("invalid_output", "empty object", {
          output: "{}",
        });
      });
      const app = createApp({
        call: exhaustedSpy,
        text: vi.fn(),
      } as unknown as ModelCall);
      const res = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({
          tenant_id: "tenant_1",
          owner_actor_id: "human_1",
          turn_key: "turn_budget_exhausted",
          timeout_ms: 6_000,
          instructions: "Be brief.",
          input: "Ping it.",
          tools: [
            {
              name: "ping",
              description: "Ping",
              parameters: { type: "object", properties: {} },
            },
          ],
        }),
      });
      const body = await res.text();
      expect(exhaustedSpy).toHaveBeenCalledTimes(1);
      expect(body).toContain("event: error");
      expect(body).toContain('"code":"invalid_output"');
    } finally {
      nowSpy.mockRestore();
    }
  });

  it("streams plain text turns incrementally with sessionKey and effort none when no tools are supplied", async () => {
    const textSpy = vi.fn().mockImplementation(async (req) => {
      req.onDelta?.("It is ");
      req.onDelta?.("Friday.");
      return {
        model: "local-qwen",
        output: "It is Friday.",
      };
    });
    const app = createApp({
      call: vi.fn(),
      text: textSpy,
    } as unknown as ModelCall);

    const response = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        turn_key: "turn_2",
        session_key: "voice-live:vs_2",
        instructions: "Be brief.",
        input: "What day is it?",
      }),
    });

    expect(response.status).toBe(200);
    const body = await response.text();
    const deltaMatches = [
      ...body.matchAll(/event: delta\ndata: (.+)\n\n/g),
    ].map((match) => (JSON.parse(match[1]!) as { text: string }).text);
    expect(deltaMatches).toEqual(["It is ", "Friday."]);
    expect(body).toContain('"stateful_session":false');
    expect(textSpy).toHaveBeenCalledWith(
      expect.objectContaining({
        kind: "voice_live",
        effort: "none",
        sessionKey: "voice-live:vs_2",
        owner: { tenantId: "tenant_1", ownerActorId: "human_1" },
      }),
    );
  });

  it("rejects invalid requests and falls back to owner target when agent_actor_id is not an Another Me", async () => {
    const callSpy = vi
      .fn()
      .mockRejectedValueOnce(
        new ModelCallError(
          "owner_unresolved",
          "The Another Me is not placed on a Local Computer",
        ),
      )
      .mockResolvedValueOnce({
        model: "gpt-5-mini",
        output: { speech: "Routed via owner Computer.", tool_calls: [] },
      });
    const app = createApp({
      call: callSpy,
      text: vi.fn(),
    } as unknown as ModelCall);

    const badReq = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ tenant_id: "t1" }),
    });
    expect(badReq.status).toBe(400);

    const fallbackRes = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        agent_actor_id: "general_agent_1",
        turn_key: "turn_fallback",
        instructions: "Be brief.",
        input: "Hello",
        tools: [
          {
            name: "ping",
            description: "Ping",
            parameters: { type: "object", properties: {} },
          },
        ],
      }),
    });
    expect(fallbackRes.status).toBe(200);
    const body = await fallbackRes.text();
    expect(body).toContain("Routed via owner Computer.");
    expect(callSpy).toHaveBeenCalledTimes(2);
    expect(callSpy.mock.calls[1]?.[0]?.owner).toEqual({
      tenantId: "tenant_1",
      ownerActorId: "human_1",
    });
  });

  it("aborts modelCall when the SSE response body stream is canceled directly", async () => {
    let capturedSignal: AbortSignal | undefined;
    const callSpy = vi.fn().mockImplementation(
      (req: { readonly signal?: AbortSignal }) =>
        new Promise((_resolve, reject) => {
          capturedSignal = req.signal;
          req.signal?.addEventListener(
            "abort",
            () => reject(new Error("aborted")),
            { once: true },
          );
        }),
    );
    const app = createApp({
      call: callSpy,
      text: vi.fn(),
    } as unknown as ModelCall);

    const response = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        turn_key: "turn_cancel",
        instructions: "Be brief.",
        input: "Hello",
        tools: [
          {
            name: "recall_memory",
            description: "Recall memory",
            parameters: { type: "object", properties: {} },
          },
        ],
      }),
    });

    await vi.waitFor(() => expect(capturedSignal).toBeDefined());
    expect(capturedSignal?.aborted).toBe(false);
    await response.body?.cancel();
    expect(capturedSignal?.aborted).toBe(true);
  });

  it("renders tool signatures structurally while preserving descriptions verbatim without English stripping", () => {
    const instructions = buildLiveToolInstructions("Base voice prompt.", [
      {
        name: "custom_action",
        description: "Run a custom action.",
        parameters: {
          type: "object",
          required: ["goal"],
          properties: {
            goal: { type: "string", description: "Target goal." },
            account: {
              type: "string",
              description: "Optional connected account address",
            },
            mode: {
              type: "string",
              enum: ["fast", "thorough"],
            },
          },
        },
      },
    ]);
    expect(instructions).toContain("Base voice prompt.");
    expect(instructions).toContain("## Structured Turn Response");
    expect(instructions).toContain("## Available Tools");
    expect(instructions).toContain(
      "- custom_action(account?:string, goal:string, mode?:fast|thorough): Run a custom action.",
    );
    expect(instructions).toContain(
      "  params: account: Optional connected account address; goal: Target goal.",
    );
  });

  it("emits session_stale on resident delta turn transient failure before output and retries stateless once", async () => {
    const calls: {
      key: string;
      input: string;
      sessionKey?: string;
      expectedSessionInstanceId?: string;
    }[] = [];
    const structured = vi.fn(
      async (req: {
        key: string;
        input: string;
        sessionKey?: string;
        expectedSessionInstanceId?: string;
      }) => {
        calls.push({
          key: req.key,
          input: req.input,
          sessionKey: req.sessionKey,
          expectedSessionInstanceId: req.expectedSessionInstanceId,
        });
        if (calls.length === 1 || calls.length === 2) {
          throw new ModelCallError(
            "failed",
            "Model invocation failed: Pi background call did not complete",
          );
        }
        return {
          model: "localmodels-byok/qwen4-35b-a3b-ud-q4_k_xl",
          output: {
            speech: "Let me check what's open for you today.",
            tool_calls: [],
          },
          statefulSession: false,
        };
      },
    );
    const app = createApp({
      call: structured,
      text: vi.fn(),
    } as unknown as ModelCall);

    // 1. Reused resident delta turn -> converts transient failure to session_stale so caller re-seeds.
    const deltaRes = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "actor_1",
        turn_key: "voice_session_1:turn_6",
        session_key: "voice-live:1:c1:0",
        expected_session_instance_id: "inst_1",
        instructions: "Base voice prompt.",
        input: "USER: Anything I need to finish today?",
        tools: [
          {
            name: "check_reminders",
            description: "Check reminders.",
            parameters: { type: "object", properties: {} },
          },
        ],
        timeout_ms: 30_000,
      }),
    });
    const deltaBody = await deltaRes.text();
    expect(deltaBody).toContain("event: error");
    expect(deltaBody).toContain('"code":"session_stale"');
    expect(deltaBody).not.toContain("event: done");
    expect(calls).toHaveLength(1);

    // 2. Fresh stateless/re-seeded turn -> retries once with original input (no format correction noise).
    const freshRes = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "actor_1",
        turn_key: "voice_session_1:turn_6:reseed",
        session_key: "voice-live:1:c1:1",
        instructions: "Base voice prompt.",
        input: "USER: Anything I need to finish today?",
        tools: [
          {
            name: "check_reminders",
            description: "Check reminders.",
            parameters: { type: "object", properties: {} },
          },
        ],
        timeout_ms: 30_000,
      }),
    });
    const freshBody = await freshRes.text();
    expect(freshBody).toContain("event: delta");
    expect(freshBody).toContain("Let me check what's open for you today.");
    expect(freshBody).toContain("event: done");
    expect(calls).toHaveLength(3);
    expect(calls[2]).toEqual({
      key: "voice_session_1:turn_6:reseed:retry1",
      input: "USER: Anything I need to finish today?",
      sessionKey: undefined,
      expectedSessionInstanceId: undefined,
    });
  });

  it("ignores non-json code fence headers in StreamingJsonStringFieldExtractor so retry stays allowed", async () => {
    const { StreamingJsonStringFieldExtractor } =
      await import("../../src/agent/executor/http/voice-live-llm-recovery.js");

    const markdownExtractor = new StreamingJsonStringFieldExtractor("speech");
    expect(
      markdownExtractor.push('```markdown\n{"speech":"Should not leak"}\n```'),
    ).toBe("");

    const jsonExtractor = new StreamingJsonStringFieldExtractor("speech");
    expect(jsonExtractor.push('```json \r\n{"speech":"Hello"}\n```')).toBe(
      "Hello",
    );

    const bareExtractor = new StreamingJsonStringFieldExtractor("speech");
    expect(bareExtractor.push('```\n{"speech":"Bare fence"}\n```')).toBe(
      "Bare fence",
    );
  });

  it("does not retry or emit session_stale for warmup or daemon-canceled failures", async () => {
    let calls = 0;
    const failFn = vi.fn(async (request: { key: string }) => {
      calls += 1;
      if (request.key.includes("canceled")) {
        throw new ModelCallError("failed", "Runner cancelled model invoke", {
          canceled: true,
        });
      }
      throw new ModelCallError("failed", "Warmup process failed");
    });
    const modelCall = {
      call: failFn,
      text: failFn,
    };
    const app = createApp(modelCall as unknown as ModelCall);

    const warmupRes = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "actor_1",
        turn_key: "voice_session_1:warmup",
        session_key: "voice-live:1:c1:1",
        warmup: true,
        instructions: "Base voice prompt.",
        input: "Warmup ping.",
        tools: [
          {
            name: "check_reminders",
            description: "Check reminders.",
            parameters: { type: "object", properties: {} },
          },
        ],
        timeout_ms: 30_000,
      }),
    });
    const warmupBody = await warmupRes.text();
    expect(warmupBody).toContain("event: error");
    expect(warmupBody).toContain('"code":"failed"');
    expect(calls).toBe(1);

    const canceledRes = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "actor_1",
        turn_key: "voice_session_1:canceled_turn",
        session_key: "voice-live:1:c1:1",
        expected_session_instance_id: "sess_live_1",
        instructions: "Base voice prompt.",
        input: "USER: Hello",
        tools: [],
        timeout_ms: 30_000,
      }),
    });
    const canceledBody = await canceledRes.text();
    expect(canceledBody).toContain("event: error");
    expect(canceledBody).toContain('"code":"failed"');
    expect(canceledBody).not.toContain("session_stale");
    expect(calls).toBe(2);
  });

  it("recovers Qwen XML tool calls on invalid_output, emits speech and tool_calls, and forces stateful_session false to rotate the resident thread", async () => {
    const rawXml = [
      "<think>User wants pending follow-ups.</think>",
      "Let me look up your pending follow-ups.",
      "<tool_call>",
      "<function=recall_memory>",
      "<parameter=query>pending follow-ups</parameter>",
      "</function>",
      "</tool_call>",
    ].join("\n");
    const callSpy = vi.fn().mockRejectedValueOnce(
      new ModelCallError("invalid_output", "Model output was not JSON", {
        output: rawXml,
        model: "localmodels-byok/qwen3-old-engine",
        statefulSession: true,
        sessionInstanceId: "inst-xml-rotate-1",
      }),
    );
    const logEvent = vi.fn();
    const app = createApp(
      {
        call: callSpy,
        text: vi.fn(),
      } as unknown as ModelCall,
      logEvent,
    );

    const response = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        session_key: "voice-live:vs_xml_1",
        expected_session_instance_id: "inst-xml-rotate-1",
        turn_key: "turn_xml_fallback",
        instructions: "Be warm and brief.",
        input: "USER: Any pending follow-ups?",
        tools: [
          {
            name: "recall_memory",
            description: "Recall memory",
            parameters: {
              type: "object",
              required: ["query"],
              properties: {
                query: { type: "string" },
              },
            },
          },
        ],
      }),
    });

    expect(response.status).toBe(200);
    const body = await response.text();
    expect(callSpy).toHaveBeenCalledTimes(1);
    expect(body).not.toContain("event: error");
    expect(body).not.toContain("<think>");
    expect(body).not.toContain("<tool_call>");
    expect(body).toContain("event: delta");
    expect(body).toContain("Let me look up your pending follow-ups.");
    expect(body).toContain("event: tool_calls");
    expect(body).toContain('"name":"recall_memory"');
    expect(body).toContain('\\"query\\":\\"pending follow-ups\\"');
    expect(body).toContain("event: done");
    expect(body).toContain('"stateful_session":false');
    expect(body).not.toContain("session_instance_id");
    expect(logEvent).toHaveBeenCalledWith(
      "warn",
      "voice_live.xml_tool_call_fallback",
      expect.objectContaining({
        turn_key: "turn_xml_fallback",
        model: "localmodels-byok/qwen3-old-engine",
        tool_count: 1,
        tool_names: ["recall_memory"],
        has_speech: true,
        had_stateful_session: true,
      }),
    );
  });

  it("recovers streamed JSON-inside-<tool_call> even when unfence stripped outer markup from error.output", async () => {
    const callSpy = vi.fn().mockImplementationOnce(async (req) => {
      req.onDelta?.("Checking now.\n");
      req.onDelta?.(
        '<tool_call>{"name":"recall_memory","arguments":{"query":"roadmap"}}</tool_call>',
      );
      // Simulates runtime-model-call unfence() extracting the inner JSON object.
      throw new ModelCallError("invalid_output", "schema mismatch", {
        output: '{"name":"recall_memory","arguments":{"query":"roadmap"}}',
        model: "localmodels-byok/qwen3-old-engine",
        statefulSession: true,
        sessionInstanceId: "inst-xml-stream-1",
      });
    });
    const app = createApp({
      call: callSpy,
      text: vi.fn(),
    } as unknown as ModelCall);

    const response = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        turn_key: "turn_xml_streamed",
        instructions: "Be brief.",
        input: "USER: Check the roadmap.",
        tools: [
          {
            name: "recall_memory",
            description: "Recall memory",
            parameters: {
              type: "object",
              properties: { query: { type: "string" } },
            },
          },
        ],
      }),
    });

    const body = await response.text();
    expect(callSpy).toHaveBeenCalledTimes(1);
    expect(body).not.toContain("event: error");
    expect(body).toContain("Checking now.");
    expect(body).toContain("event: tool_calls");
    expect(body).toContain('"name":"recall_memory"');
    expect(body).toContain('"stateful_session":false');
    expect(body).not.toContain("session_instance_id");
  });

  it("recovers non-streaming <tool_call> via error.rawOutput when unfence stripped error.output and onDelta never fired", async () => {
    const callSpy = vi
      .fn()
      .mockRejectedValueOnce(
        new ModelCallError("invalid_output", "schema mismatch", {
          output: '{"name":"recall_memory","arguments":{"query":"roadmap"}}',
          rawOutput:
            'Checking now.\n<tool_call>{"name":"recall_memory","arguments":{"query":"roadmap"}}</tool_call>',
          model: "localmodels-byok/qwen3-old-engine",
          statefulSession: true,
          sessionInstanceId: "inst-xml-nonstream-1",
        }),
      )
      .mockRejectedValueOnce(
        new ModelCallError("invalid_output", "schema mismatch", {
          output: '["Alice","Bob"]',
          rawOutput:
            'Creating that room.\n<tool_call><function=create_room><parameter=name>Alpha</parameter><parameter=members>["Alice","Bob"]</parameter></function></tool_call>',
          model: "localmodels-byok/qwen3-old-engine",
          statefulSession: true,
          sessionInstanceId: "inst-xml-nonstream-2",
        }),
      );
    const app = createApp({
      call: callSpy,
      text: vi.fn(),
    } as unknown as ModelCall);

    const jsonCallRes = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        turn_key: "turn_xml_nonstream_json",
        instructions: "Be brief.",
        input: "USER: Check the roadmap.",
        tools: [
          {
            name: "recall_memory",
            description: "Recall memory",
            parameters: {
              type: "object",
              properties: { query: { type: "string" } },
            },
          },
        ],
      }),
    });

    const jsonCallBody = await jsonCallRes.text();
    expect(jsonCallBody).not.toContain("event: error");
    expect(jsonCallBody).toContain("Checking now.");
    expect(jsonCallBody).toContain("event: tool_calls");
    expect(jsonCallBody).toContain('"name":"recall_memory"');
    expect(jsonCallBody).toContain('\\"query\\":\\"roadmap\\"');
    expect(jsonCallBody).toContain('"stateful_session":false');
    expect(jsonCallBody).not.toContain("session_instance_id");

    const xmlArrayRes = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        turn_key: "turn_xml_nonstream_array",
        instructions: "Be brief.",
        input: "USER: Create room Alpha with Alice and Bob.",
        tools: [
          {
            name: "create_room",
            description: "Create room",
            parameters: {
              type: "object",
              properties: {
                name: { type: "string" },
                members: { type: "array", items: { type: "string" } },
              },
            },
          },
        ],
      }),
    });

    const xmlArrayBody = await xmlArrayRes.text();
    expect(callSpy).toHaveBeenCalledTimes(2);
    expect(xmlArrayBody).not.toContain("event: error");
    expect(xmlArrayBody).toContain("Creating that room.");
    expect(xmlArrayBody).toContain("event: tool_calls");
    expect(xmlArrayBody).toContain('"name":"create_room"');
    expect(xmlArrayBody).toContain(
      '\\"name\\":\\"Alpha\\",\\"members\\":[\\"Alice\\",\\"Bob\\"]',
    );
    expect(xmlArrayBody).toContain('"stateful_session":false');
    expect(xmlArrayBody).not.toContain("session_instance_id");
  });

  it("does not accept XML tool_call fallback on warmup turns", async () => {
    const callSpy = vi.fn().mockRejectedValueOnce(
      new ModelCallError("invalid_output", "Model output was not JSON", {
        output:
          "<tool_call><function=recall_memory><parameter=query>probe</parameter></function></tool_call>",
        model: "localmodels-byok/qwen3-old-engine",
        statefulSession: true,
        sessionInstanceId: "inst-warmup-xml",
      }),
    );
    const app = createApp({
      call: callSpy,
      text: vi.fn(),
    } as unknown as ModelCall);

    const response = await app.request(VOICE_LIVE_LLM_STREAM_PATH, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({
        tenant_id: "tenant_1",
        owner_actor_id: "human_1",
        turn_key: "vs_1:warmup",
        warmup: true,
        instructions: "Be brief.",
        input: "## Session Readiness\nProbe",
        tools: [
          {
            name: "recall_memory",
            description: "Recall memory",
            parameters: {
              type: "object",
              properties: { query: { type: "string" } },
            },
          },
        ],
      }),
    });

    const body = await response.text();
    expect(callSpy).toHaveBeenCalledTimes(1);
    expect(body).toContain("event: error");
    expect(body).toContain('"code":"invalid_output"');
    expect(body).not.toContain("event: tool_calls");
    expect(body).not.toContain("event: done");
  });
});
