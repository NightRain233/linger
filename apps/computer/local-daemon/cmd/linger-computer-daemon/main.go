// Command linger-computer-daemon runs the resident Local Computer Daemon.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/computerconfig"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/daemon"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/assignment"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/clicredential"
	lingercontext "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/context"
	lingercontrol "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/control"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/localskills"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/localtools"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/registration"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/transport"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/localmodels"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/permission"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	localprocess "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/process"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/redact"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/runtimesetup"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/selfupdate"
	localworkspace "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/workspace"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

func main() {
	closeInheritedFDs()
	// On Windows, OAuth login sets BROWSER to this executable with
	// LINGER_OAUTH_CAPTURE_FILE so CLIs invoke a native .exe without cmd.exe
	// quoting or Node EINVAL failures.
	if handled, code := runtimesetup.TryHandleBrowserCaptureHook(os.Args[1:], os.Environ()); handled {
		os.Exit(code)
	}
	// Chrome launches the registered Native Messaging executable directly with
	// chrome-extension://<id>/ in argv.
	if localtools.IsNativeMessagingInvocation(os.Args[1:]) {
		home := localtools.NativeHostHomeDir(os.Environ())
		if err := localtools.RunNativeMessagingHost(context.Background(), os.Stdin, os.Stdout, home); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	// Codex runs this before every shell command, and the managed Pi
	// extension before a bash call that may need it.
	if len(os.Args) == 2 && os.Args[1] == "shell-text-hook" {
		os.Exit(permission.ShellTextHookWithIO(os.Stdin, os.Stdout, os.Stderr))
	}
	// Codex runs these for managed PermissionRequest and Stop hooks; they only
	// forward the hook payload to the running Daemon.
	if len(os.Args) == 3 && os.Args[1] == "permission-hook" {
		os.Exit(permission.CodexRunHook(os.Stdin, os.Stdout, os.Stderr, os.Args[2]))
	}
	if len(os.Args) == 3 && os.Args[1] == "stop-hook" {
		os.Exit(permission.CodexRunStopHook(os.Stdin, os.Stdout, os.Stderr, os.Args[2]))
	}
	// Antigravity runs this for managed PreInvocation, PreToolUse, and Stop hooks.
	if len(os.Args) == 3 && os.Args[1] == "antigravity-hook" {
		os.Exit(native.AntigravityRunHook(os.Stdin, os.Stdout, os.Stderr, os.Args[2]))
	}
	// Stateless one-shot model-source CLI used by the Desktop shell and installer.
	if len(os.Args) >= 2 && os.Args[1] == "model-source" {
		os.Exit(runModelSourceCLI(context.Background(), os.Args[2:], computerconfig.ProcessEnvironment(), os.Stdin, os.Stdout))
	}
	// Stateless localmodels lifecycle CLI used by Desktop quit and installer --stop.
	if len(os.Args) >= 2 && os.Args[1] == "localmodels" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := runLocalModelsCLI(ctx, os.Args[2:], computerconfig.ProcessEnvironment(), os.Stdout)
		stop()
		os.Exit(code)
	}
	// Stateless headless runtime-setup CLI shared by the Desktop shell and installer.
	if len(os.Args) >= 2 && os.Args[1] == "runtime-setup" {
		os.Exit(runRuntimeSetupCLI(context.Background(), os.Args[2:], computerconfig.ProcessEnvironment(), os.Stdin, os.Stdout))
	}
	if handoff := recoverPendingUpgrade(os.Args[1:]); handoff != nil {
		if execErr := handoff.Exec(); execErr != nil {
			_, _ = fmt.Fprintln(os.Stderr, execErr)
			os.Exit(1)
		}
	}
	err := run(os.Args[1:])
	// run has returned, so its deferred shutdown (including instance lease
	// release) has completed. Replacing the image keeps the PID and process group.
	var handoff *selfupdate.Handoff
	if errors.As(err, &handoff) {
		if execErr := handoff.Exec(); execErr != nil {
			_, _ = fmt.Fprintln(os.Stderr, execErr)
			os.Exit(1)
		}
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// recoverPendingUpgrade settles an unconfirmed self-update before any daemon
// initialization that could fail, so a new bundle that cannot start does not
// crash-loop under its supervisor.
func recoverPendingUpgrade(args []string) *selfupdate.Handoff {
	if len(args) != 2 || args[0] != "--config" || args[1] == "" {
		return nil
	}
	executable, err := os.Executable()
	if err != nil {
		return nil //nolint:nilerr // without its own path the daemon has no install layout to recover
	}
	absoluteConfig, err := filepath.Abs(args[1])
	if err != nil {
		return nil //nolint:nilerr // an unresolvable config path leaves normal startup to report it
	}
	return selfupdate.RecoverAtStartup(selfupdate.Options{
		ReleaseVersion: transport.ReleaseVersion, GOOS: runtime.GOOS, Executable: executable,
		ConfigPath: absoluteConfig, Args: os.Args, Env: os.Environ(),
	})
}

func run(args []string) (resultErr error) {
	if handled, err := platformEntry(args); handled {
		return err
	}
	if len(args) > 0 && args[0] == "probe-runtimes" {
		return runProbeRuntimes(context.Background(), args[1:], computerconfig.ProcessEnvironment(), os.Stdout)
	}
	if len(args) != 2 || args[0] != "--config" || args[1] == "" {
		return errors.New("linger-computer-daemon requires --config <path>")
	}
	environment := computerconfig.ProcessEnvironment()
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	serviceCommand, err := boundServiceCommand(environment["LINGER_COMPUTER_SERVICE_COMMAND"], args[1], executable)
	if err != nil {
		return err
	}
	computer, err := computerconfig.Load(args[1], environment)
	if err != nil {
		return err
	}
	absoluteConfig, err := filepath.Abs(args[1])
	if err != nil {
		return err
	}
	if err := privatefs.EnsureDir(computer.StateDirectory); err != nil {
		return err
	}
	if computer.Desktop != nil {
		if err := protectDesktopDirectories(args[1], computer.StateDirectory); err != nil {
			slog.Warn("desktop.protect_private_directories_failed", "error", err)
		}
	}
	instanceLease, err := lingercontrol.AcquireLease(context.Background(), computer.StateDirectory)
	if err != nil {
		return err
	}
	defer func() {
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer releaseCancel()
		resultErr = errors.Join(resultErr, instanceLease.Release(releaseCtx))
	}()
	managedToolsBin, err := prepareManagedToolsEnvironment(context.Background(), environment, executable)
	if err != nil {
		return err
	}
	operationTempBase := filepath.Join(computer.StateDirectory, "operation-tmp")
	if removed, bytesFreed, err := localworkspace.PruneOperationTemps(operationTempBase, slog.Default()); err != nil {
		return err
	} else if removed > 0 {
		slog.Info("pruned abandoned Operation temp directories", "removed", removed, "bytes_freed", bytesFreed)
	}
	native.ConfigureAntigravityHookTempBase(operationTempBase)
	defer func() { _ = native.CloseAntigravitySharedHookEndpoint() }()
	baseProviderEnvironment := runtimeProviderEnvironment(environment, computer.GatewayToken, computer.CodexAuthFile)
	toolInstallation, err := localtools.Installed(executable)
	if err != nil {
		return err
	}
	var bundledGitBashPath string
	if toolInstallation == nil {
		// Agents on this computer then have no browser or computer-control
		// tools; say so instead of leaving them silently missing.
		slog.Warn("computer_tools.missing: browser and computer-control tools are disabled", "expected", localtools.ToolsDirectory(executable))
	} else {
		if toolInstallation.PowerShellPath != "" {
			baseProviderEnvironment = withBundledPowerShellPath(baseProviderEnvironment, toolInstallation.PowerShellPath, runtime.GOOS)
		}
		bundledGitBashPath = toolInstallation.GitBashPath
	}
	var resolvedGitBashPath string
	if runtime.GOOS == "windows" {
		resolvedGitBashPath = localtools.ResolveWindowsGitBash(bundledGitBashPath, baseProviderEnvironment)
		if resolvedGitBashPath != "" {
			baseProviderEnvironment = withBundledGitBashPath(baseProviderEnvironment, resolvedGitBashPath, runtime.GOOS)
		}
	}
	localModelsStateDir := resolveLocalModelsStateDir(computer, environment)
	currentProviderEnvironment := func() map[string]string {
		return localmodels.OverlayEnvironment(baseProviderEnvironment, localModelsStateDir)
	}
	// A load or unload changes Pi's model list: the library asks for a
	// full Runtime discovery.
	runtimeRefresh := make(chan struct{}, 1)
	var localDaemon *daemon.Daemon
	var activeDaemon atomic.Pointer[daemon.Daemon]
	var controller *controlController
	var localModelsTool *localmodels.Tool
	if tool := computer.LocalModels; tool != nil {
		localModelsTool = &localmodels.Tool{
			Python: tool.Python, ModuleDirectory: tool.ModuleDirectory,
			StateDirectory: tool.StateDirectory, BaseDirectory: tool.BaseDirectory,
		}
	}
	localModelsToolHandle, startupKitRes := resolveStartupLocalModelsTool(localModelsTool, environment, true)
	bundledLocalModelsTool := startupKitRes.BundledTool
	if bundledLocalModelsTool == nil && localModelsTool != nil {
		copied := *localModelsTool
		bundledLocalModelsTool = &copied
	}
	reconcileStartupLocalModelsConfig(absoluteConfig, localModelsTool, startupKitRes)
	jobDir := filepath.Join(computer.StateDirectory, "local-models", "jobs")
	managedPiRoots := localmodels.NewManagedPiRootCache(localModelsStateDir)
	var activeModelSource atomic.Pointer[localmodels.ModelSource]
	withPiSettingsSync := func(fn func()) {
		activeModelSource.Load().WithPiSettingsSync(fn)
	}
	var warmupPrefixFn func(context.Context, localmodels.PrefixWarmupTarget) (bool, error)
	pinnedMinimalSkills := native.NewPinnedMinimalSkillsCacheWithPath(filepath.Join(computer.StateDirectory, "pinned-minimal-skills.json"))
	invalidatePinnedMinimalSkills := func(piModel string) {
		if strings.TrimSpace(piModel) == "" {
			pinnedMinimalSkills.InvalidateAll()
		} else {
			pinnedMinimalSkills.Invalidate(piModel)
		}
		activeDaemon.Load().InvalidateRoomPrefixWarmups()
	}
	localModels := localmodels.New(localmodels.Options{
		ToolHandle: localModelsToolHandle, Environment: baseProviderEnvironment,
		JobDirectory:        jobDir,
		ProbeCacheDirectory: filepath.Join(computer.StateDirectory, "local-models"),
		ManagedPiRoots:      managedPiRoots,
		WithPiSettingsSync:  withPiSettingsSync,
		// The library publishes only from Act and Refresh, which the Daemon
		// calls once it runs.
		Publish: func(snapshot wire.LocalModelsSnapshot) { localDaemon.PublishLocalModels(snapshot) },
		RuntimeChanged: func() {
			select {
			case runtimeRefresh <- struct{}{}:
			default:
			}
		},
		CatalogChanged: func() {
			select {
			case runtimeRefresh <- struct{}{}:
			default:
			}
		},
		WarmupPrefix: func(warmupCtx context.Context, target localmodels.PrefixWarmupTarget) (bool, error) {
			if warmupPrefixFn == nil {
				return false, nil
			}
			return warmupPrefixFn(warmupCtx, target)
		},
		OnPrefixWarmupInvalidated: invalidatePinnedMinimalSkills,
	})
	defer localModels.Close()
	localModels.StartSettling()
	var onModelSourceApplied func(context.Context) map[string][]localmodels.RuntimeModelOption
	modelSource := localmodels.NewModelSource(localmodels.ModelSourceOptions{
		StateDirectory: localModelsStateDir,
		ToolHandle:     localModelsToolHandle,
		Library:        localModels,
		Environment:    baseProviderEnvironment,
		JobDirectory:   jobDir,
		OnApplied: func(applyCtx context.Context) map[string][]localmodels.RuntimeModelOption {
			if onModelSourceApplied != nil {
				return onModelSourceApplied(applyCtx)
			}
			return nil
		},
		WarmupPrefix: func(warmupCtx context.Context, target localmodels.PrefixWarmupTarget) (bool, error) {
			if warmupPrefixFn == nil {
				return false, nil
			}
			return warmupPrefixFn(warmupCtx, target)
		},
		OnPrefixWarmupInvalidated: invalidatePinnedMinimalSkills,
	})
	defer modelSource.Close()
	activeModelSource.Store(modelSource)
	// Upgrade legacy Bifrost-era BYOK state or bind the in-process proxy for
	// custom-path BYOK endpoints before initial Runtime discovery runs.
	modelSource.ReconcileOnStartup(context.Background())
	// The Pi catalog merge needs no Library: until one has read the library,
	// the remembered entries stand in, so the first discovery and the hello
	// already list the models a quit unloaded.
	var piCatalog *localmodels.PiCatalog
	if computer.LocalModels != nil {
		piCatalog = localmodels.NewPiCatalog(filepath.Join(computer.StateDirectory, "local-models"))
	}
	currentDiscoveryOptions := func() provider.DiscoveryOptions {
		configuredPaths, managedPaths, bundledPaths := daemonDiscoveryPaths(computer.RuntimePaths, localModelsStateDir, toolInstallation)
		var pinnedVersions map[string]string
		if activeTool := localModelsToolHandle.Current(); activeTool != nil {
			pinnedVersions = activeTool.PinnedRuntimeVersions()
		}
		return provider.DiscoveryOptions{
			ConfiguredPaths:  configuredPaths,
			ManagedPaths:     managedPaths,
			BundledPaths:     bundledPaths,
			PinnedVersions:   pinnedVersions,
			Runtimes:         computer.EnabledRuntimes,
			PreferredRuntime: computer.PreferredRuntime,
			RuntimeHomeRoot:  filepath.Join(computer.StateDirectory, "runtime-homes"),
			TempBase:         operationTempBase,
			Environment:      currentProviderEnvironment(),
		}
	}
	shapeDiscovered := func(result provider.DiscoveryResult) provider.DiscoveryResult {
		return shapeDiscoveredResult(result, localModelsStateDir, piCatalog, localModels.Snapshot())
	}
	terminalCache := provider.NewTerminalEnvironmentCache()
	discover := func(ctx context.Context, options provider.DiscoveryOptions) (provider.DiscoveryResult, error) {
		result, err := terminalCache.Discover(ctx, options)
		if err == nil {
			result = shapeDiscovered(result)
		}
		return result, err
	}
	providerEnvironment := currentProviderEnvironment()
	initialRuntimes, backfillRuntimes := startupDiscoverySplit(computer.PreferredRuntime, computer.EnabledRuntimes)
	initialOptions := currentDiscoveryOptions()
	if len(backfillRuntimes) > 0 {
		initialOptions.Runtimes = initialRuntimes
	}
	// The monitor refreshes from what Discover found, not from the shaped
	// result, so it gets the unshaped one.
	rawDiscovered, err := terminalCache.Discover(context.Background(), initialOptions)
	if err != nil {
		return err
	}
	discovered := shapeDiscovered(rawDiscovered)
	logRuntimeDiagnostics(discovered.Diagnostics)
	diagnostics, err := provider.DiagnosticsJSON(provider.GatewayDiagnostics(discovered.Diagnostics))
	if err != nil {
		return err
	}
	registrationStore := registration.NewMemoryStore()
	// Revisions order this Computer's Runtime observations at the Gateway;
	// starting from the clock keeps them increasing across Daemon restarts.
	runtimeObservationRevision := uint64(time.Now().UnixMilli())
	assignmentStore := assignment.NewMemoryStore()
	cliCredentials, err := clicredential.Open(filepath.Join(computer.StateDirectory, "agent-cli-credentials"))
	if err != nil {
		return err
	}
	views, err := lingercontext.OpenViewStore(
		filepath.Join(computer.StateDirectory, "context-views.sqlite"),
		filepath.Join(computer.StateDirectory, "context-views"), nil,
	)
	if err != nil {
		return err
	}
	defer views.Close()
	if err := views.UseSharedTaskStorage(lingercontext.LocalSharedTaskStorage(filepath.Join(computer.StateDirectory, "task-workspaces"))); err != nil {
		return err
	}
	localSkills, err := localskills.Open(localskills.Options{
		HomeDirectory: environment["HOME"], CodexHome: environment["CODEX_HOME"], CurrentUID: os.Getuid(),
	})
	if err != nil {
		return err
	}
	managedServices, err := localprocess.NewManagedServiceRegistry(computer.StateDirectory, providerEnvironment)
	if err != nil {
		return err
	}
	initialRoots := managedPiRoots.Refresh(providerEnvironment)
	providers, runtimes := providerInstallations(discovered, providerEnvironment, localModelsStateDir)
	syncManagedPiCompactionThresholds(providerEnvironment, providers["pi"].ContextWindows, initialRoots, withPiSettingsSync)
	providerCatalog := lingercontext.NewProviderCatalog(providers)
	workspaceGrants := make(map[string]lingercontext.WorkspaceGrant)
	wireGrants := make([]map[string]any, 0, len(computer.WorkspaceGrants))
	for _, grant := range computer.WorkspaceGrants {
		workspaceGrants[grant.GrantID] = lingercontext.WorkspaceGrant{
			GrantID: grant.GrantID, TenantID: grant.TenantID, Path: grant.RootPath,
		}
		wireGrant := map[string]any{
			"grant_id": grant.GrantID, "tenant_id": grant.TenantID,
			"mode": grant.Mode, "scope": grant.Scope,
		}
		if grant.Label != "" {
			wireGrant["label"] = grant.Label
		}
		wireGrants = append(wireGrants, wireGrant)
	}
	encodedGrants, err := json.Marshal(wireGrants)
	if err != nil {
		return err
	}
	teamhubBin := installedTeamHubCLIBin()
	if computer.Desktop != nil && computer.Desktop.TeamHubCLIDirectory != "" {
		teamhubBin = computer.Desktop.TeamHubCLIDirectory
	}
	if managedToolsBin != "" {
		teamhubBin = managedToolsBin
	}
	teamhubCLINodePath := strings.TrimSpace(environment["LINGER_CLI_NODE_PATH"])
	if !filepath.IsAbs(teamhubCLINodePath) {
		teamhubCLINodePath = ""
	}
	windowsGitBashEnabled := func() bool {
		return localDaemon != nil && localDaemon.WindowsGitBashActive()
	}
	resolver := lingercontext.ExecutionResolver{
		ServiceCommand:        serviceCommand,
		TeamHubCLIBin:         teamhubBin,
		TeamHubCLINodePath:    teamhubCLINodePath,
		HostEnvironmentGuide:  hostEnvironmentGuide(runtime.GOOS),
		WindowsGitBashEnabled: windowsGitBashEnabled,
		ProviderLookup:        providerCatalog.Lookup, WorkspaceGrants: workspaceGrants, Views: views,
		CLICredentials: cliCredentials,
		RegistrationLookup: func(ctx context.Context, registrationID string) (lingercontext.RegistrationBinding, bool, error) {
			items, err := registrationStore.List(ctx)
			if err != nil {
				return lingercontext.RegistrationBinding{}, false, err
			}
			for _, item := range items {
				if item.RegistrationID == registrationID {
					return lingercontext.RegistrationBinding{
						RegistrationID: item.RegistrationID, TenantID: item.Key.TenantID,
						OwnerActorID: item.Key.OwnerActorID, ProviderType: item.Key.ProviderType,
						Status: item.Status,
					}, true, nil
				}
			}
			return lingercontext.RegistrationBinding{}, false, nil
		},
	}
	var toolManager *localtools.Manager
	var toolBinder daemon.LocalToolBinder
	var piExtension string
	var browserConnections daemon.BrowserConnections
	owners := make([]daemon.ComputerOwner, 0, len(computer.Owners))
	for _, owner := range computer.Owners {
		owners = append(owners, daemon.ComputerOwner{TenantID: owner.TenantID, OwnerActorID: owner.OwnerActorID})
	}
	if toolInstallation != nil {
		cuaPath := toolInstallation.CuaPath
		if override := os.Getenv("LINGER_COMPUTER_CUA_PATH"); override != "" {
			cuaPath = override
		}
		var cuaSocket string
		if computer.Desktop != nil {
			cuaSocket = computer.Desktop.CuaSocket
		}
		uiFeatures := computer.UIFeatures
		toolManager, err = localtools.New(localtools.Options{
			StateDirectory: computer.StateDirectory, Environment: providerEnvironment,
			NodePath: toolInstallation.NodePath, PlaywrightEntry: toolInstallation.PlaywrightEntry, CuaPath: cuaPath,
			ComputerID: computer.ComputerID, DisplayName: computer.DisplayName,
			NativeHostExecutable: localtools.ResolveNativeHostExecutable(executable),
			CuaEmbedded:          cuaSocket != "", CuaSocket: cuaSocket,
			UIFeatures: &uiFeatures,
		})
		if err != nil {
			return err
		}
		toolBinder, piExtension = toolManager, toolInstallation.PiExtension
		if computer.UIFeatures.GuideV2 {
			resolver.CodexDirectGuide = localtools.CodexUIExecDirectGuide
		}
		if runtime.GOOS == "darwin" {
			resolver.ToolGuide = localtools.MacToolGuide
		} else if runtime.GOOS == "linux" {
			resolver.ToolGuide = localtools.NativeLinuxToolGuide
		} else if runtime.GOOS == "windows" {
			resolver.ToolGuide = localtools.WindowsToolGuide
		}
		if toolManager.ConnectsEverydayBrowser() {
			browserConnections = toolManager
		}
		defer func() { resultErr = errors.Join(resultErr, toolManager.Close()) }()
	}
	// The Desktop app owns stdio: stdin carries its hello and permission
	// answers, stdout the status lines and permission requests.
	var desktop *desktopChannel
	permissionOptions := localtools.ComputerPermissionOptions{Platform: runtime.GOOS, Desktop: computer.Desktop != nil}
	if computer.Desktop != nil {
		desktop = newDesktopChannel(os.Stdout)
		permissionOptions.Linger = desktop
		permissionOptions.EmbeddedCua = computer.Desktop.CuaSocket != ""
	}
	if toolManager != nil {
		permissionOptions.Cua = toolManager
	}
	inventory, err := newRuntimeInventory(
		computer,
		provider.NewRejectedModels(runtimeCredentialFiles(providerEnvironment)),
		runtimes,
		discovered.Diagnostics,
		runtimeObservationRevision,
	)
	if err != nil {
		return err
	}
	var warmupMCPServers func(context.Context) (json.RawMessage, func(), error)
	if toolManager != nil && resolver.ToolGuide != "" {
		warmupMCPServers = localtools.OpenWarmupComputerMCP
	}
	prefixWarmupRunner := &daemon.PrefixWarmupRunner{
		ContentURL: func() string {
			if d := activeDaemon.Load(); d != nil {
				return d.ContentURL()
			}
			return ""
		},
		PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
			return prefixWarmupPiInstallation(providerCatalog, localModelsStateDir)
		},
		ManagedMCPExtension:  piExtension,
		ServiceCommand:       serviceCommand,
		ToolGuide:            resolver.ToolGuide,
		HostEnvironmentGuide: resolver.HostEnvironmentGuide,
		TeamHubCLI:           teamhubBin != "",
		WindowsGitBashPath:   resolvedGitBashPath,
		WindowsGitBashReport: func() *bool {
			if d := activeDaemon.Load(); d != nil {
				return d.WindowsGitBashReport()
			}
			return nil
		},
		ContextViewsDir:    filepath.Join(computer.StateDirectory, "context-views"),
		DisableMicroPrefix: !computer.UIFeatures.MicroPrefix,
		PinnedSkills:       pinnedMinimalSkills,
		TempBase:           operationTempBase,
		WarmupMCPServers:   warmupMCPServers,
	}
	warmupPrefixFn = prefixWarmupRunner.Warmup
	localSpeech := localmodels.NewSpeech(localmodels.SpeechOptions{
		ToolHandle:   localModelsToolHandle,
		Environment:  baseProviderEnvironment,
		JobDirectory: filepath.Join(computer.StateDirectory, "local-speech", "jobs"),
		Publish:      func(snapshot wire.LocalSpeechSnapshot) { localDaemon.PublishLocalSpeech(snapshot) },
	})
	defer localSpeech.Close()
	localTts := localmodels.NewTts(localmodels.TtsOptions{
		ToolHandle:   localModelsToolHandle,
		Environment:  baseProviderEnvironment,
		JobDirectory: filepath.Join(computer.StateDirectory, "local-tts", "jobs"),
		Publish:      func(snapshot wire.LocalTtsSnapshot) { localDaemon.PublishLocalTts(snapshot) },
	})
	defer localTts.Close()
	antigravityExecutable := &antigravityExecutableTracker{path: discovered.Installations["antigravity"].ExecutablePath}
	applyDiscovered := func(publishCtx context.Context, next provider.DiscoveryResult) error {
		if antigravityExecutable.changed(next) && localDaemon != nil {
			localDaemon.InvalidateAntigravityResidents("executable_changed")
		}
		env := currentProviderEnvironment()
		roots := managedPiRoots.Refresh(env)
		syncManagedPiCompactionThresholds(env, piDiscoveredContextWindows(next), roots, withPiSettingsSync)
		err := applyRuntimeDiscovery(
			publishCtx,
			next,
			env,
			localModelsStateDir,
			providerCatalog,
			controller,
			inventory,
		)
		modelSource.ReconcileByokPrefixWarmup()
		return err
	}
	onModelSourceApplied = func(applyCtx context.Context) map[string][]localmodels.RuntimeModelOption {
		localModels.RefreshAsync()
		var catalogs map[string][]localmodels.RuntimeModelOption
		if next, discoverErr := discover(applyCtx, currentDiscoveryOptions()); discoverErr == nil {
			if pubErr := applyDiscovered(applyCtx, next); pubErr != nil {
				slog.Warn("model_source.runtime_publish_failed", "error", pubErr)
			}
			catalogs = runtimeModelCatalogs(next.Diagnostics)
		}
		select {
		case runtimeRefresh <- struct{}{}:
		default:
		}
		return catalogs
	}
	nodeExecutable := ""
	if toolInstallation != nil {
		nodeExecutable = toolInstallation.NodePath
	}
	runtimeSetup := runtimesetup.New(runtimesetup.Options{
		ToolHandle:              localModelsToolHandle,
		HarnessRoot:             localmodels.HarnessRoot(localModelsStateDir),
		NodeExecutable:          nodeExecutable,
		ResolveEnvironment:      currentProviderEnvironment,
		ResolveDiscoveryOptions: currentDiscoveryOptions,
		CurrentExecutable: func(runtimeKind string) string {
			if controller == nil {
				return ""
			}
			return controller.RuntimeExecutable(runtimeKind)
		},
		CurrentStatus: func(runtimeKind string) string {
			if controller == nil {
				return ""
			}
			return controller.RuntimeStatus(runtimeKind)
		},
		RefreshDiagnostics: func(refreshCtx context.Context) {
			if next, discoverErr := discover(refreshCtx, currentDiscoveryOptions()); discoverErr == nil {
				if pubErr := applyDiscovered(refreshCtx, next); pubErr != nil {
					slog.Warn("runtime_setup.runtime_publish_failed", "error", pubErr)
				}
			}
			select {
			case runtimeRefresh <- struct{}{}:
			default:
			}
		},
		ProbeRuntimeReady: func(probeCtx context.Context, runtimeKind string) bool {
			opts := currentDiscoveryOptions()
			opts.Runtimes = []string{runtimeKind}
			opts.SkipModelCatalog = true
			next, discoverErr := discover(probeCtx, opts)
			if discoverErr != nil {
				return false
			}
			for _, diag := range next.Diagnostics {
				if diag.Type == runtimeKind && diag.Status == "ready" {
					return true
				}
			}
			return false
		},
	})
	defer runtimeSetup.Close()
	codexModelSessions := &provider.CodexSessions{Root: filepath.Join(computer.StateDirectory, "model-invoke", "codex-sessions")}
	claudeModelSessions := &provider.ClaudeSessions{Root: filepath.Join(computer.StateDirectory, "model-invoke", "claude-sessions")}
	antigravityModelSessions := &provider.AntigravitySessions{Root: filepath.Join(computer.StateDirectory, "model-invoke", "antigravity-sessions")}
	piModelSessions := &provider.PiSessions{Root: filepath.Join(computer.StateDirectory, "model-invoke", "pi-sessions")}
	antigravityHome, _ := localworkspace.AntigravitySourceHome(providerEnvironment)
	downloadSourceFile := ""
	legacyDownloadSourceFile := ""
	if localModelsTool != nil {
		downloadSourceFile = localmodels.InstallerRegionFile(localModelsTool.StateDirectory)
		legacyDownloadSourceFile = localmodels.LegacyRuntimeRegionFile(localModelsTool.StateDirectory)
	}
	var daemonWindowsGitBash *bool
	if runtime.GOOS == "windows" {
		hasGitBash := resolvedGitBashPath != ""
		daemonWindowsGitBash = &hasGitBash
	}
	localDaemon, err = daemon.New(daemon.Options{
		ComputerID: computer.ComputerID, DisplayName: computer.DisplayName,
		Runtimes:           runtimes,
		EnabledRuntimes:    computer.EnabledRuntimes,
		RuntimeDiagnostics: diagnostics, WorkspaceGrants: encodedGrants,
		StateDirectory:      computer.StateDirectory,
		RuntimeHomeRoot:     filepath.Join(computer.StateDirectory, "runtime-homes"),
		AntigravityHome:     antigravityHome,
		RuntimeObservations: runtimeObservations(computer, provider.GatewayDiagnostics(discovered.Diagnostics), runtimeObservationRevision),
		OnModelUnavailable:  inventory.reject,
		ModelInvokeUnready: func(runtimeType string) bool {
			return runtimeType == "pi" && piCatalog.LibraryOnly()
		},
		ControlPlane:  transport.GatewayControlPlane{URL: computer.GatewayURL, BearerToken: computer.GatewayToken},
		IdentityStore: transport.IdentityFileStore{Path: filepath.Join(computer.StateDirectory, "daemon-identity.json")},
		Executor: provider.Executor{
			TempBase: operationTempBase, RuntimeHomeRoot: filepath.Join(computer.StateDirectory, "runtime-homes"),
			CodexModelSessionHome: codexModelSessions.Home(),
			PiMCPExtension:        piExtension,
			WindowsGitBashPath:    resolvedGitBashPath,
			WindowsGitBashEnabled: windowsGitBashEnabled,
			ManagedPiRoots:        managedPiRoots.Roots,
			WithPiSettingsSync:    withPiSettingsSync,
			ShellTextHook:         executable,
			UIFeaturesJSON:        computer.UIFeatures.EncodeJSON(),
			DisableMicroPrefix:    !computer.UIFeatures.MicroPrefix,
		}, OperationResolver: resolver,
		Ledger: daemon.NewMemoryLedger(), Registrations: registrationStore, Assignments: assignmentStore, ContextViews: views,
		LocalSkills: localSkills, LocalTools: toolBinder,
		BrowserConnections: browserConnections, Owners: owners,
		ComputerPermissions:      localtools.NewComputerPermissions(permissionOptions),
		CLICredentials:           cliCredentials,
		TeamHubCLIBin:            teamhubBin,
		WindowsGitBash:           daemonWindowsGitBash,
		LocalModels:              localModels,
		DownloadSourceFile:       downloadSourceFile,
		LegacyDownloadSourceFile: legacyDownloadSourceFile,
		DownloadSourceEnv:        baseProviderEnvironment,
		LocalSpeech:              localSpeech,
		LocalTts:                 localTts,
		ModelSource:              modelSource,
		RuntimeSetup:             runtimeSetup,
		PinnedMinimalSkills:      pinnedMinimalSkills,
		WarmupRoomPrefix:         prefixWarmupRunner.WarmupEphemeralSystemPrompt,
		ModelInvoker: provider.ModelInvoker{
			TempBase:            operationTempBase,
			StableWorkDir:       filepath.Join(computer.StateDirectory, "model-invoke", "work"),
			ClaudeConfigRoot:    filepath.Join(computer.StateDirectory, "model-invoke", "claude", ".claude"),
			PiMCPExtension:      piExtension,
			CodexSessions:       codexModelSessions,
			ClaudeSessions:      claudeModelSessions,
			AntigravitySessions: antigravityModelSessions,
			PiSessions:          piModelSessions,
			RuntimeHomeRoot:     filepath.Join(computer.StateDirectory, "runtime-homes"),
			Lookup: func(ctx context.Context, runtimeType string) (provider.ModelInvokeRuntime, bool, error) {
				installed, ok, err := providerCatalog.Lookup(ctx, runtimeType)
				return provider.ModelInvokeRuntime{
					ExecutablePath: installed.ExecutablePath, Environment: installed.Environment, Version: installed.Version,
					DefaultModel: installed.DefaultModel, Models: installed.Models,
				}, ok, err
			},
		},
	})
	if err != nil {
		return err
	}
	activeDaemon.Store(localDaemon)
	signalCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	ctx, cancel := context.WithCancel(signalCtx)
	defer cancel()
	kitUpdater := buildDaemonKitUpdater(
		computer,
		absoluteConfig,
		localModelsToolHandle,
		bundledLocalModelsTool,
		localModelsStateDir,
		resolveLingerAppVersion(environment),
		resolveKitFeedURL(environment),
		baseProviderEnvironment,
		localModels,
		localSpeech,
		localTts,
	)
	defer kitUpdater.Close()
	localDaemon.SetLocalModelsKitUpdater(kitUpdater)
	// The Desktop app ships and updates its Daemon; an upgrade request only
	// shows as the upgrade-required Gateway state.
	var updates *selfupdate.Manager
	if computer.Desktop == nil {
		var stager selfupdate.Stager = selfupdate.ScriptStager{}
		if runtime.GOOS == "windows" {
			stager = selfupdate.WindowsStager{}
		}
		updates = selfupdate.New(selfupdate.Options{
			ReleaseVersion: transport.ReleaseVersion, GOOS: runtime.GOOS, Executable: executable, ComputerID: computer.ComputerID,
			ConfigPath: absoluteConfig, Args: os.Args, Env: os.Environ(),
			Admission: localDaemon, Stager: stager, Stop: cancel,
		})
		localDaemon.SetSelfUpdater(updates)
	}
	controller = &controlController{
		daemon: localDaemon, assignments: assignmentStore, diagnostics: discovered.Diagnostics,
		services: managedServices, computerID: computer.ComputerID,
		launchNonce: os.Getenv("LINGER_DAEMON_LAUNCH_NONCE"), cancel: cancel,
		localModels: localModels, localSpeech: localSpeech, localTts: localTts,
		localModelsStateDir: localModelsStateDir,
		kitUpdater:          kitUpdater,
	}
	controlServer, err := lingercontrol.New(computer.StateDirectory, controller)
	if err != nil {
		return err
	}
	if toolManager != nil {
		controlServer.SetBrowserBridge(toolManager.BrowserBridgeHandler())
	}
	if err := controlServer.Start(); err != nil {
		return err
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer closeCancel()
		_ = controlServer.Close(closeCtx)
	}()
	if toolManager != nil {
		unregisterNativeHost, regErr := toolManager.RegisterBrowserNativeHost()
		if regErr != nil {
			slog.Warn("browser.native_host_register_failed", "error", regErr)
		} else {
			defer unregisterNativeHost()
		}
	}
	if desktop != nil {
		desktop.onStopComputerUseApp = localDaemon.StopComputerUseApp
		desktop.onStopAllComputerUse = localDaemon.StopAllComputerUse
		go desktop.read(os.Stdin, controller.Shutdown)
		go reportDesktopStatus(ctx, desktop.encode, localDaemon, desktopStatusInterval)
	}
	inventory.start(ctx, localDaemon)
	localModels.StartStartupRestore(ctx, localmodels.RestoreOptions{ModelSource: modelSource})
	modelSource.StartStartupByokMetadataRefresh(ctx, func() {
		select {
		case runtimeRefresh <- struct{}{}:
		default:
		}
	})
	kitUpdater.Start(ctx)
	monitorDone := make(chan error, 1)
	go func() {
		monitorDone <- provider.MonitorRuntimeDiagnostics(ctx, provider.RuntimeMonitorOptions{
			Initial:               rawDiscovered,
			InitialPublished:      &discovered,
			BackfillRuntimes:      backfillRuntimes,
			Discovery:             currentDiscoveryOptions(),
			ResolveDiscovery:      currentDiscoveryOptions,
			TerminalEnvironment:   terminalCache,
			Shape:                 shapeDiscovered,
			RefreshInterval:       15 * time.Second,
			FullRefreshEveryTicks: 4,
			RefreshAllowed: func() bool {
				return runtimeRefreshAllowed(localDaemon.GatewayState())
			},
			FullRefreshAllowed: func() bool {
				return localDaemon.ActiveOperationCount() == 0
			},
			RuntimeBusy: func() bool {
				return localDaemon.ActiveOperationCount() > 0
			},
			Refresh: runtimeRefresh,
			OnChanged: func(next provider.DiscoveryResult) error {
				return applyDiscovered(ctx, next)
			},
			OnError: func(err error) {
				slog.Warn("Runtime diagnostic refresh failed", "error", err)
			},
		})
	}()
	daemonErr := localDaemon.Run(ctx)
	localDaemon.Drain()
	localDaemon.WaitForOperations()
	if controller.stopLocalModels.Load() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), localmodels.DefaultStopAllTimeout)
		stopOpts := localmodels.StopOptions{
			Timeout:        localmodels.DefaultStopAllTimeout,
			StateDirectory: localModelsStateDir,
			Speech:         localSpeech,
			Tts:            localTts,
		}
		var (
			res     localmodels.StopResult
			stopErr error
		)
		if localModels.HasInstalledTool() {
			res, stopErr = localModels.StopAll(stopCtx, stopOpts)
		} else if localModelsStateDir != "" {
			if unlock, lockErr := localmodels.AcquireOfflineLifecycleLock(stopCtx, localModelsStateDir); lockErr != nil {
				stopErr = lockErr
			} else {
				res, stopErr = localmodels.StopAllOffline(stopCtx, nil, environment, stopOpts)
				unlock()
			}
		} else {
			res = localmodels.StopResult{OK: true}
		}
		if stopErr != nil || !res.OK {
			slog.Warn("local_models.shutdown_stop_failed", "error", stopErr, "errors", res.Errors)
		}
		stopCancel()
	}
	cancel()
	monitorErr := <-monitorDone
	if errors.Is(monitorErr, context.Canceled) {
		monitorErr = nil
	}
	var handoffErr error
	if updates != nil {
		handoffErr = updates.Handoff()
	}
	return errors.Join(daemonErr, monitorErr, handoffErr)
}

