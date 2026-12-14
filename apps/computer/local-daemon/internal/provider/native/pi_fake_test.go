package native

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The test binary doubles as a fake Pi when piFakeEnv is set. It is
// dispatched from init so the shared TestMain stays untouched.
const (
	piFakeEnv       = "NATIVE_PI_FAKE"
	piFakeRecordEnv = "PI_FAKE_RECORD"
	piFakeArgvEnv   = "PI_FAKE_ARGV"
	piFakeAuthEnv   = "PI_FAKE_AUTH_COMMANDS"
	piFakeStatusEnv = "PI_FAKE_AUTH_STATUS"
	piFakeChildEnv  = "PI_FAKE_CHILD_PID"
	piFakeLogEnv    = "PI_FAKE_COMMANDS"
	// piFakeDialogEnv names the file the review mode appends each
	// extension UI response to.
	piFakeDialogEnv = "PI_FAKE_DIALOGS"
)

func init() {
	switch mode := os.Getenv(piFakeEnv); mode {
	case "":
	case "sleep":
		time.Sleep(time.Minute)
		os.Exit(0)
	case "catalog":
		os.Exit(piFakeCatalog())
	case "invoke-clamp":
		os.Exit(piFakeInvokeClamp(os.Args[1:]))
	case "prefix-warmup", "prefix-warmup-cancel", "prefix-warmup-length", "prefix-warmup-error", "prefix-warmup-cached", "prefix-warmup-skipped", "prefix-warmup-clamp", "prefix-warmup-empty-state":
		os.Exit(piFakePrefixWarmup(mode, os.Args[1:]))
	case "resident":
		os.Exit(piResidentFake(os.Args[1:]))
	default:
		os.Exit(piFake(mode, os.Args[1:]))
	}
}

type piFakeProcess struct {
	mode       string
	sessionDir string
	sessionID  string
	thinking   string
	out        sync.Mutex
	cleared    bool
}

func (f *piFakeProcess) send(value any) {
	encoded, _ := json.Marshal(value)
	f.out.Lock()
	defer f.out.Unlock()
	_, _ = os.Stdout.Write(append(encoded, '\n'))
}

func (f *piFakeProcess) reply(id, command string, data any) {
	f.send(map[string]any{"type": "response", "id": id, "command": command, "success": true, "data": data})
}

func (f *piFakeProcess) assistantEnd(text, stopReason, errorMessage string) {
	f.assistantEndWithUsage(text, stopReason, errorMessage, 2, 3)
}

func (f *piFakeProcess) assistantEndWithUsage(text, stopReason, errorMessage string, inputTokens, outputTokens int) {
	f.assistantEndWithDetails(text, stopReason, errorMessage, inputTokens, outputTokens, nil)
}

func (f *piFakeProcess) assistantEndWithDiagnostics(text, stopReason, errorMessage string, diagnostics []any) {
	f.assistantEndWithDetails(text, stopReason, errorMessage, 2, 3, diagnostics)
}

func (f *piFakeProcess) assistantEndWithDetails(text, stopReason, errorMessage string, inputTokens, outputTokens int, diagnostics []any) {
	message := map[string]any{
		"role": "assistant", "model": "fixture/model", "stopReason": stopReason, "errorMessage": errorMessage,
		"content": []any{map[string]any{"type": "text", "text": text}},
		"usage":   map[string]any{"input": inputTokens, "output": outputTokens, "cacheRead": 0, "cacheWrite": 0, "totalTokens": inputTokens + outputTokens},
	}
	if len(diagnostics) > 0 {
		message["diagnostics"] = diagnostics
	}
	f.send(map[string]any{"type": "message_end", "message": message})
}

func (f *piFakeProcess) providerStatus(requestMaxTokens, modelMaxTokens, contextWindow int) {
	payload, _ := json.Marshal(map[string]any{
		"requestMaxTokens": requestMaxTokens,
		"modelMaxTokens":   modelMaxTokens,
		"contextWindow":    contextWindow,
	})
	f.send(map[string]any{
		"type":       "extension_ui_request",
		"id":         "status-" + piRandomHex(6),
		"method":     "setStatus",
		"statusKey":  piProviderRequestStatusKey,
		"statusText": string(payload),
	})
}

func (f *piFakeProcess) finish() {
	cwd, _ := os.Getwd()
	header, _ := json.Marshal(map[string]any{"type": "session", "id": f.sessionID, "cwd": cwd})
	_ = os.WriteFile(filepath.Join(f.sessionDir, "fixture_"+f.sessionID+".jsonl"), append(header, '\n'), 0o600)
	f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
	f.send(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "done"}})
	f.assistantEnd("done", "stop", "")
	f.send(map[string]any{"type": "agent_end"})
	f.send(map[string]any{"type": "agent_settled", "aborted": false})
}

