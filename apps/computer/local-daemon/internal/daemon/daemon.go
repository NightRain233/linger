package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/assignment"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/clicredential"
	lingercontext "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/context"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/localtools"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/mcpproxy"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/registration"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/transport"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/localmodels"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/redact"
)

// SelfUpdater receives the Gateway signals that drive a Computer self-upgrade.
type SelfUpdater interface {
	WelcomeAccepted(ctx context.Context, target *protocol.TargetRelease)
	// ConnectionStarted reports a new connection attempt.
	ConnectionStarted()
	// ConnectionFailed reports a connection that ended before runner.welcome.
	ConnectionFailed(err error, failure transport.ConnectionFailure)
}

type Options struct {
	ControlPlane        transport.ControlPlane
	IdentityStore       transport.IdentityStore
	Executor            provider.Executor
	Ledger              OperationLedgerStore
	Registrations       registration.Store
	Assignments         assignment.Store
	ContextViews        *lingercontext.ViewStore
	LocalSkills         LocalSkillCatalog
	LocalTools          LocalToolBinder
	BrowserConnections  BrowserConnections
	ComputerPermissions ComputerPermissions
	Owners              []ComputerOwner
	CLICredentials      *clicredential.Store
	// TeamHubCLIBin is the bundled TeamHub CLI directory; live voice cards
	// post through it as the Agent.
	TeamHubCLIBin string
	// WindowsGitBash reports whether a usable non-WSL Git Bash executable is
	// available on this Windows Computer. Nil indicates a non-Windows Computer.
	WindowsGitBash      *bool
	ComputerID          string
	OperationResolver   OperationResolver
	RetryDelay          func(attempt int) time.Duration
	DisplayName         string
	Runtimes            []string
	EnabledRuntimes     []string
	RuntimeDiagnostics  json.RawMessage
	WorkspaceGrants     json.RawMessage
	StateDirectory      string
	RuntimeHomeRoot     string
	AntigravityHome     string
	RuntimeObservations []transport.RegistrationObservation
	// OnModelUnavailable learns that the Runtime login refused a model, so
	// the Computer can stop offering it.
	OnModelUnavailable func(runtimeType, modelID string)
	// ModelInvokeUnready reports whether runtimeType lists models but has
	// none loaded to answer a model call that names none.
	ModelInvokeUnready func(runtimeType string) bool
	// ModelInvoker runs model invocations; nil answers each with runtime_unavailable.
	ModelInvoker ModelInvoker
	// LocalModels runs owner-chosen localmodels library actions; nil
	// refuses each with TOOL_NOT_INSTALLED.
	LocalModels LocalModelLibrary
	// LocalModelsKit manages decoupled localmodels kit updates; nil refuses
	// kit update commands with KIT_UPDATE_DISABLED.
	LocalModelsKit LocalModelsKitUpdater
	// LocalSpeech runs localmodels speech actions and loopback ASR
	// transcriptions; nil refuses each with TOOL_NOT_INSTALLED.
	LocalSpeech LocalSpeechLibrary
	// LocalTts runs localmodels tts actions and loopback TTS synthesis; nil
	// refuses each with TOOL_NOT_INSTALLED.
	LocalTts LocalTtsLibrary
	// ModelSource inspects, tests and switches the Computer's active model source.
	ModelSource ModelSourceManager
	// DownloadSourceFile is Linger's private installer/region.json. Empty disables
	// download-source commands.
	DownloadSourceFile string
	// LegacyDownloadSourceFile is the legacy runtime/region.json path checked
	// only for a method:user preference and cleaned up on convergence.
	LegacyDownloadSourceFile string
	// DownloadSourceEnv is the environment whose SIMPLEX_REGION overrides a saved preference.
	DownloadSourceEnv map[string]string
	// RuntimeSetup installs or updates managed local runtimes and drives their
	// browser OAuth and API key flows.
	RuntimeSetup RuntimeSetupManager
	// PinnedMinimalSkills holds minimal-tier Pi skill entries currently pinned
	// by prefix warm-up so matching Runs align their <skills> block before the
	// static-prefix boundary.
	PinnedMinimalSkills *native.PinnedMinimalSkillsCache
	// WarmupRoomPrefix runs one best-effort, prefill-only Pi warm-up for a
	// fresh single-Agent PolyStrata Room's dynamic system prompt and returns
	// the number of prompt tokens warmed (0 when PolyStrata skipped it).
	WarmupRoomPrefix func(ctx context.Context, req RoomPrefixWarmupRequest) (int, error)
	// RoomWarmupDebounce delays Layer-2 Room warm-up after provider.prepare so
	// multi-Agent Room fan-out or an immediate turn cancels it before spawning
	// Pi. Defaults to 300ms when non-positive.
	RoomWarmupDebounce time.Duration
	// RoomWarmupTimeout bounds a single Layer-2 Room warm-up turn. Defaults to
	// 25s when non-positive.
	RoomWarmupTimeout time.Duration
}

