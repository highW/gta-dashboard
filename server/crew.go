package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// ---------------------------------------------------------------------
// Crews and officers: the patrol side of dispatch.
//
// An officer (a member with the police or supervisor role, signed in with
// Discord, so the system knows who they are) signs on to a unit at the
// start of a shift and off at the end. A unit has up to maxCrew officers;
// an officer is on one unit at a time. A unit with nobody signed on is off
// duty.
//
// Each unit on a call has its own progress: dispatched → en route → on
// scene. Backup can be en route while the first unit is on scene. The
// call's status is always its furthest unit's (recomputeCallStatus), or
// pending when no unit is on it.
//
// What an officer can do for THEIR OWN unit (everything else is dispatch):
//   - set it available or busy while off a call
//   - move it en route / on scene on its call (forward only)
//   - respond to an active call on their own (self-dispatch)
//   - clear from the call; the last unit closes it with a disposition
//   - request backup, urgent backup (officer needs assistance: the call
//     goes to priority 1), or a supervisor
//
// A backup request is answered when another unit joins the call, and a
// supervisor request when a unit with a supervisor on its crew joins; both
// clear by themselves then. Dispatch can also mark them handled.
// ---------------------------------------------------------------------

const maxCrew = 4

// A unit with a supervisor (or admin) on its crew answers a supervisor
// request.
func isSupervisorRole(name string) bool { return name == "supervisor" || name == "admin" }

type crewMember struct {
	UserID int    `json:"userId"`
	Name   string `json:"name"`
	Role   string `json:"role"`
}

// unitRank: how far along a unit is on its call.
var unitRank = map[string]int{callDispatched: 1, callEnRoute: 2, callOnScene: 3}

// refusal is a "no" with a reason (404 or 409) from inside a transaction:
// returned as an error, it rolls everything back and becomes the answer.
type refusal struct {
	code int
	msg  string
}

func (r refusal) Error() string { return r.msg }

func refuse(code int, format string, args ...any) error {
	return refusal{code: code, msg: fmt.Sprintf(format, args...)}
}

