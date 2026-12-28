package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// Builders hold no secrets. They claim jobs with BUILDER_TOKEN and get a
// one-time job token that only allows downloading that job's source and
// uploading (or failing) its result. The master keeps the GitHub token and
// the signing key and signs what builders return.

// JobSpec is what a builder receives when it claims a job.
type JobSpec struct {
	ID         string `json:"id"`
	Token      string `json:"token"`
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	Module     string `json:"module,omitempty"`
	Commit     string `json:"commit"`
	Framework  string `json:"framework"`
	Kind       string `json:"kind"`
	// Platform is the replica platform to build for, or "any".
	Platform string `json:"platform"`
	// Native jobs must run on a builder of Platform; others may cross-build.
	Native         bool     `json:"native"`
	JavaVersion    int      `json:"javaVersion,omitempty"`
	Env            []string `json:"env,omitempty"`
	TimeoutSeconds int      `json:"timeoutSeconds"`
}

func (s JobSpec) target() Target { return Target{s.Repository, s.Branch, s.Module} }

type jobOutcome struct {
	file     string
	artifact Artifact
	err      error
}

type job struct {
	spec       JobSpec
	sourceFile string
	state      string // queued, building, done, failed
	builder    string
	deadline   time.Time
	attempts   int
	outcome    chan jobOutcome // buffered; receives exactly one outcome
}

// JobStatus is reported on /health.
type JobStatus struct {
	Platform string `json:"platform"`
	Kind     string `json:"kind"`
	State    string `json:"state"`
	Builder  string `json:"builder,omitempty"`
}

// BuilderInfo describes a connected builder.
type BuilderInfo struct {
	Name     string   `json:"name"`
	Platform string   `json:"platform"`
	Kinds    []string `json:"kinds"`
	LastSeen string   `json:"lastSeen"`
	// WaitSeconds is how long a claim may wait for a job (1–25, default 25).
	WaitSeconds int `json:"waitSeconds,omitempty"`
	seen        time.Time
}

type Dispatcher struct {
	token    string
	store    *Store
	maxBytes int64

	mu       sync.Mutex
	queue    []*job // queued jobs in order
	jobs     map[string]*job
	builders map[string]*BuilderInfo
	wake     chan struct{}
}

func NewDispatcher(token string, store *Store, maxBytes int64) *Dispatcher {
	return &Dispatcher{token: token, store: store, maxBytes: maxBytes, jobs: map[string]*job{}, builders: map[string]*BuilderInfo{}, wake: make(chan struct{})}
}

func randomToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (d *Dispatcher) notify() {
	close(d.wake)
	d.wake = make(chan struct{})
}

// Enqueue queues a job; its outcome arrives on the returned job's channel.
func (d *Dispatcher) Enqueue(spec JobSpec, sourceFile string) *job {
	spec.ID, spec.Token = randomToken()[:24], randomToken()
	j := &job{spec: spec, sourceFile: sourceFile, state: "queued", outcome: make(chan jobOutcome, 1)}
	d.mu.Lock()
	d.jobs[spec.ID] = j
	d.queue = append(d.queue, j)
	d.notify()
	d.mu.Unlock()
	return j
}

// Cancel withdraws a job that is no longer needed.
func (d *Dispatcher) Cancel(j *job) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.remove(j)
}

func (d *Dispatcher) remove(j *job) {
	delete(d.jobs, j.spec.ID)
	d.queue = slices.DeleteFunc(d.queue, func(q *job) bool { return q == j })
}

func (d *Dispatcher) finish(j *job, outcome jobOutcome) {
	if outcome.err != nil {
		j.state = "failed"
	} else {
		j.state = "done"
	}
	d.remove(j)
	select {
	case j.outcome <- outcome:
	default:
	}
}

func (d *Dispatcher) Status(jobs []*job) []JobStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]JobStatus, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, JobStatus{Platform: j.spec.Platform, Kind: j.spec.Kind, State: j.state, Builder: j.builder})
	}
	return out
}