type controlController struct {
	daemon              *daemon.Daemon
	assignments         assignment.Store
	services            *localprocess.ManagedServiceRegistry
	diagnostics         []provider.RuntimeDiagnostic
	diagnosticsMu       sync.RWMutex
	computerID          string
	launchNonce         string
	cancel              context.CancelFunc
	localModels         *localmodels.Library
	localSpeech         *localmodels.SpeechLibrary
	localTts            *localmodels.TtsLibrary
	localModelsStateDir string
	kitUpdater          *localmodels.KitUpdater
	stopLocalModels     atomic.Bool
}

func (c *controlController) Status(ctx context.Context) (map[string]any, error) {
	runners, err := c.assignments.List(ctx)
	if err != nil {
		return nil, err
	}
	activeRunners := 0
	for _, runner := range runners {
		if runner.State == "ready" {
			activeRunners++
		}
	}
	result := map[string]any{
		"pid": os.Getpid(), "computer_id": c.computerID, "state": "running", "daemon_version": transport.ReleaseVersion,
		"gateway_state":  c.daemon.GatewayState(),
		"reconciled":     c.daemon.Reconciled(),
		"active_runners": activeRunners, "active_operations": c.daemon.ActiveOperationCount(),
	}
	if c.launchNonce != "" {
		result["launch_nonce"] = c.launchNonce
	}
	return result, nil
}