// crewForUnits returns each unit's crew, in one query.
func crewForUnits(q querier, serverID int, unitIDs []int) (map[int][]crewMember, error) {
	out := map[int][]crewMember{}
	if len(unitIDs) == 0 {
		return out, nil
	}
	args := []any{serverID, serverID}
	marks := make([]string, len(unitIDs))
	for i, id := range unitIDs {
		marks[i] = "?"
		args = append(args, id)
	}
	rows, err := q.Query(`SELECT c.unit_id, u.id, u.display_name, COALESCE(m.role, '')
		FROM unit_crew c
		JOIN users u ON u.id = c.user_id
		LEFT JOIN memberships m ON m.user_id = c.user_id AND m.server_id = ?
		WHERE c.server_id = ? AND c.unit_id IN (`+strings.Join(marks, ",")+`)
		ORDER BY c.joined_at, u.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var unitID int
		var m crewMember
		if err := rows.Scan(&unitID, &m.UserID, &m.Name, &m.Role); err != nil {
			return nil, err
		}
		out[unitID] = append(out[unitID], m)
	}
	return out, rows.Err()
}

// recomputeCallStatus sets a live call's status from its units: the
// furthest along, or pending with none. The caller holds the call's lock and
// bumps its version.
func recomputeCallStatus(q querier, serverID int, callID int64, current string) (string, error) {
	if callIsFinal(current) {
		return current, nil
	}
	rows, err := q.Query(`SELECT status FROM units WHERE current_call_id = ? AND server_id = ?`, callID, serverID)
	if err != nil {
		return "", err
	}
	best := callPending
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return "", err
		}
		if unitRank[s] > unitRank[best] {
			best = s
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	if best != current {
		if _, err := q.Exec(`UPDATE calls SET status = ? WHERE id = ? AND server_id = ?`, best, callID, serverID); err != nil {
			return "", err
		}
	}
	return best, nil
}

func touchCall(q querier, serverID int, callID int64) error {
	_, err := q.Exec(`UPDATE calls SET updated_at = UTC_TIMESTAMP(), version = version + 1 WHERE id = ? AND server_id = ?`, callID, serverID)
	return err
}

func statusChange(from, to string) string {
	if from == to {
		return ""
	}
	return fmt.Sprintf("; status: %s → %s", words(from), words(to))
}

// attachUnit puts an available unit on a live call (dispatch assigning it,
// or its own crew responding). c must be locked by the caller. Already on
// this call is a harmless repeat. Answers open backup / supervisor requests.
func attachUnit(tx querier, serverID int, c dispatchCall, unitID int, actor string, selfDispatched bool) error {
	if callIsFinal(c.Status) {
		return refuse(http.StatusConflict, "This call is %s: no units can join it", c.Status)
	}
	var callsign, status string
	var onCall sql.NullInt64
	err := tx.QueryRow(`SELECT callsign, status, current_call_id FROM units WHERE id = ? AND server_id = ? FOR UPDATE`,
		unitID, serverID).Scan(&callsign, &status, &onCall)
	if errors.Is(err, sql.ErrNoRows) {
		return refuse(http.StatusNotFound, "Unit not found")
	}
	if err != nil {
		return err
	}
	if onCall.Valid && onCall.Int64 == c.ID {
		return nil // already on this call (a double click)
	}
	if status != unitAvailable {
		return refuse(http.StatusConflict, "Unit %s is %s, not available", callsign, words(status))
	}
	if _, err := tx.Exec(`UPDATE units SET status = ?, current_call_id = ?, updated_at = UTC_TIMESTAMP()
		WHERE id = ? AND server_id = ?`, callDispatched, c.ID, unitID, serverID); err != nil {
		return err
	}
	newStatus, err := recomputeCallStatus(tx, serverID, c.ID, c.Status)
	if err != nil {
		return err
	}
	if err := touchCall(tx, serverID, c.ID); err != nil {
		return err
	}
	detail := "Unit " + callsign + " assigned"
	if selfDispatched {
		detail = "Unit " + callsign + " responding"
	}
	if err := addCallLog(tx, serverID, c.ID, actor, "unit_assigned", detail+statusChange(c.Status, newStatus)); err != nil {
		return err
	}

	// Another unit joining answers a backup request.
	if c.BackupRequest != nil && c.BackupRequest.UnitID != unitID {
		if _, err := tx.Exec(`UPDATE calls SET backup_requested_at = NULL, backup_urgent = 0,
				backup_requested_by = NULL, backup_requested_unit = NULL WHERE id = ? AND server_id = ?`, c.ID, serverID); err != nil {
			return err
		}
		if err := addCallLog(tx, serverID, c.ID, actor, "request", "Backup request answered by "+callsign); err != nil {
			return err
		}
	}
	// A unit with a supervisor on board answers a supervisor request.
	if c.SupervisorRequest != nil {
		crews, err := crewForUnits(tx, serverID, []int{unitID})
		if err != nil {
			return err
		}
		for _, m := range crews[unitID] {
			if isSupervisorRole(m.Role) {
				if _, err := tx.Exec(`UPDATE calls SET supervisor_requested_at = NULL, supervisor_requested_by = NULL
					WHERE id = ? AND server_id = ?`, c.ID, serverID); err != nil {
					return err
				}
				if err := addCallLog(tx, serverID, c.ID, actor, "request",
					fmt.Sprintf("Supervisor request answered by %s (%s)", callsign, m.Name)); err != nil {
					return err
				}
				break
			}
		}
	}
	return nil
}

// detachUnit takes a unit off a live call; it becomes available. c must be
// locked by the caller. how is "removed" (dispatch) or "cleared" (its crew).
func detachUnit(tx querier, serverID int, c dispatchCall, unitID int, actor, how string) error {
	var callsign string
	err := tx.QueryRow(`SELECT callsign FROM units WHERE id = ? AND server_id = ? AND current_call_id = ? FOR UPDATE`,
		unitID, serverID, c.ID).Scan(&callsign)
	if errors.Is(err, sql.ErrNoRows) {
		return refuse(http.StatusNotFound, "That unit is not on this call")
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE units SET status = ?, current_call_id = NULL, updated_at = UTC_TIMESTAMP()
		WHERE id = ? AND server_id = ?`, unitAvailable, unitID, serverID); err != nil {
		return err
	}
	newStatus, err := recomputeCallStatus(tx, serverID, c.ID, c.Status)
	if err != nil {
		return err
	}
	if err := touchCall(tx, serverID, c.ID); err != nil {
		return err
	}
	return addCallLog(tx, serverID, c.ID, actor, "unit_unassigned", "Unit "+callsign+" "+how+statusChange(c.Status, newStatus))
}

