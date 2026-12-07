import api from "./api";

// Shapes and calls for the dispatch API (server/dispatch.go). The server
// enforces every rule; the page only uses these to decide what to show.

export type CallStatus = "pending" | "dispatched" | "en_route" | "on_scene" | "closed" | "cancelled";
export type UnitStatus = "available" | "busy" | "off_duty" | "dispatched" | "en_route" | "on_scene";

export interface UnitRef {
  id: number;
  callsign: string;
  /** This unit's own progress on the call (backup can be behind). */
  status: UnitStatus;
  /** Names of the officers on board. */
  crew: string[];
}

/** An open backup or supervisor request from an officer on the call. */
export interface CallRequest {
  at: string;
  by: string;
  /** Backup: the unit that asked. */
  unitId?: number;
  /** Backup: officer needs assistance. */
  urgent?: boolean;
}

export interface CrewMember {
  userId: number;
  name: string;
  role: string;
}

export interface DispatchCall {
  id: number;
  source: "game" | "manual";
  gameEventId?: number;
  nature: string;
  /** 1 urgent, 2, 3 routine. */
  priority: number;
  status: CallStatus;
  summary: string;
  callerName?: string;
  location: { street?: string; area?: string; x?: number; y?: number; z?: number };
  disposition?: string;
  backupRequest: CallRequest | null;
  supervisorRequest: CallRequest | null;
  /** UTC, "2026-11-23T21:04:05Z". */
  createdAt: string;
  updatedAt: string;
  closedAt: string | null;
  /** Send it back with every change; a stale one is refused (409). */
  version: number;
  units: UnitRef[];
}

export interface CallLogEntry {
  id: number;
  at: string;
  actor: string;
  action: string;
  detail: string;
}

export interface CallDetail extends DispatchCall {
  log: CallLogEntry[];
}

export interface DispatchUnit {
  id: number;
  callsign: string;
  status: UnitStatus;
  currentCallId: number | null;
  updatedAt: string;
  crew: CrewMember[];
}

export type BoardFilter = "active" | "closed";

export function fetchCalls(filter: BoardFilter): Promise<DispatchCall[]> {
  return api
    .get("/calls", { params: { status: filter, limit: 100 } })
    .then((res) => res.data.entries as DispatchCall[]);
}

export function fetchCall(id: number): Promise<CallDetail> {
  return api.get(`/calls/${id}`).then((res) => res.data);
}

export interface NewCall {
  nature: string;
  summary: string;
  priority?: number;
  callerName?: string;
  location?: { street?: string; area?: string };
}

export function createCall(call: NewCall): Promise<DispatchCall> {
  return api.post("/calls", call).then((res) => res.data);
}

export interface CallChange {
  version: number;
  status?: CallStatus;
  priority?: number;
  disposition?: string;
}

export function changeCall(id: number, change: CallChange): Promise<DispatchCall> {
  return api.patch(`/calls/${id}`, change).then((res) => res.data);
}

export function assignUnit(callId: number, unitId: number): Promise<DispatchCall> {
  return api.post(`/calls/${callId}/units`, { unitId }).then((res) => res.data);
}

export function removeUnit(callId: number, unitId: number): Promise<DispatchCall> {
  return api.delete(`/calls/${callId}/units/${unitId}`).then((res) => res.data);
}

export function addNote(callId: number, text: string): Promise<void> {
  return api.post(`/calls/${callId}/notes`, { text }).then(() => undefined);
}

export function fetchUnits(): Promise<DispatchUnit[]> {
  return api.get("/units").then((res) => res.data);
}

export function createUnit(callsign: string): Promise<DispatchUnit> {
  return api.post("/units", { callsign }).then((res) => res.data);
}

export function setUnitStatus(id: number, status: "available" | "busy" | "off_duty"): Promise<void> {
  return api.patch(`/units/${id}`, { status }).then(() => undefined);
}

export function deleteUnit(id: number): Promise<void> {
  return api.delete(`/units/${id}`).then(() => undefined);
}

export function clearRequest(callId: number, kind: "backup" | "supervisor"): Promise<DispatchCall> {
  return api.delete(`/calls/${callId}/requests/${kind}`).then((res) => res.data);
}

// ---------------------------------------------------------------------
// The officer's own unit (server/crew.go). Needs a Discord sign-in: an
// API key is not a person and can't be on a crew.
// ---------------------------------------------------------------------

export interface MyUnit {
  unit: DispatchUnit | null;
  call: DispatchCall | null;
}

export type RequestKind = "backup" | "backup_urgent" | "supervisor";

export function fetchMyUnit(): Promise<MyUnit> {
  return api.get("/me/unit").then((res) => res.data);
}

export function signOn(unitId: number): Promise<MyUnit> {
  return api.post("/me/unit", { unitId }).then((res) => res.data);
}

export function signOff(): Promise<MyUnit> {
  return api.delete("/me/unit").then((res) => res.data);
}

export function setMyStatus(status: "available" | "busy" | "en_route" | "on_scene"): Promise<MyUnit> {
  return api.post("/me/unit/status", { status }).then((res) => res.data);
}

export function respondTo(callId: number): Promise<MyUnit> {
  return api.post("/me/unit/respond", { callId }).then((res) => res.data);
}

export function clearMyCall(disposition?: string): Promise<MyUnit> {
  return api.post("/me/unit/clear", disposition ? { disposition } : {}).then((res) => res.data);
}

export function requestHelp(kind: RequestKind): Promise<MyUnit> {
  return api.post("/me/unit/request", { kind }).then((res) => res.data);
}
