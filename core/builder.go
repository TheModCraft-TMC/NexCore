package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// BuildStatus is reported on /health.
type BuildStatus struct {
	State     string `json:"state"` // idle, queued, building, failed
	Commit    string `json:"commit,omitempty"`
	Release   string `json:"release,omitempty"`
	Error     string `json:"error,omitempty"`
	UpdatedAt string `json:"updatedAt"`
}

type targetState struct {
	queued, running, pending bool
	status                   BuildStatus
}

// Builder runs up to cfg.Concurrency builds at once. Builds of different
// targets run in parallel; for one target at most one build runs, and any
// pushes that arrive meanwhile collapse into a single follow-up build.
type Builder struct {
	cfg      *Config
	store    *Store
	releases *Hub
	jobs     chan Target

	nodeModules string

	mu     sync.Mutex
	states map[string]*targetState
}

func NewBuilder(cfg *Config, store *Store, releases *Hub) (*Builder, error) {
	b := &Builder{
		cfg:      cfg,
		store:    store,
		releases: releases,
		jobs:     make(chan Target, len(cfg.Targets)+1),
		states:   map[string]*targetState{},
	}
	for key := range cfg.Targets {
		b.states[key] = &targetState{status: BuildStatus{State: "idle", UpdatedAt: now()}}
	}
	// The package records Node's module ABI so a replica on a different Node
	// major refuses packages whose native addons would not load.
	out, err := exec.Command("node", "-p", "process.versions.modules").Output()
	if err != nil {
		return nil, fmt.Errorf("node is required on the master to record the module ABI: %w", err)
	}
	b.nodeModules = strings.TrimSpace(string(out))
	if _, err := exec.LookPath("bun"); err != nil {
		return nil, fmt.Errorf("bun is required on the master: %w", err)
	}
	return b, nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

func (b *Builder) Start(ctx context.Context) {
	for i := 0; i < b.cfg.Concurrency; i++ {
		go b.worker(ctx)
	}
	// Publish a first release for targets that have none yet.
	for _, t := range b.cfg.Targets {
		if _, ok := b.store.Latest(t); !ok {
			b.Request(t, "startup")
		}
	}
}

func (b *Builder) Status() map[string]BuildStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]BuildStatus{}
	for key, st := range b.states {
		out[key] = st.status
	}
	return out
}

// Request schedules a build of t. It reports false when t is not a target.
func (b *Builder) Request(t Target, reason string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.states[t.Key()]
	if !ok {
		return false
	}
	if st.queued || st.running {
		st.pending = true
		log.Printf("[build] %s: build already %s, queued follow-up (%s)", t.Key(), map[bool]string{true: "running", false: "queued"}[st.running], reason)
		return true
	}
	st.queued = true
	st.status = BuildStatus{State: "queued", UpdatedAt: now()}
	b.jobs <- t // capacity covers one queued entry per target
	log.Printf("[build] %s: queued (%s)", t.Key(), reason)
	return true
}

func (b *Builder) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case t := <-b.jobs:
			b.mu.Lock()
			st := b.states[t.Key()]
			st.queued, st.running = false, true
			st.status = BuildStatus{State: "building", UpdatedAt: now()}
			b.mu.Unlock()

			release, err := b.build(ctx, t)

			b.mu.Lock()
			st.running = false
			if err != nil {
				st.status = BuildStatus{State: "failed", Error: err.Error(), UpdatedAt: now()}
				log.Printf("[build] %s: FAILED: %v", t.Key(), err)
			} else {
				st.status = BuildStatus{State: "idle", Commit: release.Parsed.Commit, Release: release.ID, UpdatedAt: now()}
			}
			if st.pending {
				st.pending, st.queued = false, true
				st.status.State = "queued"
				b.jobs <- t
			}
			b.mu.Unlock()
		}
	}
}

// ─── Pipeline ─────────────────────────────────────────────────────────────────

func (b *Builder) workspace(t Target) string {
	safe := strings.NewReplacer("/", "__", ".", "_").Replace(t.Repository + "@" + t.Branch)
	return filepath.Join(b.cfg.DataDir, "work", safe)
}

// buildEnv is the whole environment application code sees during install and
// build: no NexCore secret is in it.
func (b *Builder) buildEnv(home string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"LANG=C.UTF-8",
		"CI=1",
		"BUN_INSTALL_CACHE_DIR=" + filepath.Join(b.cfg.DataDir, "bun-cache"),
		"NEXT_TELEMETRY_DISABLED=1",
		"ASTRO_TELEMETRY_DISABLED=1",
		"NUXT_TELEMETRY_DISABLED=1",
	}
	return append(env, b.cfg.BuildEnv...)
}