func (f *piFakeProcess) tool(id, name string, isError bool) {
	f.send(map[string]any{"type": "tool_execution_start", "toolName": name, "toolCallId": id, "args": map[string]any{"command": "ls"}})
	f.send(map[string]any{"type": "tool_execution_end", "toolName": name, "toolCallId": id, "result": "output of " + id, "isError": isError})
}

func piFake(mode string, args []string) int {
	if len(args) >= 5 && args[0] == "auth" && args[1] == "check" && args[2] == "--model" && args[4] == "--json" {
		return piAuthCheckFake(args)
	}
	f := &piFakeProcess{mode: mode, thinking: "medium"}
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--session-dir":
			f.sessionDir = args[i+1]
		case "--session-id":
			f.sessionID = args[i+1]
		case "--thinking":
			f.thinking = args[i+1]
		}
	}
	if f.sessionDir == "" || f.sessionID == "" {
		return 21
	}
	if path := os.Getenv(piFakeArgvEnv); path != "" {
		_ = os.WriteFile(path, []byte(strings.Join(args, "\n")), 0o600)
		_ = os.WriteFile(path+".node_path", []byte(os.Getenv(piNodePathKey)), 0o600)
		_ = os.WriteFile(path+".shell_text_hook", []byte(os.Getenv(piShellTextHookEnvKey)), 0o600)
		_ = os.WriteFile(path+".git_bash_path", []byte(os.Getenv(piGitBashPathEnvKey)), 0o600)
		toolOutputMax, ok := os.LookupEnv(piToolOutputMaxCharsEnvKey)
		if !ok {
			toolOutputMax = "<unset>"
		}
		_ = os.WriteFile(path+".tool_output_max_chars", []byte(toolOutputMax), 0o600)
		for suffix, key := range map[string]string{
			".fast_stop":           piFastStopEnvKey,
			".safe_send_rewrite":   piSafeSendRewriteEnvKey,
			".zero_llm_compaction": piZeroLLMCompactionEnvKey,
		} {
			val, found := os.LookupEnv(key)
			if !found {
				val = "<unset>"
			}
			_ = os.WriteFile(path+suffix, []byte(val), 0o600)
		}
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			return 0
		}
		if err != nil {
			return 23
		}
		var command struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Message string `json:"message"`
			Level   string `json:"level"`
		}
		if json.Unmarshal(line, &command) != nil {
			return 22
		}
		if command.Type == "extension_ui_response" {
			if code := f.dialogAnswered(line); code >= 0 {
				return code
			}
			continue
		}
		if path := os.Getenv(piFakeLogEnv); path != "" {
			if log, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600); err == nil {
				entry := command.Type
				if command.Level != "" {
					entry += ":" + command.Level
				}
				_, _ = log.WriteString(entry + "\n")
				_ = log.Close()
			}
		}
		if code := f.handle(command.ID, command.Type, command.Message, command.Level); code >= 0 {
			return code
		}
	}
}

func piAuthCheckFake(args []string) int {
	if os.Getenv("PI_FAKE_AUTH_HANG") != "" {
		time.Sleep(time.Minute)
	}
	if path := os.Getenv(piFakeAuthEnv); path != "" {
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			_, _ = f.WriteString(strings.Join(args, "\n") + "\n")
			_ = f.Close()
		}
		_ = os.WriteFile(path+".child_env", []byte(os.Getenv("PI_AUTH_PREFLIGHT_MARKER")), 0o600)
	}
	switch status := os.Getenv(piFakeStatusEnv); status {
	case "", "ready":
		fmt.Println(`{"status":"ready"}`)
	case "not_ready":
		fmt.Println(`{"status":"not_ready"}`)
		return 1
	case "provider_not_found":
		fmt.Println(`{"status":"not_ready","reason":"provider_not_found"}`)
		return 1
	case "invalid":
		// Pi exits 2 for invalid, its own bad-state verdict.
		fmt.Println(`{"status":"invalid"}`)
		return 2
	case "not-json":
		fmt.Println("not json")
		return 7
	default:
		fmt.Fprintf(os.Stderr, "unexpected auth status %q\n", status)
		return 2
	}
	return 0
}

