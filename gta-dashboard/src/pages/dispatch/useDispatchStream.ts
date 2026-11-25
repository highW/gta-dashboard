import { useEffect, useRef, useState } from "react";
import { parseSSE, reconnectDelay } from "./dispatchLogic";

export type LiveStatus = "connecting" | "live" | "reconnecting";

export interface StreamEvent {
  /** hello, call.created, call.updated, unit.updated, reconnect */
  type: string;
  callId?: number;
}

/**
 * Keeps a live connection to GET /api/stream/dispatch and calls onEvent for
 * every notice. "hello" arrives on every (re)connect, so the page reloads
 * then and catches up on anything it missed while disconnected.
 *
 * fetch() is used instead of EventSource because EventSource can't send the
 * X-API-Key header that API-key sign-ins need. If the connection drops it
 * reconnects with growing pauses (1s, 2s, 4s... 30s); the server also ends
 * each stream after a few minutes and asks for a reconnect, which happens at
 * once.
 */
export function useDispatchStream(onEvent: (ev: StreamEvent) => void): LiveStatus {
  const [status, setStatus] = useState<LiveStatus>("connecting");
  const handler = useRef(onEvent);
  useEffect(() => {
    handler.current = onEvent;
  }, [onEvent]);

  useEffect(() => {
    let stopped = false;
    let attempt = 0;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let controller: AbortController | undefined;

    const schedule = (delay: number) => {
      if (stopped) return;
      setStatus("reconnecting");
      timer = setTimeout(connect, delay);
    };

    async function connect() {
      controller = new AbortController();
      let askedToReconnect = false;
      try {
        const headers: Record<string, string> = { Accept: "text/event-stream" };
        const key = localStorage.getItem("apiKey");
        if (key) headers["X-API-Key"] = key;
        const res = await fetch(`${import.meta.env.VITE_API_URL}/stream/dispatch`, {
          headers,
          credentials: "include",
          signal: controller.signal,
        });
        if (!res.ok || !res.body) throw new Error(`stream refused: ${res.status}`);

        const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
        let buffer = "";
        for (;;) {
          const { value, done } = await reader.read();
          if (done) break;
          const parsed = parseSSE(buffer + value);
          buffer = parsed.rest;
          for (const raw of parsed.events) {
            let ev: StreamEvent;
            try {
              ev = JSON.parse(raw);
            } catch {
              continue; // not ours; ignore
            }
            if (ev.type === "hello") {
              attempt = 0;
              setStatus("live");
            }
            if (ev.type === "reconnect") askedToReconnect = true;
            handler.current(ev);
          }
        }
      } catch {
        // network error, refused, or aborted on unmount: handled below
      }
      if (stopped) return;
      // The server ends streams on purpose every few minutes: reconnect at
      // once. Anything else: back off.
      schedule(askedToReconnect ? 0 : reconnectDelay(attempt++));
    }

    connect();
    return () => {
      stopped = true;
      clearTimeout(timer);
      controller?.abort();
    };
  }, []);

  return status;
}