func (c *controlController) Runtimes(context.Context) (any, error) {
	c.diagnosticsMu.RLock()
	defer c.diagnosticsMu.RUnlock()
	return append([]provider.RuntimeDiagnostic(nil), c.diagnostics...), nil
}

func (c *controlController) UpdateDiagnostics(diagnostics []provider.RuntimeDiagnostic) {
	c.diagnosticsMu.Lock()
	c.diagnostics = append([]provider.RuntimeDiagnostic(nil), diagnostics...)
	c.diagnosticsMu.Unlock()
}

func (c *controlController) RuntimeStatus(runtimeKind string) string {
	c.diagnosticsMu.RLock()
	defer c.diagnosticsMu.RUnlock()
	for _, diagnostic := range c.diagnostics {
		if diagnostic.Type == runtimeKind {
			return diagnostic.Status
		}
	}
	return ""
}

func (c *controlController) RuntimeExecutable(runtimeKind string) string {
	c.diagnosticsMu.RLock()
	defer c.diagnosticsMu.RUnlock()
	for _, diagnostic := range c.diagnostics {
		if diagnostic.Type == runtimeKind {
			if diagnostic.EntryPath != "" {
				return diagnostic.EntryPath
			}
			return diagnostic.ExecutablePath
		}
	}
	return ""
}

