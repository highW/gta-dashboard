import { useEffect, useState } from "react";
import { X } from "lucide-react";
import { createCall } from "../../services/dispatch";
import type { DispatchCall } from "../../services/dispatch";
import { apiErrorMessage } from "../../services/mockData";
import { NATURES } from "./dispatchLogic";
import { buttonClass, inputClass, primaryButtonClass } from "./ui";

/** A call that didn't come from the game: radio traffic, a walk-in, a traffic stop. */
export default function NewCallDialog({
  onClose,
  onCreated,
}: {
  onClose: () => void;
  onCreated: (call: DispatchCall) => void;
}) {
  const [nature, setNature] = useState("traffic_stop");
  const [priority, setPriority] = useState(0); // 0 = the server's default for the nature
  const [summary, setSummary] = useState("");
  const [callerName, setCallerName] = useState("");
  const [street, setStreet] = useState("");
  const [area, setArea] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  // While the call is being saved the dialog can't be dismissed: the call
  // would still be created, and then pop up after the dialog was gone.
  const close = () => {
    if (!busy) onClose();
  };
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => e.key === "Escape" && !busy && onClose();
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose, busy]);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      const call = await createCall({
        nature,
        summary: summary.trim(),
        priority: priority || undefined,
        callerName: callerName.trim() || undefined,
        location: street.trim() || area.trim() ? { street: street.trim(), area: area.trim() } : undefined,
      });
      onCreated(call);
    } catch (err) {
      setError(apiErrorMessage(err));
      setBusy(false);
    }
  };

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center p-4" role="dialog" aria-modal="true" aria-label="New call">
      <button aria-hidden="true" tabIndex={-1} onClick={close} className="absolute inset-0 bg-black/50" />
      <form
        onSubmit={submit}
        className="relative w-full max-w-md bg-[var(--bg-surface)] border border-[var(--border-color)] rounded-lg p-5 space-y-4"
      >
        <div className="flex items-center justify-between">
          <h2 className="text-lg font-bold">New call</h2>
          <button type="button" onClick={close} disabled={busy} aria-label="Close" className="p-1 rounded hover:bg-[var(--bg-surface-hover)] disabled:opacity-50">
            <X size={18} />
          </button>
        </div>

        {error && <p role="alert" className="text-sm text-red-400">{error}</p>}

        <div className="grid grid-cols-2 gap-3">
          <label className="space-y-1 text-sm">
            <span className="text-[var(--text-secondary)]">Type</span>
            <select value={nature} onChange={(e) => setNature(e.target.value)} className={`${inputClass} w-full`}>
              {NATURES.map((n) => (
                <option key={n.value} value={n.value}>
                  {n.label}
                </option>
              ))}
            </select>
          </label>
          <label className="space-y-1 text-sm">
            <span className="text-[var(--text-secondary)]">Priority</span>
            <select value={priority} onChange={(e) => setPriority(Number(e.target.value))} className={`${inputClass} w-full`}>
              <option value={0}>Default for the type</option>
              <option value={1}>1 · urgent</option>
              <option value={2}>2</option>
              <option value={3}>3 · routine</option>
            </select>
          </label>
        </div>

        <label className="block space-y-1 text-sm">
          <span className="text-[var(--text-secondary)]">What's happening</span>
          <textarea
            value={summary}
            onChange={(e) => setSummary(e.target.value)}
            maxLength={500}
            rows={3}
            required
            className={`${inputClass} w-full resize-none`}
          />
        </label>

        <div className="grid grid-cols-2 gap-3">
          <label className="space-y-1 text-sm">
            <span className="text-[var(--text-secondary)]">Street</span>
            <input value={street} onChange={(e) => setStreet(e.target.value)} maxLength={100} className={`${inputClass} w-full`} />
          </label>
          <label className="space-y-1 text-sm">
            <span className="text-[var(--text-secondary)]">Area</span>
            <input value={area} onChange={(e) => setArea(e.target.value)} maxLength={100} className={`${inputClass} w-full`} />
          </label>
        </div>

        <label className="block space-y-1 text-sm">
          <span className="text-[var(--text-secondary)]">Caller (optional)</span>
          <input value={callerName} onChange={(e) => setCallerName(e.target.value)} maxLength={100} className={`${inputClass} w-full`} />
        </label>

        <div className="flex justify-end gap-2">
          <button type="button" onClick={close} disabled={busy} className={buttonClass}>
            Cancel
          </button>
          <button disabled={busy || !summary.trim()} className={primaryButtonClass}>
            {busy ? "Opening…" : "Open call"}
          </button>
        </div>
      </form>
    </div>
  );
}
