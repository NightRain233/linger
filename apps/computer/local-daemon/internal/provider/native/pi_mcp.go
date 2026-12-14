package native

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	piMCPConfigEnvKey = "LINGER_PI_MANAGED_MCP_CONFIG"
	piNodePathKey     = "NODE_PATH"
	// The NODE_PATH Pi would have had without the Computer tools.
	piInheritedNodePathKey = "LINGER_PI_INHERITED_NODE_PATH"
	// The Daemon executable the managed extension runs as shell-text-hook.
	piShellTextHookEnvKey = "LINGER_PI_SHELL_TEXT_HOOK"
	// The resolved non-WSL Git Bash executable on Windows passed to Pi's bash tool.
	piGitBashPathEnvKey = "LINGER_PI_GIT_BASH_PATH"
	// Canonical UI rollout flags consumed once by the managed Pi extension.
	piUIFeaturesEnvKey = "LINGER_PI_UI_FEATURES"
	// Per-text-part character budget for tool results, set only for managed
	// local models; the managed Pi extension reads it once at load.
	piToolOutputMaxCharsEnvKey = "LINGER_PI_TOOL_OUTPUT_MAX_CHARS"
	// Local-model fast-stop policy switch consumed by the managed Pi extension.
	piFastStopEnvKey = "LINGER_PI_FAST_STOP"
	// Local-model AST-verified safe send rewrite switch consumed by the managed
	// Pi extension when shell-text-hook is wired.
	piSafeSendRewriteEnvKey = "LINGER_PI_SAFE_SEND_REWRITE"
	// Local-model zero-LLM compaction switch consumed by the managed Pi
	// extension for compact local context windows (<= 64K).
	piZeroLLMCompactionEnvKey = "LINGER_PI_ZERO_LLM_COMPACTION"
)

const piConstrainedLocalMemoryMaxBytes uint64 = 16 << 30

// piHostTotalMemoryBytes is a test seam over hostTotalMemoryBytes so local
// policy tests stay deterministic across machines.
var piHostTotalMemoryBytes = hostTotalMemoryBytes

// piLocalToolOutputMaxCharsFor scales the per-text-part tool-output character
// budget for managed local models from host memory and context window size.
func piLocalToolOutputMaxCharsFor(contextWindow int, hostMemoryBytes uint64) int {
	if (hostMemoryBytes > 0 && hostMemoryBytes <= piConstrainedLocalMemoryMaxBytes) || (contextWindow > 0 && contextWindow <= 24*1024) {
		return 3000
	}
	if contextWindow <= 0 || contextWindow <= 32*1024 {
		return 4000
	}
	return min(8000, max(4000, contextWindow/6))
}

// piLocalPolicy captures the managed-extension optimizations enabled only for
// Linger-managed local models.
type piLocalPolicy struct {
	toolOutputMaxChars int
	fastStop           bool
	safeSendRewrite    bool
	zeroLLMCompaction  bool
}

func piLocalPolicyFor(spec RunSpec, guardsShellText bool) piLocalPolicy {
	if !piIsManagedLocalModel(spec) {
		return piLocalPolicy{}
	}
	return piLocalPolicy{
		toolOutputMaxChars: piLocalToolOutputMaxCharsFor(spec.ContextWindow, piHostTotalMemoryBytes()),
		fastStop:           true,
		safeSendRewrite:    guardsShellText,
		zeroLLMCompaction:  spec.ContextWindow == 0 || spec.ContextWindow <= piLocalMinimalSkillsMaxContextWindow,
	}
}

func (p piLocalPolicy) applyEnv(env map[string]string) {
	if p.toolOutputMaxChars > 0 {
		env[piToolOutputMaxCharsEnvKey] = strconv.Itoa(p.toolOutputMaxChars)
	}
	if p.fastStop {
		env[piFastStopEnvKey] = "1"
	}
	if p.safeSendRewrite {
		env[piSafeSendRewriteEnvKey] = "1"
	}
	if p.zeroLLMCompaction {
		env[piZeroLLMCompactionEnvKey] = "1"
	}
}

