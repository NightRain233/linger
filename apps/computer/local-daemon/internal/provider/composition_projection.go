package provider

import (
	"slices"
	"strings"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/redact"
)

type composition struct{ key, invocationID, activityID, title string }

func (projection *eventProjection) compositionIndex(message native.Event) int {
	if message.InvocationID != "" {
		for i, slot := range projection.compositions {
			if slot.invocationID == message.InvocationID {
				return i
			}
		}
	}
	if message.CompositionKey != "" {
		for i, slot := range projection.compositions {
			if slot.key == message.CompositionKey {
				return i
			}
		}
	}
	return -1
}

func (projection *eventProjection) startComposition(message native.Event) []any {
	title, step := "compose_tool", "Preparing tool"
	switch message.ActivityKind {
	case native.ActivityNone:
		return projection.finishComposition(message, "succeeded")
	case native.ActivityCommand:
		title, step = "compose_command", "Preparing command"
	case native.ActivityFileChange:
		title, step = "compose_file_change", "Preparing file edit"
	case native.ActivityRead:
		title, step = "compose_read", "Preparing file read"
	case native.ActivitySearch:
		title, step = "compose_search", "Preparing search"
	}
	var events []any
	i := projection.compositionIndex(message)
	if i < 0 {
		i = len(projection.compositions)
		projection.compositions = append(projection.compositions, composition{})
	}
	slot := &projection.compositions[i]
	if message.InvocationID != "" {
		slot.invocationID = message.InvocationID
	}
	if message.CompositionKey != "" {
		slot.key = message.CompositionKey
	}
	if slot.title == title {
		return nil
	}
	if slot.activityID != "" {
		events = append(events, slot.finish("succeeded"))
	}
	slot.title = title
	slot.activityID = projection.nextPhaseID()
	content := activityInput(nil, activityStatus{steps: []string{step}, actions: []statusAction{{ID: title}}})
	return append(events, map[string]any{
		"type": "activity.started", "kind": "tool", "title": title, "activity_id": slot.activityID, "content": content,
	})
}

func (slot composition) finish(outcome string) any {
	return map[string]any{"type": "activity.finished", "activity_id": slot.activityID, "outcome": outcome}
}

func (projection *eventProjection) updateComposition(message native.Event) []any {
	i := projection.compositionIndex(message)
	if i < 0 || projection.compositions[i].activityID == "" {
		return nil
	}
	detail := strings.TrimSpace(redact.Text(message.Body))
	if detail == "" {
		return nil
	}
	return []any{map[string]any{
		"type":        "activity.updated",
		"activity_id": projection.compositions[i].activityID,
		"detail":      detail,
	}}
}

func (projection *eventProjection) finishComposition(message native.Event, outcome string) []any {
	i := projection.compositionIndex(message)
	if i < 0 {
		return nil
	}
	finished := projection.compositions[i].finish(outcome)
	projection.compositions = slices.Delete(projection.compositions, i, i+1)
	return []any{finished}
}

func (projection *eventProjection) finishCompositions(outcome string) []any {
	var events []any
	for _, slot := range projection.compositions {
		events = append(events, slot.finish(outcome))
	}
	projection.compositions = nil
	return events
}
