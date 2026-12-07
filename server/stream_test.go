package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------
// Helpers: a real HTTP server, and a reader for the event stream
// ---------------------------------------------------------------------

// setupStream gives the test its own hub on the test's Redis namespace and
// waits until its subscription is live.
func setupStream(t *testing.T) *streamHub {
	t.Helper()
	hub := newStreamHub(cache.client, cache.prefix)
	hub.start()
	select {
	case <-hub.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("hub never subscribed to Redis")
	}
	previous := dispatchHub
	dispatchHub = hub
	t.Cleanup(func() {
		hub.close()
		dispatchHub = previous
	})
	return hub
}

// streamServer serves the stream exactly as main() routes it.
func streamServer(t *testing.T, serverID int, writeTimeout time.Duration) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireAuth(dispatchStreamHandler)(w, withServer(r, serverID))
	}))
	ts.Config.WriteTimeout = writeTimeout
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

type sseReader struct {
	t      *testing.T
	resp   *http.Response
	events chan dispatchEvent
}

// openStream connects and reads events in the background. It fails the
// test unless the first event is "hello".
func openStream(t *testing.T, url, key string) *sseReader {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("connect: expected 200, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type should be text/event-stream, got %q", ct)
	}
	s := &sseReader{t: t, resp: resp, events: make(chan dispatchEvent, 64)}
	go func() {
		defer close(s.events)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				var ev dispatchEvent
				if json.Unmarshal([]byte(data), &ev) == nil {
					s.events <- ev
				}
			}
		}
	}()
	t.Cleanup(func() { resp.Body.Close() })
	if ev := s.next(2 * time.Second); ev == nil || ev.Type != "hello" {
		t.Fatalf("first event should be hello, got %+v", ev)
	}
	return s
}

// next waits for the next event; nil on timeout or when the stream ended.
func (s *sseReader) next(wait time.Duration) *dispatchEvent {
	select {
	case ev, ok := <-s.events:
		if !ok {
			return nil
		}
		return &ev
	case <-time.After(wait):
		return nil
	}
}

func (s *sseReader) expect(typ string, callID int64) {
	s.t.Helper()
	ev := s.next(3 * time.Second)
	if ev == nil {
		s.t.Fatalf("expected %s for call %d, got nothing", typ, callID)
	}
	if ev.Type != typ || ev.CallID != callID {
		s.t.Fatalf("expected %s for call %d, got %+v", typ, callID, *ev)
	}
}

func (s *sseReader) expectNothing(wait time.Duration) {
	s.t.Helper()
	if ev := s.next(wait); ev != nil {
		s.t.Fatalf("expected no event, got %+v", *ev)
	}
}

// ---------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------

// Every kind of dispatch change reaches an open board.
func TestStream_EveryChangeIsAnnounced(t *testing.T) {
	setupTestDB(t)
	setupStream(t)
	ts := streamServer(t, defaultServerID, 30*time.Second)
	board := openStream(t, ts.URL, viewerKey)

	c := newCallOn(t, defaultServerID, nil)
	board.expect("call.created", c.ID)

	u := newUnitOn(t, defaultServerID, "LIVE-1")
	board.expect("unit.updated", 0)

	mustCode(t, assign(t, c.ID, u), http.StatusOK, "assign")
	board.expect("call.updated", c.ID)

	mustCode(t, patchCall(t, c.ID, map[string]any{"version": 2, "status": "en_route"}), http.StatusOK, "en route")
	board.expect("call.updated", c.ID)

	mustCode(t, do(t, callNotesHandler, "POST", "/api/calls/x/notes", map[string]any{"text": "on my way"}, policeKey, defaultServerID, c.ID),
		http.StatusCreated, "note")
	board.expect("call.updated", c.ID)

	mustCode(t, unassign(t, c.ID, u), http.StatusOK, "unassign")
	board.expect("call.updated", c.ID)

	mustCode(t, do(t, unitByIDHandler, "PATCH", "/api/units/x", map[string]any{"status": "busy"}, dispatcherKey, defaultServerID, u),
		http.StatusOK, "unit busy")
	board.expect("unit.updated", 0)

	// A refused change announces nothing.
	mustCode(t, patchCall(t, c.ID, map[string]any{"version": 1, "priority": 3}), http.StatusConflict, "stale change")
	board.expectNothing(400 * time.Millisecond)
}

