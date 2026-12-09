/**
 * Prompt sizing tier for the Runtime's placed model context window:
 * - "minimal": up to 32K tokens (or up to 64K tokens for managed local / BYOK
 *   models), preserving identity, delivery, core teamhub signatures, and strict rules
 * - "compact": up to 128K tokens, condensing prose while keeping detail
 * - "full": above 128K tokens or unknown context window
 */
export type InstructionTier = "full" | "compact" | "minimal";

// Must stay equal to piMinimalSkillsMaxContextWindow and
// piLocalMinimalSkillsMaxContextWindow in
// apps/computer/local-daemon/internal/provider/native/pi_skills.go so the
// minimal prompt tier and minimal Pi skill index switch at the same windows.
export const MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW = 32 * 1024;
export const LOCAL_MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW = 64 * 1024;
export const COMPACT_INSTRUCTIONS_MAX_CONTEXT_WINDOW = 128 * 1024;

export interface InstructionTierOptions {
  readonly modelId?: string | undefined;
}

/**
 * Reports whether modelId identifies a Daemon-managed local model or BYOK
 * model (`localmodels/<id>`, `localmodels-library/<id>`, `localmodels-llm/<id>`,
 * `localmodels-lib-<slug>/<id>`, `localmodels-byok`, `localmodels-byok/<id>`,
 * `localmodels-byok-<slug>/<id>`). Kept aligned with IsManagedPiModel in
 * apps/computer/local-daemon/internal/provider/native/pi_catalog.go.
 */
export function isManagedLocalOrByokModelId(
  modelId: string | undefined,
): boolean {
  const trimmed = modelId?.trim();
  if (!trimmed) return false;
  if (trimmed === "localmodels-byok") return true;
  const slash = trimmed.indexOf("/");
  if (slash <= 0 || slash === trimmed.length - 1) return false;
  const provider = trimmed.slice(0, slash);
  const rest = trimmed.slice(slash + 1).trim();
  if (!rest) return false;
  return (
    provider === "localmodels" ||
    provider === "localmodels-library" ||
    provider === "localmodels-llm" ||
    provider.startsWith("localmodels-lib-") ||
    provider === "localmodels-byok" ||
    provider.startsWith("localmodels-byok-")
  );
}

export function instructionTierForContextWindow(
  contextWindow: number | undefined,
  options?: InstructionTierOptions,
): InstructionTier {
  if (contextWindow === undefined) return "full";
  const minimalLimit = isManagedLocalOrByokModelId(options?.modelId)
    ? LOCAL_MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW
    : MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW;
  if (contextWindow <= minimalLimit) {
    return "minimal";
  }
  if (contextWindow <= COMPACT_INSTRUCTIONS_MAX_CONTEXT_WINDOW) {
    return "compact";
  }
  return "full";
}
