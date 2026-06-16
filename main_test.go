package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	r := newRelay(defaultIdleTTL)
	mux := http.NewServeMux()
	mux.HandleFunc("/_relay/sessions/", r.handleSession)
	mux.HandleFunc("/", r.handleIncoming)
	return httptest.NewServer(mux)
}

func TestQueueAndDrainRoundTrip(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	res, err := http.Post(srv.URL+"/foo/bar?session=abc", "application/json", strings.NewReader(`{"hi":1}`))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("post: err=%v status=%d", err, res.StatusCode)
	}

	res2, err := http.Get(srv.URL + "/_relay/sessions/abc/events")
	if err != nil || res2.StatusCode != 200 {
		t.Fatalf("get: err=%v status=%d", err, res2.StatusCode)
	}
	var events []Event
	if err := json.NewDecoder(res2.Body).Decode(&events); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("want 1 event, got %d", len(events))
	}
	if events[0].Path != "/foo/bar?session=abc" {
		t.Errorf("path: %q", events[0].Path)
	}
	body, _ := base64.StdEncoding.DecodeString(events[0].Body)
	if string(body) != `{"hi":1}` {
		t.Errorf("body: %q", body)
	}

	// Second drain should be empty — events are consumed on read.
	res3, _ := http.Get(srv.URL + "/_relay/sessions/abc/events")
	var events2 []Event
	json.NewDecoder(res3.Body).Decode(&events2)
	if len(events2) != 0 {
		t.Errorf("expected drain on read, got %d", len(events2))
	}
}

func TestSessionRequired(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	res, _ := http.Post(srv.URL+"/foo", "application/json", strings.NewReader(""))
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("want 400 without session, got %d", res.StatusCode)
	}
}

func TestSessionsAreIsolated(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()
	http.Post(srv.URL+"/x?session=one", "text/plain", strings.NewReader("a"))
	http.Post(srv.URL+"/x?session=two", "text/plain", strings.NewReader("b"))

	res, _ := http.Get(srv.URL + "/_relay/sessions/one/events")
	var events []Event
	json.NewDecoder(res.Body).Decode(&events)
	if len(events) != 1 {
		t.Fatalf("session one: want 1 event, got %d", len(events))
	}
	body, _ := base64.StdEncoding.DecodeString(events[0].Body)
	if string(body) != "a" {
		t.Errorf("session one body: %q", body)
	}
}

func TestGCRemovesIdleSessions(t *testing.T) {
	r := newRelay(time.Minute)
	r.mu.Lock()
	r.sessions["stale"] = &session{lastTouch: time.Now().Add(-time.Hour)}
	r.sessions["fresh"] = &session{lastTouch: time.Now()}
	r.mu.Unlock()
	r.gcOnce()
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.sessions["stale"]; ok {
		t.Error("stale session should have been GC'd")
	}
	if _, ok := r.sessions["fresh"]; !ok {
		t.Error("fresh session should still be present")
	}
}
