package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	githubAPI    = "https://api.github.com"
	commitSHA    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	regexpDigits = regexp.MustCompile(`^\d{1,4}$`)
)

// BuildStatus is reported on /health.
type BuildStatus struct {
	State     string      `json:"state"` // idle, queued, building, failed
	Commit    string      `json:"commit,omitempty"`
	Release   string      `json:"release,omitempty"`
	Error     string      `json:"error,omitempty"`
	Jobs      []JobStatus `json:"jobs,omitempty"`
	UpdatedAt string      `json:"updatedAt"`
}

type targetState struct {
	queued, running, pending bool
	status                   BuildStatus
	jobs                     []*job
}

// Orchestrator runs releases: it fetches the source from GitHub, splits the
// build into builder jobs per platform, waits for them, then signs, stores
// and announces the release. It never runs build code itself.
type Orchestrator struct {
	cfg      *Config
	store    *Store
	releases *Hub
	dispatch *Dispatcher
	runs     chan Target

	mu     sync.Mutex
	states map[string]*targetState
}

func NewOrchestrator(cfg *Config, store *Store, releases *Hub, dispatch *Dispatcher) *Orchestrator {
	o := &Orchestrator{cfg: cfg, store: store, releases: releases, dispatch: dispatch,
		runs: make(chan Target, len(cfg.Targets)+1), states: map[string]*targetState{}}
	for key := range cfg.Targets {
		o.states[key] = &targetState{status: BuildStatus{State: "idle", UpdatedAt: now()}}
	}
	return o
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

func (o *Orchestrator) Start(ctx context.Context) {
	for i := 0; i < o.cfg.Concurrency; i++ {
		go o.worker(ctx)
	}
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case t := <-ticker.C:
				o.dispatch.Reap(t)
			}
		}
	}()
	for _, t := range o.cfg.Targets {
		if _, ok := o.store.Latest(t); !ok {
			o.Request(t, "startup")
		}
	}
}

func (o *Orchestrator) Status() map[string]BuildStatus {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := map[string]BuildStatus{}
	for key, st := range o.states {
		status := st.status
		if len(st.jobs) > 0 {
			status.Jobs = o.dispatch.Status(st.jobs)
		}
		out[key] = status
	}
	return out
}

// Request schedules a release of t. It reports false when t is not a target.
func (o *Orchestrator) Request(t Target, reason string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	st, ok := o.states[t.Key()]
	if !ok {
		return false
	}
	if st.queued || st.running {
		st.pending = true
		log.Printf("[build] %s: already in progress, queued follow-up (%s)", t.Key(), reason)
		return true
	}
	st.queued = true
	st.status = BuildStatus{State: "queued", UpdatedAt: now()}
	o.runs <- t
	log.Printf("[build] %s: queued (%s)", t.Key(), reason)
	return true
}

// RequestPush schedules every target of the pushed repository and branch: the
// whole repository and each of its modules. It reports false when there is none.
func (o *Orchestrator) RequestPush(push Target, reason string) bool {
	building := false
	for _, t := range o.cfg.Targets {
		if t.Repository == push.Repository && t.Branch == push.Branch {
			building = o.Request(t, reason) || building
		}
	}
	return building
}

func (o *Orchestrator) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case t := <-o.runs:
			o.mu.Lock()
			st := o.states[t.Key()]
			st.queued, st.running = false, true
			st.status = BuildStatus{State: "building", UpdatedAt: now()}
			o.mu.Unlock()

			release, err := o.run(ctx, t, st)

			o.mu.Lock()
			st.running, st.jobs = false, nil
			if err != nil {
				st.status = BuildStatus{State: "failed", Error: err.Error(), UpdatedAt: now()}
				log.Printf("[build] %s: FAILED: %v", t.Key(), err)
			} else {
				st.status = BuildStatus{State: "idle", Commit: release.Parsed.Commit, Release: release.ID, UpdatedAt: now()}
			}
			if st.pending {
				st.pending, st.queued = false, true
				st.status.State = "queued"
				o.runs <- t
			}
			o.mu.Unlock()
		}
	}
}