// finishCall closes or cancels a live call: units go back to available and
// open requests are dropped. c must be locked by the caller; disposition is
// required to close.
func finishCall(tx querier, serverID int, c dispatchCall, to, disposition, actor string) error {
	if _, err := tx.Exec(`UPDATE units SET status = ?, current_call_id = NULL, updated_at = UTC_TIMESTAMP()
		WHERE current_call_id = ? AND server_id = ?`, unitAvailable, c.ID, serverID); err != nil {
		return err
	}
	var disp any
	if to == callClosed {
		disp = disposition
	}
	if _, err := tx.Exec(`UPDATE calls SET status = ?, disposition = COALESCE(?, disposition), closed_at = UTC_TIMESTAMP(),
			backup_requested_at = NULL, backup_urgent = 0, backup_requested_by = NULL, backup_requested_unit = NULL,
			supervisor_requested_at = NULL, supervisor_requested_by = NULL,
			updated_at = UTC_TIMESTAMP(), version = version + 1
		WHERE id = ? AND server_id = ?`, to, disp, c.ID, serverID); err != nil {
		return err
	}
	detail := fmt.Sprintf("Status: %s → %s", words(c.Status), words(to))
	if to == callClosed {
		detail += " (" + words(disposition) + ")"
	}
	return addCallLog(tx, serverID, c.ID, actor, "status", detail)
}

// ---------------------------------------------------------------------
// The officer's own unit: /api/me/unit...
// ---------------------------------------------------------------------

// officer checks the caller may work a unit: the right role, and signed in
// as a person (an API key has no one to put on a crew).
func officer(w http.ResponseWriter, r *http.Request) (identity, bool) {
	id, _ := identityFrom(r)
	if !can(r, permPatrol) {
		forbidden(w)
		return id, false
	}
	if id.UserID == 0 {
		http.Error(w, "Sign in with Discord to join a unit: an API key isn't a person", http.StatusForbidden)
		return id, false
	}
	return id, true
}

