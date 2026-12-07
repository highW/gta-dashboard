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

export type OfficerAction =
  | "available"
  | "busy"
  | "en_route"
  | "on_scene"
  | "clear"
  | "backup"
  | "backup_urgent"
  | "supervisor"
  | "sign_off";

/**
 * The buttons an officer gets for their own unit. Mirrors server/crew.go:
 * off a call, available / busy and signing off; on a call, moving forward
 * only (en route, then on scene), clearing, and the requests. Signing off
 * mid-call is only offered when someone else stays on the unit.
 */
export function officerActions(unitStatus: UnitStatus, onCall: boolean, crewSize: number): OfficerAction[] {
  if (!onCall) {
    const out: OfficerAction[] = [];
    if (unitStatus !== "available") out.push("available");
    if (unitStatus !== "busy") out.push("busy");
    out.push("sign_off");
    return out;
  }
  const out: OfficerAction[] = [];
  if (unitStatus === "dispatched") out.push("en_route", "on_scene");
  if (unitStatus === "en_route") out.push("on_scene");
  out.push("backup", "backup_urgent", "supervisor", "clear");
  if (crewSize > 1) out.push("sign_off");
  return out;
}

/** Clearing is final for the call when this is the only unit on it. */
export function clearingClosesCall(call: DispatchCall): boolean {
  return call.units.length <= 1;
}

/** Text for a request badge, most serious first; null when none is open. */
export function requestBadges(call: DispatchCall): { text: string; urgent: boolean }[] {
  const out: { text: string; urgent: boolean }[] = [];
  if (call.backupRequest) {
    out.push(
      call.backupRequest.urgent
        ? { text: "OFFICER NEEDS ASSISTANCE", urgent: true }
        : { text: "Backup requested", urgent: false }
    );
  }
  if (call.supervisorRequest) out.push({ text: "Supervisor requested", urgent: false });
  return out;
}

// ---------------------------------------------------------------------
// The dispatch map
// ---------------------------------------------------------------------

/**
 * The part of the game world the map shows, in game coordinates (x east,
 * y north). Fitted to the simulator's city; for a real game server, set
 * these to the area your server plays in.
 */
export const MAP_BOUNDS = { minX: -2000, maxX: 2000, minY: -1800, maxY: 1900 };
export const MAP_WIDTH = MAP_BOUNDS.maxX - MAP_BOUNDS.minX;
export const MAP_HEIGHT = MAP_BOUNDS.maxY - MAP_BOUNDS.minY;

/**
 * Game coordinates → map (SVG) coordinates: x grows right, and y is
 * flipped, because north is up on a map but SVG counts down. A point
 * outside the bounds is pulled to the edge and marked, so a call is never
 * lost off the map.
 */
export function toMap(x: number, y: number): { mx: number; my: number; outside: boolean } {
  const cx = Math.min(MAP_BOUNDS.maxX, Math.max(MAP_BOUNDS.minX, x));
  const cy = Math.min(MAP_BOUNDS.maxY, Math.max(MAP_BOUNDS.minY, y));
  return { mx: cx - MAP_BOUNDS.minX, my: MAP_BOUNDS.maxY - cy, outside: cx !== x || cy !== y };
}

/** Calls that can be placed: those with all three coordinates. */
export function hasPosition(call: DispatchCall): boolean {
  const { x, y } = call.location;
  return typeof x === "number" && typeof y === "number" && Number.isFinite(x) && Number.isFinite(y);
}