type OperationResolver interface {
	Resolve(context.Context, protocol.Command, json.RawMessage) (provider.OperationSpec, error)
}

type LocalSkillCatalog interface {
	Handle(context.Context, json.RawMessage) (json.RawMessage, error)
}

type LocalToolBinder interface {
	Bind(context.Context, provider.OperationSpec, mcpproxy.OperationIdentity, *mcpproxy.Set) error
	// BindUI runs after Bind and publishes the script entry over its drivers.
	BindUI(context.Context, provider.OperationSpec, mcpproxy.OperationIdentity, *mcpproxy.Set) error
}

// localToolPrewarmer is optional: a LocalToolBinder that can discover its tool
// catalog ahead of the first Operation implements it.
type localToolPrewarmer interface {
	Prewarm(context.Context)
}

// computerUseController is optional: a LocalToolBinder that tracks active
// desktop Computer Use apps and supports stopping them implements it.
type computerUseController interface {
	ActiveComputerUseApps() []localtools.ComputerUseApp
	StopComputerUseApp(bundleID string, pid int)
	StopAllComputerUse()
}

type Daemon struct {
	controlPlane      transport.ControlPlane
	identityStore     transport.IdentityStore
	executor          provider.Executor
	protocolVersion   string
	computerID        string
	operationResolver OperationResolver
	enabledRuntimes   []string
	ledger            OperationLedgerStore
	registrations     registration.Store
	assignments       assignment.Store
	contextViews      *lingercontext.ViewStore
	localSkills       LocalSkillCatalog
	localTools        LocalToolBinder
	// feishuMail runs TeamHub's Feishu Mail calls through the owner's lark-cli.
	feishuMail          *localtools.FeishuMail
	browserConnections  BrowserConnections
	computerPermissions ComputerPermissions
	owners              []ComputerOwner
	cliCredentials      *clicredential.Store
	windowsGitBash      *bool
	teamhubCLIBin       string
	onModelUnavailable  func(runtimeType, modelID string)
	modelInvokeUnready  func(runtimeType string) bool
	openMCPProxies      func(context.Context, json.RawMessage, mcpproxy.OperationIdentity) (*mcpproxy.Set, error)
	connectionEpoch     uint64
	// contentURL is the current connection's context_content_url, read by
	// dispatch workers that bring a Context to its View.
	contentURL atomic.Pointer[string]
	// byokEndpoint holds whether the current Agent Service declared
	// serviceFeatureByokEndpoint in its welcome.
	byokEndpoint atomic.Bool
	// byokConcurrency holds whether the current Agent Service declared
	// serviceFeatureByokConcurrency in its welcome.
	byokConcurrency atomic.Bool
	// directPiModelSource holds whether the current Agent Service declared
	// serviceFeatureDirectPiModelSource in its welcome.
	directPiModelSource atomic.Bool
	// antigravityModelSource holds whether the current Agent Service declared
	// serviceFeatureAntigravityModelSource in its welcome.
	antigravityModelSource atomic.Bool
	// localModelsDiagnostics holds whether the current Agent Service declared
	// serviceFeatureLocalModelsDiagnostics in its welcome.
	localModelsDiagnostics atomic.Bool
	// localModelsEngine holds whether the current Agent Service declared
	// serviceFeatureLocalModelsEngine in its welcome.
	localModelsEngine atomic.Bool
	// localModelsConcurrencyProbe holds whether the current Agent Service
	// declared serviceFeatureLocalModelsConcurrencyProbe in its welcome.
	localModelsConcurrencyProbe atomic.Bool
	// localModelsExternalHolders holds whether the current Agent Service
	// declared serviceFeatureLocalModelsExternalHolders in its welcome.
	localModelsExternalHolders atomic.Bool
	// localModelsStorage holds whether the current Agent Service declared
	// serviceFeatureLocalModelsStorage in its welcome.
	localModelsStorage atomic.Bool
	// localModelsAdmissionV2 holds whether the current Agent Service declared
	// serviceFeatureLocalModelsAdmissionV2 in its welcome.
	localModelsAdmissionV2 atomic.Bool
	// localModelsCatalogV2 holds whether the current Agent Service declared
	// serviceFeatureLocalModelsCatalogV2 in its welcome.
	localModelsCatalogV2 atomic.Bool
	// localModelsBestForTier holds whether the current Agent Service declared
	// serviceFeatureLocalModelsBestForTier in its welcome.
	localModelsBestForTier atomic.Bool
	// localModelsDownloadSource holds whether the current Agent Service declared
	// serviceFeatureLocalModelsDownloadSource in its welcome.
	localModelsDownloadSource atomic.Bool
	// localModelsForwardCompat holds whether the current Agent Service declared
	// serviceFeatureLocalModelsForwardCompat in its welcome.
	localModelsForwardCompat atomic.Bool
	// localModelsKitUpdate holds whether the current Agent Service declared
	// serviceFeatureLocalModelsKitUpdate in its welcome.
	localModelsKitUpdate atomic.Bool
	// localModelsKitCurrentEngines holds whether the current Agent Service
	// declared serviceFeatureLocalModelsKitCurrentEngines in its welcome.
	localModelsKitCurrentEngines atomic.Bool
	// localModelsEngineUpgrade holds whether the current Agent Service declared
	// serviceFeatureLocalModelsEngineUpgrade in its welcome.
	localModelsEngineUpgrade atomic.Bool
	// localSpeechForwardCompat holds whether the current Agent Service declared
	// serviceFeatureLocalSpeechForwardCompat in its welcome.
	localSpeechForwardCompat atomic.Bool
	downloadSourceFile       string
	legacyDownloadSourceFile string
	downloadSourceEnv        map[string]string
	// downloadSourceMu serializes set and redetect so region.json writes do not overlap.
	downloadSourceMu sync.Mutex
	// localModelLoadingStatus holds whether the current Agent Service declared
	// serviceFeatureLocalModelLoadingStatus in its welcome.
	localModelLoadingStatus atomic.Bool
	prestartRuntimeStages   atomic.Bool
	// modelInvokeOutcomes holds whether the current Agent Service declared
	// serviceFeatureModelInvokeOutcomes in its welcome.
	modelInvokeOutcomes atomic.Bool
	welcomeSeen         bool
	prewarmOnce         sync.Once
	welcomedAt          time.Time
	daemonID            string
	activeMu            sync.Mutex
	admissionMu         sync.Mutex
	// localModelUnavailable holds whether the current Agent Service declared
	// serviceFeatureLocalModelUnavailable in its welcome.
	localModelUnavailable atomic.Bool
	// modelGatewayUnavailable holds whether the current Agent Service declared
	// serviceFeatureModelGatewayUnavailable in its welcome.
	modelGatewayUnavailable atomic.Bool
	// byokAuthenticationFailed holds whether the current Agent Service declared
	// serviceFeatureByokAuthenticationFailed in its welcome.
	byokAuthenticationFailed atomic.Bool
	// runtimeFailureDetail holds whether the current Agent Service declared
	// serviceFeatureRuntimeFailureDetail in its welcome.
	runtimeFailureDetail atomic.Bool
	// operationBackgroundWait holds whether the current Agent Service declared
	// serviceFeatureOperationBackgroundWait in its welcome.
	operationBackgroundWait atomic.Bool
	// dynamicReasoningEfforts holds whether the current Agent Service declared
	// serviceFeatureDynamicReasoningEfforts in its welcome.
	dynamicReasoningEfforts atomic.Bool
	// windowsGitBashFeature holds whether the current Agent Service declared
	// serviceFeatureWindowsGitBash in its welcome.
	windowsGitBashFeature atomic.Bool
	// runtimeAvailableVersion holds whether the current Agent Service declared
	// serviceFeatureRuntimeAvailableVersion in its welcome.
	runtimeAvailableVersion atomic.Bool
	// antigravityHistory holds whether the current Agent Service declared
	// serviceFeatureAntigravityHistory in its welcome.
	antigravityHistory atomic.Bool
	// antigravityUsageProvider holds whether the current Agent Service declared
	// serviceFeatureAntigravityUsageProvider in its welcome.
	antigravityUsageProvider atomic.Bool
	// piUsageProvider holds whether the current Agent Service declared
	// serviceFeaturePiUsageProvider in its welcome.
	piUsageProvider atomic.Bool
	// modelInvokeUsageDetails holds whether the current Agent Service declared
	// serviceFeatureModelInvokeUsageDetails in its welcome.
	modelInvokeUsageDetails atomic.Bool
	// modelInvokeDelta holds whether the current Agent Service declared
	// serviceFeatureModelInvokeDelta in its welcome.
	modelInvokeDelta atomic.Bool
	// sessionCompactUsage holds whether the current Agent Service declared
	// serviceFeatureSessionCompactUsage in its welcome.
	sessionCompactUsage atomic.Bool
	// browserPairing holds whether the current Agent Service declared
	// serviceFeatureBrowserPairing in its welcome.
	browserPairing atomic.Bool
	// authorityRevision counts, under admissionMu, the commands that can change
	// what an accepted Operation may start with: Registration snapshots, Agent
	// Runner commands and Context commands. A start whose revision is unchanged
	// after its off-lock MCP preparation needs no second Resolve.
	authorityRevision uint64
	activeOperations  map[string]*activeOperation
	// A yielded Operation whose native cleanup is unknown still occupies this
	// Computer. Its Runtime refuses new work until the Daemon restarts.
	uncleanOperations  []OperationIdentity
	preparationMu      sync.Mutex
	preparedOperations map[string]*preparedOperation
	providerPrepareMu  sync.Mutex
	providerPrepares   map[string]*providerPrepare
	sessionCompactMu   sync.Mutex
	sessionCompacts    map[string]*sessionCompact
	takeParkedSession  func(runtimeType, contextKey string) parkedSession
	modelInvoker       ModelInvoker
	modelInvokeMu      sync.Mutex
	modelInvokes       map[string]*modelInvoke
	localModels        LocalModelLibrary
	localModelsKit     LocalModelsKitUpdater
	localSpeech        LocalSpeechLibrary
	localTts           LocalTtsLibrary
	modelSource        ModelSourceManager
	// dialNetwork opens and closes one connection for the reachability check
	// after a failed model call; nil dials for real.
	dialNetwork         func(ctx context.Context, network, address string) error
	runtimeSetup        RuntimeSetupManager
	pinnedMinimalSkills *native.PinnedMinimalSkillsCache
	warmupRoomPrefix    func(ctx context.Context, req RoomPrefixWarmupRequest) (int, error)
	roomWarmupDebounce  time.Duration
	roomWarmupTimeout   time.Duration
	roomWarmupMu        sync.Mutex
	roomPrepareAgents   map[string]roomPrepareRecord
	roomWarmupWarmed    map[string]time.Time
	roomCustomMCPRelays map[string]time.Time
	roomWarmupCancel    context.CancelFunc
	roomWarmupGen       uint64
	roomWarmupRoomID    string
	roomWarmupAgentID   string
	roomWarmupClosed    bool
	roomWarmupWG        sync.WaitGroup
	// localModelsMu orders runner.local_models sends with their revision.
	localModelsMu       sync.Mutex
	localModelsRevision uint64
	// localModelsKitMu orders runner.local_models_kit sends, revision, and throttle state.
	localModelsKitMu             sync.Mutex
	localModelsKitRevision       uint64
	localModelsKitLastState      localmodels.KitUpdateState
	localModelsKitLastSent       time.Time
	localModelsKitActionMu       sync.Mutex
	localModelsKitActionInFlight bool
	// localSpeechMu orders runner.local_speech sends with their revision.
	localSpeechMu       sync.Mutex
	localSpeechRevision uint64
	// localTtsMu orders runner.local_tts sends with their revision.
	localTtsMu       sync.Mutex
	localTtsRevision uint64
	ttsStreamsMu     sync.Mutex
	ttsStreams       map[string]context.CancelFunc
	// welcomeBootstrapMu serializes and cancels overlapping welcome capability
	// refreshes so reconnects never launch a 3-way parallel Python startup burst.
	welcomeBootstrapMu      sync.Mutex
	welcomeBootstrapCancel  context.CancelFunc
	welcomeRefreshStagger   time.Duration
	operationWG             sync.WaitGroup
	inputWG                 sync.WaitGroup
	preparationWG           sync.WaitGroup
	cleanupWG               sync.WaitGroup
	draining                bool
	closing                 bool
	selfUpdate              SelfUpdater
	retryDelay              func(int) time.Duration
	stableConnection        time.Duration
	now                     func() time.Time
	displayName             string
	runtimes                []string
	runtimeDiagnostics      json.RawMessage
	workspaceGrants         json.RawMessage
	stateDirectory          string
	runtimeHomeRoot         string
	antigravityHome         string
	runtimeObservations     []transport.RegistrationObservation
	inventoryMu             sync.RWMutex
	diagnosticsRevision     uint64
	connectionMu            sync.Mutex
	diagnosticsStream       transport.Stream
	sentDiagnosticsRevision uint64
	// localModelsStream is the live connection when its Agent Service
	// accepts runner.local_models; nil otherwise.
	localModelsStream transport.Stream
	// localModelsKitStream is the live connection when its Agent Service
	// accepts runner.local_models_kit; nil otherwise.
	localModelsKitStream transport.Stream
	// localSpeechStream is the live connection when its Agent Service
	// accepts runner.local_speech; nil otherwise.
	localSpeechStream transport.Stream
	// localTtsStream is the live connection when its Agent Service
	// accepts runner.local_tts; nil otherwise.
	localTtsStream  transport.Stream
	operationStream transport.Stream
	// dispatcher is the live connection's command dispatcher. It is atomic so
	// DrainIfIdle can read it under admissionMu without taking connectionMu.
	dispatcher           atomic.Pointer[commandDispatcher]
	contextDispatchLimit int
	fatalMu              sync.Mutex
	fatalErr             error
	gatewayStateMu       sync.RWMutex
	reconciled           bool
	gatewayState         string
	// welcomedEpochs are the connection epochs this process was welcomed
	// with, under gatewayStateMu. A start sent on any other epoch was sent to
	// an earlier Daemon process.
	welcomedEpochs map[uint64]bool
	locallyStopped map[string]bool
}

