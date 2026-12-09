package native

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// piMinimalSkillsMaxContextWindow and piLocalMinimalSkillsMaxContextWindow
// match MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW and
// LOCAL_MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW in
// apps/node-services/src/agent/prompt/instruction-tier.ts: models at or below
// their threshold omit Pi's full-description --skill expansion and read a
// compact inline skill index instead. Keep both pairs of constants equal.
// Note: disabling micro_prefix on the Local Computer Daemon reverts this
// local Pi skill-index cutoff to 16K for every model; Agent Service's
// server-side minimal prompt tier remains a static cross-service baseline.
const (
	piMinimalSkillsMaxContextWindow       = 32 * 1024
	piLocalMinimalSkillsMaxContextWindow  = 64 * 1024
	piLegacyMinimalSkillsMaxContextWindow = 16 * 1024
)

const (
	piSkillFrontmatterReadLimit = 16 * 1024
	piSkillHintMaxWords         = 7
	piSkillHintMaxRunes         = 56
)

func piMinimalSkillsThreshold(spec RunSpec) int {
	model := strings.TrimSpace(spec.Model)
	if model == "" || model == piDefaultModel {
		model = strings.TrimSpace(spec.DefaultModel)
	}
	if model == "localmodels-byok" || IsManagedPiModel(model) {
		return piLocalMinimalSkillsMaxContextWindow
	}
	return piMinimalSkillsMaxContextWindow
}

func usesMinimalSkillIndex(spec RunSpec) bool {
	limit := piMinimalSkillsThreshold(spec)
	if spec.DisableMicroPrefix {
		limit = piLegacyMinimalSkillsMaxContextWindow
	}
	return spec.ContextWindow > 0 && spec.ContextWindow <= limit
}

// piEffectiveSystemPrompt returns spec.SystemPrompt with the compact skill
// index appended at the end (after StaticPrefixEndMarker) for 16K-class models.
// Keeping it after the marker preserves KV prefix alignment with warmup.
func piEffectiveSystemPrompt(spec RunSpec) string {
	if !usesMinimalSkillIndex(spec) {
		return spec.SystemPrompt
	}
	index := piMinimalSkillIndex(spec.Dir)
	if index == "" {
		return spec.SystemPrompt
	}
	if strings.TrimSpace(spec.SystemPrompt) == "" {
		return index
	}
	return strings.TrimRight(spec.SystemPrompt, "\n") + "\n\n" + index
}

func piMinimalSkillIndex(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	skillsDir := filepath.Join(dir, ".agents", "skills")
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return ""
	}
	var lines []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		skillFile := filepath.Join(skillsDir, name, "SKILL.md")
		info, statErr := os.Stat(skillFile)
		if statErr != nil || info.IsDir() {
			continue
		}
		hint := piSkillHintFromMarkdown(skillFile)
		if hint != "" {
			lines = append(lines, name+": "+hint)
		} else {
			lines = append(lines, name)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	slices.Sort(lines)
	return "<skills>\nRead .agents/skills/<name>/SKILL.md when a task matches:\n" + strings.Join(lines, "\n") + "\n</skills>"
}

func piSkillHintFromMarkdown(skillFile string) string {
	file, err := os.Open(skillFile)
	if err != nil {
		return ""
	}
	defer file.Close()
	buf, err := io.ReadAll(io.LimitReader(file, piSkillFrontmatterReadLimit))
	if err != nil {
		return ""
	}
	text := strings.ReplaceAll(string(buf), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return ""
	}
	end := strings.Index(text[4:], "\n---\n")
	if end < 0 && strings.HasSuffix(text, "\n---") {
		end = len(text) - 4 - len("\n---")
	}
	if end <= 0 {
		return ""
	}
	frontmatter := text[4 : 4+end]
	if !utf8.ValidString(frontmatter) {
		return ""
	}
	var fm struct {
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal([]byte(frontmatter), &fm); err != nil {
		return ""
	}
	words := strings.Fields(fm.Description)
	if len(words) == 0 {
		return ""
	}
	if len(words) > piSkillHintMaxWords {
		words = words[:piSkillHintMaxWords]
	}
	hint := strings.Join(words, " ")
	runes := []rune(hint)
	if len(runes) > piSkillHintMaxRunes {
		hint = string(runes[:piSkillHintMaxRunes])
	}
	return strings.TrimRight(hint, " \t\r\n.,;:-–—")
}
