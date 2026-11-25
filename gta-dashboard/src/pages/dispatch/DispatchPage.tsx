import { useCallback, useEffect, useRef, useState } from "react";
import { MapPin, Plus, Volume2, VolumeX, Wifi, WifiOff } from "lucide-react";
import { useAuth } from "../../context/AuthContext";
import { fetchCalls, fetchUnits } from "../../services/dispatch";
import type { BoardFilter, DispatchCall, DispatchUnit } from "../../services/dispatch";
import { apiErrorMessage } from "../../services/mockData";
import { timeAgo } from "../../utils/time";
import { DISPOSITIONS, label, newCallIds, place, sortBoard, sortClosed } from "./dispatchLogic";
import { useDispatchStream } from "./useDispatchStream";
import type { LiveStatus, StreamEvent } from "./useDispatchStream";
import CallDrawer from "./CallDrawer";
import UnitsPanel from "./UnitsPanel";
import NewCallDialog from "./NewCallDialog";
import { PriorityBadge, StatusDot, buttonClass, primaryButtonClass } from "./ui";

// Reloads triggered by live notices are spaced at least this far apart, so
// a burst of game events (a shootout) can't trip the API's rate limit.
const MIN_RELOAD_GAP_MS = 1000;
// While the live connection is down, the board still refreshes this often.
const FALLBACK_POLL_MS = 15_000;
// How long a new call stays highlighted.
const HIGHLIGHT_MS = 10_000;

/**
 * The dispatch board: open calls (most urgent first), the units, and a
 * drawer for working one call. It stays current through the live stream;
 * if that is down it polls instead, and says so in the header.
 */
