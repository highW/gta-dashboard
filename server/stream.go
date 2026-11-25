package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// ---------------------------------------------------------------------
// Live updates: GET /api/stream/dispatch (Server-Sent Events)
//
// The dispatch board keeps one of these open. Whenever a call or unit
// changes, the stream sends a small notice such as
//
//	data: {"type":"call.created","callId":42}
//
// and the board reloads what it shows through the normal API. The notice
// carries no call data, so the stream can't leak anything the normal,
// permission-checked endpoints wouldn't show, and a missed notice is never
// a wrong board: just a slightly late one until the next.
//
// Two API instances run behind the load balancer, and a change on one must
// reach browsers connected to the other. So changes are published to Redis
// (one channel per server), and every instance subscribes and forwards to
// its own browsers. That also keeps servers apart: a browser only ever
// hears its own server's channel.
//
// Each connection lives at most streamMaxLife, then the browser reconnects.
// That bounds how long a revoked role keeps hearing notices, and lets load
// balancers and proxies rotate connections. A comment line every
// streamHeartbeat keeps proxies (nginx waits 45s) from closing a quiet
// stream.
// ---------------------------------------------------------------------

// Variables only so tests can shorten them.
var (
	streamHeartbeat    = 20 * time.Second
	streamMaxLife      = 5 * time.Minute
	streamWriteTimeout = 10 * time.Second // one slow client can't hold a goroutine forever
)

const (
	streamBuffer = 32 // notices queued per connection before dropping

	maxStreamsPerInstance = 1000
	maxStreamsPerAddress  = 10
)

// dispatchEvent is one notice. Type is call.created, call.updated or
// unit.updated.
type dispatchEvent struct {
	Type   string `json:"type"`
	CallID int64  `json:"callId,omitempty"`
}

func streamChannel(prefix string, serverID int) string {
	return prefix + "stream:dispatch:" + strconv.Itoa(serverID)
}

// notifyDispatch makes the dispatch lists fresh and tells every connected
// board. Publishing is best effort: if Redis is down the change still
// happened, and boards catch up on their next reload.
func notifyDispatch(serverID int, ev dispatchEvent) {
	invalidateDispatch(serverID)
	data, _ := json.Marshal(ev)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := cache.client.Publish(ctx, streamChannel(cache.prefix, serverID), data).Err(); err != nil {
		log.Printf("stream: publish failed: %v", err)
	}
}

// streamHub is one instance's connection to Redis pub/sub and the list of
// browsers connected to this instance.
type streamHub struct {
	client *redis.Client
	prefix string

	mu        sync.Mutex
	subs      map[int]map[chan []byte]struct{} // server id -> connections
	perAddr   map[string]int
	total     int
	running   bool
	stop      context.CancelFunc
	ready     chan struct{} // closed once the Redis subscription is active
	readyOnce sync.Once
}

func newStreamHub(client *redis.Client, prefix string) *streamHub {
	return &streamHub{
		client:  client,
		prefix:  prefix,
		subs:    map[int]map[chan []byte]struct{}{},
		perAddr: map[string]int{},
		ready:   make(chan struct{}),
	}
}

// dispatchHub is set in main() once Redis is configured (tests set their own).
var dispatchHub *streamHub

// start subscribes to every server's channel, once.
func (h *streamHub) start() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running {
		return
	}
	h.running = true
	ctx, cancel := context.WithCancel(context.Background())
	h.stop = cancel
	go h.run(ctx)
}

func (h *streamHub) run(ctx context.Context) {
	pattern := h.prefix + "stream:dispatch:*"
	channelPrefix := h.prefix + "stream:dispatch:"
	for ctx.Err() == nil {
		ps := h.client.PSubscribe(ctx, pattern)
		// Receive waits for Redis to confirm, so "ready" means really ready.
		if _, err := ps.Receive(ctx); err != nil {
			ps.Close()
			if ctx.Err() == nil {
				log.Printf("stream: subscribe failed, retrying: %v", err)
				time.Sleep(2 * time.Second)
			}
			continue
		}
		h.readyOnce.Do(func() { close(h.ready) })
		// Closing the subscription ends the loop below when the hub stops.
		done := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				ps.Close()
			case <-done:
			}
		}()
		// go-redis reconnects this subscription by itself if Redis drops.
		for msg := range ps.Channel() {
			serverID, err := strconv.Atoi(strings.TrimPrefix(msg.Channel, channelPrefix))
			if err != nil {
				continue
			}
			h.deliver(serverID, []byte(msg.Payload))
		}
		close(done)
		ps.Close()
	}
}

// close stops the subscription (tests; main lets the process end).
func (h *streamHub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stop != nil {
		h.stop()
	}
}

func (h *streamHub) deliver(serverID int, payload []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs[serverID] {
		select {
		case ch <- payload:
		default:
			// This browser isn't keeping up. Dropping is safe: every notice
			// means "reload", and the next one does the same job.
		}
	}
}

// subscribe registers a connection. ok is false when this instance or this
// address already has as many streams as allowed.
func (h *streamHub) subscribe(serverID int, addr string) (ch chan []byte, unsubscribe func(), ok bool) {
	h.start()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.total >= maxStreamsPerInstance || h.perAddr[addr] >= maxStreamsPerAddress {
		return nil, nil, false
	}
	ch = make(chan []byte, streamBuffer)
	if h.subs[serverID] == nil {
		h.subs[serverID] = map[chan []byte]struct{}{}
	}
	h.subs[serverID][ch] = struct{}{}
	h.perAddr[addr]++
	h.total++

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.subs[serverID], ch)
			if len(h.subs[serverID]) == 0 {
				delete(h.subs, serverID)
			}
			if h.perAddr[addr]--; h.perAddr[addr] <= 0 {
				delete(h.perAddr, addr)
			}
			h.total--
		})
	}, true
}

func (h *streamHub) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.total
}

// dispatchStreamHandler serves one browser's stream.
func dispatchStreamHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !can(r, permCallsRead) {
		forbidden(w)
		return
	}
	hub := dispatchHub
	if hub == nil {
		http.Error(w, "Live updates are not available", http.StatusServiceUnavailable)
		return
	}
	serverID := serverFor(r)
	events, unsubscribe, ok := hub.subscribe(serverID, clientIP(r))
	if !ok {
		w.Header().Set("Retry-After", "30")
		http.Error(w, "Too many live connections: close some dashboard tabs", http.StatusServiceUnavailable)
		return
	}
	defer unsubscribe()

	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // nginx: pass each line on at once
	w.WriteHeader(http.StatusOK)

	// write sends one piece with its own deadline. The server-wide
	// WriteTimeout (30s) would otherwise cut every stream after 30 seconds;
	// a deadline per write still drops a browser that stops reading.
	write := func(s string) bool {
		if err := rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout)); err != nil {
			return false
		}
		if _, err := fmt.Fprint(w, s); err != nil {
			return false
		}
		return rc.Flush() == nil
	}

	// retry: how long the browser waits before reconnecting. "hello" lets
	// it know the stream is up, so it reloads once to catch anything it
	// missed while disconnected.
	if !write("retry: 3000\n\ndata: {\"type\":\"hello\"}\n\n") {
		return
	}
	heartbeat := time.NewTicker(streamHeartbeat)
	defer heartbeat.Stop()
	end := time.NewTimer(streamMaxLife)
	defer end.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-end.C:
			write("data: {\"type\":\"reconnect\"}\n\n")
			return
		case <-heartbeat.C:
			if !write(": ping\n\n") {
				return
			}
		case payload := <-events:
			if !write("data: " + string(payload) + "\n\n") {
				return
			}
		}
	}
}
