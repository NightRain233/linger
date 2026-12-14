import { INTERACTIVE_PRIORITY } from "../../model-tasks.js";

const FREE = { kind: "free" } as const;

interface PlaceOwner {
  readonly affinity?: string;
  readonly chain?: AbortSignal;
  readonly model?: string;
  readonly priority: () => number;
}

interface Active {
  readonly kind: "active";
  readonly leaseId: symbol;
  /** Invalidating the cache during a call fences its eventual warm release. */
  owner?: PlaceOwner;
}

interface Warm {
  readonly kind: "warm";
  readonly affinity?: string | AbortSignal;
  readonly model?: string;
  readonly ownerRank: number;
  readonly until: number;
  readonly clear: () => void;
}

export interface ModelPlace {
  state: typeof FREE | Active | Warm;
}

/** One logical place per confirmed slot. A probe can temporarily occupy one
 * extra place. Only active leases contribute to occupancy and probe samples. */
export class ModelPlaces {
  readonly #places = new Set<ModelPlace>();
  readonly #active = new Map<symbol, ModelPlace>();

  get activeLeases(): ReadonlyMap<symbol, ModelPlace> {
    return this.#active;
  }

  get nextExpiry(): number {
    let earliest = Infinity;
    for (const { state } of this.#places) {
      if (state.kind === "warm") earliest = Math.min(earliest, state.until);
    }
    return earliest;
  }

  get foregroundWarmUntil(): number {
    let latest = 0;
    for (const { state } of this.#places) {
      if (state.kind === "warm" && state.ownerRank <= INTERACTIVE_PRIORITY) {
        latest = Math.max(latest, state.until);
      }
    }
    return latest;
  }

  select(
    owner: PlaceOwner,
    capacity: number,
    localityDeadlineAt: number,
    now: number,
  ): ModelPlace | undefined {
    const affinity = owner.affinity ?? owner.chain;
    const rank = owner.priority();
    let free: ModelPlace | undefined;
    let takeover: ModelPlace | undefined;
    let earliest = Infinity;
    for (const place of this.#places) {
      const { state } = place;
      if (state.kind === "free") {
        free ??= place;
      } else if (state.kind === "warm") {
        if (
          state.model === owner.model &&
          affinity !== undefined &&
          state.affinity === affinity
        )
          return place;
        if (
          (rank <= INTERACTIVE_PRIORITY ||
            rank < state.ownerRank ||
            now >= localityDeadlineAt) &&
          state.until < earliest
        ) {
          takeover = place;
          earliest = state.until;
        }
      }
    }
    if (free) return free;
    if (this.#places.size < capacity) return this.#addFree();
    return takeover;
  }

  #addFree(): ModelPlace {
    const place: ModelPlace = { state: FREE };
    this.#places.add(place);
    return place;
  }

  occupy(
    place: ModelPlace,
    leaseId: symbol,
    { affinity, chain, model, priority }: PlaceOwner,
  ): void {
    if (place.state.kind === "warm") place.state.clear();
    place.state = {
      kind: "active",
      leaseId,
      owner: { affinity, chain, model, priority },
    };
    this.#active.set(leaseId, place);
  }

  finish(leaseId: symbol, until?: number, onChainAbort?: () => void): void {
    const place = this.#active.get(leaseId);
    if (!place || place.state.kind !== "active") return;
    this.#active.delete(leaseId);
    const { owner } = place.state;
    place.state = FREE;
    if (!owner || until === undefined || owner.chain?.aborted) return;

    const clear = () => {
      owner.chain?.removeEventListener("abort", abort);
      place.state = FREE;
    };
    const abort = () => {
      clear();
      onChainAbort?.();
    };
    place.state = {
      kind: "warm",
      affinity: owner.affinity ?? owner.chain,
      model: owner.model,
      ownerRank: owner.priority(),
      until,
      clear,
    };
    owner.chain?.addEventListener("abort", abort, { once: true });
  }

  reconcile(capacity: number, now: number): void {
    for (const place of this.#places) {
      if (place.state.kind === "warm" && place.state.until <= now) {
        place.state.clear();
      }
    }
    for (const place of this.#places) {
      if (this.#places.size <= capacity) break;
      if (place.state.kind === "free") this.#places.delete(place);
    }
    if (this.#places.size > capacity) {
      const warmPlaces = [...this.#places]
        .filter(
          (place): place is ModelPlace & { state: Warm } =>
            place.state.kind === "warm",
        )
        .sort((a, b) => a.state.until - b.state.until);
      for (const place of warmPlaces) {
        if (this.#places.size <= capacity) break;
        place.state.clear();
        this.#places.delete(place);
      }
    }
    while (this.#places.size < capacity) this.#addFree();
  }

  invalidate(): void {
    for (const { state } of this.#places) {
      if (state.kind === "free") continue;
      if (state.kind === "warm") state.clear();
      else state.owner = undefined;
    }
  }
}
