import type { CallStatus, DispatchCall, UnitStatus } from "../../services/dispatch";

// Pure helpers for the dispatch page: no React, no network, so they are
// unit tested (dispatchLogic.test.ts).

/**
 * The status buttons to offer for a call. Mirrors callTransitions in
 * server/dispatch.go: the server still refuses anything else, this only
 * avoids showing buttons that would fail. pending → dispatched happens by
 * assigning a unit, so it is never a button.
 */
export function nextStatuses(status: CallStatus): CallStatus[] {
  switch (status) {
    case "pending":
      return ["cancelled", "closed"];
    case "dispatched":
      return ["en_route", "on_scene", "closed", "cancelled"];
    case "en_route":
      return ["on_scene", "closed", "cancelled"];
    case "on_scene":
      return ["closed"];
    default:
      return [];
  }
}

export function isFinal(status: CallStatus): boolean {
  return status === "closed" || status === "cancelled";
}

/**
 * Board order: most urgent first (priority 1 before 3), and within a
 * priority, calls nobody is handling yet before ones already worked, then
 * oldest first so nothing waits forever at the bottom.
 */
export function sortBoard(calls: DispatchCall[]): DispatchCall[] {
  return [...calls].sort(
    (a, b) =>
      a.priority - b.priority ||
      Number(b.status === "pending") - Number(a.status === "pending") ||
      a.id - b.id
  );
}

/** Closed list: most recently finished first. */
export function sortClosed(calls: DispatchCall[]): DispatchCall[] {
  return [...calls].sort((a, b) => (b.closedAt ?? "").localeCompare(a.closedAt ?? "") || b.id - a.id);
}

/**
 * Calls that appeared since the last load, worth drawing attention to.
 * `seen` is null on the first load, when nothing counts as new.
 */
export function newCallIds(calls: DispatchCall[], seen: Set<number> | null): number[] {
  if (seen === null) return [];
  return calls.filter((c) => !seen.has(c.id)).map((c) => c.id);
}

export const NATURES: { value: string; label: string }[] = [
  { value: "call_911", label: "911 call" },
  { value: "shots_fired", label: "Shots fired" },
  { value: "robbery", label: "Robbery" },
  { value: "assault", label: "Assault" },
  { value: "pursuit", label: "Pursuit" },
  { value: "burglary", label: "Burglary" },
  { value: "vehicle_theft", label: "Vehicle theft" },
  { value: "traffic_stop", label: "Traffic stop" },
  { value: "suspicious_person", label: "Suspicious person" },
  { value: "welfare_check", label: "Welfare check" },
  { value: "other", label: "Other" },
];

export const DISPOSITIONS: { value: string; label: string }[] = [
  { value: "report_taken", label: "Report taken" },
  { value: "arrest_made", label: "Arrest made" },
  { value: "citation_issued", label: "Citation issued" },
  { value: "no_action", label: "No action needed" },
  { value: "unfounded", label: "Unfounded" },
  { value: "referred", label: "Referred" },
  { value: "other", label: "Other" },
];

/** "shots_fired" → "Shots fired"; unknown values still read sensibly. */
export function label(value: string, list: { value: string; label: string }[] = NATURES): string {
  const found = list.find((n) => n.value === value);
  if (found) return found.label;
  const words = value.replace(/_/g, " ");
  return words.charAt(0).toUpperCase() + words.slice(1);
}

export const STATUS_LABEL: Record<CallStatus | UnitStatus, string> = {
  pending: "Pending",
  dispatched: "Dispatched",
  en_route: "En route",
  on_scene: "On scene",
  closed: "Closed",
  cancelled: "Cancelled",
  available: "Available",
  busy: "Busy",
  off_duty: "Off duty",
};

/** Text for one status button: what it does, not what it is. */
export const ACTION_LABEL: Partial<Record<CallStatus, string>> = {
  en_route: "En route",
  on_scene: "On scene",
  closed: "Close",
  cancelled: "Cancel call",
};

/** Where on screen: "Dale Mabry Hwy, South Tampa", or what exists of it. */
export function place(location: DispatchCall["location"]): string {
  return [location.street, location.area].filter(Boolean).join(", ") || "Location unknown";
}

export interface ParsedSSE {
  /** The JSON payloads of complete "data:" events. */
  events: string[];
  /** An incomplete event at the end, to prepend to the next chunk. */
  rest: string;
}

/**
 * Splits text received from an event stream into events. Chunks can end in
 * the middle of an event, so the unfinished tail comes back as `rest`.
 * Comment lines (": ping"), "retry:" and other fields are skipped; several
 * data lines in one event are joined with newlines, as the spec says.
 */
export function parseSSE(buffer: string): ParsedSSE {
  const normalized = buffer.replace(/\r\n?/g, "\n");
  const blocks = normalized.split("\n\n");
  const rest = blocks.pop() ?? "";
  const events: string[] = [];
  for (const block of blocks) {
    const data = block
      .split("\n")
      .filter((line) => line.startsWith("data:"))
      .map((line) => line.slice(5).replace(/^ /, ""));
    if (data.length > 0) events.push(data.join("\n"));
  }
  return { events, rest };
}

/**
 * How long to wait before reconnecting after `attempt` failures in a row:
 * 1s, 2s, 4s... up to 30s, with some randomness so a whole room of
 * browsers doesn't reconnect at the same instant after a restart.
 */
export function reconnectDelay(attempt: number, random: () => number = Math.random): number {
  const base = Math.min(30_000, 1000 * 2 ** Math.max(0, attempt));
  return Math.round(base * (0.75 + random() * 0.5));
}
