package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// ---------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------

// do runs one request through the real auth wrapper, on a server, with
// path values ({id}, {unitId}) filled in.
func do(t *testing.T, h http.HandlerFunc, method, path string, body any, key string, serverID int, pathValues ...int64) *httptest.ResponseRecorder {
	t.Helper()
	req := withServer(newReq(method, path, body, key), serverID)
	for i, v := range pathValues {
		req.SetPathValue([]string{"id", "unitId"}[i], fmt.Sprint(v))
	}
	w := httptest.NewRecorder()
	requireAuth(h)(w, req)
	return w
}

func mustCode(t *testing.T, w *httptest.ResponseRecorder, want int, what string) {
	t.Helper()
	if w.Code != want {
		t.Fatalf("%s: expected %d, got %d: %s", what, want, w.Code, strings.TrimSpace(w.Body.String()))
	}
}

func newCallOn(t *testing.T, serverID int, body map[string]any) dispatchCall {
	t.Helper()
	if body == nil {
		body = map[string]any{"nature": "robbery", "summary": "Store robbery, suspect on foot"}
	}
	w := do(t, callsHandler, "POST", "/api/calls", body, dispatcherKey, serverID)
	mustCode(t, w, http.StatusCreated, "create call")
	var c dispatchCall
	json.Unmarshal(w.Body.Bytes(), &c)
	return c
}

func newUnitOn(t *testing.T, serverID int, callsign string) int64 {
	t.Helper()
	w := do(t, unitsHandler, "POST", "/api/units", map[string]any{"callsign": callsign}, dispatcherKey, serverID)
	mustCode(t, w, http.StatusCreated, "create unit "+callsign)
	var u dispatchUnit
	json.Unmarshal(w.Body.Bytes(), &u)
	if u.ID == 0 || u.Status != "available" || !strings.HasSuffix(u.UpdatedAt, "Z") {
		t.Fatalf("new unit: unexpected answer %s", w.Body.String())
	}
	return int64(u.ID)
}

func getCall(t *testing.T, serverID int, id int64) callDetail {
	t.Helper()
	w := do(t, callByIDHandler, "GET", "/api/calls/x", nil, viewerKey, serverID, id)
	mustCode(t, w, http.StatusOK, "get call")
	var c callDetail
	if err := json.Unmarshal(w.Body.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func patchCall(t *testing.T, id int64, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, callByIDHandler, "PATCH", "/api/calls/x", body, dispatcherKey, defaultServerID, id)
}

func assign(t *testing.T, callID, unitID int64) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, callUnitsHandler, "POST", "/api/calls/x/units", map[string]any{"unitId": unitID}, dispatcherKey, defaultServerID, callID)
}

func unassign(t *testing.T, callID, unitID int64) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, callUnitByIDHandler, "DELETE", "/api/calls/x/units/y", nil, dispatcherKey, defaultServerID, callID, unitID)
}

func unitState(t *testing.T, id int64) (status string, callID *int64) {
	t.Helper()
	var call *int64
	if err := db.QueryRow(`SELECT status, current_call_id FROM units WHERE id = ?`, id).Scan(&status, &call); err != nil {
		t.Fatal(err)
	}
	return status, call
}