// handle returns an exit code, or -1 to keep reading.
func (f *piFakeProcess) handle(id, kind, message, level string) int {
	switch kind {
	case "get_state":
		if f.mode == "clamp-state" {
			f.reply(id, kind, map[string]any{
				"sessionId": f.sessionID,
				"model": map[string]any{
					"provider":  "localmodels",
					"id":        "Spark-X2.6-4B-Q8_0",
					"reasoning": true,
					// Realistic bifrost_models.py map: "off" is omitted, producing ["none", "low", "high"].
					"thinkingLevelMap": map[string]any{
						"minimal": nil,
						"low":     "low",
						"medium":  nil,
						"high":    "high",
					},
				},
				"thinkingLevel": f.thinking,
			})
			return -1
		}
		stateData := map[string]any{"sessionId": f.sessionID}
		providerName := "localmodels-byok"
		if rawProvider, ok := os.LookupEnv("PI_FAKE_STATE_PROVIDER"); ok {
			providerName = rawProvider
		}
		modelMeta := map[string]any{"provider": providerName, "id": "model"}
		if rawWindow := os.Getenv("PI_FAKE_CONTEXT_WINDOW"); rawWindow != "" {
			if window, err := strconv.Atoi(rawWindow); err == nil && window > 0 {
				modelMeta["contextWindow"] = window
			}
		}
		if rawMax := os.Getenv("PI_FAKE_MAX_TOKENS"); rawMax != "" {
			if maxTokens, err := strconv.Atoi(rawMax); err == nil && maxTokens > 0 {
				modelMeta["maxTokens"] = maxTokens
			}
		}
		if providerName != "" {
			stateData["model"] = modelMeta
		}
		f.reply(id, kind, stateData)
		switch f.mode {
		case "pressure":
			noise := map[string]any{"type": "noise", "pad": strings.Repeat("x", 38)}
			for range 8000 {
				f.send(noise)
			}
		case "blocked":
			time.Sleep(time.Minute)
			return 0
		}
	case "set_thinking_level":
		f.thinking = level
		f.reply(id, kind, nil)
	case "prompt":
		if path := os.Getenv(piFakeRecordEnv); path != "" {
			_ = os.WriteFile(path, []byte(message), 0o600)
		}
		if f.mode == "handled" {
			f.reply(id, kind, map[string]any{"disposition": "handled"})
			return -1
		}
		f.reply(id, kind, map[string]any{"disposition": "started"})
		if f.mode == "exit-early" {
			return 0
		}
		f.send(map[string]any{"type": "agent_start"})
		return f.act()
	case "steer":
		if f.mode == "steer-race" {
			f.send(map[string]any{"type": "agent_end"})
		}
		f.reply(id, kind, map[string]any{"disposition": "queued"})
		if f.mode == "steer" {
			// Pi shows a steered message as a user message before the next reply.
			user := map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": message}}}
			f.send(map[string]any{"type": "message_start", "message": user})
			f.send(map[string]any{"type": "message_end", "message": user})
		}
		f.finish()
	case "clear_queue":
		f.cleared = true
		if f.mode == "exit-during-clear" {
			return 0
		}
		if f.mode == "abort-during-clear" {
			f.assistantEnd("", "aborted", "Request was aborted")
			f.send(map[string]any{"type": "agent_settled", "aborted": true})
		}
		f.reply(id, kind, nil)
	case "abort":
		if !f.cleared {
			return 24
		}
		if f.mode == "slow-abort" {
			// Keep reading until the Daemon closes stdin during cleanup.
			return -1
		}
		if f.mode == "length-compact-cancel" || f.mode == "overflow-compact-cancel" {
			f.send(map[string]any{"type": "compaction_end", "reason": "overflow", "result": nil, "aborted": true, "willRetry": false})
			f.send(map[string]any{"type": "agent_settled", "aborted": true})
			f.reply(id, kind, nil)
			return -1
		}
		if f.mode == "complete-on-abort" {
			f.finish()
			f.reply(id, kind, nil)
			return -1
		}
		f.assistantEnd("", "aborted", "Request was aborted")
		if f.mode == "missing-settle" {
			return -1
		}
		if f.mode == "slow-settle" || f.mode == "slow-settle-compaction-failure" || f.mode == "slow-idle-settle" {
			time.Sleep(500 * time.Millisecond)
		}
		// Pi also accepts abort on an idle session. Its settle identifies
		// whether the command interrupted the active turn.
		f.send(map[string]any{"type": "agent_settled", "aborted": f.mode != "abort-after-settle" && f.mode != "slow-idle-settle"})
		if f.mode == "abort-rejected" {
			f.send(map[string]any{"type": "response", "command": kind, "id": id, "success": false, "error": "turn already ended"})
			return -1
		}
		f.reply(id, kind, nil)
	default:
		return 25
	}
	return -1
}

