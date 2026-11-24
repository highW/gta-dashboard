package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"dashboard-server/ingestsig"
)

// ---------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------

const testMasterKey = "test-ingest-master-key-0123456789abcdef"

func setupIngest(t *testing.T) {
	t.Helper()
	setupTestDB(t)
	previous := ingestMasterKey
	ingestMasterKey = testMasterKey
	t.Cleanup(func() { ingestMasterKey = previous })
}

// serverKey is the ingest key a game server would be given.
func serverKey(t *testing.T, serverID int) string {
	t.Helper()
	var version int
	if err := db.QueryRow(`SELECT ingest_key_version FROM servers WHERE id = ?`, serverID).Scan(&version); err != nil {
		t.Fatalf("key version of server %d: %v", serverID, err)
	}
	return ingestsig.DeriveKey(testMasterKey, serverID, version)
}

// signedReq builds a request exactly as a game server would send it.
func signedReq(serverID int, key string, ts time.Time, body []byte) *http.Request {
	req := httptest.NewRequest("POST", "/api/ingest/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ingestsig.HeaderServerID, fmt.Sprint(serverID))
	req.Header.Set(ingestsig.HeaderTimestamp, fmt.Sprint(ts.Unix()))
	req.Header.Set(ingestsig.HeaderSignature, ingestsig.Sign(key, serverID, ts.Unix(), body))
	return req
}

func ingest(req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	ingestEventsHandler(w, req)
	return w
}

func call911(eventID, message string) []byte {
	b, _ := json.Marshal(map[string]any{
		"eventId": eventID,
		"type":    "call_911",
		"location": map[string]any{
			"x": 215.5, "y": -810.25, "z": 30.7, "street": "Dale Mabry Hwy", "area": "South Tampa",
		},
		"caller":  map[string]any{"name": "Maria Lopez", "playerId": 42},
		"message": message,
	})
	return b
}

func countEvents(t *testing.T, serverID int) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM game_events WHERE server_id = ?`, serverID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func listEvents(t *testing.T, serverID int, query string) eventsResponse {
	t.Helper()
	w := httptest.NewRecorder()
	gameEventsHandler(w, withServer(newReq("GET", "/api/game-events"+query, nil, viewerKey), serverID))
	if w.Code != http.StatusOK {
		t.Fatalf("GET game-events%s: expected 200, got %d: %s", query, w.Code, w.Body.String())
	}
	var resp eventsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode events: %v", err)
	}
	return resp
}

func result(t *testing.T, w *httptest.ResponseRecorder) ingestResult {
	t.Helper()
	var r ingestResult
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatalf("decode ingest answer %q: %v", w.Body.String(), err)
	}
	return r
}

// ---------------------------------------------------------------------
// The happy path
// ---------------------------------------------------------------------

func TestIngest_AcceptsSignedEvent(t *testing.T) {
	setupIngest(t)
	key := serverKey(t, defaultServerID)

	w := ingest(signedReq(defaultServerID, key, time.Now(), call911("call-0000001", "  Shots fired near the gas station  ")))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	res := result(t, w)
	if res.Status != "accepted" || res.ID == 0 {
		t.Fatalf("expected accepted with an id, got %+v", res)
	}

	events := listEvents(t, defaultServerID, "")
	if len(events.Entries) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events.Entries))
	}
	got := events.Entries[0]
	if got.ID != res.ID || got.EventID != "call-0000001" || got.Type != "call_911" {
		t.Errorf("stored event doesn't match: %+v", got)
	}
	var payload gameEvent
	if err := json.Unmarshal(got.Payload, &payload); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	if payload.Message != "Shots fired near the gas station" {
		t.Errorf("message should be stored trimmed, got %q", payload.Message)
	}
	if payload.Location == nil || payload.Location.Street != "Dale Mabry Hwy" || *payload.Location.X != 215.5 {
		t.Errorf("location not stored correctly: %+v", payload.Location)
	}
	if payload.Caller == nil || payload.Caller.Name != "Maria Lopez" || *payload.Caller.PlayerID != 42 {
		t.Errorf("caller not stored correctly: %+v", payload.Caller)
	}
	if !strings.HasSuffix(got.OccurredAt, "Z") || !strings.HasSuffix(got.ReceivedAt, "Z") {
		t.Errorf("times should be UTC RFC 3339, got %q / %q", got.OccurredAt, got.ReceivedAt)
	}
}

func TestIngest_CrimeReportedWithOccurredAt(t *testing.T) {
	setupIngest(t)
	key := serverKey(t, defaultServerID)
	happened := time.Now().Add(-90 * time.Minute).UTC().Truncate(time.Second)

	body, _ := json.Marshal(map[string]any{
		"eventId":    "crime-00000001",
		"type":       "crime_reported",
		"occurredAt": happened.In(time.FixedZone("EST", -5*3600)).Format(time.RFC3339), // any zone is fine
		"location":   map[string]any{"x": 1, "y": 2, "z": 3},
		"crime":      "robbery",
		"details":    "Two suspects, black sedan",
	})
	w := ingest(signedReq(defaultServerID, key, time.Now(), body))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	got := listEvents(t, defaultServerID, "").Entries[0]
	if got.OccurredAt != happened.Format(time.RFC3339) {
		t.Errorf("occurredAt should be stored as UTC %s, got %s", happened.Format(time.RFC3339), got.OccurredAt)
	}
}

func TestIngest_Heartbeat(t *testing.T) {
	setupIngest(t)
	key := serverKey(t, defaultServerID)

	w := ingest(signedReq(defaultServerID, key, time.Now(), []byte(`{"eventId":"hb-00000001","type":"heartbeat"}`)))
	if w.Code != http.StatusOK || result(t, w).Status != "ok" {
		t.Fatalf("expected 200 ok, got %d: %s", w.Code, w.Body.String())
	}
	var seen *string
	db.QueryRow(`SELECT DATE_FORMAT(last_heartbeat_at, '%Y-%m-%dT%H:%i:%sZ') FROM servers WHERE id = 1`).Scan(&seen)
	if seen == nil {
		t.Error("last_heartbeat_at should be set")
	}
	if n := countEvents(t, defaultServerID); n != 0 {
		t.Errorf("heartbeats are not stored as events, found %d", n)
	}
}

// ---------------------------------------------------------------------
// Resends and replays
// ---------------------------------------------------------------------

func TestIngest_ResendIsDuplicateNotNewEvent(t *testing.T) {
	setupIngest(t)
	key := serverKey(t, defaultServerID)
	body := call911("call-resend01", "Help, car on fire")

	first := ingest(signedReq(defaultServerID, key, time.Now(), body))
	if first.Code != http.StatusCreated {
		t.Fatalf("first send: expected 201, got %d", first.Code)
	}
	id := result(t, first).ID

	// 1. The exact same request again (a replay inside the time window).
	// 2. The same event, freshly signed a bit later (a game server retrying).
	// 3. The same event encoded differently: other key order, extra spaces.
	reencoded := []byte(`{ "message": "Help, car on fire", "type": "call_911", "eventId": "call-resend01",
		"caller": {"playerId": 42, "name": "Maria Lopez"},
		"location": {"area": "South Tampa", "street": "Dale Mabry Hwy", "z": 30.7, "y": -810.25, "x": 215.5} }`)
	for name, req := range map[string]*http.Request{
		"exact replay": signedReq(defaultServerID, key, time.Now(), body),
		"re-signed":    signedReq(defaultServerID, key, time.Now().Add(30*time.Second), body),
		"re-encoded":   signedReq(defaultServerID, key, time.Now(), reencoded),
	} {
		w := ingest(req)
		if w.Code != http.StatusOK {
			t.Errorf("%s: expected 200, got %d: %s", name, w.Code, w.Body.String())
			continue
		}
		if r := result(t, w); r.Status != "duplicate" || r.ID != id {
			t.Errorf("%s: expected duplicate of %d, got %+v", name, id, r)
		}
	}
	if n := countEvents(t, defaultServerID); n != 1 {
		t.Errorf("expected 1 stored event, got %d", n)
	}
}

func TestIngest_SameEventIDDifferentEventIsConflict(t *testing.T) {
	setupIngest(t)
	key := serverKey(t, defaultServerID)

	if w := ingest(signedReq(defaultServerID, key, time.Now(), call911("call-conflict1", "First call"))); w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d", w.Code)
	}
	w := ingest(signedReq(defaultServerID, key, time.Now(), call911("call-conflict1", "Something else")))
	if w.Code != http.StatusConflict {
		t.Errorf("expected 409, got %d: %s", w.Code, w.Body.String())
	}
	var msg string
	db.QueryRow(`SELECT payload->>'$.message' FROM game_events WHERE event_id = 'call-conflict1'`).Scan(&msg)
	if msg != "First call" {
		t.Errorf("the first event must stay as it was, got message %q", msg)
	}
}

// Many copies of one event at the same moment (a game server retrying
// aggressively, or two API instances behind the load balancer): exactly one
// is stored, every other copy is answered as a duplicate, none fails.
func TestIngest_ConcurrentCopiesStoredOnce(t *testing.T) {
	setupIngest(t)
	key := serverKey(t, defaultServerID)
	body := call911("call-concurrent", "Same event twenty times")

	const copies = 20
	codes := make([]int, copies)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range copies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes[i] = ingest(signedReq(defaultServerID, key, time.Now(), body)).Code
		}()
	}
	close(start)
	wg.Wait()

	created, dup := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusOK:
			dup++
		default:
			t.Errorf("unexpected status %d", c)
		}
	}
	if created != 1 || dup != copies-1 {
		t.Errorf("expected 1 created and %d duplicates, got %d and %d", copies-1, created, dup)
	}
	if n := countEvents(t, defaultServerID); n != 1 {
		t.Errorf("expected 1 stored event, got %d", n)
	}
}

// ---------------------------------------------------------------------
// Authentication: every way a request can fail to prove where it is from
// ---------------------------------------------------------------------

func TestIngest_RejectsBadSignatures(t *testing.T) {
	setupIngest(t)
	other := addServer(t, "other-community")
	key := serverKey(t, defaultServerID)
	otherKey := serverKey(t, other)
	body := call911("call-auth00001", "Test")
	now := time.Now()

	withHeader := func(req *http.Request, name, value string) *http.Request {
		if value == "" {
			req.Header.Del(name)
		} else {
			req.Header.Set(name, value)
		}
		return req
	}

	cases := map[string]*http.Request{
		"no headers at all":      httptest.NewRequest("POST", "/api/ingest/events", bytes.NewReader(body)),
		"missing server id":      withHeader(signedReq(defaultServerID, key, now, body), ingestsig.HeaderServerID, ""),
		"missing timestamp":      withHeader(signedReq(defaultServerID, key, now, body), ingestsig.HeaderTimestamp, ""),
		"missing signature":      withHeader(signedReq(defaultServerID, key, now, body), ingestsig.HeaderSignature, ""),
		"server id not a number": withHeader(signedReq(defaultServerID, key, now, body), ingestsig.HeaderServerID, "1 OR 1=1"),
		"server id zero":         withHeader(signedReq(defaultServerID, key, now, body), ingestsig.HeaderServerID, "0"),
		"timestamp not a number": withHeader(signedReq(defaultServerID, key, now, body), ingestsig.HeaderTimestamp, "yesterday"),
		"random key":             signedReq(defaultServerID, ingestsig.DeriveKey("someone-elses-master-key-0123456789", 1, 1), now, body),
		"the master key itself":  signedReq(defaultServerID, testMasterKey, now, body),
		// Another real server's valid key can't write into server 1...
		"other server's key": signedReq(defaultServerID, otherKey, now, body),
		// ...and a request signed for server 1 can't be redirected to another.
		"signed for 1, sent as other": withHeader(signedReq(defaultServerID, key, now, body), ingestsig.HeaderServerID, fmt.Sprint(other)),
		// Valid headers for the original body, sent with a different body.
		"body changed after signing": func() *http.Request {
			req := httptest.NewRequest("POST", "/api/ingest/events", bytes.NewReader(call911("call-auth00001", "Tampered")))
			req.Header = signedReq(defaultServerID, key, now, body).Header.Clone()
			return req
		}(),
		"timestamp changed after signing": withHeader(signedReq(defaultServerID, key, now, body), ingestsig.HeaderTimestamp, fmt.Sprint(now.Unix()+1)),
		"signature without v1= prefix":    withHeader(signedReq(defaultServerID, key, now, body), ingestsig.HeaderSignature, strings.TrimPrefix(ingestsig.Sign(key, 1, now.Unix(), body), "v1=")),
		"too old (6 minutes)":             signedReq(defaultServerID, key, now.Add(-6*time.Minute), body),
		"from the future (6 minutes)":     signedReq(defaultServerID, key, now.Add(6*time.Minute), body),
		"unknown server":                  signedReq(999999, ingestsig.DeriveKey(testMasterKey, 999999, 1), now, body),
	}
	for name, req := range cases {
		if w := ingest(req); w.Code != http.StatusUnauthorized {
			t.Errorf("%s: expected 401, got %d: %s", name, w.Code, w.Body.String())
		}
	}
	if n := countEvents(t, defaultServerID) + countEvents(t, other); n != 0 {
		t.Errorf("no event may be stored from a rejected request, found %d", n)
	}
	// Just inside the window still works, so the limit really is 5 minutes.
	if w := ingest(signedReq(defaultServerID, key, now.Add(-4*time.Minute), body)); w.Code != http.StatusCreated {
		t.Errorf("4 minutes old: expected 201, got %d", w.Code)
	}
}

// An unknown server and a known server with a wrong key get the same
// answer, so the endpoint doesn't reveal which server ids exist.
func TestIngest_UnknownServerLooksLikeBadSignature(t *testing.T) {
	setupIngest(t)
	body := call911("call-enum00001", "x")
	unknown := ingest(signedReq(424242, "wrong", time.Now(), body))
	known := ingest(signedReq(defaultServerID, "wrong", time.Now(), body))
	if unknown.Code != known.Code || unknown.Body.String() != known.Body.String() {
		t.Errorf("unknown server (%d %q) and bad key (%d %q) must look the same",
			unknown.Code, unknown.Body.String(), known.Code, known.Body.String())
	}
}

func TestIngest_RotatedKeyStopsWorking(t *testing.T) {
	setupIngest(t)
	oldKey := serverKey(t, defaultServerID)
	db.Exec(`UPDATE servers SET ingest_key_version = ingest_key_version + 1 WHERE id = 1`)
	newKey := serverKey(t, defaultServerID)

	if oldKey == newKey {
		t.Fatal("rotating must change the key")
	}
	if w := ingest(signedReq(defaultServerID, oldKey, time.Now(), call911("call-rotate001", "x"))); w.Code != http.StatusUnauthorized {
		t.Errorf("old key after rotation: expected 401, got %d", w.Code)
	}
	if w := ingest(signedReq(defaultServerID, newKey, time.Now(), call911("call-rotate002", "x"))); w.Code != http.StatusCreated {
		t.Errorf("new key: expected 201, got %d", w.Code)
	}
}

func TestIngest_InactiveServerRefused(t *testing.T) {
	setupIngest(t)
	db.Exec(`UPDATE servers SET status = 'suspended' WHERE id = 1`)
	w := ingest(signedReq(defaultServerID, serverKey(t, defaultServerID), time.Now(), call911("call-inactive1", "x")))
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403, got %d", w.Code)
	}
	if n := countEvents(t, defaultServerID); n != 0 {
		t.Errorf("nothing may be stored, found %d", n)
	}
}

func TestIngest_DisabledWithoutMasterKey(t *testing.T) {
	setupIngest(t)
	key := serverKey(t, defaultServerID)
	ingestMasterKey = ""
	if w := ingest(signedReq(defaultServerID, key, time.Now(), call911("call-disabled1", "x"))); w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503, got %d", w.Code)
	}
}

// ---------------------------------------------------------------------
// Tenancy
// ---------------------------------------------------------------------

func TestIngest_EventsStayOnTheirServer(t *testing.T) {
	setupIngest(t)
	other := addServer(t, "second-community")

	// The same eventId on two servers is two different events.
	for _, id := range []int{defaultServerID, other} {
		w := ingest(signedReq(id, serverKey(t, id), time.Now(), call911("call-shared-id", fmt.Sprintf("call on server %d", id))))
		if w.Code != http.StatusCreated {
			t.Fatalf("server %d: expected 201, got %d: %s", id, w.Code, w.Body.String())
		}
	}
	for _, id := range []int{defaultServerID, other} {
		entries := listEvents(t, id, "").Entries
		if len(entries) != 1 {
			t.Fatalf("server %d: expected 1 event, got %d", id, len(entries))
		}
		var p gameEvent
		json.Unmarshal(entries[0].Payload, &p)
		if p.Message != fmt.Sprintf("call on server %d", id) {
			t.Errorf("server %d sees another server's event: %q", id, p.Message)
		}
	}
}

// ---------------------------------------------------------------------
// Validation: a correctly signed request with a bad event
// ---------------------------------------------------------------------

func TestIngest_RejectsInvalidEvents(t *testing.T) {
	setupIngest(t)
	key := serverKey(t, defaultServerID)
	loc := `"location":{"x":1,"y":2,"z":3}`

	cases := map[string]string{
		"empty body":                 ``,
		"not JSON":                   `hello`,
		"JSON array":                 `[{"eventId":"call-0000001","type":"heartbeat"}]`,
		"two objects":                `{"eventId":"hb-00000001","type":"heartbeat"}{"eventId":"hb-00000002","type":"heartbeat"}`,
		"trailing garbage":           `{"eventId":"hb-00000001","type":"heartbeat"} x`,
		"unknown field":              `{"eventId":"hb-00000001","type":"heartbeat","admin":true}`,
		"unknown nested field":       `{"eventId":"call-0000001","type":"call_911","message":"m","location":{"x":1,"y":2,"z":3,"w":4}}`,
		"wrong type for x":           `{"eventId":"call-0000001","type":"call_911","message":"m","location":{"x":"1","y":2,"z":3}}`,
		"missing eventId":            `{"type":"heartbeat"}`,
		"eventId too short":          `{"eventId":"abc","type":"heartbeat"}`,
		"eventId too long":           `{"eventId":"` + strings.Repeat("a", 65) + `","type":"heartbeat"}`,
		"eventId with space":         `{"eventId":"call 0000001","type":"heartbeat"}`,
		"eventId with quote":         `{"eventId":"call'000001","type":"heartbeat"}`,
		"missing type":               `{"eventId":"call-0000001"}`,
		"unknown type":               `{"eventId":"call-0000001","type":"bank_robbery",` + loc + `}`,
		"type in wrong case":         `{"eventId":"call-0000001","type":"CALL_911","message":"m",` + loc + `}`,
		"call without location":      `{"eventId":"call-0000001","type":"call_911","message":"m"}`,
		"call missing z":             `{"eventId":"call-0000001","type":"call_911","message":"m","location":{"x":1,"y":2}}`,
		"coordinate too large":       `{"eventId":"call-0000001","type":"call_911","message":"m","location":{"x":1e9,"y":2,"z":3}}`,
		"call without message":       `{"eventId":"call-0000001","type":"call_911",` + loc + `}`,
		"call with blank message":    `{"eventId":"call-0000001","type":"call_911","message":"   ",` + loc + `}`,
		"message too long":           `{"eventId":"call-0000001","type":"call_911","message":"` + strings.Repeat("a", 501) + `",` + loc + `}`,
		"message with newline":       `{"eventId":"call-0000001","type":"call_911","message":"line1\nline2",` + loc + `}`,
		"message with NUL":           `{"eventId":"call-0000001","type":"call_911","message":"a\u0000b",` + loc + `}`,
		"message with bidi override": `{"eventId":"call-0000001","type":"call_911","message":"abc‮dcb",` + loc + `}`,
		"street with escape code":    `{"eventId":"call-0000001","type":"call_911","message":"m","location":{"x":1,"y":2,"z":3,"street":"\u001b[31mred"}}`,
		"caller name too long":       `{"eventId":"call-0000001","type":"call_911","message":"m","caller":{"name":"` + strings.Repeat("n", 101) + `"},` + loc + `}`,
		"negative playerId":          `{"eventId":"call-0000001","type":"call_911","message":"m","caller":{"playerId":-1},` + loc + `}`,
		"call carrying a crime":      `{"eventId":"call-0000001","type":"call_911","message":"m","crime":"robbery",` + loc + `}`,
		"crime not in the list":      `{"eventId":"crime-000001","type":"crime_reported","crime":"jaywalking",` + loc + `}`,
		"crime carrying message":     `{"eventId":"crime-000001","type":"crime_reported","crime":"robbery","message":"m",` + loc + `}`,
		"crime without location":     `{"eventId":"crime-000001","type":"crime_reported","crime":"robbery"}`,
		"heartbeat with location":    `{"eventId":"hb-00000001","type":"heartbeat",` + loc + `}`,
		"occurredAt not a time":      `{"eventId":"hb-00000001","type":"heartbeat","occurredAt":"last tuesday"}`,
		"occurredAt without zone":    `{"eventId":"hb-00000001","type":"heartbeat","occurredAt":"2026-11-23T10:00:00"}`,
		"occurredAt 2 days old":      `{"eventId":"hb-00000001","type":"heartbeat","occurredAt":"` + time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339) + `"}`,
		"occurredAt in future":       `{"eventId":"hb-00000001","type":"heartbeat","occurredAt":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`,
	}
	for name, body := range cases {
		w := ingest(signedReq(defaultServerID, key, time.Now(), []byte(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d: %s", name, w.Code, w.Body.String())
		}
	}
	if n := countEvents(t, defaultServerID); n != 0 {
		t.Errorf("no invalid event may be stored, found %d", n)
	}
}

func TestIngest_OversizedBody(t *testing.T) {
	setupIngest(t)
	key := serverKey(t, defaultServerID)
	body := []byte(`{"eventId":"call-0000001","type":"call_911","message":"` + strings.Repeat("a", maxIngestBody) + `"}`)
	if w := ingest(signedReq(defaultServerID, key, time.Now(), body)); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("expected 413, got %d", w.Code)
	}
	// Unsigned and oversized gets the same answer: the size check comes first.
	req := httptest.NewRequest("POST", "/api/ingest/events", bytes.NewReader(body))
	if w := ingest(req); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("unsigned: expected 413, got %d", w.Code)
	}
}

// Text that looks like SQL or HTML is stored as plain text, untouched, and
// does nothing to the database.
func TestIngest_HostileTextStoredLiterally(t *testing.T) {
	setupIngest(t)
	key := serverKey(t, defaultServerID)

	hostile := []string{
		`'; DROP TABLE game_events; --`,
		`" OR "1"="1`,
		`<script>alert(document.cookie)</script>`,
		`{{7*7}} ${7*7} @everyone`,
		`Robert'); DELETE FROM servers;--`,
	}
	for i, text := range hostile {
		w := ingest(signedReq(defaultServerID, key, time.Now(), call911(fmt.Sprintf("call-hostile%02d", i), text)))
		if w.Code != http.StatusCreated {
			t.Fatalf("%q: expected 201, got %d: %s", text, w.Code, w.Body.String())
		}
	}
	entries := listEvents(t, defaultServerID, "").Entries
	if len(entries) != len(hostile) {
		t.Fatalf("expected %d events, got %d", len(hostile), len(entries))
	}
	stored := map[string]bool{}
	for _, e := range entries {
		var p gameEvent
		json.Unmarshal(e.Payload, &p)
		stored[p.Message] = true
	}
	for _, text := range hostile {
		if !stored[text] {
			t.Errorf("%q was not stored exactly as sent", text)
		}
	}
	var servers int
	if err := db.QueryRow(`SELECT COUNT(*) FROM servers`).Scan(&servers); err != nil || servers == 0 {
		t.Errorf("servers table damaged: count=%d err=%v", servers, err)
	}
}