// checkDispatchInvariants verifies the rules that must hold whatever
// happened, straight from the database:
//   - a unit on a call is dispatched / en_route / on_scene, and the call is
//     not over; a unit off a call is available / busy / off_duty;
//   - a call that is dispatched / en_route / on_scene has at least one unit;
//     a pending or finished call has none;
//   - a live call's status is exactly its furthest unit's;
//   - a unit with officers signed on isn't off duty; crews have at most 4;
//   - finished calls have no open backup / supervisor requests;
//   - closed calls have a disposition and closed_at; cancelled ones closed_at.
func checkDispatchInvariants(t *testing.T) {
	t.Helper()
	var n int
	queries := map[string]string{
		"unit on a call with an off-call status": `SELECT COUNT(*) FROM units
			WHERE current_call_id IS NOT NULL AND status NOT IN ('dispatched','en_route','on_scene')`,
		"unit off a call with an on-call status": `SELECT COUNT(*) FROM units
			WHERE current_call_id IS NULL AND status NOT IN ('available','busy','off_duty')`,
		"unit on a finished call": `SELECT COUNT(*) FROM units u JOIN calls c ON c.id = u.current_call_id
			WHERE c.status IN ('closed','cancelled','pending')`,
		"active call with no units": `SELECT COUNT(*) FROM calls c
			WHERE c.status IN ('dispatched','en_route','on_scene')
			AND NOT EXISTS (SELECT 1 FROM units u WHERE u.current_call_id = c.id)`,
		// A live call's status is exactly its furthest unit's.
		"call status isn't its furthest unit's": `SELECT COUNT(*) FROM calls c
			WHERE c.status IN ('dispatched','en_route','on_scene')
			AND FIELD(c.status, 'dispatched', 'en_route', 'on_scene') <>
			    (SELECT MAX(FIELD(u.status, 'dispatched', 'en_route', 'on_scene')) FROM units u WHERE u.current_call_id = c.id)`,
		"unit with a crew is off duty": `SELECT COUNT(*) FROM units u
			WHERE u.status = 'off_duty' AND EXISTS (SELECT 1 FROM unit_crew c WHERE c.unit_id = u.id)`,
		"crew bigger than allowed": `SELECT COUNT(*) FROM (SELECT unit_id FROM unit_crew GROUP BY unit_id HAVING COUNT(*) > 4) x`,
		"request open on a finished call": `SELECT COUNT(*) FROM calls
			WHERE status IN ('closed','cancelled') AND (backup_requested_at IS NOT NULL OR supervisor_requested_at IS NOT NULL)`,
		"unit on another server's call": `SELECT COUNT(*) FROM units u JOIN calls c ON c.id = u.current_call_id
			WHERE c.server_id <> u.server_id`,
		"closed call without disposition or time": `SELECT COUNT(*) FROM calls
			WHERE (status = 'closed' AND (disposition IS NULL OR closed_at IS NULL))
			   OR (status = 'cancelled' AND closed_at IS NULL)
			   OR (status NOT IN ('closed','cancelled') AND closed_at IS NOT NULL)`,
	}
	for name, q := range queries {
		if err := db.QueryRow(q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n != 0 {
			t.Errorf("invariant broken: %s (%d rows)", name, n)
		}
	}
}

// ---------------------------------------------------------------------
// A call from start to finish
// ---------------------------------------------------------------------

func TestDispatch_FullLifecycle(t *testing.T) {
	setupTestDB(t)

	c := newCallOn(t, defaultServerID, nil)
	if c.Status != "pending" || c.Priority != 1 || c.Source != "manual" || c.Version != 1 {
		t.Fatalf("new robbery call: expected pending, priority 1, manual, version 1, got %+v", c)
	}
	a := newUnitOn(t, defaultServerID, "1-adam-12") // stored upper case
	b := newUnitOn(t, defaultServerID, "2-LINCOLN-5")

	mustCode(t, assign(t, c.ID, a), http.StatusOK, "assign A")
	if got := getCall(t, defaultServerID, c.ID); got.Status != "dispatched" || len(got.Units) != 1 || got.Units[0].Callsign != "1-ADAM-12" {
		t.Fatalf("after assigning A: expected dispatched with 1-ADAM-12, got %s %+v", got.Status, got.Units)
	}
	mustCode(t, assign(t, c.ID, b), http.StatusOK, "assign B")

	v := getCall(t, defaultServerID, c.ID).Version
	mustCode(t, patchCall(t, c.ID, map[string]any{"version": v, "status": "en_route"}), http.StatusOK, "en route")
	for _, u := range []int64{a, b} {
		if s, _ := unitState(t, u); s != "en_route" {
			t.Errorf("unit %d should be en_route with the call, is %s", u, s)
		}
	}
	v = getCall(t, defaultServerID, c.ID).Version
	mustCode(t, patchCall(t, c.ID, map[string]any{"version": v, "status": "on_scene", "priority": 2}), http.StatusOK, "on scene")

	v = getCall(t, defaultServerID, c.ID).Version
	mustCode(t, patchCall(t, c.ID, map[string]any{"version": v, "status": "closed"}), http.StatusBadRequest, "close without disposition")
	mustCode(t, patchCall(t, c.ID, map[string]any{"version": v, "status": "closed", "disposition": "arrest_made"}), http.StatusOK, "close")

	got := getCall(t, defaultServerID, c.ID)
	if got.Status != "closed" || got.Disposition != "arrest_made" || got.ClosedAt == nil || len(got.Units) != 0 || got.Priority != 2 {
		t.Fatalf("closed call: unexpected %+v", got.dispatchCall)
	}
	for _, u := range []int64{a, b} {
		if s, call := unitState(t, u); s != "available" || call != nil {
			t.Errorf("unit %d should be available and free after close, is %s on %v", u, s, call)
		}
	}

	// The timeline tells the whole story, in order.
	var actions []string
	for _, e := range got.Log {
		actions = append(actions, e.Action)
		if e.Actor != "api key" {
			t.Errorf("actor should be the caller (api key), got %q", e.Actor)
		}
	}
	want := "created unit_assigned unit_assigned status priority status status"
	if strings.Join(actions, " ") != want {
		t.Errorf("timeline:\n got  %s\n want %s", strings.Join(actions, " "), want)
	}
	// What people read: words, not API codes.
	details := []string{}
	for _, e := range got.Log {
		details = append(details, e.Detail)
	}
	for _, line := range []string{
		"Call created: Robbery, priority 1",
		"Unit 1-ADAM-12 assigned; status: Pending → Dispatched",
		"Status: Dispatched → En route",
		"Priority 1 → 2",
		"Status: On scene → Closed (arrest made)",
	} {
		if !strings.Contains(strings.Join(details, "\n"), line) {
			t.Errorf("timeline should read %q, got:\n%s", line, strings.Join(details, "\n"))
		}
	}

	// Final: no more changes, but a late note is fine.
	mustCode(t, patchCall(t, c.ID, map[string]any{"version": got.Version, "priority": 3}), http.StatusConflict, "change a closed call")
	mustCode(t, assign(t, c.ID, a), http.StatusConflict, "assign to a closed call")
	w := do(t, callNotesHandler, "POST", "/api/calls/x/notes", map[string]any{"text": "Report #2026-1142 filed"}, policeKey, defaultServerID, c.ID)
	mustCode(t, w, http.StatusCreated, "late note")
	if last := getCall(t, defaultServerID, c.ID).Log; last[len(last)-1].Detail != "Report #2026-1142 filed" {
		t.Errorf("note missing from the timeline")
	}
	checkDispatchInvariants(t)
}

// ---------------------------------------------------------------------
// Every status change, allowed or not
// ---------------------------------------------------------------------

// The table is written out here on purpose rather than read from
// callTransitions, so a mistake in that map fails this test.
func TestDispatch_EveryStatusChange(t *testing.T) {
	setupTestDB(t)
	statuses := []string{"pending", "dispatched", "en_route", "on_scene", "closed", "cancelled"}
	allowed := map[string]bool{
		"pending>closed": true, "pending>cancelled": true,
		"dispatched>en_route": true, "dispatched>on_scene": true, "dispatched>closed": true, "dispatched>cancelled": true,
		"en_route>on_scene": true, "en_route>closed": true, "en_route>cancelled": true,
		"on_scene>closed": true,
		// Same status again on a live call: nothing to do, not an error.
		"pending>pending": true, "dispatched>dispatched": true, "en_route>en_route": true, "on_scene>on_scene": true,
	}

	n := 0
	for _, from := range statuses {
		for _, to := range statuses {
			n++
			// Build a call in state `from` directly, with a unit when the
			// state needs one.
			res, err := db.Exec(`INSERT INTO calls (server_id, source, nature, priority, status, summary, created_at, updated_at, closed_at, disposition)
				VALUES (1, 'manual', 'other', 3, ?, 't', UTC_TIMESTAMP(), UTC_TIMESTAMP(), IF(? IN ('closed','cancelled'), UTC_TIMESTAMP(), NULL), IF(? = 'closed', 'no_action', NULL))`,
				from, from, from)
			if err != nil {
				t.Fatal(err)
			}
			callID, _ := res.LastInsertId()
			unitID := int64(0)
			if from == "dispatched" || from == "en_route" || from == "on_scene" {
				res, err := db.Exec(`INSERT INTO units (server_id, callsign, status, current_call_id, created_at, updated_at)
					VALUES (1, ?, ?, ?, UTC_TIMESTAMP(), UTC_TIMESTAMP())`, fmt.Sprintf("T-%d", n), from, callID)
				if err != nil {
					t.Fatal(err)
				}
				unitID, _ = res.LastInsertId()
			}

			body := map[string]any{"version": 1, "status": to}
			if to == "closed" {
				body["disposition"] = "report_taken"
			}
			w := patchCall(t, callID, body)
			key := from + ">" + to
			if allowed[key] {
				if w.Code != http.StatusOK {
					t.Errorf("%s should be allowed, got %d: %s", key, w.Code, strings.TrimSpace(w.Body.String()))
				}
			} else if w.Code != http.StatusConflict {
				t.Errorf("%s should be refused with 409, got %d: %s", key, w.Code, strings.TrimSpace(w.Body.String()))
			}

			// Where the call ended, the unit followed.
			if unitID != 0 && w.Code == http.StatusOK && from != to {
				s, call := unitState(t, unitID)
				switch to {
				case "closed", "cancelled":
					if s != "available" || call != nil {
						t.Errorf("%s: unit should be freed, is %s on %v", key, s, call)
					}
				default:
					if s != to {
						t.Errorf("%s: unit should be %s, is %s", key, to, s)
					}
				}
			}
		}
	}
	checkDispatchInvariants(t)
}

// ---------------------------------------------------------------------
// Units drive pending <-> dispatched
// ---------------------------------------------------------------------

func TestDispatch_RemovingUnits(t *testing.T) {
	setupTestDB(t)
	c := newCallOn(t, defaultServerID, nil)
	a := newUnitOn(t, defaultServerID, "A-1")
	b := newUnitOn(t, defaultServerID, "B-2")
	mustCode(t, assign(t, c.ID, a), http.StatusOK, "assign A")
	mustCode(t, assign(t, c.ID, b), http.StatusOK, "assign B")
	v := getCall(t, defaultServerID, c.ID).Version
	mustCode(t, patchCall(t, c.ID, map[string]any{"version": v, "status": "en_route"}), http.StatusOK, "en route")

	mustCode(t, unassign(t, c.ID, a), http.StatusOK, "remove A")
	if got := getCall(t, defaultServerID, c.ID); got.Status != "en_route" || len(got.Units) != 1 {
		t.Errorf("one unit left: call should stay en_route with 1 unit, got %s with %d", got.Status, len(got.Units))
	}
	if s, call := unitState(t, a); s != "available" || call != nil {
		t.Errorf("removed unit should be available, is %s on %v", s, call)
	}
	mustCode(t, unassign(t, c.ID, a), http.StatusNotFound, "remove A again")

	mustCode(t, unassign(t, c.ID, b), http.StatusOK, "remove B")
	if got := getCall(t, defaultServerID, c.ID); got.Status != "pending" || len(got.Units) != 0 {
		t.Errorf("last unit removed: call should be pending, got %s with %d units", got.Status, len(got.Units))
	}
	checkDispatchInvariants(t)
}

func TestDispatch_UnitRules(t *testing.T) {
	setupTestDB(t)
	c1 := newCallOn(t, defaultServerID, nil)
	c2 := newCallOn(t, defaultServerID, nil)
	u := newUnitOn(t, defaultServerID, "U-1")

	// Callsigns: format, and unique per server whatever the case.
	for _, bad := range []string{"", "A", "1 ADAM 12", "1--ADAM", "-ADAM", "ADAM-", "ÄDAM-1", strings.Repeat("A", 33), "A;DROP"} {
		w := do(t, unitsHandler, "POST", "/api/units", map[string]any{"callsign": bad}, dispatcherKey, defaultServerID)
		if w.Code != http.StatusBadRequest {
			t.Errorf("callsign %q: expected 400, got %d", bad, w.Code)
		}
	}
	mustCode(t, do(t, unitsHandler, "POST", "/api/units", map[string]any{"callsign": "u-1"}, dispatcherKey, defaultServerID),
		http.StatusConflict, "duplicate callsign (other case)")

	// Assigning: once is fine, twice to the same call is a harmless repeat,
	// to another call is refused.
	mustCode(t, assign(t, c1.ID, u), http.StatusOK, "assign")
	mustCode(t, assign(t, c1.ID, u), http.StatusOK, "assign again (double click)")
	mustCode(t, assign(t, c2.ID, u), http.StatusConflict, "assign a busy unit elsewhere")
	assigned := 0
	for _, e := range getCall(t, defaultServerID, c1.ID).Log {
		if e.Action == "unit_assigned" {
			assigned++
		}
	}
	if assigned != 1 {
		t.Errorf("the double click must not log twice, got %d unit_assigned entries", assigned)
	}

	// A unit on a call can't be changed or deleted by hand.
	mustCode(t, do(t, unitByIDHandler, "PATCH", "/api/units/x", map[string]any{"status": "off_duty"}, dispatcherKey, defaultServerID, u),
		http.StatusConflict, "set status of a unit on a call")
	mustCode(t, do(t, unitByIDHandler, "DELETE", "/api/units/x", nil, dispatcherKey, defaultServerID, u),
		http.StatusConflict, "delete a unit on a call")

	// Off the call: busy and off-duty units can't be assigned.
	mustCode(t, unassign(t, c1.ID, u), http.StatusOK, "unassign")
	for _, s := range []string{"busy", "off_duty"} {
		mustCode(t, do(t, unitByIDHandler, "PATCH", "/api/units/x", map[string]any{"status": s}, dispatcherKey, defaultServerID, u),
			http.StatusOK, "set "+s)
		mustCode(t, assign(t, c2.ID, u), http.StatusConflict, "assign a "+s+" unit")
	}
	// Call statuses can't be set on a unit by hand.
	for _, s := range []string{"dispatched", "en_route", "on_scene", "AVAILABLE", ""} {
		w := do(t, unitByIDHandler, "PATCH", "/api/units/x", map[string]any{"status": s}, dispatcherKey, defaultServerID, u)
		if w.Code != http.StatusBadRequest {
			t.Errorf("unit status %q: expected 400, got %d", s, w.Code)
		}
	}
	mustCode(t, do(t, unitByIDHandler, "DELETE", "/api/units/x", nil, dispatcherKey, defaultServerID, u), http.StatusNoContent, "delete a free unit")
	mustCode(t, assign(t, c2.ID, u), http.StatusNotFound, "assign a deleted unit")
	checkDispatchInvariants(t)
}

// ---------------------------------------------------------------------
// Two dispatchers at once
// ---------------------------------------------------------------------

func TestDispatch_StaleVersionRefused(t *testing.T) {
	setupTestDB(t)
	c := newCallOn(t, defaultServerID, nil)

	// Both dispatchers loaded version 1. The first change wins...
	mustCode(t, patchCall(t, c.ID, map[string]any{"version": 1, "priority": 2}), http.StatusOK, "first change")
	// ...the second, based on what is now old, is refused instead of
	// silently overwriting the first.
	mustCode(t, patchCall(t, c.ID, map[string]any{"version": 1, "priority": 3}), http.StatusConflict, "second change on a stale version")
	if got := getCall(t, defaultServerID, c.ID); got.Priority != 2 || got.Version != 2 {
		t.Errorf("expected priority 2 at version 2, got %d at %d", got.Priority, got.Version)
	}

	// Assigning a unit changes the call too, so a change based on the
	// version from before that is stale as well.
	u := newUnitOn(t, defaultServerID, "V-1")
	mustCode(t, assign(t, c.ID, u), http.StatusOK, "assign")
	mustCode(t, patchCall(t, c.ID, map[string]any{"version": 2, "status": "cancelled"}), http.StatusConflict, "change from before the assignment")
	mustCode(t, patchCall(t, c.ID, map[string]any{"version": 3, "status": "cancelled"}), http.StatusOK, "change on the current version")
}

// One unit, ten calls, ten dispatchers clicking "assign" at the same moment:
// the unit ends up on exactly one call.
func TestDispatch_ConcurrentAssignOneUnit(t *testing.T) {
	setupTestDB(t)
	u := newUnitOn(t, defaultServerID, "RACE-1")
	const n = 10
	calls := make([]int64, n)
	for i := range calls {
		calls[i] = newCallOn(t, defaultServerID, nil).ID
	}

	codes := make([]int, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes[i] = assign(t, calls[i], u).Code
		}()
	}
	close(start)
	wg.Wait()

	ok, conflict := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			conflict++
		default:
			t.Errorf("unexpected status %d", c)
		}
	}
	if ok != 1 || conflict != n-1 {
		t.Errorf("expected 1 success and %d conflicts, got %d and %d", n-1, ok, conflict)
	}
	var dispatched int
	db.QueryRow(`SELECT COUNT(*) FROM calls WHERE status = 'dispatched'`).Scan(&dispatched)
	if dispatched != 1 {
		t.Errorf("exactly one call should be dispatched, got %d", dispatched)
	}
	checkDispatchInvariants(t)
}

