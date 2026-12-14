package provider

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/redact"
)

const (
	retryUpdateMinInterval       = 5 * time.Second
	retryReasonSwitchMinInterval = time.Second
)

type eventProjection struct {
	operationID            string
	canYield               bool
	supportsBackgroundWait bool
	tools                  map[string]string
	// quiet holds tool calls that stay in history without a Room activity.
	quiet map[string]bool
	// receipts holds the tool calls that create a Task; the Task ID in their
	// output is published so the Room can link the step to that Task.
	receipts map[string]bool
	// pendingWebQuery holds web search tool calls that started before the
	// Runtime reported their query so completion can publish the final query.
	pendingWebQuery               map[string]bool
	thinking                      bool
	thinkingTitle                 string
	parts                         map[reasoningKey]*reasoningPart
	compositions                  []composition
	phaseSerial                   int
	phases                        map[string]string
	respondingDeadline            time.Time
	respondingDelay               time.Duration
	pendingCompaction             bool
	prestartCompactionOutcome     string
	supportsPrestartRuntimeStages bool
	prestartStage                 string
	pendingRetryCount             int
	requireRunStarted             bool
	runStarted                    bool
	pendingRetry                  *native.Event
	retryActive                   bool
	retryEpisode                  int
	retryActivityID               string
	retryCount                    int
	retryLastReason               string
	retryLastEmitAt               time.Time
}

// project maps a provider Message to wire events. Thinking follows the Cloud
// Codex projection: repeats are dropped, and the first tool call, tool result,
// or reply after thinking restores working so the Room does not keep a stale
// title. Thinking without a title gets one from its text, the way Codex
// titles its reasoning summaries.
func (projection *eventProjection) project(message native.Event) []any {
	prestart := projection.requireRunStarted && !projection.runStarted
	if prestart {
		switch message.Kind {
		case native.EventToolCallStart, native.EventAwaitingModel, native.EventResponding:
			return nil
		case native.EventRetry:
			if message.Status != "" {
				projection.pendingRetry = nil
				projection.pendingRetryCount = 0
				return projection.clearPrestart("retrying_model", message.Status)
			}
			projection.pendingCompaction = false
			projection.pendingRetryCount++
			projection.pendingRetry = &message
			return projection.prestartStatus("retrying_model")
		case native.EventCompaction:
			wasPending := projection.pendingCompaction
			projection.pendingCompaction = message.Status == ""
			if !projection.pendingCompaction {
				if wasPending && projection.prestartCompactionOutcome == "" && (message.Status == "failed" || message.Status == "canceled") {
					projection.prestartCompactionOutcome = message.Status
				}
				return projection.clearPrestart("compacting_context", message.Status)
			}
			projection.pendingRetry = nil
			projection.pendingRetryCount = 0
			return projection.prestartStatus("compacting_context")
		}
	}
	if message.Kind == native.EventStatus && message.TurnID != "" {
		projection.runStarted = true
		projection.prestartStage = ""
		events := projection.projectNonRetry(message)
		if outcome := projection.prestartCompactionOutcome; outcome != "" {
			events = append(events, projection.startPhase("context_compaction", "recovery", "context_compaction")...)
			events = append(events, projection.finishPhase("context_compaction", outcome)...)
			projection.prestartCompactionOutcome = ""
		}
		if projection.pendingRetry != nil {
			events = append(events, projection.projectRetry(*projection.pendingRetry)...)
			projection.pendingRetry = nil
			projection.pendingRetryCount = 0
		}
		if projection.pendingCompaction {
			projection.pendingCompaction = false
			events = append(events, projection.startPhase("context_compaction", "recovery", "context_compaction")...)
		}
		return events
	}

	var events []any
	if closesActiveRetry(message) {
		projection.pendingRetryCount = 0
		projection.pendingRetry = nil
		events = projection.closeRetry("succeeded")
	}
	switch message.Kind {
	case native.EventResponding:
		return append(events, projection.noteResponding()...)
	case native.EventAwaitingModel:
		if projection.phases["context_compaction"] != "" {
			return events
		}
		events = append(events, projection.endResponding("succeeded")...)
		return append(events, projection.startPhase("awaiting_model", "response", "awaiting_model")...)
	case native.EventReview:
		if message.Status != "" {
			return projection.finishPhase(message.ID, message.Status)
		}
		events = append(events, projection.endResponse("succeeded")...)
		return append(events, projection.startPhase(message.ID, "review", message.Title)...)
	case native.EventRetry:
		if message.Status != "" {
			return projection.closeRetry(message.Status)
		}
		events = append(events, projection.endResponse("succeeded")...)
		events = append(events, projection.endReasoning()...)
		events = append(events, projection.finishCompositions("canceled")...)
		return append(events, projection.projectRetry(message)...)
	case native.EventCompaction:
		if message.Status != "" {
			return projection.finishPhase("context_compaction", message.Status)
		}
		events = append(events, projection.endResponse("succeeded")...)
		return append(events, projection.startPhase("context_compaction", "recovery", "context_compaction")...)
	case native.EventText:
		if message.StreamingText {
			if !prestart && strings.TrimSpace(message.Body) != "" {
				events = append(events, projection.noteResponding()...)
			}
		} else {
			events = append(events, projection.endResponse("succeeded")...)
		}
	case native.EventModelResponse:
		if message.Response != nil && message.Response.Agent == "" {
			outcome := "succeeded"
			switch {
			case message.Status == "canceled":
				outcome = "canceled"
			case message.Status == "failed" || message.IsError:
				outcome = "failed"
			}
			events = append(events, projection.endResponse(outcome)...)
		}
	case native.EventToolCallStart, native.EventToolCall, native.EventReasoning, native.EventBackgroundWaiting, native.EventPlan:
		events = append(events, projection.endResponse("succeeded")...)
	}
	return append(events, projection.projectNonRetry(message)...)
}