type activeOperation struct {
	identity          OperationIdentity
	ctx               context.Context
	cancel            context.CancelFunc
	execution         *provider.Execution
	reason            string
	mcpProxies        *mcpproxy.Set
	releaseLocalModel func()
	terminalCommitted bool
	inputMu           sync.Mutex
	finishing         bool
	pendingInputs     map[string]*pendingOperationInput
}

func New(options Options) (*Daemon, error) {
	if options.ControlPlane == nil {
		return nil, errors.New("daemon requires a control plane")
	}
	if options.IdentityStore == nil {
		return nil, errors.New("daemon requires an identity store")
	}
	if options.ComputerID == "" {
		return nil, errors.New("daemon requires a Computer identity")
	}
	if options.OperationResolver == nil {
		return nil, errors.New("daemon requires a local Operation resolver")
	}
	if err := provider.ValidateRuntimeSelection(options.EnabledRuntimes); err != nil {
		return nil, err
	}
	if err := validateRuntimeInventoryScope(options.EnabledRuntimes, options.Runtimes, options.RuntimeDiagnostics, options.RuntimeObservations); err != nil {
		return nil, err
	}
	if options.Ledger == nil || options.Registrations == nil || options.Assignments == nil {
		return nil, errors.New("daemon requires Operation, Registration and Assignment stores")
	}
	var windowsGitBash *bool
	if options.WindowsGitBash != nil {
		enabled := *options.WindowsGitBash
		windowsGitBash = &enabled
	}
	roomWarmupDebounce := options.RoomWarmupDebounce
	if roomWarmupDebounce <= 0 {
		roomWarmupDebounce = defaultRoomWarmupDebounce
	}
	roomWarmupTimeout := options.RoomWarmupTimeout
	if roomWarmupTimeout <= 0 {
		roomWarmupTimeout = defaultRoomWarmupTimeout
	}
	d := &Daemon{
		controlPlane:             options.ControlPlane,
		identityStore:            options.IdentityStore,
		executor:                 options.Executor,
		protocolVersion:          protocol.Version,
		computerID:               options.ComputerID,
		operationResolver:        options.OperationResolver,
		enabledRuntimes:          append([]string(nil), options.EnabledRuntimes...),
		activeOperations:         make(map[string]*activeOperation),
		preparedOperations:       make(map[string]*preparedOperation),
		providerPrepares:         make(map[string]*providerPrepare),
		sessionCompacts:          make(map[string]*sessionCompact),
		takeParkedSession:        takeNativeParkedSession,
		modelInvoker:             options.ModelInvoker,
		modelInvokes:             make(map[string]*modelInvoke),
		localModels:              options.LocalModels,
		localSpeech:              options.LocalSpeech,
		localTts:                 options.LocalTts,
		ttsStreams:               make(map[string]context.CancelFunc),
		modelSource:              options.ModelSource,
		downloadSourceFile:       options.DownloadSourceFile,
		legacyDownloadSourceFile: options.LegacyDownloadSourceFile,
		downloadSourceEnv:        options.DownloadSourceEnv,
		runtimeSetup:             options.RuntimeSetup,
		pinnedMinimalSkills:      options.PinnedMinimalSkills,
		warmupRoomPrefix:         options.WarmupRoomPrefix,
		roomWarmupDebounce:       roomWarmupDebounce,
		roomWarmupTimeout:        roomWarmupTimeout,
		roomPrepareAgents:        make(map[string]roomPrepareRecord),
		roomWarmupWarmed:         make(map[string]time.Time),
		roomCustomMCPRelays:      make(map[string]time.Time),
		welcomeRefreshStagger:    defaultWelcomeRefreshStagger,
		contextDispatchLimit:     defaultContextDispatchLimit,
		retryDelay:               defaultRetryDelay(options.RetryDelay),
		stableConnection:         stableGatewayConnection,
		now:                      time.Now,
		displayName:              options.DisplayName,
		runtimes:                 append([]string(nil), options.Runtimes...),
		runtimeDiagnostics:       append(json.RawMessage(nil), options.RuntimeDiagnostics...),
		workspaceGrants:          append(json.RawMessage(nil), options.WorkspaceGrants...),
		stateDirectory:           options.StateDirectory,
		runtimeHomeRoot:          options.RuntimeHomeRoot,
		antigravityHome:          options.AntigravityHome,
		runtimeObservations:      append([]transport.RegistrationObservation(nil), options.RuntimeObservations...),
		diagnosticsRevision:      nextRevisionAbove(1, options.RuntimeObservations),
		gatewayState:             "connecting",
		locallyStopped:           make(map[string]bool),
		welcomedEpochs:           make(map[uint64]bool),
		ledger:                   options.Ledger,
		registrations:            options.Registrations,
		assignments:              options.Assignments,
		contextViews:             options.ContextViews,
		localSkills:              options.LocalSkills,
		localTools:               options.LocalTools,
		feishuMail:               localtools.NewFeishuMail(),
		browserConnections:       options.BrowserConnections,
		computerPermissions:      options.ComputerPermissions,
		owners:                   options.Owners,
		cliCredentials:           options.CLICredentials,
		windowsGitBash:           windowsGitBash,
		teamhubCLIBin:            options.TeamHubCLIBin,
		openMCPProxies:           mcpproxy.Open,
		onModelUnavailable:       options.OnModelUnavailable,
		modelInvokeUnready:       options.ModelInvokeUnready,
	}
	if options.LocalModelsKit != nil {
		d.SetLocalModelsKitUpdater(options.LocalModelsKit)
	}
	return d, nil
}

