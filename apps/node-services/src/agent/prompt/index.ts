export {
  DEFAULT_INBOX_PROMPT_TEMPLATE,
  renderDirectInboxChange,
  renderDirectMessagePreviews,
  renderInboxNotificationPrompt,
  renderInboxUpdateSection,
  renderTeamProtocolReminder,
} from "./inbox-notification.js";
export type { InboxNotificationPromptVariables } from "./inbox-notification.js";
export {
  STATIC_PREFIX_END_MARKER,
  STATIC_PREFIX_SHARED_SLOT_MARKER,
  stripStaticPrefixSharedSlotMarker,
} from "./prefix-boundary.js";
export type { SplitInstructions } from "./prefix-boundary.js";
export {
  isWindowsShellDialect,
  shellDialectFromPlatform,
  type ShellDialect,
} from "./environment-knowledge.js";
export {
  COMPACT_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
  LOCAL_MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
  MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW,
  instructionTierForContextWindow,
  isManagedLocalOrByokModelId,
} from "./instruction-tier.js";
export type {
  InstructionTier,
  InstructionTierOptions,
} from "./instruction-tier.js";
export { renderStaticPrefixBundle } from "./static-prefixes.js";
export type {
  RenderStaticPrefixBundleOptions,
  StaticPrefixBundle,
  StaticPrefixVariants,
} from "./static-prefixes.js";
