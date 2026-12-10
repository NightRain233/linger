package native

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func piTakeParkedForTest(t *testing.T, contextKey string) *ParkedSession {
	t.Helper()
	session := TakeParkedSession("pi", contextKey)
	if session == nil {
		t.Fatalf("no parked pi session to compact for %s", contextKey)
	}
	if TakeParkedSession("pi", contextKey) != nil {
		t.Fatal("a compacting Pi process stayed in the resident table")
	}
	return session
}

func piEventReused(events []Event) (bool, bool) {
	for _, event := range events {
		if event.Kind == EventStatus && event.ProcessReused != nil {
			return *event.ProcessReused, true
		}
	}
	return false, false
}

func piWriteAgentSettings(t *testing.T, agentDir, content string) {
	t.Helper()
	path := filepath.Join(agentDir, "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func piNewCompactableAgentDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	piWriteAgentSettings(t, dir, `{"compaction":{"keepRecentTokens":0}}`)
	return dir
}

func piWriteProjectSettings(t *testing.T, contextDir, content string) {
	t.Helper()
	path := filepath.Join(contextDir, ".pi", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func piWriteJSONLLines(t *testing.T, path string, lines []map[string]any) {
	t.Helper()
	var buf strings.Builder
	for _, entry := range lines {
		encoded, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(encoded)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(buf.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func piLastJSONLID(t *testing.T, path string) string {
	t.Helper()
	entries, err := piReadSessionEntries(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatalf("no entries in %s", path)
	}
	return entries[len(entries)-1].ID
}

func piAppendJSONLLines(t *testing.T, path string, lines []map[string]any) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, entry := range lines {
		encoded, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(append(encoded, '\n')); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPiCompactionParksTheProcessBack(t *testing.T) {
	instructionsFile := filepath.Join(t.TempDir(), "compact-instructions")
	h := piNewResidentHome(t, map[string]string{
		piResidentCompactInstructionsEnv: instructionsFile,
		"PI_CODING_AGENT_DIR":            piNewCompactableAgentDir(t),
	})
	const sessionID = "pi-compact-park"
	const modelID = "localmodels-library/fixture-model"

	if TakeParkedSession("pi", h.profile.ContextKey) != nil {
		t.Fatal("took a session before any process was parked")
	}

	// An unadopted pre-start has no conversation to compact and must be skipped.
	prestartOut := h.prestart(RunSpec{AssignSessionID: sessionID, Model: modelID})
	if prestartOut.Status != statusCompleted || !prestartOut.Parked {
		t.Fatalf("prestart = %+v", prestartOut)
	}
	if TakeParkedSession("pi", h.profile.ContextKey) != nil {
		t.Fatal("took an unadopted Pi pre-start for compaction")
	}

	// Turn 1 adopts the pre-start and parks a real conversation.
	events1, out1 := h.turn("one", RunSpec{AssignSessionID: sessionID, Model: modelID})
	if out1.Status != statusCompleted {
		t.Fatalf("turn 1 = %+v", out1)
	}
	if reused, ok := piEventReused(events1); !ok || !reused {
		t.Fatalf("turn 1 did not adopt pre-start: events=%+v", events1)
	}
	proc := h.parked(sessionID)
	if proc == nil {
		t.Fatal("turn 1 did not park Pi process")
	}

	// Must not take from another context or another runtime.
	if TakeParkedSession("pi", "ctx-other") != nil || TakeParkedSession("claude", h.profile.ContextKey) != nil {
		t.Fatal("took a Pi process parked for another Context or Runtime")
	}

	session := piTakeParkedForTest(t, h.profile.ContextKey)
	var preparedModel string
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	result := session.CompactWithPrepare(ctx, "  keep open questions  ", func(_ context.Context, gotModel string) error {
		preparedModel = gotModel
		return nil
	})
	if result.Outcome != "compacted" || result.PreTokens == nil || *result.PreTokens != 32100 || result.Reason != "" {
		t.Fatalf("compaction = %+v", result)
	}
	if preparedModel != modelID {
		t.Fatalf("prepare modelID = %q, want %q", preparedModel, modelID)
	}
	gotInstructions, err := os.ReadFile(instructionsFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotInstructions) != "keep open questions" {
		t.Fatalf("customInstructions = %q, want %q", string(gotInstructions), "keep open questions")
	}
	if h.parked(sessionID) != proc {
		t.Fatal("compacted Pi process was not parked back")
	}

	// Turn 2 reuses the compacted process with a single spawn overall.
	events2, out2 := h.turn("two", RunSpec{ResumeID: sessionID, Model: modelID})
	reused, ok := piEventReused(events2)
	if out2.Status != statusCompleted || !ok || !reused || h.lines("spawn") != 1 {
		t.Fatalf("turn 2 = %+v reused=(%v,%v) spawns=%d", out2, reused, ok, h.lines("spawn"))
	}
}

func TestPiCompactionSmallSessionUnderDefaultBudgetSkipsPrepareAndCompact(t *testing.T) {
	// Default keepRecentTokens (20000) is far larger than a short turn.
	h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": t.TempDir()})
	const sessionID = "pi-compact-small"
	proc := h.createParked(sessionID, RunSpec{})

	var prepareCalls atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "summarize", func(context.Context, string) error {
		prepareCalls.Add(1)
		return nil
	})
	if result.Outcome != "nothing_to_compact" || result.PreTokens != nil || result.Reason != "" {
		t.Fatalf("small session compaction = %+v, want nothing_to_compact", result)
	}
	if prepareCalls.Load() != 0 || h.lines("compact") != 0 {
		t.Fatalf("prepareCalls=%d compacts=%d, want 0/0", prepareCalls.Load(), h.lines("compact"))
	}
	if h.parked(sessionID) != proc {
		t.Fatal("small session process was not parked back")
	}

	events, out := h.turn("next", RunSpec{ResumeID: sessionID})
	reused, ok := piEventReused(events)
	if out.Status != statusCompleted || !ok || !reused || h.lines("spawn") != 1 {
		t.Fatalf("turn after small nothing_to_compact = %+v reused=(%v,%v) spawns=%d", out, reused, ok, h.lines("spawn"))
	}
}

func TestPiCompactionIgnoresProjectSettings(t *testing.T) {
	const modelID = "localmodels-library/fixture-model"

	t.Run("project keepRecentTokens zero does not override default 20000", func(t *testing.T) {
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": t.TempDir()})
		piWriteProjectSettings(t, h.dir, `{
			"compaction": {
				"keepRecentTokens": 0,
				"modelOverrides": {
					"localmodels-library/fixture-model": { "keepRecentTokens": 0 }
				}
			}
		}`)
		const sessionID = "pi-compact-ignore-project-zero"
		proc := h.createParked(sessionID, RunSpec{Model: modelID})

		var prepareCalls atomic.Int32
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "summarize", func(context.Context, string) error {
			prepareCalls.Add(1)
			return nil
		})
		if result.Outcome != "nothing_to_compact" || result.PreTokens != nil || result.Reason != "" {
			t.Fatalf("compaction = %+v, want nothing_to_compact", result)
		}
		if prepareCalls.Load() != 0 || h.lines("compact") != 0 {
			t.Fatalf("prepareCalls=%d compacts=%d, want 0/0", prepareCalls.Load(), h.lines("compact"))
		}
		if h.parked(sessionID) != proc {
			t.Fatal("process was not parked back when project settings were ignored")
		}
	})

	t.Run("project keepRecentTokens zero does not override global agent settings", func(t *testing.T) {
		agentDir := t.TempDir()
		piWriteAgentSettings(t, agentDir, `{"compaction":{"keepRecentTokens":5000}}`)
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": agentDir})
		piWriteProjectSettings(t, h.dir, `{"compaction":{"keepRecentTokens":0}}`)
		const sessionID = "pi-compact-ignore-project-over-global"
		proc := h.createParked(sessionID, RunSpec{Model: modelID})

		var prepareCalls atomic.Int32
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", func(context.Context, string) error {
			prepareCalls.Add(1)
			return nil
		})
		if result.Outcome != "nothing_to_compact" || prepareCalls.Load() != 0 || h.lines("compact") != 0 {
			t.Fatalf("compaction = %+v prepareCalls=%d compacts=%d", result, prepareCalls.Load(), h.lines("compact"))
		}
		if h.parked(sessionID) != proc {
			t.Fatal("process was not parked back when global budget exceeded session size")
		}
	})

	t.Run("large project keepRecentTokens does not block global zero budget", func(t *testing.T) {
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": piNewCompactableAgentDir(t)})
		piWriteProjectSettings(t, h.dir, `{
			"compaction": {
				"keepRecentTokens": 999999,
				"modelOverrides": {
					"localmodels-library/fixture-model": { "keepRecentTokens": 999999 }
				}
			}
		}`)
		const sessionID = "pi-compact-ignore-project-large"
		proc := h.createParked(sessionID, RunSpec{Model: modelID})

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", nil)
		if result.Outcome != "compacted" || h.lines("compact") != 1 {
			t.Fatalf("compaction = %+v compacts=%d, want compacted/1", result, h.lines("compact"))
		}
		if h.parked(sessionID) != proc {
			t.Fatal("process was not parked back after compacting under global zero budget")
		}
	})
}

func TestPiCompactionSnapshotsSettingsAtLaunch(t *testing.T) {
	t.Run("global keepRecentTokens edit from 20000 to 0 retires parked process", func(t *testing.T) {
		agentDir := t.TempDir()
		piWriteAgentSettings(t, agentDir, `{"compaction":{"keepRecentTokens":20000}}`)
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": agentDir})
		const sessionID = "pi-compact-stale-20000-to-0"
		h.createParked(sessionID, RunSpec{})

		// Mutate global settings.json after Pi has already launched and parked.
		piWriteAgentSettings(t, agentDir, `{"compaction":{"keepRecentTokens":0}}`)

		var prepareCalls atomic.Int32
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", func(context.Context, string) error {
			prepareCalls.Add(1)
			return nil
		})
		if result.Outcome != "no_process" || prepareCalls.Load() != 0 || h.lines("compact") != 0 {
			t.Fatalf("compaction = %+v prepareCalls=%d compacts=%d, want no_process/0/0", result, prepareCalls.Load(), h.lines("compact"))
		}
		if h.parked(sessionID) != nil {
			t.Fatal("stale parked process was not retired")
		}
	})

	t.Run("global keepRecentTokens edit from 0 to 20000 retires parked process", func(t *testing.T) {
		agentDir := t.TempDir()
		piWriteAgentSettings(t, agentDir, `{"compaction":{"keepRecentTokens":0}}`)
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": agentDir})
		const sessionID = "pi-compact-stale-0-to-20000"
		h.createParked(sessionID, RunSpec{})

		piWriteAgentSettings(t, agentDir, `{"compaction":{"keepRecentTokens":20000}}`)

		var prepareCalls atomic.Int32
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", func(context.Context, string) error {
			prepareCalls.Add(1)
			return nil
		})
		if result.Outcome != "no_process" || prepareCalls.Load() != 0 || h.lines("compact") != 0 {
			t.Fatalf("compaction = %+v prepareCalls=%d compacts=%d, want no_process/0/0", result, prepareCalls.Load(), h.lines("compact"))
		}
		if h.parked(sessionID) != nil {
			t.Fatal("stale parked process was not retired")
		}
	})

	t.Run("modelOverrides reload before compaction retires parked process", func(t *testing.T) {
		const modelID = "localmodels-library/fixture-model"
		agentDir := t.TempDir()
		piWriteAgentSettings(t, agentDir, `{"compaction":{"modelOverrides":{"localmodels-library/fixture-model":{"reserveTokens":8192,"keepRecentTokens":4096}}}}`)
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": agentDir})
		const sessionID = "pi-compact-stale-override-before"
		h.createParked(sessionID, RunSpec{Model: modelID})

		// Simulate a 32K -> 16K reload updating modelOverrides after launch.
		piWriteAgentSettings(t, agentDir, `{"compaction":{"modelOverrides":{"localmodels-library/fixture-model":{"reserveTokens":6144,"keepRecentTokens":2048}}}}`)

		var prepareCalls atomic.Int32
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", func(context.Context, string) error {
			prepareCalls.Add(1)
			return nil
		})
		if result.Outcome != "no_process" || prepareCalls.Load() != 0 || h.lines("compact") != 0 {
			t.Fatalf("compaction = %+v prepareCalls=%d compacts=%d, want no_process/0/0", result, prepareCalls.Load(), h.lines("compact"))
		}
		if h.parked(sessionID) != nil {
			t.Fatal("stale parked process was not retired")
		}
	})

	t.Run("modelOverrides reload during prepare retires parked process", func(t *testing.T) {
		const modelID = "localmodels-library/fixture-model"
		agentDir := t.TempDir()
		piWriteAgentSettings(t, agentDir, `{"compaction":{"modelOverrides":{"localmodels-library/fixture-model":{"reserveTokens":8192,"keepRecentTokens":4096}}}}`)
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": agentDir})
		const sessionID = "pi-compact-stale-override-prepare"
		h.createParked(sessionID, RunSpec{Model: modelID})

		sessionFile := filepath.Join(h.sessionDir(sessionID), "fixture_"+sessionID+".jsonl")
		parent := piLastJSONLID(t, sessionFile)
		piAppendJSONLLines(t, sessionFile, []map[string]any{
			{
				"type":     "message",
				"id":       "u-32k",
				"parentId": parent,
				"message":  map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": strings.Repeat("u", 20000)}}},
			},
			{
				"type":     "message",
				"id":       "a-32k",
				"parentId": "u-32k",
				"message":  map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": strings.Repeat("a", 20000)}}},
			},
		})

		var prepareCalls atomic.Int32
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", func(context.Context, string) error {
			prepareCalls.Add(1)
			piWriteAgentSettings(t, agentDir, `{"compaction":{"modelOverrides":{"localmodels-library/fixture-model":{"reserveTokens":6144,"keepRecentTokens":2048}}}}`)
			return nil
		})
		if result.Outcome != "no_process" || prepareCalls.Load() != 1 || h.lines("compact") != 0 {
			t.Fatalf("compaction = %+v prepareCalls=%d compacts=%d, want no_process/1/0", result, prepareCalls.Load(), h.lines("compact"))
		}
		if h.parked(sessionID) != nil {
			t.Fatal("stale parked process was not retired after prepare updated overrides")
		}
	})

	t.Run("unrelated model override edit leaves parked process compactable", func(t *testing.T) {
		const modelID = "localmodels-library/fixture-model"
		agentDir := t.TempDir()
		piWriteAgentSettings(t, agentDir, `{
			"compaction": {
				"keepRecentTokens": 0,
				"modelOverrides": {
					"localmodels-library/fixture-model": { "reserveTokens": 8192, "keepRecentTokens": 0 },
					"other/model": { "reserveTokens": 8192, "keepRecentTokens": 4096 }
				}
			}
		}`)
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": agentDir})
		const sessionID = "pi-compact-unrelated-override"
		proc := h.createParked(sessionID, RunSpec{Model: modelID})

		piWriteAgentSettings(t, agentDir, `{
			"compaction": {
				"keepRecentTokens": 0,
				"modelOverrides": {
					"localmodels-library/fixture-model": { "reserveTokens": 8192, "keepRecentTokens": 0 },
					"other/model": { "reserveTokens": 6144, "keepRecentTokens": 2048 }
				}
			}
		}`)

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", nil)
		if result.Outcome != "compacted" || h.lines("compact") != 1 {
			t.Fatalf("compaction = %+v compacts=%d, want compacted/1", result, h.lines("compact"))
		}
		if h.parked(sessionID) != proc {
			t.Fatal("process was not parked back after unrelated model override changed")
		}
	})

	t.Run("models.json edit retires parked process before compacting", func(t *testing.T) {
		const modelID = "localmodels-lib-qwen-4b/Qwen-4B"
		agentDir := t.TempDir()
		piWriteAgentSettings(t, agentDir, `{"compaction":{"keepRecentTokens":0}}`)
		modelsPath := filepath.Join(agentDir, "models.json")
		if err := os.WriteFile(modelsPath, []byte(`{"providers":{"localmodels-lib-qwen-4b":{"baseUrl":"http://127.0.0.1:18100/v1"}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": agentDir})
		const sessionID = "pi-compact-models-changed"
		h.createParked(sessionID, RunSpec{Model: modelID})

		// Simulate local model reload moving to a new loopback port.
		if err := os.WriteFile(modelsPath, []byte(`{"providers":{"localmodels-lib-qwen-4b":{"baseUrl":"http://127.0.0.1:18999/v1"}}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", nil)
		if result.Outcome != "no_process" || h.lines("compact") != 0 {
			t.Fatalf("compaction = %+v compacts=%d, want no_process/0", result, h.lines("compact"))
		}
		if h.parked(sessionID) != nil {
			t.Fatal("stale parked process was not retired after models.json changed")
		}
	})

	t.Run("models.json edit during prepare retires parked process before compacting", func(t *testing.T) {
		const modelID = "localmodels-lib-qwen-4b/Qwen-4B"
		agentDir := t.TempDir()
		piWriteAgentSettings(t, agentDir, `{"compaction":{"keepRecentTokens":0}}`)
		modelsPath := filepath.Join(agentDir, "models.json")
		if err := os.WriteFile(modelsPath, []byte(`{"providers":{"localmodels-lib-qwen-4b":{"baseUrl":"http://127.0.0.1:18100/v1"}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": agentDir})
		const sessionID = "pi-compact-models-changed-during-prepare"
		h.createParked(sessionID, RunSpec{Model: modelID})

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", func(context.Context, string) error {
			// Simulate ensureLocalModel / ensureModelGateway rewriting models.json
			// during prepare (for example after reloading a local model onto a new port).
			return os.WriteFile(modelsPath, []byte(`{"providers":{"localmodels-lib-qwen-4b":{"baseUrl":"http://127.0.0.1:19001/v1"}}}`), 0o600)
		})
		if result.Outcome != "no_process" || h.lines("compact") != 0 {
			t.Fatalf("compaction = %+v compacts=%d, want no_process/0", result, h.lines("compact"))
		}
		if h.parked(sessionID) != nil {
			t.Fatal("stale parked process was not retired after prepare updated models.json")
		}
	})
}

func TestPiCompactionPostCompactionMetadataReturnsNothingToCompact(t *testing.T) {
	h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": piNewCompactableAgentDir(t)})
	const sessionID = "pi-compact-post-meta"
	proc := h.createParked(sessionID, RunSpec{})

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	first := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", nil)
	if first.Outcome != "compacted" || h.lines("compact") != 1 {
		t.Fatalf("first = %+v compacts=%d", first, h.lines("compact"))
	}

	// Append non-message metadata entries after the compaction entry so the
	// last JSONL line is not type "compaction", yet zero new context messages exist.
	sessionFile := filepath.Join(h.sessionDir(sessionID), "fixture_"+sessionID+".jsonl")
	parent := piLastJSONLID(t, sessionFile)
	piAppendJSONLLines(t, sessionFile, []map[string]any{
		{"type": "thinking_level_change", "id": "meta-1", "parentId": parent, "thinkingLevel": "high"},
		{"type": "model_change", "id": "meta-2", "parentId": "meta-1", "provider": "p", "modelId": "m"},
		{"type": "session_info", "id": "meta-3", "parentId": "meta-2", "name": "renamed"},
		{"type": "label", "id": "meta-4", "parentId": "meta-3", "targetId": parent, "label": "checkpoint"},
		{"type": "usage", "id": "meta-5", "parentId": "meta-4", "tokens": 100},
		{"type": "custom", "id": "meta-6", "parentId": "meta-5", "customType": "note", "data": map[string]any{"k": "v"}},
	})

	var prepareCalls atomic.Int32
	second := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", func(context.Context, string) error {
		prepareCalls.Add(1)
		return nil
	})
	if second.Outcome != "nothing_to_compact" || second.PreTokens != nil || second.Reason != "" {
		t.Fatalf("post-metadata compaction = %+v, want nothing_to_compact", second)
	}
	if prepareCalls.Load() != 0 || h.lines("compact") != 1 {
		t.Fatalf("prepareCalls=%d compacts=%d, want 0/1", prepareCalls.Load(), h.lines("compact"))
	}
	if h.parked(sessionID) != proc {
		t.Fatal("process was not parked back after post-metadata nothing_to_compact")
	}
}

func TestPiCompactionNothingToCompactWhenAlreadyCompactedOrEmpty(t *testing.T) {
	t.Run("already compacted", func(t *testing.T) {
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": piNewCompactableAgentDir(t)})
		const sessionID = "pi-compact-repeat"
		proc := h.createParked(sessionID, RunSpec{})

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		first := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "summarize", nil)
		if first.Outcome != "compacted" || h.lines("compact") != 1 {
			t.Fatalf("first = %+v compacts=%d", first, h.lines("compact"))
		}

		var prepareCalls atomic.Int32
		second := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "summarize again", func(context.Context, string) error {
			prepareCalls.Add(1)
			return nil
		})
		if second.Outcome != "nothing_to_compact" || second.PreTokens != nil || second.Reason != "" {
			t.Fatalf("second = %+v, want nothing_to_compact", second)
		}
		if prepareCalls.Load() != 0 || h.lines("compact") != 1 {
			t.Fatalf("prepareCalls=%d compacts=%d, want 0/1", prepareCalls.Load(), h.lines("compact"))
		}
		if h.parked(sessionID) != proc {
			t.Fatal("process was not parked back after nothing_to_compact")
		}

		events, out := h.turn("after", RunSpec{ResumeID: sessionID})
		reused, ok := piEventReused(events)
		if out.Status != statusCompleted || !ok || !reused || h.lines("spawn") != 1 {
			t.Fatalf("turn after nothing_to_compact = %+v reused=(%v,%v) spawns=%d", out, reused, ok, h.lines("spawn"))
		}
	})

	t.Run("already compacted after long transcript line", func(t *testing.T) {
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": piNewCompactableAgentDir(t)})
		const sessionID = "pi-compact-long-line"
		h.createParked(sessionID, RunSpec{})

		sessionFile := filepath.Join(h.sessionDir(sessionID), "fixture_"+sessionID+".jsonl")
		parent := piLastJSONLID(t, sessionFile)
		piAppendJSONLLines(t, sessionFile, []map[string]any{
			{
				"type":     "message",
				"id":       "long-1",
				"parentId": parent,
				"message":  map[string]any{"role": "toolResult", "content": []any{map[string]any{"type": "text", "text": strings.Repeat("x", 128<<10)}}},
			},
			{
				"type":             "compaction",
				"id":               "comp-long",
				"parentId":         "long-1",
				"summary":          "done",
				"firstKeptEntryId": "long-1",
				"tokensBefore":     40000,
			},
		})

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", nil)
		if result.Outcome != "nothing_to_compact" || h.lines("compact") != 0 {
			t.Fatalf("result = %+v compacts=%d", result, h.lines("compact"))
		}
	})

	t.Run("messageCount zero", func(t *testing.T) {
		h := piNewResidentHome(t, map[string]string{
			piResidentMessageCountEnv: "0",
			"PI_CODING_AGENT_DIR":     piNewCompactableAgentDir(t),
		})
		const sessionID = "pi-compact-empty"
		proc := h.createParked(sessionID, RunSpec{})

		var prepareCalls atomic.Int32
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "ignored", func(context.Context, string) error {
			prepareCalls.Add(1)
			return nil
		})
		if result.Outcome != "nothing_to_compact" || result.PreTokens != nil || prepareCalls.Load() != 0 || h.lines("compact") != 0 {
			t.Fatalf("empty session compaction = %+v prepareCalls=%d compacts=%d", result, prepareCalls.Load(), h.lines("compact"))
		}
		if h.parked(sessionID) != proc {
			t.Fatal("process was not parked back after empty nothing_to_compact")
		}

		events, out := h.turn("after", RunSpec{ResumeID: sessionID})
		reused, ok := piEventReused(events)
		if out.Status != statusCompleted || !ok || !reused || h.lines("spawn") != 1 {
			t.Fatalf("turn after empty nothing_to_compact = %+v reused=(%v,%v) spawns=%d", out, reused, ok, h.lines("spawn"))
		}
	})
}

func TestPiCompactionCancelAbortsAndRetires(t *testing.T) {
	h := piNewResidentHome(t, map[string]string{
		piResidentCompactModeEnv: "hang",
		"PI_CODING_AGENT_DIR":    piNewCompactableAgentDir(t),
	})
	const sessionID = "pi-compact-cancel"
	proc := h.createParked(sessionID, RunSpec{})

	session := piTakeParkedForTest(t, h.profile.ContextKey)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan CompactResult, 1)
	go func() { done <- session.CompactWithPrepare(ctx, "slow", nil) }()

	awaitTrue(t, "Pi compact RPC started", 10*time.Second, func() bool { return h.lines("compact") == 1 })
	cancel()

	select {
	case result := <-done:
		if result.Outcome != "canceled" {
			t.Fatalf("canceled compaction = %+v", result)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("canceled Pi compaction did not return")
	}

	if h.lines("abort") != 1 {
		t.Fatalf("abort count = %d, want 1", h.lines("abort"))
	}
	if !piProcessGone(proc.pid) {
		t.Fatalf("canceled Pi process pid %d is still alive after Compact returned", proc.pid)
	}
	if TakeParkedSession("pi", h.profile.ContextKey) != nil {
		t.Fatal("canceled Pi process remained parked")
	}
	h.assertLockFree(sessionID)

	events, out := h.turn("two", RunSpec{ResumeID: sessionID})
	reused, ok := piEventReused(events)
	if out.Status != statusCompleted || !ok || reused || h.lines("spawn") != 2 {
		t.Fatalf("turn after canceled compaction = %+v reused=(%v,%v) spawns=%d", out, reused, ok, h.lines("spawn"))
	}
}

func TestPiCompactionFailureBehavior(t *testing.T) {
	t.Run("clean RPC rejection while still idle parks healthy process back", func(t *testing.T) {
		h := piNewResidentHome(t, map[string]string{
			piResidentCompactModeEnv: "fail",
			"PI_CODING_AGENT_DIR":    piNewCompactableAgentDir(t),
		})
		const sessionID = "pi-compact-fail-idle"
		proc := h.createParked(sessionID, RunSpec{})

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", nil)
		if result.Outcome != "failed" || !strings.Contains(result.Reason, "fixture compaction rejected") {
			t.Fatalf("rejected compaction = %+v", result)
		}
		if h.parked(sessionID) != proc {
			t.Fatal("healthy Pi process was not parked back after clean RPC rejection")
		}
		if piProcessGone(proc.pid) {
			t.Fatalf("healthy Pi process pid %d exited after clean RPC rejection", proc.pid)
		}

		events, out := h.turn("two", RunSpec{ResumeID: sessionID})
		reused, ok := piEventReused(events)
		if out.Status != statusCompleted || !ok || !reused || h.lines("spawn") != 1 {
			t.Fatalf("turn after clean RPC rejection = %+v reused=(%v,%v) spawns=%d", out, reused, ok, h.lines("spawn"))
		}
	})

	t.Run("transport EOF during compact retires process", func(t *testing.T) {
		h := piNewResidentHome(t, map[string]string{
			piResidentCompactModeEnv: "exit",
			"PI_CODING_AGENT_DIR":    piNewCompactableAgentDir(t),
		})
		const sessionID = "pi-compact-eof"
		proc := h.createParked(sessionID, RunSpec{})

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", nil)
		if result.Outcome != "failed" || result.Reason == "" {
			t.Fatalf("EOF compaction = %+v", result)
		}
		if !piProcessGone(proc.pid) {
			t.Fatalf("EOF Pi process pid %d is still alive after CompactWithPrepare returned", proc.pid)
		}
		if TakeParkedSession("pi", h.profile.ContextKey) != nil {
			t.Fatal("EOF Pi process remained parked")
		}
		h.assertLockFree(sessionID)

		events, out := h.turn("two", RunSpec{ResumeID: sessionID})
		reused, ok := piEventReused(events)
		if out.Status != statusCompleted || !ok || reused || h.lines("spawn") != 2 {
			t.Fatalf("turn after EOF compaction = %+v reused=(%v,%v) spawns=%d", out, reused, ok, h.lines("spawn"))
		}
	})

	t.Run("clean RPC rejection while non-idle retires process", func(t *testing.T) {
		h := piNewResidentHome(t, map[string]string{
			piResidentCompactModeEnv: "fail_streaming",
			"PI_CODING_AGENT_DIR":    piNewCompactableAgentDir(t),
		})
		const sessionID = "pi-compact-fail-streaming"
		proc := h.createParked(sessionID, RunSpec{})

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", nil)
		if result.Outcome != "failed" || !strings.Contains(result.Reason, "fixture compaction rejected") {
			t.Fatalf("non-idle rejected compaction = %+v", result)
		}
		if !piProcessGone(proc.pid) {
			t.Fatalf("non-idle rejected Pi process pid %d is still alive", proc.pid)
		}
		if TakeParkedSession("pi", h.profile.ContextKey) != nil {
			t.Fatal("non-idle rejected Pi process remained parked")
		}
		h.assertLockFree(sessionID)

		events, out := h.turn("two", RunSpec{ResumeID: sessionID})
		reused, ok := piEventReused(events)
		if out.Status != statusCompleted || !ok || reused || h.lines("spawn") != 2 {
			t.Fatalf("turn after non-idle rejected compaction = %+v reused=(%v,%v) spawns=%d", out, reused, ok, h.lines("spawn"))
		}
	})
}

func TestPiCompactionFenceInvalidationRetires(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "release-compact")
	h := piNewResidentHome(t, map[string]string{
		piResidentCompactModeEnv: "wait_file:" + gate,
		"PI_CODING_AGENT_DIR":    piNewCompactableAgentDir(t),
	})
	const sessionID = "pi-compact-fence"
	proc := h.createParked(sessionID, RunSpec{})

	session := piTakeParkedForTest(t, h.profile.ContextKey)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	done := make(chan CompactResult, 1)
	go func() { done <- session.CompactWithPrepare(ctx, "keep decisions", nil) }()

	awaitTrue(t, "Pi compact RPC started", 10*time.Second, func() bool { return h.lines("compact") == 1 })

	// Invalidate the Context's release fence while compaction is in flight.
	if _, err := StopParkedResidentsForContext(h.profile.ContextKey); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}

	select {
	case result := <-done:
		if result.Outcome != "compacted" || result.PreTokens == nil || *result.PreTokens != 32100 {
			t.Fatalf("fence-invalidated compaction = %+v", result)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("fence-invalidated Pi compaction did not return")
	}

	if h.parked(sessionID) != nil || TakeParkedSession("pi", h.profile.ContextKey) != nil {
		t.Fatal("fence-invalidated Pi process was parked back")
	}
	if !piProcessGone(proc.pid) {
		t.Fatalf("fence-invalidated Pi process pid %d survived", proc.pid)
	}
	h.assertLockFree(sessionID)
}

func TestPiCompactionPrepareOrderingAndErrors(t *testing.T) {
	t.Run("prepare skipped when process is not idle", func(t *testing.T) {
		streamingFlag := filepath.Join(t.TempDir(), "streaming")
		h := piNewResidentHome(t, map[string]string{
			piResidentStreamingFileEnv: streamingFlag,
			"PI_CODING_AGENT_DIR":      piNewCompactableAgentDir(t),
		})
		const sessionID = "pi-compact-not-idle"
		proc := h.createParked(sessionID, RunSpec{})

		if err := os.WriteFile(streamingFlag, []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		var prepareCalls atomic.Int32
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", func(context.Context, string) error {
			prepareCalls.Add(1)
			return nil
		})
		if result.Outcome != "failed" || !strings.Contains(result.Reason, "not idle") {
			t.Fatalf("non-idle compaction = %+v", result)
		}
		if prepareCalls.Load() != 0 || h.lines("compact") != 0 || !piProcessGone(proc.pid) {
			t.Fatalf("prepareCalls=%d compacts=%d gone=%v", prepareCalls.Load(), h.lines("compact"), piProcessGone(proc.pid))
		}
	})

	t.Run("prepare skipped on pre-canceled ctx", func(t *testing.T) {
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": piNewCompactableAgentDir(t)})
		const sessionID = "pi-compact-precancel"
		proc := h.createParked(sessionID, RunSpec{})

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var prepareCalls atomic.Int32
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", func(context.Context, string) error {
			prepareCalls.Add(1)
			return nil
		})
		if result.Outcome != "canceled" || prepareCalls.Load() != 0 || h.lines("compact") != 0 || !piProcessGone(proc.pid) {
			t.Fatalf("precanceled = %+v prepareCalls=%d compacts=%d gone=%v", result, prepareCalls.Load(), h.lines("compact"), piProcessGone(proc.pid))
		}
		h.assertLockFree(sessionID)
	})

	t.Run("prepare receives modelID observed from get_state", func(t *testing.T) {
		const stateModel = "localmodels-library/qwen3-4b"
		h := piNewResidentHome(t, map[string]string{
			piResidentStateModelEnv: stateModel,
			"PI_CODING_AGENT_DIR":   piNewCompactableAgentDir(t),
		})
		const sessionID = "pi-compact-state-model"
		h.createParked(sessionID, RunSpec{})

		var gotModel string
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", func(_ context.Context, modelID string) error {
			gotModel = modelID
			return nil
		})
		if result.Outcome != "compacted" || gotModel != stateModel {
			t.Fatalf("result=%+v gotModel=%q, want compacted with %q", result, gotModel, stateModel)
		}
	})

	t.Run("non-canceled prepare error parks untouched process back or retires on invalidated fence", func(t *testing.T) {
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": piNewCompactableAgentDir(t)})
		const sessionID = "pi-compact-prepare-err"
		proc := h.createParked(sessionID, RunSpec{})

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		first := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", func(context.Context, string) error {
			return errors.New("gateway down")
		})
		if first.Outcome != "failed" || !strings.Contains(first.Reason, "gateway down") || h.lines("compact") != 0 {
			t.Fatalf("first prepare error = %+v compacts=%d", first, h.lines("compact"))
		}
		if h.parked(sessionID) != proc {
			t.Fatal("untouched Pi process was not parked back after non-canceled prepare error")
		}

		// When the fence is invalidated during prepare, the process must retire instead of parking.
		second := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", func(context.Context, string) error {
			_, err := StopParkedResidentsForContext(h.profile.ContextKey)
			if err != nil {
				t.Error(err)
			}
			return errors.New("model load failed")
		})
		if second.Outcome != "failed" || !strings.Contains(second.Reason, "model load failed") || h.lines("compact") != 0 {
			t.Fatalf("second prepare error = %+v compacts=%d", second, h.lines("compact"))
		}
		if h.parked(sessionID) != nil || !piProcessGone(proc.pid) {
			t.Fatal("fence-invalidated Pi process was not retired after prepare error")
		}
		h.assertLockFree(sessionID)
	})

	t.Run("canceled ctx during prepare retires process without calling compact", func(t *testing.T) {
		h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": piNewCompactableAgentDir(t)})
		const sessionID = "pi-compact-prepare-cancel"
		proc := h.createParked(sessionID, RunSpec{})

		ctx, cancel := context.WithCancel(t.Context())
		result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", func(prepareCtx context.Context, _ string) error {
			cancel()
			<-prepareCtx.Done()
			return prepareCtx.Err()
		})
		if result.Outcome != "canceled" || h.lines("compact") != 0 {
			t.Fatalf("prepare cancel = %+v compacts=%d", result, h.lines("compact"))
		}
		if h.parked(sessionID) != nil || !piProcessGone(proc.pid) {
			t.Fatal("Pi process was not retired after prepare cancellation")
		}
		h.assertLockFree(sessionID)
	})
}

func TestPiResolveKeepRecentTokensPrecedence(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if got := piAgentDirFromEnv([]string{"HOME=" + home}); got != "" {
		t.Fatalf("default agentDir = %q, want empty (never fall back to ~/.pi/agent)", got)
	}
	if got := piAgentDirFromEnv([]string{"HOME=" + home, "PI_CODING_AGENT_DIR=~/custom-pi"}); got != filepath.Join(home, "custom-pi") {
		t.Fatalf("tilde agentDir = %q", got)
	}

	// Default 20000 when agentDir is empty or has no settings.json.
	if got := piResolveKeepRecentTokens(piLoadCompactionSettings(""), "provider/model-a"); got != 20000 {
		t.Fatalf("empty agentDir keepRecentTokens = %d, want 20000", got)
	}
	agentDir := t.TempDir()
	if got := piResolveKeepRecentTokens(piLoadCompactionSettings(agentDir), "provider/model-a"); got != 20000 {
		t.Fatalf("default keepRecentTokens = %d, want 20000", got)
	}

	// Malformed settings.json falls back safely to default.
	piWriteAgentSettings(t, agentDir, "{not-json")
	if got := piResolveKeepRecentTokens(piLoadCompactionSettings(agentDir), "provider/model-a"); got != 20000 {
		t.Fatalf("malformed keepRecentTokens = %d, want 20000", got)
	}

	// Global settings (with UTF-8 BOM), modelOverrides, explicit 0, and invalid value fallback.
	piWriteAgentSettings(t, agentDir, "\xef\xbb\xbf"+`{
		"compaction": {
			"keepRecentTokens": 12000,
			"modelOverrides": {
				"provider/model-a": { "keepRecentTokens": 6000 },
				"provider/model-zero": { "keepRecentTokens": 0 },
				"provider/model-neg": { "keepRecentTokens": -5 },
				"provider/model-str": { "keepRecentTokens": "100" }
			}
		}
	}`)
	settings := piLoadCompactionSettings(agentDir)
	if got := piResolveKeepRecentTokens(settings, "provider/other"); got != 12000 {
		t.Fatalf("global keepRecentTokens = %d, want 12000", got)
	}
	if got := piResolveKeepRecentTokens(settings, "provider/model-a"); got != 6000 {
		t.Fatalf("global modelOverride = %d, want 6000", got)
	}
	if got := piResolveKeepRecentTokens(settings, "provider/model-zero"); got != 0 {
		t.Fatalf("global explicit 0 modelOverride = %d, want 0", got)
	}
	if got := piResolveKeepRecentTokens(settings, "provider/model-neg"); got != 12000 {
		t.Fatalf("negative modelOverride fell back to %d, want 12000", got)
	}
	if got := piResolveKeepRecentTokens(settings, "provider/model-str"); got != 12000 {
		t.Fatalf("non-numeric modelOverride fell back to %d, want 12000", got)
	}
	if got := piResolveKeepRecentTokens(settings, ""); got != 12000 {
		t.Fatalf("empty modelID keepRecentTokens = %d, want 12000", got)
	}

	// Explicit global compaction.keepRecentTokens = 0 overrides default.
	piWriteAgentSettings(t, agentDir, `{"compaction":{"keepRecentTokens":0}}`)
	if got := piResolveKeepRecentTokens(piLoadCompactionSettings(agentDir), "provider/other"); got != 0 {
		t.Fatalf("global explicit 0 keepRecentTokens = %d, want 0", got)
	}
}

func TestPiSessionCanCompactStructuralCases(t *testing.T) {
	header := map[string]any{"type": "session", "version": 3, "id": "sess-1", "cwd": "/tmp"}
	msg := func(id, parent, role, text string) map[string]any {
		entry := map[string]any{
			"type": "message",
			"id":   id,
			"message": map[string]any{
				"role":    role,
				"content": []any{map[string]any{"type": "text", "text": text}},
			},
		}
		if parent != "" {
			entry["parentId"] = parent
		}
		return entry
	}

	t.Run("split turn cuts at assistant and summarizes user prefix", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "split.jsonl")
		// 400 chars = 100 tokens on assistant; keepRecentTokens = 80 cuts at m2 (assistant),
		// splitting turn [m1, m2] so turnPrefixMessages contains m1 (user).
		piWriteJSONLLines(t, path, []map[string]any{
			header,
			msg("m1", "", "user", "hello"),
			msg("m2", "m1", "assistant", strings.Repeat("a", 400)),
		})
		can, err := piSessionCanCompact(path, 80)
		if err != nil || !can {
			t.Fatalf("split turn = (%v, %v), want (true, nil)", can, err)
		}
		// Under a larger budget (200 tokens), cut falls back to m1 (user) with nothing before it.
		canSmall, err := piSessionCanCompact(path, 200)
		if err != nil || canSmall {
			t.Fatalf("under budget = (%v, %v), want (false, nil)", canSmall, err)
		}
	})

	t.Run("toolResult is never a cut point", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tool-result.jsonl")
		// Huge toolResult exceeds budget on its own; cut point falls back to m2 (assistant),
		// splitting the turn and summarizing m1 (user).
		piWriteJSONLLines(t, path, []map[string]any{
			header,
			msg("m1", "", "user", "run ls"),
			{
				"type":     "message",
				"id":       "m2",
				"parentId": "m1",
				"message": map[string]any{
					"role":    "assistant",
					"content": []any{map[string]any{"type": "toolCall", "name": "bash", "arguments": map[string]any{"command": "ls"}}},
				},
			},
			msg("m3", "m2", "toolResult", strings.Repeat("o", 1200)),
		})
		can, err := piSessionCanCompact(path, 200)
		if err != nil || !can {
			t.Fatalf("toolResult split turn = (%v, %v), want (true, nil)", can, err)
		}

		// Without a preceding user/turn entry, assistant + huge toolResult has nothing before m1.
		pathNoPrefix := filepath.Join(t.TempDir(), "tool-result-only.jsonl")
		piWriteJSONLLines(t, pathNoPrefix, []map[string]any{
			header,
			{
				"type": "message",
				"id":   "m1",
				"message": map[string]any{
					"role":    "assistant",
					"content": []any{map[string]any{"type": "toolCall", "name": "bash", "arguments": map[string]any{"command": "ls"}}},
				},
			},
			msg("m2", "m1", "toolResult", strings.Repeat("o", 1200)),
		})
		canNoPrefix, err := piSessionCanCompact(pathNoPrefix, 200)
		if err != nil || canNoPrefix {
			t.Fatalf("assistant+toolResult only = (%v, %v), want (false, nil)", canNoPrefix, err)
		}
	})

	t.Run("context_edit omission and replacement", func(t *testing.T) {
		// Omitting m2 shrinks total tokens below keepRecentTokens -> not compactable.
		pathOmit := filepath.Join(t.TempDir(), "edit-omit.jsonl")
		piWriteJSONLLines(t, pathOmit, []map[string]any{
			header,
			msg("m1", "", "user", "short"),
			msg("m2", "m1", "assistant", strings.Repeat("a", 800)),
			{"type": "context_edit", "id": "e1", "parentId": "m2", "targetId": "m2", "replacement": nil},
		})
		can, err := piSessionCanCompact(pathOmit, 100)
		if err != nil || can {
			t.Fatalf("omitted assistant = (%v, %v), want (false, nil)", can, err)
		}

		// Recovery omission suffix: m1 exceeds budget, m2 (assistant) is omitted at the suffix,
		// so cutIndex advances past m1 and summarizes m1.
		pathRecovery := filepath.Join(t.TempDir(), "edit-recovery.jsonl")
		piWriteJSONLLines(t, pathRecovery, []map[string]any{
			header,
			msg("m1", "", "user", strings.Repeat("u", 800)),
			msg("m2", "m1", "assistant", "failed attempt"),
			{"type": "context_edit", "id": "e1", "parentId": "m2", "targetId": "m2", "replacement": nil},
		})
		canRecovery, err := piSessionCanCompact(pathRecovery, 100)
		if err != nil || !canRecovery {
			t.Fatalf("recovery omission suffix = (%v, %v), want (true, nil)", canRecovery, err)
		}

		// String replacement on assistant wraps as text block and counts toward budget.
		pathReplace := filepath.Join(t.TempDir(), "edit-replace.jsonl")
		piWriteJSONLLines(t, pathReplace, []map[string]any{
			header,
			msg("m1", "", "user", "hello"),
			msg("m2", "m1", "assistant", "short"),
			{"type": "context_edit", "id": "e1", "parentId": "m2", "targetId": "m2", "replacement": map[string]any{"content": strings.Repeat("r", 800)}},
		})
		canReplace, err := piSessionCanCompact(pathReplace, 100)
		if err != nil || !canReplace {
			t.Fatalf("string replacement on assistant = (%v, %v), want (true, nil)", canReplace, err)
		}
	})

	t.Run("multi-compaction chain ignores older compaction and summarizes new tail", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "multi-compact.jsonl")
		piWriteJSONLLines(t, path, []map[string]any{
			header,
			msg("m1", "", "user", strings.Repeat("a", 800)),
			msg("m2", "m1", "assistant", strings.Repeat("b", 800)),
			{"type": "compaction", "id": "c1", "parentId": "m2", "summary": "s1", "firstKeptEntryId": "m2", "tokensBefore": 500},
			msg("m3", "c1", "user", "follow-up"),
			msg("m4", "m3", "assistant", "short reply"),
			// c2 keeps from m2 so c1 lies inside c2's retained range (must contribute 0 messages).
			{"type": "compaction", "id": "c2", "parentId": "m4", "summary": "s2", "firstKeptEntryId": "m4", "tokensBefore": 600},
			// Only small reply m4 retained + metadata after c2 -> under budget (200 tokens).
			{"type": "thinking_level_change", "id": "t1", "parentId": "c2", "thinkingLevel": "low"},
		})
		canUnder, err := piSessionCanCompact(path, 200)
		if err != nil || canUnder {
			t.Fatalf("multi-compaction under budget = (%v, %v), want (false, nil)", canUnder, err)
		}

		// Adding a large new turn after c2 crosses keepRecentTokens and becomes compactable.
		piAppendJSONLLines(t, path, []map[string]any{
			msg("m5", "t1", "user", strings.Repeat("u", 600)),
			msg("m6", "m5", "assistant", strings.Repeat("v", 600)),
		})
		canOver, err := piSessionCanCompact(path, 200)
		if err != nil || !canOver {
			t.Fatalf("multi-compaction over budget = (%v, %v), want (true, nil)", canOver, err)
		}
	})

	t.Run("branching ignores abandoned branch and handles long JSONL lines and images", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "branch-and-long.jsonl")
		piWriteJSONLLines(t, path, []map[string]any{
			header,
			msg("m1", "", "user", "root"),
			// Abandoned huge branch (>128 KiB line).
			msg("abandoned", "m1", "assistant", strings.Repeat("z", 128<<10)),
			// Active small branch rooted at m1.
			msg("m2", "m1", "assistant", "tiny"),
		})
		can, err := piSessionCanCompact(path, 200)
		if err != nil || can {
			t.Fatalf("active small branch = (%v, %v), want (false, nil)", can, err)
		}

		// An image block contributes 4800 chars = 1200 tokens, and supplementary runes count as 2 UTF-16 units.
		if got := piUTF16Len("\U0001F600a"); got != 3 {
			t.Fatalf("piUTF16Len(emoji+a) = %d, want 3", got)
		}
		pathImg := filepath.Join(t.TempDir(), "image.jsonl")
		piWriteJSONLLines(t, pathImg, []map[string]any{
			header,
			msg("m1", "", "user", "look"),
			{
				"type":     "message",
				"id":       "m2",
				"parentId": "m1",
				"message": map[string]any{
					"role":    "user",
					"content": []any{map[string]any{"type": "image", "data": "base64"}},
				},
			},
		})
		canImg, err := piSessionCanCompact(pathImg, 1200)
		if err != nil || !canImg {
			t.Fatalf("image block at exact 1200-token budget = (%v, %v), want (true, nil)", canImg, err)
		}
	})

	t.Run("ID-less JSONL entries are not compactable", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "idless.jsonl")
		piWriteJSONLLines(t, path, []map[string]any{
			header,
			{
				"type":    "message",
				"message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": strings.Repeat("u", 800)}}},
			},
			{
				"type":    "message",
				"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": strings.Repeat("a", 800)}}},
			},
		})
		can, err := piSessionCanCompact(path, 0)
		if err != nil || can {
			t.Fatalf("ID-less transcript = (%v, %v), want (false, nil)", can, err)
		}
	})
}

func TestPiCompactionThresholds(t *testing.T) {
	cases := []struct {
		contextWindow int
		wantReserve   int
		wantKeep      int
	}{
		{contextWindow: -1, wantReserve: 0, wantKeep: 0},
		{contextWindow: 0, wantReserve: 0, wantKeep: 0},
		{contextWindow: 2048, wantReserve: 1024, wantKeep: 512},
		{contextWindow: 4096, wantReserve: 2048, wantKeep: 1024},
		{contextWindow: 8192, wantReserve: 4096, wantKeep: 1024},
		{contextWindow: 16384, wantReserve: 6144, wantKeep: 2048},
		{contextWindow: 32768, wantReserve: 8192, wantKeep: 4096},
		{contextWindow: 60000, wantReserve: 15000, wantKeep: 7500},
		{contextWindow: 65536, wantReserve: 16384, wantKeep: 21845},
		{contextWindow: 131072, wantReserve: 32768, wantKeep: 43690},
		{contextWindow: 200000, wantReserve: 50000, wantKeep: 65536},
		{contextWindow: 262144, wantReserve: 65536, wantKeep: 65536},
		{contextWindow: 1000000, wantReserve: 65536, wantKeep: 65536},
	}
	for _, tc := range cases {
		gotReserve, gotKeep := PiCompactionThresholds(tc.contextWindow)
		if gotReserve != tc.wantReserve || gotKeep != tc.wantKeep {
			t.Fatalf("PiCompactionThresholds(%d) = (%d, %d), want (%d, %d)",
				tc.contextWindow, gotReserve, gotKeep, tc.wantReserve, tc.wantKeep)
		}
		if tc.contextWindow > 1 {
			if tc.contextWindow-gotReserve <= 0 {
				t.Fatalf("PiCompactionThresholds(%d) leaves non-positive headroom: reserve=%d", tc.contextWindow, gotReserve)
			}
			if gotKeep > (tc.contextWindow-gotReserve)/2 {
				t.Fatalf("PiCompactionThresholds(%d) keepRecentTokens=%d exceeds half headroom", tc.contextWindow, gotKeep)
			}
		}
	}

	// Explicit maxTokens scales reserveTokens = max(16384, maxTokens) capped cleanly at contextWindow/4.
	if reserve, keep := PiCompactionThresholdsWithMaxTokens(131072, 8192); reserve != 16384 || keep != 43690 {
		t.Fatalf("PiCompactionThresholdsWithMaxTokens(131072, 8192) = (%d, %d), want (16384, 43690)", reserve, keep)
	}
	if reserve, keep := PiCompactionThresholdsWithMaxTokens(131072, 100000); reserve != 32768 || keep != 43690 {
		t.Fatalf("PiCompactionThresholdsWithMaxTokens(131072, 100000) = (%d, %d), want (32768, 43690)", reserve, keep)
	}
	if reserve, keep := PiCompactionThresholdsWithMaxTokens(262144, 65536); reserve != 65536 || keep != 65536 {
		t.Fatalf("PiCompactionThresholdsWithMaxTokens(262144, 65536) = (%d, %d), want (65536, 65536)", reserve, keep)
	}
}

func TestSyncPiCompactionModelOverridesAndSafetyBoundary(t *testing.T) {
	t.Run("atomically merges managed gateway and byok settings while preserving existing keys", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "localmodels", "state")
		gatewayAgentDir := filepath.Join(root, "localmodels", "tools", "gateway-home", ".pi", "agent")
		byokAgentDir := filepath.Join(stateDir, "byok-home", ".pi", "agent")

		piWriteAgentSettings(t, gatewayAgentDir, `{
  "defaultProvider": "local-llama",
  "defaultModel": "qwen3.5-9b",
  "customNumber": 1234567,
  "compaction": {
    "enabled": true,
    "modelOverrides": {
      "other/kept": { "reserveTokens": 9000, "keepRecentTokens": 3000 }
    }
  }
}`)
		err := SyncPiCompactionModelOverrides(gatewayAgentDir, map[string]int{
			"local-llama/qwen3.5-9b":             16384,
			"openrouter/anthropic/claude-sonnet": 200000,
		}, stateDir)
		if err != nil {
			t.Fatalf("SyncPiCompactionModelOverrides(gateway) error = %v", err)
		}

		settingsPath := filepath.Join(gatewayAgentDir, "settings.json")
		info, err := os.Stat(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("settings.json mode = %o, want 0600", info.Mode().Perm())
		}

		raw, err := os.ReadFile(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"customNumber": 1234567`) {
			t.Fatalf("existing integer formatting was lost:\n%s", raw)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if doc["defaultProvider"] != "local-llama" || doc["defaultModel"] != "qwen3.5-9b" {
			t.Fatalf("existing default provider/model lost: %+v", doc)
		}
		compaction := doc["compaction"].(map[string]any)
		if compaction["enabled"] != true {
			t.Fatalf("compaction.enabled lost: %+v", compaction)
		}
		overrides := compaction["modelOverrides"].(map[string]any)
		if _, ok := overrides["other/kept"]; !ok {
			t.Fatalf("unrelated modelOverrides entry lost: %+v", overrides)
		}
		qwen := overrides["local-llama/qwen3.5-9b"].(map[string]any)
		if qwen["reserveTokens"] != float64(6144) || qwen["keepRecentTokens"] != float64(2048) {
			t.Fatalf("16K override = %+v, want reserve=6144 keep=2048", qwen)
		}
		sonnet := overrides["openrouter/anthropic/claude-sonnet"].(map[string]any)
		if sonnet["reserveTokens"] != float64(50000) || sonnet["keepRecentTokens"] != float64(65536) {
			t.Fatalf("200K override = %+v, want reserve=50000 keep=65536", sonnet)
		}

		// Verify pi_compact_check reads the synced override and falls back to 20000 for other models.
		loaded := piLoadCompactionSettings(gatewayAgentDir)
		if got := piResolveKeepRecentTokens(loaded, "local-llama/qwen3.5-9b"); got != 2048 {
			t.Fatalf("piResolveKeepRecentTokens(synced 16K) = %d, want 2048", got)
		}
		if got := piResolveKeepRecentTokens(loaded, "unlisted/model"); got != 20000 {
			t.Fatalf("piResolveKeepRecentTokens(unlisted) = %d, want 20000", got)
		}

		// No-op repeat call preserves the exact file without rewriting.
		past := time.Now().Add(-2 * time.Minute).Truncate(time.Second)
		if err := os.Chtimes(settingsPath, past, past); err != nil {
			t.Fatal(err)
		}
		if err := SyncPiCompactionModelOverrides(gatewayAgentDir, map[string]int{
			"local-llama/qwen3.5-9b":             16384,
			"openrouter/anthropic/claude-sonnet": 200000,
		}, stateDir); err != nil {
			t.Fatalf("repeat sync error = %v", err)
		}
		afterRepeat, err := os.Stat(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if !afterRepeat.ModTime().Equal(past) {
			t.Fatalf("no-op repeat sync rewrote settings.json: mtime=%v want=%v", afterRepeat.ModTime(), past)
		}

		// Updating context window from 16K -> 32K updates existing override.
		if err := SyncPiCompactionModelOverride(gatewayAgentDir, "local-llama/qwen3.5-9b", 32768, stateDir); err != nil {
			t.Fatalf("update override error = %v", err)
		}
		loadedUpdated := piLoadCompactionSettings(gatewayAgentDir)
		if got := piResolveKeepRecentTokens(loadedUpdated, "local-llama/qwen3.5-9b"); got != 4096 {
			t.Fatalf("piResolveKeepRecentTokens(updated 32K) = %d, want 4096", got)
		}

		// Creates byok-home settings.json when absent.
		if err := SyncPiCompactionModelOverride(byokAgentDir, "openai/gpt-4o", 131072, stateDir); err != nil {
			t.Fatalf("SyncPiCompactionModelOverride(byok) error = %v", err)
		}
		loadedBYOK := piLoadCompactionSettings(byokAgentDir)
		if got := piResolveKeepRecentTokens(loadedBYOK, "openai/gpt-4o"); got != 43690 {
			t.Fatalf("piResolveKeepRecentTokens(byok 128K) = %d, want 43690", got)
		}
	})

	t.Run("refuses to touch personal ~/.pi/agent or symlinks", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "localmodels", "state")
		personalAgentDir := filepath.Join(root, "home", ".pi", "agent")
		const personalBefore = "{\n  \"defaultProvider\": \"anthropic\",\n  \"theme\": \"dark\"\n}\n"
		piWriteAgentSettings(t, personalAgentDir, personalBefore)

		err := SyncPiCompactionModelOverride(personalAgentDir, "anthropic/claude-sonnet", 65536, stateDir)
		if !errors.Is(err, ErrUnmanagedPiAgentDir) {
			t.Fatalf("personal agent dir error = %v, want ErrUnmanagedPiAgentDir", err)
		}
		after, readErr := os.ReadFile(filepath.Join(personalAgentDir, "settings.json"))
		if readErr != nil || string(after) != personalBefore {
			t.Fatalf("personal settings.json was modified: %q (%v)", after, readErr)
		}

		// Reject symlink settings.json inside a managed directory.
		managedDir := filepath.Join(stateDir, "byok-home", ".pi", "agent")
		if err := os.MkdirAll(managedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if symErr := os.Symlink(filepath.Join(personalAgentDir, "settings.json"), filepath.Join(managedDir, "settings.json")); symErr == nil {
			err := SyncPiCompactionModelOverride(managedDir, "openai/gpt-4o", 32768, stateDir)
			if !errors.Is(err, ErrUnmanagedPiAgentDir) {
				t.Fatalf("symlink settings.json error = %v, want ErrUnmanagedPiAgentDir", err)
			}
			afterSym, _ := os.ReadFile(filepath.Join(personalAgentDir, "settings.json"))
			if string(afterSym) != personalBefore {
				t.Fatalf("personal settings.json modified through symlink: %q", afterSym)
			}
		}

		// Reject symlinked agent directory escaping outside managed layout.
		escapedDir := filepath.Join(root, "localmodels", "tools", "gateway-home", ".pi")
		if err := os.MkdirAll(escapedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if symErr := os.Symlink(personalAgentDir, filepath.Join(escapedDir, "agent")); symErr == nil {
			err := SyncPiCompactionModelOverride(filepath.Join(escapedDir, "agent"), "openai/gpt-4o", 32768, stateDir)
			if !errors.Is(err, ErrUnmanagedPiAgentDir) {
				t.Fatalf("symlinked agentDir error = %v, want ErrUnmanagedPiAgentDir", err)
			}
		}

		// Corrupt managed settings.json must not be clobbered.
		corruptDir := filepath.Join(root, "corrupt-state", "byok-home", ".pi", "agent")
		piWriteAgentSettings(t, corruptDir, "{not valid json")
		if err := SyncPiCompactionModelOverride(corruptDir, "openai/gpt-4o", 32768, filepath.Join(root, "corrupt-state")); err == nil {
			t.Fatal("expected error for malformed settings.json")
		}
		corruptAfter, _ := os.ReadFile(filepath.Join(corruptDir, "settings.json"))
		if string(corruptAfter) != "{not valid json" {
			t.Fatalf("malformed settings.json was clobbered: %q", corruptAfter)
		}
	})

	t.Run("rejects unverified localmodels suffix paths outside explicit roots", func(t *testing.T) {
		root := t.TempDir()
		activeStateDir := filepath.Join(root, "active", "localmodels", "state")
		unverifiedGatewayDir := filepath.Join(root, "other", "localmodels", "tools", "gateway-home", ".pi", "agent")
		unverifiedByokDir := filepath.Join(root, "other", "localmodels", "state", "byok-home", ".pi", "agent")
		legacyRoot := filepath.Join(root, "legacy-share", "custom-tools")
		legacyGatewayDir := filepath.Join(legacyRoot, "gateway-home", ".pi", "agent")
		siblingToolsDir := filepath.Join(root, "legacy-share", "tools", "gateway-home", ".pi", "agent")

		for _, dir := range []string{unverifiedGatewayDir, unverifiedByokDir, legacyGatewayDir, siblingToolsDir} {
			piWriteAgentSettings(t, dir, "{}\n")
		}

		for _, candidate := range []string{unverifiedGatewayDir, unverifiedByokDir} {
			if IsManagedPiAgentDir(candidate) {
				t.Fatalf("IsManagedPiAgentDir(%q) = true with empty roots, want false", candidate)
			}
			if IsManagedPiAgentDir(candidate, activeStateDir) {
				t.Fatalf("IsManagedPiAgentDir(%q, %q) = true, want false", candidate, activeStateDir)
			}
			if err := SyncPiCompactionModelOverride(candidate, "openai/gpt-4o", 32768, activeStateDir); !errors.Is(err, ErrUnmanagedPiAgentDir) {
				t.Fatalf("SyncPiCompactionModelOverride(%q) = %v, want ErrUnmanagedPiAgentDir", candidate, err)
			}
		}

		// Passing a non-"state" root allows that exact root, without expanding sibling "tools".
		if !IsManagedPiAgentDir(legacyGatewayDir, activeStateDir, legacyRoot) {
			t.Fatalf("IsManagedPiAgentDir(%q) = false with explicit legacy root", legacyGatewayDir)
		}
		if IsManagedPiAgentDir(siblingToolsDir, activeStateDir, legacyRoot) {
			t.Fatalf("IsManagedPiAgentDir(%q) expanded sibling tools from non-state root %q", siblingToolsDir, legacyRoot)
		}
	})

	t.Run("coordinates settings.json with Pi directory lock and recovers stale locks", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "localmodels", "state")
		agentDir := filepath.Join(root, "localmodels", "tools", "gateway-home", ".pi", "agent")
		piWriteAgentSettings(t, agentDir, `{"defaultProvider":"local-llama"}`+"\n")
		settingsPath := filepath.Join(agentDir, "settings.json")
		lockPath := settingsPath + ".lock"

		// Held lock is waited on and released.
		if err := os.Mkdir(lockPath, 0o700); err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(60 * time.Millisecond)
			_ = os.Remove(lockPath)
		}()
		if err := SyncPiCompactionModelOverride(agentDir, "local-llama/qwen3.5-9b", 16384, stateDir); err != nil {
			t.Fatalf("SyncPiCompactionModelOverride while lock released error = %v", err)
		}
		if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed after unlock (err=%v)", lockPath, err)
		}

		// Stale lock (>10s) is removed immediately and replaced.
		if err := os.Mkdir(lockPath, 0o700); err != nil {
			t.Fatal(err)
		}
		stale := time.Now().Add(-15 * time.Second)
		if err := os.Chtimes(lockPath, stale, stale); err != nil {
			t.Fatal(err)
		}
		if err := SyncPiCompactionModelOverride(agentDir, "local-llama/qwen3.5-9b", 32768, stateDir); err != nil {
			t.Fatalf("SyncPiCompactionModelOverride with stale lock error = %v", err)
		}
		if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
			t.Fatalf("expected stale %s to be removed (err=%v)", lockPath, err)
		}
		loaded := piLoadCompactionSettings(agentDir)
		if got := piResolveKeepRecentTokens(loaded, "local-llama/qwen3.5-9b"); got != 4096 {
			t.Fatalf("keepRecentTokens after stale lock recovery = %d, want 4096", got)
		}

		// Already up-to-date sync returns immediately without acquiring a held lock.
		if err := os.Mkdir(lockPath, 0o700); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Remove(lockPath) }()
		if err := SyncPiCompactionModelOverride(agentDir, "local-llama/qwen3.5-9b", 32768, stateDir); err != nil {
			t.Fatalf("up-to-date SyncPiCompactionModelOverride with held lock = %v, want nil", err)
		}
		if info, statErr := os.Stat(lockPath); statErr != nil || !info.IsDir() {
			t.Fatalf("expected held %s to remain untouched on no-op sync (err=%v)", lockPath, statErr)
		}

		// Continuously held fresh lock still fails after retries when overrides change.
		if err := SyncPiCompactionModelOverride(agentDir, "local-llama/qwen3.5-9b", 65536, stateDir); err == nil {
			t.Fatal("expected lock acquisition error while lock remains held")
		}
		loadedAfterTimeout := piLoadCompactionSettings(agentDir)
		if got := piResolveKeepRecentTokens(loadedAfterTimeout, "local-llama/qwen3.5-9b"); got != 4096 {
			t.Fatalf("settings.json changed while lock held: keepRecentTokens=%d, want 4096", got)
		}
	})
}