// A 911 call from the game shows up on boards immediately.
func TestStream_GameCallsAreAnnounced(t *testing.T) {
	setupIngest(t)
	setupStream(t)
	ts := streamServer(t, defaultServerID, 30*time.Second)
	board := openStream(t, ts.URL, viewerKey)

	w := ingest(signedReq(defaultServerID, serverKey(t, defaultServerID), time.Now(), call911("call-stream001", "Help")))
	mustCode(t, w, http.StatusCreated, "ingest")
	board.expect("call.created", result(t, w).CallID)

	// A resend of the same event changes nothing, so it announces nothing.
	ingest(signedReq(defaultServerID, serverKey(t, defaultServerID), time.Now(), call911("call-stream001", "Help")))
	board.expectNothing(400 * time.Millisecond)
}

// A change made on one API instance reaches boards connected to another:
// each instance has its own hub, and they meet in Redis.
func TestStream_ReachesEveryInstance(t *testing.T) {
	setupTestDB(t)
	hubA := setupStream(t)
	tsA := streamServer(t, defaultServerID, 30*time.Second)
	boardA := openStream(t, tsA.URL, viewerKey)

	// A second instance: its own hub and server.
	hubB := newStreamHub(cache.client, cache.prefix)
	hubB.start()
	<-hubB.ready
	t.Cleanup(hubB.close)
	tsB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatchHub = hubB
		defer func() { dispatchHub = hubA }()
		requireAuth(dispatchStreamHandler)(w, r)
	}))
	t.Cleanup(tsB.Close)
	boardB := openStream(t, tsB.URL, viewerKey)
	dispatchHub = hubA

	if hubA.count() != 1 || hubB.count() != 1 {
		t.Fatalf("each instance should hold one stream, got %d and %d", hubA.count(), hubB.count())
	}
	c := newCallOn(t, defaultServerID, nil)
	boardA.expect("call.created", c.ID)
	boardB.expect("call.created", c.ID)
}

// A board hears only its own server.
func TestStream_ServersAreSeparate(t *testing.T) {
	setupTestDB(t)
	setupStream(t)
	other := addServer(t, "stream-other")
	board := openStream(t, streamServer(t, defaultServerID, 30*time.Second).URL, viewerKey)

	theirs := newCallOn(t, other, nil)
	board.expectNothing(500 * time.Millisecond)
	_ = theirs

	mine := newCallOn(t, defaultServerID, nil)
	board.expect("call.created", mine.ID)
}

func TestStream_NeedsSignIn(t *testing.T) {
	setupTestDB(t)
	setupStream(t)
	ts := streamServer(t, defaultServerID, 30*time.Second)
	for name, key := range map[string]string{"no key": "", "wrong key": "nope"} {
		req, _ := http.NewRequest("GET", ts.URL, nil)
		if key != "" {
			req.Header.Set("X-API-Key", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: expected 401, got %d", name, resp.StatusCode)
		}
	}
	req, _ := http.NewRequest("POST", ts.URL, nil)
	req.Header.Set("X-API-Key", adminKey)
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: expected 405, got %d", resp.StatusCode)
	}
	if dispatchHub.count() != 0 {
		t.Errorf("refused requests must not hold a stream, %d open", dispatchHub.count())
	}
}

