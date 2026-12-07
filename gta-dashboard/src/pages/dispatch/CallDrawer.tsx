import { useCallback, useEffect, useRef, useState } from "react";
import { MapPin, Phone, Send, X } from "lucide-react";
import {
  addNote,
  assignUnit,
  changeCall,
  clearRequest,
  fetchCall,
  removeUnit,
} from "../../services/dispatch";
import type { CallDetail, CallStatus, DispatchCall, DispatchUnit } from "../../services/dispatch";
import { apiErrorMessage } from "../../services/mockData";
import { timeAgo } from "../../utils/time";
import {
  ACTION_LABEL,
  DISPOSITIONS,
  STATUS_LABEL,
  isFinal,
  label,
  nextStatuses,
  place,
} from "./dispatchLogic";
import { PriorityBadge, RequestBadges, StatusDot, buttonClass, inputClass, primaryButtonClass } from "./ui";

// Reloads of the drawer are spaced at least this far apart: an action and
// the live notice it causes arrive together and need only one reload.
const MIN_LOAD_GAP_MS = 800;

/**
 * One call: details, units, status buttons, notes and the timeline.
 * reloadKey changes whenever the live stream says this call (or the units)
 * changed, so two dispatchers looking at the same call see each other's
 * work. Every change sends the call's version; if someone else got there
 * first the server answers 409 and the drawer shows their version.
 */
