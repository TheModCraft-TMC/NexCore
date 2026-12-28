package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A builder claims jobs from the master, builds them, and uploads the
// package. It holds no GitHub token and no signing key: dependency scripts
// running during a build can at most affect that build's result.

var builderKinds = []string{"node", "java", "go", "rust"}

type BuilderConfig struct {
	MasterURL         string
	Token             string
	Name              string
	Platform          string
	Kinds             []string
	DataDir           string
	Cache             bool
	CacheDir          string        // shared between builders when mounted from one volume
	Once              bool          // exit after one job (containers started by a scaler)
	IdleExit          time.Duration // exit after this long without a job (0: never)
	MavenVersion      string
	JavaDistributions map[string]string
}

func LoadBuilderConfig() (*BuilderConfig, error) {
	secrets := takeSecrets()
	builderToken := secrets["BUILDER_TOKEN"]
	var forbidden []string
	for _, name := range []string{"GITHUB_TOKEN", "RELEASE_SIGNING_KEY", "WEBHOOK_SECRET", "MASTER_TOKEN"} {
		if secrets[name] != "" {
			forbidden = append(forbidden, name)
		}
	}
	if len(forbidden) > 0 {
		return nil, fmt.Errorf("builders must not hold %s; they only need BUILDER_TOKEN", strings.Join(forbidden, ", "))
	}
	hostname, _ := os.Hostname()
	cfg := &BuilderConfig{
		MasterURL:    strings.TrimRight(os.Getenv("MASTER_URL"), "/"),
		Token:        builderToken,
		Name:         envOr("BUILDER_NAME", hostname),
		Platform:     PlatformID(),
		DataDir:      envOr("DATA_DIR", "/var/lib/nexcore-builder"),
		Cache:        os.Getenv("BUILDER_CACHE") != "false",
		Once:         os.Getenv("BUILDER_ONCE") == "true",
		MavenVersion: envOr("MAVEN_VERSION", "3.9.16"),
	}
	cfg.CacheDir = envOr("BUILDER_CACHE_DIR", filepath.Join(cfg.DataDir, "cache"))
	idleDefault := 0
	if cfg.Once {
		idleDefault = 120 // a one-job builder that never gets a job should not linger
	}
	idle, err := strconv.Atoi(envOr("BUILDER_IDLE_EXIT_SECONDS", strconv.Itoa(idleDefault)))
	if err != nil || idle < 0 {
		return nil, fmt.Errorf("BUILDER_IDLE_EXIT_SECONDS must be a non-negative integer")
	}
	cfg.IdleExit = time.Duration(idle) * time.Second
	if u, err := url.Parse(cfg.MasterURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("MASTER_URL must be an http(s) URL")
	}
	if cfg.Token == "" {
		return nil, fmt.Errorf("BUILDER_TOKEN is required")
	}
	for _, kind := range strings.FieldsFunc(os.Getenv("BUILDER_KINDS"), func(r rune) bool { return r == ',' || r == ' ' }) {
		if !slices.Contains(builderKinds, kind) {
			return nil, fmt.Errorf("BUILDER_KINDS: unknown kind %q (node, java, go, rust)", kind)
		}
		cfg.Kinds = append(cfg.Kinds, kind)
	}
	if len(cfg.Kinds) == 0 {
		return nil, fmt.Errorf("BUILDER_KINDS is required (set by the builder image)")
	}
	if cfg.JavaDistributions, err = ParseJavaDistributions(envOr("JAVA_DISTRIBUTIONS", "linux-x64=temurin,linux-arm64=zulu")); err != nil {
		return nil, err
	}
	return cfg, nil
}

type BuildAgent struct {
	cfg    *BuilderConfig
	client *http.Client
}

func NewBuildAgent(cfg *BuilderConfig) *BuildAgent {
	return &BuildAgent{cfg: cfg, client: &http.Client{}}
}

func (a *BuildAgent) post(ctx context.Context, path, token, contentType string, body io.Reader, header map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.MasterURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", contentType)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	return a.client.Do(req)
}

