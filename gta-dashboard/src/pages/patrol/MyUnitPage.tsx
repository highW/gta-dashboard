import { useCallback, useEffect, useRef, useState } from "react";
import { Car, LogIn, LogOut, MapPin, Phone, ShieldAlert, Siren, UserRound } from "lucide-react";
import { useAuth } from "../../context/AuthContext";
import {
  clearMyCall,
  fetchCalls,
  fetchMyUnit,
  fetchUnits,
  requestHelp,
  respondTo,
  setMyStatus,
  signOff,
  signOn,
} from "../../services/dispatch";
import type { DispatchCall, DispatchUnit, MyUnit } from "../../services/dispatch";
import { apiErrorMessage } from "../../services/mockData";
import { timeAgo } from "../../utils/time";
import {
  DISPOSITIONS,
  clearingClosesCall,
  label,
  officerActions,
  place,
  sortBoard,
} from "../dispatch/dispatchLogic";
import { useDispatchStream } from "../dispatch/useDispatchStream";
import type { StreamEvent } from "../dispatch/useDispatchStream";
import {
  LiveBadge,
  PriorityBadge,
  RequestBadges,
  StatusDot,
  buttonClass,
  inputClass,
  primaryButtonClass,
} from "../dispatch/ui";

// Live notices are folded into at most one reload per second (as on the
// dispatch board), so a busy server can't trip the rate limit.
const MIN_RELOAD_GAP_MS = 1000;
const FALLBACK_POLL_MS = 15_000;

/**
 * The officer's screen (the start of the in-game MDT): sign on to a unit,
 * work the call it's on, ask for backup or a supervisor, respond to calls.
 * Everything here acts on the officer's OWN unit; the server works out
 * which one from who is signed in.
 */
