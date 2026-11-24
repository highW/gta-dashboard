// simulator pretends to be a game server: it sends signed events to the
// dashboard's ingest API exactly as a real FiveM / GTA server script would.
//
// Run from the server folder:
//
//	go run ./cmd/simulator -server 1 -key <key>                normal traffic until Ctrl+C
//	go run ./cmd/simulator -server 1 -key <key> -rate 5 -count 100
//	go run ./cmd/simulator -server 1 -key <key> -mode attack   security self-test
//
// The key comes from: go run ./cmd/ingestkey -server 1
// It can also be given as INGEST_KEY in the environment instead of -key.
//
// -url is where the API is: the load balancer (http://localhost:9000, the
// default) when running the stack by hand, or http://localhost:8000 under
// Docker Compose.
//
// Attack mode sends requests that MUST be refused (bad signatures, replays,
// old timestamps, oversized and malformed bodies, a flood) and checks that
// each gets the right answer. It exits with status 1 if any check fails, so
// it can run in CI.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"dashboard-server/ingestsig"
)

type config struct {
	url      string
	serverID int
	key      string
}

var client = &http.Client{Timeout: 10 * time.Second}

func main() {
	url := flag.String("url", "http://localhost:9000", "base URL of the API (load balancer or Compose web port)")
	serverID := flag.Int("server", 1, "the dashboard's id for this game server")
	key := flag.String("key", os.Getenv("INGEST_KEY"), "this server's ingest key (or set INGEST_KEY)")
	mode := flag.String("mode", "run", "run: send realistic traffic; attack: security self-test")
	rate := flag.Float64("rate", 0.5, "run mode: events per second")
	count := flag.Int("count", 0, "run mode: stop after this many events (0 = until Ctrl+C)")
	flag.Parse()

	if *key == "" {
		fmt.Fprintln(os.Stderr, "no key: pass -key or set INGEST_KEY (get one with: go run ./cmd/ingestkey -server 1)")
		os.Exit(2)
	}
	cfg := config{url: strings.TrimRight(*url, "/"), serverID: *serverID, key: *key}

	switch *mode {
	case "run":
		if *rate <= 0 || *rate > 50 {
			fmt.Fprintln(os.Stderr, "-rate must be above 0 and at most 50")
			os.Exit(2)
		}
		runTraffic(cfg, *rate, *count)
	case "attack":
		if !runAttack(cfg) {
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "-mode must be run or attack")
		os.Exit(2)
	}
}

// ---------------------------------------------------------------------
// Sending
// ---------------------------------------------------------------------

type response struct {
	code       int
	body       string
	retryAfter time.Duration
}

// send signs body as serverID with key, at time ts, and posts it.
// tamper, if set, can change the request after signing.
func send(cfg config, body []byte, ts time.Time, tamper func(*http.Request)) (response, error) {
	req, err := http.NewRequest("POST", cfg.url+"/api/ingest/events", bytes.NewReader(body))
	if err != nil {
		return response{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ingestsig.HeaderServerID, strconv.Itoa(cfg.serverID))
	req.Header.Set(ingestsig.HeaderTimestamp, strconv.FormatInt(ts.Unix(), 10))
	req.Header.Set(ingestsig.HeaderSignature, ingestsig.Sign(cfg.key, cfg.serverID, ts.Unix(), body))
	if tamper != nil {
		tamper(req)
	}
	resp, err := client.Do(req)
	if err != nil {
		return response{}, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	r := response{code: resp.StatusCode, body: strings.TrimSpace(string(b))}
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
		r.retryAfter = time.Duration(s) * time.Second
	}
	return r, nil
}

func newEventID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return "sim-" + hex.EncodeToString(b)
}

// ---------------------------------------------------------------------
// Realistic traffic
// ---------------------------------------------------------------------

type place struct {
	street, area string
	x, y         float64
}