// myUnitID returns the unit the officer is signed on to, or 0.
func myUnitID(q querier, serverID, userID int, lock bool) (int, error) {
	query := `SELECT unit_id FROM unit_crew WHERE server_id = ? AND user_id = ?`
	if lock {
		query += ` FOR UPDATE`
	}
	var unitID int
	err := q.QueryRow(query, serverID, userID).Scan(&unitID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return unitID, err
}

// lockMyUnitAndCall locks, in the fixed order call then unit, the officer's
// unit and the call it is on (if any). The unit's call is read first without
// a lock; if it changed before the locks were taken, the officer is asked to
// try again rather than acting on a call their unit already left.
func lockMyUnitAndCall(tx querier, serverID, userID int) (unitID int, callsign, status string, call *dispatchCall, err error) {
	unitID, err = myUnitID(tx, serverID, userID, true)
	if err != nil {
		return
	}
	if unitID == 0 {
		err = refuse(http.StatusConflict, "You aren't signed on to a unit")
		return
	}
	var seen sql.NullInt64
	if err = tx.QueryRow(`SELECT current_call_id FROM units WHERE id = ? AND server_id = ?`, unitID, serverID).Scan(&seen); err != nil {
		return
	}
	if seen.Valid {
		c, e := loadCall(tx, serverID, seen.Int64, true)
		if e != nil {
			err = e
			return
		}
		call = &c
	}
	var now sql.NullInt64
	if err = tx.QueryRow(`SELECT callsign, status, current_call_id FROM units WHERE id = ? AND server_id = ? FOR UPDATE`,
		unitID, serverID).Scan(&callsign, &status, &now); err != nil {
		return
	}
	if now.Valid != seen.Valid || now.Int64 != seen.Int64 {
		err = refuse(http.StatusConflict, "Your unit's call just changed: try again")
	}
	return
}

type myUnitResponse struct {
	Unit *dispatchUnit `json:"unit"`
	Call *dispatchCall `json:"call"`
}

// meUnitHandler: GET shows the officer's unit and call. POST {"unitId": n}
// signs on to a unit. DELETE signs off.
func meUnitHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := officer(w, r)
	if !ok {
		return
	}
	serverID := serverFor(r)
	switch r.Method {
	case http.MethodGet:
		writeMyUnit(w, serverID, id.UserID, http.StatusOK)

	case http.MethodPost:
		var body struct {
			UnitID int `json:"unitId"`
		}
		if !decodeStrict(w, r, &body) {
			return
		}
		if body.UnitID <= 0 {
			http.Error(w, "unitId is required", http.StatusBadRequest)
			return
		}
		var onCall sql.NullInt64
		if !inTx(w, func(tx *sql.Tx) (bool, error) {
			var callsign, status string
			err := tx.QueryRow(`SELECT callsign, status, current_call_id FROM units WHERE id = ? AND server_id = ? FOR UPDATE`,
				body.UnitID, serverID).Scan(&callsign, &status, &onCall)
			if errors.Is(err, sql.ErrNoRows) {
				return false, refuse(http.StatusNotFound, "Unit not found")
			}
			if err != nil {
				return false, err
			}
			current, err := myUnitID(tx, serverID, id.UserID, true)
			if err != nil {
				return false, err
			}
			if current == body.UnitID {
				return false, nil // already on it
			}
			if current != 0 {
				return false, refuse(http.StatusConflict, "You're signed on to another unit: sign off first")
			}
			var n int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM unit_crew WHERE unit_id = ? AND server_id = ?`, body.UnitID, serverID).Scan(&n); err != nil {
				return false, err
			}
			if n >= maxCrew {
				return false, refuse(http.StatusConflict, "Unit %s already has %d officers", callsign, maxCrew)
			}
			if _, err := tx.Exec(`INSERT INTO unit_crew (server_id, user_id, unit_id, joined_at) VALUES (?, ?, ?, UTC_TIMESTAMP())`,
				serverID, id.UserID, body.UnitID); err != nil {
				if isDuplicateKeyError(err) { // signed on elsewhere at the same moment
					return false, refuse(http.StatusConflict, "You're signed on to another unit: sign off first")
				}
				return false, err
			}
			if status == unitOffDuty {
				_, err = tx.Exec(`UPDATE units SET status = ?, updated_at = UTC_TIMESTAMP() WHERE id = ? AND server_id = ?`,
					unitAvailable, body.UnitID, serverID)
			}
			return false, err
		}) {
			return
		}
		notifyCrewChange(serverID, onCall)
		writeMyUnit(w, serverID, id.UserID, http.StatusOK)

	case http.MethodDelete:
		var onCall sql.NullInt64
		if !inTx(w, func(tx *sql.Tx) (bool, error) {
			unitID, err := myUnitID(tx, serverID, id.UserID, true)
			if err != nil {
				return false, err
			}
			if unitID == 0 {
				return false, nil // not on a unit: nothing to do
			}
			var callsign string
			if err := tx.QueryRow(`SELECT callsign, current_call_id FROM units WHERE id = ? AND server_id = ? FOR UPDATE`,
				unitID, serverID).Scan(&callsign, &onCall); err != nil {
				return false, err
			}
			var n int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM unit_crew WHERE unit_id = ? AND server_id = ?`, unitID, serverID).Scan(&n); err != nil {
				return false, err
			}
			if onCall.Valid && n == 1 {
				return false, refuse(http.StatusConflict, "Unit %s is on call %d and you're its last officer: clear from the call first", callsign, onCall.Int64)
			}
			if _, err := tx.Exec(`DELETE FROM unit_crew WHERE server_id = ? AND user_id = ?`, serverID, id.UserID); err != nil {
				return false, err
			}
			if n == 1 { // the last one out: the unit goes off duty
				_, err = tx.Exec(`UPDATE units SET status = ?, updated_at = UTC_TIMESTAMP() WHERE id = ? AND server_id = ?`,
					unitOffDuty, unitID, serverID)
			}
			return false, err
		}) {
			return
		}
		notifyCrewChange(serverID, onCall)
		writeMyUnit(w, serverID, id.UserID, http.StatusOK)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// A crew change shows on the units panel, and on the call card if the unit
// is on one.
func notifyCrewChange(serverID int, onCall sql.NullInt64) {
	notifyDispatch(serverID, dispatchEvent{Type: "unit.updated"})
	if onCall.Valid {
		notifyDispatch(serverID, dispatchEvent{Type: "call.updated", CallID: onCall.Int64})
	}
}

func writeMyUnit(w http.ResponseWriter, serverID, userID int, code int) {
	resp := myUnitResponse{}
	unitID, err := myUnitID(db, serverID, userID, false)
	if err != nil {
		serverError(w, err)
		return
	}
	if unitID != 0 {
		var u dispatchUnit
		var call sql.NullInt64
		err := db.QueryRow(`SELECT id, callsign, status, current_call_id, DATE_FORMAT(updated_at, `+utcFormat+`)
			FROM units WHERE id = ? AND server_id = ?`, unitID, serverID).Scan(&u.ID, &u.Callsign, &u.Status, &call, &u.UpdatedAt)
		if err != nil {
			serverError(w, err)
			return
		}
		crews, err := crewForUnits(db, serverID, []int{unitID})
		if err != nil {
			serverError(w, err)
			return
		}
		u.Crew = nonNilCrew(crews[unitID])
		if call.Valid {
			u.CurrentCallID = &call.Int64
			c, err := loadCall(db, serverID, call.Int64, false)
			if err != nil {
				serverError(w, err)
				return
			}
			resp.Call = &c
		}
		resp.Unit = &u
	}
	writeJSON(w, code, resp)
}

func nonNilCrew(c []crewMember) []crewMember {
	if c == nil {
		return []crewMember{}
	}
	return c
}

// meUnitStatusHandler: POST {"status": ...}. Off a call: available or busy.
// On a call: en_route or on_scene, forward only.
func meUnitStatusHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, ok := officer(w, r)
	if !ok {
		return
	}
	serverID := serverFor(r)
	var body struct {
		Status string `json:"status"`
	}
	if !decodeStrict(w, r, &body) {
		return
	}
	var callID int64
	if !inTx(w, func(tx *sql.Tx) (bool, error) {
		unitID, callsign, status, c, err := lockMyUnitAndCall(tx, serverID, id.UserID)
		if err != nil {
			return false, err
		}
		known := map[string]bool{unitAvailable: true, unitBusy: true, callEnRoute: true, callOnScene: true}
		if !known[body.Status] {
			return false, refuse(http.StatusBadRequest, "status must be available, busy, en_route or on_scene (sign off to go off duty)")
		}
		// A known status that doesn't fit the unit's situation right now
		// (often: dispatch just moved the unit) is a conflict, not a bad
		// request: the officer's screen is out of date.
		if c == nil {
			if body.Status != unitAvailable && body.Status != unitBusy {
				return false, refuse(http.StatusConflict, "Your unit isn't on a call: it can be available or busy")
			}
			_, err = tx.Exec(`UPDATE units SET status = ?, updated_at = UTC_TIMESTAMP() WHERE id = ? AND server_id = ?`,
				body.Status, unitID, serverID)
			return false, err
		}
		callID = c.ID
		if body.Status != callEnRoute && body.Status != callOnScene {
			return false, refuse(http.StatusConflict, "Your unit is on a call: it can go en route or on scene; to leave the call, clear from it")
		}
		if unitRank[body.Status] < unitRank[status] {
			return false, refuse(http.StatusConflict, "Unit %s is already %s", callsign, words(status))
		}
		if body.Status == status {
			return false, nil
		}
		if _, err := tx.Exec(`UPDATE units SET status = ?, updated_at = UTC_TIMESTAMP() WHERE id = ? AND server_id = ?`,
			body.Status, unitID, serverID); err != nil {
			return false, err
		}
		newStatus, err := recomputeCallStatus(tx, serverID, c.ID, c.Status)
		if err != nil {
			return false, err
		}
		if err := touchCall(tx, serverID, c.ID); err != nil {
			return false, err
		}
		return false, addCallLog(tx, serverID, c.ID, actorName(r), "unit_status",
			"Unit "+callsign+" "+strings.ToLower(words(body.Status))+statusChange(c.Status, newStatus))
	}) {
		return
	}
	notifyDispatch(serverID, dispatchEvent{Type: "unit.updated"})
	if callID != 0 {
		notifyDispatch(serverID, dispatchEvent{Type: "call.updated", CallID: callID})
	}
	writeMyUnit(w, serverID, id.UserID, http.StatusOK)
}

