import type { CallStatus, UnitStatus } from "../../services/dispatch";
import { STATUS_LABEL } from "./dispatchLogic";

// Small pieces shared by the dispatch page. Colors stay muted on purpose:
// only priority 1 uses the accent color, so urgent calls stand out.

const PRIORITY: Record<number, string> = {
  1: "bg-[var(--accent)] text-white",
  2: "bg-amber-500/15 text-amber-400 border border-amber-500/30",
  3: "bg-[var(--bg-page)] text-[var(--text-secondary)] border border-[var(--border-color)]",
};

export function PriorityBadge({ priority }: { priority: number }) {
  return (
    <span
      title={priority === 1 ? "Priority 1: urgent" : priority === 3 ? "Priority 3: routine" : "Priority 2"}
      className={`inline-flex items-center justify-center w-9 h-6 rounded text-xs font-bold shrink-0 ${PRIORITY[priority] ?? PRIORITY[3]}`}
    >
      P{priority}
    </span>
  );
}

const DOT: Record<CallStatus | UnitStatus, string> = {
  pending: "bg-[var(--accent)]",
  dispatched: "bg-amber-400",
  en_route: "bg-sky-400",
  on_scene: "bg-emerald-400",
  closed: "bg-gray-500",
  cancelled: "bg-gray-600",
  available: "bg-emerald-400",
  busy: "bg-amber-400",
  off_duty: "bg-gray-600",
};

export function StatusDot({ status }: { status: CallStatus | UnitStatus }) {
  return (
    <span className="inline-flex items-center gap-1.5 text-xs text-[var(--text-secondary)] whitespace-nowrap">
      <span className={`w-2 h-2 rounded-full ${DOT[status] ?? "bg-gray-500"}`} />
      {STATUS_LABEL[status] ?? status}
    </span>
  );
}

export const inputClass =
  "bg-[var(--bg-page)] border border-[var(--border-color)] rounded-md px-3 py-2 text-sm focus:outline-none focus:border-[var(--text-muted)]";

export const buttonClass =
  "inline-flex items-center gap-1.5 px-3 py-2 text-sm rounded-md border border-[var(--border-color)] bg-[var(--bg-surface)] hover:bg-[var(--bg-surface-hover)] disabled:opacity-50";

export const primaryButtonClass =
  "inline-flex items-center gap-1.5 px-3 py-2 text-sm rounded-md bg-[var(--accent)] text-white hover:brightness-110 disabled:opacity-50";