func (p piLocalPolicy) fingerprint() string {
	return fmt.Sprintf("max=%d;fast_stop=%t;safe_send=%t;zero_llm_compact=%t",
		p.toolOutputMaxChars, p.fastStop, p.safeSendRewrite, p.zeroLLMCompaction)
}

// piMCPWiring is the managed MCP set prepared for one Pi process. A zero
// value wires nothing.
type piMCPWiring struct {
	configPath string
}

func (w piMCPWiring) wired() bool { return w.configPath != "" }

// piPrepareMCP writes the caller's MCP bytes unchanged next to the session,
// once the managed extension that loads them is installed. Pi never falls
// back to an ambient MCP configuration.
func piPrepareMCP(raw json.RawMessage, extension, sessionDir string) (piMCPWiring, error) {
	raw = mcpNamespace(raw)
	var config struct {
		MCPServers *map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return piMCPWiring{}, fmt.Errorf("invalid managed Pi MCP configuration: %w", err)
	}
	if config.MCPServers == nil || len(*config.MCPServers) == 0 {
		return piMCPWiring{}, nil
	}
	if err := piCheckExtension(extension); err != nil {
		return piMCPWiring{}, err
	}
	path := filepath.Join(sessionDir, piMCPConfigName)
	if err := piWritePrivate(path, raw); err != nil {
		return piMCPWiring{}, fmt.Errorf("managed Pi MCP configuration could not be written: %w", err)
	}
	return piMCPWiring{configPath: path}, nil
}

// piPrepareEmptyMCP writes an empty managed MCP configuration next to the
// session so a resident Pi process loads the managed extension and can attach
// MCP servers dynamically when a Run adopts it.
func piPrepareEmptyMCP(extension, sessionDir string) (piMCPWiring, error) {
	if err := piCheckExtension(extension); err != nil {
		return piMCPWiring{}, err
	}
	path := filepath.Join(sessionDir, piMCPConfigName)
	if err := piWritePrivate(path, []byte(`{"mcpServers":{}}`)); err != nil {
		return piMCPWiring{}, fmt.Errorf("managed Pi MCP configuration could not be written: %w", err)
	}
	return piMCPWiring{configPath: path}, nil
}

// piCheckExtension checks that the managed extension is installed.
func piCheckExtension(extension string) error {
	if extension == "" || !filepath.IsAbs(extension) {
		return errors.New("the managed Pi MCP extension is not installed; repair the Computer installation")
	}
	info, err := os.Stat(extension)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("the managed Pi MCP extension is unavailable; repair the Computer installation")
	}
	return nil
}

// piExtensionNodePath puts the Computer tools' node_modules on Pi's module
// search path. Pi loads every extension through jiti, which its bare npm
// bundle does not carry: a Pi unpacked without its dependencies, as the
// managed runtime harness installs it, cannot load the extension otherwise.
// The tools ship jiti beside the extension. CommonJS reads NODE_PATH only
// after a package's own node_modules, so a Pi with its own jiti keeps it.
// Node reads NODE_PATH once, at startup, so the extension puts back the
// inherited value for the commands Pi starts (piInheritedNodePathKey).
func piExtensionNodePath(env map[string]string, extension string) {
	modules := filepath.Join(filepath.Dir(filepath.Dir(extension)), "node_modules")
	key := piNodePathKey
	if _, ok := env[key]; !ok {
		for existing := range env {
			if strings.EqualFold(existing, piNodePathKey) {
				key = existing
			}
		}
	}
	current := env[key]
	if current != "" {
		modules += string(filepath.ListSeparator) + current
	}
	env[key] = modules
	env[piInheritedNodePathKey] = current
}

func (w piMCPWiring) remove() {
	if w.configPath != "" {
		_ = os.Remove(w.configPath)
	}
}
