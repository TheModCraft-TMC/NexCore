package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestGitHubSignatureVector(t *testing.T) {
	body := []byte("Hello, World!")
	expected := "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	if !VerifyGitHubSignature(body, expected, "It's a Secret to Everybody") {
		t.Fatal("published test vector rejected")
	}
	if VerifyGitHubSignature(body, "sha256=wrong", "It's a Secret to Everybody") {
		t.Fatal("wrong signature accepted")
	}
}

func TestParseTargetsAndRepositories(t *testing.T) {
	targets, err := ParseTargets("Owner/Site, owner/api@release/v2 https://github.com/x/y.git@dev")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for key := range targets {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	want := []string{"owner/api@release/v2", "owner/site@main", "x/y@dev"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want %v", keys, want)
	}
	for _, bad := range []string{"nope", "a/b@../x", "../a/b", "a/b/c"} {
		if _, err := ParseTargets(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if BranchFromRef("refs/tags/v1") != "" || BranchFromRef("refs/heads/main") != "main" {
		t.Fatal("BranchFromRef")
	}
}

func TestSignVerifyRoundTrip(t *testing.T) {
	private, _, err := GenerateKeys()
	if err != nil {
		t.Fatal(err)
	}
	key, err := ParsePrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	release, err := SignManifest(NewManifest(Target{Repository: "o/r", Branch: "main"}, "abc", "vue", oneArtifact(PlatformAny, strings.Repeat("a", 64), 10)), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyRelease(release, key.Public().(ed25519.PublicKey)); err != nil {
		t.Fatal(err)
	}
	tampered := release
	tampered.Signature = release.Signature[:len(release.Signature)-4] + "AAA="
	if _, err := VerifyRelease(tampered, key.Public().(ed25519.PublicKey)); err == nil {
		t.Fatal("tampered signature accepted")
	}
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		full := filepath.Join(root, name)
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFrameworkPlans(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"package.json":               "{}",
		"next.config.js":             "module.exports={}",
		"src/page.tsx":               "source code is not shipped",
		".next/standalone/server.js": "server",
		".next/standalone/node_modules/next/index.js": "traced",
		".next/static/chunk.js":                       "chunk",
		".next/cache/big":                             "cache",
		"public/logo.svg":                             "<svg/>",
		"node_modules/typescript/x.js":                "dev dep",
	})
	fw := DetectFramework(root)
	if fw == nil || fw.ID != "nextjs" {
		t.Fatalf("detected %v", fw)
	}
	paths, missing := ResolvePlan(root, fw.Plan(root))
	if missing != "" {
		t.Fatal(missing)
	}
	if strings.Join(paths, ",") != ".next/standalone,.next/static,public" {
		t.Fatalf("standalone plan = %v", paths)
	}

	static := t.TempDir()
	writeTree(t, static, map[string]string{"vite.config.ts": "export default {}"})
	if _, missing := ResolvePlan(static, DetectFramework(static).Plan(static)); missing != "dist" {
		t.Fatalf("missing build output not reported: %q", missing)
	}
}

func TestPackExcludesCachesAndOutsideLinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeTree(t, root, map[string]string{
		"dist/index.html":         "<html>",
		"dist/cache/junk":         "cache",
		"node_modules/a/index.js": "a",
		"node_modules/.cache/x":   "cache",
	})
	writeTree(t, outside, map[string]string{"secret": "outside", "dir/f": "f"})
	os.MkdirAll(filepath.Join(root, "node_modules/.bin"), 0o755)
	os.Symlink("../a/index.js", filepath.Join(root, "node_modules/.bin/a"))
	os.Symlink(filepath.Join(outside, "dir"), filepath.Join(root, "node_modules/outside-dir"))

	out := filepath.Join(t.TempDir(), "p.tar.gz")
	sha, size, err := PackPaths(root, []string{"dist", "node_modules"}, out)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(out)
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != sha || int64(len(raw)) != size {
		t.Fatal("hash or size mismatch")
	}
	listing, err := exec.Command("tar", "-tzvf", out).Output()
	if err != nil {
		t.Fatal(err)
	}
	text := string(listing)
	for _, want := range []string{"dist/index.html", "node_modules/a/index.js", "node_modules/.bin/a -> ../a/index.js"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"dist/cache", ".cache", "outside-dir"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("unexpected %q in\n%s", unwanted, text)
		}
	}
}

func signedFixture(t *testing.T, dir string) (SignedRelease, string, string) {
	t.Helper()
	private, public, _ := GenerateKeys()
	key, _ := ParsePrivateKey(private)
	src := t.TempDir()
	writeTree(t, src, map[string]string{"dist/index.html": "<h1>hi</h1>", "dist/build-id": time.Now().String()})
	incoming := filepath.Join(dir, ".incoming-test")
	sha, size, err := PackPaths(src, []string{"dist"}, incoming)
	if err != nil {
		t.Fatal(err)
	}
	release, err := SignManifest(NewManifest(Target{Repository: "owner/site", Branch: "main"}, "0123456789abcdef", "vue", oneArtifact(PlatformAny, sha, size)), key)
	if err != nil {
		t.Fatal(err)
	}
	return release, incoming, public
}

func TestStoreRetentionAndReload(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(dir, 2)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := 0; i < 3; i++ {
		release, incoming, _ := signedFixture(t, dir)
		if err := store.Add(release, map[string]string{release.Parsed.Artifacts[PlatformAny].SHA256: incoming}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, release.ID)
		time.Sleep(2 * time.Millisecond)
	}
	if _, ok := store.Get(ids[0]); ok {
		t.Fatal("oldest release not pruned")
	}
	reopened, err := OpenStore(dir, 2)
	if err != nil {
		t.Fatal(err)
	}
	latest, ok := reopened.Latest(Target{Repository: "owner/site", Branch: "main"})
	if !ok || latest.ID != ids[2] {
		t.Fatalf("latest after reload = %v", latest.ID)
	}
}

func TestHTTPFlow(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{MasterToken: "runner-token", WebhookSecret: "hook-secret", MaxBodyBytes: 1 << 20, HistorySize: 10}
	store, _ := OpenStore(dir, 3)
	deploys, releases := NewHub("deploy", 10), NewHub("release", 0)
	srv := httptest.NewServer(NewServer(cfg, deploys, releases, store, nil).Handler())
	defer srv.Close()
	get := func(path, token string) *http.Response {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	if res := get("/releases/latest?repository=owner/site&branch=main", ""); res.StatusCode != 401 {
		t.Fatalf("unauthenticated latest: %d", res.StatusCode)
	}
	if res := get("/releases/latest?repository=owner/site&branch=main", "runner-token"); res.StatusCode != 404 {
		t.Fatalf("empty latest: %d", res.StatusCode)
	}

	// A replica subscribed before publish receives the release event.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/releases/events?repository=owner/site&branch=main", nil)
	req.Header.Set("Authorization", "Bearer runner-token")
	stream, err := http.DefaultClient.Do(req)
	if err != nil || stream.StatusCode != 200 {
		t.Fatalf("subscribe: %v %v", err, stream.StatusCode)
	}
	for releases.Count() == 0 {
		time.Sleep(time.Millisecond)
	}
	release, incoming, _ := signedFixture(t, dir)
	store.Add(release, map[string]string{release.Parsed.Artifacts[PlatformAny].SHA256: incoming})
	releases.Publish(Target{Repository: "owner/site", Branch: "main"}, map[string]any{"release": release.ID})
	reader := bufio.NewReader(stream.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(line, "data: ") {
			if !strings.Contains(line, release.ID) {
				t.Fatalf("event %s", line)
			}
			break
		}
	}

	res := get("/releases/latest?repository=owner/site&branch=main", "runner-token")
	var latest SignedRelease
	json.NewDecoder(res.Body).Decode(&latest)
	if latest.ID != release.ID || latest.Signature == "" {
		t.Fatalf("latest = %+v", latest)
	}
	res = get("/releases/"+release.ID+"/artifacts/any", "runner-token")
	body, _ := io.ReadAll(res.Body)
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != release.Parsed.Artifacts[PlatformAny].SHA256 {
		t.Fatal("artifact bytes do not match")
	}

	// Webhooks: unsigned rejected, signed push accepted and deduplicated.
	payload := []byte(`{"ref":"refs/heads/main","after":"abc","repository":{"full_name":"Owner/Site"}}`)
	post := func(sig, delivery string) map[string]any {
		r, _ := http.NewRequest("POST", srv.URL+"/webhooks/github", bytes.NewReader(payload))
		r.Header.Set("X-GitHub-Event", "push")
		r.Header.Set("X-GitHub-Delivery", delivery)
		r.Header.Set("X-Hub-Signature-256", sig)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		json.NewDecoder(res.Body).Decode(&out)
		out["status"] = float64(res.StatusCode)
		return out
	}
	if out := post("sha256=bad", "d1"); out["status"] != float64(401) {
		t.Fatalf("unsigned webhook: %v", out)
	}
	mac := hmac.New(sha256.New, []byte("hook-secret"))
	mac.Write(payload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if out := post(sig, "d2"); out["accepted"] != true || out["duplicate"] != nil {
		t.Fatalf("signed webhook: %v", out)
	}
	if out := post(sig, "d2"); out["duplicate"] != true {
		t.Fatalf("duplicate webhook: %v", out)
	}
}

func oneArtifact(platform, sha string, size int64) map[string]Artifact {
	return map[string]Artifact{platform: {SHA256: sha, Size: size}}
}

func TestTargetBuildEnv(t *testing.T) {
	dev := Target{Repository: "owner/site", Branch: "dev"}
	prod := Target{Repository: "owner/site", Branch: "main"}
	targets := map[string]Target{dev.Key(): dev, prod.Key(): prod}
	overrides, err := parseTargetBuildEnv(`{"owner/site@dev":{"TMC_SITE_ORIGIN":"https://beta.example","EXTRA":""}}`, targets)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{BuildEnv: []string{"TMC_SITE_ORIGIN=https://example", "SHARED=value"}, TargetBuildEnv: overrides}
	if got := fmt.Sprint(cfg.buildEnvFor(dev)); got != "[EXTRA= SHARED=value TMC_SITE_ORIGIN=https://beta.example]" {
		t.Fatalf("unexpected dev environment: %s", got)
	}
	if got := fmt.Sprint(cfg.buildEnvFor(prod)); got != "[TMC_SITE_ORIGIN=https://example SHARED=value]" {
		t.Fatalf("unexpected production environment: %s", got)
	}
	if _, err := parseTargetBuildEnv(`{"owner/site@other":{"X":"value"}}`, targets); err == nil {
		t.Fatal("expected an unregistered target to be refused")
	}
}
