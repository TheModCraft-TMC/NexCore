package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type ReplicaConfig struct {
	MasterURL  string
	Token      string
	PublicKey  ed25519.PublicKey
	Target     Target
	Port       int    // SSR servers alternate between Port and Port+1
	DataDir    string // releases/<id>/{app,www}, state.json
	PresetsDir string // presets/<id>/nginx.conf
	NginxDir   string // base.conf, ssr_cache.lua
	OpenResty  string
	ConfDir    string

	HealthPath   string        // optional HTTP readiness path (2xx), else TCP
	ReadyTimeout time.Duration // how long a new release may take to become ready
	JavaOpts     []string      // JVM options for Java releases
}

// masterOnly secrets must never reach a replica.
var masterOnly = []string{"GITHUB_TOKEN", "WEBHOOK_SECRET", "RELEASE_SIGNING_KEY", "BUILDER_TOKEN"}

func ParsePublicKey(value string) (ed25519.PublicKey, error) {
	text := strings.TrimSpace(strings.ReplaceAll(value, `\n`, "\n"))
	var der []byte
	if block, _ := pem.Decode([]byte(text)); block != nil {
		der = block.Bytes
	} else if decoded, err := base64.StdEncoding.DecodeString(text); err == nil {
		der = decoded
	} else {
		return nil, fmt.Errorf("RELEASE_PUBLIC_KEY is neither PEM nor base64 DER")
	}
	key, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("RELEASE_PUBLIC_KEY: %w", err)
	}
	public, ok := key.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("RELEASE_PUBLIC_KEY must be an Ed25519 key")
	}
	return public, nil
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func LoadReplicaConfig() (*ReplicaConfig, error) {
	secrets := takeSecrets()
	var forbidden []string
	for _, name := range masterOnly {
		if secrets[name] != "" || os.Getenv(name) != "" {
			forbidden = append(forbidden, name)
		}
		os.Unsetenv(name)
	}
	if len(forbidden) > 0 {
		return nil, fmt.Errorf("replicas must not hold %s; replicas only need MASTER_TOKEN and RELEASE_PUBLIC_KEY", strings.Join(forbidden, ", "))
	}

	cfg := &ReplicaConfig{
		MasterURL:  strings.TrimRight(os.Getenv("MASTER_URL"), "/"),
		Token:      secrets["MASTER_TOKEN"],
		DataDir:    envOr("DATA_DIR", "/var/lib/nexcore-replica"),
		PresetsDir: envOr("PRESETS_DIR", "/app/presets"),
		NginxDir:   envOr("NGINX_TEMPLATES", "/app/nginx"),
		OpenResty:  envOr("OPENRESTY_BIN", "/usr/local/openresty/bin/openresty"),
		ConfDir:    envOr("OPENRESTY_CONF_DIR", "/usr/local/openresty/nginx/conf"),
	}
	if cfg.MasterURL == "" {
		return nil, fmt.Errorf("MASTER_URL is required")
	}
	if u, err := url.Parse(cfg.MasterURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("MASTER_URL must be an http(s) URL")
	}
	if cfg.Token == "" {
		return nil, fmt.Errorf("MASTER_TOKEN is required")
	}
	var err error
	if cfg.PublicKey, err = ParsePublicKey(os.Getenv("RELEASE_PUBLIC_KEY")); err != nil {
		return nil, fmt.Errorf("RELEASE_PUBLIC_KEY is required (the master prints it on startup): %w", err)
	}
	repository := NormalizeRepository(envOr("GITHUB_REPOSITORY", os.Getenv("GITHUB_URL")))
	branch := envOr("GITHUB_BRANCH", "main")
	if repository == "" || !ValidBranch(branch) {
		return nil, fmt.Errorf("GITHUB_REPOSITORY (owner/repo) and GITHUB_BRANCH are required")
	}
	module := os.Getenv("GITHUB_MODULE")
	if module != "" && !ValidModule(module) {
		return nil, fmt.Errorf("GITHUB_MODULE must be a module directory like my-api or services/my-api")
	}
	cfg.Target = Target{repository, branch, module}
	if cfg.Port, err = envInt("FRAMEWORK_PORT", 3000); err != nil {
		return nil, err
	}
	cfg.HealthPath = os.Getenv("HEALTH_PATH")
	if cfg.HealthPath != "" && !strings.HasPrefix(cfg.HealthPath, "/") {
		return nil, fmt.Errorf("HEALTH_PATH must start with /")
	}
	ready, err := envInt("READY_TIMEOUT_SECONDS", 120)
	if err != nil {
		return nil, err
	}
	cfg.ReadyTimeout = time.Duration(ready) * time.Second
	// Two JVMs overlap during a swap, so each gets a share of the memory.
	cfg.JavaOpts = strings.Fields(envOr("JAVA_OPTS", "-XX:MaxRAMPercentage=40 -XX:+ExitOnOutOfMemoryError"))
	return cfg, nil
}