func (c *controlController) Runners(ctx context.Context) (any, error) {
	return c.assignments.List(ctx)
}

func (c *controlController) Runner(ctx context.Context, agentID string) (any, bool, error) {
	records, err := c.assignments.List(ctx)
	if err != nil {
		return nil, false, err
	}
	for _, record := range records {
		if record.AgentID == agentID && record.State != "removed" {
			return record, true, nil
		}
	}
	return nil, false, nil
}

func (c *controlController) StopRunner(ctx context.Context, agentID string) (any, bool, error) {
	value, found, err := c.Runner(ctx, agentID)
	if err != nil || !found {
		return nil, found, err
	}
	if err := c.daemon.StopAgentRunner(ctx, agentID); err != nil {
		return nil, false, err
	}
	record := value.(assignment.Record)
	return pausedRunnerResult(record), true, nil
}

func pausedRunnerResult(record assignment.Record) map[string]any {
	return map[string]any{
		"runner_id": record.RunnerID, "tenant_id": record.TenantID,
		"agent_id": record.AgentID, "state": "paused", "runner_revision": record.RunnerRevision,
	}
}

func (c *controlController) Services(ctx context.Context) (any, error) {
	return c.services.List(ctx)
}

func (c *controlController) StartService(ctx context.Context, input lingercontrol.ServiceStart) (any, bool, error) {
	service, err := c.services.Start(ctx, localprocess.ManagedServiceStart{
		Name: input.Name, Command: input.Command, Args: append([]string(nil), input.Args...), Cwd: input.Cwd,
	})
	return service, service != nil, err
}