func (f *piFakeProcess) act() int {
	switch f.mode {
	case "steer", "steer-race", "steer-unconsumed", "complete-on-abort", "abort-during-clear", "abort-rejected",
		"abort-after-settle", "exit-during-clear", "slow-abort", "slow-settle", "slow-idle-settle", "missing-settle":
	case "slow-settle-compaction-failure":
		f.send(map[string]any{
			"type":       "extension_ui_request",
			"id":         "status-" + piRandomHex(6),
			"method":     "setStatus",
			"statusKey":  piCompactionFailureStatusKey,
			"statusText": `{"code":"context_too_long","status":"unexecutable","reason":"threshold","abortRequested":true,"detail":"Compaction input too large"}`,
		})
	case "model-aborted", "model-aborted-exit", "model-aborted-hold", "model-aborted-crash":
		f.assistantEnd("", "aborted", "Request was aborted")
		if f.mode == "model-aborted-crash" {
			return 23
		}
		if f.mode == "model-aborted-exit" {
			return 0
		}
		if f.mode != "model-aborted-hold" {
			f.send(map[string]any{"type": "agent_settled", "aborted": false})
		}
	case "model-error":
		f.assistantEnd("", "error", "Request was aborted")
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "model-error-diagnostics":
		f.assistantEndWithDiagnostics("", "error", "Quota exceeded", []any{
			map[string]any{
				"type":    "provider_error",
				"error":   map[string]any{"code": "RESOURCE_EXHAUSTED"},
				"details": map[string]any{"status": 429},
			},
		})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "model-error-diagnostics-crash":
		f.assistantEndWithDiagnostics("", "error", "Upstream unavailable", []any{
			map[string]any{
				"type":    "provider_error",
				"error":   map[string]any{"code": "UNAVAILABLE"},
				"details": map[string]any{"httpStatusCode": 503},
			},
		})
		return 23
	case "api-error-llama-numeric":
		f.assistantEnd("", "error", `400: {"type":"exceed_context_size_error","code":400,"message":"request exceeds context"}`)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "api-error-auth":
		f.assistantEnd("", "error", `{"error":{"code":"invalid_api_key","message":"bad key"}}`)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "api-error-rate-limit":
		f.assistantEnd("", "error", `{"error":{"code":"rate_limit_exceeded","message":"too many requests"}}`)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "api-error-anthropic-rate-limit":
		f.assistantEnd("", "error", `{"type":"error","error":{"type":"rate_limit_error","message":"per-minute rate limit"}}`)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "api-error-model-not-found":
		f.assistantEnd("", "error", `{"error":{"code":"model_not_found","message":"unknown model"}}`)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "api-error-service":
		f.assistantEnd("", "error", `{"error":{"type":"overloaded_error","message":"overloaded"}}`)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "api-error-bodyless-429":
		f.assistantEnd("", "error", "429 status code (no body)")
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "api-error-429-insufficient-quota":
		f.assistantEnd("", "error", `429: {"code":"insufficient_quota","message":"quota exceeded"}`)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "compaction-overflow":
		f.assistantEnd("", "error", `400 {"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`)
		f.send(map[string]any{"type": "compaction_start", "reason": "overflow"})
		f.send(map[string]any{"type": "compaction_end", "reason": "overflow", "result": nil, "aborted": false, "willRetry": false, "errorMessage": "compaction failed"})
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "compaction-overflow-after-stop":
		cwd, _ := os.Getwd()
		header, _ := json.Marshal(map[string]any{"type": "session", "id": f.sessionID, "cwd": cwd})
		_ = os.WriteFile(filepath.Join(f.sessionDir, "fixture_"+f.sessionID+".jsonl"), append(header, '\n'), 0o600)
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.send(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "done"}})
		f.assistantEnd("done", "stop", "")
		f.send(map[string]any{"type": "compaction_start", "reason": "overflow"})
		f.send(map[string]any{"type": "compaction_end", "reason": "overflow", "result": nil, "aborted": false, "willRetry": false, "errorMessage": "compaction failed"})
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "compaction-overflow-structured-after-stop":
		cwd, _ := os.Getwd()
		header, _ := json.Marshal(map[string]any{"type": "session", "id": f.sessionID, "cwd": cwd})
		_ = os.WriteFile(filepath.Join(f.sessionDir, "fixture_"+f.sessionID+".jsonl"), append(header, '\n'), 0o600)
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.send(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "done"}})
		f.assistantEnd("done", "stop", "")
		f.send(map[string]any{"type": "compaction_start", "reason": "overflow"})
		f.send(map[string]any{"type": "compaction_end", "reason": "overflow", "result": nil, "aborted": false, "willRetry": false, "errorMessage": `{"error":{"code":"context_length_exceeded","message":"too long"}}`})
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "length-context-clamped":
		f.providerStatus(1, 8192, 16384)
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.assistantEndWithUsage("", "length", "", 13000, 1)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "length-unclamped-output-cap":
		f.providerStatus(4096, 4096, 16384)
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.assistantEndWithUsage("", "length", "", 1000, 4096)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "length-clamped-no-leak":
		f.providerStatus(1, 8192, 16384)
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.assistantEndWithUsage("", "toolUse", "", 13000, 1)
		f.tool("call_read", "read", false)
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.assistantEndWithUsage("", "length", "", 1000, 4096)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "length-overflow":
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.assistantEndWithUsage("partial", "length", "", 16000, 400)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "length-max-tokens":
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.assistantEndWithUsage("partial", "length", "", 1000, 4096)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "length-near-window":
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.assistantEndWithUsage("partial", "length", "", 12200, 4096)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "length-output-cap-at-window":
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.assistantEndWithUsage("partial", "length", "", 12288, 4096)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "length-window-below-max":
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.assistantEndWithUsage("partial", "length", "", 12000, 4384)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "length-zero-output-overflow":
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.assistantEndWithUsage("", "length", "", 16300, 0)
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "length-compact-cancel", "length-timeout":
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.assistantEndWithUsage("", "length", "", 16000, 400)
		f.send(map[string]any{"type": "compaction_start", "reason": "overflow"})
	case "overflow-compact-cancel", "overflow-timeout":
		f.assistantEnd("", "error", `{"error":{"code":"context_length_exceeded","message":"too long"}}`)
		f.send(map[string]any{"type": "compaction_start", "reason": "overflow"})
	case "compaction-retry-success":
		f.assistantEnd("", "error", `400 {"type":"exceed_context_size_error","code":400,"message":"too long"}`)
		f.send(map[string]any{"type": "compaction_start", "reason": "overflow"})
		f.send(map[string]any{"type": "compaction_end", "reason": "overflow", "result": map[string]any{"summary": "compacted"}, "aborted": false, "willRetry": true})
		f.finish()
	case "length-thinking":
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.send(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "thinking_start"}})
		f.send(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "thinking_delta", "delta": "thinking..."}})
		f.send(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "thinking_end", "content": "thinking..."}})
		f.send(map[string]any{"type": "message_end", "message": map[string]any{
			"role": "assistant", "model": "fixture/model", "stopReason": "length",
			"content": []any{map[string]any{"type": "thinking", "thinking": "thinking..."}},
			"usage":   map[string]any{"input": 8000, "output": 16, "cacheRead": 0, "cacheWrite": 0, "totalTokens": 8016},
		}})
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "length-after-tool":
		f.tool("call_read", "read", false)
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.send(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "partial"}})
		f.assistantEnd("partial", "length", "")
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	case "retry":
		f.assistantEnd("", "error", "retryable")
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "auto_retry_start"})
		f.send(map[string]any{"type": "agent_start"})
		f.send(map[string]any{"type": "auto_retry_end", "success": true})
		f.finish()
	case "cancel":
		program, _ := os.Executable()
		child := exec.Command(program)
		child.Env = []string{piFakeEnv + "=sleep"}
		if err := child.Start(); err != nil {
			return 26
		}
		_ = os.WriteFile(os.Getenv(piFakeChildEnv), []byte(fmt.Sprintf("%d\n", child.Process.Pid)), 0o600)
	case "tool-failure":
		f.tool("call_bash", "bash", true)
		f.finish()
	case "requests":
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.send(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "thinking_delta", "delta": "plan"}})
		f.send(map[string]any{"type": "message_end", "message": map[string]any{
			"role": "assistant", "model": "fixture/model", "stopReason": "toolUse",
			"content": []any{map[string]any{"type": "toolCall", "id": "call_ls", "name": "bash"}},
			"usage":   map[string]any{"input": 4, "output": 1, "cacheRead": 0, "cacheWrite": 0, "totalTokens": 5},
		}})
		f.tool("call_ls", "bash", false)
		f.finish()
	case "review":
		// Another extension's dialog first: the Daemon cancels it.
		f.send(map[string]any{"type": "extension_ui_request", "id": "ui-other", "method": "confirm", "title": "Clear session?", "message": "x"})
		f.send(map[string]any{"type": "extension_ui_request", "id": "ui-notify", "method": "notify", "message": "x"})
		call, _ := json.Marshal(map[string]any{"toolName": "bash", "input": map[string]any{"command": "git push"}})
		f.send(map[string]any{"type": "extension_ui_request", "id": "ui-review", "method": "input", "title": piReviewDialog, "placeholder": string(call)})
	case "composite":
		f.tool("call_shared|fc_first", "read", false)
		f.tool("call_shared|fc_second", "read", false)
		f.finish()
	case "clamp-state":
		if f.thinking != "off" && f.thinking != "low" && f.thinking != "high" {
			f.assistantEnd("", "error", "Unexpected reasoning effort "+f.thinking)
			f.send(map[string]any{"type": "agent_end"})
			f.send(map[string]any{"type": "agent_settled", "aborted": false})
			return -1
		}
		cwd, _ := os.Getwd()
		header, _ := json.Marshal(map[string]any{"type": "session", "id": f.sessionID, "cwd": cwd})
		_ = os.WriteFile(filepath.Join(f.sessionDir, "fixture_"+f.sessionID+".jsonl"), append(header, '\n'), 0o600)
		f.send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
		f.assistantEnd("effort:"+f.thinking, "stop", "")
		f.send(map[string]any{"type": "agent_end"})
		f.send(map[string]any{"type": "agent_settled", "aborted": false})
	default:
		f.finish()
	}
	return -1
}

