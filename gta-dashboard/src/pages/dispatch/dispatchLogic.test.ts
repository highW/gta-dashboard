import { describe, expect, it } from "vitest";
import {
  MAP_BOUNDS,
  MAP_HEIGHT,
  MAP_WIDTH,
  clearingClosesCall,
  hasPosition,
  toMap,
  isFinal,
  officerActions,
  requestBadges,
  label,
  newCallIds,
  nextStatuses,
  parseSSE,
  place,
  reconnectDelay,
  sortBoard,
  sortClosed,
} from "./dispatchLogic";
import type { CallStatus, DispatchCall } from "../../services/dispatch";

function call(id: number, priority: number, status: CallStatus = "pending", closedAt: string | null = null): DispatchCall {
  return {
    id,
    priority,
    status,
    closedAt,
    source: "manual",
    nature: "other",
    summary: "",
    location: {},
    createdAt: "",
    updatedAt: "",
    version: 1,
    units: [],
    backupRequest: null,
    supervisorRequest: null,
  };
}

describe("nextStatuses", () => {
  // Written out in full, the same table as TestDispatch_EveryStatusChange
  // in server/dispatch_test.go: the page must never offer a button the
  // server refuses, nor hide one it allows.
  const allowed: Record<CallStatus, CallStatus[]> = {
    pending: ["cancelled", "closed"],
    dispatched: ["en_route", "on_scene", "closed", "cancelled"],
    en_route: ["on_scene", "closed", "cancelled"],
    on_scene: ["closed"],
    closed: [],
    cancelled: [],
  };
  for (const [from, to] of Object.entries(allowed)) {
    it(`from ${from}`, () => {
      expect([...nextStatuses(from as CallStatus)].sort()).toEqual([...to].sort());
    });
  }

  it("never offers dispatched or pending (those come from assigning units)", () => {
    for (const s of Object.keys(allowed) as CallStatus[]) {
      expect(nextStatuses(s)).not.toContain("dispatched");
      expect(nextStatuses(s)).not.toContain("pending");
    }
  });

  it("final calls have no moves", () => {
    expect(isFinal("closed")).toBe(true);
    expect(isFinal("cancelled")).toBe(true);
    expect(isFinal("on_scene")).toBe(false);
  });
});

describe("sortBoard", () => {
  it("puts the most urgent first, unhandled before handled, then oldest first", () => {
    // Call 1 is older than 3 and 4, but already being handled, so the
    // waiting P1s (3, 4) come before it.
    const board = sortBoard([
      call(5, 3),
      call(1, 1, "en_route"),
      call(3, 1),
      call(2, 2),
      call(4, 1),
      call(6, 1, "dispatched"),
    ]);
    expect(board.map((c) => c.id)).toEqual([3, 4, 1, 6, 2, 5]);
  });

  it("does not change the list it was given", () => {
    const original = [call(2, 3), call(1, 1)];
    sortBoard(original);
    expect(original.map((c) => c.id)).toEqual([2, 1]);
  });
});

describe("sortClosed", () => {
  it("shows the most recently finished first", () => {
    const list = sortClosed([
      call(1, 1, "closed", "2026-11-23T10:00:00Z"),
      call(2, 1, "cancelled", "2026-11-23T12:00:00Z"),
      call(3, 1, "closed", "2026-11-23T11:00:00Z"),
    ]);
    expect(list.map((c) => c.id)).toEqual([2, 3, 1]);
  });
});

describe("newCallIds", () => {
  it("treats nothing as new on the first load", () => {
    expect(newCallIds([call(1, 1), call(2, 2)], null)).toEqual([]);
  });
  it("finds calls not seen before", () => {
    expect(newCallIds([call(1, 1), call(2, 2), call(3, 1)], new Set([1, 2]))).toEqual([3]);
  });
});

describe("parseSSE", () => {
  it("reads complete events and skips comments and retry", () => {
    const { events, rest } = parseSSE('retry: 3000\n\ndata: {"type":"hello"}\n\n: ping\n\ndata: {"type":"call.created","callId":4}\n\n');
    expect(events).toEqual(['{"type":"hello"}', '{"type":"call.created","callId":4}']);
    expect(rest).toBe("");
  });

  it("keeps a half-received event for the next chunk", () => {
    const first = parseSSE('data: {"type":"hello"}\n\ndata: {"type":"call.upd');
    expect(first.events).toEqual(['{"type":"hello"}']);
    const second = parseSSE(first.rest + 'ated","callId":7}\n\n');
    expect(second.events).toEqual(['{"type":"call.updated","callId":7}']);
  });

  it("handles a chunk that ends between the two newlines", () => {
    const first = parseSSE('data: {"a":1}\n');
    expect(first.events).toEqual([]);
    expect(parseSSE(first.rest + "\n").events).toEqual(['{"a":1}']);
  });

  it("accepts CRLF line endings and data without a space", () => {
    expect(parseSSE('data:{"a":1}\r\n\r\n').events).toEqual(['{"a":1}']);
  });

  it("joins multi-line data", () => {
    expect(parseSSE("data: one\ndata: two\n\n").events).toEqual(["one\ntwo"]);
  });
});

