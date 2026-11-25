package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"dashboard-server/ingestsig"

	"github.com/go-sql-driver/mysql"
)

// ---------------------------------------------------------------------
// Ingest: game servers send events here (POST /api/ingest/events).
//
// This is the one endpoint that faces game servers instead of people, so
// it has its own way in: no cookie, no API key, but an HMAC signature over
// every request (see package ingestsig). A request is accepted only if:
//
//  1. it is no bigger than maxIngestBody;
//  2. it carries X-Server-Id, X-Timestamp and X-Signature;
//  3. its timestamp is within ingestMaxSkew of this server's clock, so a
//     captured request can't be replayed later;
//  4. the signature matches that server's current ingest key;
//  5. the server is active;
//  6. the body is exactly one JSON event with only known fields, and every
//     value passes validateEvent.
//
// A replay inside the time window is still harmless: (server, eventId) is
// unique, so the same event is stored once. Resending the same event (a
// game server unsure whether it arrived) gets 200 "duplicate"; reusing an
// eventId for a DIFFERENT event gets 409.
//
// Answers: 201 accepted, 200 duplicate or heartbeat, 400 bad event,
// 401 bad or missing signature, 403 server not active, 409 eventId reused,
// 413 too big, 429 too many requests, 503 ingest not configured.
// ---------------------------------------------------------------------

const (
	maxIngestBody = 16 << 10 // 16 KiB: a single event is a few hundred bytes
	ingestMaxSkew = 5 * time.Minute
	// occurredAt may be at most this old, so a game server that was offline
	// for a while can still deliver what it queued.
	maxEventAge = 24 * time.Hour

	maxMessageLength = 500
	maxNameLength    = 100

	// Game-world coordinates are a few thousand units across; this only
	// rejects nonsense.
	maxCoordinate = 100000
)

// Game servers send far more than a person clicking around, so they get a
// bigger allowance, counted apart from the dashboard's.
var ingestLimits = limits{perSecond: 50, burst: 100}

// ingestMasterKey is INGEST_MASTER_KEY. Every server's ingest key is derived
// from it (ingestsig.DeriveKey). Empty switches ingest off.
var ingestMasterKey string

// Event types.
const (
	eventCall911       = "call_911"
	eventCrimeReported = "crime_reported"
	eventHeartbeat     = "heartbeat" // updates servers.last_heartbeat_at; not stored
)

var storedEventTypes = map[string]bool{eventCall911: true, eventCrimeReported: true}

var crimeTypes = map[string]bool{
	"shots_fired": true, "robbery": true, "assault": true, "vehicle_theft": true,
	"burglary": true, "pursuit": true, "other": true,
}