func (c *controlController) StopService(ctx context.Context, name string) (any, bool, error) {
	service, err := c.services.Stop(ctx, name)
	return service, service != nil, err
}

func (c *controlController) Shutdown() {
	c.daemon.Drain()
	c.cancel()
}

func (c *controlController) ShutdownWithOptions(opts lingercontrol.ShutdownOptions) {
	if opts.StopLocalModels {
		c.stopLocalModels.Store(true)
	}
	c.Shutdown()
}

func (c *controlController) ShutdownIfIdle() int {
	return c.daemon.DrainIfIdle()
}

// LocalModelsStateDirectory names the localmodels state directory this
// Daemon owns, for the stateless setup CLI ownership fence.
func (c *controlController) LocalModelsStateDirectory() string {
	return c.localModelsStateDir
}

func (c *controlController) StopLocalModels(ctx context.Context, opts lingercontrol.LocalModelsStopOptions) (any, error) {
	if target := strings.TrimSpace(opts.StateDir); target != "" {
		if c.localModelsStateDir == "" || !sameCleanPath(target, c.localModelsStateDir) || !c.localModels.HasInstalledTool() {
			return nil, lingercontrol.ErrLocalModelsStateMismatch
		}
	} else if !c.localModels.HasInstalledTool() {
		return nil, lingercontrol.ErrLocalModelsStateMismatch
	}
	timeout := localmodels.DefaultStopAllTimeout
	if opts.TimeoutMs > 0 {
		timeout = time.Duration(opts.TimeoutMs) * time.Millisecond
	}
	return c.localModels.StopAll(ctx, localmodels.StopOptions{
		Timeout:         timeout,
		KeepController:  opts.KeepController,
		FoundationsRoot: strings.TrimSpace(opts.FoundationsRoot),
		StateDirectory:  c.localModelsStateDir,
		Speech:          c.localSpeech,
		Tts:             c.localTts,
	})
}

func (c *controlController) LocalModelsKitUpdateStatus(context.Context) (any, error) {
	if c.kitUpdater == nil {
		return localmodels.KitUpdateStatus{State: localmodels.KitUpdateStateDisabled}, nil
	}
	return c.kitUpdater.Status(), nil
}

func (c *controlController) LocalModelsKitUpdateAction(ctx context.Context, req lingercontrol.LocalModelsKitUpdateRequest) (any, error) {
	if c.kitUpdater == nil {
		return nil, lingercontrol.ErrLocalModelsKitUpdateDisabled
	}
	var (
		status localmodels.KitUpdateStatus
		err    error
	)
	switch req.Action {
	case "check":
		status, err = c.kitUpdater.Check(ctx, localmodels.KitCheckOptions{
			Channel:    req.Channel,
			FeedURL:    req.FeedURL,
			ForceRetry: req.ForceRetry,
		})
	case "apply":
		status, err = c.kitUpdater.Apply(ctx, localmodels.KitApplyOptions{
			Channel:    req.Channel,
			FeedURL:    req.FeedURL,
			ForceRetry: req.ForceRetry,
		})
	case "rollback":
		status, err = c.kitUpdater.Rollback(ctx)
	case "dismiss":
		return c.kitUpdater.Dismiss(), nil
	default:
		return nil, errors.New("unsupported localmodels kit update action")
	}
	if errors.Is(err, localmodels.ErrKitUpdateInProgress) {
		return nil, lingercontrol.ErrLocalModelsKitUpdateBusy
	}
	if errors.Is(err, localmodels.ErrKitUpdateDisabled) {
		return nil, lingercontrol.ErrLocalModelsKitUpdateDisabled
	}
	// Return the full structured KitUpdateStatus (including rolled_back,
	// incompatible, or failed diagnostics) so callers inspect structured fields.
	return status, nil
}

func buildDaemonKitUpdater(
	computer computerconfig.Config,
	absoluteConfig string,
	toolHandle *localmodels.ToolHandle,
	bundledTool *localmodels.Tool,
	localModelsStateDir string,
	lingerVersion string,
	feedBaseURL string,
	environment map[string]string,
	library *localmodels.Library,
	speech *localmodels.SpeechLibrary,
	tts *localmodels.TtsLibrary,
) *localmodels.KitUpdater {
	return localmodels.NewKitUpdater(buildDaemonKitUpdaterOptions(
		computer,
		absoluteConfig,
		toolHandle,
		bundledTool,
		localModelsStateDir,
		lingerVersion,
		feedBaseURL,
		environment,
		library,
		speech,
		tts,
	))
}

func buildDaemonKitUpdaterOptions(
	computer computerconfig.Config,
	absoluteConfig string,
	toolHandle *localmodels.ToolHandle,
	bundledTool *localmodels.Tool,
	localModelsStateDir string,
	lingerVersion string,
	feedBaseURL string,
	environment map[string]string,
	library *localmodels.Library,
	speech *localmodels.SpeechLibrary,
	tts *localmodels.TtsLibrary,
) localmodels.KitUpdaterOptions {
	toolsRoot := localmodels.KitToolsRoot(toolHandle.Current())
	if toolsRoot == "" {
		toolsRoot = localmodels.KitToolsRoot(bundledTool)
	}
	baseDir := ""
	if cur := toolHandle.Current(); cur != nil {
		baseDir = cur.BaseDirectory
	} else if bundledTool != nil {
		baseDir = bundledTool.BaseDirectory
	}
	daemonVersion := ""
	if localmodels.IsValidSemver(transport.ReleaseVersion) {
		daemonVersion = transport.ReleaseVersion
	}
	lingerVersion = strings.TrimSpace(lingerVersion)
	if lingerVersion != "" && !localmodels.IsValidSemver(lingerVersion) {
		lingerVersion = ""
	}
	var updateConfig func(pythonPath, moduleDir string) error
	if absoluteConfig != "" {
		updateConfig = func(pythonPath, moduleDir string) error {
			return computerconfig.UpdateLocalModelsTool(absoluteConfig, pythonPath, moduleDir)
		}
	}
	return localmodels.KitUpdaterOptions{
		ToolHandle:           toolHandle,
		BundledTool:          bundledTool,
		ToolsRoot:            toolsRoot,
		StateDirectory:       localModelsStateDir,
		BaseDirectory:        baseDir,
		ComputerID:           computer.ComputerID,
		LingerVersion:        lingerVersion,
		DaemonVersion:        daemonVersion,
		Environment:          environment,
		Library:              library,
		Speech:               speech,
		Tts:                  tts,
		UpdateComputerConfig: updateConfig,
		FeedBaseURL:          strings.TrimSpace(feedBaseURL),
		Logger:               slog.Default(),
	}
}

func resolveKitFeedURL(environment map[string]string) string {
	return strings.TrimSpace(environment["LINGER_LOCALMODELS_KIT_FEED_URL"])
}

func resolveLingerAppVersion(environment map[string]string) string {
	lingerVersion := strings.TrimSpace(environment["LINGER_APP_VERSION"])
	if lingerVersion != "" && !localmodels.IsValidSemver(lingerVersion) {
		slog.Warn("localmodels.active_invalid_linger_version", "value", lingerVersion)
		return ""
	}
	return lingerVersion
}

func reconcileStartupLocalModelsConfig(
	absoluteConfig string,
	configuredTool *localmodels.Tool,
	res localmodels.EffectiveKitResolution,
) {
	if res.Tool == nil {
		return
	}
	if res.RetiredStale && configuredTool != nil && absoluteConfig != "" {
		if !sameCleanPath(res.Tool.Python, configuredTool.Python) || !sameCleanPath(res.Tool.ModuleDirectory, configuredTool.ModuleDirectory) {
			if err := computerconfig.UpdateLocalModelsTool(absoluteConfig, res.Tool.Python, res.Tool.ModuleDirectory); err != nil {
				slog.Warn("localmodels.active_retire_config_revert_failed", "error", err)
			}
		}
	}
	if res.Origin == localmodels.KitOriginBundled && res.Err == nil {
		if toolsRoot := localmodels.KitToolsRoot(res.Tool); toolsRoot != "" {
			if existingBundled, existingDir, readErr := localmodels.ReadVerifiedBundledKit(toolsRoot, res.Tool); readErr == nil && existingBundled != nil {
				if _, curDir, ok := localmodels.KitDirFromTool(res.Tool); ok && !sameCleanPath(curDir, existingDir) {
					if err := localmodels.WriteBundledKitRecord(toolsRoot, res.Tool); err != nil {
						slog.Warn("localmodels.bundled_baseline_refresh_failed", "error", err)
					}
				}
			}
		}
	}
}

