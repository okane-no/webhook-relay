// webhook-relay is a tiny store-and-forward HTTP relay.
//
// Clients (typically CI runners) cannot easily receive inbound HTTPS from
// third-party webhook providers (Vipps, Stripe, …) — they're behind NAT or
// running as ephemeral jobs without stable hostnames. The relay sits on a
// public hostname, accepts inbound webhook deliveries, queues them in memory
// keyed by a per-session UUID supplied via the `session` query param, and
// exposes a polling endpoint so the client can pull and replay them locally.
//
// Sessions are ephemeral: queues are in-memory only, lost on restart, and
// cleared automatically after IDLE_TTL of inactivity (default 30 min).
//
// Endpoints:
//
//	POST  /{path...}?session=<uuid>     queue the request under <uuid>
//	GET   /_relay/sessions/<id>/events  drain queued events for <id>
//	DELETE /_relay/sessions/<id>        clear queue for <id>
//	GET   /_relay/healthz               liveness/readiness
package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const defaultIdleTTL = 30 * time.Minute
const maxBodyBytes = 1 << 20 // 1 MiB; webhooks are small

// Event captures everything a downstream replay needs to reconstruct the
// original request: method, full path+query (so signature verification still
// works if the provider signs the URL), headers, and the raw body.
type Event struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
	// Body is base64-encoded to keep the JSON envelope safe for binary payloads.
	Body       string    `json:"body"`
	ReceivedAt time.Time `json:"receivedAt"`
}

type session struct {
	events     []Event
	lastTouch  time.Time
	totalBytes int
}

type relay struct {
	mu       sync.Mutex
	sessions map[string]*session
	idleTTL  time.Duration
}

func newRelay(idleTTL time.Duration) *relay {
	return &relay{sessions: map[string]*session{}, idleTTL: idleTTL}
}

func (r *relay) touch(id string) *session {
	s, ok := r.sessions[id]
	if !ok {
		s = &session{}
		r.sessions[id] = s
	}
	s.lastTouch = time.Now()
	return s
}

func (r *relay) handleIncoming(w http.ResponseWriter, req *http.Request) {
	// Reject paths under the management prefix to avoid colliding with the
	// session API — those go through their own handler.
	if strings.HasPrefix(req.URL.Path, "/_relay/") {
		http.NotFound(w, req)
		return
	}
	id := req.URL.Query().Get("session")
	if id == "" {
		http.Error(w, "missing ?session=<uuid>", http.StatusBadRequest)
		return
	}
	// Cap body size — webhooks are tiny and an unbounded reader is a footgun.
	body, err := io.ReadAll(io.LimitReader(req.Body, maxBodyBytes))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	headers := make(map[string]string, len(req.Header)+1)
	for k, v := range req.Header {
		if len(v) > 0 {
			headers[k] = v[0]
		}
	}
	// net/http puts the Host header on req.Host, not req.Header. Without it
	// downstream HMAC verification (which signs over `host`) won't match.
	headers["Host"] = req.Host
	ev := Event{
		Method:     req.Method,
		Path:       req.URL.RequestURI(), // includes raw query
		Headers:    headers,
		Body:       base64.StdEncoding.EncodeToString(body),
		ReceivedAt: time.Now().UTC(),
	}

	r.mu.Lock()
	s := r.touch(id)
	s.events = append(s.events, ev)
	s.totalBytes += len(body)
	r.mu.Unlock()

	w.WriteHeader(http.StatusOK)
}

func (r *relay) handleSession(w http.ResponseWriter, req *http.Request) {
	// /_relay/sessions/{id}/events  -> drain
	// /_relay/sessions/{id}         -> DELETE clears
	rest := strings.TrimPrefix(req.URL.Path, "/_relay/sessions/")
	if rest == req.URL.Path || rest == "" {
		http.NotFound(w, req)
		return
	}
	parts := strings.SplitN(rest, "/", 2)
	id := parts[0]

	switch {
	case len(parts) == 2 && parts[1] == "events" && req.Method == http.MethodGet:
		r.mu.Lock()
		s := r.touch(id)
		events := s.events
		s.events = nil
		r.mu.Unlock()
		if events == nil {
			events = []Event{}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(events); err != nil {
			log.Printf("encode events: %v", err)
		}

	case len(parts) == 1 && req.Method == http.MethodDelete:
		r.mu.Lock()
		delete(r.sessions, id)
		r.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	default:
		http.NotFound(w, req)
	}
}

// gcOnce removes any session whose lastTouch is older than idleTTL.
// Exposed for tests so we don't have to sleep around the goroutine.
func (r *relay) gcOnce() {
	cutoff := time.Now().Add(-r.idleTTL)
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, s := range r.sessions {
		if s.lastTouch.Before(cutoff) {
			delete(r.sessions, id)
		}
	}
}

func (r *relay) gcLoop(stop <-chan struct{}) {
	t := time.NewTicker(r.idleTTL / 2)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			r.gcOnce()
		}
	}
}

func main() {
	addr := os.Getenv("RELAY_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	ttl := defaultIdleTTL
	if v := os.Getenv("RELAY_IDLE_TTL"); v != "" {
		if parsed, err := time.ParseDuration(v); err == nil {
			ttl = parsed
		}
	}

	r := newRelay(ttl)
	stop := make(chan struct{})
	defer close(stop)
	go r.gcLoop(stop)

	mux := http.NewServeMux()
	mux.HandleFunc("/_relay/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/_relay/sessions/", r.handleSession)
	mux.HandleFunc("/", r.handleIncoming)

	log.Printf("webhook-relay listening on %s (idleTTL=%s)", addr, ttl)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}