// dialogAnswered records one extension UI response and finishes the turn
// once the review is answered. It returns an exit code, or -1.
func (f *piFakeProcess) dialogAnswered(line []byte) int {
	if path := os.Getenv(piFakeDialogEnv); path != "" {
		if log, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600); err == nil {
			_, _ = log.Write(line)
			_ = log.Close()
		}
	}
	var answer struct{ ID string }
	if json.Unmarshal(line, &answer) != nil {
		return 22
	}
	if answer.ID == "ui-review" {
		f.finish()
	}
	return -1
}

// piFakeCatalog answers each catalog request with an unrelated rejected
// reply first, then the real one.
func piFakeCatalog() int {
	reader := bufio.NewScanner(os.Stdin)
	for reader.Scan() {
		var request struct{ ID, Type string }
		if json.Unmarshal(reader.Bytes(), &request) != nil {
			return 22
		}
		fmt.Printf(`{"type":"response","id":"unrelated-%s","command":%q,"success":false,"error":"no"}`+"\n", request.ID, request.Type)
		fmt.Println(`{"type":"noise"}`)
		switch request.ID {
		case "linger-state":
			fmt.Println(`{"type":"response","id":"linger-state","command":"get_state","success":true,"data":{"model":{"provider":"localmodels-byok","id":"reasoner"},"thinkingLevel":"high"}}`)
		case "linger-models":
			fmt.Println(`{"type":"response","id":"linger-models","command":"get_available_models","success":true,"data":{"models":[` +
				`{"provider":"anthropic","id":"claude-sonnet-4-5","reasoning":true},` +
				`{"provider":"openai","id":"gpt-5","reasoning":true},` +
				`{"provider":"localmodels-byok","id":"reasoner","reasoning":true,"thinkingLevelMap":{"minimal":null,"max":"maximum"}},` +
				`{"provider":" localmodels-byok ","id":"fast","reasoning":false},` +
				`{"provider":"localmodels-byok","id":"reasoner","reasoning":false},` +
				`{"provider":"","id":"orphan","reasoning":true}]}}`)
		default:
			return 25
		}
	}
	return 0
}