// ---------------------------------------------------------------------
// Rate limiting
// ---------------------------------------------------------------------

// A game server gets its own, bigger allowance; using it up doesn't lock
// a dashboard user on the same address out, and the other way round.
func TestIngest_RateLimitSeparateFromDashboard(t *testing.T) {
	setupIngest(t)
	resetLimiter()
	t.Cleanup(resetLimiter)

	handler := rateLimitWith("ingest:", ingestLimits, ingestEventsHandler)
	send := func() int {
		req := httptest.NewRequest("POST", "/api/ingest/events", strings.NewReader(`{}`))
		req.RemoteAddr = "198.51.100.7:4000"
		w := httptest.NewRecorder()
		handler(w, req)
		return w.Code
	}

	limited := 0
	for range ingestLimits.burst + 20 {
		if send() == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Fatal("a flood of ingest requests should be rate limited")
	}
	if limited > 30 {
		t.Errorf("the ingest burst should allow ~%d requests, but %d of %d were limited", ingestLimits.burst, limited, ingestLimits.burst+20)
	}

	// Same address, dashboard scope: still allowed.
	if allowed, _ := allowRequest("198.51.100.7"); !allowed {
		t.Error("using up the ingest allowance must not block the dashboard for the same address")
	}
}

// ---------------------------------------------------------------------
// Reading events
// ---------------------------------------------------------------------