// runtimeRefreshAllowed stops periodic CLI probes once the daemon is parked in
// a terminal Gateway state and will not reconnect until restarted.
func runtimeRefreshAllowed(gatewayState string) bool {
	switch gatewayState {
	case "upgrade-required", "authentication-failed", "identity-conflict":
		return false
	default:
		return true
	}
}

// antigravityExecutableTracker detects changes to Antigravity's discovered
// executable path across refreshes so parked residents are invalidated even
// when status and version stay identical.
type antigravityExecutableTracker struct {
	mu   sync.Mutex
	path string
}

func (t *antigravityExecutableTracker) changed(next provider.DiscoveryResult) bool {
	nextPath := next.Installations["antigravity"].ExecutablePath
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.path == nextPath {
		return false
	}
	t.path = nextPath
	return true
}

func applyRuntimeDiscovery(
	publishCtx context.Context,
	next provider.DiscoveryResult,
	environment map[string]string,
	localModelsStateDir string,
	providerCatalog *lingercontext.ProviderCatalog,
	controller *controlController,
	inventory *runtimeInventory,
) error {
	nextProviders, nextRuntimes := providerInstallations(next, environment, localModelsStateDir)
	providerCatalog.Replace(nextProviders)
	if controller != nil {
		controller.UpdateDiagnostics(next.Diagnostics)
	}
	published, pubErr := inventory.publishIfChanged(publishCtx, nextRuntimes, next.Diagnostics)
	if published && pubErr == nil {
		logRuntimeDiagnostics(next.Diagnostics)
	}
	return pubErr
}

// runtimeInventory publishes the discovered Runtimes to the Gateway without
// the models their current login refused.
type runtimeInventory struct {
	mu                sync.Mutex
	daemon            *daemon.Daemon
	ctx               context.Context
	computer          computerconfig.Config
	rejected          *provider.RejectedModels
	runtimes          []string
	diagnostics       []provider.RuntimeDiagnostic
	revision          uint64
	hasPublished      bool
	publishedRuntimes []string
	publishedGateway  []byte
}

func newRuntimeInventory(computer computerconfig.Config, rejected *provider.RejectedModels, runtimes []string, diagnostics []provider.RuntimeDiagnostic, revision uint64) (*runtimeInventory, error) {
	inventory := &runtimeInventory{
		computer:    computer,
		rejected:    rejected,
		runtimes:    slices.Clone(runtimes),
		diagnostics: slices.Clone(diagnostics),
		revision:    revision,
	}
	payload, err := inventory.gatewayPayloadLocked(diagnostics)
	if err != nil {
		return nil, err
	}
	inventory.hasPublished = true
	inventory.publishedRuntimes = slices.Clone(runtimes)
	inventory.publishedGateway = payload
	return inventory, nil
}

// start binds the running Daemon and makes expired refusals selectable again
// when the login file changes or the time limit passes.
func (i *runtimeInventory) start(ctx context.Context, localDaemon *daemon.Daemon) {
	i.mu.Lock()
	i.ctx, i.daemon = ctx, localDaemon
	i.mu.Unlock()
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if i.rejected.Expire() {
					i.republish()
				}
			}
		}
	}()
}

func (i *runtimeInventory) publishIfChanged(ctx context.Context, runtimes []string, diagnostics []provider.RuntimeDiagnostic) (bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	nextGateway, err := i.gatewayPayloadLocked(diagnostics)
	if err != nil {
		return false, err
	}
	clonedRuntimes := slices.Clone(runtimes)
	clonedDiagnostics := slices.Clone(diagnostics)
	if i.hasPublished && slices.Equal(i.publishedRuntimes, clonedRuntimes) && bytes.Equal(i.publishedGateway, nextGateway) {
		i.runtimes, i.diagnostics = clonedRuntimes, clonedDiagnostics
		return false, nil
	}
	i.runtimes, i.diagnostics = clonedRuntimes, clonedDiagnostics
	if err := i.publishLocked(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func (i *runtimeInventory) visibleDiagnosticsLocked(diagnostics []provider.RuntimeDiagnostic) []provider.RuntimeDiagnostic {
	gateway := provider.GatewayDiagnostics(diagnostics)
	if i.rejected == nil {
		return gateway
	}
	return i.rejected.Filter(gateway)
}

func (i *runtimeInventory) gatewayPayloadLocked(diagnostics []provider.RuntimeDiagnostic) ([]byte, error) {
	return gatewayDiagnosticsPayload(i.visibleDiagnosticsLocked(diagnostics))
}

func gatewayDiagnosticsPayload(visible []provider.RuntimeDiagnostic) ([]byte, error) {
	normalized := make([]provider.RuntimeDiagnostic, len(visible))
	copy(normalized, visible)
	for index := range normalized {
		normalized[index].CheckedAt = time.Time{}
	}
	return provider.DiagnosticsJSON(normalized)
}

func (i *runtimeInventory) publishLocked(ctx context.Context) error {
	visible := i.visibleDiagnosticsLocked(i.diagnostics)
	gatewayPayload, err := gatewayDiagnosticsPayload(visible)
	if err != nil {
		return err
	}
	if i.daemon != nil {
		encoded, err := provider.DiagnosticsJSON(visible)
		if err != nil {
			return err
		}
		i.revision++
		if err := i.daemon.UpdateRuntimeInventory(ctx, i.runtimes, encoded, runtimeObservations(i.computer, visible, i.revision)); err != nil {
			return err
		}
	}
	i.hasPublished = true
	i.publishedRuntimes = slices.Clone(i.runtimes)
	i.publishedGateway = gatewayPayload
	return nil
}

// reject runs on the Operation terminal path, so it publishes asynchronously.
func (i *runtimeInventory) reject(runtimeType, modelID string) {
	i.rejected.Reject(runtimeType, modelID)
	slog.Info("runner.runtime_model.rejected", "runtime_type", runtimeType, "model", modelID)
	go i.republish()
}

func (i *runtimeInventory) republish() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.ctx == nil {
		return
	}
	if err := i.publishLocked(i.ctx); err != nil {
		slog.Warn("Runtime model catalog refresh failed", "error", err)
	}
}

// runtimeCredentialFiles names the login files that identify each Runtime's
// account. A Claude login kept in the macOS keychain has no file; its
// refusals expire by time only.
func runtimeCredentialFiles(environment map[string]string) map[string]string {
	home := environment["HOME"]
	if home == "" {
		home = environment["USERPROFILE"]
	}
	codexHome := environment["CODEX_HOME"]
	if codexHome == "" && home != "" {
		codexHome = filepath.Join(home, ".codex")
	}
	claudeHome := environment["CLAUDE_CONFIG_DIR"]
	if claudeHome == "" && home != "" {
		claudeHome = filepath.Join(home, ".claude")
	}
	files := map[string]string{}
	if codexHome != "" {
		files["codex"] = filepath.Join(codexHome, "auth.json")
	}
	if claudeHome != "" {
		files["claude"] = filepath.Join(claudeHome, ".credentials.json")
	}
	if home != "" {
		files["antigravity"] = filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	}
	return files
}

func runtimeObservations(computer computerconfig.Config, diagnostics []provider.RuntimeDiagnostic, revision uint64) []transport.RegistrationObservation {
	result := make([]transport.RegistrationObservation, 0, len(computer.Owners)*len(diagnostics))
	for _, owner := range computer.Owners {
		for _, diagnostic := range diagnostics {
			status := "unavailable"
			capabilities := []string{}
			if diagnostic.Status == "ready" || diagnostic.Status == "authentication_required" {
				status = "online"
				capabilities = []string{"turn"}
			}
			encoded, _ := json.Marshal(diagnostic)
			result = append(result, transport.RegistrationObservation{
				TenantID: owner.TenantID, OwnerActorID: owner.OwnerActorID,
				ProviderType: diagnostic.Type, Status: status, Revision: revision,
				Capabilities: capabilities, RuntimeDiagnostics: encoded,
			})
		}
	}
	return result
}

func providerInstallations(discovered provider.DiscoveryResult, environment map[string]string, localModelsStateDir string) (map[string]lingercontext.ProviderInstallation, []string) {
	providers := make(map[string]lingercontext.ProviderInstallation, len(discovered.Installations))
	runtimes := make([]string, 0, len(discovered.Installations))
	for runtimeType, diagnostic := range discovered.Installations {
		runtimeEnvironment := maps.Clone(environment)
		if diagnostic.ExecutionPath != "" {
			if runtimeEnvironment == nil {
				runtimeEnvironment = make(map[string]string)
			}
			runtimeEnvironment["PATH"] = diagnostic.ExecutionPath
		}
		contextWindows := piContextWindows(diagnostic)
		defaultModel := ""
		for _, model := range diagnostic.Models {
			if model.IsDefault {
				defaultModel = model.ID
				break
			}
		}
		gateway := localmodels.GatewayRuntime(environment, localModelsStateDir, runtimeType)
		providers[runtimeType] = lingercontext.ProviderInstallation{
			Type: runtimeType, ExecutablePath: diagnostic.ExecutablePath, EntryPath: diagnostic.EntryPath,
			Environment: runtimeEnvironment, Version: diagnostic.Version, ContextWindows: contextWindows,
			DefaultModel: defaultModel, Models: slices.Clone(diagnostic.Models), ModelGateway: gateway,
			APILink: gateway || slices.ContainsFunc(diagnostic.Models, provider.RuntimeModel.OnAPILink),
		}
		runtimes = append(runtimes, runtimeType)
	}
	sort.Strings(runtimes)
	return providers, runtimes
}

func piContextWindows(diagnostic provider.RuntimeDiagnostic) map[string]int {
	contextWindows := make(map[string]int, len(diagnostic.Models))
	for _, model := range diagnostic.Models {
		if model.ContextWindow > 0 {
			contextWindows[model.ID] = model.ContextWindow
		}
	}
	return contextWindows
}

func piDiscoveredContextWindows(discovered provider.DiscoveryResult) map[string]int {
	piDiagnostic, ok := discovered.Installations["pi"]
	if !ok {
		return nil
	}
	return piContextWindows(piDiagnostic)
}

func syncManagedPiCompactionThresholds(environment map[string]string, contextWindows map[string]int, roots []string, withPiSettingsSync func(func())) {
	if len(contextWindows) == 0 {
		return
	}
	sourceEnv, err := localworkspace.PiSourceEnvironment(environment)
	if err != nil {
		return
	}
	agentDir := sourceEnv["PI_CODING_AGENT_DIR"]
	if agentDir == "" {
		return
	}
	sync := func() {
		if err := native.SyncPiCompactionModelOverrides(agentDir, contextWindows, roots...); err != nil && !errors.Is(err, native.ErrUnmanagedPiAgentDir) {
			slog.Warn("pi.compaction_settings_sync_failed", "error", err)
		}
	}
	if withPiSettingsSync != nil {
		withPiSettingsSync(sync)
		return
	}
	sync()
}

func hostEnvironmentGuide(goos string) string {
	if goos == "windows" {
		return lingercontext.WindowsHostEnvironmentGuide
	}
	return ""
}

func installedTeamHubCLIBin() string {
	executable, err := os.Executable()
	if err != nil {
		return ""
	}
	return installedTeamHubCLIBinAt(executable)
}

func installedTeamHubCLIBinAt(executable string) string {
	directory := filepath.Clean(filepath.Join(filepath.Dir(executable), "..", "cli"))
	entry := "teamhub"
	if runtime.GOOS == "windows" {
		entry += ".exe"
	}
	info, err := os.Stat(filepath.Join(directory, entry))
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0) {
		return ""
	}
	return directory
}

