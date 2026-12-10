package native

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	localworkspace "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/workspace"
)

const (
	defaultModelSessionIdle     = 10 * time.Minute
	defaultModelSessionMaxInput = int64(150_000)
	lowRAMModelSessionMaxProcs  = 4
	highRAMModelSessionMaxProcs = 12

	// ModelSessionMaxBuffer matches provider.ModelInvokeMaxTextBytes (1 MiB) so
	// replies exceeding the wire text bound trigger output-limit retirement
	// inside the resident session instead of being rejected externally while
	// leaving a dirty turn in a retained session.
	ModelSessionMaxBuffer    = 1 << 20
	modelSessionMaxBuffer    = ModelSessionMaxBuffer
	modelSessionPartialBytes = 256 << 10
	modelSessionBlankRun     = 2048
)

func defaultModelSessionMaxProcsForRAM(totalRAMBytes uint64) int {
	if totalRAMBytes >= highRAMHostThresholdBytes {
		return highRAMModelSessionMaxProcs
	}
	return lowRAMModelSessionMaxProcs
}

var defaultModelSessionMaxProcs = defaultModelSessionMaxProcsForRAM(hostTotalMemoryBytes())

// ErrModelSessionMismatch reports that a call required a specific live
// resident session instance via ExpectedSessionInstanceID, but that instance is
// no longer active (for example after idle expiry, LRU eviction, crash,
// signature change, or Daemon restart).
var ErrModelSessionMismatch = errors.New("resident model session instance mismatch")

func newModelSessionInstanceID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(raw[:])
}

// sessionCancelWatcher runs onCancel when ctx is canceled and allows the caller
// to deterministically observe whether cancellation fired and wait for teardown
// before returning, preventing a background teardown from outliving the call or
// terminating a subsequent turn.
type sessionCancelWatcher struct {
	stop      func() bool
	done      chan struct{}
	once      sync.Once
	triggered bool
}

func watchSessionCancel(ctx context.Context, onCancel func()) *sessionCancelWatcher {
	done := make(chan struct{})
	w := &sessionCancelWatcher{done: done}
	w.stop = context.AfterFunc(ctx, func() {
		defer close(done)
		if onCancel != nil {
			onCancel()
		}
	})
	return w
}

// disarm detaches the cancellation hook. It returns true when the hook had
// already started or been scheduled to run, after waiting for onCancel to
// finish.
func (w *sessionCancelWatcher) disarm() bool {
	if w == nil {
		return false
	}
	w.once.Do(func() {
		if !w.stop() {
			w.triggered = true
			<-w.done
		}
	})
	return w.triggered
}

// outputLimitTracker enforces streamed reply byte buffer caps, rune caps, and
// consecutive whitespace-run caps across resident model sessions.
type outputLimitTracker struct {
	maxBuffer     int
	maxChars      int
	blankLimit    int
	overflowOnCap bool

	buf        strings.Builder
	runes      int
	blankRun   int
	blankStop  bool
	overflowed bool
}

func newOutputLimitTracker(maxBuffer, maxChars, blankLimit int) outputLimitTracker {
	if blankLimit <= 0 {
		blankLimit = modelSessionBlankRun
	}
	return outputLimitTracker{
		maxBuffer:     maxBuffer,
		maxChars:      maxChars,
		blankLimit:    blankLimit,
		overflowOnCap: maxBuffer > 0,
	}
}

func newPartialOutputLimitTracker(partialLimit, maxChars, blankLimit int) outputLimitTracker {
	if blankLimit <= 0 {
		blankLimit = modelSessionBlankRun
	}
	return outputLimitTracker{
		maxBuffer:     partialLimit,
		maxChars:      maxChars,
		blankLimit:    blankLimit,
		overflowOnCap: false,
	}
}

func (t *outputLimitTracker) observe(delta string) bool {
	if t.overflowed {
		return true
	}
	if t.maxBuffer > 0 {
		remaining := t.maxBuffer - t.buf.Len()
		if len(delta) > remaining {
			if remaining > 0 {
				t.buf.WriteString(truncateBytes(delta, remaining))
			}
			if t.overflowOnCap {
				t.overflowed = true
			}
		} else {
			t.buf.WriteString(delta)
		}
	}
	t.runes += utf8.RuneCountInString(delta)
	for _, r := range delta {
		if unicode.IsSpace(r) {
			t.blankRun++
			if t.blankLimit > 0 && t.blankRun >= t.blankLimit {
				t.blankStop = true
			}
		} else {
			t.blankRun = 0
		}
	}
	if t.blankStop || (t.maxChars > 0 && t.runes > t.maxChars) {
		t.overflowed = true
	}
	return t.overflowed
}

