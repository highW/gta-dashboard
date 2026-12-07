import { useState } from "react";
import { Plus, Trash2 } from "lucide-react";
import { createUnit, deleteUnit, setUnitStatus } from "../../services/dispatch";
import type { DispatchUnit } from "../../services/dispatch";
import { apiErrorMessage } from "../../services/mockData";
import { StatusDot, buttonClass, inputClass } from "./ui";

/**
 * Every unit and what it is doing. A unit on a call links to the call; its
 * status follows the call, so only units off a call can be set by hand
 * (available, busy, off duty) or removed.
 */
export default function UnitsPanel({
  units,
  canDispatch,
  onOpenCall,
  onChanged,
}: {
  units: DispatchUnit[] | null;
  canDispatch: boolean;
  onOpenCall: (id: number) => void;
  /** Tells the page to refresh after a change made here. */
  onChanged: () => void;
}) {
  const [callsign, setCallsign] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const run = async (action: () => Promise<unknown>) => {
    setBusy(true);
    setError(null);
    try {
      await action();
      return true;
    } catch (err) {
      setError(apiErrorMessage(err));
      return false;
    } finally {
      setBusy(false);
      onChanged();
    }
  };

  const free = units?.filter((u) => u.status === "available").length ?? 0;

  return (
    <section className="bg-[var(--bg-surface)] border border-[var(--border-color)] rounded-lg p-4 space-y-3">
      <h2 className="font-bold">
        Units
        {units && (
          <span className="ml-2 text-sm font-normal text-[var(--text-muted)]">
            {free} of {units.length} available
          </span>
        )}
      </h2>

      {error && <p role="alert" className="text-sm text-red-400">{error}</p>}

      {canDispatch && (
        <form
          className="flex gap-2"
          onSubmit={async (e) => {
            e.preventDefault();
            if (callsign.trim() && (await run(() => createUnit(callsign.trim())))) setCallsign("");
          }}
        >
          <input
            value={callsign}
            onChange={(e) => setCallsign(e.target.value.toUpperCase())}
            maxLength={32}
            placeholder="Callsign, e.g. 1-ADAM-12"
            aria-label="New unit callsign"
            className={`${inputClass} flex-1 min-w-0`}
          />
          <button disabled={busy || !callsign.trim()} className={buttonClass} aria-label="Add unit">
            <Plus size={14} /> Add
          </button>
        </form>
      )}

      {units === null && <p className="text-sm text-[var(--text-muted)]">Loading...</p>}
      {units?.length === 0 && (
        <p className="text-sm text-[var(--text-muted)]">
          No units yet.{canDispatch ? " Add one above to start dispatching." : ""}
        </p>
      )}

      <ul className="divide-y divide-[var(--border-color)]">
        {units?.map((u) => (
          <li key={u.id} className="flex items-center gap-2 py-2">
            <span className="w-28 min-w-0">
              <span className="block font-medium text-sm truncate" title={u.callsign}>
                {u.callsign}
              </span>
              <span className="block text-xs text-[var(--text-muted)] truncate" title={u.crew.map((m) => m.name).join(", ")}>
                {u.crew.length ? u.crew.map((m) => m.name).join(", ") : "No crew"}
              </span>
            </span>
            {u.currentCallId !== null ? (
              <>
                <StatusDot status={u.status} />
                <button
                  onClick={() => onOpenCall(u.currentCallId!)}
                  className="ml-auto text-xs text-[var(--text-secondary)] underline-offset-2 hover:underline"
                >
                  Call #{u.currentCallId}
                </button>
              </>
            ) : canDispatch ? (
              <>
                <select
                  value={u.status}
                  disabled={busy}
                  onChange={(e) =>
                    run(() => setUnitStatus(u.id, e.target.value as "available" | "busy" | "off_duty"))
                  }
                  aria-label={`Status of ${u.callsign}`}
                  className={`${inputClass} py-1 text-xs`}
                >
                  <option value="available">Available</option>
                  <option value="busy">Busy</option>
                  <option value="off_duty">Off duty</option>
                </select>
                <button
                  onClick={() => {
                    if (window.confirm(`Remove unit ${u.callsign}?`)) run(() => deleteUnit(u.id));
                  }}
                  disabled={busy}
                  aria-label={`Remove ${u.callsign}`}
                  className="ml-auto p-1 rounded text-[var(--text-muted)] hover:text-red-400 hover:bg-[var(--bg-surface-hover)]"
                >
                  <Trash2 size={14} />
                </button>
              </>
            ) : (
              <StatusDot status={u.status} />
            )}
          </li>
        ))}
      </ul>
    </section>
  );
}