// WindowsGitBashActive reports whether this Computer has a usable non-WSL Git
// Bash executable and the connected Agent Service negotiated windows_git_bash.
func (d *Daemon) WindowsGitBashActive() bool {
	return d.windowsGitBash != nil && *d.windowsGitBash && d.windowsGitBashFeature.Load()
}

// WindowsGitBashReport returns the negotiated windows_git_bash state to
// advertise on Windows Computers, or nil on non-Windows Computers or when the
// connected Agent Service did not advertise windows_git_bash.
func (d *Daemon) WindowsGitBashReport() *bool {
	if d.windowsGitBash == nil || !d.windowsGitBashFeature.Load() {
		return nil
	}
	enabled := *d.windowsGitBash
	return &enabled
}

// Run loads or creates the Daemon Identity and keeps the Gateway stream
// connected until ctx ends or a terminal configuration error stops redials.
func (d *Daemon) Run(ctx context.Context) error {
	if base := d.operationTempBase(); base != "" {
		native.ConfigureAntigravityHookTempBase(base)
	}
	defer func() {
		d.cancelRoomPrefixWarmup()
		_, _ = native.StopAllParkedResidents()
		_ = native.CloseAntigravitySharedHookEndpoint()
		if d.stateDirectory != "" {
			native.ConfigureAntigravityHookTempBase("")
		}
		if d.modelInvoker != nil {
			d.modelInvoker.Close()
		}
		if d.runtimeSetup != nil {
			d.runtimeSetup.Close()
		}
	}()
	deviceIdentity, err := d.identityStore.LoadOrCreate(ctx)
	if err != nil {
		return err
	}
	d.daemonID = deviceIdentity.DaemonID
	var quickRedialUntil time.Time
	for attempt := 0; ; attempt++ {
		d.setGatewayState("connecting")
		d.connectionEpoch = 0
		d.welcomeSeen = false
		if d.selfUpdate != nil {
			d.selfUpdate.ConnectionStarted()
		}
		err := d.runConnection(ctx, deviceIdentity)
		d.setGatewayState("connecting")
		if fatalErr := d.fatalError(); fatalErr != nil {
			return fatalErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			slog.Warn("Runner Gateway connection ended", "error", redact.Text(err.Error()))
		}
		if err != nil && !d.welcomeSeen && d.selfUpdate != nil {
			d.selfUpdate.ConnectionFailed(err, transport.ClassifyConnectionFailure(err))
		}
		var authenticationError *transport.AuthenticationError
		if errors.As(err, &authenticationError) {
			d.setGatewayState("authentication-failed")
			<-ctx.Done()
			return ctx.Err()
		}
		var upgradeRequired *transport.UpgradeRequiredError
		if errors.As(err, &upgradeRequired) {
			d.setGatewayState("upgrade-required")
			<-ctx.Done()
			return ctx.Err()
		}
		var daemonIdentityInUse *transport.DaemonIdentityInUseError
		if errors.As(err, &daemonIdentityInUse) {
			d.setGatewayState("identity-conflict")
			<-ctx.Done()
			return ctx.Err()
		}
		if transport.IsGatewayRestart(err) {
			if !d.now().Before(quickRedialUntil) {
				slog.Info("Runner Gateway is restarting; redialing at the shortest delay", "window", gatewayRestartRedialWindow)
			}
			quickRedialUntil = d.now().Add(gatewayRestartRedialWindow)
		}
		if d.welcomeSeen && time.Since(d.welcomedAt) >= d.stableConnection {
			attempt = 0
		}
		var delay time.Duration
		if d.now().Before(quickRedialUntil) {
			delay = d.retryDelay(0)
		} else {
			delay = d.retryDelay(attempt)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (d *Daemon) reportFatal(err error) {
	if err == nil {
		return
	}
	d.fatalMu.Lock()
	if d.fatalErr != nil {
		d.fatalMu.Unlock()
		return
	}
	d.fatalErr = err
	d.fatalMu.Unlock()

	d.Drain()
	d.connectionMu.Lock()
	stream := d.operationStream
	d.connectionMu.Unlock()
	if stream != nil {
		_ = stream.Close()
	}
}

func (d *Daemon) fatalError() error {
	d.fatalMu.Lock()
	defer d.fatalMu.Unlock()
	return d.fatalErr
}

func (d *Daemon) ActiveOperationCount() int {
	d.activeMu.Lock()
	defer d.activeMu.Unlock()
	return len(d.activeOperations)
}

// ActiveModelInvokeCount returns the number of in-flight one-shot model
// invocations.
func (d *Daemon) ActiveModelInvokeCount() int {
	d.modelInvokeMu.Lock()
	defer d.modelInvokeMu.Unlock()
	return len(d.modelInvokes)
}

// ActiveComputerUseApps returns the desktop applications currently controlled
// by active Computer Use Operations.
func (d *Daemon) ActiveComputerUseApps() []localtools.ComputerUseApp {
	controller, ok := d.localTools.(computerUseController)
	if !ok {
		return nil
	}
	return controller.ActiveComputerUseApps()
}

// StopComputerUseApp stops the ScreenCaptureKit overlay for the given
// application and cancels active Computer Use Operations targeting it.
func (d *Daemon) StopComputerUseApp(bundleID string, pid int) {
	if controller, ok := d.localTools.(computerUseController); ok {
		controller.StopComputerUseApp(bundleID, pid)
	}
}

// StopAllComputerUse stops all active ScreenCaptureKit overlays and cancels all
// active Computer Use Operations.
func (d *Daemon) StopAllComputerUse() {
	if controller, ok := d.localTools.(computerUseController); ok {
		controller.StopAllComputerUse()
	}
}

// ContentURL returns the active Agent Service context content URL, or an empty
// string when the Daemon is not connected.
func (d *Daemon) ContentURL() string {
	if current := d.contentURL.Load(); current != nil {
		return *current
	}
	return ""
}

func (d *Daemon) DrainIfIdle() int {
	d.admissionMu.Lock()
	d.activeMu.Lock()
	activeCount := len(d.activeOperations)
	d.activeMu.Unlock()
	d.preparationMu.Lock()
	preparationCount := len(d.preparedOperations)
	d.preparationMu.Unlock()
	// Queued and executing Context commands are work a self-update must not cut
	// off, and unacknowledged events live only in this process's memory.
	if active := activeCount + preparationCount + d.dispatcher.Load().activeCount() + d.ledger.Unacknowledged(); active > 0 {
		d.admissionMu.Unlock()
		return active
	}
	d.draining = true
	d.admissionMu.Unlock()
	d.cancelRoomPrefixWarmup()
	return 0
}

// SetSelfUpdater attaches the upgrade manager. Call it before Run.
func (d *Daemon) SetSelfUpdater(updater SelfUpdater) {
	d.selfUpdate = updater
}

// ResumeAdmission reopens admissions closed by DrainIfIdle after an abandoned
// upgrade. It does nothing once shutdown has started.
func (d *Daemon) ResumeAdmission() {
	d.admissionMu.Lock()
	defer d.admissionMu.Unlock()
	if !d.closing {
		d.draining = false
	}
}

func (d *Daemon) Drain() {
	if dispatch := d.dispatcher.Load(); dispatch != nil {
		dispatch.cancel()
	}
	d.admissionMu.Lock()
	d.closing = true
	d.draining = true
	d.cancelPreparedOperations("")
	d.cancelProviderPrepares(providerPrepareAll, "drain")
	d.cancelSessionCompacts(sessionCompactAll, "drain")
	d.cancelModelInvokes("drain")
	d.cancelAllTtsStreams()
	d.activeMu.Lock()
	for _, active := range d.activeOperations {
		if active.reason == "" {
			active.reason = "Local Computer Daemon is shutting down"
		}
		active.cancel()
	}
	d.activeMu.Unlock()
	d.admissionMu.Unlock()
	d.closeRoomPrefixWarmup()
}

func (d *Daemon) WaitForOperations() {
	// Workers may start Operations and preparations, so they finish first.
	d.dispatcher.Load().waitWorkers()
	d.preparationWG.Wait()
	d.roomWarmupWG.Wait()
	d.operationWG.Wait()
	d.inputWG.Wait()
	d.cleanupWG.Wait()
}

func mustJSON(value any) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return encoded
}