// ─── Release checks ───────────────────────────────────────────────────────────

type replicaState struct {
	ID       string `json:"id"`
	Sequence int64  `json:"sequence"`
	Commit   string `json:"commit"`
}

// CheckRelease verifies everything about a release except the package bytes.
// CheckRelease verifies everything about a release except the package bytes
// and returns the package this replica should run.
func CheckRelease(r SignedRelease, cfg *ReplicaConfig, current *replicaState, nodeModules string) (Manifest, Artifact, error) {
	m, err := VerifyRelease(r, cfg.PublicKey)
	if err != nil {
		return m, Artifact{}, err
	}
	switch {
	case m.Target() != cfg.Target:
		return m, Artifact{}, fmt.Errorf("release is for %s, not %s", m.Target().Key(), cfg.Target.Key())
	case FrameworkByID(m.Framework) == nil:
		return m, Artifact{}, fmt.Errorf("release uses unknown framework %q", m.Framework)
	// A replayed older release (compromised master or proxy) is refused; a
	// git revert produces a new, newer release.
	case current != nil && m.Sequence < current.Sequence:
		return m, Artifact{}, fmt.Errorf("release %s is older than the running release", short(m.Commit))
	}
	artifact, ok := m.ArtifactFor(PlatformID())
	if !ok {
		return m, Artifact{}, fmt.Errorf("release has no package for %s", PlatformID())
	}
	if FrameworkByID(m.Framework).BuildKind() == "java" && m.Runtime == nil {
		return m, Artifact{}, fmt.Errorf("release has no Java runtime")
	}
	if m.Runtime != nil {
		// Java: needs a pinned runtime for this platform.
		pkg, ok := m.Runtime.Packages[PlatformID()]
		if m.Runtime.Kind != "java" || !ok {
			return m, Artifact{}, fmt.Errorf("release pins no Java runtime for %s", PlatformID())
		}
		if err := pkg.Validate(); err != nil {
			return m, Artifact{}, fmt.Errorf("release Java runtime: %w", err)
		}
	}
	if artifact.NodeModules != "" && nodeModules != "" && artifact.NodeModules != nodeModules {
		return m, Artifact{}, fmt.Errorf("release was built for Node module ABI %s, this replica has %s", artifact.NodeModules, nodeModules)
	}
	return m, artifact, nil
}

func short(commit string) string {
	if len(commit) > 12 {
		return commit[:12]
	}
	return commit
}

// DownloadVerified streams body to file and fails unless it matches m.
func DownloadVerified(body io.Reader, file string, m Artifact) error {
	out, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(body, m.Size+1))
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err == nil && (n != m.Size || hex.EncodeToString(hash.Sum(nil)) != m.SHA256) {
		err = fmt.Errorf("package does not match its signed manifest")
	}
	if err != nil {
		os.Remove(file)
	}
	return err
}

// ─── Replica loop ─────────────────────────────────────────────────────────────

type Replica struct {
	cfg         *ReplicaConfig
	client      *http.Client
	runtime     *ReplicaRuntime
	nodeModules string
}

func NewReplica(cfg *ReplicaConfig) *Replica {
	r := &Replica{cfg: cfg, client: &http.Client{}, runtime: NewReplicaRuntime(cfg)}
	if out, err := exec.Command("node", "-p", "process.versions.modules").Output(); err == nil {
		r.nodeModules = strings.TrimSpace(string(out))
	}
	return r
}

func (r *Replica) statePath() string { return filepath.Join(r.cfg.DataDir, "state.json") }

func (r *Replica) readState() *replicaState {
	raw, err := os.ReadFile(r.statePath())
	if err != nil {
		return nil
	}
	var st replicaState
	if json.Unmarshal(raw, &st) != nil {
		return nil
	}
	return &st
}

func (r *Replica) request(ctx context.Context, path string, query bool) (*http.Response, error) {
	u, _ := url.Parse(r.cfg.MasterURL + "/" + path)
	if query {
		q := u.Query()
		q.Set("repository", r.cfg.Target.Repository)
		q.Set("branch", r.cfg.Target.Branch)
		if r.cfg.Target.Module != "" {
			q.Set("module", r.cfg.Target.Module)
		}
		u.RawQuery = q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.Token)
	return r.client.Do(req)
}