// meRespondHandler: POST {"callId": n}: the officer's available unit joins
// a live call on its own (self-dispatch).
func meRespondHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, ok := officer(w, r)
	if !ok {
		return
	}
	serverID := serverFor(r)
	var body struct {
		CallID int64 `json:"callId"`
	}
	if !decodeStrict(w, r, &body) {
		return
	}
	if body.CallID <= 0 {
		http.Error(w, "callId is required", http.StatusBadRequest)
		return
	}
	if !inTx(w, func(tx *sql.Tx) (bool, error) {
		// Lock order: the call, then the unit.
		c, err := loadCall(tx, serverID, body.CallID, true)
		if errors.Is(err, sql.ErrNoRows) {
			return false, refuse(http.StatusNotFound, "Call not found")
		}
		if err != nil {
			return false, err
		}
		unitID, err := myUnitID(tx, serverID, id.UserID, true)
		if err != nil {
			return false, err
		}
		if unitID == 0 {
			return false, refuse(http.StatusConflict, "You aren't signed on to a unit")
		}
		return false, attachUnit(tx, serverID, c, unitID, actorName(r), true)
	}) {
		return
	}
	notifyDispatch(serverID, dispatchEvent{Type: "call.updated", CallID: body.CallID})
	notifyDispatch(serverID, dispatchEvent{Type: "unit.updated"})
	writeMyUnit(w, serverID, id.UserID, http.StatusOK)
}

