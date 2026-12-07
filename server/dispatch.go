package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-sql-driver/mysql"
)

// ---------------------------------------------------------------------
// Dispatch (CAD): calls for service and the units that answer them.
//
// A call comes from the game (every call_911 and crime_reported event makes
// one, see ingest.go) or from a dispatcher (POST /api/calls). It moves:
//
//	pending ──assign a unit──► dispatched ──► en_route ──► on_scene ──► closed
//	   │  ◄──last unit removed──┘  │              │                       ▲
//	   │                           └──────────────┴──► closed ────────────┘
//	   └──► closed / cancelled          (cancelled from anything before on_scene)
//
// closed and cancelled are final: nothing about the call changes again
// except added notes. Closing needs a disposition (how it ended).
//
// A unit is on at most one call. Its status follows the call: dispatched
// when assigned, en_route / on_scene with the call, back to available when
// the call ends or it is taken off. Off a call, dispatch sets it to
// available, busy or off_duty; only an available unit can be assigned.
//
// Two dispatchers working the same call can't silently overwrite each
// other: a change to a call names the version it was based on, and is
// refused (409) if someone changed the call in between. Every change runs
// in a transaction that locks the call first, then units, always in that
// order, so concurrent changes can't deadlock or leave a unit on two calls.
//
// Every change is written to the call's timeline (call_log) with who made
// it. The audit log records the request as well.
// ---------------------------------------------------------------------

const (
	callPending    = "pending"
	callDispatched = "dispatched"
	callEnRoute    = "en_route"
	callOnScene    = "on_scene"
	callClosed     = "closed"
	callCancelled  = "cancelled"

	unitAvailable = "available"
	unitBusy      = "busy"
	unitOffDuty   = "off_duty"

	maxDispatchBody = 16 << 10
	gameServerActor = "game server"
)

// callTransitions: the status changes a dispatcher may make directly. The
// two automatic ones (pending → dispatched when a unit is assigned, back to
// pending when the last unit is removed) happen only through units.
var callTransitions = map[string]map[string]bool{
	callPending:    {callClosed: true, callCancelled: true},
	callDispatched: {callEnRoute: true, callOnScene: true, callClosed: true, callCancelled: true},
	callEnRoute:    {callOnScene: true, callClosed: true, callCancelled: true},
	callOnScene:    {callClosed: true},
}

var callStatuses = map[string]bool{
	callPending: true, callDispatched: true, callEnRoute: true, callOnScene: true, callClosed: true, callCancelled: true,
}

func callIsFinal(status string) bool { return status == callClosed || status == callCancelled }

// callNatures: what a call is about. The game sends call_911 and the crime
// types; a dispatcher can also log the others.
var callNatures = map[string]bool{
	"call_911": true, "shots_fired": true, "robbery": true, "assault": true, "vehicle_theft": true,
	"burglary": true, "pursuit": true, "traffic_stop": true, "suspicious_person": true,
	"welfare_check": true, "other": true,
}

var callDispositions = map[string]bool{
	"report_taken": true, "arrest_made": true, "citation_issued": true, "no_action": true,
	"unfounded": true, "referred": true, "other": true,
}

// What a dispatcher may set a unit to by hand (only when it is off a call).
var manualUnitStatuses = map[string]bool{unitAvailable: true, unitBusy: true, unitOffDuty: true}

// defaultPriority: 1 is urgent, 3 is routine.
func defaultPriority(nature string) int {
	switch nature {
	case "shots_fired", "robbery", "assault", "pursuit":
		return 1
	case "call_911", "burglary", "welfare_check", "suspicious_person":
		return 2
	}
	return 3
}

// Words for the timeline, which people read: "Status: En route → On scene",
// not the codes the API uses.
var timelineWords = map[string]string{
	callPending: "Pending", callDispatched: "Dispatched", callEnRoute: "En route", callOnScene: "On scene",
	callClosed: "Closed", callCancelled: "Cancelled",
	"call_911": "911 call", "shots_fired": "Shots fired", "robbery": "Robbery", "assault": "Assault",
	"vehicle_theft": "Vehicle theft", "burglary": "Burglary", "pursuit": "Pursuit", "traffic_stop": "Traffic stop",
	"suspicious_person": "Suspicious person", "welfare_check": "Welfare check", "other": "Other",
	"report_taken": "report taken", "arrest_made": "arrest made", "citation_issued": "citation issued",
	"no_action": "no action needed", "unfounded": "unfounded", "referred": "referred",
}

func words(code string) string {
	if w, ok := timelineWords[code]; ok {
		return w
	}
	return strings.ReplaceAll(code, "_", " ")
}

var callsignPattern = regexp.MustCompile(`^[A-Z0-9]+(-[A-Z0-9]+)*$`)