// Run claims and builds jobs until ctx ends.
func (a *BuildAgent) Run(ctx context.Context) error {
	log.Printf("[builder] %s (%s) building %s for %s", a.cfg.Name, a.cfg.Platform, strings.Join(a.cfg.Kinds, ", "), a.cfg.MasterURL)
	backoff := time.Second
	lastActive := time.Now()
	for ctx.Err() == nil {
		if a.cfg.IdleExit > 0 && time.Since(lastActive) > a.cfg.IdleExit {
			log.Printf("[builder] no job for %s; exiting", a.cfg.IdleExit)
			return nil
		}
		wait := 25
		if a.cfg.IdleExit > 0 && a.cfg.IdleExit < 50*time.Second {
			wait = max(1, int(a.cfg.IdleExit.Seconds()/2))
		}
		claim, _ := json.Marshal(BuilderInfo{Name: a.cfg.Name, Platform: a.cfg.Platform, Kinds: a.cfg.Kinds, WaitSeconds: wait})
		res, err := a.post(ctx, "/builders/claim", a.cfg.Token, "application/json", bytes.NewReader(claim), nil)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			log.Printf("[builder] %v; retrying in %s", err, backoff)
			time.Sleep(backoff)
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		switch res.StatusCode {
		case http.StatusNoContent:
			res.Body.Close()
			backoff = time.Second
		case http.StatusOK:
			var spec JobSpec
			err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&spec)
			res.Body.Close()
			backoff = time.Second
			if err == nil {
				a.runJob(ctx, spec)
				lastActive = time.Now()
				if a.cfg.Once {
					return nil
				}
			}
		case http.StatusUnauthorized:
			res.Body.Close()
			return fmt.Errorf("master rejected BUILDER_TOKEN")
		default:
			res.Body.Close()
			log.Printf("[builder] master returned HTTP %d; retrying in %s", res.StatusCode, backoff)
			time.Sleep(backoff)
			backoff = min(backoff*2, 30*time.Second)
		}
	}
	return nil
}

// ringLog keeps the last lines of build output for failure reports.
type ringLog struct {
	mu    sync.Mutex
	lines []string
}

func (r *ringLog) add(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
	if len(r.lines) > 80 {
		r.lines = r.lines[len(r.lines)-80:]
	}
}

func (r *ringLog) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, "\n")
}

func (a *BuildAgent) runJob(parent context.Context, spec JobSpec) {
	logs := &ringLog{}
	started := time.Now()
	log.Printf("[builder] job %s: %s %s %s for %s", spec.ID, spec.Framework, spec.target().Key(), short(spec.Commit), spec.Platform)
	work := filepath.Join(a.cfg.DataDir, "jobs", spec.ID)
	defer os.RemoveAll(work)

	report := func(err error) {
		body, _ := json.Marshal(map[string]string{"error": err.Error(), "log": logs.String()})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if res, postErr := a.post(ctx, "/builders/jobs/"+spec.ID+"/fail", spec.Token, "application/json", bytes.NewReader(body), nil); postErr == nil {
			res.Body.Close()
		}
		log.Printf("[builder] job %s failed: %v", spec.ID, err)
	}

	ctx, cancel := context.WithTimeout(parent, time.Duration(max(spec.TimeoutSeconds, 60))*time.Second)
	defer cancel()
	root, err := a.fetchSource(ctx, spec, work)
	if err != nil {
		report(err)
		return
	}
	job := &jobRunner{agent: a, spec: spec, root: root, work: work, logs: logs}
	outRoot, paths, nodeModules, err := job.build(ctx)
	if err != nil {
		report(err)
		return
	}
	archive := filepath.Join(work, "package.tar.gz")
	if _, _, err := PackPaths(outRoot, paths, archive); err != nil {
		report(err)
		return
	}
	file, err := os.Open(archive)
	if err != nil {
		report(err)
		return
	}
	defer file.Close()
	header := map[string]string{}
	if nodeModules != "" {
		header["X-Nexcore-Node-Modules"] = nodeModules
	}
	if spec.Module != "" {
		header["X-Nexcore-Module"] = spec.Module
	}
	res, err := a.post(ctx, "/builders/jobs/"+spec.ID+"/result", spec.Token, "application/gzip", file, header)
	if err != nil {
		log.Printf("[builder] job %s: uploading result: %v", spec.ID, err)
		return
	}
	res.Body.Close()
	log.Printf("[builder] job %s: done in %s (HTTP %d)", spec.ID, time.Since(started).Round(time.Second), res.StatusCode)
}

func (a *BuildAgent) fetchSource(ctx context.Context, spec JobSpec, work string) (string, error) {
	if err := os.MkdirAll(work, 0o750); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.MasterURL+"/builders/jobs/"+spec.ID+"/source", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+spec.Token)
	res, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("master returned HTTP %d for the source", res.StatusCode)
	}
	archive := filepath.Join(work, "source.tar.gz")
	out, err := os.Create(archive)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, io.LimitReader(res.Body, 1<<30))
	out.Close()
	if err != nil {
		return "", err
	}
	if err := Extract(archive, filepath.Join(work, "src")); err != nil {
		return "", fmt.Errorf("unpacking source: %w", err)
	}
	os.Remove(archive)
	return singleRoot(filepath.Join(work, "src"))
}