func daemonDiscoveryPaths(configured map[string]string, stateDir string, toolInstallation *localtools.Installation) (configuredPaths, managedPaths, bundledPaths map[string]string) {
	var bundledPiVersion, bundledPiEntry string
	if toolInstallation != nil {
		bundledPiVersion = toolInstallation.PiVersion
		bundledPiEntry = toolInstallation.PiEntry
	}
	layers := localmodels.ResolveRuntimePathsWithBundled(configured, stateDir, bundledPiVersion, bundledPiEntry)
	return layers.Configured, layers.Managed, bundledRuntimePaths(toolInstallation)
}

// startupDiscoverySplit splits startup Runtime discovery into an immediate
// phase for the preferred Runtime and an asynchronous backfill phase for the
// remaining enabled Runtimes when more than one Runtime is in scope.
func startupDiscoverySplit(preferred string, enabled []string) (initial []string, backfill []string) {
	full := enabled
	if len(full) == 0 {
		full = provider.AllRuntimeTypes()
	}
	if preferred == "" || len(full) <= 1 || !slices.Contains(full, preferred) {
		return enabled, nil
	}
	backfill = make([]string, 0, len(full)-1)
	for _, runtimeType := range provider.AllRuntimeTypes() {
		if runtimeType != preferred && slices.Contains(full, runtimeType) {
			backfill = append(backfill, runtimeType)
		}
	}
	return []string{preferred}, backfill
}

func bundledRuntimePaths(installation *localtools.Installation) map[string]string {
	if installation == nil || installation.PiEntry == "" {
		return nil
	}
	return map[string]string{"pi": installation.PiEntry}
}

func withBundledPowerShellPath(env map[string]string, powerShellPath, goos string) map[string]string {
	return withBundledWindowsRuntimeDir(env, powerShellPath, goos)
}

func setEnvFold(env map[string]string, name, value string) {
	for key := range env {
		if strings.EqualFold(key, name) {
			delete(env, key)
		}
	}
	env[name] = value
}

func withBundledGitBashPath(env map[string]string, gitBashPath, goos string) map[string]string {
	if goos != "windows" || strings.TrimSpace(gitBashPath) == "" {
		return env
	}
	updated := withBundledWindowsRuntimeDir(env, gitBashPath, goos)
	setEnvFold(updated, "MSYS_NO_PATHCONV", "1")
	setEnvFold(updated, "MSYS2_ARG_CONV_EXCL", "*")
	return updated
}

func withBundledWindowsRuntimeDir(env map[string]string, executablePath, goos string) map[string]string {
	if goos != "windows" || strings.TrimSpace(executablePath) == "" {
		return env
	}
	cloned := maps.Clone(env)
	if cloned == nil {
		cloned = make(map[string]string, 1)
	}
	var existing string
	if value, ok := cloned["PATH"]; ok {
		existing = value
		delete(cloned, "PATH")
	}
	var variantKeys []string
	for key := range cloned {
		if strings.EqualFold(key, "PATH") {
			variantKeys = append(variantKeys, key)
		}
	}
	sort.Strings(variantKeys)
	for _, key := range variantKeys {
		existing = provider.AppendWindowsSearchPath(existing, cloned[key])
		delete(cloned, key)
	}
	cloned["PATH"] = provider.AppendWindowsSearchPath(existing, filepath.Dir(executablePath))
	return cloned
}

func runtimeProviderEnvironment(source map[string]string, gatewayToken, codexAuthFile string) map[string]string {
	result := computerconfig.RuntimeEnvironment(source, gatewayToken)
	if codexAuthFile != "" {
		result["CODEX_HOME"] = filepath.Dir(codexAuthFile)
	}
	return result
}

// Only the local CLI supplies this command. Keep it out of Runtime
// environment and wire payloads; expose the bound argv as developer guidance.
// The command is always [CLI, --config, <config>]. A Daemon started by a
// self-update handoff from a release whose CLI this bundle no longer ships
// gets a command naming a missing program; it binds its own bundle's CLI
// instead, so Agents never receive a command that cannot run.
func boundServiceCommand(encoded, configPath, executable string) ([]string, error) {
	if encoded == "" {
		return nil, nil
	}
	var command []string
	if len(encoded) > 32768 || json.Unmarshal([]byte(encoded), &command) != nil || len(command) < 3 {
		return nil, errors.New("invalid bound Computer service command")
	}
	absoluteConfig, err := filepath.Abs(configPath)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(command[0]) || command[len(command)-2] != "--config" || command[len(command)-1] != absoluteConfig {
		return nil, errors.New("Computer service command does not target this configuration")
	}
	for _, arg := range command {
		if strings.ContainsRune(arg, '\x00') {
			return nil, errors.New("invalid Computer service argument")
		}
	}
	if len(command) == 3 && regularFile(command[0]) {
		return command, nil
	}
	bundled := filepath.Join(filepath.Dir(executable), "..", "cli", "linger-computer")
	if runtime.GOOS == "windows" {
		bundled += ".exe"
	}
	if !regularFile(bundled) {
		return nil, errors.New("Computer service command names a missing program")
	}
	return []string{filepath.Clean(bundled), "--config", absoluteConfig}, nil
}

func regularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// logRuntimeDiagnostics records which Runtime executables were found, so a
// Computer whose Agents cannot run shows the reason in its daemon log.
func logRuntimeDiagnostics(diagnostics []provider.RuntimeDiagnostic) {
	for _, diagnostic := range diagnostics {
		attributes := []any{"type", diagnostic.Type, "status", diagnostic.Status, "version", diagnostic.Version,
			"executable", diagnostic.ExecutablePath, "models", len(diagnostic.Models)}
		if diagnostic.Error != nil {
			attributes = append(attributes, "code", diagnostic.Error.Code, "error", redact.Text(diagnostic.Error.Message))
		}
		slog.Info("runtime.diagnostic", attributes...)
	}
}

// runtimeModelCatalogs keys each Runtime's discovered models by its type, so a
// model-source switch can pick the model its Agents run next.
func runtimeModelCatalogs(diagnostics []provider.RuntimeDiagnostic) map[string][]localmodels.RuntimeModelOption {
	catalogs := make(map[string][]localmodels.RuntimeModelOption, len(diagnostics))
	for _, diagnostic := range diagnostics {
		models := make([]localmodels.RuntimeModelOption, 0, len(diagnostic.Models))
		for _, model := range diagnostic.Models {
			models = append(models, localmodels.RuntimeModelOption{
				ID: model.ID, AllowedReasoningEffort: model.AllowedReasoningEffort,
				DefaultReasoningEffort: model.DefaultReasoningEffort, IsDefault: model.IsDefault,
			})
		}
		catalogs[diagnostic.Type] = models
	}
	return catalogs
}

// shapeDiscoveredResult applies the persisted BYOK catalog overlay and local
// Pi catalog entries without mutating the input, and rebuilds Installations so
// provider lookup sees the same shaped catalog.
func shapeDiscoveredResult(result provider.DiscoveryResult, localModelsStateDir string, piCatalog *localmodels.PiCatalog, snapshot *wire.LocalModelsSnapshot) provider.DiscoveryResult {
	source := localmodels.ReadOverlay(localModelsStateDir)
	byokCreds, _ := localmodels.LoadByokCredentials(localModelsStateDir)
	diagnostics := byokRuntimeCatalogs(result.Diagnostics, source, byokCreds)
	diagnostics = piCatalog.Merge(diagnostics, source, snapshot)
	return provider.DiscoveryResult{
		Diagnostics:   diagnostics,
		Installations: provider.InstallationsFromDiagnostics(diagnostics),
	}
}