// ─── GitHub ───────────────────────────────────────────────────────────────────

func (o *Orchestrator) github(ctx context.Context, path, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubAPI+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+o.cfg.GitHubToken)
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "nexcore")
	res, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("GitHub %s: HTTP %d", strings.SplitN(path, "?", 2)[0], res.StatusCode)
	}
	return res, nil
}

// ResolveCommit returns the commit at the head of the target's branch.
func (o *Orchestrator) ResolveCommit(ctx context.Context, t Target) (string, error) {
	res, err := o.github(ctx, "/repos/"+t.Repository+"/commits/"+t.Branch, "application/vnd.github.sha")
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 128))
	commit := strings.TrimSpace(string(raw))
	if !commitSHA.MatchString(commit) {
		return "", fmt.Errorf("GitHub returned no commit for %s", t.Key())
	}
	return commit, nil
}

// FetchSource downloads the repository at commit as a tar.gz. GitHub
// redirects to a short-lived codeload URL; the token is not forwarded there.
func (o *Orchestrator) FetchSource(ctx context.Context, t Target, commit, file string) error {
	res, err := o.github(ctx, "/repos/"+t.Repository+"/tarball/"+commit, "application/vnd.github+json")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	out, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(res.Body, 1<<30+1))
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err == nil && n > 1<<30 {
		err = fmt.Errorf("source of %s exceeds 1 GiB", t.Key())
	}
	return err
}

// singleRoot returns the only directory inside dir (GitHub tarballs wrap the
// tree in owner-repo-sha/).
func singleRoot(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	if len(entries) != 1 || !entries[0].IsDir() {
		return "", fmt.Errorf("source archive does not contain a single top-level directory")
	}
	return filepath.Join(dir, entries[0].Name()), nil
}

// ─── Release run ──────────────────────────────────────────────────────────────