export default function DispatchPage() {
  const { can } = useAuth();
  const canDispatch = can("calls.dispatch");
  const canNote = can("calls.note");

  const [filter, setFilter] = useState<BoardFilter>("active");
  const [calls, setCalls] = useState<DispatchCall[] | null>(null);
  const [units, setUnits] = useState<DispatchUnit[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [openCall, setOpenCall] = useState<number | null>(null);
  const [drawerKey, setDrawerKey] = useState(0);
  const [creating, setCreating] = useState(false);
  const [highlight, setHighlight] = useState<Set<number>>(new Set());
  const [sound, setSound] = useState(() => {
    try {
      return localStorage.getItem("dispatchSound") === "on";
    } catch {
      return false;
    }
  });

  const filterRef = useRef(filter);
  const soundRef = useRef(sound);
  const seen = useRef<Set<number> | null>(null);
  const lastReload = useRef(0);
  const openCallRef = useRef(openCall);
  const pending = useRef<ReturnType<typeof setTimeout> | null>(null);
  // What the next reload must fetch: notices only ask for what they affect.
  const wanted = useRef({ calls: false, units: false });
  const liveRef = useRef<LiveStatus>("connecting");

  useEffect(() => {
    soundRef.current = sound;
  }, [sound]);

  const reload = useCallback(async (what = { calls: true, units: true }) => {
    lastReload.current = Date.now();
    const which = filterRef.current;
    try {
      const [c, u] = await Promise.all([
        what.calls ? fetchCalls(which) : Promise.resolve(null),
        what.units ? fetchUnits() : Promise.resolve(null),
      ]);
      if (u) setUnits(u);
      setError(null);
      if (!c || filterRef.current !== which) return; // nothing new, or the tab changed meanwhile
      setCalls(c);
      if (which === "active") {
        const fresh = newCallIds(c, seen.current);
        seen.current = new Set([...(seen.current ?? []), ...c.map((x) => x.id)]);
        if (fresh.length > 0) {
          setHighlight((h) => new Set([...h, ...fresh]));
          setTimeout(
            () => setHighlight((h) => new Set([...h].filter((id) => !fresh.includes(id)))),
            HIGHLIGHT_MS
          );
          if (soundRef.current && c.some((x) => fresh.includes(x.id) && x.priority === 1)) beep();
        }
      }
    } catch (err) {
      setError(apiErrorMessage(err));
    }
  }, []);

  // At most one reload per MIN_RELOAD_GAP_MS; notices in between are folded
  // into the next one, which fetches everything any of them needed.
  const scheduleReload = useCallback(
    (what = { calls: true, units: true }) => {
      wanted.current = {
        calls: wanted.current.calls || what.calls,
        units: wanted.current.units || what.units,
      };
      if (pending.current) return;
      const wait = Math.max(0, lastReload.current + MIN_RELOAD_GAP_MS - Date.now());
      pending.current = setTimeout(() => {
        pending.current = null;
        const now = wanted.current;
        wanted.current = { calls: false, units: false };
        reload(now);
      }, wait);
    },
    [reload]
  );

  // Cancel and forget (see the same note in CallDrawer).
  useEffect(() => () => {
    if (pending.current) clearTimeout(pending.current);
    pending.current = null;
  }, []);

  const onEvent = useCallback(
    (ev: StreamEvent) => {
      switch (ev.type) {
        case "hello": // (re)connected: catch up on everything
          scheduleReload({ calls: true, units: true });
          setDrawerKey((k) => k + 1);
          return;
        case "call.created": // a new call has no units yet
          scheduleReload({ calls: true, units: false });
          return;
        case "call.updated": // status, priority, units on it, a note
          scheduleReload({ calls: true, units: true });
          if (ev.callId === openCallRef.current) setDrawerKey((k) => k + 1);
          return;
        case "unit.updated": // a unit was added, removed or set busy/off duty
          scheduleReload({ calls: false, units: true });
          return;
      }
    },
    [scheduleReload]
  );
  useEffect(() => {
    openCallRef.current = openCall;
  }, [openCall]);

  const live = useDispatchStream(onEvent);
  useEffect(() => {
    liveRef.current = live;
  }, [live]);

  useEffect(() => {
    filterRef.current = filter;
    reload();
  }, [filter, reload]);

  useEffect(() => {
    if (live === "live") return;
    const t = setInterval(() => {
      scheduleReload({ calls: true, units: true });
      setDrawerKey((k) => k + 1);
    }, FALLBACK_POLL_MS);
    return () => clearInterval(t);
  }, [live, scheduleReload]);

  // After a change made on this page. While live, the notice the change
  // causes does the refresh, so nothing extra is fetched here; without a
  // live connection, refresh now instead of at the next poll.
  const changed = useCallback(() => {
    if (liveRef.current === "live") return;
    scheduleReload({ calls: true, units: true });
  }, [scheduleReload]);

  const shown = calls ? (filter === "active" ? sortBoard(calls) : sortClosed(calls)) : null;

  return (
    <div className="max-w-7xl space-y-6">
      <header className="flex flex-wrap items-center gap-3">
        <div className="mr-auto">
          <h1 className="text-3xl font-bold">Dispatch</h1>
          <p className="text-[var(--text-secondary)] mt-1">Calls for service and the units answering them.</p>
        </div>
        <LiveBadge status={live} />
        <button
          onClick={() => {
            const next = !sound;
            setSound(next);
            try {
              localStorage.setItem("dispatchSound", next ? "on" : "off");
            } catch {
              // storage unavailable: the choice lasts for this visit only
            }
            if (next) beep(); // also unlocks audio, which browsers allow only after a click
          }}
          aria-pressed={sound}
          title={sound ? "Sound on for new priority 1 calls" : "Sound off"}
          className={buttonClass}
        >
          {sound ? <Volume2 size={16} /> : <VolumeX size={16} />}
          <span className="hidden sm:inline">{sound ? "Sound on" : "Sound off"}</span>
        </button>
        {canDispatch && (
          <button onClick={() => setCreating(true)} className={primaryButtonClass}>
            <Plus size={16} /> New call
          </button>
        )}
      </header>

      {error && (
        <p role="alert" className="text-sm text-red-400 border border-red-500/30 bg-red-500/10 rounded-md px-3 py-2">
          {error}
        </p>
      )}

      <div className="grid gap-6 lg:grid-cols-3 items-start">
        <section className="lg:col-span-2 space-y-3">
          <div role="tablist" className="inline-flex rounded-md border border-[var(--border-color)] p-0.5 bg-[var(--bg-surface)]">
            {(["active", "closed"] as BoardFilter[]).map((f) => (
              <button
                key={f}
                role="tab"
                aria-selected={filter === f}
                onClick={() => {
                  if (f === filter) return;
                  setCalls(null); // show "Loading..." instead of the other tab's calls
                  setFilter(f);
                }}
                className={`px-3 py-1.5 text-sm rounded ${
                  filter === f ? "bg-[var(--bg-page)] text-[var(--text-primary)]" : "text-[var(--text-secondary)]"
                }`}
              >
                {f === "active" ? "Active" : "Closed"}
                {filter === f && calls && <span className="ml-1.5 text-[var(--text-muted)]">{calls.length}</span>}
              </button>
            ))}
          </div>

          {shown === null && <p className="text-sm text-[var(--text-muted)]">Loading...</p>}
          {shown?.length === 0 && (
            <p className="text-sm text-[var(--text-muted)] border border-dashed border-[var(--border-color)] rounded-lg px-4 py-10 text-center">
              {filter === "active"
                ? "No open calls. 911 calls from the game appear here the moment they come in."
                : "No closed calls yet."}
            </p>
          )}
          <ul className="space-y-2">
            {shown?.map((c) => (
              <li key={c.id}>
                <CallCard call={c} isNew={highlight.has(c.id)} onOpen={() => setOpenCall(c.id)} />
              </li>
            ))}
          </ul>
        </section>

        <UnitsPanel units={units} canDispatch={canDispatch} onOpenCall={setOpenCall} onChanged={changed} />
      </div>

      {openCall !== null && (
        <CallDrawer
          key={openCall} // another call starts with fresh forms
          callId={openCall}
          units={units ?? []}
          canDispatch={canDispatch}
          canNote={canNote}
          reloadKey={drawerKey}
          onClose={() => setOpenCall(null)}
          onChanged={changed}
        />
      )}
      {creating && (
        <NewCallDialog
          onClose={() => setCreating(false)}
          onCreated={(c) => {
            setCreating(false);
            setOpenCall(c.id);
            changed();
          }}
        />
      )}
    </div>
  );
}

function CallCard({ call, isNew, onOpen }: { call: DispatchCall; isNew: boolean; onOpen: () => void }) {
  return (
    <button
      onClick={onOpen}
      className={`w-full text-left flex gap-3 items-start bg-[var(--bg-surface)] border rounded-lg p-3 hover:bg-[var(--bg-surface-hover)] transition-colors ${
        isNew ? "border-[var(--accent)] ring-1 ring-[var(--accent)]" : "border-[var(--border-color)]"
      }`}
    >
      <PriorityBadge priority={call.priority} />
      <div className="flex-1 min-w-0 space-y-1">
        <div className="flex items-baseline gap-2">
          <span className="font-semibold">{label(call.nature)}</span>
          <span className="text-xs text-[var(--text-muted)]">#{call.id}</span>
          {isNew && <span className="text-xs font-semibold text-[var(--accent)]">NEW</span>}
          <span className="ml-auto text-xs text-[var(--text-muted)] whitespace-nowrap">{timeAgo(call.createdAt)}</span>
        </div>
        <p className="text-sm text-[var(--text-secondary)] truncate">{call.summary}</p>
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
          <span className="inline-flex items-center gap-1 text-xs text-[var(--text-muted)]">
            <MapPin size={12} strokeWidth={1.75} /> {place(call.location)}
          </span>
          <StatusDot status={call.status} />
          {call.disposition && (
            <span className="text-xs text-[var(--text-muted)]">{label(call.disposition, DISPOSITIONS)}</span>
          )}
          {call.units.map((u) => (
            <span key={u.id} className="text-xs px-1.5 py-0.5 rounded border border-[var(--border-color)] bg-[var(--bg-page)]">
              {u.callsign}
            </span>
          ))}
        </div>
      </div>
    </button>
  );
}

function LiveBadge({ status }: { status: LiveStatus }) {
  const live = status === "live";
  return (
    <span
      role="status"
      title={live ? "New calls appear instantly" : "Live updates are reconnecting; the board refreshes every 15 seconds meanwhile"}
      className={`inline-flex items-center gap-1.5 text-xs px-2 py-1 rounded border ${
        live ? "border-emerald-500/30 text-emerald-400" : "border-amber-500/30 text-amber-400"
      }`}
    >
      {live ? <Wifi size={14} /> : <WifiOff size={14} />}
      {live ? "Live" : status === "connecting" ? "Connecting…" : "Reconnecting…"}
    </span>
  );
}

// Two short tones, made in the browser (no sound file to ship or load).
let audio: AudioContext | null = null;
function beep() {
  try {
    audio ??= new AudioContext();
    const now = audio.currentTime;
    for (const [start, freq] of [[0, 880], [0.18, 660]] as const) {
      const osc = audio.createOscillator();
      const gain = audio.createGain();
      osc.frequency.value = freq;
      gain.gain.setValueAtTime(0.0001, now + start);
      gain.gain.exponentialRampToValueAtTime(0.2, now + start + 0.02);
      gain.gain.exponentialRampToValueAtTime(0.0001, now + start + 0.15);
      osc.connect(gain).connect(audio.destination);
      osc.start(now + start);
      osc.stop(now + start + 0.16);
    }
  } catch {
    // no audio available: the highlight still shows
  }
}
