package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"io"
	"log"
	"net/http"
	"sync"
	"time"
)

// Cloud Run with CPU throttling (request-based billing) gives an instance CPU
// only while it has a request in flight. Runs carry on after the request that
// queued them returns, so while any run is queued or running the site keeps
// one request open to itself: POST /internal/hold, which waits and answers
// before the service's request timeout, and is sent again until no run is
// left. Between runs the instance only uses (and pays for) CPU while it
// serves pages. The request carries a token made at start-up, so nobody else
// can keep the CPU on.

// holdFor is how long one hold request waits: under the site's 300 s
// request timeout (deploy.sh).
const holdFor = 4 * time.Minute

type cpuHold struct {
	url   string // the service's own URL; empty: no holding (CPU is always on)
	token string

	mu      sync.Mutex
	runs    int           // runs queued or running
	changed chan struct{} // closed and replaced when runs changes
	held    chan struct{} // closed and replaced when a hold request arrives
	open    int           // hold requests being served now
	loop    bool          // the holding goroutine is running
}

func newCPUHold(selfURL string) *cpuHold {
	b := make([]byte, 32)
	rand.Read(b)
	return &cpuHold{url: selfURL, token: hex.EncodeToString(b), changed: make(chan struct{}), held: make(chan struct{})}
}

// acquire says a run was queued. With wait, it waits (briefly) until the
// hold request has reached the server, so the CPU is on before the queuing
// request returns; runs resumed at start-up don't wait (the server isn't
// listening yet).
func (h *cpuHold) acquire(wait bool) {
	if h == nil || h.url == "" {
		return
	}
	h.mu.Lock()
	h.runs++
	h.signal()
	held := h.held
	if !h.loop {
		h.loop = true
		go h.keep()
	}
	already := h.open > 0
	h.mu.Unlock()
	if !wait || already {
		return
	}
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		log.Printf("cpu hold: no hold request arrived within 5 s")
	}
}

// release says a run finished (or will never run).
func (h *cpuHold) release() {
	if h == nil || h.url == "" {
		return
	}
	h.mu.Lock()
	if h.runs > 0 {
		h.runs--
	}
	h.signal()
	h.mu.Unlock()
}

func (h *cpuHold) signal() {
	close(h.changed)
	h.changed = make(chan struct{})
}

// keep sends hold requests while any run is queued or running.
func (h *cpuHold) keep() {
	c := &http.Client{Timeout: holdFor + 30*time.Second}
	for {
		h.mu.Lock()
		if h.runs == 0 {
			h.loop = false
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()
		req, _ := http.NewRequest(http.MethodPost, h.url+"/internal/hold", nil)
		req.Header.Set("X-Hold-Token", h.token)
		resp, err := c.Do(req)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				continue
			}
			// 403: another instance answered (a new revision rolling out).
			err = &holdError{resp.StatusCode}
		}
		log.Printf("cpu hold: %v; trying again", err)
		time.Sleep(2 * time.Second)
	}
}

type holdError struct{ code int }

func (e *holdError) Error() string { return "hold request answered " + http.StatusText(e.code) }

// serve handles POST /internal/hold: wait while a run is queued or running,
// at most holdFor.
func (h *cpuHold) serve(w http.ResponseWriter, r *http.Request) {
	if h.url == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Hold-Token")), []byte(h.token)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	h.mu.Lock()
	h.open++
	close(h.held)
	h.held = make(chan struct{})
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.open--
		h.mu.Unlock()
	}()
	deadline := time.After(holdFor)
	for {
		h.mu.Lock()
		if h.runs == 0 {
			h.mu.Unlock()
			break
		}
		changed := h.changed
		h.mu.Unlock()
		select {
		case <-changed:
			continue
		case <-deadline:
		case <-r.Context().Done():
		}
		break
	}
	w.Write([]byte("released\n"))
}
