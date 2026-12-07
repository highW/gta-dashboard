package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------
// Helpers: officers are real people, signed in with a session cookie
// ---------------------------------------------------------------------

type testOfficer struct {
	id     int
	name   string
	cookie *http.Cookie
	server int
}

var officerSeq int

// newOfficer creates a user with this role on a server and signs them in.
func newOfficer(t *testing.T, name, role string, serverID int) testOfficer {
	t.Helper()
	officerSeq++
	userID := addUser(t, fmt.Sprintf("crew-%d", officerSeq), name)
	if _, err := db.Exec(`INSERT INTO memberships (user_id, server_id, role) VALUES (?, ?, ?)`, userID, serverID, role); err != nil {
		t.Fatal(err)
	}
	token := fmt.Sprintf("test-session-%d-%d", officerSeq, time.Now().UnixNano())
	if err := cache.client.Set(context.Background(), sessionKey(token), fmt.Sprint(userID), time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	return testOfficer{id: userID, name: name, cookie: &http.Cookie{Name: sessionCookie, Value: token}, server: serverID}
}

func (o testOfficer) do(t *testing.T, h http.HandlerFunc, method, path string, body any, pathValues ...int64) *httptest.ResponseRecorder {
	t.Helper()
	req := withServer(cookieReq(method, path, body, o.cookie, true), o.server)
	for i, v := range pathValues {
		req.SetPathValue([]string{"id", "unitId"}[i], fmt.Sprint(v))
	}
	w := httptest.NewRecorder()
	requireAuth(h)(w, req)
	return w
}

func (o testOfficer) signOn(t *testing.T, unitID int64) *httptest.ResponseRecorder {
	t.Helper()
	return o.do(t, meUnitHandler, "POST", "/api/me/unit", map[string]any{"unitId": unitID})
}

func (o testOfficer) signOff(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	return o.do(t, meUnitHandler, "DELETE", "/api/me/unit", nil)
}

func (o testOfficer) setStatus(t *testing.T, status string) *httptest.ResponseRecorder {
	t.Helper()
	return o.do(t, meUnitStatusHandler, "POST", "/api/me/unit/status", map[string]any{"status": status})
}

func (o testOfficer) respond(t *testing.T, callID int64) *httptest.ResponseRecorder {
	t.Helper()
	return o.do(t, meRespondHandler, "POST", "/api/me/unit/respond", map[string]any{"callId": callID})
}

func (o testOfficer) clear(t *testing.T, disposition string) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{}
	if disposition != "" {
		body["disposition"] = disposition
	}
	return o.do(t, meClearHandler, "POST", "/api/me/unit/clear", body)
}

func (o testOfficer) request(t *testing.T, kind string) *httptest.ResponseRecorder {
	t.Helper()
	return o.do(t, meRequestHandler, "POST", "/api/me/unit/request", map[string]any{"kind": kind})
}

func (o testOfficer) myUnit(t *testing.T) myUnitResponse {
	t.Helper()
	w := o.do(t, meUnitHandler, "GET", "/api/me/unit", nil)
	mustCode(t, w, http.StatusOK, o.name+" GET my unit")
	var r myUnitResponse
	json.Unmarshal(w.Body.Bytes(), &r)
	return r
}

func unitStatus(t *testing.T, id int64) string {
	t.Helper()
	s, _ := unitState(t, id)
	return s
}

func callStatus(t *testing.T, id int64) string {
	t.Helper()
	return getCall(t, defaultServerID, id).Status
}

func timelineHas(t *testing.T, callID int64, text string) bool {
	t.Helper()
	for _, e := range getCall(t, defaultServerID, callID).Log {
		if strings.Contains(e.Detail, text) {
			return true
		}
	}
	return false
}

