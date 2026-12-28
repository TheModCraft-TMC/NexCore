package main

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Target is one repository branch, or one module of it, that the master builds
// and publishes.
type Target struct {
	Repository string // owner/repo, lower case
	Branch     string
	Module     string // directory of a Maven or Gradle module; empty: the whole repository
}

func (t Target) Key() string {
	if t.Module == "" {
		return t.Repository + "@" + t.Branch
	}
	return t.Repository + "@" + t.Branch + "#" + t.Module
}

type Config struct {
	Port          int
	MasterToken   string
	WebhookSecret string
	MaxBodyBytes  int64
	HistorySize   int

	// Releases. Disabled when Targets is empty; the master then only relays
	// deploy events to legacy runners. Builds run on external builders.
	GitHubToken    string
	BuilderToken   string   // builders claim jobs with it
	Platforms      []string // replica platforms to build for
	SigningKey     ed25519.PrivateKey
	Targets        map[string]Target
	Concurrency    int
	BuildTimeout   time.Duration
	BuildEnv       []string // BUILD_ENV_FOO=bar is passed to builds as FOO=bar
	TargetBuildEnv map[string]map[string]string
	DataDir        string
	Retention      int

	// Java builds.
	JavaDefault       int               // when the project does not declare a version
	JavaDistributions map[string]string // platform -> JRE vendor
}

// ParsePlatforms parses "linux-x64,linux-arm64".
func ParsePlatforms(raw string) ([]string, error) {
	var out []string
	for _, p := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' }) {
		if _, _, err := ParsePlatform(p); err != nil || p == PlatformAny {
			return nil, fmt.Errorf("REPLICA_PLATFORMS: %q is not a platform like linux-x64 or linux-arm64", p)
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("REPLICA_PLATFORMS is empty")
	}
	return out, nil
}

// ParseJavaDistributions parses "linux-x64=temurin,linux-arm64=zulu".
func ParseJavaDistributions(raw string) (map[string]string, error) {
	out := map[string]string{}
	for _, item := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' }) {
		platform, vendor, ok := strings.Cut(item, "=")
		if _, err := vendorArch(platform); !ok || err != nil || (vendor != "temurin" && vendor != "zulu") {
			return nil, fmt.Errorf("JAVA_DISTRIBUTIONS: %q must be linux-x64|linux-arm64=temurin|zulu", item)
		}
		out[platform] = vendor
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("JAVA_DISTRIBUTIONS is empty")
	}
	return out, nil
}

var secretEnv = []string{"MASTER_TOKEN", "WEBHOOK_SECRET", "GITHUB_TOKEN", "RELEASE_SIGNING_KEY", "BUILDER_TOKEN"}

// takeSecrets reads the secrets and removes them from the environment so no
// child process (git aside, which gets its header explicitly) inherits them.
func takeSecrets() map[string]string {
	values := map[string]string{}
	for _, name := range secretEnv {
		values[name] = os.Getenv(name)
		os.Unsetenv(name)
	}
	return values
}

func envInt(name string, fallback int) (int, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return value, nil
}

func ParseTargets(raw string) (map[string]Target, error) {
	targets := map[string]Target{}
	for _, item := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		source, module, hasModule := strings.Cut(item, "#")
		repo, branch, found := strings.Cut(source, "@")
		if !found || branch == "" {
			branch = "main"
		}
		repository := NormalizeRepository(repo)
		if repository == "" || !ValidBranch(branch) || (hasModule && !ValidModule(module)) {
			return nil, fmt.Errorf("BUILD_TARGETS: %q is not owner/repo[@branch][#module]", item)
		}
		t := Target{Repository: repository, Branch: branch, Module: module}
		targets[t.Key()] = t
	}
	return targets, nil
}