func (t *outputLimitTracker) text() string {
	return t.buf.String()
}

func (t *outputLimitTracker) partial(limit int) string {
	return truncateBytes(t.buf.String(), limit)
}

type modelSessionPoolConfig[S any] struct {
	idle     time.Duration
	maxProcs int
	busyErr  error
	alive    func(S) bool
	stop     func(S)
}

func (c modelSessionPoolConfig[S]) idleDuration() time.Duration {
	if c.idle > 0 {
		return c.idle
	}
	return defaultModelSessionIdle
}

func (c modelSessionPoolConfig[S]) procCap() int {
	if c.maxProcs > 0 {
		return c.maxProcs
	}
	return defaultModelSessionMaxProcs
}

type modelSessionEntry[S any] struct {
	key        string
	instanceID string
	signature  string
	session    S
	hasSession bool
	lastUsed   time.Time
	busy       bool
}

type modelSessionPool[S any] struct {
	mu          sync.Mutex
	prunedRoots map[string]bool
	sessions    map[string]*modelSessionEntry[S]
	idle        *time.Timer
	idleTurn    int
}

func (p *modelSessionPool[S]) acquire(
	cfg modelSessionPoolConfig[S],
	key, expectedInstanceID, signature, root string,
	logger *slog.Logger,
	start func() (S, error),
) (*modelSessionEntry[S], error) {
	p.mu.Lock()
	if p.sessions == nil {
		p.sessions = map[string]*modelSessionEntry[S]{}
	}
	existing := p.sessions[key]
	if existing != nil && existing.busy {
		p.mu.Unlock()
		return nil, cfg.busyErr
	}
	var toStop []S
	if existing != nil && (existing.signature != signature || !existing.hasSession || !cfg.alive(existing.session)) {
		delete(p.sessions, key)
		if existing.hasSession {
			toStop = append(toStop, existing.session)
		}
		existing = nil
	}
	if expectedInstanceID != "" && (existing == nil || existing.instanceID != expectedInstanceID) {
		if len(toStop) > 0 {
			p.armIdleLocked(cfg)
		}
		p.mu.Unlock()
		for _, victim := range toStop {
			cfg.stop(victim)
		}
		return nil, ErrModelSessionMismatch
	}
	if existing == nil && len(p.sessions) >= cfg.procCap() {
		victim := p.oldestIdleLocked()
		if victim == nil {
			if len(toStop) > 0 {
				p.armIdleLocked(cfg)
			}
			p.mu.Unlock()
			for _, victim := range toStop {
				cfg.stop(victim)
			}
			return nil, cfg.busyErr
		}
		delete(p.sessions, victim.key)
		if victim.hasSession {
			toStop = append(toStop, victim.session)
		}
	}
	if existing != nil {
		existing.busy = true
		p.armIdleLocked(cfg)
		p.mu.Unlock()
		for _, victim := range toStop {
			cfg.stop(victim)
		}
		return existing, nil
	}

	needPrune := false
	if root != "" {
		if p.prunedRoots == nil {
			p.prunedRoots = map[string]bool{}
		}
		if !p.prunedRoots[root] {
			p.prunedRoots[root] = true
			needPrune = true
		}
	}
	placeholder := &modelSessionEntry[S]{key: key, signature: signature, busy: true}
	p.sessions[key] = placeholder
	p.armIdleLocked(cfg)
	p.mu.Unlock()

	for _, victim := range toStop {
		cfg.stop(victim)
	}
	if needPrune {
		_, _ = localworkspace.PruneTaskTempDirs(root, logger)
	}
	started, startErr := start()
	if startErr != nil {
		p.mu.Lock()
		if p.sessions[key] == placeholder {
			delete(p.sessions, key)
		}
		p.armIdleLocked(cfg)
		p.mu.Unlock()
		return nil, startErr
	}

	p.mu.Lock()
	if p.sessions[key] == placeholder {
		placeholder.session = started
		placeholder.hasSession = true
		placeholder.instanceID = newModelSessionInstanceID()
		placeholder.lastUsed = time.Now()
		p.mu.Unlock()
		return placeholder, nil
	}
	// Close() retired all sessions while this process was starting.
	p.mu.Unlock()
	cfg.stop(started)
	return nil, context.Canceled
}

