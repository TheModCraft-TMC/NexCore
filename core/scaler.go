package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The scaler starts builders on demand. It reads GET /builders/demand from
// the master and starts one-job builder containers through the Docker socket
// of its own host, up to a limit per kind. The master never gets the Docker
// socket; the scaler is not exposed to the internet and runs next to the
// builders it starts.

const builderCacheMount = "/var/lib/nexcore-cache"

type ScalerConfig struct {
	MasterURL        string         // where the scaler reads demand
	BuilderMasterURL string         // what started builders connect to
	Token            string         // BUILDER_TOKEN: reads demand, handed to builders
	Name             string         // labels the containers this scaler owns
	Platform         string         // platform of this Docker host
	Max              map[string]int // most builders per kind at once
	Image            string         // image template, {kind} is replaced
	Network          string         // Docker network for builders (optional)
	CacheVolume      string         // named volume shared by all builders ("" disables)
	MemoryBytes      int64          // memory limit per builder (0: none)
	DockerSocket     string
	Interval         time.Duration
	BuilderEnv       []string // passed through to builders
}

func ParseScalerMax(raw string) (map[string]int, error) {
	out := map[string]int{}
	for _, item := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' }) {
		kind, n, ok := strings.Cut(item, "=")
		count, err := strconv.Atoi(n)
		if !ok || err != nil || count < 0 || !slices.Contains(builderKinds, kind) {
			return nil, fmt.Errorf("SCALER_MAX: %q must be kind=count with kind node, java, go or rust", item)
		}
		out[kind] = count
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("SCALER_MAX is empty")
	}
	return out, nil
}

func LoadScalerConfig() (*ScalerConfig, error) {
	secrets := takeSecrets()
	var forbidden []string
	for _, name := range []string{"GITHUB_TOKEN", "RELEASE_SIGNING_KEY", "WEBHOOK_SECRET", "MASTER_TOKEN"} {
		if secrets[name] != "" {
			forbidden = append(forbidden, name)
		}
	}
	if len(forbidden) > 0 {
		return nil, fmt.Errorf("scalers must not hold %s; they only need BUILDER_TOKEN", strings.Join(forbidden, ", "))
	}
	hostname, _ := os.Hostname()
	cfg := &ScalerConfig{
		MasterURL:    strings.TrimRight(os.Getenv("MASTER_URL"), "/"),
		Token:        secrets["BUILDER_TOKEN"],
		Name:         envOr("SCALER_NAME", hostname),
		Platform:     PlatformID(),
		Image:        envOr("SCALER_IMAGE", "themodcrafttmc/nexcore:builder-{kind}-latest"),
		Network:      os.Getenv("SCALER_NETWORK"),
		CacheVolume:  envOr("SCALER_CACHE_VOLUME", "nexcore-builder-cache"),
		DockerSocket: envOr("DOCKER_SOCKET", "/var/run/docker.sock"),
	}
	if os.Getenv("SCALER_CACHE_VOLUME") == "none" {
		cfg.CacheVolume = ""
	}
	cfg.BuilderMasterURL = strings.TrimRight(envOr("SCALER_BUILDER_MASTER_URL", cfg.MasterURL), "/")
	for _, u := range []string{cfg.MasterURL, cfg.BuilderMasterURL} {
		if parsed, err := url.Parse(u); err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
			return nil, fmt.Errorf("MASTER_URL (and SCALER_BUILDER_MASTER_URL) must be http(s) URLs")
		}
	}
	if cfg.Token == "" {
		return nil, fmt.Errorf("BUILDER_TOKEN is required")
	}
	if !strings.Contains(cfg.Image, "{kind}") {
		return nil, fmt.Errorf("SCALER_IMAGE must contain {kind}")
	}
	var err error
	if cfg.Max, err = ParseScalerMax(envOr("SCALER_MAX", "node=2,java=1,go=1,rust=1")); err != nil {
		return nil, err
	}
	interval, err := envInt("SCALER_INTERVAL_SECONDS", 5)
	if err != nil {
		return nil, err
	}
	cfg.Interval = time.Duration(interval) * time.Second
	if raw := os.Getenv("SCALER_BUILDER_MEMORY_MB"); raw != "" {
		mb, err := strconv.Atoi(raw)
		if err != nil || mb < 64 {
			return nil, fmt.Errorf("SCALER_BUILDER_MEMORY_MB must be at least 64")
		}
		cfg.MemoryBytes = int64(mb) << 20
	}
	for _, name := range []string{"JAVA_DISTRIBUTIONS", "MAVEN_VERSION", "BUILDER_IDLE_EXIT_SECONDS"} {
		if v := os.Getenv(name); v != "" {
			cfg.BuilderEnv = append(cfg.BuilderEnv, name+"="+v)
		}
	}
	return cfg, nil
}

