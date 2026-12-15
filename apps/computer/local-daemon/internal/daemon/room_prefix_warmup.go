package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

const (
	defaultRoomWarmupDebounce = 300 * time.Millisecond
	defaultRoomWarmupTimeout  = 25 * time.Second
	roomPreparePresenceTTL    = 2 * time.Minute
	maxRoomPrepareAgents      = 64
	roomWarmupWarmedTTL       = 5 * time.Minute
	maxRoomWarmupWarmed       = 32
	roomCustomMCPRelaysTTL    = 30 * time.Minute
	maxRoomCustomMCPRelays    = 64
)

type roomPrepareRecord struct {
	agentIDs map[string]struct{}
	lastSeen time.Time
}

func parseMetaRoomContextKey(key string) (agentID, roomID string, ok bool) {
	var parts []string
	if json.Unmarshal([]byte(key), &parts) != nil {
		return "", "", false
	}
	if len(parts) != 4 || parts[0] != "meta" || parts[2] != "room" {
		return "", "", false
	}
	if strings.TrimSpace(parts[1]) == "" || strings.TrimSpace(parts[3]) == "" {
		return "", "", false
	}
	return parts[1], parts[3], true
}

func hasCustomMCPRelays(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("[]")) {
		return false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		// Fail closed on unrecognized non-empty relay payloads.
		return true
	}
	return len(items) > 0
}