// piFakeInvokeClamp emulates one-shot InvokePiModel RPC mode with a model
// whose thinkingLevelMap restricts reasoning to ["low", "high"].
func piFakeInvokeClamp(args []string) int {
	if path := os.Getenv(piFakeArgvEnv); path != "" {
		_ = os.WriteFile(path, []byte(strings.Join(args, "\n")), 0o600)
		_ = os.WriteFile(path+".node_path", []byte(os.Getenv(piNodePathKey)), 0o600)
	}
	thinking := "medium"
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--thinking" {
			thinking = args[i+1]
		}
	}
	send := func(value any) {
		encoded, _ := json.Marshal(value)
		_, _ = os.Stdout.Write(append(encoded, '\n'))
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			return 0
		}
		if err != nil {
			return 23
		}
		var command struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Message string `json:"message"`
			Level   string `json:"level"`
		}
		if json.Unmarshal(line, &command) != nil {
			return 22
		}
		if path := os.Getenv(piFakeLogEnv); path != "" {
			if log, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600); err == nil {
				entry := command.Type
				if command.Level != "" {
					entry += ":" + command.Level
				}
				_, _ = log.WriteString(entry + "\n")
				_ = log.Close()
			}
		}
		switch command.Type {
		case "get_state":
			thinkingMap := map[string]any{
				"minimal": nil,
				"low":     "low",
				"medium":  nil,
				"high":    "high",
			}
			if os.Getenv("PI_FAKE_DISABLE_OFF") == "1" {
				thinkingMap["off"] = nil
			}
			modelData := map[string]any{
				"provider":         "localmodels",
				"id":               "Spark-X2.6-4B-Q8_0",
				"reasoning":        true,
				"thinkingLevelMap": thinkingMap,
			}
			if rawWindow := os.Getenv("PI_FAKE_CONTEXT_WINDOW"); rawWindow != "" {
				if window, err := strconv.Atoi(rawWindow); err == nil && window > 0 {
					modelData["contextWindow"] = window
				}
			}
			if rawMax := os.Getenv("PI_FAKE_MAX_TOKENS"); rawMax != "" {
				if maxTokens, err := strconv.Atoi(rawMax); err == nil && maxTokens > 0 {
					modelData["maxTokens"] = maxTokens
				}
			}
			send(map[string]any{
				"type": "response", "id": command.ID, "command": "get_state", "success": true,
				"data": map[string]any{
					"model":         modelData,
					"thinkingLevel": thinking,
				},
			})
		case "set_thinking_level":
			thinking = command.Level
			send(map[string]any{"type": "response", "id": command.ID, "command": "set_thinking_level", "success": true})
		case "prompt":
			if command.Message == "length" || command.Message == "length-max-tokens" || command.Message == "length-overflow" ||
				command.Message == "length-near-window" || command.Message == "length-output-cap-at-window" ||
				command.Message == "length-window-below-max" || command.Message == "length-zero-output-overflow" {
				inputTokens, outputTokens := 500, 16
				switch command.Message {
				case "length-max-tokens":
					inputTokens, outputTokens = 1000, 4096
				case "length-overflow":
					inputTokens, outputTokens = 16000, 400
				case "length-near-window":
					inputTokens, outputTokens = 12200, 4096
				case "length-output-cap-at-window":
					inputTokens, outputTokens = 12288, 4096
				case "length-window-below-max":
					inputTokens, outputTokens = 12000, 4384
				case "length-zero-output-overflow":
					inputTokens, outputTokens = 16300, 0
				}
				send(map[string]any{"type": "response", "id": command.ID, "command": "prompt", "success": true, "data": map[string]any{"disposition": "started"}})
				send(map[string]any{"type": "agent_start"})
				send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
				send(map[string]any{"type": "message_end", "message": map[string]any{
					"role": "assistant", "model": "localmodels/Spark-X2.6-4B-Q8_0",
					"stopReason": "length", "content": []any{},
					"usage": map[string]any{"input": inputTokens, "output": outputTokens, "cacheRead": 0, "cacheWrite": 0},
				}})
				send(map[string]any{"type": "agent_end"})
				send(map[string]any{"type": "agent_settled", "aborted": false})
				continue
			}
			if thinking != "off" && thinking != "low" && thinking != "high" {
				send(map[string]any{"type": "response", "id": command.ID, "command": "prompt", "success": true, "data": map[string]any{"disposition": "started"}})
				send(map[string]any{"type": "agent_start"})
				send(map[string]any{"type": "message_end", "message": map[string]any{
					"role": "assistant", "model": "localmodels/Spark-X2.6-4B-Q8_0",
					"stopReason": "error", "errorMessage": "Unexpected reasoning effort " + thinking,
					"content": []any{},
				}})
				send(map[string]any{"type": "agent_end"})
				send(map[string]any{"type": "agent_settled", "aborted": false})
				continue
			}
			send(map[string]any{"type": "response", "id": command.ID, "command": "prompt", "success": true, "data": map[string]any{"disposition": "started"}})
			send(map[string]any{"type": "agent_start"})
			send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
			send(map[string]any{"type": "message_end", "message": map[string]any{
				"role": "assistant", "model": "localmodels/Spark-X2.6-4B-Q8_0", "stopReason": "stop",
				"content": []any{map[string]any{"type": "text", "text": `{"ok":true,"effort":"` + thinking + `"}`}},
				"usage":   map[string]any{"input": 5, "output": 4, "cacheRead": 0, "cacheWrite": 0},
			}})
			send(map[string]any{"type": "agent_end"})
			send(map[string]any{"type": "agent_settled", "aborted": false})
		default:
			return 25
		}
	}
}