// ─── Docker Engine API (Unix socket, stdlib only) ─────────────────────────────

type dockerAPI struct{ client *http.Client }

func newDockerAPI(socket string) *dockerAPI {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	return &dockerAPI{client: &http.Client{Transport: transport, Timeout: 15 * time.Minute}}
}

func (d *dockerAPI) do(ctx context.Context, method, path string, body any, out any) (int, error) {
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, reader)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := d.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("docker: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return res.StatusCode, fmt.Errorf("docker %s %s: HTTP %d %s", method, strings.SplitN(path, "?", 2)[0], res.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil {
		return res.StatusCode, json.NewDecoder(res.Body).Decode(out)
	}
	// Pull progress and similar streams: read to the end, surface errors.
	scanner := json.NewDecoder(res.Body)
	for {
		var msg struct {
			Error string `json:"error"`
		}
		if err := scanner.Decode(&msg); err != nil {
			break
		}
		if msg.Error != "" {
			return res.StatusCode, fmt.Errorf("docker: %s", msg.Error)
		}
	}
	return res.StatusCode, nil
}

type dockerContainer struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Labels map[string]string `json:"Labels"`
}

func (c dockerContainer) name() string {
	if len(c.Names) == 0 {
		return ""
	}
	return strings.TrimPrefix(c.Names[0], "/")
}

// ─── Scaler ───────────────────────────────────────────────────────────────────

type Scaler struct {
	cfg    *ScalerConfig
	docker *dockerAPI
	client *http.Client
	pulled map[string]bool
}

func NewScaler(cfg *ScalerConfig) *Scaler {
	return &Scaler{cfg: cfg, docker: newDockerAPI(cfg.DockerSocket), client: &http.Client{Timeout: 30 * time.Second}, pulled: map[string]bool{}}
}

func (s *Scaler) demand(ctx context.Context) (Demand, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.MasterURL+"/builders/demand", nil)
	if err != nil {
		return Demand{}, err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	res, err := s.client.Do(req)
	if err != nil {
		return Demand{}, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		return Demand{}, fatalError{fmt.Errorf("master rejected BUILDER_TOKEN")}
	}
	if res.StatusCode != http.StatusOK {
		return Demand{}, fmt.Errorf("master returned HTTP %d for demand", res.StatusCode)
	}
	var d Demand
	return d, json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&d)
}

// buildable reports whether a builder on this host can take the job.
func (s *Scaler) buildable(j DemandJob) bool {
	return j.Platform == PlatformAny || !j.Native || j.Platform == s.cfg.Platform
}

// Plan returns how many builders of each kind to start now.
func (s *Scaler) Plan(d Demand, mine []dockerContainer) map[string]int {
	busy := map[string]bool{}
	queued := map[string]int{}
	for _, j := range d.Jobs {
		if j.State == "building" {
			busy[j.Builder] = true
		} else if j.State == "queued" && s.buildable(j) {
			queued[j.Kind]++
		}
	}
	running, unclaimed := map[string]int{}, map[string]int{}
	for _, c := range mine {
		kind := c.Labels["nexcore.kind"]
		running[kind]++
		if !busy[c.name()] {
			unclaimed[kind]++ // starting, or about to claim a job
		}
	}
	start := map[string]int{}
	for kind, max := range s.cfg.Max {
		n := min(queued[kind]-unclaimed[kind], max-running[kind])
		if n > 0 {
			start[kind] = n
		}
	}
	return start
}