func (projection *eventProjection) clearPrestart(stage, outcome string) []any {
	// Keep an unsuccessful startup compaction open until its verdict can follow run.started.
	if projection.prestartCompactionOutcome != "" || projection.prestartStage != stage || outcome != "succeeded" {
		return nil
	}
	projection.prestartStage = ""
	return []any{map[string]any{"type": "status.changed", "status": "working"}}
}

func (projection *eventProjection) prestartStatus(stage string) []any {
	if !projection.supportsPrestartRuntimeStages || projection.prestartCompactionOutcome != "" || projection.prestartStage == stage {
		return nil
	}
	projection.prestartStage = stage
	return []any{map[string]any{"type": "status.changed", "status": "queued", "stage": stage}}
}

func closesActiveRetry(message native.Event) bool {
	switch message.Kind {
	case native.EventReasoning,
		native.EventText,
		native.EventToolCallStart,
		native.EventToolCall,
		native.EventToolOutput,
		native.EventPlan,
		native.EventResponding,
		native.EventBackgroundWaiting:
		return true
	case native.EventCompaction:
		return message.Status == ""
	case native.EventModelResponse:
		return !message.IsError && (message.Response == nil || message.Response.Agent == "")
	case native.EventStatus:
		return message.TurnID == "" && message.Status == "working"
	default:
		return false
	}
}

func retryReasonFromDiagnostics(diag *native.RuntimeFailureDiagnostics) string {
	if diag == nil {
		return "retrying"
	}
	switch diagnosticFailureCode(*diag) {
	case "network_error":
		return "network_error"
	case "rate_limited":
		return "rate_limited"
	case "model_service_error":
		return "model_service_error"
	default:
		return "retrying"
	}
}