func LoadConfig() (*Config, error) {
	secrets := takeSecrets()
	cfg := &Config{
		MasterToken:   secrets["MASTER_TOKEN"],
		WebhookSecret: secrets["WEBHOOK_SECRET"],
		GitHubToken:   secrets["GITHUB_TOKEN"],
		BuilderToken:  secrets["BUILDER_TOKEN"],
		DataDir:       os.Getenv("DATA_DIR"),
	}
	if cfg.DataDir == "" {
		cfg.DataDir = "/var/lib/nexcore"
	}
	if cfg.MasterToken == "" {
		return nil, fmt.Errorf("MASTER_TOKEN is required")
	}
	if cfg.WebhookSecret == "" {
		return nil, fmt.Errorf("WEBHOOK_SECRET is required")
	}
	if cfg.MasterToken == cfg.WebhookSecret {
		return nil, fmt.Errorf("MASTER_TOKEN and WEBHOOK_SECRET must differ")
	}

	var err error
	if cfg.Port, err = envInt("MASTER_PORT", 8080); err != nil {
		return nil, err
	}
	maxBody, err := envInt("WEBHOOK_MAX_BODY", 1<<20)
	if err != nil {
		return nil, err
	}
	cfg.MaxBodyBytes = int64(maxBody)
	if cfg.HistorySize, err = envInt("EVENT_HISTORY_SIZE", 1000); err != nil {
		return nil, err
	}
	if cfg.Concurrency, err = envInt("BUILD_CONCURRENCY", 4); err != nil {
		return nil, err
	}
	if cfg.Retention, err = envInt("RELEASE_RETENTION", 5); err != nil {
		return nil, err
	}
	timeoutMinutes, err := envInt("BUILD_TIMEOUT_MINUTES", 30)
	if err != nil {
		return nil, err
	}
	cfg.BuildTimeout = time.Duration(timeoutMinutes) * time.Minute
	if cfg.JavaDefault, err = envInt("JAVA_DEFAULT_VERSION", 21); err != nil {
		return nil, err
	}
	if cfg.JavaDistributions, err = ParseJavaDistributions(envOr("JAVA_DISTRIBUTIONS", "linux-x64=temurin,linux-arm64=zulu")); err != nil {
		return nil, err
	}
	if cfg.Platforms, err = ParsePlatforms(envOr("REPLICA_PLATFORMS", "linux-x64,linux-arm64")); err != nil {
		return nil, err
	}

	if cfg.Targets, err = ParseTargets(os.Getenv("BUILD_TARGETS")); err != nil {
		return nil, err
	}
	if len(cfg.Targets) > 0 {
		if cfg.GitHubToken == "" {
			return nil, fmt.Errorf("GITHUB_TOKEN is required when BUILD_TARGETS is set")
		}
		if cfg.BuilderToken == "" {
			return nil, fmt.Errorf("BUILDER_TOKEN is required when BUILD_TARGETS is set (builders use it to claim jobs)")
		}
		for _, other := range []string{cfg.MasterToken, cfg.WebhookSecret, cfg.GitHubToken} {
			if cfg.BuilderToken == other {
				return nil, fmt.Errorf("BUILDER_TOKEN must differ from the other secrets")
			}
		}
		if secrets["RELEASE_SIGNING_KEY"] == "" {
			return nil, fmt.Errorf("RELEASE_SIGNING_KEY is required when BUILD_TARGETS is set (run: nexcore keygen)")
		}
		if cfg.SigningKey, err = ParsePrivateKey(secrets["RELEASE_SIGNING_KEY"]); err != nil {
			return nil, err
		}
	}

	for _, entry := range os.Environ() {
		if name, value, ok := strings.Cut(entry, "="); ok && strings.HasPrefix(name, "BUILD_ENV_") && len(name) > len("BUILD_ENV_") {
			cfg.BuildEnv = append(cfg.BuildEnv, strings.TrimPrefix(name, "BUILD_ENV_")+"="+value)
		}
	}
	if cfg.TargetBuildEnv, err = parseTargetBuildEnv(os.Getenv("TARGET_BUILD_ENV"), cfg.Targets); err != nil {
		return nil, err
	}
	cfg.DataDir = filepath.Clean(cfg.DataDir)
	return cfg, nil
}

var buildEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func parseTargetBuildEnv(raw string, targets map[string]Target) (map[string]map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var byTarget map[string]map[string]string
	if err := json.Unmarshal([]byte(raw), &byTarget); err != nil || byTarget == nil {
		return nil, fmt.Errorf("TARGET_BUILD_ENV must be a JSON object of target keys and environment variables")
	}
	for target, overrides := range byTarget {
		if _, ok := targets[target]; !ok {
			return nil, fmt.Errorf("TARGET_BUILD_ENV contains a target outside BUILD_TARGETS")
		}
		for name, value := range overrides {
			if !buildEnvName.MatchString(name) || strings.ContainsRune(value, 0) {
				return nil, fmt.Errorf("TARGET_BUILD_ENV contains an invalid environment entry")
			}
		}
	}
	return byTarget, nil
}

func (cfg *Config) buildEnvFor(target Target) []string {
	overrides := cfg.TargetBuildEnv[target.Key()]
	if len(overrides) == 0 {
		return cfg.BuildEnv
	}
	env := make(map[string]string, len(cfg.BuildEnv)+len(overrides))
	for _, entry := range cfg.BuildEnv {
		name, value, _ := strings.Cut(entry, "=")
		env[name] = value
	}
	maps.Copy(env, overrides)

	result := make([]string, 0, len(env))
	for _, name := range slices.Sorted(maps.Keys(env)) {
		result = append(result, name+"="+env[name])
	}
	return result
}

func NormalizeRepository(value string) string {
	repository := strings.TrimSpace(value)
	lower := strings.ToLower(repository)
	for _, prefix := range []string{"git@github.com:", "ssh://git@github.com/", "https://github.com/", "http://github.com/", "github.com/"} {
		if strings.HasPrefix(lower, prefix) {
			repository = repository[len(prefix):]
			break
		}
	}
	repository = strings.TrimSuffix(repository, ".git")
	if strings.HasSuffix(strings.ToLower(repository), ".git") {
		repository = repository[:len(repository)-4]
	}
	repository = strings.Trim(repository, "/")
	repository = strings.ToLower(repository)
	if !repositoryPattern.MatchString(repository) || strings.Contains(repository, "..") {
		return ""
	}
	return repository
}

func BranchFromRef(ref string) string {
	if !strings.HasPrefix(ref, "refs/heads/") {
		return ""
	}
	return strings.TrimPrefix(ref, "refs/heads/")
}

var (
	repositoryPattern = regexp.MustCompile(`^[a-z0-9._-]+/[a-z0-9._-]+$`)
	branchPattern     = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	modulePattern     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*(/[A-Za-z0-9_][A-Za-z0-9._-]*)*$`)
)

// ValidModule accepts a module directory relative to the repository root. No
// part may start with a dot or a dash, so it can neither leave the repository
// nor be read as a build tool option.
func ValidModule(module string) bool { return modulePattern.MatchString(module) }

func ValidBranch(branch string) bool {
	return branchPattern.MatchString(branch) && !strings.Contains(branch, "..") && !strings.HasPrefix(branch, "-")
}