// offDutyUnit makes a unit the way a new shift finds it: nobody on board.
func offDutyUnit(t *testing.T, callsign string) int64 {
	t.Helper()
	id := newUnitOn(t, defaultServerID, callsign)
	db.Exec(`UPDATE units SET status = 'off_duty' WHERE id = ?`, id)
	return id
}

// ---------------------------------------------------------------------
// Signing on and off
// ---------------------------------------------------------------------

func TestCrew_SignOnAndOff(t *testing.T) {
	setupTestDB(t)
	rodriguez := newOfficer(t, "Rodriguez", "police", defaultServerID)
	chen := newOfficer(t, "Chen", "police", defaultServerID)
	adam := offDutyUnit(t, "1-ADAM-12")
	lincoln := offDutyUnit(t, "2-LINCOLN-5")

	// No unit yet.
	if r := rodriguez.myUnit(t); r.Unit != nil || r.Call != nil {
		t.Fatalf("before signing on: expected no unit, got %+v", r)
	}

	// The first officer on board puts the unit on duty.
	mustCode(t, rodriguez.signOn(t, adam), http.StatusOK, "Rodriguez signs on")
	if s := unitStatus(t, adam); s != "available" {
		t.Errorf("first officer on: unit should be available, is %s", s)
	}
	mustCode(t, chen.signOn(t, adam), http.StatusOK, "Chen signs on")
	mustCode(t, chen.signOn(t, adam), http.StatusOK, "Chen signs on again (a repeat)")

	r := rodriguez.myUnit(t)
	if r.Unit == nil || r.Unit.Callsign != "1-ADAM-12" || len(r.Unit.Crew) != 2 ||
		r.Unit.Crew[0].Name != "Rodriguez" || r.Unit.Crew[1].Name != "Chen" {
		t.Fatalf("my unit: expected 1-ADAM-12 with Rodriguez and Chen, got %+v", r.Unit)
	}

	// The units list shows crews too.
	w := do(t, unitsHandler, "GET", "/api/units", nil, viewerKey, defaultServerID)
	var units []dispatchUnit
	json.Unmarshal(w.Body.Bytes(), &units)
	for _, u := range units {
		if u.Callsign == "1-ADAM-12" && len(u.Crew) != 2 {
			t.Errorf("units list: 1-ADAM-12 should show 2 crew, got %+v", u.Crew)
		}
		if u.Callsign == "2-LINCOLN-5" && (len(u.Crew) != 0 || u.Crew == nil) {
			t.Errorf("units list: an empty crew is [], got %#v", u.Crew)
		}
	}

	// One unit at a time.
	mustCode(t, rodriguez.signOn(t, lincoln), http.StatusConflict, "sign on to a second unit")

	// Signing off: the unit stays on duty while anyone is left...
	mustCode(t, rodriguez.signOff(t), http.StatusOK, "Rodriguez signs off")
	if s := unitStatus(t, adam); s != "available" {
		t.Errorf("one officer left: unit should stay available, is %s", s)
	}
	// ...and goes off duty with the last one.
	mustCode(t, chen.signOff(t), http.StatusOK, "Chen signs off")
	if s := unitStatus(t, adam); s != "off_duty" {
		t.Errorf("last officer off: unit should be off duty, is %s", s)
	}
	mustCode(t, chen.signOff(t), http.StatusOK, "sign off again (nothing to do)")

	// Now free to take another unit.
	mustCode(t, rodriguez.signOn(t, lincoln), http.StatusOK, "Rodriguez takes 2-LINCOLN-5")
	mustCode(t, rodriguez.signOn(t, 99999), http.StatusNotFound, "unknown unit")
	checkDispatchInvariants(t)
}

