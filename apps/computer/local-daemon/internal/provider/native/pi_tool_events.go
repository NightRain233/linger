package native

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/redact"
)

const (
	piCompositionProgressInterval   = 3 * time.Second
	piCompositionProgressMinBytes   = 256
	piCompositionArgPreviewMaxBytes = 512
	piCompositionBasenameMaxRunes   = 60
)

type piComposition struct {
	key, name         string
	index             *int
	ids               []string
	startedAt         time.Time
	lastProgress      time.Time
	argBytes          int
	lastReportedBytes int
	// argPreview stores the bounded prefix of streamed argument JSON as a byte
	// slice rather than a strings.Builder because t.compositions is a value slice
	// whose elements move on append and delete.
	argPreview []byte
	fileBase   string
}

func (t *piTurn) updateComposition(update *piAssistantUpdate, observed time.Time) {
	id, name := update.ID, update.ToolName
	index := update.ContentIndex
	block := update.ToolCall
	if index != nil && *index >= 0 && *index < len(update.Partial.Content) && block.ID == "" && block.Name == "" {
		block = update.Partial.Content[*index]
	}
	if block.ID != "" {
		id = block.ID
	}
	if block.Name != "" {
		name = block.Name
	}
	t.mu.Lock()
	i := slices.IndexFunc(t.compositions, func(slot piComposition) bool {
		return index != nil && slot.index != nil && *index == *slot.index || slices.Contains(slot.ids, id)
	})
	if i < 0 && update.Type != "toolcall_start" && (id != "" || name != "") {
		for j, slot := range t.compositions {
			if slot.index != nil || len(slot.ids) != 0 || (slot.name != "" && name != "" && slot.name != name) {
				continue
			}
			if i >= 0 {
				t.mu.Unlock()
				return
			}
			i = j
		}
	}
	emitStart := false
	if i < 0 {
		if update.Type != "toolcall_start" {
			t.mu.Unlock()
			return
		}
		key := fmt.Sprintf("%d:id:%s", t.messageGen, id)
		if index != nil {
			key = fmt.Sprintf("%d:index:%d", t.messageGen, *index)
		}
		if index == nil && id == "" {
			// Unindexed anonymous starts remain distinct from indexed block zero.
			t.anonymousComposition++
			key = fmt.Sprintf("%d:anonymous:%d", t.messageGen, t.anonymousComposition)
		}
		i = len(t.compositions)
		t.compositions = append(t.compositions, piComposition{key: key, index: index, startedAt: observed})
		emitStart = true
	} else {
		slot := &t.compositions[i]
		if slot.index == nil {
			slot.index = index
		}
		if (name != "" && name != slot.name) || (id != "" && !slices.Contains(slot.ids, id)) {
			emitStart = true
		}
	}
	slot := &t.compositions[i]
	if id != "" && !slices.Contains(slot.ids, id) {
		slot.ids = append(slot.ids, id)
	}
	if name != "" {
		slot.name = name
	}

	activityKind := activityForNamedTool(slot.name, piToolActivities)
	var lastID string
	if len(slot.ids) > 0 {
		lastID = piInvocationID(slot.ids[len(slot.ids)-1])
	}

	var startEvent *Event
	if emitStart {
		ev := Event{
			Kind:           EventToolCallStart,
			CompositionKey: slot.key,
			ToolName:       slot.name,
			InvocationID:   lastID,
			ActivityKind:   activityKind,
			ObservedAt:     observed,
		}
		startEvent = &ev
	}

	var progressEvent *Event
	if update.Type == "toolcall_delta" {
		if len(update.Delta) > 0 {
			slot.argBytes += len(update.Delta)
			if remaining := piCompositionArgPreviewMaxBytes - len(slot.argPreview); remaining > 0 {
				chunk := update.Delta
				if len(chunk) > remaining {
					chunk = chunk[:remaining]
				}
				slot.argPreview = append(slot.argPreview, chunk...)
			}
		}
		if slot.fileBase == "" && len(slot.argPreview) > 0 && activityKind == ActivityFileChange {
			slot.fileBase = extractSafeCompositionBasename(string(slot.argPreview))
		}
		if activityKind != ActivityNone && !observed.IsZero() && !slot.startedAt.IsZero() &&
			slot.argBytes >= piCompositionProgressMinBytes && slot.argBytes > slot.lastReportedBytes {
			var due bool
			if slot.lastProgress.IsZero() {
				due = observed.Sub(slot.startedAt) >= piCompositionProgressInterval
			} else {
				due = observed.Sub(slot.lastProgress) >= piCompositionProgressInterval
			}
			if due {
				detail := formatCompositionProgressDetail(activityKind, slot.name, slot.fileBase, slot.argBytes)
				slot.lastProgress = observed
				slot.lastReportedBytes = slot.argBytes
				ev := Event{
					Kind:           EventToolProgress,
					CompositionKey: slot.key,
					InvocationID:   lastID,
					Body:           detail,
					ObservedAt:     observed,
				}
				progressEvent = &ev
			}
		}
	}

	t.mu.Unlock()
	if startEvent != nil {
		t.emit(*startEvent)
	}
	if progressEvent != nil {
		t.emit(*progressEvent)
	}
}