// ---------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------

type callLocation struct {
	Street string   `json:"street,omitempty"`
	Area   string   `json:"area,omitempty"`
	X      *float64 `json:"x,omitempty"`
	Y      *float64 `json:"y,omitempty"`
	Z      *float64 `json:"z,omitempty"`
}

type unitRef struct {
	ID       int      `json:"id"`
	Callsign string   `json:"callsign"`
	Status   string   `json:"status"` // this unit's own progress on the call
	Crew     []string `json:"crew"`   // officers' names
}

// callRequest is an open backup or supervisor request on a call.
type callRequest struct {
	At     string `json:"at"`               // UTC
	By     string `json:"by"`               // who asked
	UnitID int    `json:"unitId,omitempty"` // backup: the asking unit
	Urgent bool   `json:"urgent,omitempty"` // backup: officer needs assistance
}

type dispatchCall struct {
	ID          int64        `json:"id"`
	Source      string       `json:"source"`                // game or manual
	GameEventID *int64       `json:"gameEventId,omitempty"` // when source is game
	Nature      string       `json:"nature"`
	Priority    int          `json:"priority"`
	Status      string       `json:"status"`
	Summary     string       `json:"summary"`
	CallerName  string       `json:"callerName,omitempty"`
	Location    callLocation `json:"location"`
	Disposition string       `json:"disposition,omitempty"`
	// Open requests from officers on the call; null when none.
	BackupRequest     *callRequest `json:"backupRequest"`
	SupervisorRequest *callRequest `json:"supervisorRequest"`
	CreatedAt         string       `json:"createdAt"`
	UpdatedAt         string       `json:"updatedAt"`
	ClosedAt          *string      `json:"closedAt"`
	Version           int          `json:"version"`
	Units             []unitRef    `json:"units"`
}

type callLogEntry struct {
	ID     int64  `json:"id"`
	At     string `json:"at"`
	Actor  string `json:"actor"`
	Action string `json:"action"`
	Detail string `json:"detail"`
}

type callDetail struct {
	dispatchCall
	Log []callLogEntry `json:"log"`
}

type dispatchUnit struct {
	ID            int          `json:"id"`
	Callsign      string       `json:"callsign"`
	Status        string       `json:"status"`
	CurrentCallID *int64       `json:"currentCallId"`
	UpdatedAt     string       `json:"updatedAt"`
	Crew          []crewMember `json:"crew"`
}

// newCall is what creating a call needs, from a dispatcher or the game.
type newCall struct {
	Source      string
	GameEventID *int64
	Nature      string
	Priority    int
	Summary     string
	CallerName  string
	Location    callLocation
}

// querier is what *sql.DB and *sql.Tx have in common.
type querier interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
	Exec(query string, args ...any) (sql.Result, error)
}

// ---------------------------------------------------------------------
// Database helpers
// ---------------------------------------------------------------------

const utcFormat = `'%Y-%m-%dT%H:%i:%sZ'`

const callColumns = `id, source, game_event_id, nature, priority, status, summary, caller_name,
	street, area, x, y, z, disposition,
	DATE_FORMAT(backup_requested_at, ` + utcFormat + `), backup_urgent, backup_requested_by, backup_requested_unit,
	DATE_FORMAT(supervisor_requested_at, ` + utcFormat + `), supervisor_requested_by,
	DATE_FORMAT(created_at, ` + utcFormat + `), DATE_FORMAT(updated_at, ` + utcFormat + `),
	DATE_FORMAT(closed_at, ` + utcFormat + `), version`

type rowScanner interface{ Scan(dest ...any) error }

func scanCall(s rowScanner) (dispatchCall, error) {
	var c dispatchCall
	var gameEvent sql.NullInt64
	var caller, street, area, disposition, closedAt sql.NullString
	var x, y, z sql.NullFloat64
	var backupAt, backupBy, supervisorAt, supervisorBy sql.NullString
	var backupUrgent bool
	var backupUnit sql.NullInt64
	err := s.Scan(&c.ID, &c.Source, &gameEvent, &c.Nature, &c.Priority, &c.Status, &c.Summary, &caller,
		&street, &area, &x, &y, &z, &disposition,
		&backupAt, &backupUrgent, &backupBy, &backupUnit, &supervisorAt, &supervisorBy,
		&c.CreatedAt, &c.UpdatedAt, &closedAt, &c.Version)
	if err != nil {
		return c, err
	}
	if backupAt.Valid {
		c.BackupRequest = &callRequest{At: backupAt.String, By: backupBy.String, UnitID: int(backupUnit.Int64), Urgent: backupUrgent}
	}
	if supervisorAt.Valid {
		c.SupervisorRequest = &callRequest{At: supervisorAt.String, By: supervisorBy.String}
	}
	if gameEvent.Valid {
		c.GameEventID = &gameEvent.Int64
	}
	c.CallerName, c.Location.Street, c.Location.Area, c.Disposition = caller.String, street.String, area.String, disposition.String
	if x.Valid && y.Valid && z.Valid {
		c.Location.X, c.Location.Y, c.Location.Z = &x.Float64, &y.Float64, &z.Float64
	}
	if closedAt.Valid {
		c.ClosedAt = &closedAt.String
	}
	c.Units = []unitRef{}
	return c, nil
}