// meClearHandler: POST {"disposition": "..."}: the officer's unit leaves its
// call. If it is the last unit there, the call closes, and the disposition
// is required.
func meClearHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, ok := officer(w, r)
	if !ok {
		return
	}
	serverID := serverFor(r)
	var body struct {
		Disposition string `json:"disposition"`
	}
	if !decodeStrict(w, r, &body) {
		return
	}
	if body.Disposition != "" && !callDispositions[body.Disposition] {
		http.Error(w, "disposition must be report_taken, arrest_made, citation_issued, no_action, unfounded, referred or other", http.StatusBadRequest)
		return
	}
	var callID int64
	if !inTx(w, func(tx *sql.Tx) (bool, error) {
		unitID, _, _, c, err := lockMyUnitAndCall(tx, serverID, id.UserID)
		if err != nil {
			return false, err
		}
		if c == nil {
			return false, refuse(http.StatusConflict, "Your unit isn't on a call")
		}
		callID = c.ID
		if len(c.Units) > 1 {
			return false, detachUnit(tx, serverID, *c, unitID, actorName(r), "cleared")
		}
		if body.Disposition == "" {
			return false, refuse(http.StatusBadRequest, "You're the last unit on this call: clearing closes it, so say how it ended (disposition)")
		}
		return false, finishCall(tx, serverID, *c, callClosed, body.Disposition, actorName(r))
	}) {
		return
	}
	notifyDispatch(serverID, dispatchEvent{Type: "call.updated", CallID: callID})
	notifyDispatch(serverID, dispatchEvent{Type: "unit.updated"})
	writeMyUnit(w, serverID, id.UserID, http.StatusOK)
}