func (p *modelSessionPool[S]) replace(entry *modelSessionEntry[S], next S) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessions[entry.key] != entry {
		return false
	}
	entry.session = next
	entry.hasSession = true
	entry.instanceID = newModelSessionInstanceID()
	entry.lastUsed = time.Now()
	return true
}

func (p *modelSessionPool[S]) release(
	cfg modelSessionPoolConfig[S],
	entry *modelSessionEntry[S],
	retire bool,
	stopRetire func(S),
) (retained bool, instanceID string) {
	p.mu.Lock()
	entry.busy = false
	entry.lastUsed = time.Now()
	alive := entry.hasSession && cfg.alive(entry.session)
	shouldRetire := retire || !alive
	inPool := p.sessions[entry.key] == entry
	var (
		toStop S
		doStop bool
	)
	if shouldRetire {
		if inPool {
			delete(p.sessions, entry.key)
		}
		if entry.hasSession {
			toStop = entry.session
			doStop = true
		}
	}
	retained = !shouldRetire && inPool
	if retained {
		instanceID = entry.instanceID
	}
	p.armIdleLocked(cfg)
	p.mu.Unlock()

	if doStop {
		if stopRetire != nil {
			stopRetire(toStop)
		} else {
			cfg.stop(toStop)
		}
	}
	return retained, instanceID
}

func (p *modelSessionPool[S]) close(stop func(S)) {
	p.mu.Lock()
	p.stopIdleLocked()
	all := make([]S, 0, len(p.sessions))
	for key, entry := range p.sessions {
		if entry.hasSession {
			all = append(all, entry.session)
		}
		delete(p.sessions, key)
	}
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, sess := range all {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stop(sess)
		}()
	}
	wg.Wait()
}

func (p *modelSessionPool[S]) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sessions)
}

func (p *modelSessionPool[S]) lookup(key string) (S, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.sessions[key]
	if entry == nil || !entry.hasSession {
		var zero S
		return zero, false
	}
	return entry.session, true
}

func (p *modelSessionPool[S]) oldestIdleLocked() *modelSessionEntry[S] {
	var oldest *modelSessionEntry[S]
	for _, entry := range p.sessions {
		if entry.busy {
			continue
		}
		if oldest == nil || entry.lastUsed.Before(oldest.lastUsed) {
			oldest = entry
		}
	}
	return oldest
}

func (p *modelSessionPool[S]) stopIdleLocked() {
	p.idleTurn++
	if p.idle != nil {
		p.idle.Stop()
		p.idle = nil
	}
}

func (p *modelSessionPool[S]) armIdleLocked(cfg modelSessionPoolConfig[S]) {
	p.stopIdleLocked()
	if len(p.sessions) == 0 {
		return
	}
	idle := cfg.idleDuration()
	now := time.Now()
	var nextDelay time.Duration
	hasIdle := false
	for _, entry := range p.sessions {
		if entry.busy {
			continue
		}
		remaining := idle - now.Sub(entry.lastUsed)
		if remaining < 0 {
			remaining = 0
		}
		if !hasIdle || remaining < nextDelay {
			nextDelay = remaining
			hasIdle = true
		}
	}
	if !hasIdle {
		return
	}
	turn := p.idleTurn
	p.idle = time.AfterFunc(nextDelay, func() {
		var expired []S
		p.mu.Lock()
		if p.idleTurn == turn {
			p.idle = nil
			cutoff := time.Now().Add(-cfg.idleDuration())
			for key, entry := range p.sessions {
				if !entry.busy && !entry.lastUsed.After(cutoff) {
					delete(p.sessions, key)
					if entry.hasSession {
						expired = append(expired, entry.session)
					}
				}
			}
			p.armIdleLocked(cfg)
		}
		p.mu.Unlock()
		for _, sess := range expired {
			cfg.stop(sess)
		}
	})
}