func (b *Builder) gitEnv() []string {
	auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + b.cfg.GitHubToken))
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.TempDir(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		// Passed through git's environment config so the token never appears
		// in argv (/proc/<pid>/cmdline).
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.https://github.com/.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + auth,
	}
}

func (b *Builder) run(ctx context.Context, t Target, dir string, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = 10 * time.Second
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	done := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		for scanner.Scan() {
			log.Printf("[%s] %s", t.Key(), scanner.Text())
		}
		io.Copy(io.Discard, pr)
		close(done)
	}()
	log.Printf("[%s] $ %s %s", t.Key(), name, strings.Join(args, " "))
	err := cmd.Run()
	pw.Close()
	<-done
	if err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

func (b *Builder) output(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func (b *Builder) build(parent context.Context, t Target) (SignedRelease, error) {
	ctx, cancel := context.WithTimeout(parent, b.cfg.BuildTimeout)
	defer cancel()
	started := time.Now()

	base := b.workspace(t)
	src := filepath.Join(base, "src")
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(home, 0o750); err != nil {
		return SignedRelease{}, err
	}
	git := b.gitEnv()
	url := "https://github.com/" + t.Repository + ".git"

	// 1. Fetch exactly the branch head. git clean -ffdx wipes node_modules and
	//    build output, so every build starts from the committed tree.
	if !exists(filepath.Join(src, ".git")) {
		os.RemoveAll(src)
		if err := b.run(ctx, t, base, git, "git", "clone", "--depth", "1", "--branch", t.Branch, "--single-branch", "--", url, src); err != nil {
			return SignedRelease{}, err
		}
	} else {
		for _, args := range [][]string{
			{"remote", "set-url", "origin", url},
			{"fetch", "--depth", "1", "--prune", "origin", "+refs/heads/" + t.Branch + ":refs/remotes/origin/" + t.Branch},
			{"reset", "--hard", "origin/" + t.Branch},
			{"clean", "-ffdx"},
		} {
			if err := b.run(ctx, t, src, git, "git", args...); err != nil {
				return SignedRelease{}, err
			}
		}
	}
	commit, err := b.output(ctx, src, git, "git", "rev-parse", "HEAD")
	if err != nil {
		return SignedRelease{}, fmt.Errorf("reading commit: %w", err)
	}
	if latest, ok := b.store.Latest(t); ok && latest.Parsed.Commit == commit {
		log.Printf("[build] %s: %s is already published, skipping", t.Key(), commit[:12])
		return latest, nil
	}

	fw := DetectFramework(src)
	if fw == nil {
		return SignedRelease{}, fmt.Errorf("no supported framework detected")
	}
	log.Printf("[build] %s: %s @ %s", t.Key(), fw.ID, commit[:12])

	// 2. Build: Bun for JavaScript frameworks, a pinned JDK for Java ones.
	var paths []string
	var runtime *RuntimeSpec
	platform, nodeModules := PlatformID(), b.nodeModules
	if fw.Java {
		paths, runtime, err = b.buildJava(ctx, t, src, home, fw)
		platform, nodeModules = PlatformJVM, ""
	} else {
		paths, err = b.buildNode(ctx, t, src, home, fw)
	}
	if err != nil {
		return SignedRelease{}, err
	}

	// 4. Pack, sign, store, announce.
	incoming := b.store.IncomingPath()
	sha, size, err := PackPaths(src, paths, incoming)
	if err != nil {
		os.Remove(incoming)
		return SignedRelease{}, err
	}
	manifest := NewManifest(t, commit, fw.ID, nodeModules, sha, size)
	manifest.Platform, manifest.Runtime = platform, runtime
	release, err := SignManifest(manifest, b.cfg.SigningKey)
	if err != nil {
		os.Remove(incoming)
		return SignedRelease{}, err
	}
	if err := b.store.Add(release, incoming); err != nil {
		os.Remove(incoming)
		return SignedRelease{}, err
	}
	_, notified := b.releases.Publish(t, map[string]any{"release": release.ID, "commit": commit})
	log.Printf("[build] %s: published %s (%s, %.1f MB, %s) -> %d replica(s)",
		t.Key(), release.ID[:12], strings.Join(paths, " "), float64(size)/1e6, time.Since(started).Round(time.Second), notified)
	return release, nil
}

// buildNode installs and builds with Bun. Bun does not run dependency
// lifecycle scripts unless the project lists them in trustedDependencies.
func (b *Builder) buildNode(ctx context.Context, t Target, src, home string, fw *Framework) ([]string, error) {
	env := b.buildEnv(home)
	frozen := exists(filepath.Join(src, "bun.lock")) || exists(filepath.Join(src, "bun.lockb"))
	install := []string{"install"}
	if frozen {
		install = append(install, "--frozen-lockfile")
	}
	if err := b.run(ctx, t, src, env, "bun", install...); err != nil {
		return nil, err
	}
	if err := b.run(ctx, t, src, append(env, "NODE_ENV=production"), "bun", "run", "build"); err != nil {
		return nil, err
	}
	// Ship production node_modules only when the server imports packages.
	plan := fw.Plan(src)
	if plan.Deps {
		if err := os.RemoveAll(filepath.Join(src, "node_modules")); err != nil {
			return nil, err
		}
		prod := []string{"install", "--production"}
		if exists(filepath.Join(src, "bun.lock")) || exists(filepath.Join(src, "bun.lockb")) {
			prod = append(prod, "--frozen-lockfile")
		}
		if err := b.run(ctx, t, src, env, "bun", prod...); err != nil {
			return nil, err
		}
	}
	paths, missing := ResolvePlan(src, plan)
	if missing != "" {
		return nil, fmt.Errorf("%s build produced no %s", fw.ID, missing)
	}
	return paths, nil
}

// buildJava builds the boot jar with a verified JDK of the project's Java
// version and pins a JRE for every replica platform in JAVA_DISTRIBUTIONS.
func (b *Builder) buildJava(ctx context.Context, t Target, src, home string, fw *Framework) ([]string, *RuntimeSpec, error) {
	version := DetectJavaVersion(src, b.cfg.JavaDefault)
	cache := filepath.Join(b.cfg.DataDir, "runtimes")
	vendor := b.cfg.JavaDistributions[PlatformID()]
	if vendor == "" {
		vendor = "temurin"
	}
	jdkPackage, err := ResolveJava(ctx, vendor, version, PlatformID(), "jdk")
	if err != nil {
		return nil, nil, err
	}
	jdk, err := EnsureJava(ctx, cache, jdkPackage)
	if err != nil {
		return nil, nil, err
	}
	log.Printf("[build] %s: Java %d (%s %s)", t.Key(), version, vendor, jdkPackage.Name)

	env := []string{}
	for _, entry := range b.buildEnv(home) {
		if strings.HasPrefix(entry, "PATH=") {
			entry = "PATH=" + filepath.Join(jdk, "bin") + string(os.PathListSeparator) + strings.TrimPrefix(entry, "PATH=")
		}
		env = append(env, entry)
	}
	env = append(env, "JAVA_HOME="+jdk, "GRADLE_USER_HOME="+filepath.Join(b.cfg.DataDir, "gradle"))

	switch fw.ID {
	case "spring-maven":
		args := []string{"-B", "-ntp", "-Dmaven.repo.local=" + filepath.Join(b.cfg.DataDir, "m2"), "clean", "package", "-DskipTests"}
		if exists(filepath.Join(src, "mvnw")) {
			err = b.run(ctx, t, src, env, "sh", append([]string{"./mvnw"}, args...)...)
		} else {
			maven, mavenErr := EnsureMaven(ctx, cache, b.cfg.MavenVersion)
			if mavenErr != nil {
				return nil, nil, mavenErr
			}
			err = b.run(ctx, t, src, env, filepath.Join(maven, "bin", "mvn"), args...)
		}
	case "spring-gradle":
		if !exists(filepath.Join(src, "gradlew")) {
			return nil, nil, fmt.Errorf("Gradle projects must commit the Gradle wrapper (gradlew)")
		}
		err = b.run(ctx, t, src, env, "sh", "./gradlew", "clean", "bootJar", "-x", "test", "--no-daemon")
	default:
		err = fmt.Errorf("no Java build for %s", fw.ID)
	}
	if err != nil {
		return nil, nil, err
	}

	dir := map[string]string{"spring-maven": "target", "spring-gradle": "build/libs"}[fw.ID]
	jar, err := FindBootJar(src, dir)
	if err != nil {
		return nil, nil, err
	}

	runtime := &RuntimeSpec{Kind: "java", Version: version, Packages: map[string]JavaPackage{}}
	for platform, vendor := range b.cfg.JavaDistributions {
		pkg, err := ResolveJava(ctx, vendor, version, platform, "jre")
		if err != nil {
			return nil, nil, err
		}
		runtime.Packages[platform] = pkg
	}
	return []string{jar}, runtime, nil
}