// One address can't open unlimited streams; closing one frees its place.
func TestStream_ConnectionLimit(t *testing.T) {
	setupTestDB(t)
	hub := setupStream(t)
	ts := streamServer(t, defaultServerID, 30*time.Second)

	var boards []*sseReader
	for range maxStreamsPerAddress {
		boards = append(boards, openStream(t, ts.URL, viewerKey))
	}
	req, _ := http.NewRequest("GET", ts.URL, nil)
	req.Header.Set("X-API-Key", viewerKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Errorf("stream %d: expected 503 with Retry-After, got %d", maxStreamsPerAddress+1, resp.StatusCode)
	}

	boards[0].resp.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	for hub.count() != maxStreamsPerAddress-1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if hub.count() != maxStreamsPerAddress-1 {
		t.Fatalf("a closed stream must give its place back, %d still open", hub.count())
	}
	openStream(t, ts.URL, viewerKey) // fits again
}

// The API's WriteTimeout (30s in production, 1s here) must not cut a
// stream: each write sets its own deadline.
func TestStream_OutlivesWriteTimeout(t *testing.T) {
	setupTestDB(t)
	setupStream(t)
	prev := streamHeartbeat
	streamHeartbeat = 200 * time.Millisecond
	t.Cleanup(func() { streamHeartbeat = prev })

	ts := streamServer(t, defaultServerID, time.Second)
	board := openStream(t, ts.URL, viewerKey)
	board.expectNothing(2500 * time.Millisecond) // well past the 1s timeout; only pings

	c := newCallOn(t, defaultServerID, nil)
	board.expect("call.created", c.ID)
}

// A stream ends by itself after streamMaxLife, telling the browser to
// reconnect, so a revoked role stops hearing notices soon.
func TestStream_EndsAfterMaxLife(t *testing.T) {
	setupTestDB(t)
	hub := setupStream(t)
	prev := streamMaxLife
	streamMaxLife = 500 * time.Millisecond
	t.Cleanup(func() { streamMaxLife = prev })

	board := openStream(t, streamServer(t, defaultServerID, 30*time.Second).URL, viewerKey)
	if ev := board.next(2 * time.Second); ev == nil || ev.Type != "reconnect" {
		t.Fatalf("expected a reconnect notice, got %+v", ev)
	}
	if ev := board.next(time.Second); ev != nil {
		t.Fatalf("the stream should be closed after reconnect, got %+v", *ev)
	}
	deadline := time.Now().Add(2 * time.Second)
	for hub.count() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if hub.count() != 0 {
		t.Errorf("ended stream still counted: %d", hub.count())
	}
}

// The stream checks calls.read itself, not only "signed in": a role that
// loses that permission is refused even with a valid key.
func TestStream_NeedsCallsRead(t *testing.T) {
	setupTestDB(t)
	setupStream(t)
	saved := rolePermissions[roleViewer]
	rolePermissions[roleViewer] = []permission{permPlayersRead}
	t.Cleanup(func() { rolePermissions[roleViewer] = saved })

	ts := streamServer(t, defaultServerID, 30*time.Second)
	req, _ := http.NewRequest("GET", ts.URL, nil)
	req.Header.Set("X-API-Key", viewerKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a role without calls.read: expected 403, got %d", resp.StatusCode)
	}
	if dispatchHub.count() != 0 {
		t.Errorf("a refused request must not hold a stream")
	}
}

// An officer's request reaches every board as an alert (the board sounds
// it), separate from ordinary updates.
func TestStream_RequestsAlertTheBoard(t *testing.T) {
	setupTestDB(t)
	setupStream(t)
	board := openStream(t, streamServer(t, defaultServerID, 30*time.Second).URL, viewerKey)
	o := newOfficer(t, "Alpha", "police", defaultServerID)
	unit := offDutyUnit(t, "ALERT-1")
	board.expect("unit.updated", 0) // the unit was created
	mustCode(t, o.signOn(t, unit), http.StatusOK, "sign on")
	board.expect("unit.updated", 0) // and now has a crew
	c := newCallOn(t, defaultServerID, nil)
	board.expect("call.created", c.ID)
	mustCode(t, o.respond(t, c.ID), http.StatusOK, "respond")
	board.expect("call.updated", c.ID)
	board.expect("unit.updated", 0)

	mustCode(t, o.request(t, "backup_urgent"), http.StatusOK, "urgent backup")
	board.expect("call.alert", c.ID)
}
