package main

import (
	"bufio"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A live-update stream passes through the load balancer for longer than the
// balancer's WriteTimeout, and each event arrives as it is sent (not
// buffered until the end).
func TestProxy_StreamsOutliveWriteTimeout(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := range 6 {
			fmt.Fprintf(w, "data: %d\n\n", i)
			w.(http.Flusher).Flush()
			time.Sleep(300 * time.Millisecond)
		}
	}))
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	b := &Backend{URL: target, Proxy: httputil.NewSingleHostReverseProxy(target)}
	b.Healthy.Store(true)
	saved := backends
	backends = []*Backend{b}
	defer func() { backends = saved }()

	lb := httptest.NewUnstartedServer(http.HandlerFunc(proxyHandler))
	lb.Config.WriteTimeout = 500 * time.Millisecond // the stream lasts ~1.8s
	lb.Start()
	defer lb.Close()

	read := func(path string) (lines []string, firstAfter time.Duration) {
		start := time.Now()
		resp, err := http.Get(lb.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "data: ") {
				if len(lines) == 0 {
					firstAfter = time.Since(start)
				}
				lines = append(lines, sc.Text())
			}
		}
		return lines, firstAfter
	}

	lines, first := read("/api/stream/dispatch")
	if len(lines) != 6 {
		t.Errorf("stream path: expected all 6 events through the balancer, got %d", len(lines))
	}
	if first > 250*time.Millisecond {
		t.Errorf("the first event should arrive at once, not buffered; took %v", first)
	}

	// Everything else keeps the WriteTimeout.
	if lines, _ := read("/api/calls"); len(lines) == 6 {
		t.Error("a normal path must still be cut by WriteTimeout")
	}
}