// Only people with a patrol role, signed in as themselves, work a unit.
func TestCrew_WhoMaySignOn(t *testing.T) {
	setupTestDB(t)
	unit := offDutyUnit(t, "W-1")

	// An API key, even police, is nobody in particular.
	w := do(t, meUnitHandler, "POST", "/api/me/unit", map[string]any{"unitId": unit}, policeKey, defaultServerID)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "Discord") {
		t.Errorf("API key: expected 403 explaining Discord sign-in, got %d %s", w.Code, w.Body.String())
	}
	for _, role := range []string{"viewer", "dispatcher", "judge", "prosecutor"} {
		o := newOfficer(t, "Not-"+role, role, defaultServerID)
		if w := o.signOn(t, unit); w.Code != http.StatusForbidden {
			t.Errorf("%s: expected 403, got %d", role, w.Code)
		}
	}
	for _, role := range []string{"police", "supervisor", "admin"} {
		o := newOfficer(t, "Yes-"+role, role, defaultServerID)
		mustCode(t, o.signOn(t, unit), http.StatusOK, role+" signs on")
	}

	// A signed-in officer without the dashboard's CSRF header is refused:
	// another website can't sign them on behind their back.
	o := newOfficer(t, "Csrf", "police", defaultServerID)
	req := withServer(cookieReq("POST", "/api/me/unit", map[string]any{"unitId": unit}, o.cookie, false), defaultServerID)
	rec := httptest.NewRecorder()
	requireAuth(meUnitHandler)(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("no CSRF header: expected 403, got %d", rec.Code)
	}
}

func TestCrew_UnitHoldsFourOfficers(t *testing.T) {
	setupTestDB(t)
	unit := offDutyUnit(t, "BIG-1")
	for i := range maxCrew {
		mustCode(t, newOfficer(t, fmt.Sprintf("Officer%d", i), "police", defaultServerID).signOn(t, unit), http.StatusOK, "sign on")
	}
	mustCode(t, newOfficer(t, "Fifth", "police", defaultServerID).signOn(t, unit), http.StatusConflict, "a fifth officer")
}