export default function MyUnitPage() {
  const { username } = useAuth();
  const [mine, setMine] = useState<MyUnit | null>(null);
  const [units, setUnits] = useState<DispatchUnit[] | null>(null);
  const [calls, setCalls] = useState<DispatchCall[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [closing, setClosing] = useState(false);
  const [disposition, setDisposition] = useState("");

  const lastReload = useRef(0);
  const pending = useRef<ReturnType<typeof setTimeout> | null>(null);

  const reload = useCallback(async () => {
    lastReload.current = Date.now();
    try {
      const [m, u, c] = await Promise.all([fetchMyUnit(), fetchUnits(), fetchCalls("active")]);
      setMine(m);
      setUnits(u);
      setCalls(c);
      setError(null);
    } catch (err) {
      setError(apiErrorMessage(err));
    }
  }, []);

  const scheduleReload = useCallback(() => {
    if (pending.current) return;
    const wait = Math.max(0, lastReload.current + MIN_RELOAD_GAP_MS - Date.now());
    pending.current = setTimeout(() => {
      pending.current = null;
      reload();
    }, wait);
  }, [reload]);

  // Cancel and forget (React may mount this twice in development).
  useEffect(() => () => {
    if (pending.current) clearTimeout(pending.current);
    pending.current = null;
  }, []);

  const onEvent = useCallback(
    (ev: StreamEvent) => {
      if (ev.type !== "reconnect") scheduleReload();
    },
    [scheduleReload]
  );
  const live = useDispatchStream(onEvent);

  useEffect(() => {
    if (username) scheduleReload();
  }, [scheduleReload, username]);

  useEffect(() => {
    if (live === "live") return;
    const t = setInterval(scheduleReload, FALLBACK_POLL_MS);
    return () => clearInterval(t);
  }, [live, scheduleReload]);

  // Every action answers with the officer's unit as it is now.
  const run = async (action: () => Promise<MyUnit>) => {
    setBusy(true);
    setError(null);
    try {
      setMine(await action());
      return true;
    } catch (err) {
      setError(apiErrorMessage(err));
      scheduleReload();
      return false;
    } finally {
      setBusy(false);
    }
  };

  if (!username) {
    return (
      <div className="max-w-3xl space-y-4">
        <h1 className="text-3xl font-bold">My unit</h1>
        <p className="text-[var(--text-secondary)] bg-[var(--bg-surface)] border border-[var(--border-color)] rounded-lg p-4">
          Sign in with Discord to join a unit. You're signed in with an API key, which isn't a person, so it can't be
          on a crew.
        </p>
      </div>
    );
  }

  const unit = mine?.unit ?? null;
  const call = mine?.call ?? null;
  const actions = unit ? officerActions(unit.status, call !== null, unit.crew.length) : [];
  const closesCall = call ? clearingClosesCall(call) : false;

  return (
    <div className="max-w-5xl space-y-6">
      <header className="flex flex-wrap items-center gap-3">
        <div className="mr-auto">
          <h1 className="text-3xl font-bold">My unit</h1>
          <p className="text-[var(--text-secondary)] mt-1">Sign on, work your calls, call for help.</p>
        </div>
        <LiveBadge status={live} />
      </header>

      {error && (
        <p role="alert" className="text-sm text-red-400 border border-red-500/30 bg-red-500/10 rounded-md px-3 py-2">
          {error}
        </p>
      )}
      {mine === null && !error && <p className="text-sm text-[var(--text-muted)]">Loading...</p>}

      {/* Not on a unit: pick one */}
      {mine !== null && !unit && (
        <section className="bg-[var(--bg-surface)] border border-[var(--border-color)] rounded-lg p-4 space-y-3">
          <h2 className="font-bold">Sign on to a unit</h2>
          {units?.length === 0 && (
            <p className="text-sm text-[var(--text-muted)]">No units exist yet. Dispatch creates them on the Dispatch page.</p>
          )}
          <ul className="divide-y divide-[var(--border-color)]">
            {units?.map((u) => (
              <li key={u.id} className="flex items-center gap-3 py-2.5">
                <Car size={18} strokeWidth={1.75} className="text-[var(--text-muted)] shrink-0" />
                <div className="min-w-0 flex-1">
                  <p className="font-medium">{u.callsign}</p>
                  <p className="text-xs text-[var(--text-muted)] truncate">
                    {u.crew.length ? u.crew.map((m) => m.name).join(", ") : "Nobody on board"}
                  </p>
                </div>
                <StatusDot status={u.status} />
                <button
                  disabled={busy || u.crew.length >= 4}
                  onClick={() => run(() => signOn(u.id))}
                  className={buttonClass}
                  aria-label={`Sign on to ${u.callsign}`}
                >
                  <LogIn size={14} /> {u.crew.length >= 4 ? "Full" : "Join"}
                </button>
              </li>
            ))}
          </ul>
        </section>
      )}

      {/* On a unit */}
      {unit && (
        <section className="bg-[var(--bg-surface)] border border-[var(--border-color)] rounded-lg p-4 space-y-3">
          <div className="flex flex-wrap items-center gap-3">
            <Car size={22} strokeWidth={1.75} />
            <h2 className="text-xl font-bold">{unit.callsign}</h2>
            <StatusDot status={unit.status} />
            <ul className="flex flex-wrap gap-2 ml-auto">
              {unit.crew.map((m) => (
                <li
                  key={m.userId}
                  className="inline-flex items-center gap-1 text-xs px-2 py-1 rounded-md border border-[var(--border-color)] bg-[var(--bg-page)]"
                >
                  <UserRound size={12} /> {m.name}
                  {m.role === "supervisor" && <span className="text-[var(--text-muted)]">· sup.</span>}
                </li>
              ))}
            </ul>
          </div>
          <div className="flex flex-wrap gap-2">
            {actions.includes("available") && (
              <button disabled={busy} onClick={() => run(() => setMyStatus("available"))} className={buttonClass}>
                Available
              </button>
            )}
            {actions.includes("busy") && (
              <button disabled={busy} onClick={() => run(() => setMyStatus("busy"))} className={buttonClass}>
                Busy
              </button>
            )}
            {actions.includes("sign_off") && (
              <button
                disabled={busy}
                onClick={() => run(signOff)}
                className={`${buttonClass} ml-auto`}
                aria-label={`Sign off ${unit.callsign}`}
              >
                <LogOut size={14} /> Sign off
              </button>
            )}
          </div>
        </section>
      )}

      {/* The call the unit is on */}
      {unit && call && (
        <section
          className={`bg-[var(--bg-surface)] border rounded-lg p-4 space-y-3 ${
            call.backupRequest?.urgent ? "border-[var(--accent)]" : "border-[var(--border-color)]"
          }`}
        >
          <div className="flex flex-wrap items-center gap-2">
            <PriorityBadge priority={call.priority} />
            <h2 className="text-lg font-bold">
              {label(call.nature)} <span className="text-sm font-normal text-[var(--text-muted)]">#{call.id}</span>
            </h2>
            <RequestBadges call={call} />
            <span className="ml-auto text-xs text-[var(--text-muted)]">{timeAgo(call.createdAt)}</span>
          </div>
          <p>{call.summary}</p>
          <p className="flex items-center gap-1.5 text-sm text-[var(--text-secondary)]">
            <MapPin size={14} strokeWidth={1.75} /> {place(call.location)}
          </p>
          {call.callerName && (
            <p className="flex items-center gap-1.5 text-sm text-[var(--text-secondary)]">
              <Phone size={14} strokeWidth={1.75} /> {call.callerName}
            </p>
          )}
          <div className="flex flex-wrap gap-2 text-xs">
            {call.units.map((u) => (
              <span
                key={u.id}
                className={`px-2 py-1 rounded-md border bg-[var(--bg-page)] ${
                  u.id === unit.id ? "border-[var(--text-muted)]" : "border-[var(--border-color)]"
                }`}
              >
                {u.callsign} <StatusDot status={u.status} />
                {u.crew.length > 0 && <span className="text-[var(--text-muted)]"> · {u.crew.join(", ")}</span>}
              </span>
            ))}
          </div>

          <div className="flex flex-wrap gap-2 pt-1">
            {actions.includes("en_route") && (
              <button disabled={busy} onClick={() => run(() => setMyStatus("en_route"))} className={primaryButtonClass}>
                En route
              </button>
            )}
            {actions.includes("on_scene") && (
              <button disabled={busy} onClick={() => run(() => setMyStatus("on_scene"))} className={primaryButtonClass}>
                On scene
              </button>
            )}
            <button disabled={busy || call.backupRequest !== null} onClick={() => run(() => requestHelp("backup"))} className={buttonClass}>
              Request backup
            </button>
            <button
              disabled={busy || call.backupRequest?.urgent === true}
              onClick={() => run(() => requestHelp("backup_urgent"))}
              className="inline-flex items-center gap-1.5 px-3 py-2 text-sm font-semibold rounded-md bg-[var(--accent)] text-white hover:brightness-110 disabled:opacity-50"
            >
              <Siren size={16} /> Officer needs assistance
            </button>
            <button
              disabled={busy || call.supervisorRequest !== null}
              onClick={() => run(() => requestHelp("supervisor"))}
              className={buttonClass}
            >
              <ShieldAlert size={14} /> Request supervisor
            </button>
          </div>

          <div className="flex flex-wrap items-center gap-2 border-t border-[var(--border-color)] pt-3">
            {!closing ? (
              <button
                disabled={busy}
                onClick={() => (closesCall ? setClosing(true) : run(() => clearMyCall()))}
                className={buttonClass}
              >
                {closesCall ? "Clear and close call…" : "Clear from call"}
              </button>
            ) : (
              <>
                <span className="text-sm text-[var(--text-secondary)]">You're the last unit: how did it end?</span>
                <select
                  value={disposition}
                  onChange={(e) => setDisposition(e.target.value)}
                  aria-label="How the call ended"
                  className={inputClass}
                >
                  <option value="">Choose</option>
                  {DISPOSITIONS.map((d) => (
                    <option key={d.value} value={d.value}>
                      {d.label}
                    </option>
                  ))}
                </select>
                <button
                  disabled={busy || !disposition}
                  onClick={async () => {
                    if (await run(() => clearMyCall(disposition))) {
                      setClosing(false);
                      setDisposition("");
                    }
                  }}
                  className={primaryButtonClass}
                >
                  Close call
                </button>
                <button onClick={() => setClosing(false)} className={buttonClass}>
                  Back
                </button>
              </>
            )}
          </div>
        </section>
      )}

      {/* Free to take calls: what's open */}
      {unit && !call && (
        <section className="space-y-3">
          <h2 className="font-bold">Open calls</h2>
          {unit.status !== "available" && (
            <p className="text-sm text-[var(--text-muted)]">Set your unit available to respond.</p>
          )}
          {calls?.length === 0 && <p className="text-sm text-[var(--text-muted)]">No open calls right now.</p>}
          <ul className="space-y-2">
            {calls &&
              sortBoard(calls).map((c) => (
                <li
                  key={c.id}
                  className="flex items-start gap-3 bg-[var(--bg-surface)] border border-[var(--border-color)] rounded-lg p-3"
                >
                  <PriorityBadge priority={c.priority} />
                  <div className="min-w-0 flex-1 space-y-1">
                    <p className="font-semibold">
                      {label(c.nature)} <span className="text-xs font-normal text-[var(--text-muted)]">#{c.id}</span>
                    </p>
                    <p className="text-sm text-[var(--text-secondary)] truncate">{c.summary}</p>
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="inline-flex items-center gap-1 text-xs text-[var(--text-muted)]">
                        <MapPin size={12} strokeWidth={1.75} /> {place(c.location)}
                      </span>
                      <StatusDot status={c.status} />
                      <RequestBadges call={c} />
                      {c.units.map((u) => (
                        <span key={u.id} className="text-xs px-1.5 py-0.5 rounded border border-[var(--border-color)]">
                          {u.callsign}
                        </span>
                      ))}
                    </div>
                  </div>
                  <button
                    disabled={busy || unit.status !== "available"}
                    onClick={() => run(() => respondTo(c.id))}
                    className={c.backupRequest ? primaryButtonClass : buttonClass}
                    aria-label={`Respond to call ${c.id}`}
                  >
                    Respond
                  </button>
                </li>
              ))}
          </ul>
        </section>
      )}
    </div>
  );
}