func formatCompositionProgressDetail(activityKind, toolName, fileBase string, argBytes int) string {
	var size string
	if argBytes < 1024 {
		size = fmt.Sprintf("%d B", argBytes)
	} else {
		size = fmt.Sprintf("%.1f KB", float64(argBytes)/1024.0)
	}
	switch activityKind {
	case ActivityFileChange:
		if fileBase != "" {
			verb := "Writing"
			if strings.EqualFold(toolName, "edit") {
				verb = "Editing"
			}
			return verb + " " + fileBase + " · " + size
		}
		return "Preparing file edit · " + size
	case ActivityCommand:
		return "Preparing command · " + size
	case ActivityRead:
		return "Preparing file read · " + size
	case ActivitySearch:
		return "Preparing search · " + size
	default:
		return "Preparing tool · " + size
	}
}

// extractSafeCompositionBasename scans a partial JSON object prefix for a
// complete top-level "path" or "file_path" string value and returns a
// public-safe basename capped at piCompositionBasenameMaxRunes runes, or "".
func extractSafeCompositionBasename(prefix string) string {
	i := skipJSONWhitespace(prefix, 0)
	if i >= len(prefix) || prefix[i] != '{' {
		return ""
	}
	i++
	for {
		i = skipJSONWhitespace(prefix, i)
		if i >= len(prefix) || prefix[i] != '"' {
			return ""
		}
		keyEnd := scanJSONString(prefix, i)
		if keyEnd < 0 {
			return ""
		}
		var key string
		if json.Unmarshal([]byte(prefix[i:keyEnd]), &key) != nil {
			return ""
		}
		i = skipJSONWhitespace(prefix, keyEnd)
		if i >= len(prefix) || prefix[i] != ':' {
			return ""
		}
		i = skipJSONWhitespace(prefix, i+1)
		if i >= len(prefix) {
			return ""
		}
		if key == "path" || key == "file_path" {
			if prefix[i] != '"' {
				return ""
			}
			valEnd := scanJSONString(prefix, i)
			if valEnd < 0 {
				return ""
			}
			var rawPath string
			if json.Unmarshal([]byte(prefix[i:valEnd]), &rawPath) != nil {
				return ""
			}
			return sanitizeCompositionBasename(rawPath)
		}
		next := skipJSONValue(prefix, i)
		if next < 0 {
			return ""
		}
		i = skipJSONWhitespace(prefix, next)
		if i >= len(prefix) || prefix[i] != ',' {
			return ""
		}
		i++
	}
}

