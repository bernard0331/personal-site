package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCPUHold(t *testing.T) {
	h := newCPUHold("")
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/hold", h.serve)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Without a URL nothing is held, and the endpoint refuses everyone.
	h.acquire(true)
	if resp, err := http.Post(srv.URL+"/internal/hold", "", nil); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("hold with no URL: %v %v, want 403", resp, err)
	}
	h.release()

	h.url = srv.URL
	start := time.Now()
	h.acquire(true) // returns once the hold request is being served
	if time.Since(start) > 2*time.Second {
		t.Fatalf("acquire took %s", time.Since(start))
	}
	h.mu.Lock()
	open := h.open
	h.mu.Unlock()
	if open != 1 {
		t.Fatalf("%d hold requests open, want 1", open)
	}

	// A second run while one is held doesn't wait or open another.
	h.acquire(true)
	h.release()
	h.mu.Lock()
	open = h.open
	h.mu.Unlock()
	if open != 1 {
		t.Fatalf("after a second run came and went, %d open, want 1", open)
	}

	// The wrong token is refused.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/internal/hold", nil)
	req.Header.Set("X-Hold-Token", "nope")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong token: %v %v, want 403", resp, err)
	}

	// The last run finishing lets the hold go, and the loop stops.
	h.release()
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.mu.Lock()
		open, loop := h.open, h.loop
		h.mu.Unlock()
		if open == 0 && !loop {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the last release: %d open, loop %v", open, loop)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