func retryContentJSON(reason string, attempt int, sanitized *native.RuntimeFailureDiagnostics) string {
	meta := map[string]any{
		"retry_reason": reason,
		"attempt":      attempt,
	}
	if sanitized != nil {
		if sanitized.Code != "" {
			meta["error_code"] = sanitized.Code
		}
		if sanitized.StatusCode != nil {
			meta["http_status"] = *sanitized.StatusCode
		}
	}
	metaBytes, _ := json.Marshal(meta)
	return string(metaBytes)
}

func retryProgressDetail(attempt int, sanitized *native.RuntimeFailureDiagnostics) string {
	if sanitized != nil {
		if sanitized.StatusCode != nil {
			return fmt.Sprintf("Attempt %d (HTTP %d)", attempt, *sanitized.StatusCode)
		}
		if sanitized.Code != "" {
			return clip(fmt.Sprintf("Attempt %d (%s)", attempt, sanitized.Code), 200)
		}
	}
	return fmt.Sprintf("Attempt %d", attempt)
}

func (projection *eventProjection) startRetryActivity(reason string, attempt int, sanitized *native.RuntimeFailureDiagnostics, observedAt time.Time) map[string]any {
	projection.thinking, projection.thinkingTitle = false, ""
	projection.retryEpisode++
	projection.retryActive = true
	projection.retryCount = attempt
	projection.retryLastReason = reason
	projection.retryLastEmitAt = observedAt
	projection.retryActivityID = stableEventID("activity", fmt.Sprintf("%s\x00retry:%d", projection.operationID, projection.retryEpisode))
	return map[string]any{
		"type":        "activity.started",
		"activity_id": projection.retryActivityID,
		"kind":        "recovery",
		"title":       "model_retry",
		"content": []map[string]any{
			{"label": "Retry", "format": "json", "content": retryContentJSON(reason, attempt, sanitized)},
		},
	}
}

func (projection *eventProjection) projectRetry(message native.Event) []any {
	observedAt := message.ObservedAt
	if observedAt.IsZero() {
		observedAt = time.Now()
	}
	var sanitized *native.RuntimeFailureDiagnostics
	if message.Diagnostics != nil {
		sanitized = message.Diagnostics.Sanitized()
	}
	reason := retryReasonFromDiagnostics(sanitized)
	if !projection.retryActive {
		return []any{projection.startRetryActivity(reason, max(1, projection.pendingRetryCount), sanitized, observedAt)}
	}
	nextAttempt := projection.retryCount + 1
	if reason != projection.retryLastReason {
		if observedAt.Sub(projection.retryLastEmitAt) < retryReasonSwitchMinInterval {
			projection.retryCount = nextAttempt
			return nil
		}
		closed := projection.closeRetry("failed")
		started := projection.startRetryActivity(reason, nextAttempt, sanitized, observedAt)
		return append(closed, started)
	}
	projection.retryCount = nextAttempt
	if observedAt.Sub(projection.retryLastEmitAt) < retryUpdateMinInterval {
		return nil
	}
	projection.retryLastEmitAt = observedAt
	return []any{map[string]any{
		"type":        "activity.updated",
		"activity_id": projection.retryActivityID,
		"detail":      retryProgressDetail(projection.retryCount, sanitized),
	}}
}

func (projection *eventProjection) closeRetry(outcome string) []any {
	if !projection.retryActive {
		return nil
	}
	activityID := projection.retryActivityID
	projection.retryActive = false
	projection.retryActivityID = ""
	projection.retryCount = 0
	projection.retryLastReason = ""
	projection.retryLastEmitAt = time.Time{}
	return []any{map[string]any{
		"type":        "activity.finished",
		"activity_id": activityID,
		"outcome":     outcome,
	}}
}