// byokRuntimeCatalogs shapes Pi's BYOK catalog entries across every source mode
// (display label, default reasoning effort disabled until explicitly chosen,
// and effective manual or probed concurrency) so coexisting BYOK entries in
// local or subscription modes never inherit an unsupported reasoning level and
// carry their configured or probed concurrency. In BYOK mode it also marks the
// active BYOK model default and preserves loaded local models alongside it.
// External subscription Runtimes (Codex, Claude, Antigravity) are never
// modified.
func byokRuntimeCatalogs(diagnostics []provider.RuntimeDiagnostic, source *localmodels.OverlayState, byokCreds *localmodels.ByokCredentials) []provider.RuntimeDiagnostic {
	byokConcurrency := min(int(byokCreds.EffectiveConcurrency()), provider.MaxRuntimeModelConcurrency)
	shaped := append([]provider.RuntimeDiagnostic(nil), diagnostics...)
	changed := false
	for index, diagnostic := range shaped {
		if diagnostic.Type != "pi" || len(diagnostic.Models) == 0 {
			continue
		}
		if source != nil && source.Mode == "byok" && source.RuntimeModel != "" && source.ModelLabel != "" {
			if i := slices.IndexFunc(diagnostic.Models, func(model provider.RuntimeModel) bool { return model.ID == source.RuntimeModel }); i >= 0 {
				byokModel := diagnostic.Models[i]
				byokModel.Label, byokModel.IsDefault = source.ModelLabel, true
				byokModel.AllowedReasoningEffort, byokModel.DefaultReasoningEffort = byokReasoningEfforts(byokModel.AllowedReasoningEffort, byokModel.DefaultReasoningEffort, byokCreds, byokModel.ContextWindow)
				byokModel.Concurrency = byokConcurrency
				models := make([]provider.RuntimeModel, 0, len(diagnostic.Models))
				models = append(models, byokModel)
				for idx, model := range diagnostic.Models {
					if idx == i || !localmodels.IsLocalRuntimeModel(model.ID) {
						continue
					}
					model.IsDefault = false
					models = append(models, model)
				}
				shaped[index].Models = models
				changed = true
				continue
			}
		}
		var models []provider.RuntimeModel
		for idx, model := range diagnostic.Models {
			if !localmodels.IsByokRuntimeModel(model.ID) {
				continue
			}
			if models == nil {
				models = append([]provider.RuntimeModel(nil), diagnostic.Models...)
			}
			updated := model
			if source != nil && source.Mode != "byok" {
				updated.IsDefault = false
			}
			if source != nil && source.RuntimeModel == model.ID && source.ModelLabel != "" {
				updated.Label = source.ModelLabel
			} else if suffix, ok := strings.CutPrefix(model.ID, "localmodels-byok/"); ok && suffix != "" {
				updated.Label = suffix
			}
			updated.AllowedReasoningEffort, updated.DefaultReasoningEffort = byokReasoningEfforts(updated.AllowedReasoningEffort, updated.DefaultReasoningEffort, byokCreds, updated.ContextWindow)
			updated.Concurrency = byokConcurrency
			models[idx] = updated
		}
		if models != nil {
			shaped[index].Models = models
			changed = true
		}
	}
	if !changed {
		return diagnostics
	}
	return shaped
}

// byokReasoningEfforts chooses the default reasoning effort for a BYOK model.
// When the BYOK endpoint explicitly advertised multi-level supported efforts
// and provides at least a 64K context window, it defaults to the probed model's
// snappy default ("low"). Unprobed gateways and <64K constrained models keep
// reasoning off until explicitly selected so endpoints that reject
// reasoning_effort never fail on Turn 0.
func byokReasoningEfforts(allowed []string, defaultEffort string, byokCreds *localmodels.ByokCredentials, contextWindow int) ([]string, string) {
	if len(allowed) == 0 {
		return allowed, defaultEffort
	}
	if byokCreds != nil && len(byokCreds.SupportedEfforts) > 0 {
		effectiveCtx := byokCreds.ContextWindow
		if effectiveCtx == 0 && contextWindow > 0 {
			effectiveCtx = uint64(contextWindow)
		}
		preferred := localmodels.ByokDefaultReasoningEffort(byokCreds.SupportedEfforts, effectiveCtx)
		if preferred != "" {
			if idx := slices.IndexFunc(allowed, func(effort string) bool {
				normalized := strings.ToLower(strings.TrimSpace(effort))
				if preferred == "none" {
					return normalized == "none" || normalized == "off"
				}
				return normalized == preferred
			}); idx >= 0 {
				return allowed, allowed[idx]
			}
		}
	}
	i := slices.IndexFunc(allowed, func(effort string) bool {
		effort = strings.ToLower(strings.TrimSpace(effort))
		return effort == "none" || effort == "off"
	})
	if i >= 0 {
		return allowed, allowed[i]
	}
	return append([]string{"none"}, allowed...), "none"
}

// resolveLocalModelsStateDir picks the shared state directory for model-source
// files (model-source.json, byok.json, pi-home). When the localmodels kit is
// absent (pure-BYOK installs), LINGER_LOCALMODELS_STATE keeps the Daemon on the
// same directory as the installer instead of splitting into <state>/model-source.
func resolveLocalModelsStateDir(computer computerconfig.Config, environment map[string]string) string {
	if computer.LocalModels != nil && computer.LocalModels.StateDirectory != "" {
		return computer.LocalModels.StateDirectory
	}
	if envState := strings.TrimSpace(environment["LINGER_LOCALMODELS_STATE"]); filepath.IsAbs(envState) {
		return filepath.Clean(envState)
	}
	return filepath.Join(computer.StateDirectory, "model-source")
}

// prefixWarmupPiInstallation returns Pi's installation for PolyStrata KV prefix
// warm-up with PI_CODING_AGENT_DIR pointed at Linger's managed pi-home profile.
// Local models live in pi-home/.pi/agent/models.json even when the user's active
// model source is subscription or before runtimeChanged refreshes providerCatalog.
func prefixWarmupPiInstallation(providerCatalog *lingercontext.ProviderCatalog, localModelsStateDir string) (lingercontext.ProviderInstallation, bool) {
	if providerCatalog == nil {
		return lingercontext.ProviderInstallation{}, false
	}
	install, ok, lookupErr := providerCatalog.Lookup(context.Background(), "pi")
	if lookupErr != nil || !ok || install.ExecutablePath == "" {
		return lingercontext.ProviderInstallation{}, false
	}
	if piDir := localmodels.ManagedPiDir(localModelsStateDir); piDir != "" {
		env := maps.Clone(install.Environment)
		if env == nil {
			env = make(map[string]string, 1)
		}
		env["PI_CODING_AGENT_DIR"] = piDir
		install.Environment = env
	}
	return install, true
}

// resolveStartupLocalModelsTool reconciles the configured/bundled localmodels
// tool against any verified <toolsRoot>/active.json kit. Dev checkouts
// (LINGER_LOCALMODELS_DEV_*) and non-content-addressed paths stay pinned to the
// configured tool; verified active kits supersede older bundled baselines and
// stale/incompatible active records are retired when retireStale is true.
func resolveStartupLocalModelsTool(
	cfgTool *localmodels.Tool,
	environment map[string]string,
	retireStale bool,
) (*localmodels.ToolHandle, localmodels.EffectiveKitResolution) {
	return resolveStartupLocalModelsToolWithKeys(cfgTool, environment, retireStale, nil)
}

func logSelectedLocalModelsKit(resolution localmodels.EffectiveKitResolution) {
	var version, kitDir string
	switch {
	case resolution.Origin == localmodels.KitOriginActive && resolution.Active != nil:
		version = resolution.Active.Manifest.Version
		kitDir = resolution.Active.KitDir
	case resolution.Tool != nil:
		version = resolution.Tool.VersionFromDisk()
		if _, dir, ok := localmodels.KitDirFromTool(resolution.Tool); ok {
			kitDir = dir
		} else {
			kitDir = strings.TrimSpace(resolution.Tool.ModuleDirectory)
		}
	}
	slog.Info("localmodels.kit_selected",
		"origin", string(resolution.Origin),
		"version", version,
		"reason", resolution.Reason,
		"kit_dir", kitDir,
	)
}

func resolveStartupLocalModelsToolWithKeys(
	cfgTool *localmodels.Tool,
	environment map[string]string,
	retireStale bool,
	publicKeys map[string]ed25519.PublicKey,
) (*localmodels.ToolHandle, localmodels.EffectiveKitResolution) {
	if cfgTool == nil {
		res := localmodels.EffectiveKitResolution{
			Origin: localmodels.KitOriginBundled,
			Reason: "tool_unconfigured",
		}
		logSelectedLocalModelsKit(res)
		return localmodels.NewToolHandle(nil), res
	}
	if localmodels.IsDevLocalModelsEnvironment(environment) {
		res := localmodels.EffectiveKitResolution{
			Tool:   cfgTool,
			Origin: localmodels.KitOriginDev,
			Reason: "dev_override",
		}
		logSelectedLocalModelsKit(res)
		return localmodels.NewToolHandleWithOrigin(cfgTool, localmodels.KitOriginDev), res
	}
	toolsRoot := localmodels.KitToolsRoot(cfgTool)
	if toolsRoot == "" {
		res := localmodels.EffectiveKitResolution{
			Tool:   cfgTool,
			Origin: localmodels.KitOriginBundled,
			Reason: "non_hashed_tool_dir",
		}
		logSelectedLocalModelsKit(res)
		return localmodels.NewToolHandleWithOrigin(cfgTool, localmodels.KitOriginBundled), res
	}
	daemonVersion := ""
	if localmodels.IsValidSemver(transport.ReleaseVersion) {
		daemonVersion = transport.ReleaseVersion
	}
	lingerVersion := resolveLingerAppVersion(environment)
	resolution := localmodels.ResolveEffectiveKit(toolsRoot, cfgTool, localmodels.ResolveEffectiveKitOptions{
		VerifyKitManifestOptions: localmodels.VerifyKitManifestOptions{
			PublicKeys:    publicKeys,
			LingerVersion: lingerVersion,
			DaemonVersion: daemonVersion,
		},
		RetireStale: retireStale,
	})
	switch {
	case resolution.Origin == localmodels.KitOriginActive && resolution.Active != nil:
		slog.Info("localmodels.active_kit_selected",
			"version", resolution.Active.Manifest.Version,
			"channel", resolution.Active.Manifest.Channel,
			"sequence", resolution.Active.Manifest.Sequence,
			"kit_dir", resolution.Active.KitDir,
		)
	case resolution.RetiredStale:
		slog.Info("localmodels.active_kit_retired", "reason", resolution.Reason, "error", resolution.Err)
	case resolution.Err != nil:
		slog.Warn("localmodels.active_kit_ignored", "reason", resolution.Reason, "error", resolution.Err)
	}
	logSelectedLocalModelsKit(resolution)
	return localmodels.NewToolHandleWithOrigin(resolution.Tool, resolution.Origin), resolution
}
