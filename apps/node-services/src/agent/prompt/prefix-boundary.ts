/**
 * Internal insertion slot placed at the start of the cacheable static prefix
 * where the Local Computer Daemon injects shared host guides and skills before
 * role-specific static instructions, so Meta and AlterEgo share one leading
 * static prefix. The Daemon consumes and removes this marker before the prompt
 * reaches the model.
 */
export const STATIC_PREFIX_SHARED_SLOT_MARKER =
  "<!-- LINGER_SHARED_STATIC_PREFIX_SLOT -->";

/**
 * Internal insertion slot placed between the cacheable static prefix and the
 * volatile per-Agent / per-Room / per-Task context sections. The Local
 * Computer Daemon resolver consumes and removes this marker while inserting
 * host guides before the dynamic tail, so it never reaches the model.
 */
export const STATIC_PREFIX_END_MARKER = "<!-- LINGER_STATIC_PREFIX_END -->";

export interface SplitInstructions {
  readonly static?: string;
  readonly dynamic?: string;
}

/**
 * Removes every occurrence of {@link STATIC_PREFIX_SHARED_SLOT_MARKER} and
 * collapses the `\n\n` separator left solely by the marker without altering
 * any other whitespace or newlines.
 */
export function stripStaticPrefixSharedSlotMarker(text: string): string {
  if (!text.includes(STATIC_PREFIX_SHARED_SLOT_MARKER)) return text;
  let result = text;
  for (;;) {
    const index = result.indexOf(STATIC_PREFIX_SHARED_SLOT_MARKER);
    if (index === -1) return result;
    const before = result.slice(0, index);
    const after = result.slice(index + STATIC_PREFIX_SHARED_SLOT_MARKER.length);
    if (
      (before === "" || before.endsWith("\n\n")) &&
      after.startsWith("\n\n")
    ) {
      result = before + after.slice(2);
    } else if (before.endsWith("\n\n") && after === "") {
      result = before.slice(0, -2);
    } else {
      result = before + after;
    }
  }
}
