package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Event is broadcast to every subscriber of the same target.
type Event struct {
	ID         int64          `json:"id"`
	Repository string         `json:"repository"`
	Branch     string         `json:"branch"`
	Module     string         `json:"module,omitempty"`
	Data       map[string]any `json:"-"`
}

func (e Event) payload() []byte {
	data := map[string]any{"id": e.ID, "repository": e.Repository, "branch": e.Branch}
	if e.Module != "" {
		data["module"] = e.Module
	}
	for k, v := range e.Data {
		data[k] = v
	}
	raw, _ := json.Marshal(data)
	return raw
}

type subscriber struct {
	target Target
	ch     chan Event
}

// Hub fans server-sent events out to subscribers. Each subscriber gets its own
// buffered channel; a subscriber that cannot keep up is disconnected instead
// of blocking the publisher.
type Hub struct {
	kind        string // SSE event name: "deploy" or "release"
	historySize int
	heartbeat   time.Duration

	mu      sync.Mutex
	nextID  int64
	history []Event
	subs    map[*subscriber]struct{}
}

func NewHub(kind string, historySize int) *Hub {
	return &Hub{kind: kind, historySize: historySize, heartbeat: 20 * time.Second, nextID: 1, subs: map[*subscriber]struct{}{}}
}

func (h *Hub) Count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

func (h *Hub) Publish(t Target, data map[string]any) (Event, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	event := Event{ID: h.nextID, Repository: t.Repository, Branch: t.Branch, Module: t.Module, Data: data}
	h.nextID++
	if h.historySize > 0 {
		h.history = append(h.history, event)
		if len(h.history) > h.historySize {
			h.history = h.history[len(h.history)-h.historySize:]
		}
	}
	notified := 0
	for sub := range h.subs {
		if sub.target != t {
			continue
		}
		select {
		case sub.ch <- event:
			notified++
		default:
			close(sub.ch)
			delete(h.subs, sub)
		}
	}
	return event, notified
}

// Serve streams events for t until the client disconnects. lastEventID
// replays retained history so a reconnecting client catches up.
func (h *Hub) Serve(w http.ResponseWriter, r *http.Request, t Target) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	sub := &subscriber{target: t, ch: make(chan Event, 64)}

	h.mu.Lock()
	var replay []Event
	if last, err := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64); err == nil {
		for _, event := range h.history {
			if event.ID > last && (Target{event.Repository, event.Branch, event.Module}) == t {
				replay = append(replay, event)
			}
		}
	}
	h.subs[sub] = struct{}{}
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		if _, ok := h.subs[sub]; ok {
			delete(h.subs, sub)
			close(sub.ch)
		}
		h.mu.Unlock()
	}()

	header := w.Header()
	header.Set("Content-Type", "text/event-stream; charset=utf-8")
	header.Set("Cache-Control", "no-cache, no-transform")
	header.Set("Connection", "keep-alive")
	header.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "retry: 3000\n\n")
	for _, event := range replay {
		h.write(w, event)
	}
	flusher.Flush()

	ticker := time.NewTicker(h.heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case event, open := <-sub.ch:
			if !open {
				return
			}
			if err := h.write(w, event); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (h *Hub) write(w http.ResponseWriter, event Event) error {
	_, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", event.ID, h.kind, event.payload())
	return err
}