// Many dispatchers doing random things to the same calls and units at the
// same time. Whatever order things happen in, every request gets a proper
// answer (no 500s) and the data stays consistent.
func TestDispatch_ConcurrentStress(t *testing.T) {
	setupTestDB(t)
	var calls, units []int64
	for i := range 6 {
		calls = append(calls, newCallOn(t, defaultServerID, nil).ID)
		units = append(units, newUnitOn(t, defaultServerID, fmt.Sprintf("S-%d", i)))
	}

	const workers, steps = 16, 40
	var wg sync.WaitGroup
	var mu sync.Mutex
	serverErrors := 0
	for wkr := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rnd := rand.New(rand.NewPCG(uint64(wkr), 42))
			for range steps {
				c := calls[rnd.IntN(len(calls))]
				u := units[rnd.IntN(len(units))]
				var w *httptest.ResponseRecorder
				switch rnd.IntN(6) {
				case 0, 1:
					w = assign(t, c, u)
				case 2:
					w = unassign(t, c, u)
				default:
					// Read the version, then try a random move with it, as a
					// dispatcher clicking a button would.
					var v int
					db.QueryRow(`SELECT version FROM calls WHERE id = ?`, c).Scan(&v)
					// Mostly moves on live calls; closing and cancelling are
					// rare, so calls stay live long enough to fight over.
					to := []string{"en_route", "on_scene", "en_route", "on_scene", "en_route", "on_scene",
						"en_route", "on_scene", "en_route", "cancelled", "closed"}[rnd.IntN(11)]
					w = patchCall(t, c, map[string]any{"version": v, "status": to, "disposition": "no_action"})
					if to != "closed" && w.Code == http.StatusBadRequest {
						// disposition sent without closing: expected 400; resend without it
						w = patchCall(t, c, map[string]any{"version": v, "status": to})
					}
				}
				if w.Code >= 500 {
					mu.Lock()
					serverErrors++
					mu.Unlock()
					t.Errorf("server error under concurrency: %d %s", w.Code, w.Body.String())
				}
			}
		}()
	}
	wg.Wait()
	if serverErrors > 0 {
		t.Errorf("%d requests failed with a server error", serverErrors)
	}
	checkDispatchInvariants(t)
}