func sanitizeCompositionBasename(rawPath string) string {
	normalized := strings.ReplaceAll(rawPath, `\`, "/")
	if strings.TrimSpace(normalized) == "" {
		return ""
	}
	base := path.Base(normalized)
	if base == "" || base == "." || base == ".." || base == "/" {
		return ""
	}
	if strings.TrimSpace(base) == "" {
		return ""
	}
	if strings.HasPrefix(base, ".") || strings.HasPrefix(strings.TrimSpace(base), ".") {
		return ""
	}
	for _, r := range base {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	if redact.Text(rawPath) != rawPath || redact.Text(base) != base {
		return ""
	}
	if splitUnderscore := strings.ReplaceAll(base, "_", "/"); redact.Text(splitUnderscore) != splitUnderscore {
		return ""
	}
	if utf8.RuneCountInString(base) > piCompositionBasenameMaxRunes {
		return string([]rune(base)[:piCompositionBasenameMaxRunes])
	}
	return base
}

func skipJSONWhitespace(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func scanJSONString(s string, start int) int {
	if start >= len(s) || s[start] != '"' {
		return -1
	}
	escaped := false
	for i := start + 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		switch s[i] {
		case '\\':
			escaped = true
		case '"':
			return i + 1
		}
	}
	return -1
}

func skipJSONValue(s string, start int) int {
	if start >= len(s) {
		return -1
	}
	switch s[start] {
	case '"':
		return scanJSONString(s, start)
	case '{', '[':
		depth := 0
		for i := start; i < len(s); {
			switch s[i] {
			case '"':
				end := scanJSONString(s, i)
				if end < 0 {
					return -1
				}
				i = end
			case '{', '[':
				depth++
				i++
			case '}', ']':
				depth--
				i++
				if depth == 0 {
					return i
				}
			default:
				i++
			}
		}
		return -1
	default:
		i := start
		for i < len(s) {
			switch s[i] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return i
			}
			i++
		}
		return -1
	}
}

func (t *piTurn) takeComposition(id string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, slot := range t.compositions {
		if slices.Contains(slot.ids, id) {
			t.compositions = slices.Delete(t.compositions, i, i+1)
			return slot.key
		}
	}
	return ""
}

// Final message content identifies exactly which streamed calls can still execute.
func (t *piTurn) reconcileCompositions(blocks []piToolBlock, observed time.Time) {
	for i, block := range blocks {
		if block.Type == "toolCall" {
			t.updateComposition(&piAssistantUpdate{ContentIndex: &i, ToolCall: block}, observed)
		}
	}
	t.mu.Lock()
	var abandoned []piComposition
	t.compositions = slices.DeleteFunc(t.compositions, func(slot piComposition) bool {
		for i, block := range blocks {
			if block.Type == "toolCall" && (slices.Contains(slot.ids, block.ID) || slot.index != nil && *slot.index == i) {
				return false
			}
		}
		abandoned = append(abandoned, slot)
		return true
	})
	t.mu.Unlock()
	for _, slot := range abandoned {
		t.emit(Event{Kind: EventToolCallAbandoned, CompositionKey: slot.key, Status: "canceled"})
	}
}

func (t *piTurn) abandonCompositions(outcome string) {
	t.mu.Lock()
	slots := t.compositions
	t.compositions = nil
	t.mu.Unlock()
	for _, slot := range slots {
		t.emit(Event{Kind: EventToolCallAbandoned, CompositionKey: slot.key, Status: outcome})
	}
}

func (t *piTurn) toolProgress(id string, observed time.Time) {
	t.mu.Lock()
	execution, open := t.openExecutions[id]
	if !open || (!execution.lastProgress.IsZero() && observed.Sub(execution.lastProgress) < 5*time.Second) {
		t.mu.Unlock()
		return
	}
	detail := "Running tool"
	switch activityForNamedTool(execution.name, piToolActivities) {
	case ActivityNone:
		t.mu.Unlock()
		return
	case ActivityCommand:
		detail = "Receiving output"
	case ActivityFileChange:
		detail = "Applying patch"
	}
	execution.lastProgress = observed
	t.openExecutions[id] = execution
	t.mu.Unlock()
	t.emit(Event{Kind: EventToolProgress, InvocationID: piInvocationID(id), Body: detail, ObservedAt: observed})
}