func (o *Orchestrator) run(parent context.Context, t Target, st *targetState) (SignedRelease, error) {
	// Waiting for a free builder counts too, so allow twice the build time.
	ctx, cancel := context.WithTimeout(parent, 2*o.cfg.BuildTimeout)
	defer cancel()
	started := time.Now()

	commit, err := o.ResolveCommit(ctx, t)
	if err != nil {
		return SignedRelease{}, err
	}
	if latest, ok := o.store.Latest(t); ok && latest.Parsed.Commit == commit {
		log.Printf("[build] %s: %s is already published", t.Key(), commit[:12])
		return latest, nil
	}

	sources := filepath.Join(o.cfg.DataDir, "sources")
	if err := os.MkdirAll(sources, 0o750); err != nil {
		return SignedRelease{}, err
	}
	// Multiple branches may build the same commit with different environments.
	// Keep each build's archive alive until its own builders have read it.
	workspace, err := os.MkdirTemp(sources, ".build-")
	if err != nil {
		return SignedRelease{}, err
	}
	defer os.RemoveAll(workspace)
	sourceFile := filepath.Join(workspace, commit+".tar.gz")
	if err := o.FetchSource(ctx, t, commit, sourceFile); err != nil {
		return SignedRelease{}, err
	}

	// Detect the framework from the source. Nothing in it is executed here.
	if err := Extract(sourceFile, filepath.Join(workspace, "src")); err != nil {
		return SignedRelease{}, fmt.Errorf("unpacking source: %w", err)
	}
	root, err := singleRoot(filepath.Join(workspace, "src"))
	if err != nil {
		return SignedRelease{}, err
	}
	// Fill in git submodules, then hand builders the complete tree.
	added, err := o.AddSubmodules(ctx, t.Repository, commit, root, 0)
	if err != nil {
		return SignedRelease{}, err
	}
	if added > 0 {
		combined := sourceFile + ".combined"
		if _, _, err := PackSource(filepath.Join(workspace, "src"), []string{filepath.Base(root)}, combined); err != nil {
			os.Remove(combined)
			return SignedRelease{}, err
		}
		if err := os.Rename(combined, sourceFile); err != nil {
			return SignedRelease{}, err
		}
		log.Printf("[build] %s: added %d submodule(s)", t.Key(), added)
	}
	fw := DetectFramework(root)
	if fw == nil {
		return SignedRelease{}, fmt.Errorf("no supported framework detected")
	}
	if t.Module != "" && fw.BuildKind() != "java" {
		return SignedRelease{}, fmt.Errorf("modules are supported for Maven and Gradle projects, not %s", fw.ID)
	}
	javaVersion := 0
	if fw.BuildKind() == "java" {
		javaVersion = DetectJavaVersion(root, o.cfg.JavaDefault)
	}
	os.RemoveAll(filepath.Join(workspace, "src"))

	// One job per platform, or a single platform-independent job.
	portable, native := fw.JobPlan()
	platforms := o.cfg.Platforms
	if portable {
		platforms = []string{PlatformAny}
	}
	base := JobSpec{
		Repository: t.Repository, Branch: t.Branch, Module: t.Module, Commit: commit, Framework: fw.ID, Kind: fw.BuildKind(),
		Native: native, JavaVersion: javaVersion, Env: o.cfg.buildEnvFor(t), TimeoutSeconds: int(o.cfg.BuildTimeout.Seconds()),
	}
	var jobs []*job
	for _, platform := range platforms {
		spec := base
		spec.Platform = platform
		jobs = append(jobs, o.dispatch.Enqueue(spec, sourceFile))
	}
	o.mu.Lock()
	st.jobs = jobs
	o.mu.Unlock()
	log.Printf("[build] %s: %s @ %s -> %d %s job(s) for %s", t.Key(), fw.ID, commit[:12], len(jobs), fw.BuildKind(), strings.Join(platforms, ", "))

	incoming := map[string]string{}
	defer func() {
		for _, file := range incoming {
			os.Remove(file)
		}
	}()
	artifacts := map[string]Artifact{}
	for _, j := range jobs {
		select {
		case outcome := <-j.outcome:
			if outcome.err != nil {
				for _, other := range jobs {
					o.dispatch.Cancel(other)
				}
				return SignedRelease{}, outcome.err
			}
			artifacts[j.spec.Platform] = outcome.artifact
			incoming[outcome.artifact.SHA256] = outcome.file
		case <-ctx.Done():
			var waiting []string
			for _, status := range o.dispatch.Status(jobs) {
				if status.State == "queued" {
					waiting = append(waiting, status.Kind+"/"+status.Platform)
				}
			}
			for _, other := range jobs {
				o.dispatch.Cancel(other)
			}
			if len(waiting) > 0 {
				return SignedRelease{}, fmt.Errorf("no builder took %s within %s", strings.Join(waiting, ", "), 2*o.cfg.BuildTimeout)
			}
			return SignedRelease{}, ctx.Err()
		}
	}

	manifest := NewManifest(t, commit, fw.ID, artifacts)
	if fw.BuildKind() == "java" {
		runtime := &RuntimeSpec{Kind: "java", Version: javaVersion, Packages: map[string]JavaPackage{}}
		for _, platform := range o.cfg.Platforms {
			vendor := o.cfg.JavaDistributions[platform]
			if vendor == "" {
				vendor = "temurin"
			}
			pkg, err := ResolveJava(ctx, vendor, javaVersion, platform, "jre")
			if err != nil {
				return SignedRelease{}, err
			}
			runtime.Packages[platform] = pkg
		}
		manifest.Runtime = runtime
	}
	release, err := SignManifest(manifest, o.cfg.SigningKey)
	if err != nil {
		return SignedRelease{}, err
	}
	if err := o.store.Add(release, incoming); err != nil {
		return SignedRelease{}, err
	}
	incoming = nil
	_, notified := o.releases.Publish(t, map[string]any{"release": release.ID, "commit": commit})
	keys := make([]string, 0, len(artifacts))
	for platform := range artifacts {
		keys = append(keys, platform)
	}
	slices.Sort(keys)
	log.Printf("[build] %s: published %s (%s, %s) -> %d replica(s)",
		t.Key(), release.ID[:12], strings.Join(keys, ", "), time.Since(started).Round(time.Second), notified)
	return release, nil
}