// loadCall reads one call of this server with its units. lock takes a row
// lock (inside a transaction) so nobody else changes it until commit.
func loadCall(q querier, serverID int, id int64, lock bool) (dispatchCall, error) {
	query := `SELECT ` + callColumns + ` FROM calls WHERE id = ? AND server_id = ?`
	if lock {
		query += ` FOR UPDATE`
	}
	c, err := scanCall(q.QueryRow(query, id, serverID))
	if err != nil {
		return c, err
	}
	units, err := unitsOnCalls(q, serverID, []int64{id})
	if err != nil {
		return c, err
	}
	c.Units = units[id]
	if c.Units == nil {
		c.Units = []unitRef{}
	}
	return c, nil
}

// unitsOnCalls returns the units on each of these calls, in one query.
func unitsOnCalls(q querier, serverID int, callIDs []int64) (map[int64][]unitRef, error) {
	out := map[int64][]unitRef{}
	if len(callIDs) == 0 {
		return out, nil
	}
	var unitIDs []int
	args := []any{serverID}
	marks := make([]string, len(callIDs))
	for i, id := range callIDs {
		marks[i] = "?"
		args = append(args, id)
	}
	rows, err := q.Query(`SELECT id, callsign, status, current_call_id FROM units
		WHERE server_id = ? AND current_call_id IN (`+strings.Join(marks, ",")+`) ORDER BY callsign`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var u unitRef
		var callID int64
		if err := rows.Scan(&u.ID, &u.Callsign, &u.Status, &callID); err != nil {
			return nil, err
		}
		u.Crew = []string{}
		out[callID] = append(out[callID], u)
		unitIDs = append(unitIDs, u.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	crews, err := crewForUnits(q, serverID, unitIDs)
	if err != nil {
		return nil, err
	}
	for callID, units := range out {
		for i := range units {
			for _, m := range crews[units[i].ID] {
				out[callID][i].Crew = append(out[callID][i].Crew, m.Name)
			}
		}
	}
	return out, nil
}

func addCallLog(q querier, serverID int, callID int64, actor, action, detail string) error {
	if r := []rune(detail); len(r) > 500 {
		detail = string(r[:497]) + "..."
	}
	if r := []rune(actor); len(r) > 100 {
		actor = string(r[:100])
	}
	_, err := q.Exec(`INSERT INTO call_log (server_id, call_id, at, actor, action, detail)
		VALUES (?, ?, UTC_TIMESTAMP(), ?, ?, ?)`, serverID, callID, actor, action, detail)
	return err
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// createCall inserts a call and its "created" timeline entry. The caller
// owns the transaction.
func createCall(q querier, serverID int, c newCall, actor string) (int64, error) {
	var x, y, z any
	if c.Location.X != nil {
		x, y, z = *c.Location.X, *c.Location.Y, *c.Location.Z
	}
	res, err := q.Exec(`INSERT INTO calls
			(server_id, source, game_event_id, nature, priority, status, summary, caller_name,
			 street, area, x, y, z, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, UTC_TIMESTAMP(), UTC_TIMESTAMP())`,
		serverID, c.Source, c.GameEventID, c.Nature, c.Priority, callPending, c.Summary, nullIfEmpty(c.CallerName),
		nullIfEmpty(c.Location.Street), nullIfEmpty(c.Location.Area), x, y, z)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	detail := fmt.Sprintf("Call created: %s, priority %d", words(c.Nature), c.Priority)
	if c.Source == "game" {
		detail += ", from the game"
	}
	return id, addCallLog(q, serverID, id, actor, "created", detail)
}

// callFromEvent turns a validated call_911 / crime_reported event into a
// call. Only called for those two types.
func callFromEvent(e gameEvent, eventRowID int64) newCall {
	c := newCall{Source: "game", GameEventID: &eventRowID}
	if e.Type == eventCall911 {
		c.Nature, c.Summary = "call_911", e.Message
		if e.Caller != nil {
			c.CallerName = e.Caller.Name
		}
	} else {
		c.Nature, c.Summary = e.Crime, e.Details
		if c.Summary == "" {
			c.Summary = strings.ReplaceAll(e.Crime, "_", " ") + " reported"
		}
	}
	c.Priority = defaultPriority(c.Nature)
	if e.Location != nil {
		c.Location = callLocation{Street: e.Location.Street, Area: e.Location.Area, X: e.Location.X, Y: e.Location.Y, Z: e.Location.Z}
	}
	return c
}

// ---------------------------------------------------------------------
// Request helpers
// ---------------------------------------------------------------------

// decodeStrict reads one JSON object with only known fields from a body of
// at most maxDispatchBody bytes. On failure it has already answered.
func decodeStrict(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxDispatchBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "Request body is too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "Could not read the request body", http.StatusBadRequest)
		}
		return false
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		http.Error(w, "Invalid request body: "+jsonErrorText(err), http.StatusBadRequest)
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		http.Error(w, "Invalid request body: must be exactly one JSON object", http.StatusBadRequest)
		return false
	}
	return true
}

func pathID(r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	return id, err == nil && id > 0
}

// inTx runs fn in a transaction. fn answers the request itself when it
// returns handled=true without an error (a 404 or 409, say); the
// transaction is then rolled back. A refusal error (see crew.go) rolls back
// and becomes the answer; any other error rolls back and answers 500.
//
// If MySQL picked this transaction as the loser of a deadlock or a lock
// wait timed out, nothing was written and nothing was answered, so the whole
// transaction is simply run again (a few times at most).
func inTx(w http.ResponseWriter, fn func(tx *sql.Tx) (handled bool, err error)) (committed bool) {
	const attempts = 3
	for attempt := 1; ; attempt++ {
		handled, err := runTx(fn)
		if err != nil && isRetryableLockError(err) && attempt < attempts {
			continue
		}
		var no refusal
		if errors.As(err, &no) {
			http.Error(w, no.msg, no.code)
			return false
		}
		if err != nil {
			serverError(w, err)
			return false
		}
		return !handled
	}
}

// Transactions read committed data: once one holds the call's lock, every
// read sees what the transaction that held the lock before it wrote. Under
// MySQL's default (repeatable read) a plain SELECT keeps returning the
// snapshot taken at the transaction's first read, so a transaction that
// read something, then waited for the call's lock, would decide from units
// as they were before it waited. (Found by TestOfficer_ConcurrentShift: a
// call left showing a status that wasn't its furthest unit's.) The locks
// do the protecting; reads only need to be current.
func runTx(fn func(tx *sql.Tx) (bool, error)) (handled bool, err error) {
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer tx.Rollback() // no-op after Commit
	if handled, err = fn(tx); err != nil || handled {
		return handled, err
	}
	return false, tx.Commit()
}

// isRetryableLockError: MySQL 1213 (deadlock, transaction rolled back) and
// 1205 (lock wait timeout).
func isRetryableLockError(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && (me.Number == 1213 || me.Number == 1205)
}

func invalidateDispatch(serverID int) {
	cache.Invalidate(serverID, "calls")
	cache.Invalidate(serverID, "units")
}

// respondCall answers with the call as it is now.
func respondCall(w http.ResponseWriter, serverID int, id int64, code int) {
	c, err := loadCall(db, serverID, id, false)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, code, c)
}