export default function CallDrawer({
  callId,
  units,
  canDispatch,
  canNote,
  reloadKey,
  onClose,
  onChanged,
}: {
  callId: number;
  units: DispatchUnit[];
  canDispatch: boolean;
  canNote: boolean;
  reloadKey: number;
  onClose: () => void;
  /** Tells the page to refresh the board after a change made here. */
  onChanged: () => void;
}) {
  const [call, setCall] = useState<CallDetail | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [unitToAssign, setUnitToAssign] = useState("");
  const [disposition, setDisposition] = useState("");
  const [closing, setClosing] = useState(false);
  const [note, setNote] = useState("");

  const lastLoad = useRef(0);
  const pendingLoad = useRef<ReturnType<typeof setTimeout> | null>(null);

  const load = useCallback(() => {
    lastLoad.current = Date.now();
    fetchCall(callId)
      .then((c) => {
        setCall(c);
        setError((e) => (e === "Couldn't load this call." ? null : e));
      })
      // Don't hide a more useful message (why a change was refused) behind
      // this one.
      .catch(() => setError((e) => e ?? "Couldn't load this call."));
  }, [callId]);

  // At most one reload per MIN_LOAD_GAP_MS; requests in between are folded
  // into one that runs at the end of the gap, so the last change is never
  // missed.
  const requestLoad = useCallback(() => {
    if (pendingLoad.current) return;
    const wait = Math.max(0, lastLoad.current + MIN_LOAD_GAP_MS - Date.now());
    pendingLoad.current = setTimeout(() => {
      pendingLoad.current = null;
      load();
    }, wait);
  }, [load]);

  useEffect(requestLoad, [requestLoad, reloadKey]);
  // Forget the timer too, not only cancel it: React may mount this again
  // (development mode does it on purpose), and a remembered dead timer
  // would make requestLoad think a load is already on its way.
  useEffect(() => () => {
    if (pendingLoad.current) clearTimeout(pendingLoad.current);
    pendingLoad.current = null;
  }, []);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  // Runs one change. The server answers most changes with the updated call,
  // which shows at once; the timeline follows with the next (throttled)
  // reload. On any outcome the drawer reloads, so it shows the truth.
  const run = async (action: () => Promise<DispatchCall | void>) => {
    setBusy(true);
    setError(null);
    try {
      const updated = await action();
      if (updated && typeof updated === "object" && updated.id === callId) {
        setCall((prev) => (prev ? { ...prev, ...updated, log: prev.log } : prev));
      }
      onChanged();
      return true;
    } catch (err) {
      setError(apiErrorMessage(err));
      return false;
    } finally {
      setBusy(false);
      requestLoad();
    }
  };

  const final = call ? isFinal(call.status) : true;
  const available = units.filter((u) => u.status === "available");
  const moves = call ? nextStatuses(call.status).filter((s) => s !== "closed") : [];
  const canClose = call ? nextStatuses(call.status).includes("closed") : false;

  return (
    <div className="fixed inset-0 z-40 flex justify-end" role="dialog" aria-modal="true" aria-label={`Call ${callId}`}>
      <button aria-hidden="true" tabIndex={-1} onClick={onClose} className="absolute inset-0 bg-black/50" />
      <aside className="relative w-full max-w-md h-full overflow-y-auto bg-[var(--bg-surface)] border-l border-[var(--border-color)] p-5 space-y-5">
        <div className="flex items-start justify-between gap-3">
          <div className="flex items-center gap-2 min-w-0">
            {call && <PriorityBadge priority={call.priority} />}
            <h2 className="text-lg font-bold truncate">
              {call ? label(call.nature) : "Call"}
              <span className="ml-2 text-sm font-normal text-[var(--text-muted)]">#{callId}</span>
            </h2>
          </div>
          <button onClick={onClose} aria-label="Hide call details" title="Hide (Esc)" className="p-1 rounded hover:bg-[var(--bg-surface-hover)]">
            <X size={18} />
          </button>
        </div>

        {error && (
          <p role="alert" className="text-sm text-red-400 border border-red-500/30 bg-red-500/10 rounded-md px-3 py-2">
            {error}
          </p>
        )}
        {!call && !error && <p className="text-sm text-[var(--text-muted)]">Loading...</p>}

        {call && (
          <>
            <section className="space-y-2">
              <div className="flex items-center gap-3">
                <StatusDot status={call.status} />
                {call.disposition && (
                  <span className="text-xs text-[var(--text-muted)]">{label(call.disposition, DISPOSITIONS)}</span>
                )}
                <span className="text-xs text-[var(--text-muted)] ml-auto">
                  {call.source === "game" ? "From the game" : "Opened by dispatch"} · {timeAgo(call.createdAt)}
                </span>
              </div>
              <p className="text-[var(--text-primary)]">{call.summary}</p>
              <p className="flex items-center gap-1.5 text-sm text-[var(--text-secondary)]">
                <MapPin size={14} strokeWidth={1.75} /> {place(call.location)}
              </p>
              {call.callerName && (
                <p className="flex items-center gap-1.5 text-sm text-[var(--text-secondary)]">
                  <Phone size={14} strokeWidth={1.75} /> {call.callerName}
                </p>
              )}
            </section>

            {/* Requests from officers on the call */}
            {(call.backupRequest || call.supervisorRequest) && (
              <section className="space-y-2 border border-[var(--accent)]/40 rounded-md p-3">
                <div className="flex flex-wrap gap-2">
                  <RequestBadges call={call} />
                </div>
                {call.backupRequest && (
                  <RequestRow
                    text={`Backup asked by ${call.backupRequest.by} · ${timeAgo(call.backupRequest.at)}. Answered when another unit joins.`}
                    canHandle={canDispatch}
                    busy={busy}
                    onHandled={() => run(() => clearRequest(call.id, "backup"))}
                  />
                )}
                {call.supervisorRequest && (
                  <RequestRow
                    text={`Supervisor asked by ${call.supervisorRequest.by} · ${timeAgo(call.supervisorRequest.at)}. Answered when a unit with a supervisor joins.`}
                    canHandle={canDispatch}
                    busy={busy}
                    onHandled={() => run(() => clearRequest(call.id, "supervisor"))}
                  />
                )}
              </section>
            )}

            {/* Units */}
            <section className="space-y-2">
              <h3 className="text-xs uppercase tracking-wide text-[var(--text-muted)]">Units</h3>
              {call.units.length === 0 && (
                <p className="text-sm text-[var(--text-muted)]">{final ? "None." : "No unit assigned yet."}</p>
              )}
              <ul className="flex flex-wrap gap-2">
                {call.units.map((u) => (
                  <li
                    key={u.id}
                    className="inline-flex items-center gap-2 pl-2.5 pr-1 py-1 rounded-md border border-[var(--border-color)] bg-[var(--bg-page)] text-sm"
                  >
                    <span className="font-medium">{u.callsign}</span>
                    <StatusDot status={u.status} />
                    {u.crew.length > 0 && (
                      <span className="text-xs text-[var(--text-muted)] max-w-[10rem] truncate" title={u.crew.join(", ")}>
                        {u.crew.join(", ")}
                      </span>
                    )}
                    {canDispatch && !final && (
                      <button
                        onClick={() => run(() => removeUnit(call.id, u.id))}
                        disabled={busy}
                        aria-label={`Take ${u.callsign} off this call`}
                        className="p-0.5 rounded hover:bg-[var(--bg-surface-hover)] disabled:opacity-50"
                      >
                        <X size={14} />
                      </button>
                    )}
                  </li>
                ))}
              </ul>
              {canDispatch && !final && (
                <div className="flex gap-2">
                  <select
                    value={unitToAssign}
                    onChange={(e) => setUnitToAssign(e.target.value)}
                    aria-label="Unit to assign"
                    className={`${inputClass} flex-1`}
                  >
                    <option value="">
                      {available.length ? "Choose an available unit" : "No unit is available"}
                    </option>
                    {available.map((u) => (
                      <option key={u.id} value={u.id}>
                        {u.callsign}
                      </option>
                    ))}
                  </select>
                  <button
                    disabled={busy || !unitToAssign}
                    onClick={async () => {
                      if (await run(() => assignUnit(call.id, Number(unitToAssign)))) setUnitToAssign("");
                    }}
                    className={primaryButtonClass}
                  >
                    Assign
                  </button>
                </div>
              )}
            </section>

            {/* Status and priority */}
            {canDispatch && !final && (
              <section className="space-y-3">
                <h3 className="text-xs uppercase tracking-wide text-[var(--text-muted)]">Status</h3>
                <div className="flex flex-wrap gap-2">
                  {moves.map((s: CallStatus) => (
                    <button
                      key={s}
                      disabled={busy}
                      onClick={() => run(() => changeCall(call.id, { version: call.version, status: s }))}
                      className={buttonClass}
                    >
                      {ACTION_LABEL[s] ?? STATUS_LABEL[s]}
                    </button>
                  ))}
                  {canClose && !closing && (
                    <button disabled={busy} onClick={() => setClosing(true)} className={buttonClass}>
                      Close…
                    </button>
                  )}
                </div>
                {call.status === "pending" && (
                  <p className="text-xs text-[var(--text-muted)]">Assign a unit to dispatch this call.</p>
                )}
                {closing && (
                  <div className="flex flex-wrap gap-2 items-center">
                    <select
                      value={disposition}
                      onChange={(e) => setDisposition(e.target.value)}
                      aria-label="How the call ended"
                      className={`${inputClass} flex-1`}
                    >
                      <option value="">How did it end?</option>
                      {DISPOSITIONS.map((d) => (
                        <option key={d.value} value={d.value}>
                          {d.label}
                        </option>
                      ))}
                    </select>
                    <button
                      disabled={busy || !disposition}
                      onClick={async () => {
                        if (await run(() => changeCall(call.id, { version: call.version, status: "closed", disposition }))) {
                          setClosing(false);
                        }
                      }}
                      className={primaryButtonClass}
                    >
                      Close call
                    </button>
                    <button onClick={() => setClosing(false)} className={buttonClass}>
                      Back
                    </button>
                  </div>
                )}
                <label className="flex items-center gap-2 text-sm text-[var(--text-secondary)]">
                  Priority
                  <select
                    value={call.priority}
                    disabled={busy}
                    onChange={(e) =>
                      run(() => changeCall(call.id, { version: call.version, priority: Number(e.target.value) }))
                    }
                    className={inputClass}
                  >
                    <option value={1}>1 · urgent</option>
                    <option value={2}>2</option>
                    <option value={3}>3 · routine</option>
                  </select>
                </label>
              </section>
            )}

            {/* Notes */}
            {canNote && (
              <form
                className="flex gap-2"
                onSubmit={async (e) => {
                  e.preventDefault();
                  if (note.trim() && (await run(() => addNote(call.id, note.trim())))) setNote("");
                }}
              >
                <input
                  value={note}
                  onChange={(e) => setNote(e.target.value)}
                  maxLength={500}
                  placeholder="Add a note"
                  aria-label="Note"
                  className={`${inputClass} flex-1`}
                />
                <button disabled={busy || !note.trim()} aria-label="Add note" className={buttonClass}>
                  <Send size={14} />
                </button>
              </form>
            )}

            {/* Timeline */}
            <section className="space-y-2">
              <h3 className="text-xs uppercase tracking-wide text-[var(--text-muted)]">Timeline</h3>
              <ol className="space-y-2 border-l border-[var(--border-color)] pl-4">
                {call.log.map((e) => (
                  <li key={e.id} className="text-sm">
                    <p className={e.action === "note" ? "text-[var(--text-primary)]" : "text-[var(--text-secondary)]"}>
                      {e.detail}
                    </p>
                    <p className="text-xs text-[var(--text-muted)]">
                      {e.actor} · {new Date(e.at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })}
                    </p>
                  </li>
                ))}
              </ol>
            </section>
          </>
        )}
      </aside>
    </div>
  );
}

function RequestRow({
  text,
  canHandle,
  busy,
  onHandled,
}: {
  text: string;
  canHandle: boolean;
  busy: boolean;
  onHandled: () => void;
}) {
  return (
    <div className="flex items-start gap-2 text-sm text-[var(--text-secondary)]">
      <p className="flex-1">{text}</p>
      {canHandle && (
        <button disabled={busy} onClick={onHandled} className={`${buttonClass} py-1 text-xs`}>
          Mark handled
        </button>
      )}
    </div>
  );
}
