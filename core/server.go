package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	deliveryTTL       = 24 * time.Hour
	deliveryCacheSize = 10_000
)

type Server struct {
	cfg      *Config
	deploys  *Hub // push events for legacy runners (nextcli watch)
	releases *Hub // release events for replicas (nextcli replica)
	store    *Store
	builder  *Orchestrator

	mu         sync.Mutex
	deliveries map[string]time.Time
	order      []string
}

func NewServer(cfg *Config, deploys, releases *Hub, store *Store, builder *Orchestrator) *Server {
	return &Server{cfg: cfg, deploys: deploys, releases: releases, store: store, builder: builder, deliveries: map[string]time.Time{}}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	body, _ := json.Marshal(value)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	w.Write(body)
}

// secureEqual compares fixed-length digests so neither content nor length
// leaks through timing.
func secureEqual(a, b string) bool {
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func VerifyGitHubSignature(body []byte, signature, secret string) bool {
	if signature == "" || secret == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return secureEqual(signature, "sha256="+hex.EncodeToString(mac.Sum(nil)))
}

func (s *Server) authorized(w http.ResponseWriter, r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if ok && secureEqual(token, s.cfg.MasterToken) {
		return true
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
	return false
}

func targetFromQuery(w http.ResponseWriter, r *http.Request) (Target, bool) {
	repository := NormalizeRepository(r.URL.Query().Get("repository"))
	branch := strings.TrimSpace(r.URL.Query().Get("branch"))
	module := strings.TrimSpace(r.URL.Query().Get("module"))
	if repository == "" || !ValidBranch(branch) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repository and branch are required"})
		return Target{}, false
	}
	if module != "" && !ValidModule(module) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "module is invalid"})
		return Target{}, false
	}
	return Target{repository, branch, module}, true
}

func (s *Server) seenDelivery(id string) bool {
	if id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for len(s.order) > 0 && (now.Sub(s.deliveries[s.order[0]]) > deliveryTTL || len(s.order) >= deliveryCacheSize) {
		delete(s.deliveries, s.order[0])
		s.order = s.order[1:]
	}
	if _, ok := s.deliveries[id]; ok {
		return true
	}
	s.deliveries[id] = now
	s.order = append(s.order, id)
	return false
}

func (s *Server) webhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "payload too large"})
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unreadable body"})
		}
		return
	}
	if !VerifyGitHubSignature(body, r.Header.Get("X-Hub-Signature-256"), s.cfg.WebhookSecret) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid webhook signature"})
		return
	}
	switch r.Header.Get("X-GitHub-Event") {
	case "ping":
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	case "push":
	default:
		writeJSON(w, http.StatusAccepted, map[string]any{"accepted": false, "reason": "event ignored"})
		return
	}

	var payload struct {
		Ref        string `json:"ref"`
		After      string `json:"after"`
		Deleted    bool   `json:"deleted"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		HeadCommit *struct {
			ID      string `json:"id"`
			Message string `json:"message"`
		} `json:"head_commit"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
		return
	}
	t := Target{Repository: NormalizeRepository(payload.Repository.FullName), Branch: BranchFromRef(payload.Ref)}
	skip := payload.Deleted || (payload.HeadCommit != nil && strings.Contains(payload.HeadCommit.Message, "[skip nexcore]"))
	if t.Repository == "" || t.Branch == "" || skip {
		writeJSON(w, http.StatusAccepted, map[string]any{"accepted": false, "reason": "push ignored"})
		return
	}
	delivery := r.Header.Get("X-GitHub-Delivery")
	if s.seenDelivery(delivery) {
		writeJSON(w, http.StatusAccepted, map[string]any{"accepted": true, "duplicate": true, "notified": 0})
		return
	}

	commit := payload.After
	if commit == "" && payload.HeadCommit != nil {
		commit = payload.HeadCommit.ID
	}
	event, notified := s.deploys.Publish(t, map[string]any{
		"delivery": delivery, "commit": commit, "timestamp": time.Now().UTC().Format(time.RFC3339),
	})
	building := s.builder != nil && s.builder.RequestPush(t, "push "+delivery)
	log.Printf("[master] push %s -> %d runner(s), build=%v", t.Key(), notified, building)
	writeJSON(w, http.StatusAccepted, map[string]any{"accepted": true, "notified": notified, "eventId": event.ID, "building": building})
}

func (s *Server) latestRelease(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	t, ok := targetFromQuery(w, r)
	if !ok {
		return
	}
	release, found := s.store.Latest(t)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no release published yet"})
		return
	}
	writeJSON(w, http.StatusOK, release)
}

func (s *Server) downloadRelease(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(w, r) {
		return
	}
	id := r.PathValue("id")
	release, ok := s.store.Get(id)
	if !releaseIDPattern.MatchString(id) || !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "release not found"})
		return
	}
	artifact, ok := release.Parsed.Artifacts[r.PathValue("platform")]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "release has no package for this platform"})
		return
	}
	file, err := os.Open(s.store.BlobPath(artifact.SHA256))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "release not found"})
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Length", strconv.FormatInt(artifact.Size, 10))
	w.Header().Set("Cache-Control", "no-store")
	io.Copy(w, file)
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{"ok": true, "clients": s.deploys.Count(), "replicas": s.releases.Count()}
		if s.builder != nil {
			body["builds"] = s.builder.Status()
			body["builders"] = s.builder.dispatch.Builders()
		}
		writeJSON(w, http.StatusOK, body)
	})
	mux.HandleFunc("POST /webhook", s.webhook)
	mux.HandleFunc("POST /webhooks/github", s.webhook)
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		if t, ok := targetFromQuery(w, r); ok && s.authorized(w, r) {
			s.deploys.Serve(w, r, t)
		}
	})
	mux.HandleFunc("GET /releases/events", func(w http.ResponseWriter, r *http.Request) {
		if t, ok := targetFromQuery(w, r); ok && s.authorized(w, r) {
			s.releases.Serve(w, r, t)
		}
	})
	mux.HandleFunc("GET /releases/latest", s.latestRelease)
	if s.builder != nil {
		s.builder.dispatch.Routes(mux)
	}
	mux.HandleFunc("GET /releases/{id}/artifacts/{platform}", s.downloadRelease)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	})
	return mux
}