// ─── Pipelines ────────────────────────────────────────────────────────────────

type jobRunner struct {
	agent *BuildAgent
	spec  JobSpec
	root  string
	work  string
	logs  *ringLog
}

func (j *jobRunner) cache(name string) string {
	if !j.agent.cfg.Cache {
		return filepath.Join(j.work, "cache", name)
	}
	dir := j.agent.cfg.CacheDir
	if dir == "" {
		dir = filepath.Join(j.agent.cfg.DataDir, "cache")
	}
	// Toolchains (GOPATH, CARGO_HOME, ...) require absolute paths.
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return filepath.Join(dir, name)
}

// env is everything build code sees: no NexCore secret is in it.
func (j *jobRunner) env(extra ...string) []string {
	home := filepath.Join(j.work, "home")
	os.MkdirAll(home, 0o750)
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "LANG=C.UTF-8", "CI=1",
		"NEXT_TELEMETRY_DISABLED=1", "ASTRO_TELEMETRY_DISABLED=1", "NUXT_TELEMETRY_DISABLED=1",
		"NEXCORE_COMMIT=" + j.spec.Commit,
	}
	for _, name := range []string{"RUSTUP_HOME", "GOROOT", "TMPDIR"} {
		if value := os.Getenv(name); value != "" {
			env = append(env, name+"="+value)
		}
	}
	// HOME is per job; keep finding toolchains installed under the real home.
	if os.Getenv("RUSTUP_HOME") == "" {
		if home, err := os.UserHomeDir(); err == nil && exists(filepath.Join(home, ".rustup")) {
			env = append(env, "RUSTUP_HOME="+filepath.Join(home, ".rustup"))
		}
	}
	env = append(env, j.spec.Env...)
	return append(env, extra...)
}

func (j *jobRunner) run(ctx context.Context, dir string, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, env, 10*time.Second
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	done := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, 64*1024), 1<<20)
		for scanner.Scan() {
			j.logs.add(scanner.Text())
			log.Printf("[%s] %s", j.spec.ID, scanner.Text())
		}
		io.Copy(io.Discard, pr)
		close(done)
	}()
	log.Printf("[%s] $ %s %s", j.spec.ID, name, strings.Join(args, " "))
	err := cmd.Run()
	pw.Close()
	<-done
	if err != nil {
		return fmt.Errorf("%s %s: %w", filepath.Base(name), strings.Join(args, " "), err)
	}
	return nil
}

// build returns the directory to pack, the paths in it, and (for packages
// that run on Node) the Node module ABI.
func (j *jobRunner) build(ctx context.Context) (string, []string, string, error) {
	fw := FrameworkByID(j.spec.Framework)
	if fw == nil || fw.BuildKind() != j.spec.Kind || !slices.Contains(j.agent.cfg.Kinds, j.spec.Kind) {
		return "", nil, "", fmt.Errorf("this builder cannot build %s (%s)", j.spec.Framework, j.spec.Kind)
	}
	if j.spec.Native && j.spec.Platform != PlatformAny && j.spec.Platform != j.agent.cfg.Platform {
		return "", nil, "", fmt.Errorf("job for %s sent to a %s builder", j.spec.Platform, j.agent.cfg.Platform)
	}
	switch j.spec.Kind {
	case "node":
		return j.buildNode(ctx, fw)
	case "java":
		return j.buildJava(ctx, fw)
	case "go":
		return j.buildGo(ctx)
	case "rust":
		return j.buildRust(ctx)
	}
	return "", nil, "", fmt.Errorf("unknown kind %s", j.spec.Kind)
}