// ---------------------------------------------------------------------
// /api/calls
// ---------------------------------------------------------------------

type callsResponse struct {
	Entries    []dispatchCall `json:"entries"`
	NextCursor *int64         `json:"next_cursor"`
}

// callsHandler: GET lists calls (newest first; ?status=active, the
// default, closed, all, or one status; ?limit=&before_id=). POST creates a
// call by hand.
func callsHandler(w http.ResponseWriter, r *http.Request) {
	serverID := serverFor(r)
	switch r.Method {
	case http.MethodGet:
		if !can(r, permCallsRead) {
			forbidden(w)
			return
		}
		limit, _ := paging(r, 50)
		var beforeID int64
		if b := r.URL.Query().Get("before_id"); b != "" {
			if n, err := strconv.ParseInt(b, 10, 64); err == nil && n > 0 {
				beforeID = n
			}
		}
		filter := strings.TrimSpace(r.URL.Query().Get("status"))
		if filter == "" {
			filter = "active"
		}
		if filter != "active" && filter != "all" && filter != "closed" && !callStatuses[filter] {
			http.Error(w, "status must be active, closed, all, or one of pending, dispatched, en_route, on_scene, closed, cancelled", http.StatusBadRequest)
			return
		}
		serveCachedList(w, serverID, "calls", fmt.Sprintf("%d:%d:%s", limit, beforeID, filter), func() (any, error) {
			return listCalls(serverID, filter, beforeID, limit)
		})

	case http.MethodPost:
		if !can(r, permDispatch) {
			forbidden(w)
			return
		}
		var body struct {
			Nature     string `json:"nature"`
			Priority   int    `json:"priority"`
			Summary    string `json:"summary"`
			CallerName string `json:"callerName"`
			Location   *struct {
				Street string   `json:"street"`
				Area   string   `json:"area"`
				X      *float64 `json:"x"`
				Y      *float64 `json:"y"`
				Z      *float64 `json:"z"`
			} `json:"location"`
		}
		if !decodeStrict(w, r, &body) {
			return
		}
		c := newCall{Source: "manual", Nature: body.Nature, Priority: body.Priority}
		if !callNatures[c.Nature] {
			http.Error(w, "nature must be one of call_911, shots_fired, robbery, assault, vehicle_theft, burglary, pursuit, traffic_stop, suspicious_person, welfare_check, other", http.StatusBadRequest)
			return
		}
		if c.Priority == 0 {
			c.Priority = defaultPriority(c.Nature)
		} else if c.Priority < 1 || c.Priority > 3 {
			http.Error(w, "priority must be 1 (urgent), 2 or 3 (routine)", http.StatusBadRequest)
			return
		}
		var msg string
		if c.Summary, msg = cleanText("summary", body.Summary, maxMessageLength, true); msg != "" {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		if c.CallerName, msg = cleanText("callerName", body.CallerName, maxNameLength, false); msg != "" {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		if l := body.Location; l != nil {
			if c.Location.Street, msg = cleanText("location.street", l.Street, maxNameLength, false); msg != "" {
				http.Error(w, msg, http.StatusBadRequest)
				return
			}
			if c.Location.Area, msg = cleanText("location.area", l.Area, maxNameLength, false); msg != "" {
				http.Error(w, msg, http.StatusBadRequest)
				return
			}
			given := 0
			for _, v := range []*float64{l.X, l.Y, l.Z} {
				if v != nil {
					given++
					if math.Abs(*v) > maxCoordinate {
						http.Error(w, fmt.Sprintf("location coordinates must be between -%d and %d", maxCoordinate, maxCoordinate), http.StatusBadRequest)
						return
					}
				}
			}
			if given != 0 && given != 3 {
				http.Error(w, "location needs all of x, y and z, or none of them", http.StatusBadRequest)
				return
			}
			c.Location.X, c.Location.Y, c.Location.Z = l.X, l.Y, l.Z
		}

		var id int64
		if !inTx(w, func(tx *sql.Tx) (bool, error) {
			var err error
			id, err = createCall(tx, serverID, c, actorName(r))
			return false, err
		}) {
			return
		}
		notifyDispatch(serverID, dispatchEvent{Type: "call.created", CallID: id})
		respondCall(w, serverID, id, http.StatusCreated)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func listCalls(serverID int, filter string, beforeID int64, limit int) (callsResponse, error) {
	query := `SELECT ` + callColumns + ` FROM calls WHERE server_id = ?`
	args := []any{serverID}
	switch filter {
	case "all":
	case "active":
		query += ` AND status NOT IN ('closed', 'cancelled')`
	case "closed":
		query += ` AND status IN ('closed', 'cancelled')`
	default:
		query += ` AND status = ?`
		args = append(args, filter)
	}
	if beforeID > 0 {
		query += ` AND id < ?`
		args = append(args, beforeID)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)

	resp := callsResponse{Entries: []dispatchCall{}}
	rows, err := db.Query(query, args...)
	if err != nil {
		return resp, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		c, err := scanCall(rows)
		if err != nil {
			return resp, err
		}
		resp.Entries = append(resp.Entries, c)
		ids = append(ids, c.ID)
	}
	if err := rows.Err(); err != nil {
		return resp, err
	}
	units, err := unitsOnCalls(db, serverID, ids)
	if err != nil {
		return resp, err
	}
	for i := range resp.Entries {
		if u := units[resp.Entries[i].ID]; u != nil {
			resp.Entries[i].Units = u
		}
	}
	if len(resp.Entries) == limit {
		last := resp.Entries[len(resp.Entries)-1].ID
		resp.NextCursor = &last
	}
	return resp, nil
}

// ---------------------------------------------------------------------
// /api/calls/{id}
// ---------------------------------------------------------------------

// callByIDHandler: GET one call with its timeline. PATCH changes status,
// priority, or both, based on a version (see the top of this file).
func callByIDHandler(w http.ResponseWriter, r *http.Request) {
	serverID := serverFor(r)
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, "Call not found", http.StatusNotFound)
		return
	}

	switch r.Method {
	case http.MethodGet:
		if !can(r, permCallsRead) {
			forbidden(w)
			return
		}
		c, err := loadCall(db, serverID, id, false)
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "Call not found", http.StatusNotFound)
			return
		}
		if err != nil {
			serverError(w, err)
			return
		}
		detail := callDetail{dispatchCall: c, Log: []callLogEntry{}}
		rows, err := db.Query(`SELECT id, DATE_FORMAT(at, `+utcFormat+`), actor, action, detail
			FROM call_log WHERE call_id = ? AND server_id = ? ORDER BY id`, id, serverID)
		if err != nil {
			serverError(w, err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var e callLogEntry
			if err := rows.Scan(&e.ID, &e.At, &e.Actor, &e.Action, &e.Detail); err != nil {
				serverError(w, err)
				return
			}
			detail.Log = append(detail.Log, e)
		}
		if err := rows.Err(); err != nil {
			serverError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, detail)

	case http.MethodPatch:
		if !can(r, permDispatch) {
			forbidden(w)
			return
		}
		var body struct {
			Version     int     `json:"version"`
			Status      *string `json:"status"`
			Priority    *int    `json:"priority"`
			Disposition *string `json:"disposition"`
		}
		if !decodeStrict(w, r, &body) {
			return
		}
		if body.Version <= 0 {
			http.Error(w, "version is required: send the version of the call you are changing", http.StatusBadRequest)
			return
		}
		if body.Status == nil && body.Priority == nil {
			http.Error(w, "nothing to change: send status, priority, or both", http.StatusBadRequest)
			return
		}
		if body.Priority != nil && (*body.Priority < 1 || *body.Priority > 3) {
			http.Error(w, "priority must be 1 (urgent), 2 or 3 (routine)", http.StatusBadRequest)
			return
		}
		closing := body.Status != nil && *body.Status == callClosed
		if body.Disposition != nil && !closing {
			http.Error(w, "disposition is only set when closing a call", http.StatusBadRequest)
			return
		}
		if closing && (body.Disposition == nil || !callDispositions[*body.Disposition]) {
			http.Error(w, "closing a call needs a disposition: report_taken, arrest_made, citation_issued, no_action, unfounded, referred or other", http.StatusBadRequest)
			return
		}
		if body.Status != nil && !callStatuses[*body.Status] {
			http.Error(w, "status must be one of pending, dispatched, en_route, on_scene, closed, cancelled", http.StatusBadRequest)
			return
		}
		actor := actorName(r)

		if !inTx(w, func(tx *sql.Tx) (bool, error) {
			c, err := loadCall(tx, serverID, id, true)
			if errors.Is(err, sql.ErrNoRows) {
				http.Error(w, "Call not found", http.StatusNotFound)
				return true, nil
			}
			if err != nil {
				return false, err
			}
			if c.Version != body.Version {
				http.Error(w, fmt.Sprintf("This call was changed by someone else (now version %d): reload it and try again", c.Version), http.StatusConflict)
				return true, nil
			}
			if callIsFinal(c.Status) {
				http.Error(w, "This call is "+c.Status+" and can't change any more", http.StatusConflict)
				return true, nil
			}

			newStatus, newPriority := c.Status, c.Priority
			if body.Status != nil {
				newStatus = *body.Status
			}
			if body.Priority != nil {
				newPriority = *body.Priority
			}
			if newStatus != c.Status && !callTransitions[c.Status][newStatus] {
				hint := ""
				switch {
				case newStatus == callDispatched:
					hint = ": assign a unit instead"
				case newStatus == callPending:
					hint = ": remove its units instead"
				case c.Status == callPending:
					hint = ": assign a unit first"
				}
				http.Error(w, fmt.Sprintf("A call can't go from %s to %s%s", c.Status, newStatus, hint), http.StatusConflict)
				return true, nil
			}
			if newStatus == c.Status && newPriority == c.Priority {
				return false, nil // nothing changes; answer with the call as it is
			}

			if newPriority != c.Priority {
				if err := addCallLog(tx, serverID, id, actor, "priority",
					fmt.Sprintf("Priority %d → %d", c.Priority, newPriority)); err != nil {
					return false, err
				}
			}
			if newPriority != c.Priority {
				if _, err := tx.Exec(`UPDATE calls SET priority = ? WHERE id = ? AND server_id = ?`, newPriority, id, serverID); err != nil {
					return false, err
				}
			}
			if newStatus == c.Status {
				return false, touchCall(tx, serverID, id)
			}
			switch newStatus {
			case callClosed, callCancelled:
				disposition := ""
				if closing {
					disposition = *body.Disposition
				}
				return false, finishCall(tx, serverID, c, newStatus, disposition, actor)
			case callEnRoute, callOnScene:
				// Every unit on the call moves at least that far; none goes back.
				if _, err := tx.Exec(`UPDATE units SET status = ?, updated_at = UTC_TIMESTAMP()
					WHERE current_call_id = ? AND server_id = ? AND (status = 'dispatched' OR ? = 'on_scene')`,
					newStatus, id, serverID, newStatus); err != nil {
					return false, err
				}
			}
			if _, err := recomputeCallStatus(tx, serverID, id, c.Status); err != nil {
				return false, err
			}
			if err := addCallLog(tx, serverID, id, actor, "status",
				fmt.Sprintf("Status: %s → %s", words(c.Status), words(newStatus))); err != nil {
				return false, err
			}
			return false, touchCall(tx, serverID, id)
		}) {
			return
		}
		notifyDispatch(serverID, dispatchEvent{Type: "call.updated", CallID: id})
		respondCall(w, serverID, id, http.StatusOK)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// ---------------------------------------------------------------------
// /api/calls/{id}/units and /api/calls/{id}/units/{unitId}
// ---------------------------------------------------------------------

// callUnitsHandler: POST {"unitId": n} puts an available unit on the call.
func callUnitsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !can(r, permDispatch) {
		forbidden(w)
		return
	}
	serverID := serverFor(r)
	callID, ok := pathID(r, "id")
	if !ok {
		http.Error(w, "Call not found", http.StatusNotFound)
		return
	}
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
	actor := actorName(r)

	if !inTx(w, func(tx *sql.Tx) (bool, error) {
		// Lock order: the call, then the unit (see the top of this file).
		c, err := loadCall(tx, serverID, callID, true)
		if errors.Is(err, sql.ErrNoRows) {
			return false, refuse(http.StatusNotFound, "Call not found")
		}
		if err != nil {
			return false, err
		}
		return false, attachUnit(tx, serverID, c, body.UnitID, actor, false)
	}) {
		return
	}
	notifyDispatch(serverID, dispatchEvent{Type: "call.updated", CallID: callID})
	respondCall(w, serverID, callID, http.StatusOK)
}

// callUnitByIDHandler: DELETE takes a unit off the call; it becomes
// available. Taking off the last unit puts the call back to pending.
func callUnitByIDHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !can(r, permDispatch) {
		forbidden(w)
		return
	}
	serverID := serverFor(r)
	callID, ok1 := pathID(r, "id")
	unitID, ok2 := pathID(r, "unitId")
	if !ok1 || !ok2 {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	actor := actorName(r)

	if !inTx(w, func(tx *sql.Tx) (bool, error) {
		c, err := loadCall(tx, serverID, callID, true)
		if errors.Is(err, sql.ErrNoRows) {
			return false, refuse(http.StatusNotFound, "Call not found")
		}
		if err != nil {
			return false, err
		}
		return false, detachUnit(tx, serverID, c, int(unitID), actor, "removed")
	}) {
		return
	}
	notifyDispatch(serverID, dispatchEvent{Type: "call.updated", CallID: callID})
	respondCall(w, serverID, callID, http.StatusOK)
}

// ---------------------------------------------------------------------
// /api/calls/{id}/notes
// ---------------------------------------------------------------------

// callNotesHandler: POST {"text": "..."} adds a note to the timeline. Notes
// can be added to any call, closed ones too (a late detail, a report number).
func callNotesHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !can(r, permCallsNote) {
		forbidden(w)
		return
	}
	serverID := serverFor(r)
	callID, ok := pathID(r, "id")
	if !ok {
		http.Error(w, "Call not found", http.StatusNotFound)
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if !decodeStrict(w, r, &body) {
		return
	}
	text, msg := cleanText("text", body.Text, maxMessageLength, true)
	if msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	var exists int
	err := db.QueryRow(`SELECT 1 FROM calls WHERE id = ? AND server_id = ?`, callID, serverID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "Call not found", http.StatusNotFound)
		return
	}
	if err != nil {
		serverError(w, err)
		return
	}
	if err := addCallLog(db, serverID, callID, actorName(r), "note", text); err != nil {
		serverError(w, err)
		return
	}
	notifyDispatch(serverID, dispatchEvent{Type: "call.updated", CallID: callID})
	w.WriteHeader(http.StatusCreated)
}

// ---------------------------------------------------------------------
// /api/units and /api/units/{id}
// ---------------------------------------------------------------------

func unitsHandler(w http.ResponseWriter, r *http.Request) {
	serverID := serverFor(r)
	switch r.Method {
	case http.MethodGet:
		if !can(r, permCallsRead) {
			forbidden(w)
			return
		}
		serveCachedList(w, serverID, "units", "all", func() (any, error) {
			rows, err := db.Query(`SELECT id, callsign, status, current_call_id, DATE_FORMAT(updated_at, `+utcFormat+`)
				FROM units WHERE server_id = ? ORDER BY callsign LIMIT 500`, serverID)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			units := []dispatchUnit{}
			var ids []int
			for rows.Next() {
				var u dispatchUnit
				var call sql.NullInt64
				if err := rows.Scan(&u.ID, &u.Callsign, &u.Status, &call, &u.UpdatedAt); err != nil {
					return nil, err
				}
				if call.Valid {
					u.CurrentCallID = &call.Int64
				}
				units = append(units, u)
				ids = append(ids, u.ID)
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
			rows.Close()
			crews, err := crewForUnits(db, serverID, ids)
			if err != nil {
				return nil, err
			}
			for i := range units {
				units[i].Crew = nonNilCrew(crews[units[i].ID])
			}
			return units, nil
		})

	case http.MethodPost:
		if !can(r, permDispatch) {
			forbidden(w)
			return
		}
		var body struct {
			Callsign string `json:"callsign"`
		}
		if !decodeStrict(w, r, &body) {
			return
		}
		callsign := strings.ToUpper(strings.TrimSpace(body.Callsign))
		if len(callsign) < 2 || len(callsign) > 32 || !callsignPattern.MatchString(callsign) {
			http.Error(w, "callsign must be 2-32 letters and digits, groups joined by single dashes (like 1-ADAM-12)", http.StatusBadRequest)
			return
		}
		res, err := db.Exec(`INSERT INTO units (server_id, callsign, status, created_at, updated_at)
			VALUES (?, ?, ?, UTC_TIMESTAMP(), UTC_TIMESTAMP())`, serverID, callsign, unitAvailable)
		if isDuplicateKeyError(err) {
			http.Error(w, "A unit with this callsign already exists", http.StatusConflict)
			return
		}
		if err != nil {
			serverError(w, err)
			return
		}
		id, _ := res.LastInsertId()
		notifyDispatch(serverID, dispatchEvent{Type: "unit.updated"})
		u := dispatchUnit{ID: int(id), Callsign: callsign, Status: unitAvailable, Crew: []crewMember{}}
		if err := db.QueryRow(`SELECT DATE_FORMAT(updated_at, `+utcFormat+`) FROM units WHERE id = ?`, id).Scan(&u.UpdatedAt); err != nil {
			serverError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, u)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// unitByIDHandler: PATCH {"status": available|busy|off_duty} for a unit off
// a call; DELETE removes a unit that is off a call.
func unitByIDHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch && r.Method != http.MethodDelete {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !can(r, permDispatch) {
		forbidden(w)
		return
	}
	serverID := serverFor(r)
	unitID, ok := pathID(r, "id")
	if !ok {
		http.Error(w, "Unit not found", http.StatusNotFound)
		return
	}
	var newStatus string
	if r.Method == http.MethodPatch {
		var body struct {
			Status string `json:"status"`
		}
		if !decodeStrict(w, r, &body) {
			return
		}
		if !manualUnitStatuses[body.Status] {
			http.Error(w, "status must be available, busy or off_duty (dispatched, en_route and on_scene follow the call)", http.StatusBadRequest)
			return
		}
		newStatus = body.Status
	}

	if !inTx(w, func(tx *sql.Tx) (bool, error) {
		var callsign string
		var onCall sql.NullInt64
		err := tx.QueryRow(`SELECT callsign, current_call_id FROM units WHERE id = ? AND server_id = ? FOR UPDATE`,
			unitID, serverID).Scan(&callsign, &onCall)
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "Unit not found", http.StatusNotFound)
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if onCall.Valid {
			http.Error(w, fmt.Sprintf("Unit %s is on call %d: take it off the call first", callsign, onCall.Int64), http.StatusConflict)
			return true, nil
		}
		if r.Method == http.MethodDelete || newStatus == unitOffDuty {
			var crew int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM unit_crew WHERE unit_id = ? AND server_id = ?`, unitID, serverID).Scan(&crew); err != nil {
				return false, err
			}
			if crew > 0 {
				return false, refuse(http.StatusConflict, "Unit %s has %d officer(s) signed on: they sign off to end the shift", callsign, crew)
			}
		}
		if r.Method == http.MethodDelete {
			_, err = tx.Exec(`DELETE FROM units WHERE id = ? AND server_id = ?`, unitID, serverID)
		} else {
			_, err = tx.Exec(`UPDATE units SET status = ?, updated_at = UTC_TIMESTAMP() WHERE id = ? AND server_id = ?`,
				newStatus, unitID, serverID)
		}
		return false, err
	}) {
		return
	}
	notifyDispatch(serverID, dispatchEvent{Type: "unit.updated"})
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(http.StatusOK)
}