func (d *Dispatcher) Builders() []BuilderInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := []BuilderInfo{}
	for name, b := range d.builders {
		if time.Since(b.seen) > 2*time.Minute {
			delete(d.builders, name)
			continue
		}
		info := *b
		info.LastSeen = b.seen.UTC().Format(time.RFC3339)
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b BuilderInfo) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Reap requeues jobs whose builder went silent past their deadline, once.
func (d *Dispatcher) Reap(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, j := range d.jobs {
		if j.state != "building" || now.Before(j.deadline) {
			continue
		}
		if j.attempts >= 2 {
			log.Printf("[dispatch] job %s (%s %s) timed out on %s", j.spec.ID, j.spec.Kind, j.spec.Platform, j.builder)
			d.finish(j, jobOutcome{err: fmt.Errorf("%s build for %s timed out on builder %s", j.spec.Kind, j.spec.Platform, j.builder)})
			continue
		}
		log.Printf("[dispatch] job %s timed out on %s; requeued", j.spec.ID, j.builder)
		j.state, j.builder = "queued", ""
		j.spec.Token = randomToken() // the old builder's token stops working
		d.queue = append(d.queue, j)
		d.notify()
	}
}

func (d *Dispatcher) matches(j *job, b *BuilderInfo) bool {
	if !slices.Contains(b.Kinds, j.spec.Kind) {
		return false
	}
	return !j.spec.Native || j.spec.Platform == PlatformAny || j.spec.Platform == b.Platform
}

// claim assigns the first matching job to the builder, waiting up to wait.
func (d *Dispatcher) claim(b BuilderInfo, wait time.Duration, done <-chan struct{}) *JobSpec {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		d.mu.Lock()
		b.seen = time.Now()
		info := b
		d.builders[b.Name] = &info
		for i, j := range d.queue {
			if d.matches(j, &b) {
				d.queue = append(d.queue[:i], d.queue[i+1:]...)
				j.state, j.builder, j.attempts = "building", b.Name, j.attempts+1
				j.deadline = time.Now().Add(time.Duration(j.spec.TimeoutSeconds)*time.Second + 2*time.Minute)
				spec := j.spec
				d.mu.Unlock()
				log.Printf("[dispatch] %s %s for %s -> builder %s", spec.Kind, spec.target().Key(), spec.Platform, b.Name)
				return &spec
			}
		}
		wake := d.wake
		d.mu.Unlock()
		select {
		case <-wake:
		case <-timer.C:
			return nil
		case <-done:
			return nil
		}
	}
}

// ─── HTTP ─────────────────────────────────────────────────────────────────────

func (d *Dispatcher) builderAuthorized(w http.ResponseWriter, r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if ok && d.token != "" && secureEqual(token, d.token) {
		return true
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
	return false
}

// jobFor authorizes a request with the job's one-time token.
func (d *Dispatcher) jobFor(w http.ResponseWriter, r *http.Request) *job {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	d.mu.Lock()
	j := d.jobs[r.PathValue("id")]
	d.mu.Unlock()
	if j == nil || j.state != "building" || !secureEqual(token, j.spec.Token) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unknown or expired job"})
		return nil
	}
	return j
}