// buildNode installs and builds with Bun, which runs dependency lifecycle
// scripts only for packages in trustedDependencies.
func (j *jobRunner) buildNode(ctx context.Context, fw *Framework) (string, []string, string, error) {
	env := j.env("BUN_INSTALL_CACHE_DIR=" + j.cache("bun"))
	locked := func() bool {
		return exists(filepath.Join(j.root, "bun.lock")) || exists(filepath.Join(j.root, "bun.lockb"))
	}
	install := []string{"install"}
	if locked() {
		install = append(install, "--frozen-lockfile")
	}
	if err := j.run(ctx, j.root, env, "bun", install...); err != nil {
		return "", nil, "", err
	}
	if err := j.run(ctx, j.root, append(env, "NODE_ENV=production"), "bun", "run", "build"); err != nil {
		return "", nil, "", err
	}
	plan := fw.Plan(j.root)
	if plan.Deps { // ship production dependencies only
		if err := os.RemoveAll(filepath.Join(j.root, "node_modules")); err != nil {
			return "", nil, "", err
		}
		prod := []string{"install", "--production"}
		if locked() {
			prod = append(prod, "--frozen-lockfile")
		}
		if err := j.run(ctx, j.root, env, "bun", prod...); err != nil {
			return "", nil, "", err
		}
	}
	paths, missing := ResolvePlan(j.root, plan)
	if missing != "" {
		return "", nil, "", fmt.Errorf("%s build produced no %s", fw.ID, missing)
	}
	nodeModules := ""
	if j.spec.Platform != PlatformAny {
		out, err := exec.CommandContext(ctx, "node", "-p", "process.versions.modules").Output()
		if err != nil {
			return "", nil, "", fmt.Errorf("node is required to record the module ABI: %w", err)
		}
		nodeModules = strings.TrimSpace(string(out))
	}
	return j.root, paths, nodeModules, nil
}

// buildJava builds the boot jar with a verified JDK of the requested version.
func (j *jobRunner) buildJava(ctx context.Context, fw *Framework) (string, []string, string, error) {
	version := j.spec.JavaVersion
	if version == 0 {
		version = DetectJavaVersion(j.root, 21)
	}
	vendor := j.agent.cfg.JavaDistributions[j.agent.cfg.Platform]
	if vendor == "" {
		vendor = "temurin"
	}
	jdkPackage, err := ResolveJava(ctx, vendor, version, j.agent.cfg.Platform, "jdk")
	if err != nil {
		return "", nil, "", err
	}
	jdk, err := EnsureJava(ctx, j.cache("runtimes"), jdkPackage)
	if err != nil {
		return "", nil, "", err
	}
	j.logs.add(fmt.Sprintf("Java %d (%s %s)", version, vendor, jdkPackage.Name))
	env := []string{}
	for _, entry := range j.env("JAVA_HOME="+jdk, "GRADLE_USER_HOME="+j.cache("gradle")) {
		if strings.HasPrefix(entry, "PATH=") {
			entry = "PATH=" + filepath.Join(jdk, "bin") + string(os.PathListSeparator) + strings.TrimPrefix(entry, "PATH=")
		}
		env = append(env, entry)
	}
	dir := "target"
	switch fw.ID {
	case "spring-maven":
		// File locks keep a Maven repository shared by parallel builders consistent.
		args := []string{"-B", "-ntp", "-Dmaven.repo.local=" + j.cache("m2"),
			"-Daether.syncContext.named.factory=file-lock", "-Daether.syncContext.named.nameMapper=file-gav",
			"clean", "package", "-DskipTests"}
		if j.spec.Module != "" {
			args = append(args, "-pl", j.spec.Module, "-am") // the module and what it depends on
		}
		if exists(filepath.Join(j.root, "mvnw")) {
			err = j.run(ctx, j.root, env, "sh", append([]string{"./mvnw"}, args...)...)
		} else {
			maven, mavenErr := EnsureMaven(ctx, j.cache("runtimes"), j.agent.cfg.MavenVersion)
			if mavenErr != nil {
				return "", nil, "", mavenErr
			}
			err = j.run(ctx, j.root, env, filepath.Join(maven, "bin", "mvn"), args...)
		}
	case "spring-gradle":
		dir = "build/libs"
		task := "bootJar"
		if j.spec.Module != "" {
			task = ":" + strings.ReplaceAll(j.spec.Module, "/", ":") + ":bootJar"
		}
		if !exists(filepath.Join(j.root, "gradlew")) {
			return "", nil, "", fmt.Errorf("Gradle projects must commit the Gradle wrapper (gradlew)")
		}
		err = j.run(ctx, j.root, env, "sh", "./gradlew", "clean", task, "-x", "test", "--no-daemon")
	default:
		err = fmt.Errorf("no Java build for %s", fw.ID)
	}
	if err != nil {
		return "", nil, "", err
	}
	// Packages are relative to the module, so replicas find the jar in the same
	// place as for a single-module project.
	root := filepath.Join(j.root, j.spec.Module)
	jar, err := FindBootJar(root, dir)
	if err != nil {
		return "", nil, "", err
	}
	return root, []string{jar}, "", nil
}

// assetDirs are shipped next to compiled binaries when present.
var assetDirs = []string{"public", "static", "templates", "web", "assets"}