// meRequestHandler: POST {"kind": "backup" | "backup_urgent" | "supervisor"}
// from an officer whose unit is on a call. Urgent backup (officer needs
// assistance) also makes the call priority 1. Every request alerts the
// dispatch board.
func meRequestHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id, ok := officer(w, r)
	if !ok {
		return
	}
	serverID := serverFor(r)
	var body struct {
		Kind string `json:"kind"`
	}
	if !decodeStrict(w, r, &body) {
		return
	}
	if body.Kind != "backup" && body.Kind != "backup_urgent" && body.Kind != "supervisor" {
		http.Error(w, "kind must be backup, backup_urgent or supervisor", http.StatusBadRequest)
		return
	}
	actor := actorName(r)
	var callID int64
	if !inTx(w, func(tx *sql.Tx) (bool, error) {
		unitID, callsign, _, c, err := lockMyUnitAndCall(tx, serverID, id.UserID)
		if err != nil {
			return false, err
		}
		if c == nil {
			return false, refuse(http.StatusConflict, "Your unit isn't on a call: requests are made from a call")
		}
		callID = c.ID
		switch body.Kind {
		case "supervisor":
			if c.SupervisorRequest != nil {
				return false, nil // already asked
			}
			if _, err := tx.Exec(`UPDATE calls SET supervisor_requested_at = UTC_TIMESTAMP(), supervisor_requested_by = ?
				WHERE id = ? AND server_id = ?`, actor, c.ID, serverID); err != nil {
				return false, err
			}
			if err := addCallLog(tx, serverID, c.ID, actor, "request", "Supervisor requested by "+callsign); err != nil {
				return false, err
			}
		default:
			urgent := body.Kind == "backup_urgent"
			if c.BackupRequest != nil && (c.BackupRequest.Urgent || !urgent) {
				return false, nil // already asked (an urgent request isn't downgraded)
			}
			if _, err := tx.Exec(`UPDATE calls SET backup_requested_at = UTC_TIMESTAMP(), backup_urgent = ?,
					backup_requested_by = ?, backup_requested_unit = ?,
					priority = IF(?, 1, priority) WHERE id = ? AND server_id = ?`,
				urgent, actor, unitID, urgent, c.ID, serverID); err != nil {
				return false, err
			}
			detail := "Backup requested by " + callsign
			if urgent {
				detail = "URGENT: officer needs assistance (" + callsign + ")"
				if c.Priority != 1 {
					detail += fmt.Sprintf("; priority %d → 1", c.Priority)
				}
			}
			if err := addCallLog(tx, serverID, c.ID, actor, "request", detail); err != nil {
				return false, err
			}
		}
		return false, touchCall(tx, serverID, c.ID)
	}) {
		return
	}
	notifyDispatch(serverID, dispatchEvent{Type: "call.alert", CallID: callID})
	writeMyUnit(w, serverID, id.UserID, http.StatusOK)
}

// callRequestByKindHandler: DELETE /api/calls/{id}/requests/{kind}: dispatch
// marks a backup or supervisor request as handled.
func callRequestByKindHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !can(r, permDispatch) {
		forbidden(w)
		return
	}
	serverID := serverFor(r)
	callID, ok := pathID(r, "id")
	kind := r.PathValue("kind")
	if !ok || (kind != "backup" && kind != "supervisor") {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	if !inTx(w, func(tx *sql.Tx) (bool, error) {
		c, err := loadCall(tx, serverID, callID, true)
		if errors.Is(err, sql.ErrNoRows) {
			return false, refuse(http.StatusNotFound, "Call not found")
		}
		if err != nil {
			return false, err
		}
		if (kind == "backup" && c.BackupRequest == nil) || (kind == "supervisor" && c.SupervisorRequest == nil) {
			return false, nil // nothing open: already handled
		}
		query := `UPDATE calls SET backup_requested_at = NULL, backup_urgent = 0, backup_requested_by = NULL, backup_requested_unit = NULL`
		detail := "Backup request marked handled"
		if kind == "supervisor" {
			query = `UPDATE calls SET supervisor_requested_at = NULL, supervisor_requested_by = NULL`
			detail = "Supervisor request marked handled"
		}
		if _, err := tx.Exec(query+`, updated_at = UTC_TIMESTAMP(), version = version + 1 WHERE id = ? AND server_id = ?`,
			callID, serverID); err != nil {
			return false, err
		}
		return false, addCallLog(tx, serverID, callID, actorName(r), "request", detail)
	}) {
		return
	}
	notifyDispatch(serverID, dispatchEvent{Type: "call.updated", CallID: callID})
	respondCall(w, serverID, callID, http.StatusOK)
}