// Racing sign-ons: an officer clicking two units at once ends up on one;
// eight officers rushing one unit leaves exactly four on it.
func TestCrew_ConcurrentSignOns(t *testing.T) {
	setupTestDB(t)
	o := newOfficer(t, "Quick", "police", defaultServerID)
	units := []int64{offDutyUnit(t, "R-1"), offDutyUnit(t, "R-2"), offDutyUnit(t, "R-3")}

	codes := make([]int, len(units))
	var wg sync.WaitGroup
	for i, u := range units {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = o.signOn(t, u).Code
		}()
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == http.StatusOK {
			ok++
		} else if c != http.StatusConflict {
			t.Errorf("unexpected status %d", c)
		}
	}
	var onUnits int
	db.QueryRow(`SELECT COUNT(*) FROM unit_crew WHERE user_id = ?`, o.id).Scan(&onUnits)
	if ok != 1 || onUnits != 1 {
		t.Errorf("one officer, three units at once: expected 1 success and 1 crew row, got %d and %d", ok, onUnits)
	}

	big := offDutyUnit(t, "RUSH-1")
	var officers []testOfficer
	for i := range 8 {
		officers = append(officers, newOfficer(t, fmt.Sprintf("Rush%d", i), "police", defaultServerID))
	}
	start := make(chan struct{})
	for _, off := range officers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			off.signOn(t, big)
		}()
	}
	close(start)
	wg.Wait()
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM unit_crew WHERE unit_id = ?`, big).Scan(&n)
	if n != maxCrew {
		t.Errorf("eight officers rushing one unit: expected exactly %d on it, got %d", maxCrew, n)
	}
	checkDispatchInvariants(t)
}

// ---------------------------------------------------------------------
// A call, from the officers' side
// ---------------------------------------------------------------------

func TestOfficer_WorkingACall(t *testing.T) {
	setupTestDB(t)
	rodriguez := newOfficer(t, "Rodriguez", "police", defaultServerID)
	chen := newOfficer(t, "Chen", "police", defaultServerID)
	adam := offDutyUnit(t, "1-ADAM-12")
	lincoln := offDutyUnit(t, "2-LINCOLN-5")
	mustCode(t, rodriguez.signOn(t, adam), http.StatusOK, "sign on")
	mustCode(t, chen.signOn(t, lincoln), http.StatusOK, "sign on")

	// Off a call: available and busy only.
	mustCode(t, rodriguez.setStatus(t, "busy"), http.StatusOK, "busy")
	mustCode(t, rodriguez.setStatus(t, "en_route"), http.StatusConflict, "en route without a call")
	mustCode(t, rodriguez.setStatus(t, "off_duty"), http.StatusBadRequest, "off duty is signing off")
	mustCode(t, rodriguez.setStatus(t, "available"), http.StatusOK, "available")

	// Dispatch sends 1-ADAM-12.
	c := newCallOn(t, defaultServerID, nil)
	mustCode(t, assign(t, c.ID, adam), http.StatusOK, "dispatch assigns")
	r := rodriguez.myUnit(t)
	if r.Call == nil || r.Call.ID != c.ID {
		t.Fatalf("Rodriguez should see the call on his unit, got %+v", r.Call)
	}

	mustCode(t, rodriguez.setStatus(t, "en_route"), http.StatusOK, "en route")
	if s := callStatus(t, c.ID); s != "en_route" {
		t.Errorf("call should follow its furthest unit (en route), is %s", s)
	}
	mustCode(t, rodriguez.setStatus(t, "busy"), http.StatusConflict, "busy while on a call")

	// Chen hears it and responds on his own.
	mustCode(t, chen.respond(t, c.ID), http.StatusOK, "Chen responds")
	if !timelineHas(t, c.ID, "Unit 2-LINCOLN-5 responding") {
		t.Error("self-dispatch should be in the timeline as responding")
	}

	mustCode(t, rodriguez.setStatus(t, "on_scene"), http.StatusOK, "on scene")
	mustCode(t, chen.setStatus(t, "en_route"), http.StatusOK, "backup en route")
	if s := callStatus(t, c.ID); s != "on_scene" {
		t.Errorf("one unit on scene, one en route: call should be on scene, is %s", s)
	}
	if s := unitStatus(t, lincoln); s != "en_route" {
		t.Errorf("backup unit keeps its own status: expected en_route, got %s", s)
	}
	mustCode(t, rodriguez.setStatus(t, "en_route"), http.StatusConflict, "going backwards")
	mustCode(t, rodriguez.setStatus(t, "on_scene"), http.StatusOK, "same status again (a repeat)")

	// The first unit clears; the call is now as far as the backup.
	mustCode(t, rodriguez.clear(t, ""), http.StatusOK, "Rodriguez clears")
	if s := unitStatus(t, adam); s != "available" {
		t.Errorf("cleared unit should be available, is %s", s)
	}
	if s := callStatus(t, c.ID); s != "en_route" {
		t.Errorf("after the on-scene unit cleared, call should be en route (Chen), is %s", s)
	}
	mustCode(t, rodriguez.clear(t, ""), http.StatusConflict, "clear again: not on a call")

	// The last unit closes the call, and has to say how it ended.
	mustCode(t, chen.clear(t, ""), http.StatusBadRequest, "last unit clears without a disposition")
	mustCode(t, chen.clear(t, "nonsense"), http.StatusBadRequest, "unknown disposition")
	mustCode(t, chen.clear(t, "report_taken"), http.StatusOK, "last unit closes the call")
	got := getCall(t, defaultServerID, c.ID)
	if got.Status != "closed" || got.Disposition != "report_taken" {
		t.Errorf("call should be closed with report_taken, got %s / %s", got.Status, got.Disposition)
	}
	if s := unitStatus(t, lincoln); s != "available" {
		t.Errorf("unit should be available after closing, is %s", s)
	}
	mustCode(t, chen.respond(t, c.ID), http.StatusConflict, "respond to a closed call")
	checkDispatchInvariants(t)
}

func TestOfficer_CannotLeaveUnitMidCall(t *testing.T) {
	setupTestDB(t)
	a := newOfficer(t, "Alpha", "police", defaultServerID)
	b := newOfficer(t, "Bravo", "police", defaultServerID)
	unit := offDutyUnit(t, "M-1")
	mustCode(t, a.signOn(t, unit), http.StatusOK, "sign on")
	mustCode(t, b.signOn(t, unit), http.StatusOK, "sign on")
	c := newCallOn(t, defaultServerID, nil)
	mustCode(t, assign(t, c.ID, unit), http.StatusOK, "assign")

	mustCode(t, a.signOff(t), http.StatusOK, "one of two signs off mid-call")
	mustCode(t, b.signOff(t), http.StatusConflict, "the last officer can't abandon the call")
	if r := b.myUnit(t); r.Unit == nil {
		t.Error("the refused sign-off must leave Bravo on the unit")
	}

	// Dispatch can't send an officer's unit off duty or delete it under them.
	mustCode(t, unassign(t, c.ID, unit), http.StatusOK, "dispatch takes the unit off the call")
	mustCode(t, do(t, unitByIDHandler, "PATCH", "/api/units/x", map[string]any{"status": "off_duty"}, dispatcherKey, defaultServerID, unit),
		http.StatusConflict, "off duty with crew aboard")
	mustCode(t, do(t, unitByIDHandler, "DELETE", "/api/units/x", nil, dispatcherKey, defaultServerID, unit),
		http.StatusConflict, "delete with crew aboard")
	mustCode(t, do(t, unitByIDHandler, "PATCH", "/api/units/x", map[string]any{"status": "busy"}, dispatcherKey, defaultServerID, unit),
		http.StatusOK, "busy is fine")
	checkDispatchInvariants(t)
}

// ---------------------------------------------------------------------
// Backup and supervisor requests
// ---------------------------------------------------------------------

func TestOfficer_BackupRequests(t *testing.T) {
	setupTestDB(t)
	a := newOfficer(t, "Alpha", "police", defaultServerID)
	b := newOfficer(t, "Bravo", "police", defaultServerID)
	ua := offDutyUnit(t, "A-1")
	ub := offDutyUnit(t, "B-1")
	mustCode(t, a.signOn(t, ua), http.StatusOK, "sign on")
	mustCode(t, b.signOn(t, ub), http.StatusOK, "sign on")

	mustCode(t, a.request(t, "backup"), http.StatusConflict, "request without a call")

	c := newCallOn(t, defaultServerID, map[string]any{"nature": "traffic_stop", "summary": "Stop on Dale Mabry"})
	if c.Priority != 3 {
		t.Fatalf("traffic stop should start at priority 3, got %d", c.Priority)
	}
	mustCode(t, a.respond(t, c.ID), http.StatusOK, "Alpha takes the stop")

	mustCode(t, a.request(t, "backup"), http.StatusOK, "backup")
	got := getCall(t, defaultServerID, c.ID)
	if got.BackupRequest == nil || got.BackupRequest.Urgent || got.BackupRequest.UnitID != int(ua) || got.Priority != 3 {
		t.Fatalf("plain backup: expected an open, non-urgent request from A-1 at priority 3, got %+v p%d", got.BackupRequest, got.Priority)
	}

	// It escalates: officer needs assistance.
	mustCode(t, a.request(t, "backup_urgent"), http.StatusOK, "urgent backup")
	got = getCall(t, defaultServerID, c.ID)
	if got.BackupRequest == nil || !got.BackupRequest.Urgent || got.Priority != 1 {
		t.Fatalf("urgent backup: expected urgent and priority 1, got %+v p%d", got.BackupRequest, got.Priority)
	}
	if !timelineHas(t, c.ID, "URGENT: officer needs assistance (A-1); priority 3 → 1") {
		t.Error("the urgent request should be in the timeline, with the priority change")
	}
	// A plain request afterwards doesn't downgrade it.
	mustCode(t, a.request(t, "backup"), http.StatusOK, "plain after urgent")
	if r := getCall(t, defaultServerID, c.ID).BackupRequest; r == nil || !r.Urgent {
		t.Error("an urgent request must not be downgraded")
	}

	// Another unit arriving answers it.
	mustCode(t, b.respond(t, c.ID), http.StatusOK, "Bravo responds")
	got = getCall(t, defaultServerID, c.ID)
	if got.BackupRequest != nil {
		t.Errorf("backup should be answered by B-1, still open: %+v", got.BackupRequest)
	}
	if !timelineHas(t, c.ID, "Backup request answered by B-1") {
		t.Error("the answer should be in the timeline")
	}
	if got.Priority != 1 {
		t.Errorf("priority stays where the emergency put it, got %d", got.Priority)
	}

	// Asked again later, dispatch can mark it handled by hand.
	mustCode(t, b.request(t, "backup"), http.StatusOK, "Bravo asks too")
	req := withServer(newReq("DELETE", "/api/calls/x/requests/backup", nil, viewerKey), defaultServerID)
	req.SetPathValue("id", fmt.Sprint(c.ID))
	req.SetPathValue("kind", "backup")
	rec := httptest.NewRecorder()
	requireAuth(callRequestByKindHandler)(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("a viewer can't mark requests handled: expected 403, got %d", rec.Code)
	}
	req = withServer(newReq("DELETE", "/api/calls/x/requests/backup", nil, dispatcherKey), defaultServerID)
	req.SetPathValue("id", fmt.Sprint(c.ID))
	req.SetPathValue("kind", "backup")
	rec = httptest.NewRecorder()
	requireAuth(callRequestByKindHandler)(rec, req)
	mustCode(t, rec, http.StatusOK, "dispatch marks backup handled")
	if getCall(t, defaultServerID, c.ID).BackupRequest != nil {
		t.Error("request should be gone after dispatch handled it")
	}
	checkDispatchInvariants(t)
}

// The unit that asked for backup doesn't answer its own request by being
// re-assigned; only another unit does.
func TestOfficer_OwnUnitDoesNotAnswerItsRequest(t *testing.T) {
	setupTestDB(t)
	a := newOfficer(t, "Alpha", "police", defaultServerID)
	ua := offDutyUnit(t, "SELF-1")
	mustCode(t, a.signOn(t, ua), http.StatusOK, "sign on")
	c := newCallOn(t, defaultServerID, nil)
	mustCode(t, a.respond(t, c.ID), http.StatusOK, "respond")
	mustCode(t, a.request(t, "backup"), http.StatusOK, "backup")
	mustCode(t, a.respond(t, c.ID), http.StatusOK, "respond again (already there)")
	if getCall(t, defaultServerID, c.ID).BackupRequest == nil {
		t.Error("the requesting unit itself must not answer the request")
	}
}

func TestOfficer_SupervisorRequests(t *testing.T) {
	setupTestDB(t)
	a := newOfficer(t, "Alpha", "police", defaultServerID)
	cop := newOfficer(t, "Bravo", "police", defaultServerID)
	sarge := newOfficer(t, "Sgt. Diaz", "supervisor", defaultServerID)
	ua, ub, us := offDutyUnit(t, "A-1"), offDutyUnit(t, "B-1"), offDutyUnit(t, "S-1")
	mustCode(t, a.signOn(t, ua), http.StatusOK, "sign on")
	mustCode(t, cop.signOn(t, ub), http.StatusOK, "sign on")
	mustCode(t, sarge.signOn(t, us), http.StatusOK, "sign on")

	c := newCallOn(t, defaultServerID, nil)
	mustCode(t, a.respond(t, c.ID), http.StatusOK, "respond")
	mustCode(t, a.request(t, "supervisor"), http.StatusOK, "supervisor requested")
	mustCode(t, a.request(t, "supervisor"), http.StatusOK, "asked twice")
	if r := getCall(t, defaultServerID, c.ID).SupervisorRequest; r == nil || r.By != "Alpha" {
		t.Fatalf("expected an open supervisor request by Alpha, got %+v", r)
	}

	// A patrol unit arriving isn't a supervisor.
	mustCode(t, cop.respond(t, c.ID), http.StatusOK, "Bravo responds")
	if getCall(t, defaultServerID, c.ID).SupervisorRequest == nil {
		t.Error("a unit without a supervisor must not answer a supervisor request")
	}
	// The sergeant's unit does.
	mustCode(t, sarge.respond(t, c.ID), http.StatusOK, "Sgt. Diaz responds")
	if getCall(t, defaultServerID, c.ID).SupervisorRequest != nil {
		t.Error("the supervisor's unit should answer the request")
	}
	if !timelineHas(t, c.ID, "Supervisor request answered by S-1 (Sgt. Diaz)") {
		t.Error("the answer should name the supervisor")
	}

	// Requests never outlive their call.
	mustCode(t, a.request(t, "backup"), http.StatusOK, "backup")
	mustCode(t, patchCall(t, c.ID, map[string]any{"version": getCall(t, defaultServerID, c.ID).Version, "status": "cancelled"}),
		http.StatusOK, "cancel the call")
	if got := getCall(t, defaultServerID, c.ID); got.BackupRequest != nil || got.SupervisorRequest != nil {
		t.Errorf("a finished call must have no open requests: %+v / %+v", got.BackupRequest, got.SupervisorRequest)
	}
	mustCode(t, a.request(t, "backup"), http.StatusConflict, "request after the call ended")
	checkDispatchInvariants(t)
}

// ---------------------------------------------------------------------
// Boundaries
// ---------------------------------------------------------------------

func TestOfficer_StaysInOwnLane(t *testing.T) {
	setupTestDB(t)
	other := addServer(t, "other-city")
	o := newOfficer(t, "Alpha", "police", defaultServerID)
	mine := offDutyUnit(t, "MINE-1")
	theirUnit := newUnitOn(t, other, "THEIRS-1")
	theirCall := newCallOn(t, other, nil)
	mustCode(t, o.signOn(t, theirUnit), http.StatusNotFound, "sign on to another server's unit")
	mustCode(t, o.signOn(t, mine), http.StatusOK, "sign on")
	mustCode(t, o.respond(t, theirCall.ID), http.StatusNotFound, "respond to another server's call")

	// Police can't do dispatch's job.
	c := newCallOn(t, defaultServerID, nil)
	mustCode(t, o.do(t, callUnitsHandler, "POST", "/api/calls/x/units", map[string]any{"unitId": mine}, c.ID), http.StatusForbidden, "assign")
	mustCode(t, o.do(t, callByIDHandler, "PATCH", "/api/calls/x", map[string]any{"version": 1, "status": "cancelled"}, c.ID),
		http.StatusForbidden, "change a call")

	// Bad input.
	for name, body := range map[string]any{
		"unknown kind":  map[string]any{"kind": "pizza"},
		"unknown field": map[string]any{"kind": "backup", "callId": 1},
	} {
		if w := o.do(t, meRequestHandler, "POST", "/api/me/unit/request", body); w.Code != http.StatusBadRequest {
			t.Errorf("request, %s: expected 400, got %d", name, w.Code)
		}
	}
	for _, s := range []string{"closed", "dispatched", "AVAILABLE", ""} {
		if w := o.setStatus(t, s); w.Code != http.StatusBadRequest {
			t.Errorf("status %q: expected 400, got %d", s, w.Code)
		}
	}
	mustCode(t, o.do(t, meUnitHandler, "POST", "/api/me/unit", map[string]any{"unitId": 0}), http.StatusBadRequest, "no unit id")
}

// Officers and dispatchers all working at once: no server errors, and the
// data stays consistent (including: a call's status is its furthest unit's).
//
// The officers act like real ones: each looks at its own unit first and
// picks something that makes sense (respond when free; move on, ask for
// help or clear when on a call), so most of the work is real changes that
// race each other, not requests refused for being nonsense. A dispatcher
// keeps new calls coming and pulls units off calls at the same time.
func TestOfficer_ConcurrentShift(t *testing.T) {
	setupTestDB(t)
	var officers []testOfficer
	for i := range 6 {
		o := newOfficer(t, fmt.Sprintf("Unit%d", i), "police", defaultServerID)
		mustCode(t, o.signOn(t, offDutyUnit(t, fmt.Sprintf("C-%d", i))), http.StatusOK, "sign on")
		officers = append(officers, o)
	}
	var callsMu sync.Mutex
	var calls []int64
	for range 6 {
		calls = append(calls, newCallOn(t, defaultServerID, nil).ID)
	}
	pickCall := func(rnd *rand.Rand) int64 {
		callsMu.Lock()
		defer callsMu.Unlock()
		return calls[rnd.IntN(len(calls))]
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	record := func(who string, w *httptest.ResponseRecorder) {
		mu.Lock()
		codes[w.Code]++
		mu.Unlock()
		if w.Code >= 500 {
			t.Errorf("%s: server error %d %s", who, w.Code, w.Body.String())
		}
	}
	for i, o := range officers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rnd := rand.New(rand.NewPCG(uint64(i), 7))
			for range 30 {
				mine := o.myUnit(t)
				if mine.Unit == nil {
					t.Errorf("%s lost their unit", o.name)
					return
				}
				switch {
				case mine.Call == nil:
					record(o.name, o.respond(t, pickCall(rnd)))
				case mine.Unit.Status == "dispatched":
					record(o.name, o.setStatus(t, "en_route"))
				case mine.Unit.Status == "en_route":
					record(o.name, o.setStatus(t, "on_scene"))
				default: // on scene
					switch rnd.IntN(4) {
					case 0:
						record(o.name, o.request(t, []string{"backup", "backup_urgent", "supervisor"}[rnd.IntN(3)]))
					default:
						record(o.name, o.clear(t, "report_taken"))
					}
				}
			}
		}()
	}
	// The dispatcher: new calls keep coming in, and units get pulled off.
	wg.Add(1)
	go func() {
		defer wg.Done()
		rnd := rand.New(rand.NewPCG(99, 7))
		for i := range 40 {
			if i%4 == 0 {
				w := do(t, callsHandler, "POST", "/api/calls", map[string]any{"nature": "robbery", "summary": "stress"}, dispatcherKey, defaultServerID)
				record("dispatcher", w)
				var c dispatchCall
				if json.Unmarshal(w.Body.Bytes(), &c) == nil && c.ID != 0 {
					callsMu.Lock()
					calls = append(calls, c.ID)
					callsMu.Unlock()
				}
				continue
			}
			c := pickCall(rnd)
			var u int64
			db.QueryRow(`SELECT id FROM units WHERE current_call_id = ? LIMIT 1`, c).Scan(&u)
			if u != 0 {
				record("dispatcher", unassign(t, c, u))
			}
		}
	}()
	wg.Wait()
	t.Logf("answers: %v", codes)
	// The point is racing real changes: well over half of 180 officer
	// actions are real changes even with heavy contention (measured ~120+;
	// a floor of 60 leaves wide room for slow CI machines).
	if codes[http.StatusOK]+codes[http.StatusCreated] < 60 {
		t.Errorf("too few successful actions to mean anything: %v", codes)
	}
	if codes[http.StatusBadRequest] > 0 {
		t.Errorf("officers only send sensible requests here, yet %d were refused as invalid", codes[http.StatusBadRequest])
	}
	checkDispatchInvariants(t)
}