func (projection *eventProjection) finishPendingActivities(status string) []any {
	abandoned, retry := "failed", "failed"
	var events []any
	switch status {
	case "completed":
		events = projection.endReasoning()
		abandoned, retry = "canceled", "succeeded"
	case "aborted", "canceled", "cancelled":
		abandoned, retry = "canceled", "canceled"
	}
	events = append(events, projection.finishCompositions(abandoned)...)
	events = append(events, projection.finishPhases(retry)...)
	return append(events, projection.closeRetry(retry)...)
}

func (projection *eventProjection) projectNonRetry(message native.Event) []any {
	if message.Kind == native.EventBackgroundWaiting {
		if !projection.supportsBackgroundWait {
			return nil
		}
		lead := projection.endReasoning()
		projection.thinking, projection.thinkingTitle = false, ""
		observedAt := message.ObservedAt
		if observedAt.IsZero() {
			observedAt = time.Now()
		}
		tools := make([]map[string]any, 0, len(message.BackgroundTools))
		for _, tool := range message.BackgroundTools {
			toolName := clip(tool.ToolName, 200)
			if toolName == "" {
				toolName = "provider_tool"
			}
			callID := tool.CallID
			if callID == "" {
				callID = stableEventID("call", projection.operationID+"\x00"+toolName)
			}
			startedAt := tool.StartedAt
			if startedAt.IsZero() {
				startedAt = observedAt
			}
			tools = append(tools, map[string]any{
				"call_id":            callID,
				"tool_name":          toolName,
				"started_at_unix_ms": startedAt.UnixMilli(),
			})
		}
		return append(lead, map[string]any{
			"type":                "run.background_waiting",
			"observed_at_unix_ms": observedAt.UnixMilli(),
			"tools":               tools,
		})
	}
	if message.Kind == native.EventBackgroundResumed {
		if !projection.supportsBackgroundWait {
			return nil
		}
		observedAt := message.ObservedAt
		if observedAt.IsZero() {
			observedAt = time.Now()
		}
		trigger := message.BackgroundTrigger
		if trigger != "user_input" {
			trigger = "background_continuation"
		}
		return []any{map[string]any{
			"type":                "run.background_resumed",
			"observed_at_unix_ms": observedAt.UnixMilli(),
			"trigger":             trigger,
		}}
	}
	if message.Kind == native.EventModelResponse {
		if message.Response == nil {
			return nil
		}
		return []any{modelResponded(*message.Response, message.ObservedAt)}
	}
	if message.Kind == native.EventReasoning {
		return projection.projectReasoning(message)
	}
	if message.Kind == native.EventToolCallAbandoned {
		return projection.finishComposition(message, message.Status)
	}
	if message.Kind == native.EventToolCallStart {
		events := projection.endReasoning()
		if projection.thinking {
			projection.thinking, projection.thinkingTitle = false, ""
			events = append(events, map[string]any{"type": "status.changed", "status": "working"})
		}
		return append(events, projection.startComposition(message)...)
	}
	events := projection.projectActivity(message)
	if len(events) == 0 {
		return events
	}
	// Thinking that ends before a title was delimited is titled whole.
	lead := projection.endReasoning()
	if projection.thinking {
		switch events[0].(map[string]any)["type"] {
		case "tool.called", "tool.returned", "message.delta":
			projection.thinking, projection.thinkingTitle = false, ""
			lead = append(lead, map[string]any{"type": "status.changed", "status": "working"})
		case "status.changed":
			projection.thinking, projection.thinkingTitle = false, ""
		}
	}
	if message.Kind == native.EventToolCall {
		lead = append(lead, projection.finishComposition(message, "succeeded")...)
	}
	return append(lead, events...)
}