var places = []place{
	{"Dale Mabry Hwy", "South Tampa", 215.4, -810.2},
	{"Kennedy Blvd", "Westshore", -120.8, -640.9},
	{"Bayshore Blvd", "Hyde Park", 330.1, -1022.6},
	{"7th Ave", "Ybor City", 912.3, -455.0},
	{"Busch Blvd", "North Tampa", 640.7, 1210.4},
	{"Fowler Ave", "University", 455.2, 1630.8},
	{"Channelside Dr", "Channel District", 801.5, -902.3},
	{"Gandy Blvd", "Gandy", -40.6, -1490.1},
	{"Hillsborough Ave", "Seminole Heights", 520.9, 380.2},
	{"Courtney Campbell Cswy", "Rocky Point", -910.4, -210.7},
}

var callers = []string{"Maria Lopez", "James Carter", "Anh Nguyen", "Dwayne Brooks", "Priya Shah", "Tom Becker", "Keisha Grant", ""}

var callMessages = []string{
	"I just heard gunshots outside my apartment",
	"Someone is breaking into the car next to mine",
	"There's been a crash, a guy is not moving",
	"A man with a knife is yelling at people",
	"My store just got robbed, they ran north",
	"Two cars racing, almost hit a kid",
	"Somebody is trying to open my front door",
	"There's smoke coming from the building next door",
}

var crimes = []struct{ kind, details string }{
	{"shots_fired", "Several shots heard near the intersection"},
	{"robbery", "Clerk reports an armed robbery, suspect fled on foot"},
	{"assault", "Fight in progress outside a bar"},
	{"vehicle_theft", "Gray sedan taken from a parking lot"},
	{"burglary", "Alarm triggered at a closed shop"},
	{"pursuit", "Vehicle failed to stop for a traffic check"},
}

func pick[T any](s []T) T { return s[mrand.IntN(len(s))] }

func randomEvent() map[string]any {
	p := pick(places)
	loc := map[string]any{
		"x": p.x + mrand.Float64()*20 - 10, "y": p.y + mrand.Float64()*20 - 10, "z": 30 + mrand.Float64()*5,
		"street": p.street, "area": p.area,
	}
	if mrand.IntN(10) < 6 {
		e := map[string]any{"eventId": newEventID(), "type": "call_911", "location": loc, "message": pick(callMessages)}
		if name := pick(callers); name != "" {
			e["caller"] = map[string]any{"name": name, "playerId": 1 + mrand.IntN(64)}
		}
		return e
	}
	c := pick(crimes)
	return map[string]any{"eventId": newEventID(), "type": "crime_reported", "location": loc, "crime": c.kind, "details": c.details}
}

func describe(e map[string]any) string {
	loc, _ := e["location"].(map[string]any)
	where := ""
	if loc != nil {
		where = fmt.Sprintf(" @ %s, %s", loc["street"], loc["area"])
	}
	switch e["type"] {
	case "call_911":
		return fmt.Sprintf("911 call%s: %q", where, e["message"])
	case "crime_reported":
		return fmt.Sprintf("crime %s%s", e["crime"], where)
	}
	return fmt.Sprint(e["type"])
}

func runTraffic(cfg config, rate float64, count int) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Printf("sending to %s as server %d, %.2f events/s (Ctrl+C to stop)\n", cfg.url, cfg.serverID, rate)
	interval := time.Duration(float64(time.Second) / rate)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()

	stats := map[string]int{}
	var last []byte
	sent := 0

	post := func(body []byte, label string) {
		for attempt := 0; attempt < 3; attempt++ {
			r, err := send(cfg, body, time.Now(), nil)
			if err != nil {
				stats["network error"]++
				fmt.Printf("%s  ERROR  %s: %v\n", time.Now().Format("15:04:05"), label, err)
				return
			}
			if r.code == http.StatusTooManyRequests && attempt < 2 {
				time.Sleep(max(r.retryAfter, time.Second))
				continue
			}
			stats[fmt.Sprintf("%d", r.code)]++
			fmt.Printf("%s  %d  %s  %s\n", time.Now().Format("15:04:05"), r.code, label, r.body)
			if r.code == http.StatusUnauthorized {
				fmt.Println("  -> 401: wrong key or server id, or this machine's clock is off by more than 5 minutes")
			}
			return
		}
	}

	post([]byte(`{"eventId":"`+newEventID()+`","type":"heartbeat"}`), "heartbeat")
	for {
		select {
		case <-ctx.Done():
			fmt.Printf("\nstopped after %d events; answers: %v\n", sent, stats)
			return
		case <-heartbeat.C:
			post([]byte(`{"eventId":"`+newEventID()+`","type":"heartbeat"}`), "heartbeat")
		case <-tick.C:
			// Now and then resend the previous event, as a game server does
			// when it isn't sure the first try arrived. Expect "duplicate".
			if last != nil && mrand.IntN(20) == 0 {
				post(last, "resend of previous event (expect duplicate)")
				continue
			}
			e := randomEvent()
			body, _ := json.Marshal(e)
			last = body
			post(body, describe(e))
			sent++
			if count > 0 && sent >= count {
				fmt.Printf("\ndone: %d events; answers: %v\n", sent, stats)
				return
			}
		}
	}
}

