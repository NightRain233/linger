package localmodels

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/process"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/redact"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

// Defaults for Options left zero.
const (
	defaultProgressInterval = 2 * time.Second
	defaultStatusTimeout    = 2 * time.Minute
	defaultActionTimeout    = 15 * time.Minute
	// maxRereadInterval bounds the backoff of status reads after failures.
	maxRereadInterval = time.Minute
	tailPollInterval  = 100 * time.Millisecond
	// maxEventLine bounds one streamed JSONL event line from a running job.
	maxEventLine = 1 << 20
	// maxStatusOutputBytes bounds a single buffered library status document
	// (aligned with the 4 MiB Runner Gateway frame limit for up to 1024 models).
	maxStatusOutputBytes = 4 << 20
	// defaultEnsureLoadTimeout bounds how long a Run waits for its model to
	// load before it starts.
	defaultEnsureLoadTimeout = 10 * time.Minute
	// firstReadTimeout bounds the status read a Run waits for when the
	// Library has none yet.
	firstReadTimeout = 5 * time.Second
	// defaultIdleUnloadTTL disables automatic idle unload by default so loaded
	// local models remain resident unless a positive Options.IdleUnloadTTL is
	// configured (avoiding half-unloaded state if gateway deregistration fails).
	defaultIdleUnloadTTL time.Duration = 0
	// defaultIdleSweepInterval bounds how often the idle sweeper checks for
	// loaded models past their idle TTL.
	defaultIdleSweepInterval = 30 * time.Second
	// Bounded capture for non-JSON stderr lines written to a job output file.
	maxJobStderrRingLines = 20
	maxJobStderrLineLen   = 400
	maxJobStderrLogLines  = 50
	jobStderrBurstLines   = 5
	jobStderrLogInterval  = 5 * time.Second
)

// Options configures a Library.
type Options struct {
	// Tool is nil on a Computer the installer gave no localmodels tool.
	Tool *Tool
	// ToolHandle provides an atomic swappable tool handle shared across
	// Library, ModelSource, SpeechLibrary, and TtsLibrary. When nil, New wraps
	// Tool in a fresh ToolHandle.
	ToolHandle *ToolHandle
	// Environment is the base process environment of every tool call.
	Environment map[string]string
	// JobDirectory holds the output file of each running download or load.
	JobDirectory string
	// ProbeCacheDirectory holds concurrency-probes.json. When empty, New falls
	// back to filepath.Dir(JobDirectory), then Tool.StateDirectory.
	ProbeCacheDirectory string
	// Publish receives every new snapshot, in order. It is called only from
	// Act and Refresh and the jobs they start.
	Publish func(wire.LocalModelsSnapshot)
	// RuntimeChanged is told that a model was loaded or unloaded, which
	// changes the model list Pi reports.
	RuntimeChanged func()
	// CatalogChanged is told that the downloaded library models the Pi
	// catalog lists changed, including on the first read that finds any.
	CatalogChanged func()
	// ProgressInterval bounds how often job progress is published.
	ProgressInterval time.Duration
	StatusTimeout    time.Duration
	ActionTimeout    time.Duration
	// EnsureLoadTimeout bounds EnsureLoaded's wait for one model.
	EnsureLoadTimeout time.Duration
	// WarmupPrefix runs post-load static prefix warm-up for loaded PolyStrata models.
	WarmupPrefix func(ctx context.Context, target PrefixWarmupTarget) (bool, error)
	// OnPrefixWarmupInvalidated runs whenever a model's prefix warm-up state is
	// cleared or canceled (empty piModel invalidates all models). Callbacks must
	// be non-blocking and must not re-enter Library.
	OnPrefixWarmupInvalidated func(piModel string)
	// IdleUnloadTTL is how long a loaded model may sit unused before automatic
	// `library unload`. Zero or negative disables idle auto-unload (the default);
	// a positive duration enables the idle sweeper for that idle span.
	IdleUnloadTTL time.Duration
	// IdleSweepInterval controls how often the idle sweeper ticks. Zero uses
	// defaultIdleSweepInterval (30s).
	IdleSweepInterval time.Duration
	// ManagedPiRoots caches verified managed Pi roots for Run startup sync.
	ManagedPiRoots *ManagedPiRootCache
	// WithPiSettingsSync coordinates managed Pi settings.json writes with an
	// active localmodels source apply when provided.
	WithPiSettingsSync func(func())
	// Now overrides the clock; nil uses time.Now.
	Now func() time.Time
}

// Library runs the localmodels tool for one Computer.
//
// Acknowledgement: an action is refused when the tool refuses it, and the
// tool validates every precondition before it starts work. A download or
// load therefore runs as a child process whose first event line decides the
// answer: a progress or result line means the tool passed validation and
// recorded its job (accepted); an error line before any progress is the
// refusal, with the tool's code and structured fields; an exit without any
// event is TOOL_FAILED. unload, remove and cancel are answered when the tool
// finishes. When the command's expiry passes before the tool decides, the
// Library gives no answer (the requester reports the action as unconfirmed)
// and the outcome reaches the owner only through snapshots.
//
// Jobs outlive the Daemon: the child runs in its own process group and
// writes to a file, not a pipe, so a Daemon restart neither signals it nor
// breaks its output. A restarted Daemon trusts `library status`, which
// reads the job records localmodels keeps on disk, and polls it while a job
// it did not start is running.
type Library struct {
	toolHandle         *ToolHandle
	environment        map[string]string
	jobDirectory       string
	publish            func(wire.LocalModelsSnapshot)
	runtimeChanged     func()
	catalogChanged     func()
	progressInterval   time.Duration
	statusTimeout      time.Duration
	actionTimeout      time.Duration
	ensureLoadTimeout  time.Duration
	idleUnloadTTL      time.Duration
	idleSweepInterval  time.Duration
	managedPiRoots     *ManagedPiRootCache
	withPiSettingsSync func(func())
	now                func() time.Time
	healthCheck        func(ctx context.Context, healthURL string) bool
	ctx                context.Context
	stop               context.CancelFunc

	// refreshMu serializes status reads so an older read never replaces a
	// newer one.
	refreshMu sync.Mutex
	// publishMu orders updates of current with their Publish calls.
	publishMu sync.Mutex
	// wg counts the goroutines Close waits for. Every Add happens under mu
	// after checking closed, so none races with Close's Wait.
	wg      sync.WaitGroup
	mu      sync.Mutex
	closed  bool
	current *wire.LocalModelsSnapshot
	specs   []DirectPiModelSpec
	specGen uint64
	// loaded identifies the loaded models of the last status read; nil
	// before the first one.
	loaded *string
	// testWaiting and testInstallerBusy let tests order goroutines: they
	// are told when waitLoaded starts and when a lock probe finds the
	// installer busy. Nil outside tests.
	testWaiting       func(id string)
	testInstallerBusy func()
	// catalog identifies the models the Pi catalog lists from the last
	// status read (catalogKey); nil before the first one.
	catalog *string
	// unreadable is whether the last status read failed.
	unreadable      bool
	jobs            map[string]*job
	downloadTracker *downloadProgressTracker
	probes          map[string]*activeProbe
	probeUnknown    map[string]probeFingerprint
	polySlots       map[string]polySlotResult
	// polySlotGenerations fences in-flight slot lookups against lifecycle changes.
	polySlotGenerations       map[string]uint64
	prober                    *concurrencyProber
	warmupPrefix              func(ctx context.Context, target PrefixWarmupTarget) (bool, error)
	onPrefixWarmupInvalidated func(piModel string)
	prefixWarmups             map[string]*activePrefixWarmup
	prefixWarmed              map[string]prefixWarmupFingerprint
	prefixWarmupRetryBackoffs []time.Duration
	// causes holds, by model, the cause the last job's error line gave. The
	// tool's status keeps only the code, so each read puts the cause back on
	// a row that still fails with that code.
	causes        map[string]*wire.LocalModelError
	lastProgress  time.Time
	progressTimer *time.Timer
	// progressTimerID tells a timer callback that already fired whether it
	// is still the pending one.
	progressTimerID uint64
	polling         bool
	// changed is closed and replaced whenever current changes; commits
	// counts those changes.
	changed chan struct{}
	commits uint64
	// jobEnded holds, by model, commits at the moment its last supervised
	// job ended; only a later change reflects that job's outcome.
	jobEnded map[string]uint64
	// ensures serializes EnsureLoaded by model ID.
	ensures map[string]*ensureLoad
	// activity tracks active use leases and last-used timestamps by model ID
	// for idle auto-unload.
	activity map[string]*modelActivity
	// unloading tracks model IDs currently being unloaded by the idle sweeper
	// so EnsureLoaded and IsLoadedHealthy never take the cached-loaded fast path
	// against a model server that is shutting down.
	unloading map[string]struct{}
	// pendingEngineUpgrades queues owner-requested in-place engine upgrades
	// deferred until the last active inference lease for that model releases.
	pendingEngineUpgrades map[string]pendingEngineUpgrade
	// engineUpgrades tracks live staging/restarting overlays by model ID.
	engineUpgrades map[string]*engineUpgradeOverlay
	// engineUpgradeNotices holds terminal rollback/failure notices overlaid onto
	// engine_update without altering model.State.
	engineUpgradeNotices map[string]*engineUpgradeNotice
	engineUpgradeSeq     uint64
	// healthURLs caches validated explicit loopback health_url endpoints from
	// runtime-index.json keyed by model ID so warm-cache health probes honor
	// custom health paths without extra disk I/O.
	healthURLs map[string]cachedHealthEndpoint
	// diskEngines caches normalized serving engine names keyed by canonical
	// local Pi model selector for disk-synced models before a Python status
	// snapshot populates current.
	diskEngines map[string]string
	// thinkingControls caches llama.cpp /props thinking-control modes keyed by
	// "<normalizedBaseURL>|<servedModel>" so disk fast-path checks never hit
	// the network on the user message -> provider_ready critical path.
	thinkingControls map[string]string
	// settleOnce starts the one installer lock probe; settledCh closes when
	// it ends.
	settleOnce sync.Once
	settledCh  chan struct{}
	// settleWaited reports whether the installer lock probe found the lock
	// busy before settling; postSettleSnapshot reports whether current came
	// from an available status read that started after settling ended.
	settleWaited       bool
	postSettleSnapshot bool
	lastRefreshAt      time.Time
	installerLockWait  time.Duration
	installerLockRetry time.Duration
	// bgRefreshRunning and bgRefreshPending (guarded by mu) coalesce async
	// background Refresh calls triggered by zero-Python fast paths while
	// ensuring any invalidation arriving mid-refresh triggers one trailing
	// Refresh after the in-flight one finishes.
	bgRefreshRunning bool
	bgRefreshPending bool
	// bgRefreshDelay defers the first background Refresh slightly off the
	// immediate user message -> provider_ready path.
	bgRefreshDelay time.Duration
	// backgroundRefresh overrides RefreshAsync in tests. Nil uses RefreshAsync.
	backgroundRefresh func()
	// lifecycleMu serializes full stop and startup restore operations.
	lifecycleMu sync.Mutex
	// restoreCancels tracks cancel functions for in-flight startup restores so
	// StopAll or Close preempts every restore (whether async or direct) before
	// cancelling pre-launch loads. Guarded by mu.
	restoreCancels map[uint64]context.CancelFunc
	nextRestoreID  uint64
	// stopGen, stoppingCount, launchCtx/launchCancel, and activePreLaunch/preLaunchZero
	// (all guarded by mu) fence pre-launch startLoad / startJob goroutines
	// against StopAll so a preempted load or download cannot spawn a detached
	// localmodels child after StopAll begins.
	stopGen         uint64
	stoppingCount   int
	launchCtx       context.Context
	launchCancel    context.CancelFunc
	activePreLaunch int
	preLaunchZero   chan struct{}
}

type cachedHealthEndpoint struct {
	baseURL   string
	healthURL string
}

type modelActivity struct {
	activeLeases int
	lastUsedAt   time.Time
}

type job struct {
	action Action
}

// New returns a Library. Close stops its supervision; jobs keep running.
func New(options Options) *Library {
	ctx, stop := context.WithCancel(context.Background())
	launchCtx, launchCancel := context.WithCancel(ctx)
	idleUnloadTTL := defaultIdleUnloadTTL
	switch {
	case options.IdleUnloadTTL < 0:
		idleUnloadTTL = 0
	case options.IdleUnloadTTL > 0:
		idleUnloadTTL = options.IdleUnloadTTL
	}
	idleSweepInterval := options.IdleSweepInterval
	if idleSweepInterval <= 0 {
		idleSweepInterval = defaultIdleSweepInterval
	}
	nowFunc := options.Now
	if nowFunc == nil {
		nowFunc = time.Now
	}
	handle := options.ToolHandle
	if handle == nil {
		handle = NewToolHandle(options.Tool)
	}
	initialTool := handle.Current()
	library := &Library{
		toolHandle: handle, environment: options.Environment, jobDirectory: options.JobDirectory,
		publish: options.Publish, runtimeChanged: options.RuntimeChanged, catalogChanged: options.CatalogChanged,
		progressInterval: options.ProgressInterval, statusTimeout: options.StatusTimeout, actionTimeout: options.ActionTimeout,
		ensureLoadTimeout:         options.EnsureLoadTimeout,
		warmupPrefix:              options.WarmupPrefix,
		onPrefixWarmupInvalidated: options.OnPrefixWarmupInvalidated,
		idleUnloadTTL:             idleUnloadTTL, idleSweepInterval: idleSweepInterval,
		managedPiRoots:     options.ManagedPiRoots,
		withPiSettingsSync: options.WithPiSettingsSync,
		now:                nowFunc, healthCheck: gatewayAnswers, ctx: ctx, stop: stop, jobs: make(map[string]*job), downloadTracker: newDownloadProgressTracker(defaultDownloadStallGrace), probes: make(map[string]*activeProbe), probeUnknown: make(map[string]probeFingerprint),
		polySlots:           make(map[string]polySlotResult),
		polySlotGenerations: make(map[string]uint64),
		prefixWarmups:       make(map[string]*activePrefixWarmup), prefixWarmed: make(map[string]prefixWarmupFingerprint),
		causes:            make(map[string]*wire.LocalModelError),
		installerLockWait: defaultInstallerLockWait, installerLockRetry: defaultInstallerLockRetry, settledCh: make(chan struct{}),
		changed: make(chan struct{}), jobEnded: make(map[string]uint64), ensures: make(map[string]*ensureLoad),
		activity: make(map[string]*modelActivity), unloading: make(map[string]struct{}),
		pendingEngineUpgrades: make(map[string]pendingEngineUpgrade),
		engineUpgrades:        make(map[string]*engineUpgradeOverlay),
		engineUpgradeNotices:  make(map[string]*engineUpgradeNotice),
		healthURLs:            make(map[string]cachedHealthEndpoint),
		diskEngines:           make(map[string]string),
		thinkingControls:      make(map[string]string),
		bgRefreshDelay:        250 * time.Millisecond,
		launchCtx:             launchCtx,
		launchCancel:          launchCancel,
	}
	probeCacheDir := options.ProbeCacheDirectory
	if probeCacheDir == "" && options.JobDirectory != "" {
		probeCacheDir = filepath.Dir(options.JobDirectory)
	}
	toolStateDir := ""
	if initialTool != nil {
		toolStateDir = initialTool.StateDirectory
	}
	if probeCacheDir == "" {
		probeCacheDir = toolStateDir
	}
	library.prober = newConcurrencyProber(probeCacheDir, toolStateDir)
	if library.ensureLoadTimeout <= 0 {
		library.ensureLoadTimeout = defaultEnsureLoadTimeout
	}
	if library.progressInterval <= 0 {
		library.progressInterval = defaultProgressInterval
	}
	if library.statusTimeout <= 0 {
		library.statusTimeout = defaultStatusTimeout
	}
	if library.actionTimeout <= 0 {
		library.actionTimeout = defaultActionTimeout
	}
	if library.publish == nil {
		library.publish = func(wire.LocalModelsSnapshot) {}
	}
	if library.runtimeChanged == nil {
		library.runtimeChanged = func() {}
	}
	if library.catalogChanged == nil {
		library.catalogChanged = func() {}
	}
	if library.jobDirectory != "" {
		// Output files of jobs a previous Daemon started are no longer read.
		_ = os.RemoveAll(library.jobDirectory)
	}
	if initialTool != nil && library.idleUnloadTTL > 0 && library.track(1) {
		go func() {
			defer library.wg.Done()
			library.runIdleSweeper()
		}()
	}
	return library
}

// ToolHandle returns the atomic ToolHandle backing this Library.
func (l *Library) ToolHandle() *ToolHandle {
	if l == nil {
		return nil
	}
	return l.toolHandle
}

// ActiveJobCount reports the number of active localmodels CLI download, load,
// unload, pre-launch, or adopted jobs. Active LLM inference leases are
// intentionally excluded so kit hot-swaps never wait on or interrupt chat turns.
func (l *Library) ActiveJobCount() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	count := len(l.jobs) + l.activePreLaunch + len(l.unloading)
	for id := range l.engineUpgrades {
		if _, counted := l.jobs[id]; !counted {
			count++
		}
	}
	if l.current != nil {
		for i := range l.current.Models {
			if l.isAdoptedJobLocked(&l.current.Models[i]) {
				count++
			}
		}
	}
	return count
}

func (l *Library) isStoppingOrClosed() bool {
	stopping, _ := l.stopState()
	return stopping
}