func (projection *eventProjection) projectActivity(message native.Event) []any {
	if message.Kind == native.EventToolProgress {
		if _, active := projection.tools[message.InvocationID]; active && !projection.quiet[message.InvocationID] {
			return []any{map[string]any{"type": "activity.updated", "activity_id": stableEventID("activity", projection.operationID+"\x00"+message.InvocationID), "detail": message.Body}}
		}
		if message.CompositionKey != "" {
			return projection.updateComposition(message)
		}
		return nil
	}
	if message.Kind == native.EventLog || message.Kind == native.EventError {
		return nil
	}
	if message.Kind == native.EventPlan {
		event := map[string]any{"type": "plan.updated", "steps": message.Input["steps"]}
		if explanation, ok := message.Input["explanation"]; ok {
			event["explanation"] = explanation
		}
		return []any{event}
	}
	if message.Kind == native.EventToolOutput && message.ToolName == "" {
		message.ToolName = projection.tools[message.InvocationID]
	}
	event := normalizeMessage(message, projection.operationID).(map[string]any)
	if session, ok := event["session"].(map[string]any); ok && projection.canYield {
		session["canYield"] = true
	}
	if event["type"] == "message.delta" {
		remaining := strings.ToValidUTF8(event["delta"].(string), "\ufffd")
		events := make([]any, 0)
		for len(remaining) > 64*1024 {
			boundary := 64 * 1024
			for !utf8.RuneStart(remaining[boundary]) {
				boundary--
			}
			chunk := map[string]any{"type": "message.delta", "message_id": event["message_id"], "delta": remaining[:boundary]}
			if observedAt, ok := event["observed_at_unix_ms"]; ok {
				chunk["observed_at_unix_ms"] = observedAt
			}
			events = append(events, chunk)
			remaining = remaining[boundary:]
		}
		event["delta"] = remaining
		return append(events, event)
	}
	if message.Kind == native.EventToolCall {
		if projection.tools == nil {
			projection.tools = make(map[string]string)
		}
		callID := event["call_id"].(string)
		projection.tools[callID] = event["tool_name"].(string)
		kind, input, status := activityPresentation(message)
		if kind == native.ActivityNone {
			if projection.quiet == nil {
				projection.quiet = make(map[string]bool)
			}
			projection.quiet[callID] = true
			return []any{event}
		}
		if _, command, _ := inputCommand(input); createsTaskFor(command, strings.EqualFold(message.ToolName, "powershell")) {
			if projection.receipts == nil {
				projection.receipts = make(map[string]bool)
			}
			projection.receipts[callID] = true
		}
		if webSearchTools[message.ToolName] {
			query, _ := firstValue(input, "query", "q").(string)
			address, _ := input["url"].(string)
			if strings.TrimSpace(query) == "" && strings.TrimSpace(address) == "" {
				if projection.pendingWebQuery == nil {
					projection.pendingWebQuery = make(map[string]bool)
				}
				projection.pendingWebQuery[callID] = true
			}
		}
		activity := map[string]any{"type": "activity.started", "activity_id": stableEventID("activity", projection.operationID+"\x00"+callID), "kind": kind, "title": event["tool_name"]}
		if content := activityInput(input, status); len(content) > 0 {
			activity["content"] = content
		}
		return []any{event, activity}
	}
	if message.Kind == native.EventToolOutput {
		callID := event["call_id"].(string)
		if projection.quiet[callID] {
			delete(projection.tools, callID)
			delete(projection.quiet, callID)
			delete(projection.pendingWebQuery, callID)
			return []any{event}
		}
		if _, started := projection.tools[callID]; started {
			delete(projection.tools, callID)
			receipt := projection.receipts[callID]
			delete(projection.receipts, callID)
			pendingQuery := projection.pendingWebQuery[callID]
			delete(projection.pendingWebQuery, callID)
			outcome := "succeeded"
			switch {
			case message.Status == "declined":
				// Codex refused the step, as when the permission review
				// denies it.
				outcome = "declined"
			case message.Status == "cancelled" || message.Status == "canceled":
				outcome = "canceled"
			case event["is_error"] == true:
				outcome = "failed"
			}
			finished := map[string]any{"type": "activity.finished", "activity_id": stableEventID("activity", projection.operationID+"\x00"+callID), "outcome": outcome}
			// A failure's text tells the user why the step failed, a Task's
			// creation receipt names the Task the step links to, and a web
			// search that started before its query was known publishes that
			// query on completion. Of a receipt only the Task ID is published:
			// createsTask can miss other commands in the script, and their
			// output would come with it. Other successful outputs stay private:
			// they can be whole files or accessibility trees.
			label, text := "", ""
			switch {
			case outcome == "failed":
				output, _ := event["output"].(string)
				label, text = "Error", strings.TrimSpace(toolResultText(output))
			case pendingQuery && outcome == "succeeded":
				query, _ := firstValue(message.Input, "query", "q").(string)
				if query = strings.TrimSpace(query); query != "" {
					label, text = "Query", query
				} else if address, _ := message.Input["url"].(string); strings.TrimSpace(address) != "" {
					label, text = "URL", strings.TrimSpace(address)
				}
			case receipt:
				output, _ := event["output"].(string)
				label, text = "Output", taskID.FindString(toolResultText(output))
			}
			if text != "" {
				finished["content"] = []map[string]any{{"label": label, "format": "text", "content": clip(redact.Text(text), 500)}}
			}
			return []any{event, finished}
		}
	}
	return []any{event}
}