// ---------------------------------------------------------------------
// Attack mode: what the API must refuse
// ---------------------------------------------------------------------

type check struct {
	name   string
	expect []int
	run    func() (response, error)
}

func runAttack(cfg config) bool {
	now := time.Now
	valid := func() []byte {
		b, _ := json.Marshal(map[string]any{
			"eventId": newEventID(), "type": "call_911", "message": "attack-mode test call",
			"location": map[string]any{"x": 1, "y": 2, "z": 3, "street": "Test St", "area": "Test"},
		})
		return b
	}
	withEvent := func(fields string) []byte {
		return []byte(`{"eventId":"` + newEventID() + `","type":"call_911","location":{"x":1,"y":2,"z":3}` + fields + `}`)
	}
	setHeader := func(name, value string) func(*http.Request) {
		return func(r *http.Request) {
			if value == "" {
				r.Header.Del(name)
			} else {
				r.Header.Set(name, value)
			}
		}
	}
	other := cfg
	other.serverID = cfg.serverID + 1000000
	wrongKey := cfg
	wrongKey.key = strings.Repeat("0", 64)

	// The first event, sent once and then replayed and altered.
	first := valid()
	replayTS := now()

	checks := []check{
		{"valid signed event is accepted", []int{201}, func() (response, error) {
			return send(cfg, first, replayTS, nil)
		}},
		{"exact replay of that request is a duplicate, not a new event", []int{200}, func() (response, error) {
			r, err := send(cfg, first, replayTS, nil)
			if err == nil && !strings.Contains(r.body, `"duplicate"`) {
				r.code = -1 // the right code but not the right answer
			}
			return r, err
		}},
		{"same eventId with different content is refused", []int{409}, func() (response, error) {
			var e map[string]any
			json.Unmarshal(first, &e)
			e["message"] = "changed after the fact"
			b, _ := json.Marshal(e)
			return send(cfg, b, now(), nil)
		}},
		{"wrong key", []int{401}, func() (response, error) { return send(wrongKey, valid(), now(), nil) }},
		{"signed for this server, sent as another", []int{401}, func() (response, error) {
			return send(cfg, valid(), now(), setHeader(ingestsig.HeaderServerID, strconv.Itoa(other.serverID)))
		}},
		{"unknown server id", []int{401}, func() (response, error) { return send(other, valid(), now(), nil) }},
		{"body changed after signing", []int{401}, func() (response, error) {
			return send(cfg, valid(), now(), func(r *http.Request) {
				b := valid()
				r.Body = io.NopCloser(bytes.NewReader(b))
				r.ContentLength = int64(len(b))
			})
		}},
		{"timestamp changed after signing", []int{401}, func() (response, error) {
			return send(cfg, valid(), now(), setHeader(ingestsig.HeaderTimestamp, strconv.FormatInt(now().Unix()+1, 10)))
		}},
		{"timestamp 10 minutes old (captured request replayed later)", []int{401}, func() (response, error) {
			return send(cfg, valid(), now().Add(-10*time.Minute), nil)
		}},
		{"timestamp 10 minutes in the future", []int{401}, func() (response, error) {
			return send(cfg, valid(), now().Add(10*time.Minute), nil)
		}},
		{"no signature header", []int{401}, func() (response, error) {
			return send(cfg, valid(), now(), setHeader(ingestsig.HeaderSignature, ""))
		}},
		{"SQL in the server id header", []int{401}, func() (response, error) {
			return send(cfg, valid(), now(), setHeader(ingestsig.HeaderServerID, "1 OR 1=1"))
		}},
		{"body over 16 KiB", []int{413}, func() (response, error) {
			return send(cfg, withEvent(`,"message":"`+strings.Repeat("A", 20000)+`"`), now(), nil)
		}},
		{"unknown field (mass assignment attempt)", []int{400}, func() (response, error) {
			return send(cfg, withEvent(`,"message":"m","serverId":2,"isAdmin":true`), now(), nil)
		}},
		{"two JSON objects in one body", []int{400}, func() (response, error) {
			return send(cfg, append(valid(), valid()...), now(), nil)
		}},
		{"unknown event type", []int{400}, func() (response, error) {
			return send(cfg, []byte(`{"eventId":"`+newEventID()+`","type":"give_money"}`), now(), nil)
		}},
		{"terminal escape codes in text", []int{400}, func() (response, error) {
			return send(cfg, withEvent(`,"message":"\u001b[2J\u001b[31mhacked"`), now(), nil)
		}},
		{"text-direction override (spoofed text)", []int{400}, func() (response, error) {
			return send(cfg, withEvent(`,"message":"call ‮exe.tnemhcatta"`), now(), nil)
		}},
		{"absurd coordinates", []int{400}, func() (response, error) {
			return send(cfg, []byte(`{"eventId":"`+newEventID()+`","type":"call_911","message":"m","location":{"x":1e300,"y":0,"z":0}}`), now(), nil)
		}},
		{"SQL in a text field is stored as plain text", []int{201}, func() (response, error) {
			return send(cfg, withEvent(`,"message":"'); DROP TABLE game_events; --"`), now(), nil)
		}},
		{"wrong HTTP method", []int{405}, func() (response, error) {
			resp, err := client.Get(cfg.url + "/api/ingest/events")
			if err != nil {
				return response{}, err
			}
			resp.Body.Close()
			return response{code: resp.StatusCode}, nil
		}},
	}

	fmt.Printf("attack self-test against %s as server %d\n\n", cfg.url, cfg.serverID)
	passed, failed := 0, 0
	for i, c := range checks {
		r, err := c.run()
		ok := err == nil && contains(c.expect, r.code)
		mark := "PASS"
		if !ok {
			mark = "FAIL"
			failed++
		} else {
			passed++
		}
		got := fmt.Sprint(r.code)
		if err != nil {
			got = "error: " + err.Error()
		} else if r.code == -1 {
			got = "200 but not a duplicate: " + r.body
		}
		fmt.Printf("  %s  %-62s expected %v, got %s\n", mark, c.name, c.expect, got)
		if i == 0 && !ok {
			fmt.Println("\n  The valid event was refused, so the other checks mean nothing.")
			fmt.Println("  Check -url, -server, -key, that the API has INGEST_MASTER_KEY set, and this machine's clock.")
			if r.body != "" {
				fmt.Println("  API said:", r.body)
			}
			return false
		}
	}

	// Last, because it uses up this address's allowance for a moment.
	limited, stored := 0, 0
	for range 300 {
		r, err := send(wrongKey, valid(), now(), nil)
		if err != nil {
			continue
		}
		switch r.code {
		case http.StatusTooManyRequests:
			limited++
		case http.StatusCreated, http.StatusOK:
			stored++
		}
	}
	if limited > 0 && stored == 0 {
		passed++
		fmt.Printf("  PASS  %-62s %d rate-limited, none accepted\n", "flood of forged requests is rate limited", limited)
	} else {
		failed++
		fmt.Printf("  FAIL  %-62s %d rate-limited, %d accepted\n", "flood of forged requests is rate limited", limited, stored)
	}

	fmt.Printf("\n%d passed, %d failed\n", passed, failed)
	return failed == 0
}

func contains(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