func roomPrefixWarmupFingerprint(model, effort, workingDir, skillsDir, contextSkillDigest, effectivePrompt string) string {
	h := sha256.New()
	for i, part := range []string{model, effort, workingDir, skillsDir, contextSkillDigest, effectivePrompt} {
		if i > 0 {
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (d *Daemon) roomWarmupNow() time.Time {
	if d != nil && d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d *Daemon) effectiveRoomWarmupDebounce() time.Duration {
	if d != nil && d.roomWarmupDebounce > 0 {
		return d.roomWarmupDebounce
	}
	return defaultRoomWarmupDebounce
}

func (d *Daemon) effectiveRoomWarmupTimeout() time.Duration {
	if d != nil && d.roomWarmupTimeout > 0 {
		return d.roomWarmupTimeout
	}
	return defaultRoomWarmupTimeout
}

func (d *Daemon) roomWarmupBaseCtx() context.Context {
	return context.Background()
}

func (d *Daemon) hasActiveRoomWarmupOperationBlocker(agentID string) bool {
	d.admissionMu.Lock()
	draining := d.draining
	d.admissionMu.Unlock()
	if draining {
		return true
	}
	d.activeMu.Lock()
	activeOps := len(d.activeOperations)
	stopped := agentID != "" && d.locallyStopped[agentID]
	d.activeMu.Unlock()
	return activeOps > 0 || stopped
}

// hasActiveRoomWarmupBlocker checks whether draining, active Operations, a
// locally stopped Agent, or active model invocations should block Layer-2 Room
// warm-up. Callers must not hold d.roomWarmupMu so d.roomWarmupMu stays
// strictly a leaf lock.
func (d *Daemon) hasActiveRoomWarmupBlocker(agentID string) bool {
	if d.hasActiveRoomWarmupOperationBlocker(agentID) {
		return true
	}
	d.modelInvokeMu.Lock()
	activeInvokes := len(d.modelInvokes)
	d.modelInvokeMu.Unlock()
	return activeInvokes > 0
}

// hasNonYieldingRoomWarmupBlocker behaves like hasActiveRoomWarmupBlocker
// except it allows already-canceled model invocations that are unwinding to
// stay present while scheduling Layer-2 warm-up. Callers must not hold
// d.roomWarmupMu.
func (d *Daemon) hasNonYieldingRoomWarmupBlocker(agentID string) bool {
	if d.hasActiveRoomWarmupOperationBlocker(agentID) {
		return true
	}
	d.modelInvokeMu.Lock()
	defer d.modelInvokeMu.Unlock()
	for _, entry := range d.modelInvokes {
		if entry == nil || !entry.canceled || entry.done == nil {
			return true
		}
	}
	return false
}

// cancelingModelInvokeDone returns one completion channel when every active
// model invocation is already canceled and unwinding. It returns nil when no
// model invocations remain or when any non-canceling invocation is present.
// Callers must not hold d.roomWarmupMu.
func (d *Daemon) cancelingModelInvokeDone() <-chan struct{} {
	d.modelInvokeMu.Lock()
	defer d.modelInvokeMu.Unlock()
	var waitCh <-chan struct{}
	for _, entry := range d.modelInvokes {
		if entry == nil || !entry.canceled || entry.done == nil {
			return nil
		}
		if waitCh == nil {
			waitCh = entry.done
		}
	}
	return waitCh
}

func (d *Daemon) pruneRoomPrepareAgentsLocked(now time.Time) {
	for roomID, rec := range d.roomPrepareAgents {
		if now.Sub(rec.lastSeen) > roomPreparePresenceTTL {
			delete(d.roomPrepareAgents, roomID)
		}
	}
	for len(d.roomPrepareAgents) > maxRoomPrepareAgents {
		evictOldestRoomPrepareAgent(d.roomPrepareAgents)
	}
}

func evictOldestRoomPrepareAgent(records map[string]roomPrepareRecord) {
	var oldestKey string
	var oldestTime time.Time
	first := true
	for key, rec := range records {
		if first || rec.lastSeen.Before(oldestTime) || (rec.lastSeen.Equal(oldestTime) && key < oldestKey) {
			oldestKey = key
			oldestTime = rec.lastSeen
			first = false
		}
	}
	if !first {
		delete(records, oldestKey)
	}
}

func (d *Daemon) pruneRoomWarmupWarmedLocked(now time.Time) {
	for fp, warmedAt := range d.roomWarmupWarmed {
		if now.Sub(warmedAt) > roomWarmupWarmedTTL {
			delete(d.roomWarmupWarmed, fp)
		}
	}
	for len(d.roomWarmupWarmed) > maxRoomWarmupWarmed {
		evictOldestTimeEntry(d.roomWarmupWarmed)
	}
}

func (d *Daemon) pruneRoomCustomMCPRelaysLocked(now time.Time) {
	for key, observedAt := range d.roomCustomMCPRelays {
		if now.Sub(observedAt) > roomCustomMCPRelaysTTL {
			delete(d.roomCustomMCPRelays, key)
		}
	}
	for len(d.roomCustomMCPRelays) > maxRoomCustomMCPRelays {
		evictOldestTimeEntry(d.roomCustomMCPRelays)
	}
}

func evictOldestTimeEntry(entries map[string]time.Time) {
	var oldestKey string
	var oldestTime time.Time
	first := true
	for key, observedAt := range entries {
		if first || observedAt.Before(oldestTime) || (observedAt.Equal(oldestTime) && key < oldestKey) {
			oldestKey = key
			oldestTime = observedAt
			first = false
		}
	}
	if !first {
		delete(entries, oldestKey)
	}
}

func (d *Daemon) recordRoomWarmupWarmedLocked(fp string, now time.Time) {
	if d.roomWarmupWarmed == nil {
		d.roomWarmupWarmed = make(map[string]time.Time)
	}
	d.pruneRoomWarmupWarmedLocked(now)
	if _, exists := d.roomWarmupWarmed[fp]; !exists {
		for len(d.roomWarmupWarmed) >= maxRoomWarmupWarmed {
			evictOldestTimeEntry(d.roomWarmupWarmed)
		}
	}
	d.roomWarmupWarmed[fp] = now
}

// recordRoomCustomMCPRelays tracks whether a Meta Room execution context was
// observed on operation.start with custom external MCP relays attached. It
// acquires only the leaf lock d.roomWarmupMu, so callers may invoke it while
// holding d.admissionMu.
func (d *Daemon) recordRoomCustomMCPRelays(executionContextKey string, hasCustom bool) {
	if d == nil {
		return
	}
	if _, _, ok := parseMetaRoomContextKey(executionContextKey); !ok {
		return
	}
	now := d.roomWarmupNow()
	d.roomWarmupMu.Lock()
	if !hasCustom {
		delete(d.roomCustomMCPRelays, executionContextKey)
		d.roomWarmupMu.Unlock()
		return
	}
	if d.roomCustomMCPRelays == nil {
		d.roomCustomMCPRelays = make(map[string]time.Time)
	}
	d.pruneRoomCustomMCPRelaysLocked(now)
	if _, exists := d.roomCustomMCPRelays[executionContextKey]; !exists {
		for len(d.roomCustomMCPRelays) >= maxRoomCustomMCPRelays {
			evictOldestTimeEntry(d.roomCustomMCPRelays)
		}
	}
	d.roomCustomMCPRelays[executionContextKey] = now
	d.roomWarmupMu.Unlock()
}

func (d *Daemon) roomHasObservedCustomMCPRelays(executionContextKey string) bool {
	if d == nil {
		return false
	}
	now := d.roomWarmupNow()
	d.roomWarmupMu.Lock()
	defer d.roomWarmupMu.Unlock()
	if len(d.roomCustomMCPRelays) == 0 {
		return false
	}
	d.pruneRoomCustomMCPRelaysLocked(now)
	observedAt, exists := d.roomCustomMCPRelays[executionContextKey]
	return exists && now.Sub(observedAt) <= roomCustomMCPRelaysTTL
}

// recordRoomPresencePrepare records every Meta Room Agent observed on
// provider.prepare so multi-Agent Room fan-out is detected immediately and any
// pending or in-flight Layer-2 warm-up for that Room is canceled.
func (d *Daemon) recordRoomPresencePrepare(contextKey string) {
	if d == nil {
		return
	}
	agentID, roomID, ok := parseMetaRoomContextKey(contextKey)
	if !ok {
		return
	}
	now := d.roomWarmupNow()
	var cancel context.CancelFunc
	d.roomWarmupMu.Lock()
	if d.roomPrepareAgents == nil {
		d.roomPrepareAgents = make(map[string]roomPrepareRecord)
	}
	d.pruneRoomPrepareAgentsLocked(now)
	rec, exists := d.roomPrepareAgents[roomID]
	if !exists {
		for len(d.roomPrepareAgents) >= maxRoomPrepareAgents {
			evictOldestRoomPrepareAgent(d.roomPrepareAgents)
		}
		rec = roomPrepareRecord{agentIDs: make(map[string]struct{}, 2)}
	}
	rec.agentIDs[agentID] = struct{}{}
	rec.lastSeen = now
	d.roomPrepareAgents[roomID] = rec
	if len(rec.agentIDs) > 1 && d.roomWarmupRoomID == roomID && d.roomWarmupCancel != nil {
		d.roomWarmupGen++
		cancel = d.roomWarmupCancel
		d.roomWarmupCancel = nil
		d.roomWarmupRoomID = ""
		d.roomWarmupAgentID = ""
	}
	d.roomWarmupMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (d *Daemon) roomWarmupStillEligible(roomID string, gen uint64) bool {
	now := d.roomWarmupNow()
	d.roomWarmupMu.Lock()
	defer d.roomWarmupMu.Unlock()
	if d.roomWarmupClosed || d.roomWarmupGen != gen {
		return false
	}
	d.pruneRoomPrepareAgentsLocked(now)
	if rec, exists := d.roomPrepareAgents[roomID]; exists && len(rec.agentIDs) > 1 {
		return false
	}
	return true
}

func (d *Daemon) clearRoomWarmupSlot(gen uint64) {
	d.roomWarmupMu.Lock()
	if d.roomWarmupGen == gen {
		d.roomWarmupCancel = nil
		d.roomWarmupRoomID = ""
		d.roomWarmupAgentID = ""
	}
	d.roomWarmupMu.Unlock()
}

// maybeScheduleRoomPrefixWarmup schedules one detached, single-flight,
// best-effort Layer-2 ephemeral warm-up for a fresh single-Agent PolyStrata
// Meta Room after provider.prepare parks a Pi process.
func (d *Daemon) maybeScheduleRoomPrefixWarmup(command protocol.Command, spec provider.OperationSpec) {
	if d == nil || d.warmupRoomPrefix == nil {
		return
	}
	if command.RuntimeType != "pi" || spec.OperationKind != "run.start" {
		return
	}
	agentID, roomID, ok := parseMetaRoomContextKey(command.ExecutionContextKey)
	if !ok {
		return
	}
	if strings.TrimSpace(spec.ResumeSessionID) != "" {
		return
	}
	// provider.prepare currently carries empty MCPRelays; checking spec.MCPRelays
	// stays forward-compatible while the observed cache suppresses re-warming
	// Rooms known from operation.start to attach custom external MCP relays.
	if hasCustomMCPRelays(spec.MCPRelays) || d.roomHasObservedCustomMCPRelays(command.ExecutionContextKey) {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(spec.LocalEngine), "polystrata") {
		return
	}
	model := strings.TrimSpace(spec.Model)
	if model == "" || model == "pi-default" {
		model = strings.TrimSpace(spec.DefaultModel)
	}
	if model == "" || model == "pi-default" {
		return
	}
	workingDir := strings.TrimSpace(spec.WorkingDirectory)
	if workingDir == "" {
		return
	}
	if info, err := os.Stat(workingDir); err != nil || !info.IsDir() {
		return
	}
	var skillsDir string
	if !native.UsesMinimalSkillIndexForModel(spec.Model, spec.DefaultModel, spec.ContextWindow, d.executor.DisableMicroPrefix) {
		candidate := filepath.Join(workingDir, ".agents", "skills")
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			skillsDir = candidate
		}
	}
	effectivePrompt := native.EffectivePiSystemPrompt(native.RunSpec{
		Dir:                workingDir,
		Model:              spec.Model,
		DefaultModel:       spec.DefaultModel,
		ContextWindow:      spec.ContextWindow,
		DisableMicroPrefix: d.executor.DisableMicroPrefix,
		SystemPrompt:       spec.SystemPrompt,
		SkillsIndexed:      spec.SkillsIndexed,
	})
	hasDynamicTail := spec.StaticPrefixBytes > 0 &&
		spec.StaticPrefixBytes < len(effectivePrompt) &&
		strings.TrimSpace(effectivePrompt[spec.StaticPrefixBytes:]) != ""
	if strings.TrimSpace(effectivePrompt) == "" || (!hasDynamicTail && skillsDir == "") {
		return
	}
	if d.hasNonYieldingRoomWarmupBlocker(agentID) {
		return
	}

	effort := spec.ThinkingLevel
	engine := spec.LocalEngine
	fp := roomPrefixWarmupFingerprint(model, effort, workingDir, skillsDir, spec.ContextSkillDigest, effectivePrompt)
	now := d.roomWarmupNow()
	debounce := d.effectiveRoomWarmupDebounce()
	timeout := d.effectiveRoomWarmupTimeout()
	warmupFn := d.warmupRoomPrefix
	req := RoomPrefixWarmupRequest{
		Model:        model,
		Effort:       effort,
		Engine:       engine,
		WorkingDir:   workingDir,
		SkillsDir:    skillsDir,
		SystemPrompt: effectivePrompt,
	}

	var prevCancel context.CancelFunc
	var warmCtx context.Context
	var cancel context.CancelFunc
	var myGen uint64

	d.roomWarmupMu.Lock()
	if d.roomWarmupClosed {
		d.roomWarmupMu.Unlock()
		return
	}
	d.pruneRoomPrepareAgentsLocked(now)
	d.pruneRoomWarmupWarmedLocked(now)
	if rec, exists := d.roomPrepareAgents[roomID]; exists && len(rec.agentIDs) > 1 {
		d.roomWarmupMu.Unlock()
		return
	}
	if warmedAt, warmed := d.roomWarmupWarmed[fp]; warmed && now.Sub(warmedAt) <= roomWarmupWarmedTTL {
		d.roomWarmupMu.Unlock()
		return
	}
	prevCancel = d.roomWarmupCancel
	d.roomWarmupGen++
	myGen = d.roomWarmupGen
	warmCtx, cancel = context.WithTimeout(d.roomWarmupBaseCtx(), timeout)
	d.roomWarmupCancel = cancel
	d.roomWarmupRoomID = roomID
	d.roomWarmupAgentID = agentID
	d.roomWarmupWG.Add(1)
	d.roomWarmupMu.Unlock()

	if prevCancel != nil {
		prevCancel()
	}

	go func() {
		defer d.roomWarmupWG.Done()
		defer cancel()
		defer d.clearRoomWarmupSlot(myGen)

		timer := time.NewTimer(debounce)
		select {
		case <-warmCtx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-timer.C:
		}

		for {
			waitCh := d.cancelingModelInvokeDone()
			if waitCh == nil {
				break
			}
			select {
			case <-warmCtx.Done():
				return
			case <-waitCh:
			}
		}

		if d.hasActiveRoomWarmupBlocker(agentID) {
			return
		}
		if !d.roomWarmupStillEligible(roomID, myGen) {
			return
		}

		warmedTokens, err := warmupFn(warmCtx, req)
		recorded := false
		d.roomWarmupMu.Lock()
		if d.roomWarmupGen == myGen {
			d.roomWarmupCancel = nil
			d.roomWarmupRoomID = ""
			d.roomWarmupAgentID = ""
			if err == nil && warmCtx.Err() == nil && warmedTokens > 0 && !d.roomWarmupClosed {
				d.recordRoomWarmupWarmedLocked(fp, d.roomWarmupNow())
				recorded = true
			}
		}
		d.roomWarmupMu.Unlock()

		if recorded {
			slog.Info("local_models.room_prefix_warmed",
				"agent_id", agentID,
				"room_id", roomID,
				"model", model,
				"engine", engine,
				"prompt_tokens", warmedTokens,
			)
		} else if err == nil && warmCtx.Err() == nil && warmedTokens == 0 {
			slog.Info("local_models.room_prefix_warmup_skipped",
				"agent_id", agentID,
				"room_id", roomID,
				"model", model,
				"engine", engine,
			)
		} else {
			slog.Debug("local_models.room_prefix_warmup_aborted",
				"agent_id", agentID,
				"room_id", roomID,
				"model", model,
				"engine", engine,
				"error", err,
				"ctx_error", warmCtx.Err(),
			)
		}
	}()
}

// cancelRoomPrefixWarmup cancels any pending or in-flight Layer-2 Room warm-up
// and advances the generation fence so a racing completion cannot record its
// fingerprint.
func (d *Daemon) cancelRoomPrefixWarmup() {
	if d == nil {
		return
	}
	d.roomWarmupMu.Lock()
	d.roomWarmupGen++
	cancel := d.roomWarmupCancel
	d.roomWarmupCancel = nil
	d.roomWarmupRoomID = ""
	d.roomWarmupAgentID = ""
	d.roomWarmupMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// cancelRoomPrefixWarmupForAgent cancels any pending or in-flight Layer-2 Room
// warm-up belonging to agentID without disturbing other Agents.
func (d *Daemon) cancelRoomPrefixWarmupForAgent(agentID string) {
	if d == nil || agentID == "" {
		return
	}
	var cancel context.CancelFunc
	d.roomWarmupMu.Lock()
	if d.roomWarmupAgentID == agentID && d.roomWarmupCancel != nil {
		d.roomWarmupGen++
		cancel = d.roomWarmupCancel
		d.roomWarmupCancel = nil
		d.roomWarmupRoomID = ""
		d.roomWarmupAgentID = ""
	}
	d.roomWarmupMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// closeRoomPrefixWarmup cancels any pending or in-flight Layer-2 Room warm-up
// and prevents new ones from starting while the Daemon shuts down.
func (d *Daemon) closeRoomPrefixWarmup() {
	if d == nil {
		return
	}
	d.roomWarmupMu.Lock()
	d.roomWarmupClosed = true
	d.roomWarmupGen++
	cancel := d.roomWarmupCancel
	d.roomWarmupCancel = nil
	d.roomWarmupRoomID = ""
	d.roomWarmupAgentID = ""
	d.roomWarmupMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// InvalidateRoomPrefixWarmups cancels any active Layer-2 Room warm-up and
// clears the warmed-fingerprint deduplication cache when local models unload,
// reload, or switch. It is safe to call on a nil Daemon.
func (d *Daemon) InvalidateRoomPrefixWarmups() {
	if d == nil {
		return
	}
	d.roomWarmupMu.Lock()
	d.roomWarmupGen++
	cancel := d.roomWarmupCancel
	d.roomWarmupCancel = nil
	d.roomWarmupRoomID = ""
	d.roomWarmupAgentID = ""
	clear(d.roomWarmupWarmed)
	d.roomWarmupMu.Unlock()
	if cancel != nil {
		cancel()
	}
}