// eventIDPattern: what a game server may use as an event id. A UUID, a
// counter with a prefix ("srv1-000123") and similar all fit.
var eventIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{8,64}$`)

type eventLocation struct {
	X      *float64 `json:"x"`
	Y      *float64 `json:"y"`
	Z      *float64 `json:"z"`
	Street string   `json:"street,omitempty"`
	Area   string   `json:"area,omitempty"`
}

type eventCaller struct {
	Name     string `json:"name,omitempty"`
	PlayerID *int   `json:"playerId,omitempty"` // the game server's own id for the player
}

// gameEvent is one event as the game server sends it. After validateEvent
// it is also what gets stored: the cleaned-up event, re-encoded, never the
// raw text.
type gameEvent struct {
	EventID    string         `json:"eventId"`
	Type       string         `json:"type"`
	OccurredAt string         `json:"occurredAt,omitempty"` // RFC 3339; empty = when it arrived
	Location   *eventLocation `json:"location,omitempty"`
	Caller     *eventCaller   `json:"caller,omitempty"`  // call_911 only
	Message    string         `json:"message,omitempty"` // call_911: what the caller said
	Crime      string         `json:"crime,omitempty"`   // crime_reported: one of crimeTypes
	Details    string         `json:"details,omitempty"` // crime_reported: optional description
}

// Characters that can make text display as something other than what it
// is: bidirectional overrides and isolates ("Trojan Source"). Control
// characters are rejected separately.
func isBidiControl(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x200E || r == 0x200F || r == 0x061C
}

// cleanText trims a text field and checks it. The text ends up on the
// dashboard and later in Discord messages, so anything that isn't plain
// printable text is refused rather than stored.
func cleanText(field, s string, maxLen int, required bool) (string, string) {
	s = strings.TrimSpace(s)
	if s == "" {
		if required {
			return "", field + " is required"
		}
		return "", ""
	}
	if !utf8.ValidString(s) {
		return "", field + " must be valid UTF-8"
	}
	if utf8.RuneCountInString(s) > maxLen {
		return "", fmt.Sprintf("%s must be at most %d characters", field, maxLen)
	}
	for _, r := range s {
		if unicode.IsControl(r) || isBidiControl(r) || r == utf8.RuneError {
			return "", field + " contains characters that aren't allowed (control or text-direction characters)"
		}
	}
	return s, ""
}

func validateLocation(loc *eventLocation) string {
	if loc == nil {
		return "location is required"
	}
	for _, c := range []struct {
		name string
		v    *float64
	}{{"location.x", loc.X}, {"location.y", loc.Y}, {"location.z", loc.Z}} {
		name, v := c.name, c.v
		if v == nil {
			return name + " is required"
		}
		if math.IsNaN(*v) || math.IsInf(*v, 0) || math.Abs(*v) > maxCoordinate {
			return fmt.Sprintf("%s must be a number between -%d and %d", name, maxCoordinate, maxCoordinate)
		}
	}
	var msg string
	if loc.Street, msg = cleanText("location.street", loc.Street, maxNameLength, false); msg != "" {
		return msg
	}
	if loc.Area, msg = cleanText("location.area", loc.Area, maxNameLength, false); msg != "" {
		return msg
	}
	return ""
}

// validateEvent checks an event and cleans it in place. It returns when
// the event happened, or a message for the 400 answer.
func validateEvent(e *gameEvent, now time.Time) (time.Time, string) {
	if !eventIDPattern.MatchString(e.EventID) {
		return time.Time{}, "eventId must be 8 to 64 characters: letters, digits, and . _ : -"
	}

	occurred := now.UTC().Truncate(time.Second)
	if e.OccurredAt != "" {
		t, err := time.Parse(time.RFC3339, e.OccurredAt)
		if err != nil {
			return time.Time{}, "occurredAt must be an RFC 3339 time like 2026-11-23T21:04:05Z"
		}
		t = t.UTC().Truncate(time.Second)
		if t.After(now.Add(ingestMaxSkew)) {
			return time.Time{}, "occurredAt is in the future"
		}
		if t.Before(now.Add(-maxEventAge)) {
			return time.Time{}, "occurredAt is more than 24 hours old"
		}
		occurred = t
		e.OccurredAt = t.Format(time.RFC3339) // one spelling for one moment
	}

	// What each type requires, and what it must NOT carry: a field that
	// doesn't belong to the type is a bug on the game server worth hearing
	// about, not something to store and ignore.
	var msg string
	switch e.Type {
	case eventCall911:
		if e.Crime != "" || e.Details != "" {
			return time.Time{}, "a call_911 event has no crime or details"
		}
		if msg = validateLocation(e.Location); msg != "" {
			return time.Time{}, msg
		}
		if e.Message, msg = cleanText("message", e.Message, maxMessageLength, true); msg != "" {
			return time.Time{}, msg
		}
		if e.Caller != nil {
			if e.Caller.Name, msg = cleanText("caller.name", e.Caller.Name, maxNameLength, false); msg != "" {
				return time.Time{}, msg
			}
			if e.Caller.PlayerID != nil && *e.Caller.PlayerID <= 0 {
				return time.Time{}, "caller.playerId must be a positive number"
			}
			if e.Caller.Name == "" && e.Caller.PlayerID == nil {
				e.Caller = nil // an empty caller says nothing
			}
		}

	case eventCrimeReported:
		if e.Message != "" || e.Caller != nil {
			return time.Time{}, "a crime_reported event has no message or caller"
		}
		if msg = validateLocation(e.Location); msg != "" {
			return time.Time{}, msg
		}
		if !crimeTypes[e.Crime] {
			return time.Time{}, "crime must be one of shots_fired, robbery, assault, vehicle_theft, burglary, pursuit, other"
		}
		if e.Details, msg = cleanText("details", e.Details, maxMessageLength, false); msg != "" {
			return time.Time{}, msg
		}

	case eventHeartbeat:
		if e.Location != nil || e.Caller != nil || e.Message != "" || e.Crime != "" || e.Details != "" {
			return time.Time{}, "a heartbeat event carries only eventId, type and occurredAt"
		}

	default:
		return time.Time{}, "type must be call_911, crime_reported or heartbeat"
	}
	return occurred, ""
}

// decodeEvent reads exactly one JSON object with only known fields.
func decodeEvent(body []byte) (gameEvent, error) {
	var e gameEvent
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return e, err
	}
	// Anything after the object (a second object, stray text) is refused.
	if _, err := dec.Token(); err != io.EOF {
		return e, errors.New("body must contain exactly one JSON object")
	}
	return e, nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

type ingestResult struct {
	Status string `json:"status"`           // accepted, duplicate, ok
	ID     int64  `json:"id,omitempty"`     // the stored event
	CallID int64  `json:"callId,omitempty"` // the dispatch call it opened
}

// ingestHeaders reads the three signature headers. ok is false if any is
// missing or malformed.
func ingestHeaders(r *http.Request) (serverID int, ts int64, sig string, ok bool) {
	serverID, err := strconv.Atoi(r.Header.Get(ingestsig.HeaderServerID))
	if err != nil || serverID <= 0 {
		return 0, 0, "", false
	}
	ts, err = strconv.ParseInt(r.Header.Get(ingestsig.HeaderTimestamp), 10, 64)
	if err != nil || ts <= 0 {
		return 0, 0, "", false
	}
	sig = r.Header.Get(ingestsig.HeaderSignature)
	if sig == "" {
		return 0, 0, "", false
	}
	return serverID, ts, sig, true
}

func rejectIngest(w http.ResponseWriter, r *http.Request, code int, msg string) {
	// Rate limited per address, so a flood can't flood the log beyond that.
	log.Printf("ingest: %d from %s: %s", code, clientIP(r), msg)
	http.Error(w, msg, code)
}

func ingestEventsHandler(w http.ResponseWriter, r *http.Request) {
	if ingestMasterKey == "" {
		http.Error(w, "Ingest is not configured on this dashboard", http.StatusServiceUnavailable)
		return
	}
	now := time.Now()

	r.Body = http.MaxBytesReader(w, r.Body, maxIngestBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			rejectIngest(w, r, http.StatusRequestEntityTooLarge, fmt.Sprintf("Body is larger than %d bytes", maxIngestBody))
			return
		}
		rejectIngest(w, r, http.StatusBadRequest, "Could not read the request body")
		return
	}

	serverID, ts, sig, ok := ingestHeaders(r)
	if !ok {
		rejectIngest(w, r, http.StatusUnauthorized, "Missing or malformed X-Server-Id, X-Timestamp or X-Signature header")
		return
	}
	if skew := now.Sub(time.Unix(ts, 0)); skew > ingestMaxSkew || skew < -ingestMaxSkew {
		rejectIngest(w, r, http.StatusUnauthorized, "X-Timestamp is more than 5 minutes off: check the game server's clock")
		return
	}

	var status string
	var keyVersion int
	err = db.QueryRow(`SELECT status, ingest_key_version FROM servers WHERE id = ?`, serverID).Scan(&status, &keyVersion)
	found := err == nil
	if err != nil && err != sql.ErrNoRows {
		serverError(w, err)
		return
	}
	// The signature is checked even for an unknown server (against a key no
	// one has), so the answer takes the same time and says the same thing
	// whether or not the server exists.
	valid := ingestsig.Verify(ingestsig.DeriveKey(ingestMasterKey, serverID, keyVersion), serverID, ts, body, sig)
	if !found || !valid {
		rejectIngest(w, r, http.StatusUnauthorized, "Invalid signature")
		return
	}
	if status != "active" {
		rejectIngest(w, r, http.StatusForbidden, "This server is not active")
		return
	}

	// From here on the request is known to come from this server.
	e, err := decodeEvent(body)
	if err != nil {
		http.Error(w, "Invalid event: "+jsonErrorText(err), http.StatusBadRequest)
		return
	}
	occurred, msg := validateEvent(&e, now)
	if msg != "" {
		http.Error(w, "Invalid event: "+msg, http.StatusBadRequest)
		return
	}

	if e.Type == eventHeartbeat {
		if _, err := db.Exec(`UPDATE servers SET last_heartbeat_at = UTC_TIMESTAMP() WHERE id = ?`, serverID); err != nil {
			serverError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, ingestResult{Status: "ok"})
		return
	}

	payload, err := json.Marshal(e)
	if err != nil {
		serverError(w, err)
		return
	}
	// The hash of the CLEANED event, not of the raw body: a resend that
	// encodes the same event with different spacing or key order is still
	// the same event.
	sum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(sum[:])

	ip := clientIP(r)
	if len(ip) > 64 {
		ip = ip[:64]
	}
	// The event and the dispatch call it opens are stored together or not
	// at all, so an event never exists without its call, or the other way.
	var id, callID int64
	err = func() error {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		result, err := tx.Exec(`INSERT INTO game_events
				(server_id, event_id, type, occurred_at, received_at, payload_sha256, payload, source_ip)
				VALUES (?, ?, ?, ?, UTC_TIMESTAMP(), ?, ?, ?)`,
			serverID, e.EventID, e.Type, occurred.Format("2006-01-02 15:04:05"), payloadHash, string(payload), ip)
		if err != nil {
			return err
		}
		if id, err = result.LastInsertId(); err != nil {
			return err
		}
		if callID, err = createCall(tx, serverID, callFromEvent(e, id), gameServerActor); err != nil {
			return err
		}
		return tx.Commit()
	}()
	if err != nil {
		if !isDuplicateKeyError(err) {
			serverError(w, err)
			return
		}
		var existingID int64
		var existingHash string
		err := db.QueryRow(`SELECT id, payload_sha256 FROM game_events WHERE server_id = ? AND event_id = ?`,
			serverID, e.EventID).Scan(&existingID, &existingHash)
		if err != nil {
			serverError(w, err)
			return
		}
		if existingHash != payloadHash {
			http.Error(w, "This eventId was already used for a different event", http.StatusConflict)
			return
		}
		writeJSON(w, http.StatusOK, ingestResult{Status: "duplicate", ID: existingID})
		return
	}

	cache.Invalidate(serverID, "game_events")
	notifyDispatch(serverID, dispatchEvent{Type: "call.created", CallID: callID})
	writeJSON(w, http.StatusCreated, ingestResult{Status: "accepted", ID: id, CallID: callID})
}

// jsonErrorText turns a decoding error into a short message that names the
// problem without echoing much of the body back.
func jsonErrorText(err error) string {
	var syntax *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syntax):
		return fmt.Sprintf("not valid JSON (at byte %d)", syntax.Offset)
	case errors.As(err, &typeErr):
		return fmt.Sprintf("%s has the wrong type (expected %s)", typeErr.Field, typeErr.Type)
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		field := strings.TrimPrefix(err.Error(), "json: unknown field ")
		if len(field) > 50 {
			field = field[:50] + `..."`
		}
		return "unknown field " + field
	case err == io.EOF:
		return "body is empty"
	}
	return err.Error()
}