// ---------------------------------------------------------------------
// Tenancy
// ---------------------------------------------------------------------

func TestDispatch_ServersAreSeparate(t *testing.T) {
	setupTestDB(t)
	other := addServer(t, "other-city")
	mine := newCallOn(t, defaultServerID, nil)
	theirs := newCallOn(t, other, nil)
	myUnit := newUnitOn(t, defaultServerID, "SAME-1")
	theirUnit := newUnitOn(t, other, "SAME-1") // same callsign on another server is fine

	// From server 1, server 2's call and unit don't exist.
	mustCode(t, do(t, callByIDHandler, "GET", "/api/calls/x", nil, viewerKey, defaultServerID, theirs.ID), http.StatusNotFound, "read their call")
	mustCode(t, patchCall(t, theirs.ID, map[string]any{"version": 1, "status": "cancelled"}), http.StatusNotFound, "change their call")
	mustCode(t, assign(t, theirs.ID, myUnit), http.StatusNotFound, "my unit on their call")
	mustCode(t, assign(t, mine.ID, theirUnit), http.StatusNotFound, "their unit on my call")
	mustCode(t, do(t, callNotesHandler, "POST", "/api/calls/x/notes", map[string]any{"text": "x"}, dispatcherKey, defaultServerID, theirs.ID),
		http.StatusNotFound, "note on their call")
	mustCode(t, do(t, unitByIDHandler, "PATCH", "/api/units/x", map[string]any{"status": "busy"}, dispatcherKey, defaultServerID, theirUnit),
		http.StatusNotFound, "change their unit")

	w := do(t, callsHandler, "GET", "/api/calls?status=all", nil, viewerKey, defaultServerID)
	var list callsResponse
	json.Unmarshal(w.Body.Bytes(), &list)
	if len(list.Entries) != 1 || list.Entries[0].ID != mine.ID {
		t.Errorf("server 1's list should hold only its own call, got %d entries", len(list.Entries))
	}

	// The database itself refuses a cross-server link, even if code forgot.
	if _, err := db.Exec(`UPDATE units SET current_call_id = ?, status = 'dispatched' WHERE id = ?`, mine.ID, theirUnit); err == nil {
		t.Error("the database must refuse putting a server-2 unit on a server-1 call")
	}
	checkDispatchInvariants(t)
}