func (d *Dispatcher) handleClaim(w http.ResponseWriter, r *http.Request) {
	if !d.builderAuthorized(w, r) {
		return
	}
	var b BuilderInfo
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&b); err != nil || b.Name == "" || len(b.Kinds) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name, platform and kinds are required"})
		return
	}
	if _, _, err := ParsePlatform(b.Platform); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	wait := 25 * time.Second
	if b.WaitSeconds >= 1 && b.WaitSeconds < 25 {
		wait = time.Duration(b.WaitSeconds) * time.Second
	}
	b.WaitSeconds = 0
	if spec := d.claim(b, wait, r.Context().Done()); spec != nil {
		writeJSON(w, http.StatusOK, spec)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d *Dispatcher) handleSource(w http.ResponseWriter, r *http.Request) {
	j := d.jobFor(w, r)
	if j == nil {
		return
	}
	file, err := os.Open(j.sourceFile)
	if err != nil {
		writeJSON(w, http.StatusGone, map[string]string{"error": "source no longer available"})
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/gzip")
	io.Copy(w, file)
}

func (d *Dispatcher) handleResult(w http.ResponseWriter, r *http.Request) {
	j := d.jobFor(w, r)
	if j == nil {
		return
	}
	incoming := d.store.IncomingPath()
	out, err := os.OpenFile(incoming, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot store result"})
		return
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, hash), http.MaxBytesReader(w, r.Body, d.maxBytes))
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil || n == 0 {
		os.Remove(incoming)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "result upload failed"})
		return
	}
	nodeModules := r.Header.Get("X-Nexcore-Node-Modules")
	if nodeModules != "" && !regexpDigits.MatchString(nodeModules) {
		nodeModules = ""
	}
	artifact := Artifact{SHA256: hex.EncodeToString(hash.Sum(nil)), Size: n, NodeModules: nodeModules}
	d.mu.Lock()
	if j.state != "building" { // timed out and requeued meanwhile
		d.mu.Unlock()
		os.Remove(incoming)
		writeJSON(w, http.StatusConflict, map[string]string{"error": "job is no longer assigned"})
		return
	}
	// A builder that predates modules would package something else.
	if r.Header.Get("X-Nexcore-Module") != j.spec.Module {
		d.finish(j, jobOutcome{err: fmt.Errorf("builder %s does not support modules; update it", j.builder)})
		d.mu.Unlock()
		os.Remove(incoming)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "result is not for the requested module"})
		return
	}
	d.finish(j, jobOutcome{file: incoming, artifact: artifact})
	d.mu.Unlock()
	log.Printf("[dispatch] %s %s for %s done by %s (%.1f MB)", j.spec.Kind, j.spec.target().Key(), j.spec.Platform, j.builder, float64(n)/1e6)
	writeJSON(w, http.StatusOK, map[string]string{"sha256": artifact.SHA256})
}

func (d *Dispatcher) handleFail(w http.ResponseWriter, r *http.Request) {
	j := d.jobFor(w, r)
	if j == nil {
		return
	}
	var report struct {
		Error string `json:"error"`
		Log   string `json:"log"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&report)
	if report.Log != "" {
		log.Printf("[dispatch] %s %s for %s failed on %s; last output:\n%s", j.spec.Kind, j.spec.target().Key(), j.spec.Platform, j.builder, report.Log)
	}
	d.mu.Lock()
	d.finish(j, jobOutcome{err: fmt.Errorf("%s build for %s failed on builder %s: %s", j.spec.Kind, j.spec.Platform, j.builder, truncate(report.Error, 500))})
	d.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// DemandJob is a job as seen by a scaler: what kind of builder it needs.
type DemandJob struct {
	Kind     string `json:"kind"`
	Platform string `json:"platform"`
	Native   bool   `json:"native"`
	State    string `json:"state"` // queued or building
	Builder  string `json:"builder,omitempty"`
}

// Demand is what scalers read to decide how many builders to start.
type Demand struct {
	Jobs     []DemandJob   `json:"jobs"`
	Builders []BuilderInfo `json:"builders"`
}

func (d *Dispatcher) Demand() Demand {
	demand := Demand{Jobs: []DemandJob{}, Builders: d.Builders()}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, j := range d.jobs {
		if j.state == "queued" || j.state == "building" {
			demand.Jobs = append(demand.Jobs, DemandJob{Kind: j.spec.Kind, Platform: j.spec.Platform, Native: j.spec.Native, State: j.state, Builder: j.builder})
		}
	}
	return demand
}

func (d *Dispatcher) handleDemand(w http.ResponseWriter, r *http.Request) {
	if d.builderAuthorized(w, r) {
		writeJSON(w, http.StatusOK, d.Demand())
	}
}

func (d *Dispatcher) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /builders/demand", d.handleDemand)
	mux.HandleFunc("POST /builders/claim", d.handleClaim)
	mux.HandleFunc("GET /builders/jobs/{id}/source", d.handleSource)
	mux.HandleFunc("POST /builders/jobs/{id}/result", d.handleResult)
	mux.HandleFunc("POST /builders/jobs/{id}/fail", d.handleFail)
}