// isDuplicateKeyError reports MySQL error 1062: a unique key already has
// this value.
func isDuplicateKeyError(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1062
}

// ---------------------------------------------------------------------
// Reading events back (dashboard users)
// ---------------------------------------------------------------------

type storedEvent struct {
	ID         int64           `json:"id"`
	EventID    string          `json:"eventId"`
	Type       string          `json:"type"`
	OccurredAt string          `json:"occurredAt"` // UTC, RFC 3339
	ReceivedAt string          `json:"receivedAt"` // UTC, RFC 3339
	Payload    json.RawMessage `json:"payload"`
}

type eventsResponse struct {
	Entries    []storedEvent `json:"entries"`
	NextCursor *int64        `json:"next_cursor"`
}

// gameEventsHandler lists this server's events, newest first, with the same
// keyset paging as the audit log: ?limit=&before_id=, and ?type= to filter.
func gameEventsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !can(r, permEventsRead) {
		forbidden(w)
		return
	}
	serverID := serverFor(r)
	limit, _ := paging(r, 50)

	var beforeID int64
	if b := r.URL.Query().Get("before_id"); b != "" {
		if parsed, err := strconv.ParseInt(b, 10, 64); err == nil && parsed > 0 {
			beforeID = parsed
		}
	}
	typ := strings.TrimSpace(r.URL.Query().Get("type"))
	if typ != "" && !storedEventTypes[typ] {
		http.Error(w, "type must be call_911 or crime_reported", http.StatusBadRequest)
		return
	}

	serveCachedList(w, serverID, "game_events", fmt.Sprintf("%d:%d:%s", limit, beforeID, typ), func() (any, error) {
		query := `SELECT id, event_id, type,
				DATE_FORMAT(occurred_at, '%Y-%m-%dT%H:%i:%sZ'),
				DATE_FORMAT(received_at, '%Y-%m-%dT%H:%i:%sZ'), payload
			FROM game_events WHERE server_id = ?`
		args := []any{serverID}
		if typ != "" {
			query += ` AND type = ?`
			args = append(args, typ)
		}
		if beforeID > 0 {
			query += ` AND id < ?`
			args = append(args, beforeID)
		}
		query += ` ORDER BY id DESC LIMIT ?`
		args = append(args, limit)

		rows, err := db.Query(query, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		resp := eventsResponse{Entries: []storedEvent{}}
		for rows.Next() {
			var e storedEvent
			var payload []byte
			if err := rows.Scan(&e.ID, &e.EventID, &e.Type, &e.OccurredAt, &e.ReceivedAt, &payload); err != nil {
				return nil, err
			}
			e.Payload = json.RawMessage(payload)
			resp.Entries = append(resp.Entries, e)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(resp.Entries) == limit {
			last := resp.Entries[len(resp.Entries)-1].ID
			resp.NextCursor = &last
		}
		return resp, nil
	})
}

// loadIngestConfig reads INGEST_MASTER_KEY. A key that is set but too short
// stops the server: a weak master key would make every server's key weak.
func loadIngestConfig(getenv func(string) string) {
	ingestMasterKey = getenv("INGEST_MASTER_KEY")
	switch {
	case ingestMasterKey == "":
		log.Println("INGEST_MASTER_KEY not set: game-server ingest is off")
	case len(ingestMasterKey) < ingestsig.MinMasterKeyLength:
		log.Fatalf("INGEST_MASTER_KEY must be at least %d characters (use: openssl rand -hex 32)", ingestsig.MinMasterKeyLength)
	}
}