describe("reconnectDelay", () => {
  it("doubles from 1s up to a 30s cap", () => {
    const mid = () => 0.5; // no randomness
    expect([0, 1, 2, 3, 4, 5, 6, 10].map((a) => reconnectDelay(a, mid))).toEqual([
      1000, 2000, 4000, 8000, 16000, 30000, 30000, 30000,
    ]);
  });
  it("spreads reconnects by ±25%", () => {
    expect(reconnectDelay(0, () => 0)).toBe(750);
    expect(reconnectDelay(0, () => 1)).toBe(1250);
  });
});

describe("labels", () => {
  it("names natures and places", () => {
    expect(label("shots_fired")).toBe("Shots fired");
    expect(label("something_new")).toBe("Something new");
    expect(place({ street: "Dale Mabry Hwy", area: "South Tampa" })).toBe("Dale Mabry Hwy, South Tampa");
    expect(place({ area: "Ybor City" })).toBe("Ybor City");
    expect(place({})).toBe("Location unknown");
  });
});

describe("officerActions", () => {
  it("off a call: available/busy and sign off", () => {
    expect(officerActions("available", false, 1)).toEqual(["busy", "sign_off"]);
    expect(officerActions("busy", false, 2)).toEqual(["available", "sign_off"]);
  });
  it("on a call: forward only, requests, clear", () => {
    expect(officerActions("dispatched", true, 1)).toEqual(["en_route", "on_scene", "backup", "backup_urgent", "supervisor", "clear"]);
    expect(officerActions("en_route", true, 1)).toEqual(["on_scene", "backup", "backup_urgent", "supervisor", "clear"]);
    expect(officerActions("on_scene", true, 1)).not.toContain("en_route");
  });
  it("can't leave the unit mid-call unless someone stays", () => {
    expect(officerActions("on_scene", true, 1)).not.toContain("sign_off");
    expect(officerActions("on_scene", true, 2)).toContain("sign_off");
  });
});

describe("requests", () => {
  it("shows urgent backup first and loudest", () => {
    const c = { ...call(1, 1), backupRequest: { at: "", by: "a", urgent: true }, supervisorRequest: { at: "", by: "a" } };
    expect(requestBadges(c)).toEqual([
      { text: "OFFICER NEEDS ASSISTANCE", urgent: true },
      { text: "Supervisor requested", urgent: false },
    ]);
    expect(requestBadges(call(2, 2))).toEqual([]);
  });
  it("clearing closes the call only for the last unit", () => {
    const one = { ...call(1, 1, "on_scene"), units: [{ id: 1, callsign: "A", status: "on_scene" as const, crew: [] }] };
    expect(clearingClosesCall(one)).toBe(true);
    expect(clearingClosesCall({ ...one, units: [...one.units, { ...one.units[0], id: 2 }] })).toBe(false);
  });
});

describe("map placement", () => {
  it("puts the north-west corner at the top left and flips y", () => {
    expect(toMap(MAP_BOUNDS.minX, MAP_BOUNDS.maxY)).toEqual({ mx: 0, my: 0, outside: false });
    expect(toMap(MAP_BOUNDS.maxX, MAP_BOUNDS.minY)).toEqual({ mx: MAP_WIDTH, my: MAP_HEIGHT, outside: false });
    // further north = higher on the map (smaller my)
    expect(toMap(0, 500).my).toBeLessThan(toMap(0, -500).my);
  });
  it("keeps far-away calls on the edge, marked", () => {
    expect(toMap(99999, 0)).toEqual({ mx: MAP_WIDTH, my: MAP_BOUNDS.maxY, outside: true });
    expect(toMap(0, -99999)).toEqual({ mx: -MAP_BOUNDS.minX, my: MAP_HEIGHT, outside: true });
  });
  it("places only calls with coordinates", () => {
    expect(hasPosition({ ...call(1, 1), location: { x: 1, y: 2, z: 3 } })).toBe(true);
    expect(hasPosition({ ...call(1, 1), location: { street: "Bayshore Blvd" } })).toBe(false);
  });
});