// toolResultText reads a tool output as text. Claude reports a tool result as
// raw JSON (a string or a list of content blocks), Pi can report an object
// containing content blocks and details, and other Runtimes report plain text.
func toolResultText(output string) string {
	var text string
	if json.Unmarshal([]byte(output), &text) == nil {
		return text
	}
	var blocks []struct{ Type, Text string }
	if json.Unmarshal([]byte(output), &blocks) == nil {
		parts := make([]string, 0, len(blocks))
		for _, block := range blocks {
			if block.Type == "text" && block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	var object struct {
		Content json.RawMessage `json:"content"`
		Error   string          `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal([]byte(output), &object) == nil {
		if len(object.Content) > 0 && string(object.Content) != "null" {
			if extracted := toolResultText(string(object.Content)); extracted != "" {
				return extracted
			}
		}
		if object.Error != "" {
			return object.Error
		}
		if object.Message != "" {
			return object.Message
		}
	}
	return output
}

// taskID is TeamHub's Task ID format, by which the Web finds the Task a
// receipt names.
var taskID = regexp.MustCompile(`\bworkitem_[0-9a-f]{32}\b`)

// gatewayID is the Runner Gateway Id format; a native identifier outside it
// is left out of a model record rather than failing the event.
var gatewayID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// modelResponded is the wire record of one model request.
func modelResponded(response native.ModelResponse, respondedAt time.Time) map[string]any {
	usage := map[string]any{
		"input": max(response.Usage.Input, 0), "cache_read": max(response.Usage.CacheRead, 0),
		"cache_write": max(response.Usage.CacheWrite, 0), "output": max(response.Usage.Output, 0),
	}
	if response.Usage.Reasoning > 0 {
		usage["reasoning"] = response.Usage.Reasoning
	}
	event := map[string]any{
		"type": "model.responded", "granularity": response.Granularity, "usage": usage,
		"responded_at_unix_ms": respondedAt.UnixMilli(), "started_at_unix_ms": response.StartedAt.UnixMilli(),
	}
	if !response.FirstItemAt.IsZero() {
		event["first_item_at_unix_ms"] = response.FirstItemAt.UnixMilli()
	}
	if model := strings.TrimSpace(response.Model); model != "" && len(model) <= 200 {
		event["model"] = model
	}
	if gatewayID.MatchString(response.MessageID) {
		event["message_id"] = response.MessageID
	}
	if gatewayID.MatchString(response.Agent) {
		agent := map[string]any{"id": response.Agent}
		if gatewayID.MatchString(response.ParentCallID) {
			agent["parent_call_id"] = response.ParentCallID
		}
		event["agent"] = agent
	}
	return event
}