// Apply installs the newest release if it differs from the running one.
func (r *Replica) Apply(ctx context.Context) error {
	res, err := r.request(ctx, "releases/latest", true)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		log.Printf("[replica] no release published for %s yet; waiting", r.cfg.Target.Key())
		return nil
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("master returned HTTP %d for the latest release", res.StatusCode)
	}
	var release SignedRelease
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&release); err != nil {
		return fmt.Errorf("invalid release metadata: %w", err)
	}

	if r.runtime.CurrentID() == release.ID {
		return nil // already serving it
	}
	current := r.readState()
	m, artifact, err := CheckRelease(release, r.cfg, current, r.nodeModules)
	if err != nil {
		return err
	}
	// A Java release brings its pinned runtime; it is downloaded once, checked
	// against the signed SHA-256, and cached for later releases.
	javaHome := ""
	if m.Runtime != nil {
		pkg := m.Runtime.Packages[PlatformID()]
		if javaHome, err = EnsureJava(ctx, filepath.Join(r.cfg.DataDir, "runtimes"), pkg); err != nil {
			return err
		}
	}
	dir := r.runtime.releaseDir(release.ID)
	if current != nil && current.ID == release.ID && exists(filepath.Join(dir, "app")) {
		// The replica restarted: serve the verified release already on disk.
		return r.runtime.Activate(release.ID, m, javaHome)
	}
	log.Printf("[replica] signature valid: %s %s (%s, %.1f MB)", r.cfg.Target.Key(), short(m.Commit), m.Framework, float64(artifact.Size)/1e6)

	// Download and unpack into a staging directory; only a fully verified
	// package is moved to its release directory.
	staging := dir + ".staging"
	os.RemoveAll(staging)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	archive := filepath.Join(staging, "package.tar.gz")
	platform := PlatformID()
	if _, native := m.Artifacts[platform]; !native {
		platform = PlatformAny
	}
	download, err := r.request(ctx, "releases/"+release.ID+"/artifacts/"+platform, false)
	if err != nil {
		return err
	}
	defer download.Body.Close()
	if download.StatusCode != http.StatusOK {
		return fmt.Errorf("master returned HTTP %d for the package", download.StatusCode)
	}
	if err := DownloadVerified(download.Body, archive, artifact); err != nil {
		return err
	}
	err = Extract(archive, filepath.Join(staging, "app"))
	os.Remove(archive)
	if err != nil {
		return err
	}
	os.RemoveAll(dir)
	if err := os.Rename(staging, dir); err != nil {
		return err
	}
	if err := r.runtime.Activate(release.ID, m, javaHome); err != nil {
		os.RemoveAll(dir)
		return err
	}
	raw, _ := json.Marshal(replicaState{ID: release.ID, Sequence: m.Sequence, Commit: m.Commit})
	return os.WriteFile(r.statePath(), raw, 0o600)
}

// Run follows the master's release stream, applying the newest release on
// every (re)connect and every release event. Failed releases are logged and
// the running one keeps serving.
func (r *Replica) Run(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Join(r.cfg.DataDir, "releases"), 0o755); err != nil {
		return err
	}
	trigger := make(chan struct{}, 1)
	poke := func() {
		select {
		case trigger <- struct{}{}:
		default:
		}
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-trigger:
				if err := r.Apply(ctx); err != nil && ctx.Err() == nil {
					log.Printf("[replica] release not applied: %v", err)
				}
			}
		}
	}()

	backoff := time.Second
	for ctx.Err() == nil {
		err := r.follow(ctx, poke)
		if ctx.Err() != nil {
			break
		}
		var fatal fatalError
		if errors.As(err, &fatal) {
			return err
		}
		log.Printf("[replica] %v; reconnecting in %s", err, backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
	r.runtime.Stop()
	return nil
}

type fatalError struct{ error }

func (r *Replica) follow(ctx context.Context, poke func()) error {
	res, err := r.request(ctx, "releases/events", true)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return fatalError{fmt.Errorf("master rejected MASTER_TOKEN")}
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("master returned HTTP %d", res.StatusCode)
	}
	log.Printf("[replica] connected to master for %s", r.cfg.Target.Key())
	poke()

	scanner := bufio.NewScanner(res.Body)
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	event := ""
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			if event == "release" {
				poke()
			}
			event = ""
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return fmt.Errorf("master closed the event stream")
}