// packageBinary puts the binary at out/app plus any asset directories.
func (j *jobRunner) packageBinary(binary string) (string, []string, string, error) {
	out := filepath.Join(j.work, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		return "", nil, "", err
	}
	if err := os.Rename(binary, filepath.Join(out, "app")); err != nil {
		if err := copyFile(binary, filepath.Join(out, "app")); err != nil {
			return "", nil, "", err
		}
	}
	if err := os.Chmod(filepath.Join(out, "app"), 0o755); err != nil {
		return "", nil, "", err
	}
	paths := []string{"app"}
	for _, dir := range assetDirs {
		if info, err := os.Stat(filepath.Join(j.root, dir)); err == nil && info.IsDir() {
			if err := copyTree(filepath.Join(j.root, dir), filepath.Join(out, dir)); err != nil {
				return "", nil, "", err
			}
			paths = append(paths, dir)
		}
	}
	return out, paths, "", nil
}

var goPackageMain = regexp.MustCompile(`(?m)^package main\b`)

// goMainPackage finds the command to build: the module root, or the only
// directory under cmd/.
func goMainPackage(root string) (string, error) {
	files, _ := filepath.Glob(filepath.Join(root, "*.go"))
	for _, f := range files {
		if raw, err := os.ReadFile(f); err == nil && !strings.HasSuffix(f, "_test.go") && goPackageMain.Match(raw) {
			return ".", nil
		}
	}
	dirs, _ := filepath.Glob(filepath.Join(root, "cmd", "*"))
	var cmds []string
	for _, d := range dirs {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			cmds = append(cmds, "./cmd/"+filepath.Base(d))
		}
	}
	if len(cmds) == 1 {
		return cmds[0], nil
	}
	return "", fmt.Errorf("no main package: put it at the module root or in exactly one cmd/<name> directory (found %v)", cmds)
}

// buildGo cross-compiles a static binary for the job's platform.
func (j *jobRunner) buildGo(ctx context.Context) (string, []string, string, error) {
	goos, goarch, err := ParsePlatform(j.spec.Platform)
	if err != nil {
		return "", nil, "", err
	}
	pkg, err := goMainPackage(j.root)
	if err != nil {
		return "", nil, "", err
	}
	binary := filepath.Join(j.work, "app-build")
	env := j.env("CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch, "GOTOOLCHAIN=auto", "GOFLAGS=-trimpath",
		"GOMODCACHE="+j.cache("gomod"), "GOCACHE="+j.cache("gobuild"), "GOPATH="+j.cache("gopath"))
	if err := j.run(ctx, j.root, env, "go", "build", "-ldflags=-s -w", "-o", binary, pkg); err != nil {
		return "", nil, "", err
	}
	return j.packageBinary(binary)
}

var (
	tomlSection = regexp.MustCompile(`^\s*\[\[?([^\]]+)\]\]?\s*$`)
	tomlName    = regexp.MustCompile(`^\s*name\s*=\s*"([A-Za-z0-9_-]+)"`)
)

// cargoBinary returns the binary a Cargo.toml builds: its only [[bin]], or
// the package name.
func cargoBinary(root string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(root, "Cargo.toml"))
	if err != nil {
		return "", err
	}
	section, pkgName := "", ""
	var bins []string
	for _, line := range strings.Split(string(raw), "\n") {
		if m := tomlSection.FindStringSubmatch(line); m != nil {
			section = strings.TrimSpace(m[1])
			continue
		}
		if m := tomlName.FindStringSubmatch(line); m != nil {
			switch section {
			case "package":
				pkgName = m[1]
			case "bin":
				bins = append(bins, m[1])
			}
		}
	}
	switch {
	case len(bins) == 1:
		return bins[0], nil
	case len(bins) > 1:
		return "", fmt.Errorf("Cargo.toml defines %d binaries %v; keep one", len(bins), bins)
	case pkgName != "":
		return pkgName, nil
	}
	return "", fmt.Errorf("Cargo.toml has no [package] name (workspaces are not supported)")
}

// buildRust builds the release binary on a builder of the job's platform.
func (j *jobRunner) buildRust(ctx context.Context) (string, []string, string, error) {
	name, err := cargoBinary(j.root)
	if err != nil {
		return "", nil, "", err
	}
	target := filepath.Join(j.work, "target")
	args := []string{"build", "--release", "--bin", name}
	if exists(filepath.Join(j.root, "Cargo.lock")) {
		args = append(args, "--locked")
	}
	env := j.env("CARGO_TARGET_DIR="+target, "CARGO_HOME="+j.cache("cargo"), "CARGO_TERM_COLOR=never")
	if err := j.run(ctx, j.root, env, "cargo", args...); err != nil {
		return "", nil, "", err
	}
	return j.packageBinary(filepath.Join(target, "release", name))
}