func (s *Scaler) listMine(ctx context.Context) ([]dockerContainer, error) {
	filters, _ := json.Marshal(map[string][]string{"label": {"nexcore.scaler=" + s.cfg.Name}, "status": {"created", "running"}})
	var list []dockerContainer
	_, err := s.docker.do(ctx, http.MethodGet, "/containers/json?filters="+url.QueryEscape(string(filters)), nil, &list)
	return list, err
}

func (s *Scaler) ensureImage(ctx context.Context, image string) error {
	if s.pulled[image] {
		return nil
	}
	if code, err := s.docker.do(ctx, http.MethodGet, "/images/"+url.PathEscape(image)+"/json", nil, &map[string]any{}); err != nil {
		if code != http.StatusNotFound {
			return err
		}
		log.Printf("[scaler] pulling %s", image)
		if _, err := s.docker.do(ctx, http.MethodPost, "/images/create?fromImage="+url.QueryEscape(image), nil, nil); err != nil {
			return err
		}
	}
	s.pulled[image] = true
	return nil
}

// startBuilder starts one one-job builder container of kind.
func (s *Scaler) startBuilder(ctx context.Context, kind string) (string, error) {
	image := strings.ReplaceAll(s.cfg.Image, "{kind}", kind)
	if err := s.ensureImage(ctx, image); err != nil {
		return "", err
	}
	b := make([]byte, 4)
	rand.Read(b)
	name := "nexcore-builder-" + kind + "-" + hex.EncodeToString(b)
	env := append([]string{
		"MASTER_URL=" + s.cfg.BuilderMasterURL,
		"BUILDER_TOKEN=" + s.cfg.Token,
		"BUILDER_NAME=" + name,
		"BUILDER_ONCE=true",
	}, s.cfg.BuilderEnv...)
	host := map[string]any{
		"AutoRemove":  true,
		"Init":        true,
		"CapDrop":     []string{"ALL"},
		"SecurityOpt": []string{"no-new-privileges:true"},
	}
	if s.cfg.CacheVolume != "" {
		env = append(env, "BUILDER_CACHE_DIR="+builderCacheMount)
		host["Mounts"] = []map[string]any{{"Type": "volume", "Source": s.cfg.CacheVolume, "Target": builderCacheMount}}
	}
	if s.cfg.Network != "" {
		host["NetworkMode"] = s.cfg.Network
	}
	if s.cfg.MemoryBytes > 0 {
		host["Memory"] = s.cfg.MemoryBytes
	}
	body := map[string]any{
		"Image":      image,
		"Env":        env,
		"Labels":     map[string]string{"nexcore.scaler": s.cfg.Name, "nexcore.kind": kind},
		"HostConfig": host,
	}
	var created struct {
		ID string `json:"Id"`
	}
	if _, err := s.docker.do(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(name), body, &created); err != nil {
		return "", err
	}
	if _, err := s.docker.do(ctx, http.MethodPost, "/containers/"+created.ID+"/start", nil, nil); err != nil {
		return "", err
	}
	return name, nil
}

// Tick reads demand once and starts the builders it calls for.
func (s *Scaler) Tick(ctx context.Context) error {
	d, err := s.demand(ctx)
	if err != nil {
		return err
	}
	mine, err := s.listMine(ctx)
	if err != nil {
		return err
	}
	plan := s.Plan(d, mine)
	kinds := make([]string, 0, len(plan))
	for kind := range plan {
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	for _, kind := range kinds {
		for i := 0; i < plan[kind]; i++ {
			name, err := s.startBuilder(ctx, kind)
			if err != nil {
				return fmt.Errorf("starting %s builder: %w", kind, err)
			}
			log.Printf("[scaler] started %s", name)
		}
	}
	return nil
}

func (s *Scaler) Run(ctx context.Context) error {
	log.Printf("[scaler] %s (%s): up to %v builders from %s", s.cfg.Name, s.cfg.Platform, s.cfg.Max, s.cfg.MasterURL)
	ticker := time.NewTicker(s.cfg.Interval)
	defer ticker.Stop()
	for {
		if err := s.Tick(ctx); err != nil {
			if _, fatal := err.(fatalError); fatal {
				return err
			}
			if ctx.Err() == nil {
				log.Printf("[scaler] %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