func TestPiCompactionUsageDecodingAndModelQualification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		env       map[string]string
		spec      RunSpec
		wantOut   string
		wantModel string
		wantUsage TokenCount
	}{
		{
			name: "decodes explicit provider model and full usage",
			env: map[string]string{
				piResidentStateModelEnv: "localmodels-library/fixture-model",
				piResidentCompactResponseEnv: `{
					"provider": "openai",
					"model": "gpt-5",
					"usage": {"input": 120, "cacheRead": 30, "cacheWrite": 10, "output": 45, "reasoning": 15}
				}`,
			},
			wantOut:   "compacted",
			wantModel: "openai/gpt-5",
			wantUsage: TokenCount{Input: 120, CacheRead: 30, CacheWrite: 10, Output: 45, Reasoning: 15},
		},
		{
			name: "qualifies bare model id against process model",
			env: map[string]string{
				piResidentStateModelEnv: "localmodels-library/fixture-model",
				piResidentCompactResponseEnv: `{
					"model": "fixture-model",
					"usage": {"input": 80, "cacheRead": 20, "output": 12}
				}`,
			},
			wantOut:   "compacted",
			wantModel: "localmodels-library/fixture-model",
			wantUsage: TokenCount{Input: 80, CacheRead: 20, Output: 12},
		},
		{
			name: "preserves unqualified model when suffix differs from process model",
			env: map[string]string{
				piResidentStateModelEnv: "localmodels-library/fixture-model",
				piResidentCompactResponseEnv: `{
					"model": "other-model",
					"usage": {"input": 50, "output": 10}
				}`,
			},
			wantOut:   "compacted",
			wantModel: "other-model",
			wantUsage: TokenCount{Input: 50, Output: 10},
		},
		{
			name: "falls back to process model when response omits provider and model",
			env: map[string]string{
				piResidentStateModelEnv: "localmodels-library/fixture-model",
				piResidentCompactResponseEnv: `{
					"usage": {"input": 60, "output": 15}
				}`,
			},
			wantOut:   "compacted",
			wantModel: "localmodels-library/fixture-model",
			wantUsage: TokenCount{Input: 60, Output: 15},
		},
		{
			name: "post-compact probe failure retains decoded usage and model",
			env: map[string]string{
				piResidentStateModelEnv:  "localmodels-library/fixture-model",
				piResidentCompactModeEnv: "exit_after_compact",
				piResidentCompactResponseEnv: `{
					"provider": "openai",
					"model": "gpt-5-mini",
					"usage": {"input": 40, "output": 9}
				}`,
			},
			wantOut:   "failed",
			wantModel: "openai/gpt-5-mini",
			wantUsage: TokenCount{Input: 40, Output: 9},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"PI_CODING_AGENT_DIR": piNewCompactableAgentDir(t)}
			for k, v := range tc.env {
				env[k] = v
			}
			h := piNewResidentHome(t, env)
			sessionID := "pi-compact-usage-" + strings.ReplaceAll(tc.name, " ", "-")
			h.createParked(sessionID, tc.spec)

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			result := piTakeParkedForTest(t, h.profile.ContextKey).CompactWithPrepare(ctx, "", nil)
			if result.Outcome != tc.wantOut {
				t.Fatalf("outcome = %q (%q), want %q", result.Outcome, result.Reason, tc.wantOut)
			}
			if result.Model != tc.wantModel {
				t.Fatalf("model = %q, want %q", result.Model, tc.wantModel)
			}
			if result.Usage == nil || *result.Usage != tc.wantUsage {
				t.Fatalf("usage = %+v, want %+v", result.Usage, tc.wantUsage)
			}
			if len(result.UsageByModel) != 1 || result.UsageByModel[tc.wantModel] != tc.wantUsage {
				t.Fatalf("usageByModel = %+v, want map[%s:%+v]", result.UsageByModel, tc.wantModel, tc.wantUsage)
			}
		})
	}
}