// ---------------------------------------------------------------------
// Calls from the game
// ---------------------------------------------------------------------

func TestDispatch_GameEventsOpenCalls(t *testing.T) {
	setupIngest(t)
	key := serverKey(t, defaultServerID)

	w := ingest(signedReq(defaultServerID, key, time.Now(), call911("call-dispatch01", "Two cars racing, almost hit a kid")))
	mustCode(t, w, http.StatusCreated, "ingest 911 call")
	res := result(t, w)
	if res.CallID == 0 {
		t.Fatalf("the answer should name the call it opened, got %s", w.Body.String())
	}
	c := getCall(t, defaultServerID, res.CallID)
	if c.Source != "game" || c.GameEventID == nil || *c.GameEventID != res.ID || c.Nature != "call_911" ||
		c.Priority != 2 || c.Status != "pending" || c.Summary != "Two cars racing, almost hit a kid" ||
		c.CallerName != "Maria Lopez" || c.Location.Street != "Dale Mabry Hwy" || c.Location.X == nil {
		t.Errorf("call from a 911 event: unexpected %+v", c.dispatchCall)
	}
	if len(c.Log) != 1 || c.Log[0].Actor != "game server" {
		t.Errorf("timeline should start with the game server creating it, got %+v", c.Log)
	}

	// A crime with no details still gets a readable summary, and shots
	// fired is urgent.
	body, _ := json.Marshal(map[string]any{"eventId": "crime-dispatch1", "type": "crime_reported",
		"crime": "shots_fired", "location": map[string]any{"x": 1, "y": 2, "z": 3}})
	w = ingest(signedReq(defaultServerID, key, time.Now(), body))
	mustCode(t, w, http.StatusCreated, "ingest crime")
	crime := getCall(t, defaultServerID, result(t, w).CallID)
	if crime.Nature != "shots_fired" || crime.Priority != 1 || crime.Summary != "shots fired reported" {
		t.Errorf("call from a crime: unexpected nature %q priority %d summary %q", crime.Nature, crime.Priority, crime.Summary)
	}

	// Resending the event doesn't open a second call; heartbeats open none.
	ingest(signedReq(defaultServerID, key, time.Now(), call911("call-dispatch01", "Two cars racing, almost hit a kid")))
	ingest(signedReq(defaultServerID, key, time.Now(), []byte(`{"eventId":"hb-dispatch1","type":"heartbeat"}`)))
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM calls`).Scan(&n)
	if n != 2 {
		t.Errorf("expected 2 calls (one per event), got %d", n)
	}

	// A refused event leaves neither an event nor a call behind.
	ingest(signedReq(defaultServerID, key, time.Now(), call911("call-dispatch01", "different content")))
	db.QueryRow(`SELECT COUNT(*) FROM calls`).Scan(&n)
	if n != 2 {
		t.Errorf("a conflicting event must not open a call, got %d calls", n)
	}
}

// ---------------------------------------------------------------------
// Input checking
// ---------------------------------------------------------------------

func TestDispatch_RejectsBadInput(t *testing.T) {
	setupTestDB(t)
	c := newCallOn(t, defaultServerID, nil)

	creates := map[string]map[string]any{
		"unknown nature":     {"nature": "parking", "summary": "s"},
		"nature in caps":     {"nature": "ROBBERY", "summary": "s"},
		"priority 4":         {"nature": "other", "summary": "s", "priority": 4},
		"priority -1":        {"nature": "other", "summary": "s", "priority": -1},
		"no summary":         {"nature": "other"},
		"blank summary":      {"nature": "other", "summary": "   "},
		"summary too long":   {"nature": "other", "summary": strings.Repeat("s", 501)},
		"newline in summary": {"nature": "other", "summary": "a\nb"},
		"bidi in caller":     {"nature": "other", "summary": "s", "callerName": "abc‮dcb"},
		"x without y and z":  {"nature": "other", "summary": "s", "location": map[string]any{"x": 1}},
		"huge coordinate":    {"nature": "other", "summary": "s", "location": map[string]any{"x": 1e9, "y": 0, "z": 0}},
		"unknown field":      {"nature": "other", "summary": "s", "status": "closed"},
		"server id smuggled": {"nature": "other", "summary": "s", "serverId": 2},
	}
	for name, body := range creates {
		if w := do(t, callsHandler, "POST", "/api/calls", body, dispatcherKey, defaultServerID); w.Code != http.StatusBadRequest {
			t.Errorf("create, %s: expected 400, got %d", name, w.Code)
		}
	}
	big := map[string]any{"nature": "other", "summary": strings.Repeat("s", 20000)}
	mustCode(t, do(t, callsHandler, "POST", "/api/calls", big, dispatcherKey, defaultServerID), http.StatusRequestEntityTooLarge, "oversized body")

	patches := map[string]map[string]any{
		"no version":                     {"priority": 1},
		"nothing to change":              {"version": 1},
		"unknown status":                 {"version": 1, "status": "resolved"},
		"priority 0":                     {"version": 1, "priority": 0},
		"disposition without closing":    {"version": 1, "priority": 1, "disposition": "no_action"},
		"close with unknown disposition": {"version": 1, "status": "closed", "disposition": "solved"},
		"unknown field":                  {"version": 1, "priority": 1, "units": []int{1}},
	}
	for name, body := range patches {
		if w := patchCall(t, c.ID, body); w.Code != http.StatusBadRequest {
			t.Errorf("patch, %s: expected 400, got %d: %s", name, w.Code, w.Body.String())
		}
	}
	for name, body := range map[string]any{"empty note": map[string]any{"text": " "}, "note too long": map[string]any{"text": strings.Repeat("n", 501)}} {
		if w := do(t, callNotesHandler, "POST", "/api/calls/x/notes", body, policeKey, defaultServerID, c.ID); w.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", name, w.Code)
		}
	}
	mustCode(t, do(t, callUnitsHandler, "POST", "/api/calls/x/units", map[string]any{"unitId": 0}, dispatcherKey, defaultServerID, c.ID),
		http.StatusBadRequest, "assign without unitId")

	// Bad ids in the path are simply not found.
	for _, id := range []string{"0", "-1", "abc", "1;DROP", "99999999"} {
		req := withServer(newReq("GET", "/api/calls/"+id, nil, viewerKey), defaultServerID)
		req.SetPathValue("id", id)
		w := httptest.NewRecorder()
		requireAuth(callByIDHandler)(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("call id %q: expected 404, got %d", id, w.Code)
		}
	}
	// The call is unchanged by all of the above.
	if got := getCall(t, defaultServerID, c.ID); got.Version != 1 || len(got.Log) != 1 {
		t.Errorf("rejected requests must not change the call: version %d, %d log entries", got.Version, len(got.Log))
	}
}

// ---------------------------------------------------------------------
// The board: lists and freshness
// ---------------------------------------------------------------------

func TestDispatch_ListsAndFreshness(t *testing.T) {
	setupTestDB(t)
	list := func(query string) callsResponse {
		w := do(t, callsHandler, "GET", "/api/calls"+query, nil, viewerKey, defaultServerID)
		mustCode(t, w, http.StatusOK, "list "+query)
		var r callsResponse
		json.Unmarshal(w.Body.Bytes(), &r)
		return r
	}

	open := newCallOn(t, defaultServerID, nil)
	done := newCallOn(t, defaultServerID, map[string]any{"nature": "welfare_check", "summary": "Check on resident"})
	if done.Priority != 2 {
		t.Errorf("welfare check should default to priority 2, got %d", done.Priority)
	}
	mustCode(t, patchCall(t, done.ID, map[string]any{"version": 1, "status": "cancelled"}), http.StatusOK, "cancel")

	if r := list(""); len(r.Entries) != 1 || r.Entries[0].ID != open.ID {
		t.Errorf("default list shows active calls only, got %d", len(r.Entries))
	}
	if r := list("?status=closed"); len(r.Entries) != 1 || r.Entries[0].ID != done.ID {
		t.Errorf("closed list should hold the cancelled call, got %d", len(r.Entries))
	}
	if r := list("?status=all"); len(r.Entries) != 2 {
		t.Errorf("all should hold both, got %d", len(r.Entries))
	}

	// The board was just read (and cached). Assigning a unit must show up
	// on the very next read, not after the cache expires.
	u := newUnitOn(t, defaultServerID, "FRESH-1")
	mustCode(t, assign(t, open.ID, u), http.StatusOK, "assign")
	if r := list(""); len(r.Entries[0].Units) != 1 || r.Entries[0].Status != "dispatched" {
		t.Errorf("stale board after assigning: %+v", r.Entries[0])
	}
	w := do(t, unitsHandler, "GET", "/api/units", nil, viewerKey, defaultServerID)
	var units []dispatchUnit
	json.Unmarshal(w.Body.Bytes(), &units)
	if len(units) != 1 || units[0].CurrentCallID == nil || *units[0].CurrentCallID != open.ID {
		t.Errorf("unit list should show the unit on the call, got %+v", units)
	}

	mustCode(t, do(t, callsHandler, "GET", "/api/calls?status=bogus", nil, viewerKey, defaultServerID), http.StatusBadRequest, "bad filter")

	// Paging: newest first, no overlap.
	for range 4 {
		newCallOn(t, defaultServerID, nil)
	}
	p1 := list("?status=all&limit=3")
	if len(p1.Entries) != 3 || p1.NextCursor == nil {
		t.Fatalf("page 1: expected 3 and a cursor, got %d", len(p1.Entries))
	}
	p2 := list(fmt.Sprintf("?status=all&limit=3&before_id=%d", *p1.NextCursor))
	if len(p2.Entries) != 3 || p2.Entries[0].ID >= p1.Entries[2].ID {
		t.Errorf("page 2 must continue after page 1")
	}
}

// MySQL can pick a transaction as a deadlock's loser (1213) or time it out
// (1205). Nothing was written, so inTx runs it again; any other error, or
// too many lock errors in a row, is a 500.
func TestDispatch_RetriesLockErrors(t *testing.T) {
	setupTestDB(t)
	deadlock := &mysql.MySQLError{Number: 1213, Message: "Deadlock found"}

	run := func(failures int, failWith error) (committed bool, attempts int, code int) {
		w := httptest.NewRecorder()
		committed = inTx(w, func(tx *sql.Tx) (bool, error) {
			attempts++
			if attempts <= failures {
				return false, failWith
			}
			return false, nil
		})
		return committed, attempts, w.Code
	}

	if ok, n, _ := run(1, deadlock); !ok || n != 2 {
		t.Errorf("one deadlock: expected success on attempt 2, got committed=%v after %d", ok, n)
	}
	if ok, n, _ := run(2, &mysql.MySQLError{Number: 1205}); !ok || n != 3 {
		t.Errorf("two lock timeouts: expected success on attempt 3, got committed=%v after %d", ok, n)
	}
	if ok, n, code := run(5, deadlock); ok || n != 3 || code != http.StatusInternalServerError {
		t.Errorf("deadlocks every time: expected to give up after 3 with 500, got committed=%v after %d, %d", ok, n, code)
	}
	if ok, n, code := run(5, &mysql.MySQLError{Number: 1062}); ok || n != 1 || code != http.StatusInternalServerError {
		t.Errorf("other errors are not retried: got committed=%v after %d, %d", ok, n, code)
	}
}