func TestGameEvents_PagingFilterAndCache(t *testing.T) {
	setupIngest(t)
	key := serverKey(t, defaultServerID)

	// An empty list is cached first, then events arrive: the next read must
	// show them (the insert invalidates the cache).
	if n := len(listEvents(t, defaultServerID, "").Entries); n != 0 {
		t.Fatalf("expected no events yet, got %d", n)
	}
	for i := range 5 {
		ingest(signedReq(defaultServerID, key, time.Now(), call911(fmt.Sprintf("call-page%04d", i), "call")))
	}
	body, _ := json.Marshal(map[string]any{"eventId": "crime-page0001", "type": "crime_reported",
		"crime": "shots_fired", "location": map[string]any{"x": 1, "y": 2, "z": 3}})
	ingest(signedReq(defaultServerID, key, time.Now(), body))

	all := listEvents(t, defaultServerID, "")
	if len(all.Entries) != 6 {
		t.Fatalf("expected 6 events after inserts, got %d (stale cache?)", len(all.Entries))
	}
	if all.Entries[0].Type != "crime_reported" {
		t.Errorf("newest first: expected the crime on top, got %s", all.Entries[0].Type)
	}

	// Pages of 4: 4 + 2, no overlap, then no cursor.
	page1 := listEvents(t, defaultServerID, "?limit=4")
	if len(page1.Entries) != 4 || page1.NextCursor == nil {
		t.Fatalf("page 1: expected 4 entries and a cursor, got %d / %v", len(page1.Entries), page1.NextCursor)
	}
	page2 := listEvents(t, defaultServerID, fmt.Sprintf("?limit=4&before_id=%d", *page1.NextCursor))
	if len(page2.Entries) != 2 || page2.NextCursor != nil {
		t.Fatalf("page 2: expected 2 entries and no cursor, got %d / %v", len(page2.Entries), page2.NextCursor)
	}
	if page2.Entries[0].ID >= page1.Entries[3].ID {
		t.Error("page 2 must continue strictly after page 1")
	}

	calls := listEvents(t, defaultServerID, "?type=call_911")
	if len(calls.Entries) != 5 {
		t.Errorf("type filter: expected 5 calls, got %d", len(calls.Entries))
	}

	w := httptest.NewRecorder()
	gameEventsHandler(w, newReq("GET", "/api/game-events?type=heartbeat", nil, viewerKey))
	if w.Code != http.StatusBadRequest {
		t.Errorf("unknown type filter: expected 400, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	requireAuth(gameEventsHandler)(w, newReq("GET", "/api/game-events", nil, ""))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("no key: expected 401, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	gameEventsHandler(w, newReq("POST", "/api/game-events", nil, adminKey))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: expected 405, got %d", w.Code)
	}
}