// piFakePrefixWarmup emulates one-shot Pi prefix warm-up turns launched by
// WarmupPiPrefix.
func piFakePrefixWarmup(mode string, args []string) int {
	if path := os.Getenv(piFakeArgvEnv); path != "" {
		_ = os.WriteFile(path, []byte(strings.Join(args, "\n")), 0o600)
	}
	var setThinkingLevels []string
	writeRecord := func(prompt string) {
		path := os.Getenv(piFakeRecordEnv)
		if path == "" {
			return
		}
		mcpConfigPath := os.Getenv(piMCPConfigEnvKey)
		var mcpConfig string
		var mcpConfigMode uint32
		if mcpConfigPath != "" {
			if data, err := os.ReadFile(mcpConfigPath); err == nil {
				mcpConfig = string(data)
			}
			if info, err := os.Lstat(mcpConfigPath); err == nil {
				mcpConfigMode = uint32(info.Mode().Perm())
			}
		}
		cwd, _ := os.Getwd()
		encoded, _ := json.Marshal(map[string]any{
			"prompt":              prompt,
			"cwd":                 cwd,
			"strata_pin":          os.Getenv(piStrataPinEnvKey),
			"node_path":           os.Getenv(piNodePathKey),
			"inherited_node_path": os.Getenv(piInheritedNodePathKey),
			"mcp_config_path":     mcpConfigPath,
			"mcp_config":          mcpConfig,
			"mcp_config_mode":     mcpConfigMode,
			"set_thinking_levels": setThinkingLevels,
		})
		_ = os.WriteFile(path, encoded, 0o600)
	}
	send := func(value any) {
		encoded, _ := json.Marshal(value)
		_, _ = os.Stdout.Write(append(encoded, '\n'))
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			return 0
		}
		if err != nil {
			return 23
		}
		var command struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Message string `json:"message"`
			Level   string `json:"level"`
		}
		if json.Unmarshal(line, &command) != nil {
			return 22
		}
		switch command.Type {
		case "get_state":
			stateData := map[string]any{
				"model":         map[string]any{"provider": "localmodels", "id": "test-qwen"},
				"thinkingLevel": "off",
			}
			switch mode {
			case "prefix-warmup-clamp":
				stateData = map[string]any{
					"model": map[string]any{
						"provider":  "localmodels-byok",
						"id":        "Qwen4-35B-A3B",
						"reasoning": true,
						"thinkingLevelMap": map[string]any{
							"minimal": nil,
							"medium":  nil,
							"xhigh":   "xhigh",
						},
					},
					"thinkingLevel": "medium",
				}
			case "prefix-warmup-empty-state":
				stateData = map[string]any{}
			}
			send(map[string]any{
				"type": "response", "id": command.ID, "command": "get_state", "success": true,
				"data": stateData,
			})
		case "set_thinking_level":
			if mode == "prefix-warmup-empty-state" {
				return 25
			}
			setThinkingLevels = append(setThinkingLevels, command.Level)
			send(map[string]any{
				"type": "response", "id": command.ID, "command": "set_thinking_level", "success": true,
			})
		case "prompt":
			writeRecord(command.Message)
			send(map[string]any{
				"type": "response", "id": command.ID, "command": "prompt", "success": true,
				"data": map[string]any{"disposition": "started"},
			})
			send(map[string]any{"type": "agent_start"})
			if mode == "prefix-warmup-cancel" {
				if logPath := os.Getenv(piFakeLogEnv); logPath != "" {
					_ = os.WriteFile(logPath, []byte("prompted\n"), 0o600)
				}
				continue
			}
			stopReason := "stop"
			errorMessage := ""
			usage := map[string]any{"input": 100, "output": 0, "cacheRead": 0, "cacheWrite": 100}
			switch mode {
			case "prefix-warmup-length":
				stopReason = "length"
			case "prefix-warmup-error":
				stopReason = "error"
				errorMessage = `400: {"type":"exceed_context_size_error","code":400,"message":"prefix exceeds context"}`
			case "prefix-warmup-cached":
				usage = map[string]any{"input": 650, "output": 0, "cacheRead": 4652, "cacheWrite": 0}
			case "prefix-warmup-skipped":
				usage = map[string]any{"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0}
			}
			send(map[string]any{"type": "message_start", "message": map[string]any{"role": "assistant"}})
			send(map[string]any{"type": "message_end", "message": map[string]any{
				"role":         "assistant",
				"model":        "localmodels/test-qwen",
				"stopReason":   stopReason,
				"errorMessage": errorMessage,
				"content":      []any{},
				"usage":        usage,
			}})
			send(map[string]any{"type": "agent_end"})
			send(map[string]any{"type": "agent_settled", "aborted": false})
		case "clear_queue":
			send(map[string]any{"type": "response", "id": command.ID, "command": "clear_queue", "success": true})
		case "abort":
			send(map[string]any{"type": "agent_settled", "aborted": true})
			send(map[string]any{"type": "response", "id": command.ID, "command": "abort", "success": true})
		default:
			return 25
		}
	}
}