func (l *Library) stopState() (stopping bool, stopGen uint64) {
	if l == nil {
		return false, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed || l.stoppingCount > 0, l.stopGen
}

func (l *Library) currentTool() *Tool {
	if l == nil {
		return nil
	}
	return l.toolHandle.Current()
}

// Close stops supervision and polling, and returns only after the Library's
// goroutines have returned, so nothing it started writes into the job
// directory afterwards. Running jobs (the tool's download and load
// processes) continue.
func (l *Library) Close() {
	l.stop()
	l.mu.Lock()
	l.closed = true
	if l.progressTimer != nil {
		l.progressTimer.Stop()
	}
	l.cancelAllPrefixWarmupsLocked()
	l.cancelStartupRestoreLocked()
	clear(l.pendingEngineUpgrades)
	if l.launchCancel != nil {
		l.launchCancel()
		l.launchCancel = nil
	}
	l.mu.Unlock()
	l.wg.Wait()
}

// track reserves n goroutines for Close to wait for, or reports false once
// the Library is closed.
func (l *Library) track(n int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.wg.Add(n)
	return true
}

// closedRefusal answers an action that arrives after Close.
var closedRefusal = wire.LocalModelActionRefusal{Code: CodeToolFailed, Detail: "local model supervision has stopped"}

// stoppingRefusal answers a load or download fenced by an in-flight StopAll.
var stoppingRefusal = wire.LocalModelActionRefusal{Code: CodeToolFailed, Detail: "local models are stopping"}

func (l *Library) launchRefusalLocked(gen uint64) *wire.LocalModelActionRefusal {
	if l.closed {
		refusal := closedRefusal
		return &refusal
	}
	if l.stoppingCount > 0 || l.stopGen != gen {
		refusal := stoppingRefusal
		return &refusal
	}
	return nil
}

func (l *Library) checkLaunchAllowed(gen uint64) *wire.LocalModelActionRefusal {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.launchRefusalLocked(gen)
}

func (l *Library) enterPreLaunch() (context.Context, uint64, *wire.LocalModelActionRefusal) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		refusal := closedRefusal
		return nil, 0, &refusal
	}
	if l.stoppingCount > 0 {
		refusal := stoppingRefusal
		return nil, 0, &refusal
	}
	l.wg.Add(1)
	if l.activePreLaunch == 0 {
		l.preLaunchZero = make(chan struct{})
	}
	l.activePreLaunch++
	return l.launchCtx, l.stopGen, nil
}

func (l *Library) leavePreLaunch() {
	l.mu.Lock()
	l.activePreLaunch--
	if l.activePreLaunch == 0 && l.preLaunchZero != nil {
		close(l.preLaunchZero)
		l.preLaunchZero = nil
	}
	l.mu.Unlock()
}

func (l *Library) reserveLaunch(gen uint64) *wire.LocalModelActionRefusal {
	l.mu.Lock()
	defer l.mu.Unlock()
	if refusal := l.launchRefusalLocked(gen); refusal != nil {
		return refusal
	}
	l.wg.Add(2)
	return nil
}

// beginStopAll cancels any in-flight startup restore and fences all in-flight
// and incoming pre-launch startLoad / startJob goroutines so none can spawn a
// detached localmodels child after StopAll starts. Cancelling restore contexts
// before launchCancel ensures a preempted RestoreOnStartup observes
// context.Canceled rather than treating stoppingRefusal as a load error and
// clearing resume-models.json. The returned release function must be called
// when StopAll returns.
func (l *Library) beginStopAll() func() {
	l.mu.Lock()
	l.cancelStartupRestoreLocked()
	clear(l.pendingEngineUpgrades)
	l.stoppingCount++
	l.stopGen++
	if l.launchCancel != nil {
		l.launchCancel()
		l.launchCancel = nil
	}
	if !l.closed {
		l.launchCtx, l.launchCancel = context.WithCancel(l.ctx)
	}
	l.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			if l.stoppingCount > 0 {
				l.stoppingCount--
			}
			l.mu.Unlock()
		})
	}
}

// waitPreLaunch waits until all pre-launch startLoad / startJob goroutines
// that entered before StopAll have exited or ctx expires.
func (l *Library) waitPreLaunch(ctx context.Context) {
	for {
		l.mu.Lock()
		ch := l.preLaunchZero
		l.mu.Unlock()
		if ch == nil {
			return
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return
		}
	}
}

// Specs returns the last observed direct-mode Pi specs for loaded local models.
func (l *Library) Specs() []DirectPiModelSpec {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.specs)
}

// PiSpecForModel returns the cached DirectPiModelSpec for a loaded local model
// matching piModel, if any.
func (l *Library) PiSpecForModel(piModel string) (DirectPiModelSpec, bool) {
	if l == nil || strings.TrimSpace(piModel) == "" {
		return DirectPiModelSpec{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, spec := range l.specs {
		if sameLocalPiModel(spec.PiModel, piModel) {
			return spec, true
		}
	}
	return DirectPiModelSpec{}, false
}

// RefreshAsync schedules a coalesced background Refresh off the caller's
// critical path so full catalog and pool metadata are populated without
// blocking user requests. If another RefreshAsync arrives while one is already
// running, a single trailing Refresh runs immediately afterwards so post-unload
// or post-switch state is never overwritten by an older in-flight read.
func (l *Library) RefreshAsync() {
	tool := l.currentTool()
	if tool == nil || !tool.installed() {
		return
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.bgRefreshPending = true
	if l.bgRefreshRunning {
		l.mu.Unlock()
		return
	}
	l.bgRefreshRunning = true
	l.wg.Add(1)
	delay := l.bgRefreshDelay
	l.mu.Unlock()

	go func() {
		defer l.wg.Done()
		stopped := false
		defer func() {
			if stopped {
				return
			}
			l.mu.Lock()
			l.bgRefreshRunning = false
			if l.closed || l.ctx.Err() != nil {
				l.bgRefreshPending = false
			}
			l.mu.Unlock()
		}()
		first := true
		for {
			if first && delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-l.ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			first = false
			l.mu.Lock()
			if l.closed || l.ctx.Err() != nil || !l.bgRefreshPending {
				l.bgRefreshRunning = false
				if l.closed || l.ctx.Err() != nil {
					l.bgRefreshPending = false
				}
				stopped = true
				l.mu.Unlock()
				return
			}
			l.bgRefreshPending = false
			l.mu.Unlock()
			l.Refresh(l.ctx)
		}
	}()
}

func (l *Library) scheduleBackgroundRefresh() {
	if l.backgroundRefresh != nil {
		l.backgroundRefresh()
		return
	}
	l.RefreshAsync()
}

type diskLoadedFastPathOptions struct {
	touchActivity   bool
	scheduleRefresh bool
}

func (l *Library) recordHealthURL(rec diskModelRecord) {
	if l == nil || rec.ID == "" || strings.TrimSpace(rec.HealthURL) == "" {
		return
	}
	base := rec.effectiveBaseURL()
	health := rec.healthURL()
	if base == "" || health == "" {
		return
	}
	l.mu.Lock()
	if l.healthURLs == nil {
		l.healthURLs = make(map[string]cachedHealthEndpoint)
	}
	l.healthURLs[rec.ID] = cachedHealthEndpoint{baseURL: base, healthURL: health}
	l.mu.Unlock()
}

func (l *Library) recordHealthURLIfStopGen(rec diskModelRecord, expectedStopGen uint64) bool {
	if l == nil {
		return false
	}
	base := rec.effectiveBaseURL()
	health := rec.healthURL()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.stoppingCount > 0 || l.stopGen != expectedStopGen {
		return false
	}
	if rec.ID != "" && strings.TrimSpace(rec.HealthURL) != "" && base != "" && health != "" {
		if l.healthURLs == nil {
			l.healthURLs = make(map[string]cachedHealthEndpoint)
		}
		l.healthURLs[rec.ID] = cachedHealthEndpoint{baseURL: base, healthURL: health}
	}
	return true
}

// tryDiskLoadedFastPath checks whether rec is a loaded on-disk model whose
// validated loopback /health endpoint answers 200 (300ms timeout, no proxy)
// and, if so, ensures pi-home/.pi/agent/models.json is synced.
func (l *Library) tryDiskLoadedFastPath(
	ctx context.Context,
	scan diskScanResult,
	rec diskModelRecord,
	opts diskLoadedFastPathOptions,
) bool {
	if rec.State != "loaded" {
		return false
	}
	l.mu.Lock()
	unloading := l.isUnloadingLocked(rec.ID)
	_, jobRunning := l.jobs[rec.ID]
	_, probing := l.probes[rec.ID]
	stopping := l.closed || l.stoppingCount > 0
	startStopGen := l.stopGen
	l.mu.Unlock()
	if unloading || jobRunning || probing || stopping {
		return false
	}
	healthURL := rec.healthURL()
	if healthURL == "" || !l.probeHealth(ctx, healthURL) {
		return false
	}
	if !l.recordHealthURLIfStopGen(rec, startStopGen) {
		return false
	}
	spec, ok := rec.toDirectPiSpec()
	if !ok {
		return false
	}
	l.ensureDiskPiProfileSynced(scan.records, spec, startStopGen)
	if opts.touchActivity && !l.touchActivityIfNotUnloading(rec.ID) {
		return false
	}
	if opts.scheduleRefresh {
		l.scheduleBackgroundRefresh()
	}
	return true
}

// directLoadStateFromDisk reports whether rec can bypass a pre-load
// `library status` fork and go straight to `library load <id>` (or immediate
// MODEL_NOT_DOWNLOADED for stopped downloads / INVALID_STATE for retired
// models). Loaded/starting records whose fast /health probe missed and
// HEALTH_CHECK_FAILED records fall through to Refresh so library status (2s
// probe) and needsUnloadBeforeLoad handle recovery authoritatively.
func (l *Library) directLoadStateFromDisk(ctx context.Context, rec diskModelRecord) (string, bool) {
	tool := l.currentTool()
	if ctx.Err() != nil || tool == nil {
		return "", false
	}
	l.mu.Lock()
	unloading := l.isUnloadingLocked(rec.ID)
	_, jobRunning := l.jobs[rec.ID]
	_, probing := l.probes[rec.ID]
	l.mu.Unlock()
	if unloading || jobRunning || probing || hasDiskJobFile(tool.StateDirectory, rec.ID) {
		return "", false
	}
	switch rec.State {
	case "idle":
		return "idle", true
	case "failed":
		if rec.ErrorCode == "" || rec.ErrorCode == "HEALTH_CHECK_FAILED" {
			return "", false
		}
		if slices.Contains(stoppedDownloadCodes, rec.ErrorCode) {
			return stateDownloadStopped, true
		}
		if rec.ErrorCode == "INVALID_STATE" {
			return stateInvalidState, true
		}
		return "failed", true
	default:
		return "", false
	}
}

// BootstrapDiskFastPath scans on-disk library records and ensures any already
// loaded, healthy local model is materialized in pi-home/.pi/agent/models.json
// without spawning Python.
func (l *Library) BootstrapDiskFastPath(ctx context.Context) {
	tool := l.currentTool()
	if tool == nil || !tool.installed() || tool.StateDirectory == "" {
		return
	}
	stopping, startStopGen := l.stopState()
	if stopping {
		return
	}
	scan := readDiskModelRecords(tool.StateDirectory)
	for _, rec := range scan.records {
		if ctx.Err() != nil {
			return
		}
		if rec.State != "loaded" {
			continue
		}
		healthURL := rec.healthURL()
		if healthURL == "" || !l.probeHealth(ctx, healthURL) {
			continue
		}
		if !l.recordHealthURLIfStopGen(rec, startStopGen) {
			return
		}
		if spec, ok := rec.toDirectPiSpec(); ok {
			enriched := l.enrichLocalSpecsThinkingControl(ctx, []DirectPiModelSpec{spec}, startStopGen)
			l.ensureDiskPiProfileSynced(scan.records, enriched[0], startStopGen)
		}
	}
}

// PublishCachedIfFresh republishes the cached library snapshot on Gateway
// reconnect when it is recent and still matches on-disk records and loopback
// engine health, avoiding a cold Python `library status` fork.
func (l *Library) PublishCachedIfFresh(ctx context.Context) bool {
	if l == nil {
		return false
	}
	tool := l.currentTool()
	if tool == nil || !tool.installed() {
		l.Refresh(ctx)
		return true
	}
	l.mu.Lock()
	if l.closed || l.current == nil || !l.current.Available {
		l.mu.Unlock()
		return false
	}
	snapshotTrusted := !l.settleWaited || l.postSettleSnapshot
	if !snapshotTrusted || l.lastRefreshAt.IsZero() || l.now().Sub(l.lastRefreshAt) > welcomeSnapshotCacheTTL {
		l.mu.Unlock()
		return false
	}
	if len(l.jobs) > 0 || len(l.unloading) > 0 || len(l.engineUpgrades) > 0 || len(l.pendingEngineUpgrades) > 0 || l.hasAdoptedJobLocked(*l.current) {
		l.mu.Unlock()
		return false
	}
	cached := cloneSnapshot(*l.current)
	cachedCommits := l.commits
	l.mu.Unlock()

	if hasAnyDiskJobFiles(tool.StateDirectory) {
		return false
	}
	scan := readDiskModelRecords(tool.StateDirectory)
	if scan.hadParseErrors {
		return false
	}
	cachedLoaded := make(map[string]struct{})
	for _, row := range cached.Models {
		if row.State != "loaded" {
			continue
		}
		healthy := false
		if rec, found := matchDiskModelByID(scan.records, row.ID); found && rec.State == "loaded" && row.Endpoint != nil &&
			rec.effectiveBaseURL() == normalizeEndpointURL(row.Endpoint.BaseURL) && strings.TrimSpace(rec.HealthURL) != "" {
			if healthURL := rec.healthURL(); healthURL != "" && l.probeHealth(ctx, healthURL) {
				l.recordHealthURL(rec)
				healthy = true
			}
		} else {
			healthy = l.cachedLoadedHealthy(ctx, row)
		}
		if !healthy {
			return false
		}
		cachedLoaded[row.ID] = struct{}{}
	}
	if scan.dirExists {
		diskLoaded := make(map[string]struct{})
		for _, rec := range scan.records {
			if rec.State == "loaded" {
				diskLoaded[rec.ID] = struct{}{}
			}
		}
		if len(diskLoaded) != len(cachedLoaded) {
			return false
		}
		for id := range diskLoaded {
			if _, ok := cachedLoaded[id]; !ok {
				return false
			}
		}
	}

	l.publishMu.Lock()
	defer l.publishMu.Unlock()
	l.mu.Lock()
	closed := l.closed
	newerCommitted := l.commits != cachedCommits
	l.mu.Unlock()
	if closed {
		return false
	}
	if newerCommitted {
		// A concurrent Refresh or Act already committed and published a newer
		// snapshot on the live stream while we probed; do not overwrite it.
		return true
	}
	l.publish(cached)
	return true
}

func mergeLoadedSpecsInto(existing, incoming []DirectPiModelSpec) []DirectPiModelSpec {
	if len(existing) == 0 {
		return slices.Clone(incoming)
	}
	out := slices.Clone(existing)
	for _, spec := range incoming {
		idx := slices.IndexFunc(out, func(cur DirectPiModelSpec) bool {
			return sameLocalPiModel(cur.PiModel, spec.PiModel) || (cur.Provider != "" && cur.Provider == spec.Provider && cur.Model == spec.Model)
		})
		if idx >= 0 {
			out[idx] = spec
		} else {
			out = append(out, spec)
		}
	}
	return out
}

func canonicalSpecPiModel(s DirectPiModelSpec) string {
	if strings.TrimSpace(s.PiModel) != "" {
		return s.PiModel
	}
	if s.Provider != "" && s.Model != "" {
		return s.Provider + "/" + s.Model
	}
	return ""
}

func sameDirectPiSpecConfig(a, b DirectPiModelSpec) bool {
	return a.Provider == b.Provider &&
		a.Model == b.Model &&
		sameLocalPiModel(canonicalSpecPiModel(a), canonicalSpecPiModel(b)) &&
		normalizeProviderBaseURLForMatch(a.BaseURL) == normalizeProviderBaseURLForMatch(b.BaseURL) &&
		a.ContextTokens == b.ContextTokens &&
		strings.TrimSpace(a.API) == strings.TrimSpace(b.API) &&
		a.Vision == b.Vision &&
		strings.TrimSpace(a.Name) == strings.TrimSpace(b.Name) &&
		strings.TrimSpace(a.APIKeyFile) == strings.TrimSpace(b.APIKeyFile) &&
		strings.TrimSpace(a.DefaultEffort) == strings.TrimSpace(b.DefaultEffort) &&
		normalizePiThinkingControl(a.ThinkingControl) == normalizePiThinkingControl(b.ThinkingControl) &&
		strings.EqualFold(strings.TrimSpace(a.Engine), strings.TrimSpace(b.Engine)) &&
		slices.Equal(a.Efforts, b.Efforts)
}

func localThinkingControlKey(spec DirectPiModelSpec) string {
	return normalizeEndpointURL(spec.BaseURL) + "|" + strings.TrimSpace(spec.Model)
}

func (l *Library) evictThinkingControlsForModelLocked(modelID string) {
	if len(l.thinkingControls) == 0 || modelID == "" {
		return
	}
	providerID := localPiProviderID(modelID)
	var baseURLs []string
	var piModels []string
	if l.current != nil {
		for _, row := range l.current.Models {
			if row.ID != modelID {
				continue
			}
			if row.Endpoint != nil {
				if base := normalizeEndpointURL(row.Endpoint.BaseURL); base != "" {
					baseURLs = append(baseURLs, base)
				}
			}
			if norm := NormalizeLocalPiModel(row.PiModel); norm != "" {
				piModels = append(piModels, norm)
			}
		}
	}
	for _, spec := range l.specs {
		if spec.Provider == providerID || (spec.PiModel != "" && slices.Contains(piModels, NormalizeLocalPiModel(spec.PiModel))) {
			delete(l.thinkingControls, localThinkingControlKey(spec))
		}
	}
	for key := range l.thinkingControls {
		base, model, ok := strings.Cut(key, "|")
		if !ok {
			continue
		}
		if slices.Contains(baseURLs, base) || model == modelID {
			delete(l.thinkingControls, key)
			continue
		}
		if providerID != "" && slices.Contains(piModels, NormalizeLocalPiModel(providerID+"/"+model)) {
			delete(l.thinkingControls, key)
		}
	}
}

func (l *Library) pruneThinkingControlsLocked(activeSpecs []DirectPiModelSpec) {
	if len(l.thinkingControls) == 0 {
		return
	}
	if len(activeSpecs) == 0 {
		clear(l.thinkingControls)
		return
	}
	activeKeys := make(map[string]struct{}, len(activeSpecs))
	for _, spec := range activeSpecs {
		activeKeys[localThinkingControlKey(spec)] = struct{}{}
	}
	for key := range l.thinkingControls {
		if _, ok := activeKeys[key]; !ok {
			delete(l.thinkingControls, key)
		}
	}
}

func (l *Library) applyCachedThinkingControls(specs []DirectPiModelSpec) []DirectPiModelSpec {
	if l == nil || len(specs) == 0 {
		return specs
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.thinkingControls) == 0 {
		return specs
	}
	out := slices.Clone(specs)
	for i := range out {
		if out[i].ThinkingControl == "" {
			if cached, ok := l.thinkingControls[localThinkingControlKey(out[i])]; ok {
				out[i].ThinkingControl = cached
			}
		}
	}
	return out
}

func (l *Library) cachedPolyStrataThinkingControlLocked(baseURL string) string {
	specRoot := strings.TrimSuffix(normalizeEndpointURL(baseURL), "/v1")
	if specRoot == "" {
		return ""
	}
	for _, result := range l.polySlots {
		if strings.TrimSuffix(normalizeEndpointURL(result.target.baseURL), "/v1") == specRoot {
			if tc := normalizePiThinkingControl(result.status.thinkingControl); tc != "" {
				return tc
			}
		}
	}
	return ""
}

func (l *Library) enrichLocalSpecsThinkingControl(ctx context.Context, specs []DirectPiModelSpec, expectedStopGen uint64) []DirectPiModelSpec {
	if l == nil || len(specs) == 0 {
		return specs
	}
	out := l.applyCachedThinkingControls(specs)
	for i := range out {
		spec := out[i]
		api := strings.TrimSpace(spec.API)
		if api == "" {
			api = "openai-completions"
		}
		if api != "openai-completions" || len(spec.Efforts) == 0 {
			continue
		}
		if _, ok := parseLoopbackHTTPURL(spec.BaseURL, true); !ok {
			continue
		}
		specEngine := strings.TrimSpace(spec.Engine)
		isPoly := (specEngine != "" && isPolyStrataEngine(normalizeEngineName(specEngine))) ||
			l.EngineForModel(canonicalSpecPiModel(spec)) == "polystrata"
		if isPoly {
			key := localThinkingControlKey(spec)
			l.mu.Lock()
			if l.closed || l.stoppingCount > 0 || l.stopGen != expectedStopGen {
				l.mu.Unlock()
				return out
			}
			// PolyStrata serves /v1/status rather than llama.cpp /props and
			// defaults to reasoning_effort="none" before /v1/status has been
			// probed (for example during BootstrapDiskFastPath). Cache in
			// l.thinkingControls only once /v1/status provides an authoritative
			// value, and always let a probed value override earlier defaults.
			probed := l.cachedPolyStrataThinkingControlLocked(spec.BaseURL)
			if probed != "" {
				if l.thinkingControls == nil {
					l.thinkingControls = make(map[string]string)
				}
				l.thinkingControls[key] = probed
				l.mu.Unlock()
				out[i].ThinkingControl = probed
				continue
			}
			l.mu.Unlock()
			if out[i].ThinkingControl == "" {
				out[i].ThinkingControl = piThinkingControlReasoningEffortNone
			}
			continue
		}
		if spec.ThinkingControl != "" {
			continue
		}
		l.mu.Lock()
		stale := l.closed || l.stoppingCount > 0 || l.stopGen != expectedStopGen
		l.mu.Unlock()
		if stale {
			return out
		}
		key := localThinkingControlKey(spec)
		probeCtx, cancel := context.WithTimeout(ctx, localLlamaPropsTimeout)
		detected := probeLlamaThinkingControl(probeCtx, nil, spec.BaseURL, readLocalAPIKey(spec.APIKeyFile), true)
		cancel()
		if detected != "" {
			l.mu.Lock()
			if l.closed || l.stoppingCount > 0 || l.stopGen != expectedStopGen {
				l.mu.Unlock()
				return out
			}
			if l.thinkingControls == nil {
				l.thinkingControls = make(map[string]string)
			}
			l.thinkingControls[key] = detected
			l.mu.Unlock()
			out[i].ThinkingControl = detected
		}
	}
	return out
}

func (l *Library) ensureDiskPiProfileSynced(records []diskModelRecord, targetSpec DirectPiModelSpec, expectedStopGen uint64) {
	tool := l.currentTool()
	if tool == nil || tool.StateDirectory == "" {
		return
	}
	stateDir := tool.StateDirectory
	if targetSpec.PiModel == "" && targetSpec.Provider != "" && targetSpec.Model != "" {
		targetSpec.PiModel = targetSpec.Provider + "/" + targetSpec.Model
	}
	if enriched := l.applyCachedThinkingControls([]DirectPiModelSpec{targetSpec}); len(enriched) == 1 {
		targetSpec = enriched[0]
	}
	l.mu.Lock()
	if l.closed || l.stoppingCount > 0 || l.stopGen != expectedStopGen {
		l.mu.Unlock()
		return
	}
	l.recordDiskEnginesLocked(records)
	// Merge only targetSpec (never pre-unload disk records) and do not bump
	// specGen so an authoritative Refresh still prunes unloaded providers.
	l.specs = mergeLoadedSpecsInto(l.specs, []DirectPiModelSpec{targetSpec})
	l.mu.Unlock()
	if managedPiMatchesLocalSpec(stateDir, targetSpec) {
		return
	}
	syncProfile := func() {
		l.mu.Lock()
		stillCurrent := !l.closed && l.stoppingCount == 0 && l.stopGen == expectedStopGen && slices.ContainsFunc(l.specs, func(s DirectPiModelSpec) bool {
			return sameDirectPiSpecConfig(s, targetSpec)
		})
		l.mu.Unlock()
		if !stillCurrent {
			return
		}
		if _, _, err := upsertLocalPiModelSpecs(stateDir, []DirectPiModelSpec{targetSpec}, ""); err != nil {
			slog.Warn("local_models.pi_profile_sync_failed", "error", err)
		}
	}
	if l.withPiSettingsSync != nil {
		l.withPiSettingsSync(syncProfile)
	} else {
		syncProfile()
	}
}

// FastLoadedSpecsForApply returns loaded DirectPiModelSpecs and (when
// localModelID is set) its pi_model using cached state or on-disk records +
// loopback /health, avoiding a synchronous Python `library status` fork during
// ModelSource.Apply.
func (l *Library) FastLoadedSpecsForApply(ctx context.Context, localModelID string) (specs []DirectPiModelSpec, preferredPiModel string, ok bool) {
	tool := l.currentTool()
	if tool == nil || !tool.installed() {
		return nil, "", false
	}
	l.mu.Lock()
	read := l.current != nil
	known := read && l.current.Available
	snapshotTrusted := !l.settleWaited || l.postSettleSnapshot
	var cachedSnapshot wire.LocalModelsSnapshot
	if known {
		cachedSnapshot = cloneSnapshot(*l.current)
	}
	cachedSpecs := slices.Clone(l.specs)
	unloadingTarget := localModelID != "" && (l.isUnloadingLocked(localModelID) || l.isEngineRestartingLocked(localModelID))
	l.mu.Unlock()
	if unloadingTarget {
		return nil, "", false
	}
	if known && snapshotTrusted {
		effectiveSpecs := specsFromSnapshot(tool.StateDirectory, cachedSnapshot, cachedSpecs)
		if localModelID != "" {
			index := slices.IndexFunc(cachedSnapshot.Models, func(model wire.LocalModel) bool { return model.ID == localModelID })
			if index >= 0 {
				row := cachedSnapshot.Models[index]
				if row.State == "loaded" && row.PiModel != "" && l.cachedLoadedHealthy(ctx, row) &&
					slices.ContainsFunc(effectiveSpecs, func(s DirectPiModelSpec) bool { return sameLocalPiModel(s.PiModel, row.PiModel) }) {
					return effectiveSpecs, row.PiModel, true
				}
			}
		} else {
			loadedCount := 0
			allHealthy := true
			for _, row := range cachedSnapshot.Models {
				if row.State != "loaded" {
					continue
				}
				loadedCount++
				if !l.cachedLoadedHealthy(ctx, row) {
					allHealthy = false
					break
				}
			}
			if loadedCount > 0 && allHealthy && len(effectiveSpecs) > 0 {
				return effectiveSpecs, "", true
			}
		}
	}

	if localModelID != "" {
		scan, rec, found := findDiskModelByID(tool.StateDirectory, localModelID)
		if !found || rec.State != "loaded" {
			return nil, "", false
		}
		healthURL := rec.healthURL()
		if healthURL == "" || !l.probeHealth(ctx, healthURL) {
			return nil, "", false
		}
		l.recordHealthURL(rec)
		targetSpec, specOK := rec.toDirectPiSpec()
		if !specOK {
			return nil, "", false
		}
		if known {
			// If l.current already holds a stale or contradictory row for this
			// model (e.g. previously "absent" with empty pi_model) or another
			// row claiming the same pi_model, fall back to Refresh so
			// verifyLocalModelTarget checks a consistent snapshot.
			for _, row := range cachedSnapshot.Models {
				if row.ID == localModelID {
					if row.PiModel == "" || !sameLocalPiModel(row.PiModel, targetSpec.PiModel) {
						return nil, "", false
					}
					continue
				}
				if row.PiModel != "" && sameLocalPiModel(row.PiModel, targetSpec.PiModel) {
					return nil, "", false
				}
			}
		}
		loadedSpecs := l.applyCachedThinkingControls(collectLoadedDiskSpecs(scan.records, targetSpec))
		l.mu.Lock()
		l.recordDiskEnginesLocked(scan.records)
		l.specs = loadedSpecs
		l.mu.Unlock()
		if !read || !snapshotTrusted {
			l.scheduleBackgroundRefresh()
		}
		return loadedSpecs, targetSpec.PiModel, true
	}

	scan := readDiskModelRecords(tool.StateDirectory)
	var loadedSpecs []DirectPiModelSpec
	for _, rec := range scan.records {
		if rec.State != "loaded" {
			continue
		}
		l.mu.Lock()
		recUnloading := l.isUnloadingLocked(rec.ID) || l.isEngineRestartingLocked(rec.ID)
		l.mu.Unlock()
		if recUnloading {
			return nil, "", false
		}
		healthURL := rec.healthURL()
		if healthURL == "" || !l.probeHealth(ctx, healthURL) {
			return nil, "", false
		}
		l.recordHealthURL(rec)
		spec, specOK := rec.toDirectPiSpec()
		if !specOK {
			return nil, "", false
		}
		loadedSpecs = append(loadedSpecs, spec)
	}
	if len(loadedSpecs) == 0 {
		return nil, "", false
	}
	loadedSpecs = l.applyCachedThinkingControls(loadedSpecs)
	l.mu.Lock()
	l.recordDiskEnginesLocked(scan.records)
	l.specs = loadedSpecs
	l.mu.Unlock()
	if !read || !snapshotTrusted {
		l.scheduleBackgroundRefresh()
	}
	return loadedSpecs, "", true
}

// Refresh reads the library now, syncs the managed direct-Pi local model
// profile, publishes the snapshot, and returns it.
func (l *Library) Refresh(ctx context.Context) wire.LocalModelsSnapshot {
	l.refreshMu.Lock()
	defer l.refreshMu.Unlock()
	l.mu.Lock()
	if l.stoppingCount > 0 {
		current := l.currentSnapshotLocked()
		l.mu.Unlock()
		return current
	}
	startStopGen := l.stopGen
	l.mu.Unlock()
	readAfterSettle := l.settled()
	snapshot, parsedSpecs := l.read(ctx)
	return l.finishRefreshLocked(ctx, l.currentTool(), snapshot, parsedSpecs, startStopGen, readAfterSettle)
}

// refreshForKitSwap runs a single live `library status` against candidate
// newTool while holding refreshMu so concurrent Refresh calls never observe an
// unverified tool. If status mapping succeeds and does not wipe a previously
// populated catalog, onVerified swaps ToolHandle before the verified snapshot
// is committed and synced to Pi.
func (l *Library) refreshForKitSwap(
	callerCtx context.Context,
	verifyCtx context.Context,
	newTool *Tool,
	prevAvailable bool,
	prevModelCount int,
	stopGenBefore uint64,
	onVerified func(),
) error {
	l.refreshMu.Lock()
	defer l.refreshMu.Unlock()
	if stopping, stopGenNow := l.stopState(); stopping || stopGenNow != stopGenBefore {
		return &liveVerifyAbortError{code: "library_stopping", err: errors.New("local models library is stopping")}
	}
	if err := callerCtx.Err(); err != nil {
		return &liveVerifyAbortError{code: "canceled", err: err}
	}
	if newTool == nil || !newTool.installed() {
		return fmt.Errorf("%s: localmodels tool is not installed", CodeToolNotInstalled)
	}
	readAfterSettle := l.settled()
	stdout, exitCode, runErr := l.runOnceWithTool(verifyCtx, newTool, Action{Name: ActionRefresh})
	if stoppingAfter, stopGenAfter := l.stopState(); stoppingAfter || stopGenAfter != stopGenBefore {
		return &liveVerifyAbortError{code: "library_stopping", err: errors.New("local models library is stopping")}
	}
	if err := callerCtx.Err(); err != nil {
		return &liveVerifyAbortError{code: "canceled", err: err}
	}
	if verifyCtx.Err() != nil {
		return fmt.Errorf("post-swap library refresh timed out: %w", verifyCtx.Err())
	}
	if runErr != nil {
		return fmt.Errorf("post-swap live status failed: %w", runErr)
	}
	if exitCode != 0 {
		return fmt.Errorf("post-swap live status exited %d", exitCode)
	}
	snapshot, parsedSpecs, mapErr := mapStatusWithSpecs(stdout, l.now())
	if mapErr != nil {
		return fmt.Errorf("post-swap live status failed mapping: %w", mapErr)
	}
	if prevAvailable && prevModelCount > 0 && len(snapshot.Models) == 0 {
		return fmt.Errorf("post-swap library refresh returned 0 models (previously %d)", prevModelCount)
	}
	if onVerified != nil {
		onVerified()
	}
	newTool.CacheVersion(snapshot.ToolVersion)
	populateHostModelsDir(&snapshot, newTool)
	l.restoreCauses(&snapshot)
	l.finishRefreshLocked(verifyCtx, newTool, snapshot, parsedSpecs, stopGenBefore, readAfterSettle)
	if stoppingAfter, stopGenAfter := l.stopState(); stoppingAfter || stopGenAfter != stopGenBefore {
		return &liveVerifyAbortError{code: "library_stopping", err: errors.New("local models library is stopping")}
	}
	if err := callerCtx.Err(); err != nil {
		return &liveVerifyAbortError{code: "canceled", err: err}
	}
	if verifyCtx.Err() != nil {
		return fmt.Errorf("post-swap library refresh timed out: %w", verifyCtx.Err())
	}
	return nil
}

func (l *Library) finishRefreshLocked(
	ctx context.Context,
	tool *Tool,
	snapshot wire.LocalModelsSnapshot,
	parsedSpecs []DirectPiModelSpec,
	startStopGen uint64,
	readAfterSettle bool,
) wire.LocalModelsSnapshot {
	if ctx.Err() != nil {
		// A read cut short by its caller says nothing about the library.
		return snapshot
	}
	l.mu.Lock()
	if l.stoppingCount > 0 || l.stopGen != startStopGen {
		current := l.currentSnapshotLocked()
		l.mu.Unlock()
		return current
	}
	l.mu.Unlock()
	var effectiveSpecs []DirectPiModelSpec
	var refreshGen uint64
	if snapshot.Available {
		l.reconcileProbes(ctx, &snapshot)
		if ctx.Err() != nil {
			return snapshot
		}
		toolStateDir := ""
		if tool != nil {
			toolStateDir = tool.StateDirectory
		}
		rawSpecs := specsFromSnapshot(toolStateDir, snapshot, parsedSpecs)
		l.mu.Lock()
		if l.stoppingCount > 0 || l.stopGen != startStopGen {
			current := l.currentSnapshotLocked()
			l.mu.Unlock()
			return current
		}
		l.pruneThinkingControlsLocked(rawSpecs)
		l.mu.Unlock()
		effectiveSpecs = l.enrichLocalSpecsThinkingControl(ctx, rawSpecs, startStopGen)
		l.mu.Lock()
		if l.stoppingCount > 0 || l.stopGen != startStopGen {
			current := l.currentSnapshotLocked()
			l.mu.Unlock()
			return current
		}
		l.specs = effectiveSpecs
		l.specGen++
		refreshGen = l.specGen
		l.mu.Unlock()
		if toolStateDir != "" {
			syncProfile := func() {
				l.mu.Lock()
				skipStale := l.closed || l.stoppingCount > 0 || l.stopGen != startStopGen || l.specGen != refreshGen
				l.mu.Unlock()
				if skipStale {
					return
				}
				if _, _, err := SyncLocalPiProfile(toolStateDir, effectiveSpecs, ""); err != nil {
					slog.Warn("local_models.pi_profile_sync_failed", "error", err)
				}
			}
			if l.withPiSettingsSync != nil {
				l.withPiSettingsSync(syncProfile)
			} else {
				syncProfile()
			}
		}
		l.reconcilePrefixWarmups(&snapshot)
	} else {
		l.cancelAllProbes()
		l.cancelAllPrefixWarmups()
		l.mu.Lock()
		clear(l.thinkingControls)
		l.mu.Unlock()
	}
	var runtimeIndexHealth map[string]cachedHealthEndpoint
	if snapshot.Available && tool != nil && tool.StateDirectory != "" {
		if idx, ok := readRuntimeIndex(tool.StateDirectory); ok {
			runtimeIndexHealth = make(map[string]cachedHealthEndpoint, len(idx.models))
			for _, rec := range idx.models {
				if rec.State != "loaded" || strings.TrimSpace(rec.HealthURL) == "" {
					continue
				}
				if base, health := rec.effectiveBaseURL(), rec.healthURL(); base != "" && health != "" {
					runtimeIndexHealth[rec.ID] = cachedHealthEndpoint{baseURL: base, healthURL: health}
				}
			}
		}
	}
	changed := false
	catalogChanged := false
	l.mu.Lock()
	if l.stoppingCount > 0 || l.stopGen != startStopGen {
		current := l.currentSnapshotLocked()
		l.mu.Unlock()
		return current
	}
	if snapshot.Available {
		if l.specGen == refreshGen {
			l.specs = effectiveSpecs
		}
		if runtimeIndexHealth != nil {
			l.healthURLs = runtimeIndexHealth
		} else {
			active := make(map[string]string, len(snapshot.Models))
			for _, row := range snapshot.Models {
				if row.State == "loaded" && row.Endpoint != nil {
					active[row.ID] = normalizeEndpointURL(row.Endpoint.BaseURL)
				}
			}
			for id, entry := range l.healthURLs {
				if activeBase, ok := active[id]; !ok || activeBase != entry.baseURL {
					delete(l.healthURLs, id)
				}
			}
		}
		key := loadedKey(snapshot)
		changed = l.loaded != nil && *l.loaded != key
		l.loaded = &key
		// The Pi catalog the Daemon reports also lists every downloaded
		// library model, so a finished download or a removal changes it too,
		// as does the first read that finds any.
		catalog := catalogKey(snapshot)
		// A read after a failed one also counts: the Pi catalog fell back to
		// the remembered entries meanwhile. On the first readable snapshot,
		// also notify when any row carries a PiModel (such as a retired
		// INVALID_STATE model) so stale pi-catalog.json entries are pruned.
		catalogChanged = (l.catalog == nil && (catalog != "" || hasAnyPiModel(snapshot))) || (l.catalog != nil && *l.catalog != catalog) || l.unreadable
		l.catalog = &catalog
		l.syncLoadedActivityLocked(snapshot)
	}
	l.unreadable = !snapshot.Available
	l.mu.Unlock()
	committed := l.commit(snapshot, readAfterSettle)
	if committed.Available {
		l.syncPiCompactionSettings(committed)
	}
	// Loading or unloading changes the models pi-home/.pi/agent/models.json
	// exposes to Pi; Runtime diagnostics must be read again to list them.
	if changed {
		l.runtimeChanged()
	}
	if catalogChanged {
		l.catalogChanged()
	}
	l.reconcile(committed)
	return committed
}

// PiModelContextWindow returns the current effective context window in tokens
// for piModel from the latest local model library snapshot, or 0 if unknown.
func (l *Library) PiModelContextWindow(piModel string) int {
	if l == nil || piModel == "" {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current == nil || !l.current.Available {
		return 0
	}
	for _, row := range l.current.Models {
		if sameLocalPiModel(row.PiModel, piModel) {
			return effectiveContextWindow(row)
		}
	}
	return 0
}

// PiModelEffectiveContextWindow returns the clamped loaded effective posture
// context window in tokens for piModel, or 0 when piModel is not loaded with
// an effective posture context window.
func (l *Library) PiModelEffectiveContextWindow(piModel string) int {
	if l == nil || piModel == "" {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current == nil || !l.current.Available {
		return 0
	}
	for _, row := range l.current.Models {
		if sameLocalPiModel(row.PiModel, piModel) {
			return loadedEffectiveContextWindow(row)
		}
	}
	return 0
}

func (l *Library) syncPiCompactionSettings(snapshot wire.LocalModelsSnapshot) {
	tool := l.currentTool()
	if tool == nil {
		return
	}
	stateDir := tool.StateDirectory
	if stateDir == "" {
		return
	}
	roots := staticManagedPiRoots(stateDir)
	if l.managedPiRoots != nil {
		l.managedPiRoots.Set(roots)
	}
	agentDir := ManagedPiDir(stateDir)
	if agentDir == "" {
		return
	}
	overrides := make(map[string]int, len(snapshot.Models))
	for _, row := range snapshot.Models {
		if !InPiCatalog(row) {
			continue
		}
		var cw int
		if row.State == "loaded" {
			cw = loadedEffectiveContextWindow(row)
		} else {
			cw = effectiveContextWindow(row)
		}
		if cw > 0 {
			overrides[row.PiModel] = cw
			if norm := NormalizeLocalPiModel(row.PiModel); norm != "" && norm != row.PiModel {
				overrides[norm] = cw
			}
		}
	}
	if len(overrides) == 0 {
		return
	}
	syncOverrides := func() {
		if err := native.SyncPiCompactionModelOverrides(agentDir, overrides, roots...); err != nil && !errors.Is(err, native.ErrUnmanagedPiAgentDir) {
			slog.Warn("local_models.pi_compaction_settings_sync_failed", "error", err)
		}
	}
	if l.withPiSettingsSync != nil {
		l.withPiSettingsSync(syncOverrides)
		return
	}
	syncOverrides()
}

// UnloadAllLoaded unloads every currently loaded local model and refreshes the
// library snapshot and managed Pi profile. Used when switching to subscription
// mode to release GPU/RAM.
func (l *Library) UnloadAllLoaded(ctx context.Context) {
	tool := l.currentTool()
	if tool == nil || !tool.installed() {
		return
	}
	loadedIDs, resolved := l.loadedModelIDsWithoutRefresh()
	if !resolved {
		snapshot := l.Refresh(ctx)
		if !snapshot.Available {
			return
		}
		for _, row := range snapshot.Models {
			if row.State == "loaded" {
				loadedIDs = append(loadedIDs, row.ID)
			}
		}
	}
	if len(loadedIDs) == 0 {
		return
	}
	unloadedIDs := make(map[string]struct{}, len(loadedIDs))
	for _, modelID := range loadedIDs {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return
		}
		ensure := l.ensures[modelID]
		if ensure == nil {
			ensure = &ensureLoad{turn: make(chan struct{}, 1)}
			l.ensures[modelID] = ensure
		}
		l.mu.Unlock()

		select {
		case ensure.turn <- struct{}{}:
		case <-ctx.Done():
			return
		case <-l.ctx.Done():
			return
		}
		l.cancelProbe(modelID)
		l.mu.Lock()
		l.cancelPrefixWarmupLocked(modelID)
		l.unloading[modelID] = struct{}{}
		l.mu.Unlock()

		unloadCtx, cancel := context.WithTimeout(ctx, l.actionTimeout)
		_, exitCode, err := l.runOnce(unloadCtx, Action{Name: ActionUnload, Model: modelID})
		cancel()

		l.mu.Lock()
		delete(l.unloading, modelID)
		l.mu.Unlock()
		<-ensure.turn

		if err == nil && exitCode == 0 {
			unloadedIDs[modelID] = struct{}{}
		} else {
			slog.Warn("local_models.unload_failed", "model", modelID, "exit_code", exitCode, "error", err)
		}
	}
	if len(unloadedIDs) > 0 {
		l.markModelsUnloaded(unloadedIDs)
		l.scheduleBackgroundRefresh()
	}
}

func (l *Library) loadedModelIDsWithoutRefresh() ([]string, bool) {
	l.mu.Lock()
	if len(l.jobs) > 0 {
		l.mu.Unlock()
		return nil, false
	}
	hasCached := l.current != nil && l.current.Available && (!l.settleWaited || l.postSettleSnapshot)
	seen := make(map[string]struct{})
	var ids []string
	if hasCached {
		for _, row := range l.current.Models {
			if row.State == "loaded" {
				if _, dup := seen[row.ID]; !dup {
					seen[row.ID] = struct{}{}
					ids = append(ids, row.ID)
				}
			}
		}
	}
	l.mu.Unlock()

	tool := l.currentTool()
	if tool == nil || tool.StateDirectory == "" {
		return ids, hasCached
	}
	if hasAnyDiskJobFiles(tool.StateDirectory) {
		return nil, false
	}
	scan := readDiskModelRecords(tool.StateDirectory)
	if scan.hadParseErrors {
		return nil, false
	}
	for _, rec := range scan.records {
		if rec.State == "loaded" {
			if _, dup := seen[rec.ID]; !dup {
				seen[rec.ID] = struct{}{}
				ids = append(ids, rec.ID)
			}
		}
	}
	return ids, true
}

func (l *Library) markModelsUnloaded(unloadedIDs map[string]struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	unloadedProviders := make(map[string]struct{}, len(unloadedIDs))
	unloadedPiModels := make(map[string]struct{}, len(unloadedIDs))
	for id := range unloadedIDs {
		l.evictThinkingControlsForModelLocked(id)
		if pid := localPiProviderID(id); pid != "" {
			unloadedProviders[pid] = struct{}{}
		}
	}
	if l.current != nil {
		for i := range l.current.Models {
			row := &l.current.Models[i]
			if _, ok := unloadedIDs[row.ID]; !ok {
				continue
			}
			if norm := NormalizeLocalPiModel(row.PiModel); norm != "" {
				unloadedPiModels[norm] = struct{}{}
			}
			row.State = "idle"
			row.Endpoint = nil
			row.ConcurrencyProbing = nil
		}
		// Keep l.loaded untouched so the trailing Refresh detects the change
		// and fires runtimeChanged, and clear lastRefreshAt so a reconnect
		// reads fresh pool usage bytes instead of publishing stale pools.
		l.lastRefreshAt = time.Time{}
	}
	if len(l.specs) > 0 {
		remaining := make([]DirectPiModelSpec, 0, len(l.specs))
		for _, spec := range l.specs {
			if _, dropProvider := unloadedProviders[spec.Provider]; dropProvider {
				continue
			}
			if _, dropModel := unloadedPiModels[NormalizeLocalPiModel(spec.PiModel)]; dropModel {
				continue
			}
			remaining = append(remaining, spec)
		}
		l.specs = remaining
		l.specGen++
	}
	for key := range l.diskEngines {
		if _, dropModel := unloadedPiModels[key]; dropModel {
			delete(l.diskEngines, key)
			continue
		}
		if prefix, _, ok := strings.Cut(key, "/"); ok {
			if _, dropProvider := unloadedProviders[prefix]; dropProvider {
				delete(l.diskEngines, key)
			}
		}
	}
}

// EnsureLoadedByID loads the downloaded library model identified by modelID
// unless it is already loaded, waiting until it finishes loading.
func (l *Library) EnsureLoadedByID(ctx context.Context, modelID string) error {
	tool := l.currentTool()
	if modelID == "" || tool == nil || !tool.installed() {
		return nil
	}
	waitedFrom := time.Now()
	if !l.settled() {
		if err := l.awaitSettled(ctx); err != nil {
			return err
		}
	}
	l.mu.Lock()
	read := l.current != nil
	known := read && l.current.Available
	cached := l.rowLocked(func(model wire.LocalModel) bool { return model.ID == modelID })
	unloading := cached != nil && (l.isUnloadingLocked(cached.ID) || l.isEngineRestartingLocked(cached.ID))
	snapshotTrusted := !l.settleWaited || l.postSettleSnapshot
	l.mu.Unlock()
	cachedLoadedUnhealthy := false
	failedCachedHealthURL := ""
	if known && snapshotTrusted && cached != nil && !unloading && cached.State == "loaded" {
		if l.cachedLoadedHealthy(ctx, *cached) {
			if l.touchActivityIfNotUnloading(cached.ID) {
				return nil
			}
			unloading = true
		} else {
			cachedLoadedUnhealthy = true
			failedCachedHealthURL = l.resolvedCachedHealthURL(*cached)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !unloading {
		if scan, rec, found := findDiskModelByID(tool.StateDirectory, modelID); found {
			sameDeadURL := cachedLoadedUnhealthy && failedCachedHealthURL != "" && rec.healthURL() == failedCachedHealthURL
			needBgRefresh := !read || !snapshotTrusted || cached == nil || cached.State != "loaded" || cachedLoadedUnhealthy
			if !sameDeadURL && l.tryDiskLoadedFastPath(ctx, scan, rec, diskLoadedFastPathOptions{
				touchActivity:   true,
				scheduleRefresh: needBgRefresh,
			}) {
				return nil
			}
			if state, direct := l.directLoadStateFromDisk(ctx, rec); direct && (!cachedLoadedUnhealthy || state == "idle" || notDownloaded(state)) {
				return l.ensureByIDDirect(ctx, rec.ID, state, waitedFrom)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	snapshot := l.Refresh(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !snapshot.Available {
		return &LocalModelLoadError{Code: CodeLoadFailed, ModelID: modelID}
	}
	index := slices.IndexFunc(snapshot.Models, func(model wire.LocalModel) bool { return model.ID == modelID })
	if index < 0 {
		return &LocalModelLoadError{Code: "MODEL_UNKNOWN", ModelID: modelID}
	}
	row := snapshot.Models[index]
	l.mu.Lock()
	unloading = l.isUnloadingLocked(row.ID) || l.isEngineRestartingLocked(row.ID)
	l.mu.Unlock()
	if !unloading && row.State == "loaded" && l.touchActivityIfNotUnloading(row.ID) {
		return nil
	}
	return l.ensureByID(ctx, row.ID, loadState(row), waitedFrom)
}

func (l *Library) read(ctx context.Context) (wire.LocalModelsSnapshot, []DirectPiModelSpec) {
	tool := l.currentTool()
	if tool == nil || !tool.installed() {
		return unavailable(CodeToolNotInstalled, "", l.now()), nil
	}
	ctx, cancel := context.WithTimeout(ctx, l.statusTimeout)
	defer cancel()
	stdout, exitCode, err := l.runOnceWithTool(ctx, tool, Action{Name: ActionRefresh})
	if err != nil || exitCode != 0 {
		slog.Warn("local_models.status_failed", "exit_code", exitCode, "error", err)
		return unavailable(CodeToolFailed, "localmodels did not report its library status", l.now()), nil
	}
	snapshot, specs, err := mapStatusWithSpecs(stdout, l.now())
	if err != nil {
		slog.Warn("local_models.status_invalid", "error", err)
		return unavailable(CodeToolFailed, "localmodels reported a library status outside its contract", l.now()), nil
	}
	tool.CacheVersion(snapshot.ToolVersion)
	populateHostModelsDir(&snapshot, tool)
	l.restoreCauses(&snapshot)
	return snapshot, specs
}

// populateHostModelsDir derives <base_dir>/models for older localmodels kits
// that omit host.models_dir so the weights folder is still surfaced accurately.
func populateHostModelsDir(snapshot *wire.LocalModelsSnapshot, tool *Tool) {
	if snapshot.Host != nil && snapshot.Host.ModelsDir == "" && tool != nil && tool.BaseDirectory != "" {
		modelsDir := clip(filepath.Join(filepath.Clean(tool.BaseDirectory), "models"), 4096)
		snapshot.Host.ModelsDir = modelsDir
		if snapshot.Host.ModelsDirExists == nil {
			info, statErr := os.Stat(modelsDir)
			exists := statErr == nil && info.IsDir()
			snapshot.Host.ModelsDirExists = &exists
		}
	}
}

// restoreCauses puts each kept cause and refusal detail back on its failed
// row when library status did not persist it, and forgets one whose row no
// longer fails with the code it came with.
func (l *Library) restoreCauses(snapshot *wire.LocalModelsSnapshot) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, cause := range l.causes {
		index := slices.IndexFunc(snapshot.Models, func(model wire.LocalModel) bool { return model.ID == id })
		if index < 0 || snapshot.Models[index].Error == nil || snapshot.Models[index].Error.Code != cause.Code {
			delete(l.causes, id)
			continue
		}
		target := snapshot.Models[index].Error
		if target.Cause == "" && cause.Cause != "" {
			target.Cause, target.Path = cause.Cause, cause.Path
		}
		if target.Pool == "" && cause.Pool != "" {
			target.Pool = cause.Pool
		}
		if target.NeedBytes == nil && cause.NeedBytes != nil {
			v := *cause.NeedBytes
			target.NeedBytes = &v
		}
		if target.FreeBytes == nil && cause.FreeBytes != nil {
			v := *cause.FreeBytes
			target.FreeBytes = &v
		}
		if target.ShortfallBytes == nil && cause.ShortfallBytes != nil {
			v := *cause.ShortfallBytes
			target.ShortfallBytes = &v
		}
		if target.CanForce == nil && cause.CanForce != nil {
			v := *cause.CanForce
			target.CanForce = &v
		}
	}
}

// loadedKey names the loaded models and their effective context windows; a
// change means Pi's model list or effective posture changed.
func loadedKey(snapshot wire.LocalModelsSnapshot) string {
	var loaded []string
	for _, model := range snapshot.Models {
		if model.State == "loaded" {
			loaded = append(loaded, fmt.Sprintf("%s:%d", model.ID, effectiveContextTokens(model)))
		}
	}
	sort.Strings(loaded)
	return strings.Join(loaded, "\x01")
}

func (l *Library) preserveSupervisedDownloadsLocked(snapshot *wire.LocalModelsSnapshot) {
	if l.current == nil || !l.current.Available || snapshot == nil || !snapshot.Available || len(l.jobs) == 0 {
		return
	}
	live := make(map[string]*wire.LocalModelDownloadProgress)
	for i := range l.current.Models {
		model := &l.current.Models[i]
		activeJob := l.jobs[model.ID]
		if activeJob != nil && activeJob.action.Name == ActionDownload && model.State == "downloading" && model.Download != nil {
			live[model.ID] = model.Download
		}
	}
	if len(live) == 0 {
		return
	}
	for i := range snapshot.Models {
		model := &snapshot.Models[i]
		prevDL, ok := live[model.ID]
		if !ok {
			continue
		}
		switch model.State {
		case "downloading":
			model.Download = mergeModelDownloadProgressWithTracker(l.downloadTracker, model.ID, prevDL, model.Download, l.now())
			model.Endpoint = nil
			model.ConcurrencyProbing = nil
			model.Error = nil
			model.Note = nil
		case "absent":
			model.State = "downloading"
			model.Download = cloneDownloadProgress(prevDL)
			model.Endpoint = nil
			model.ConcurrencyProbing = nil
			model.Error = nil
			model.Note = nil
		}
	}
}

func (l *Library) commit(snapshot wire.LocalModelsSnapshot, postSettle bool) wire.LocalModelsSnapshot {
	l.publishMu.Lock()
	defer l.publishMu.Unlock()
	l.mu.Lock()
	l.preserveSupervisedDownloadsLocked(&snapshot)
	l.applyEngineUpgradeOverlaysLocked(&snapshot)
	activeDownloads := make(map[string]struct{})
	for i := range snapshot.Models {
		if snapshot.Models[i].State == "downloading" {
			activeDownloads[snapshot.Models[i].ID] = struct{}{}
		}
	}
	l.downloadTracker.prune(activeDownloads)
	l.current = &snapshot
	if snapshot.Available {
		l.lastRefreshAt = l.now()
		if postSettle {
			l.postSettleSnapshot = true
		}
		nextEngines := make(map[string]string, len(snapshot.Models))
		for _, row := range snapshot.Models {
			if row.State != "loaded" {
				continue
			}
			if engine := normalizeModelTelemetryEngine(row.Engine); engine != "" {
				if norm := NormalizeLocalPiModel(row.PiModel); norm != "" {
					nextEngines[norm] = engine
				}
			}
		}
		l.diskEngines = nextEngines
	} else {
		l.diskEngines = make(map[string]string)
	}
	l.signalLocked()
	// Progress lines edit current in place; receivers get their own copy
	// cloned before mu is released.
	published := cloneSnapshot(snapshot)
	l.mu.Unlock()
	l.publish(published)
	return cloneSnapshot(published)
}

// Act starts one action and returns the tool's answer: accepted (nil) or
// its refusal. deadline is when the requester stops waiting. When it passes
// before the tool has decided, answered is false: the Daemon does not guess
// an answer, the requester reports the action as unconfirmed, and the
// outcome reaches the owner through the snapshots published once the tool
// decides.
func (l *Library) Act(ctx context.Context, action Action, deadline time.Time) (refusal *wire.LocalModelActionRefusal, answered bool) {
	tool := l.currentTool()
	if tool == nil || !tool.installed() {
		if action.Name == ActionRefresh {
			l.Refresh(ctx)
		}
		return &wire.LocalModelActionRefusal{Code: CodeToolNotInstalled}, true
	}
	switch action.Name {
	case ActionRefresh:
		if snapshot := l.Refresh(ctx); !snapshot.Available {
			code := CodeToolFailed
			detail := ""
			if snapshot.Reason != nil {
				code = snapshot.Reason.Code
				detail = snapshot.Reason.Detail
			}
			return &wire.LocalModelActionRefusal{Code: code, Detail: detail}, true
		}
		return nil, true
	case ActionDownload:
		l.mu.Lock()
		known := l.current != nil
		l.mu.Unlock()
		if !known {
			// Progress lines update the last snapshot; read one first.
			l.Refresh(ctx)
		}
		return l.startJob(ctx, action, deadline)
	case ActionLoad:
		return l.startLoad(ctx, action, deadline, false)
	case ActionUpgradeEngine:
		return l.startEngineUpgrade(ctx, action, deadline)
	case ActionCancel:
		if l.cancelDeferredEngineUpgrade(action.Model) {
			return nil, true
		}
		return l.runAction(ctx, action, deadline)
	case ActionUnload, ActionRemove:
		l.mu.Lock()
		delete(l.pendingEngineUpgrades, action.Model)
		delete(l.engineUpgradeNotices, action.Model)
		l.mu.Unlock()
		return l.runAction(ctx, action, deadline)
	}
	return &wire.LocalModelActionRefusal{Code: CodeToolFailed, Detail: "unknown local model action"}, true
}

// runOnce runs a call that prints one JSON document and returns its stdout.
// Output goes to files and a timeout kills only the tool itself: a call may
// start or restart a long-lived server (the local model gateway) that
// inherits its output and process group, and that server must survive.
func (l *Library) runOnce(ctx context.Context, action Action) ([]byte, int, error) {
	return l.runOnceWithTool(ctx, l.currentTool(), action)
}

func (l *Library) runOnceWithTool(ctx context.Context, tool *Tool, action Action) ([]byte, int, error) {
	if tool == nil {
		return nil, -1, errors.New("localmodels tool is not configured")
	}
	limit := int64(maxEventLine)
	if action.Name == ActionRefresh {
		limit = maxStatusOutputBytes
	}
	output, stderrBytes, exitCode, err := tool.runBuffered(ctx, l.environment, l.jobDirectory, "job", limit, tool.arguments(action), nil)
	if exitCode != 0 && len(stderrBytes) > 0 {
		// Local diagnostics only: tool prose can name local paths.
		slog.Debug("local_models.tool_stderr", "action", action.Name, "stderr", string(stderrBytes))
	}
	return output, exitCode, err
}

func readBounded(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, limit))
}

// runAction answers unload, remove and cancel once the tool finishes.
func (l *Library) runAction(ctx context.Context, action Action, deadline time.Time) (*wire.LocalModelActionRefusal, bool) {
	if !l.track(1) {
		refusal := closedRefusal
		return &refusal, true
	}
	answer := newPendingAnswer()
	go func() {
		defer l.wg.Done()
		cancelledProbe := false
		if action.Name == ActionUnload || action.Name == ActionRemove {
			cancelledProbe = l.cancelProbe(action.Model)
			l.cancelPrefixWarmup(action.Model)
			l.mu.Lock()
			l.evictThinkingControlsForModelLocked(action.Model)
			l.mu.Unlock()
		}
		runCtx, cancel := context.WithTimeout(l.ctx, l.actionTimeout)
		defer cancel()
		stdout, exitCode, err := l.runOnce(runCtx, action)
		refusal := documentRefusal(stdout, exitCode, err)
		slog.Info("local_models.action_finished", "action", action.Name, "model", action.Model,
			"exit_code", exitCode, "refused", refusal != nil)
		// Publish the refreshed snapshot before answering a successful action so
		// the gateway receives the updated state ahead of the reply.
		if refusal == nil {
			snap := l.Refresh(l.ctx)
			if action.Name == ActionUnload || action.Name == ActionRemove {
				l.persistStandbyResumeIfIdle(snap)
			}
			answer.give(nil)
			if action.Name != ActionCancel {
				l.runtimeChanged()
			}
			return
		}
		answer.give(refusal)
		if answer.missed() || cancelledProbe {
			// Nobody heard the refusal, or an active concurrency probe was
			// cancelled before the refused call: refresh so the owner sees
			// accurate state.
			l.Refresh(l.ctx)
		}
	}()
	return answer.await(ctx, deadline)
}

// documentRefusal reads the one result or error document of a JSON call.
func documentRefusal(stdout []byte, exitCode int, err error) *wire.LocalModelActionRefusal {
	if err != nil {
		return &wire.LocalModelActionRefusal{Code: CodeToolFailed, Detail: "localmodels did not finish"}
	}
	event, ok := parseEvent(bytes.TrimSpace(stdout))
	switch {
	case ok && event.Event == "result" && exitCode == 0:
		return nil
	case ok && event.Event == "error":
		return event.refusal()
	}
	return &wire.LocalModelActionRefusal{Code: CodeToolFailed, Detail: "localmodels exited without a result"}
}

// pendingAnswer carries the tool's one answer to the requester, who waits
// until its deadline. Whether the answer missed it is recorded, so the side
// that produced the answer knows to make the outcome visible another way.
type pendingAnswer struct {
	answer chan *wire.LocalModelActionRefusal
	late   atomic.Bool
}

func newPendingAnswer() *pendingAnswer {
	return &pendingAnswer{answer: make(chan *wire.LocalModelActionRefusal, 1)}
}

func (p *pendingAnswer) give(refusal *wire.LocalModelActionRefusal) { p.answer <- refusal }

// missed reports whether the requester stopped waiting before the answer.
func (p *pendingAnswer) missed() bool { return p.late.Load() }

func (p *pendingAnswer) await(ctx context.Context, deadline time.Time) (*wire.LocalModelActionRefusal, bool) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case refusal := <-p.answer:
		return refusal, true
	case <-timer.C:
	case <-ctx.Done():
	}
	p.late.Store(true)
	// An answer given at the same moment still counts.
	select {
	case refusal := <-p.answer:
		return refusal, true
	default:
		return nil, false
	}
}

// startLoad waits for the installer's local-models lock if still settling,
// refreshes an untrusted pre-lock snapshot (joining an installer load when the
// lock was busy and the load is not forced), resets a stale loaded or
// health-check-failed model to idle if needed, and starts the load job before
// deadline. When skipPreloadRefresh is true, the caller has already settled
// and resolved the model from on-disk state, avoiding a redundant pre-load
// `library status` Python fork.
func (l *Library) startLoad(ctx context.Context, action Action, deadline time.Time, skipPreloadRefresh bool) (*wire.LocalModelActionRefusal, bool) {
	launchCtx, gen, refusal := l.enterPreLaunch()
	if refusal != nil {
		return refusal, true
	}
	answer := newPendingAnswer()
	go func() {
		defer l.wg.Done()
		defer l.leavePreLaunch()
		settledBefore := l.settled()
		if !settledBefore {
			if err := l.awaitSettled(launchCtx); err != nil {
				if fenced := l.checkLaunchAllowed(gen); fenced != nil {
					answer.give(fenced)
				} else {
					refusal := closedRefusal
					answer.give(&refusal)
				}
				return
			}
		}
		if !skipPreloadRefresh {
			l.mu.Lock()
			known := l.current != nil
			settleWaited := l.settleWaited
			snapshotTrusted := !settleWaited || l.postSettleSnapshot
			l.mu.Unlock()
			hadBusySettle := !snapshotTrusted || (!settledBefore && settleWaited)
			tool := l.currentTool()
			if hadBusySettle && !action.Force && len(action.UnloadFirst) == 0 && tool != nil {
				if scan, rec, found := findDiskModelByID(tool.StateDirectory, action.Model); found {
					if l.tryDiskLoadedFastPath(launchCtx, scan, rec, diskLoadedFastPathOptions{
						touchActivity:   true,
						scheduleRefresh: true,
					}) {
						if fenced := l.checkLaunchAllowed(gen); fenced != nil {
							answer.give(fenced)
							return
						}
						answer.give(nil)
						return
					}
				}
			}
			if !known || !snapshotTrusted {
				l.Refresh(launchCtx)
				if fenced := l.checkLaunchAllowed(gen); fenced != nil {
					answer.give(fenced)
					return
				}
			}
			if hadBusySettle && !action.Force && len(action.UnloadFirst) == 0 {
				l.mu.Lock()
				row := l.rowLocked(func(model wire.LocalModel) bool { return model.ID == action.Model })
				unloading := row != nil && l.isUnloadingLocked(row.ID)
				var copied wire.LocalModel
				if row != nil {
					copied = *row
				}
				l.mu.Unlock()
				if row != nil {
					if !unloading && copied.State == "loaded" && l.cachedLoadedHealthy(launchCtx, copied) && l.touchActivityIfNotUnloading(copied.ID) {
						if fenced := l.checkLaunchAllowed(gen); fenced != nil {
							answer.give(fenced)
							return
						}
						answer.give(nil)
						return
					}
					if copied.State == "loading" {
						if fenced := l.checkLaunchAllowed(gen); fenced != nil {
							answer.give(fenced)
							return
						}
						answer.give(nil)
						return
					}
				}
			}
		}
		if fenced := l.checkLaunchAllowed(gen); fenced != nil {
			answer.give(fenced)
			return
		}
		refreshOnRefusal := false
		if l.needsUnloadBeforeLoad(launchCtx, action.Model) {
			unloadCtx, cancel := context.WithTimeout(launchCtx, l.actionTimeout)
			stdout, exitCode, err := l.runOnce(unloadCtx, Action{Name: ActionUnload, Model: action.Model})
			cancel()
			if fenced := l.checkLaunchAllowed(gen); fenced != nil {
				answer.give(fenced)
				return
			}
			refusal := documentRefusal(stdout, exitCode, err)
			slog.Info("local_models.action_finished", "action", ActionUnload, "model", action.Model,
				"exit_code", exitCode, "refused", refusal != nil, "reason", "reset_before_load")
			if refusal != nil {
				answer.give(refusal)
				if answer.missed() && launchCtx.Err() == nil {
					l.Refresh(launchCtx)
				}
				return
			}
			refreshOnRefusal = true
		}
		l.launchJob(launchCtx, action, answer, refreshOnRefusal, gen)
	}()
	return answer.await(ctx, deadline)
}

// startJob starts a download or load and answers from its first event.
func (l *Library) startJob(ctx context.Context, action Action, deadline time.Time) (*wire.LocalModelActionRefusal, bool) {
	launchCtx, gen, refusal := l.enterPreLaunch()
	if refusal != nil {
		return refusal, true
	}
	answer := newPendingAnswer()
	go func() {
		defer l.wg.Done()
		defer l.leavePreLaunch()
		l.launchJob(launchCtx, action, answer, false, gen)
	}()
	return answer.await(ctx, deadline)
}

// launchJob spawns a download or load child process and supervises it, giving
// the first refusal or acceptance to answer. When refreshOnRefusal is true (a
// reset-unload already changed state on disk), any refusal refreshes the
// snapshot and signals runtimeChanged so the idle state is published.
func (l *Library) launchJob(launchCtx context.Context, action Action, answer *pendingAnswer, refreshOnRefusal bool, gen uint64) {
	if fenced := l.checkLaunchAllowed(gen); fenced != nil {
		answer.give(fenced)
		return
	}
	output, err := l.jobOutput()
	if err != nil {
		slog.Warn("local_models.job_output_failed", "error", err)
		answer.give(&wire.LocalModelActionRefusal{Code: CodeToolFailed, Detail: "the Computer could not start localmodels"})
		if (refreshOnRefusal || answer.missed()) && launchCtx.Err() == nil {
			l.Refresh(launchCtx)
			if refreshOnRefusal {
				l.runtimeChanged()
			}
		}
		return
	}
	// tail and superviseJob are reserved before the job starts, so no job
	// starts unsupervised after Close or after StopAll begins.
	if fenced := l.reserveLaunch(gen); fenced != nil {
		_ = output.Close()
		_ = os.Remove(output.Name())
		answer.give(fenced)
		return
	}
	tool := l.currentTool()
	if tool == nil {
		l.wg.Add(-2)
		_ = output.Close()
		_ = os.Remove(output.Name())
		answer.give(&wire.LocalModelActionRefusal{Code: CodeToolNotInstalled})
		return
	}
	cmd := tool.command(l.environment, action)
	cmd.Stdout, cmd.Stderr = output, output
	// Its own process group, outside any job object: the job must outlive
	// this Daemon.
	process.Prepare(cmd)
	if err := cmd.Start(); err != nil {
		l.wg.Add(-2)
		_ = output.Close()
		_ = os.Remove(output.Name())
		slog.Warn("local_models.job_start_failed", "action", action.Name, "error", err)
		answer.give(&wire.LocalModelActionRefusal{Code: CodeToolFailed, Detail: "the Computer could not start localmodels"})
		if (refreshOnRefusal || answer.missed()) && launchCtx.Err() == nil {
			l.Refresh(launchCtx)
			if refreshOnRefusal {
				l.runtimeChanged()
			}
		}
		return
	}
	_ = output.Close()
	// If StopAll began during cmd.Start, terminate the just-spawned child
	// before leaving preLaunch so it cannot outlive StopAll and leak a loaded
	// engine. Normal Close (without StopAll) intentionally leaves started jobs
	// running across Daemon restarts.
	l.mu.Lock()
	fencedByStop := l.stoppingCount > 0 || l.stopGen != gen
	l.mu.Unlock()
	if fencedByStop {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.Remove(output.Name())
		l.wg.Add(-2)
		refusal := stoppingRefusal
		answer.give(&refusal)
		return
	}
	slog.Info("local_models.job_started", "action", action.Name, "model", action.Model, "pid", cmd.Process.Pid)
	exited := make(chan int, 1)
	go func() {
		_ = cmd.Wait()
		exited <- cmd.ProcessState.ExitCode()
	}()
	events := make(chan libraryEvent, 64)
	ended := make(chan jobTailResult, 1)
	go func() {
		defer l.wg.Done()
		ended <- l.tail(action, output.Name(), exited, events)
	}()
	go func() {
		defer l.wg.Done()
		l.superviseJob(action, events, ended, answer, refreshOnRefusal)
	}()
}

func (l *Library) jobOutput() (*os.File, error) {
	if err := os.MkdirAll(l.jobDirectory, 0o700); err != nil {
		return nil, err
	}
	name := make([]byte, 12)
	if _, err := rand.Read(name); err != nil {
		return nil, err
	}
	return os.OpenFile(filepath.Join(l.jobDirectory, hex.EncodeToString(name)+".jsonl"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

type jobTailResult struct {
	exitCode   int
	stderrTail []string
	suppressed int
}

// tail reads event lines from the job's output file until the job exits,
// then returns its exit code and bounded redacted non-JSON stderr tail. It
// closes events.
func (l *Library) tail(action Action, path string, exited <-chan int, events chan<- libraryEvent) jobTailResult {
	defer close(events)
	defer func() { _ = os.Remove(path) }()
	file, err := os.Open(path)
	if err != nil {
		// The job outlives Close, so do not wait for it past then.
		select {
		case code := <-exited:
			return jobTailResult{exitCode: code}
		case <-l.ctx.Done():
			return jobTailResult{exitCode: -1}
		}
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	var (
		pending    []byte
		stderrRing []string
		logged     int
		suppressed int
		lastLogAt  time.Time
	)
	recordNonEvent := func(trimmed []byte) {
		if len(trimmed) == 0 {
			return
		}
		line := clip(redact.Text(string(trimmed)), maxJobStderrLineLen)
		if len(stderrRing) >= maxJobStderrRingLines {
			copy(stderrRing, stderrRing[1:])
			stderrRing[len(stderrRing)-1] = line
		} else {
			stderrRing = append(stderrRing, line)
		}
		now := l.now()
		if logged < maxJobStderrLogLines && (logged < jobStderrBurstLines || now.Sub(lastLogAt) >= jobStderrLogInterval) {
			attrs := []any{"action", action.Name, "model", action.Model, "line", line}
			if suppressed > 0 {
				attrs = append(attrs, "suppressed", suppressed)
				suppressed = 0
			}
			slog.Warn("local_models.job_stderr", attrs...)
			logged++
			lastLogAt = now
			return
		}
		suppressed++
	}
	handleLine := func(raw []byte) {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			return
		}
		if event, ok := parseEvent(trimmed); ok {
			events <- event
			return
		}
		recordNonEvent(trimmed)
	}
	drain := func() {
		for {
			chunk, err := reader.ReadBytes('\n')
			pending = append(pending, chunk...)
			if len(pending) > maxEventLine {
				pending = nil
			}
			if err != nil {
				return
			}
			handleLine(pending)
			pending = nil
		}
	}
	ticker := time.NewTicker(tailPollInterval)
	defer ticker.Stop()
	for {
		drain()
		select {
		case code := <-exited:
			drain()
			handleLine(pending)
			return jobTailResult{
				exitCode:   code,
				stderrTail: stderrRing,
				suppressed: suppressed,
			}
		case <-l.ctx.Done():
			return jobTailResult{
				exitCode:   -1,
				stderrTail: stderrRing,
				suppressed: suppressed,
			}
		case <-ticker.C:
		}
	}
}

// superviseJob answers the action from its first event, then follows the
// job to its end.
func (l *Library) superviseJob(action Action, events <-chan libraryEvent, ended <-chan jobTailResult, answer *pendingAnswer, refreshOnRefusal bool) {
	answered := false
	accepted := false
	reply := func(refusal *wire.LocalModelActionRefusal) {
		if !answered {
			answered, accepted = true, refusal == nil
			// Registered before the answer: a caller that waits for the
			// accepted job must find it running.
			if accepted {
				l.mu.Lock()
				if action.Name == ActionLoad {
					l.cancelProbeLocked(action.Model)
					l.cancelPrefixWarmupLocked(action.Model)
					for _, unloadModel := range action.UnloadFirst {
						l.cancelProbeLocked(unloadModel)
						l.cancelPrefixWarmupLocked(unloadModel)
					}
				}
				l.jobs[action.Model] = &job{action: action}
				delete(l.causes, action.Model)
				l.mu.Unlock()
			}
			answer.give(refusal)
		}
	}
	var final *libraryEvent
	phaseGroup := ""
	for event := range events {
		switch event.Event {
		case "progress":
			reply(nil)
			nextGroup := libraryEventPhaseGroup(event)
			if nextGroup != phaseGroup {
				phaseGroup = nextGroup
				if nextGroup == "download" {
					// Publish downloading right away so refreshes do not see the
					// stale absent state while library status runs. Loads wait for
					// phaseStarted so pool reservations and unloads appear atomically.
					l.progress(event)
				}
				l.phaseStarted(event)
			} else {
				l.progress(event)
			}
		case "result":
			reply(nil)
			final = &event
		case "error":
			reply(event.refusal())
			final = &event
		}
	}
	tailRes := <-ended
	exitCode := tailRes.exitCode
	if l.ctx.Err() != nil {
		return
	}
	if !answered {
		noEventAttrs := []any{"action", action.Name, "model", action.Model, "exit_code", exitCode}
		if len(tailRes.stderrTail) > 0 {
			noEventAttrs = append(noEventAttrs, "stderr_tail", clipTail(strings.Join(tailRes.stderrTail, "\n"), 1000))
		}
		if tailRes.suppressed > 0 {
			noEventAttrs = append(noEventAttrs, "stderr_suppressed", tailRes.suppressed)
		}
		slog.Warn("local_models.job_without_events", noEventAttrs...)
		reply(&wire.LocalModelActionRefusal{Code: CodeToolFailed, Detail: "localmodels exited without a result"})
	}
	outcome := "failed"
	if final != nil && final.Event == "result" {
		outcome = "succeeded"
	} else if final != nil {
		outcome = final.Code
	}
	attrs := []any{"action", action.Name, "model", action.Model,
		"exit_code", exitCode, "outcome", outcome, "accepted", accepted}
	if final != nil && final.Event == "error" && strings.TrimSpace(final.Detail) != "" {
		// Local diagnostics only: redacted detail aids debugging gateway registration failures.
		attrs = append(attrs, "detail", redact.Text(clip(strings.TrimSpace(final.Detail), 500)))
	}
	if outcome != "succeeded" && len(tailRes.stderrTail) > 0 {
		attrs = append(attrs, "stderr_tail", clipTail(strings.Join(tailRes.stderrTail, "\n"), 1000))
	}
	if tailRes.suppressed > 0 {
		attrs = append(attrs, "stderr_suppressed", tailRes.suppressed)
	}
	slog.Info("local_models.job_finished", attrs...)
	if !accepted {
		if answer.missed() || refreshOnRefusal {
			// Nobody heard the refusal, or a reset-unload already moved the
			// model to idle; publish a fresh snapshot so state stays current.
			l.Refresh(l.ctx)
			if refreshOnRefusal {
				l.runtimeChanged()
			}
		}
		return
	}
	l.mu.Lock()
	delete(l.jobs, action.Model)
	l.downloadTracker.clear(action.Model)
	l.jobEnded[action.Model] = l.commits
	if action.Name == ActionLoad {
		l.evictThinkingControlsForModelLocked(action.Model)
		if final != nil && final.Event == "result" {
			l.touchActivityLocked(action.Model)
		}
	}
	if final != nil && final.Event == "error" {
		if cause := final.cause(); cause != nil {
			l.causes[action.Model] = cause
		}
	}
	l.mu.Unlock()
	if action.Name == ActionLoad && final != nil && final.Event == "result" {
		if tool := l.currentTool(); tool != nil {
			if models, exists := ReadResumeLocalModels(tool.StateDirectory); exists && len(models) == 0 {
				if err := ClearResumeLocalModels(tool.StateDirectory); err != nil {
					slog.Warn("local_models.standby_resume_clear_failed", "error", err)
				}
			}
		}
	}
	l.Refresh(l.ctx)
	if action.Name == ActionLoad {
		l.runtimeChanged()
	}
}

// phaseStarted rereads the library when a supervised job enters a phase.
// localmodels records what a phase reserves or frees (pool use and holders,
// the placement, models unloaded first) only in its status, which progress
// lines do not carry; the job's own line is newer than that status, so it is
// applied on top. A failed read keeps the last library with only the line
// applied, and hands the failed observation to reconcile, which rereads
// with backoff until a read succeeds: the job may stay in this phase for
// minutes, so recovery must not wait for its next phase.
func (l *Library) phaseStarted(event libraryEvent) {
	l.refreshMu.Lock()
	readAfterSettle := l.settled()
	snapshot, _ := l.read(l.ctx)
	if l.ctx.Err() != nil {
		l.refreshMu.Unlock()
		return
	}
	if !snapshot.Available {
		l.refreshMu.Unlock()
		l.applyProgressEvent(event, event.Phase == "load")
		l.reconcile(snapshot)
		return
	}
	if event.Phase == "load" || event.Phase == "warm" {
		applyProgress(&snapshot, event)
	}
	l.reconcileProbes(l.ctx, &snapshot)
	if l.ctx.Err() != nil {
		l.refreshMu.Unlock()
		return
	}
	l.publishMu.Lock()
	l.mu.Lock()
	l.preserveSupervisedDownloadsLocked(&snapshot)
	if event.Phase != "load" && event.Phase != "warm" {
		applyProgressWithTracker(&snapshot, event, l.downloadTracker, l.now())
	}
	l.applyEngineUpgradeOverlaysLocked(&snapshot)
	key := loadedKey(snapshot)
	changed := l.loaded != nil && *l.loaded != key
	l.loaded = &key
	l.current = &snapshot
	if readAfterSettle {
		l.postSettleSnapshot = true
	}
	l.signalLocked()
	if event.Phase == "load" {
		l.publishProgressLocked()
	} else {
		l.publishThrottledLocked()
	}
	l.mu.Unlock()
	l.publishMu.Unlock()
	l.refreshMu.Unlock()
	// A model unloaded first leaves Pi's catalog.
	if changed {
		l.runtimeChanged()
	}
}

// progress applies a progress line to the current snapshot and publishes
// it, at most once per progress interval; the last line of a burst is
// published when the interval ends.
func (l *Library) progress(event libraryEvent) {
	l.applyProgressEvent(event, false)
}

func (l *Library) applyProgressEvent(event libraryEvent, immediate bool) {
	l.publishMu.Lock()
	defer l.publishMu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current == nil || !applyProgressWithTracker(l.current, event, l.downloadTracker, l.now()) {
		return
	}
	l.signalLocked()
	if immediate {
		l.publishProgressLocked()
		return
	}
	l.publishThrottledLocked()
}

// publishThrottledLocked publishes current now, or when the progress
// interval since the last publish ends. It runs with publishMu and mu held.
func (l *Library) publishThrottledLocked() {
	wait := l.progressInterval - l.now().Sub(l.lastProgress)
	if wait <= 0 {
		l.publishProgressLocked()
		return
	}
	if l.progressTimer == nil {
		l.progressTimerID++
		id := l.progressTimerID
		l.progressTimer = time.AfterFunc(wait, func() { l.flushProgress(id) })
	}
}

func (l *Library) flushProgress(id uint64) {
	l.publishMu.Lock()
	defer l.publishMu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctx.Err() != nil || l.current == nil || l.progressTimer == nil || l.progressTimerID != id {
		return
	}
	l.publishProgressLocked()
}

// publishProgressLocked runs with publishMu and mu held.
func (l *Library) publishProgressLocked() {
	if l.progressTimer != nil {
		l.progressTimer.Stop()
		l.progressTimer = nil
	}
	l.lastProgress = l.now()
	snapshot := cloneSnapshot(*l.current)
	l.publish(snapshot)
}

// libraryEventPhaseGroup collapses download, verify, and future byte-bearing
// download sub-phases into one reservation phase so multi-file transitions do
// not spawn redundant library status reads.
func libraryEventPhaseGroup(event libraryEvent) string {
	switch event.Phase {
	case "download", "verify":
		return "download"
	case "load", "warm":
		return event.Phase
	default:
		if bytesValue(event.Done) > 0 || bytesValue(event.Total) > 0 || bytesValue(event.BytesPerSecond) > 0 {
			return "download"
		}
		return event.Phase
	}
}

// applyProgress moves the progress line's model into downloading or
// loading. It reports whether the snapshot changed.
func applyProgress(snapshot *wire.LocalModelsSnapshot, event libraryEvent) bool {
	return applyProgressWithTracker(snapshot, event, nil, time.Time{})
}

func applyProgressWithTracker(
	snapshot *wire.LocalModelsSnapshot,
	event libraryEvent,
	tracker *downloadProgressTracker,
	now time.Time,
) bool {
	id := event.modelID()
	for index := range snapshot.Models {
		model := &snapshot.Models[index]
		if model.ID != id {
			continue
		}
		switch event.Phase {
		case "download", "verify":
			return applyModelDownloadProgress(model, event.Phase, event, tracker, now)
		case "load", "warm":
			tracker.clear(id)
			model.State, model.Download, model.Endpoint, model.ConcurrencyProbing, model.Error, model.Note = "loading", nil, nil, nil, nil, nil
			return true
		default:
			if bytesValue(event.Done) == 0 && bytesValue(event.Total) == 0 && bytesValue(event.BytesPerSecond) == 0 && model.State != "downloading" {
				return false
			}
			// Future download sub-phases map onto wire step "download" so
			// strict OpenAPI step enums remain valid while preserving bytes.
			return applyModelDownloadProgress(model, "download", event, tracker, now)
		}
	}
	return false
}

func applyModelDownloadProgress(
	model *wire.LocalModel,
	step string,
	event libraryEvent,
	tracker *downloadProgressTracker,
	now time.Time,
) bool {
	var prevDownload *wire.LocalModelDownloadProgress
	if model.State == "downloading" {
		prevDownload = model.Download
	}
	incoming := &wire.LocalModelDownloadProgress{
		Step:       step,
		DoneBytes:  bytesValue(event.Done),
		TotalBytes: bytesValue(event.Total),
		Source:     clip(strings.TrimSpace(event.Source), 200),
	}
	if step == "download" {
		rate := bytesValue(event.BytesPerSecond)
		incoming.BytesPerSecond = &rate
	}
	merged := mergeModelDownloadProgressWithTracker(tracker, model.ID, prevDownload, incoming, now)
	if model.State == "downloading" &&
		modelDownloadProgressEqual(model.Download, merged) &&
		model.Endpoint == nil && model.ConcurrencyProbing == nil &&
		model.Error == nil && model.Note == nil {
		return false
	}
	model.State, model.Download, model.Endpoint, model.ConcurrencyProbing, model.Error, model.Note = "downloading", merged, nil, nil, nil, nil
	return true
}

func cloneSnapshot(snapshot wire.LocalModelsSnapshot) wire.LocalModelsSnapshot {
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return snapshot
	}
	var clone wire.LocalModelsSnapshot
	if json.Unmarshal(encoded, &clone) != nil {
		return snapshot
	}
	return clone
}

// reconcile watches adopted downloads/loads from disk job files while their OS
// PIDs are alive (publishing throttled updates with zero Python forks) and runs
// an authoritative Refresh once a job finishes, disappears, exits, or cannot be
// read from disk, or when the last read failed (retrying with backoff).
func (l *Library) reconcile(snapshot wire.LocalModelsSnapshot) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.polling || !l.needsRereadLocked(snapshot) {
		return
	}
	l.polling = true
	l.wg.Add(1)
	go l.pollAdopted(!snapshot.Available)
}

func (l *Library) pollAdopted(retryFailedRead bool) {
	defer l.wg.Done()
	delay := l.progressInterval
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-time.After(delay):
		}
		l.mu.Lock()
		if l.closed {
			l.polling = false
			l.mu.Unlock()
			return
		}
		available := !retryFailedRead && l.current != nil && l.current.Available
		var adoptedIDs []string
		if available {
			adoptedIDs = l.adoptedJobIDsLocked(*l.current)
			if len(adoptedIDs) == 0 {
				l.polling = false
				l.mu.Unlock()
				return
			}
		}
		stateDir := ""
		if tool := l.currentTool(); tool != nil {
			stateDir = tool.StateDirectory
		}
		l.mu.Unlock()

		if available {
			activeJobs := make([]diskLibraryJob, 0, len(adoptedIDs))
			allActive := true
			for _, id := range adoptedIDs {
				job, st := readDiskLibraryJob(stateDir, id)
				if st != diskJobActive {
					allActive = false
					break
				}
				activeJobs = append(activeJobs, job)
			}
			if allActive {
				l.applyDiskAdoptedJobs(activeJobs)
				delay = l.progressInterval
				continue
			}
		}

		next := l.Refresh(l.ctx)
		retryFailedRead = !next.Available
		l.mu.Lock()
		if l.closed || !l.needsRereadLocked(next) {
			l.polling = false
			l.mu.Unlock()
			return
		}
		l.mu.Unlock()
		if next.Available {
			delay = l.progressInterval
		} else {
			delay = min(2*delay, maxRereadInterval)
		}
	}
}

func (l *Library) adoptedJobIDsLocked(snapshot wire.LocalModelsSnapshot) []string {
	var ids []string
	for i := range snapshot.Models {
		model := &snapshot.Models[i]
		if l.isAdoptedJobLocked(model) {
			ids = append(ids, model.ID)
		}
	}
	return ids
}

func (l *Library) applyDiskAdoptedJobs(jobs []diskLibraryJob) {
	if len(jobs) == 0 {
		return
	}
	l.publishMu.Lock()
	defer l.publishMu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.current == nil || !l.current.Available {
		return
	}
	changed := false
	immediate := false
	for _, job := range jobs {
		if _, supervised := l.jobs[job.Model]; supervised {
			continue
		}
		if _, probing := l.probes[job.Model]; probing {
			continue
		}
		rowChanged, rowImmediate := applyDiskLibraryJobWithTracker(l.current, job, l.downloadTracker, l.now())
		if rowChanged {
			changed = true
		}
		if rowImmediate {
			immediate = true
		}
	}
	if !changed {
		return
	}
	l.current.ObservedAt = l.now().UTC().Format(time.RFC3339Nano)
	l.signalLocked()
	if immediate {
		l.publishProgressLocked()
		return
	}
	l.publishThrottledLocked()
}

func applyDiskLibraryJob(snapshot *wire.LocalModelsSnapshot, job diskLibraryJob) (changed, immediate bool) {
	return applyDiskLibraryJobWithTracker(snapshot, job, nil, time.Time{})
}

func applyDiskLibraryJobWithTracker(
	snapshot *wire.LocalModelsSnapshot,
	job diskLibraryJob,
	tracker *downloadProgressTracker,
	now time.Time,
) (changed, immediate bool) {
	if snapshot == nil || !snapshot.Available {
		return false, false
	}
	for index := range snapshot.Models {
		model := &snapshot.Models[index]
		if model.ID != job.Model {
			continue
		}
		// Never revert a model that already transitioned to a terminal state
		// (idle, loaded, failed, absent) while reading disk job files.
		if model.State != "downloading" && model.State != "loading" {
			return false, false
		}
		if model.ConcurrencyProbing != nil && *model.ConcurrencyProbing {
			return false, false
		}
		switch job.Kind {
		case "download":
			step := "download"
			if job.Phase == "verify" {
				step = "verify"
			}
			var ratePtr *uint64
			if step == "download" {
				rate := job.BytesPerSecond
				ratePtr = &rate
			}
			prevState := model.State
			prevStep := ""
			if model.Download != nil {
				prevStep = model.Download.Step
			}
			merged := mergeModelDownloadProgressWithTracker(tracker, model.ID, model.Download, &wire.LocalModelDownloadProgress{
				Step:           step,
				DoneBytes:      job.Done,
				TotalBytes:     job.Total,
				BytesPerSecond: ratePtr,
				Source:         job.Source,
			}, now)
			if model.State == "downloading" &&
				modelDownloadProgressEqual(model.Download, merged) &&
				model.Endpoint == nil && model.ConcurrencyProbing == nil &&
				model.Error == nil && model.Note == nil {
				return false, false
			}
			model.State = "downloading"
			model.Download = merged
			model.Endpoint = nil
			model.ConcurrencyProbing = nil
			model.Error = nil
			model.Note = nil
			return true, shouldPublishDownloadImmediately(prevState, prevStep, merged.Step, merged.DoneBytes, merged.TotalBytes)
		case "load":
			if model.State == "loading" && model.Download == nil &&
				model.Endpoint == nil && model.ConcurrencyProbing == nil &&
				model.Error == nil && model.Note == nil {
				return false, false
			}
			model.State = "loading"
			model.Download = nil
			model.Endpoint = nil
			model.ConcurrencyProbing = nil
			model.Error = nil
			model.Note = nil
			return true, true
		default:
			return false, false
		}
	}
	return false, false
}

func (l *Library) needsRereadLocked(snapshot wire.LocalModelsSnapshot) bool {
	if !snapshot.Available {
		// A missing tool stays missing until the installer changes the
		// Computer config, which restarts the Daemon.
		return snapshot.Reason != nil && snapshot.Reason.Code == CodeToolFailed
	}
	return l.hasAdoptedJobLocked(snapshot)
}

func (l *Library) hasAdoptedJobLocked(snapshot wire.LocalModelsSnapshot) bool {
	for i := range snapshot.Models {
		if l.isAdoptedJobLocked(&snapshot.Models[i]) {
			return true
		}
	}
	return false
}

func (l *Library) isAdoptedJobLocked(model *wire.LocalModel) bool {
	if model.State != "downloading" && model.State != "loading" {
		return false
	}
	// The probing overlay can outlive its entry in l.probes until the next refresh.
	if model.ConcurrencyProbing != nil && *model.ConcurrencyProbing {
		return false
	}
	_, probing := l.probes[model.ID]
	_, supervised := l.jobs[model.ID]
	return !probing && !supervised
}

// LocalModelLoadError says why the model a Run names could not be made
// ready. Code carries the decision; the message is for display only.
type LocalModelLoadError struct {
	Code    string
	ModelID string
}

func (e *LocalModelLoadError) Error() string {
	if e.Code == CodeModelNotDownloaded {
		return fmt.Sprintf("local model %s is not downloaded on this Computer", e.ModelID)
	}
	return fmt.Sprintf("local model %s could not be loaded on this Computer (%s)", e.ModelID, e.Code)
}

// EnsureLoaded codes that are not the tool's own.
const (
	CodeModelNotDownloaded = "MODEL_NOT_DOWNLOADED"
	CodeLoadFailed         = "LOAD_FAILED"
	CodeLoadTimeout        = "LOAD_TIMEOUT"
)

// errLibraryClosed ends an EnsureLoaded that Close interrupted.
var errLibraryClosed = errors.New("local model supervision has stopped")

// ensureLoad serializes EnsureLoaded for one model. turn holds one token
// while a caller works on the model; finishedAt and err, read and written
// only by the token's holder, record how its last load attempt ended.
type ensureLoad struct {
	turn       chan struct{}
	finishedAt time.Time
	err        error
}

// EnsureLoaded loads the library model whose pi_model is piModel when it is
// downloaded but not loaded, and waits until it is loaded. It returns nil
// at once when the last snapshot already shows the model loaded, and nil
// when piModel names no library model or the library cannot be read, so
// the Run proceeds as it would without this check. It never downloads a
// model and never unloads another one to make room: the tool refuses a
// load that does not fit, and that refusal is the error. A caller that
// stops waiting leaves the load running, so the next Run finds the model
// loaded; concurrent callers for one model share one load.
func (l *Library) EnsureLoaded(ctx context.Context, piModel string) error {
	tool := l.currentTool()
	if piModel == "" || tool == nil || !tool.installed() {
		return nil
	}
	waitedFrom := time.Now()
	// On the path from a person's message to the model's first token: a
	// ready model, or one outside the library, must cost no tool call.
	l.mu.Lock()
	read := l.current != nil
	known := read && l.current.Available
	cached := l.rowLocked(func(model wire.LocalModel) bool { return sameLocalPiModel(model.PiModel, piModel) })
	l.mu.Unlock()
	if known && cached == nil {
		// pi_model is present while the model is on the Computer, and the
		// installer's stop changes nothing on disk.
		return nil
	}
	if !read && !IsLocalRuntimeModel(piModel) {
		// Non-library models (cloud subscriptions, BYOK) are outside the
		// localmodels library and must never wait on the installer lock or a
		// cold Python status read.
		return nil
	}
	if !l.settled() {
		if err := l.awaitSettled(ctx); err != nil {
			// Until the installer's stop has finished, a cached loaded row may be
			// about to be unloaded; wait for the lock before trusting it.
			return err
		}
	}
	l.mu.Lock()
	read = l.current != nil
	known = read && l.current.Available
	cached = l.rowLocked(func(model wire.LocalModel) bool { return sameLocalPiModel(model.PiModel, piModel) })
	unloading := cached != nil && (l.isUnloadingLocked(cached.ID) || l.isEngineRestartingLocked(cached.ID))
	snapshotTrusted := !l.settleWaited || l.postSettleSnapshot
	l.mu.Unlock()
	if known && cached == nil {
		return nil
	}
	cachedLoadedUnhealthy := false
	failedCachedHealthURL := ""
	if known && snapshotTrusted && !unloading && cached.State == "loaded" {
		if l.cachedLoadedHealthy(ctx, *cached) {
			if l.touchActivityIfNotUnloading(cached.ID) {
				return nil
			}
			unloading = true
		} else {
			cachedLoadedUnhealthy = true
			failedCachedHealthURL = l.resolvedCachedHealthURL(*cached)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if read && !known {
		// The library cannot be read now; reconcile rereads it in the
		// background, and the Run starts as it would without this check.
		return nil
	}
	// Zero-Python disk fast path on cold/untrusted cache, non-loaded cached
	// row, or externally unloaded/restarted cached loaded row: prefer
	// $LOCALMODELS_STATE/runtime-index.json (localmodels.runtime-index/v1)
	// with fallback to $LOCALMODELS_STATE/library/models/*.json + direct
	// loopback /health.
	if !unloading {
		if scan, rec, found := findDiskModelByPiModel(tool.StateDirectory, piModel); found {
			sameDeadURL := cachedLoadedUnhealthy && failedCachedHealthURL != "" && rec.healthURL() == failedCachedHealthURL
			needBgRefresh := !read || !snapshotTrusted || cached == nil || cached.State != "loaded" || cachedLoadedUnhealthy
			if !sameDeadURL && l.tryDiskLoadedFastPath(ctx, scan, rec, diskLoadedFastPathOptions{
				touchActivity:   true,
				scheduleRefresh: needBgRefresh,
			}) {
				return nil
			}
			if state, direct := l.directLoadStateFromDisk(ctx, rec); direct && (!cachedLoadedUnhealthy || state == "idle" || notDownloaded(state)) {
				return l.ensureByIDDirect(ctx, rec.ID, state, waitedFrom)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	readCtx := ctx
	if !read {
		// The first read of a Library this Run waits for: a tool that hangs
		// must not hold the Run for the whole status timeout.
		var cancel context.CancelFunc
		readCtx, cancel = context.WithTimeout(ctx, firstReadTimeout)
		defer cancel()
	}
	snapshot := l.Refresh(readCtx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if readCtx.Err() != nil {
		// The read ran out of its budget; a read that finished meanwhile
		// still answers.
		latest := l.Snapshot()
		if latest == nil {
			return nil
		}
		snapshot = *latest
	}
	if !snapshot.Available {
		return nil
	}
	index := slices.IndexFunc(snapshot.Models, func(model wire.LocalModel) bool { return sameLocalPiModel(model.PiModel, piModel) })
	if index < 0 {
		return nil
	}
	row := snapshot.Models[index]
	l.mu.Lock()
	unloading = l.isUnloadingLocked(row.ID) || l.isEngineRestartingLocked(row.ID)
	l.mu.Unlock()
	if !unloading && row.State == "loaded" && l.touchActivityIfNotUnloading(row.ID) {
		return nil
	}
	return l.ensureByID(ctx, row.ID, loadState(row), waitedFrom)
}

// ensureByID loads id, last seen in state, unless it is loaded, and waits
// for the outcome. Runs for one model take turns, so they share one load.
// state is loadState of the row; waitedFrom is when the caller started.
func (l *Library) ensureByID(ctx context.Context, id, state string, waitedFrom time.Time) error {
	return l.ensureByIDWithMode(ctx, id, state, waitedFrom, false)
}

func (l *Library) ensureByIDDirect(ctx context.Context, id, state string, waitedFrom time.Time) error {
	return l.ensureByIDWithMode(ctx, id, state, waitedFrom, true)
}

func (l *Library) ensureByIDWithMode(ctx context.Context, id, state string, waitedFrom time.Time, skipPreloadRefresh bool) error {
	const event = "local_models.ensure_load"
	if notDownloaded(state) {
		slog.Warn(event, "phase", "failed", "model", id, "code", CodeModelNotDownloaded, "ms", time.Since(waitedFrom).Milliseconds())
		return &LocalModelLoadError{Code: CodeModelNotDownloaded, ModelID: id}
	}
	if state == stateInvalidState {
		slog.Warn(event, "phase", "failed", "model", id, "code", "INVALID_STATE", "ms", time.Since(waitedFrom).Milliseconds())
		return &LocalModelLoadError{Code: "INVALID_STATE", ModelID: id}
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return errLibraryClosed
	}
	beforeTurn := l.commits
	ensure := l.ensures[id]
	if ensure == nil {
		ensure = &ensureLoad{turn: make(chan struct{}, 1)}
		l.ensures[id] = ensure
	}
	l.mu.Unlock()
	select {
	case ensure.turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-l.ctx.Done():
		return errLibraryClosed
	}
	defer func() { <-ensure.turn }()
	// A load that finished while this caller waited for its turn failed just
	// now; starting another at once would fail the same way.
	if ensure.finishedAt.After(waitedFrom) && ensure.err != nil {
		return ensure.err
	}
	l.mu.Lock()
	snapshotTrusted := !l.settleWaited || l.postSettleSnapshot
	advanced := l.commits > beforeTurn
	var cachedRow *wire.LocalModel
	if row := l.rowLocked(func(model wire.LocalModel) bool { return model.ID == id }); row != nil {
		copied := *row
		cachedRow = &copied
	}
	_, running := l.jobs[id]
	restarting := l.isEngineRestartingLocked(id)
	l.mu.Unlock()
	if cachedRow != nil {
		rowState := loadState(*cachedRow)
		if rowState == "loaded" && !restarting {
			// Only trust a cached loaded row when post-settle state is trusted
			// and either a newer commit arrived while queued or live loopback
			// /health confirms the server is still answering.
			if snapshotTrusted && (advanced || l.cachedLoadedHealthy(ctx, *cachedRow)) {
				state = "loaded"
			}
		} else if advanced || state == "" {
			state = rowState
		}
	}
	if restarting || (running && state != "loaded") {
		// A load or in-place engine swap is active: wait for it, not a second load.
		state = "loading"
	}
	if state == "loaded" {
		l.touchActivity(id)
		return nil
	}
	slog.Info(event, "phase", "started", "model", id, "state", state)
	err := l.loadWithMode(ctx, id, state, skipPreloadRefresh)
	if err == nil {
		l.touchActivity(id)
	}
	// Only an outcome of the load itself is shared with queued callers; a
	// caller whose budget ran out left the load running.
	if ctx.Err() == nil && loadCodeOf(err) != CodeLoadTimeout {
		ensure.finishedAt, ensure.err = time.Now(), err
	}
	ms := time.Since(waitedFrom).Milliseconds()
	var loadErr *LocalModelLoadError
	switch {
	case err == nil:
		slog.Info(event, "phase", "succeeded", "model", id, "ms", ms)
	case errors.As(err, &loadErr):
		slog.Warn(event, "phase", "failed", "model", id, "code", loadErr.Code, "ms", ms)
	default:
		slog.Info(event, "phase", "failed", "model", id, "ms", ms, "error", err)
	}
	return err
}

// loadWithMode starts a load of id unless one runs, and waits for its outcome.
// The caller holds id's turn.
func (l *Library) loadWithMode(ctx context.Context, id, state string, skipPreloadRefresh bool) error {
	budget, cancel := context.WithTimeout(ctx, l.ensureLoadTimeout)
	defer cancel()
	// Read before the load starts: a job that ends before Act returns is
	// still observed, and jobs and jobEnded keep earlier changes out.
	l.mu.Lock()
	since := l.commits
	l.mu.Unlock()
	startedJob := false
	switch state {
	case "idle", "failed":
		var refusal *wire.LocalModelActionRefusal
		var answered bool
		if skipPreloadRefresh {
			refusal, answered = l.startLoad(budget, Action{Name: ActionLoad, Model: id}, l.now().Add(l.actionTimeout), true)
		} else {
			refusal, answered = l.Act(budget, Action{Name: ActionLoad, Model: id}, l.now().Add(l.actionTimeout))
		}
		if !answered {
			if err := ctx.Err(); err != nil {
				return err
			}
			return &LocalModelLoadError{Code: CodeLoadTimeout, ModelID: id}
		}
		if refusal != nil {
			if l.ctx.Err() != nil {
				return errLibraryClosed
			}
			return &LocalModelLoadError{Code: refusal.Code, ModelID: id}
		}
		startedJob = true
	case "loading":
		// A load this or a previous Daemon started; the Library follows it.
	case stateInvalidState:
		return &LocalModelLoadError{Code: "INVALID_STATE", ModelID: id}
	default:
		return &LocalModelLoadError{Code: CodeModelNotDownloaded, ModelID: id}
	}
	return l.waitLoaded(ctx, budget, id, since, startedJob)
}

// waitLoaded waits until id is loaded or its load has ended otherwise. A
// row that is not loading counts as the outcome only once no supervised job
// for id runs and the snapshot changed after since and after that job ended:
// until then it may predate the job's first status. When requireSettled is
// true (load started a job), a loaded row also waits for settled so a forced
// reload on a dead gateway cannot accept the stale pre-unload loaded row.
func (l *Library) waitLoaded(ctx, budget context.Context, id string, since uint64, requireSettled bool) error {
	if l.testWaiting != nil {
		l.testWaiting(id)
	}
	for {
		l.mu.Lock()
		changed := l.changed
		available := l.current != nil && l.current.Available
		row := l.rowLocked(func(model wire.LocalModel) bool { return model.ID == id })
		_, running := l.jobs[id]
		restarting := l.isEngineRestartingLocked(id)
		pendingJobRefresh := false
		if ended, ok := l.jobEnded[id]; ok && l.commits <= ended {
			pendingJobRefresh = true
		}
		settled := !running && !restarting && !pendingJobRefresh && l.commits > since
		l.mu.Unlock()
		if available {
			switch {
			case row != nil && row.State == "loaded" && !restarting && !pendingJobRefresh && (!requireSettled || settled):
				return nil
			case restarting || pendingJobRefresh || !settled || (row != nil && row.State == "loading"):
			case row != nil && row.State == "failed" && row.Error != nil && row.Error.Code != "":
				return &LocalModelLoadError{Code: row.Error.Code, ModelID: id}
			default:
				// Unloaded, cancelled, or gone before it was loaded.
				return &LocalModelLoadError{Code: CodeLoadFailed, ModelID: id}
			}
		}
		select {
		case <-changed:
		case <-budget.Done():
			if err := ctx.Err(); err != nil {
				return err
			}
			return &LocalModelLoadError{Code: CodeLoadTimeout, ModelID: id}
		case <-l.ctx.Done():
			return errLibraryClosed
		}
	}
}

// rowLocked returns a copy of the current snapshot's first row that match
// accepts, or nil. It runs with mu held.
func (l *Library) rowLocked(match func(wire.LocalModel) bool) *wire.LocalModel {
	if l.current == nil {
		return nil
	}
	index := slices.IndexFunc(l.current.Models, match)
	if index < 0 {
		return nil
	}
	row := l.current.Models[index]
	return &row
}

// signalLocked wakes every waitLoaded after current changed. It runs with
// mu held.
func (l *Library) signalLocked() {
	l.commits++
	close(l.changed)
	l.changed = make(chan struct{})
}

// stoppedDownloadCodes mark a failed row as a download that stopped, not a
// failed load; the Web client's downloadStopped applies the same rule.
var stoppedDownloadCodes = []string{"DOWNLOAD_FAILED", "NETWORK_UNAVAILABLE", "DISK_INSUFFICIENT"}

const (
	// stateDownloadStopped is loadState's name for a stopped download.
	stateDownloadStopped = "download_stopped"
	// stateInvalidState is loadState's name for a failed row whose structured
	// error is INVALID_STATE (for example a retired model removed from this
	// release), which cannot be loaded or advertised in Pi's catalog.
	stateInvalidState = "invalid_state"
)

// loadState is the row's state for loading purposes: a failed row whose
// download stopped holds no complete model to load, and an INVALID_STATE
// failure marks a model that cannot be loaded in its current state.
func loadState(row wire.LocalModel) string {
	if row.State == "failed" && row.Error != nil {
		if slices.Contains(stoppedDownloadCodes, row.Error.Code) {
			return stateDownloadStopped
		}
		if row.Error.Code == "INVALID_STATE" {
			return stateInvalidState
		}
	}
	return row.State
}

// InPiCatalog reports whether the row is a model on this Computer that a Pi
// Run may name: it has a pi_model and is loaded, loading, or downloaded and
// loadable.
func InPiCatalog(row wire.LocalModel) bool {
	if row.PiModel == "" {
		return false
	}
	switch loadState(row) {
	case "idle", "loading", "loaded", "failed":
		return true
	}
	return false
}

// catalogKey names the pi_models InPiCatalog accepts.
func catalogKey(snapshot wire.LocalModelsSnapshot) string {
	var models []string
	for _, model := range snapshot.Models {
		if InPiCatalog(model) {
			models = append(models, model.PiModel)
		}
	}
	sort.Strings(models)
	return strings.Join(models, "\x01")
}

func hasAnyPiModel(snapshot wire.LocalModelsSnapshot) bool {
	for _, model := range snapshot.Models {
		if model.PiModel != "" {
			return true
		}
	}
	return false
}

// currentSnapshotLocked copies the last published snapshot. The caller holds l.mu.
func (l *Library) currentSnapshotLocked() wire.LocalModelsSnapshot {
	if l.current == nil {
		return unavailable(stoppingRefusal.Code, stoppingRefusal.Detail, l.now())
	}
	return cloneSnapshot(*l.current)
}

// Snapshot returns a copy of the last library snapshot, or nil before the
// first read.
func (l *Library) Snapshot() *wire.LocalModelsSnapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current == nil {
		return nil
	}
	snapshot := cloneSnapshot(*l.current)
	return &snapshot
}

func notDownloaded(state string) bool {
	return state == "absent" || state == "downloading" || state == stateDownloadStopped
}

func loadCodeOf(err error) string {
	var loadErr *LocalModelLoadError
	if errors.As(err, &loadErr) {
		return loadErr.Code
	}
	return ""
}

// AcquireUse holds an active use lease for the local library model whose
// pi_model is piModel, preventing idle auto-unload while a Run or model_invoke
// uses it. An empty piModel leases every loaded library model, because a Pi
// call that names no model answers with whichever one is loaded. The returned
// release function is idempotent and updates lastUsedAt when the final active
// lease for a model is released.
func (l *Library) AcquireUse(piModel string) func() {
	l.mu.Lock()
	var ids []string
	if piModel == "" {
		if l.current != nil {
			for _, model := range l.current.Models {
				if model.State == "loaded" {
					ids = append(ids, model.ID)
				}
			}
		}
	} else if row := l.rowLocked(func(model wire.LocalModel) bool { return sameLocalPiModel(model.PiModel, piModel) }); row != nil {
		ids = []string{row.ID}
	} else if l.current == nil {
		if tool := l.currentTool(); tool != nil && tool.StateDirectory != "" {
			// Release mu around disk I/O; on-disk lookup is fast, and we re-lock
			// below.
			stateDir := tool.StateDirectory
			l.mu.Unlock()
			if _, rec, found := findDiskModelByPiModel(stateDir, piModel); found {
				ids = []string{rec.ID}
			}
			l.mu.Lock()
		}
	}
	for _, id := range ids {
		act := l.activity[id]
		if act == nil {
			act = &modelActivity{}
			l.activity[id] = act
		}
		act.activeLeases++
	}
	l.mu.Unlock()
	if len(ids) == 0 {
		return func() {}
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			var deferred []deferredEngineUpgradeLaunch
			l.mu.Lock()
			for _, id := range ids {
				current := l.activity[id]
				if current == nil {
					continue
				}
				if current.activeLeases > 0 {
					current.activeLeases--
				}
				if current.activeLeases == 0 {
					current.lastUsedAt = l.now()
					if pending, ok := l.pendingEngineUpgrades[id]; ok && !l.closed && l.stoppingCount == 0 {
						delete(l.pendingEngineUpgrades, id)
						if launch := l.prepareDeferredEngineUpgradeLocked(id, pending); launch != nil {
							deferred = append(deferred, *launch)
						}
					}
				}
			}
			l.mu.Unlock()
			for _, item := range deferred {
				if item.overlayID != 0 {
					l.publishEngineUpgradeSnapshot(true)
				}
				l.launchDeferredEngineUpgrade(item.action, item.overlayID)
			}
		})
	}
}

// IsStandbyModel reports whether piModel names a catalog-eligible local
// library model that is not currently loaded (for example idle on standby,
// loading, or retryably failed). Models outside the catalog return false.
func (l *Library) IsStandbyModel(piModel string) bool {
	if piModel == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current == nil || !l.current.Available {
		return false
	}
	row := l.rowLocked(func(model wire.LocalModel) bool { return sameLocalPiModel(model.PiModel, piModel) })
	return row != nil && InPiCatalog(*row) && (row.State != "loaded" || l.isUnloadingLocked(row.ID))
}

func (l *Library) isUnloadingLocked(id string) bool {
	_, ok := l.unloading[id]
	return ok
}

// WillLoad reports whether EnsureLoaded will load or wait on a load for
// piModel before the Runtime can start: true when the last snapshot shows a
// downloaded library model in idle, loading, or failed state, false when it is
// already loaded, not downloaded, or outside the library.
func (l *Library) WillLoad(piModel string) bool {
	tool := l.currentTool()
	if piModel == "" || tool == nil || !tool.installed() {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current == nil || !l.current.Available {
		return false
	}
	row := l.rowLocked(func(model wire.LocalModel) bool { return sameLocalPiModel(model.PiModel, piModel) })
	if row == nil {
		return false
	}
	if l.isUnloadingLocked(row.ID) || l.isEngineRestartingLocked(row.ID) {
		return true
	}
	switch loadState(*row) {
	case "idle", "loading", "failed":
		return true
	default:
		return false
	}
}

// IsLoadedHealthy reports whether piModel can answer without loading a standby
// local model: true for models outside the library or when the library cannot
// be read, true when the library model is loaded and healthy, and false when
// the library model is unloaded or unhealthy. Never starts a load.
func (l *Library) IsLoadedHealthy(ctx context.Context, piModel string) bool {
	tool := l.currentTool()
	if piModel == "" || tool == nil || !tool.installed() {
		return true
	}
	l.mu.Lock()
	read := l.current != nil
	if read {
		if !l.current.Available {
			l.mu.Unlock()
			return true
		}
		row := l.rowLocked(func(model wire.LocalModel) bool { return sameLocalPiModel(model.PiModel, piModel) })
		unloading := row != nil && (l.isUnloadingLocked(row.ID) || l.isEngineRestartingLocked(row.ID))
		l.mu.Unlock()
		if row == nil {
			return true
		}
		if unloading || row.State != "loaded" {
			return false
		}
		return l.cachedLoadedHealthy(ctx, *row)
	}
	l.mu.Unlock()

	// Cold cache: inspect runtime-index.json (with fallback to
	// library/models/*.json) + loopback /health directly in Go without spawning
	// a 5s Python status call.
	if tool.StateDirectory != "" {
		if scan, rec, found := findDiskModelByPiModel(tool.StateDirectory, piModel); found {
			return l.tryDiskLoadedFastPath(ctx, scan, rec, diskLoadedFastPathOptions{})
		}
		return !IsLocalRuntimeModel(piModel)
	}

	if !IsLocalRuntimeModel(piModel) {
		return true
	}
	readCtx, cancel := context.WithTimeout(ctx, firstReadTimeout)
	l.Refresh(readCtx)
	cancel()
	l.mu.Lock()
	if l.current == nil || !l.current.Available {
		l.mu.Unlock()
		return true
	}
	row := l.rowLocked(func(model wire.LocalModel) bool { return sameLocalPiModel(model.PiModel, piModel) })
	unloading := row != nil && (l.isUnloadingLocked(row.ID) || l.isEngineRestartingLocked(row.ID))
	l.mu.Unlock()
	if row == nil {
		return true
	}
	if unloading || row.State != "loaded" {
		return false
	}
	return l.cachedLoadedHealthy(ctx, *row)
}

// ManagedPiDirFor returns this Library's managed Pi profile directory when
// piModel names a known local library model on this Computer, or "" otherwise.
// Used after EnsureLoaded wakes a standby model so a Pi Run whose admission
// predated the managed profile write still receives PI_CODING_AGENT_DIR.
func (l *Library) ManagedPiDirFor(piModel string) string {
	tool := l.currentTool()
	if piModel == "" || tool == nil || tool.StateDirectory == "" {
		return ""
	}
	l.mu.Lock()
	if l.current != nil {
		if !l.current.Available {
			l.mu.Unlock()
			return ""
		}
		matched := l.rowLocked(func(model wire.LocalModel) bool { return sameLocalPiModel(model.PiModel, piModel) }) != nil
		l.mu.Unlock()
		if matched {
			return ManagedPiDir(tool.StateDirectory)
		}
		return ""
	}
	l.mu.Unlock()
	if _, _, found := findDiskModelByPiModel(tool.StateDirectory, piModel); found {
		return ManagedPiDir(tool.StateDirectory)
	}
	return ""
}

// SupportsNativeJSONSchema reports whether piModel names a known local library
// model that enforces response_format json_schema via constrained decoding
// without mutating the prompt prefix: llama.cpp always qualifies, while
// PolyStrata qualifies only when its active deployment's cached /v1/status
// advertises constrained_decoding=true (and stream_buffered=false when
// streaming is true).
func (l *Library) SupportsNativeJSONSchema(piModel string, streaming bool) bool {
	if l == nil || piModel == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current == nil || !l.current.Available {
		return false
	}
	row := l.rowLocked(func(model wire.LocalModel) bool { return sameLocalPiModel(model.PiModel, piModel) })
	if row == nil {
		return false
	}
	if row.Engine == "llama.cpp" {
		return true
	}
	if isPolyStrataEngine(normalizeEngineName(row.Engine)) {
		if row.State != "loaded" || row.Endpoint == nil {
			return false
		}
		baseURL, ok := parseLoopbackBaseURL(row.Endpoint.BaseURL)
		if !ok {
			return false
		}
		result, cached := l.polySlots[row.ID]
		if !cached || !polySlotMatchesRow(result, l.current.ToolVersion, *row, baseURL) {
			return false
		}
		st := result.status
		if !st.hasStructuredOutput || !st.constrainedDecoding {
			return false
		}
		if streaming {
			return st.streamBuffered != nil && !*st.streamBuffered
		}
		return true
	}
	return false
}

func normalizeModelTelemetryEngine(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	switch normalizeEngineName(raw) {
	case "polystrata", "strata":
		return "polystrata"
	case "mlx":
		return "mlx"
	case "llama.cpp":
		return "llama.cpp"
	default:
		return ""
	}
}

func (l *Library) recordDiskEnginesLocked(records []diskModelRecord) {
	if l.diskEngines == nil {
		l.diskEngines = make(map[string]string, len(records))
	}
	for _, rec := range records {
		if rec.State != "loaded" {
			continue
		}
		engine := normalizeModelTelemetryEngine(rec.Engine)
		if engine == "" {
			continue
		}
		if norm := NormalizeLocalPiModel(rec.PiModel); norm != "" {
			l.diskEngines[norm] = engine
		}
		if spec, ok := rec.toDirectPiSpec(); ok {
			if norm := NormalizeLocalPiModel(spec.PiModel); norm != "" {
				l.diskEngines[norm] = engine
			}
		}
	}
}

// EngineForModel returns the normalized serving engine ("polystrata", "mlx",
// or "llama.cpp") for a known local library model selector, or "" when unknown.
// Both "polystrata" and CUDA-only "strata" rows normalize to "polystrata".
func (l *Library) EngineForModel(piModel string) string {
	if l == nil {
		return ""
	}
	norm := NormalizeLocalPiModel(piModel)
	if norm == "" {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current != nil && l.current.Available {
		if row := l.rowLocked(func(model wire.LocalModel) bool { return sameLocalPiModel(model.PiModel, norm) }); row != nil {
			return normalizeModelTelemetryEngine(row.Engine)
		}
	}
	return l.diskEngines[norm]
}

func (l *Library) touchActivity(id string) {
	l.mu.Lock()
	l.touchActivityLocked(id)
	l.mu.Unlock()
}

func (l *Library) touchActivityIfNotUnloading(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.isUnloadingLocked(id) || l.isEngineRestartingLocked(id) {
		return false
	}
	l.touchActivityLocked(id)
	return true
}

func (l *Library) touchActivityLocked(id string) {
	act := l.activity[id]
	if act == nil {
		act = &modelActivity{}
		l.activity[id] = act
	}
	act.lastUsedAt = l.now()
}

// syncLoadedActivityLocked initializes lastUsedAt for models already loaded on
// startup or loaded externally so reconnects never immediately unload them,
// and drops stale timestamps for models no longer loaded without active leases.
func (l *Library) syncLoadedActivityLocked(snapshot wire.LocalModelsSnapshot) {
	now := l.now()
	loaded := make(map[string]struct{})
	for _, model := range snapshot.Models {
		if model.State != "loaded" {
			continue
		}
		loaded[model.ID] = struct{}{}
		act := l.activity[model.ID]
		if act == nil {
			l.activity[model.ID] = &modelActivity{lastUsedAt: now}
		} else if act.lastUsedAt.IsZero() && act.activeLeases == 0 {
			act.lastUsedAt = now
		}
	}
	for id, act := range l.activity {
		if _, stillLoaded := loaded[id]; !stillLoaded && act.activeLeases == 0 {
			delete(l.activity, id)
		}
	}
}

func (l *Library) runIdleSweeper() {
	ticker := time.NewTicker(l.idleSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
			l.sweepIdleModels()
		}
	}
}

func (l *Library) sweepIdleModels() {
	tool := l.currentTool()
	if tool == nil || !tool.installed() || l.idleUnloadTTL <= 0 {
		return
	}
	type candidate struct {
		id     string
		ensure *ensureLoad
	}
	l.mu.Lock()
	if l.closed || l.current == nil || !l.current.Available {
		l.mu.Unlock()
		return
	}
	now := l.now()
	var candidates []candidate
	for _, model := range l.current.Models {
		if model.State != "loaded" {
			continue
		}
		if _, running := l.jobs[model.ID]; running {
			continue
		}
		if _, probing := l.probes[model.ID]; probing {
			continue
		}
		if _, warming := l.prefixWarmups[model.ID]; warming {
			continue
		}
		if l.hasPendingOrActiveEngineUpgradeLocked(model.ID) {
			continue
		}
		act := l.activity[model.ID]
		if act == nil || act.activeLeases > 0 || act.lastUsedAt.IsZero() || now.Sub(act.lastUsedAt) < l.idleUnloadTTL {
			continue
		}
		ensure := l.ensures[model.ID]
		if ensure == nil {
			ensure = &ensureLoad{turn: make(chan struct{}, 1)}
			l.ensures[model.ID] = ensure
		}
		candidates = append(candidates, candidate{id: model.ID, ensure: ensure})
	}
	l.mu.Unlock()

	for _, item := range candidates {
		if l.ctx.Err() != nil {
			return
		}
		// Never block waiting on an incoming JIT EnsureLoaded.
		select {
		case item.ensure.turn <- struct{}{}:
		default:
			continue
		}
		l.idleUnloadOne(item.id, item.ensure)
	}
}

func (l *Library) idleUnloadOne(id string, ensure *ensureLoad) {
	defer func() { <-ensure.turn }()
	l.mu.Lock()
	if l.closed || l.current == nil || !l.current.Available {
		l.mu.Unlock()
		return
	}
	row := l.rowLocked(func(model wire.LocalModel) bool { return model.ID == id })
	_, running := l.jobs[id]
	_, probing := l.probes[id]
	_, warming := l.prefixWarmups[id]
	act := l.activity[id]
	if row == nil || row.State != "loaded" || running || probing || warming || l.hasPendingOrActiveEngineUpgradeLocked(id) || act == nil || act.activeLeases > 0 || act.lastUsedAt.IsZero() {
		l.mu.Unlock()
		return
	}
	idleFor := l.now().Sub(act.lastUsedAt)
	if idleFor < l.idleUnloadTTL {
		l.mu.Unlock()
		return
	}
	l.cancelPrefixWarmupLocked(id)
	l.unloading[id] = struct{}{}
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.unloading, id)
		l.mu.Unlock()
	}()

	unloadCtx, cancel := context.WithTimeout(l.ctx, l.actionTimeout)
	stdout, exitCode, err := l.runOnce(unloadCtx, Action{Name: ActionUnload, Model: id})
	cancel()
	if l.ctx.Err() != nil {
		return
	}
	refusal := documentRefusal(stdout, exitCode, err)
	if refusal != nil {
		attrs := []any{"model", id, "code", refusal.Code, "exit_code", exitCode}
		if detail := strings.TrimSpace(refusal.Detail); detail != "" {
			// Redact before clipping so credentials straddling the 500-rune boundary are scrubbed.
			attrs = append(attrs, "detail", clip(redact.Text(detail), 500))
		}
		slog.Warn("local_models.idle_unload_failed", attrs...)
		l.Refresh(l.ctx)
		return
	}
	snap := l.Refresh(l.ctx)
	l.persistStandbyResumeIfIdle(snap)
	l.runtimeChanged()
	slog.Info("local_models.idle_unloaded", "model", id, "idle_seconds", int64(idleFor.Seconds()))
}

func (l *Library) persistStandbyResumeIfIdle(snapshot wire.LocalModelsSnapshot) {
	tool := l.currentTool()
	if tool == nil || strings.TrimSpace(tool.StateDirectory) == "" || !snapshot.Available {
		return
	}
	for _, row := range snapshot.Models {
		if row.State == "loaded" || row.State == "loading" {
			return
		}
	}
	if err := persistResumeModels(tool.StateDirectory, nil, true); err != nil {
		slog.Warn("local_models.standby_resume_write_failed", "error", err)
	}
}
