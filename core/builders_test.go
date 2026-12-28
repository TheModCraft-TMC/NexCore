package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDispatcherMatchingAndTokens(t *testing.T) {
	store, _ := OpenStore(t.TempDir(), 3)
	d := NewDispatcher("builder-secret", store, 1<<20)
	source := filepath.Join(t.TempDir(), "src.tar.gz")
	os.WriteFile(source, []byte("source"), 0o600)

	native := d.Enqueue(JobSpec{Kind: "rust", Platform: "linux-arm64", Native: true, TimeoutSeconds: 60}, source)
	cross := d.Enqueue(JobSpec{Kind: "go", Platform: "linux-arm64", TimeoutSeconds: 60}, source)
	done := make(chan struct{})

	x64 := BuilderInfo{Name: "x64", Platform: "linux-x64", Kinds: []string{"rust", "go"}}
	if spec := d.claim(x64, 10*time.Millisecond, done); spec == nil || spec.ID != cross.spec.ID {
		t.Fatalf("x64 builder should get the cross-compiled go job, got %+v", spec)
	}
	if spec := d.claim(x64, 10*time.Millisecond, done); spec != nil {
		t.Fatalf("x64 builder must not get a native arm64 job, got %+v", spec)
	}
	nodeOnly := BuilderInfo{Name: "node", Platform: "linux-arm64", Kinds: []string{"node"}}
	if spec := d.claim(nodeOnly, 10*time.Millisecond, done); spec != nil {
		t.Fatal("builder got a job of a kind it does not build")
	}
	arm := BuilderInfo{Name: "arm", Platform: "linux-arm64", Kinds: []string{"rust"}}
	spec := d.claim(arm, 10*time.Millisecond, done)
	if spec == nil || spec.ID != native.spec.ID {
		t.Fatalf("arm builder should get the native job, got %+v", spec)
	}

	srv := httptest.NewServer(func() http.Handler { mux := http.NewServeMux(); d.Routes(mux); return mux }())
	defer srv.Close()
	call := func(method, path, token string, body io.Reader) int {
		req, _ := http.NewRequest(method, srv.URL+path, body)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := call("GET", "/builders/jobs/"+native.spec.ID+"/source", cross.spec.Token, nil); code != 401 {
		t.Fatalf("another job's token opened the source: %d", code)
	}
	if code := call("GET", "/builders/jobs/"+native.spec.ID+"/source", "builder-secret", nil); code != 401 {
		t.Fatalf("builder token opened a job source: %d", code)
	}
	if code := call("GET", "/builders/jobs/"+native.spec.ID+"/source", spec.Token, nil); code != 200 {
		t.Fatalf("job token rejected: %d", code)
	}
	if code := call("POST", "/builders/claim", "wrong", strings.NewReader(`{}`)); code != 401 {
		t.Fatalf("claim with wrong token: %d", code)
	}

	// A silent builder loses the job after its deadline; its token stops working.
	d.mu.Lock()
	native.deadline = time.Now().Add(-time.Second)
	d.mu.Unlock()
	d.Reap(time.Now())
	if code := call("POST", "/builders/jobs/"+native.spec.ID+"/result", spec.Token, strings.NewReader("late")); code != 401 {
		t.Fatalf("requeued job accepted the old token: %d", code)
	}
	again := d.claim(arm, 10*time.Millisecond, done)
	if again == nil || again.Token == spec.Token {
		t.Fatal("requeued job not reissued with a fresh token")
	}
	if code := call("POST", "/builders/jobs/"+again.ID+"/result", again.Token, strings.NewReader("package bytes")); code != 200 {
		t.Fatalf("result upload: %d", code)
	}
	outcome := <-native.outcome
	if outcome.err != nil || outcome.artifact.Size != int64(len("package bytes")) {
		t.Fatalf("outcome %+v", outcome)
	}
	close(done)
}

func TestCargoBinaryAndGoMain(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{"Cargo.toml": "[package]\nname = \"svc\"\nversion = \"0.1.0\"\n\n[dependencies]\nname = \"x\"\n"})
	if name, err := cargoBinary(root); err != nil || name != "svc" {
		t.Fatalf("cargo package name = %q, %v", name, err)
	}
	writeTree(t, root, map[string]string{"Cargo.toml": "[package]\nname = \"lib\"\n\n[[bin]]\nname = \"server\"\npath = \"src/main.rs\"\n"})
	if name, err := cargoBinary(root); err != nil || name != "server" {
		t.Fatalf("cargo bin name = %q, %v", name, err)
	}
	g := t.TempDir()
	writeTree(t, g, map[string]string{"go.mod": "module x", "cmd/api/main.go": "package main"})
	if pkg, err := goMainPackage(g); err != nil || pkg != "./cmd/api" {
		t.Fatalf("go main = %q, %v", pkg, err)
	}
	writeTree(t, g, map[string]string{"main.go": "package main\nfunc main() {}"})
	if pkg, err := goMainPackage(g); err != nil || pkg != "." {
		t.Fatalf("go root main = %q, %v", pkg, err)
	}
}

// githubTarball builds a tarball shaped like GitHub's: a pax global header,
// then everything under owner-repo-<sha>/.
func githubTarball(t *testing.T, commit string, files map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": commit}})
	top := "owner-repo-" + commit[:7] + "/"
	tw.WriteHeader(&tar.Header{Name: top, Typeflag: tar.TypeDir, Mode: 0o755})
	for name, content := range files {
		tw.WriteHeader(&tar.Header{Name: top + name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))})
		tw.Write([]byte(content))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

type fakeRepo struct {
	commit     string
	files      map[string]string
	submodules map[string]string // path -> pinned commit
}

// fakeGitHub serves the commits and tarball endpoints for the repos.
func fakeGitHub(t *testing.T, repos map[string]fakeRepo) *httptest.Server {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if r.Header.Get("Authorization") != "Bearer gh-token" && parts[0] == "repos" {
			http.Error(w, "unauthorized", 401)
			return
		}
		switch {
		case len(parts) == 5 && parts[0] == "repos" && parts[3] == "commits":
			fmt.Fprint(w, repos[parts[1]+"/"+parts[2]].commit)
		case len(parts) >= 5 && parts[0] == "repos" && parts[3] == "contents":
			repo := repos[parts[1]+"/"+parts[2]]
			if sha, ok := repo.submodules[strings.Join(parts[4:], "/")]; ok && r.URL.Query().Get("ref") != "" {
				fmt.Fprintf(w, `{"type":"submodule","sha":%q}`, sha)
				return
			}
			http.NotFound(w, r)
		case len(parts) == 5 && parts[0] == "repos" && parts[3] == "tarball":
			http.Redirect(w, r, "/codeload/"+parts[1]+"/"+parts[2], http.StatusFound)
		case len(parts) == 3 && parts[0] == "codeload":
			repo := repos[parts[1]+"/"+parts[2]]
			w.Write(githubTarball(t, repo.commit, repo.files))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func otherPlatform() string {
	if PlatformID() == "linux-arm64" {
		return "linux-x64"
	}
	return "linux-arm64"
}

var e2eRepos = map[string]fakeRepo{
	// A Go service whose library is a submodule with a nested submodule.
	"owner/gosub": {commit: strings.Repeat("e", 40), submodules: map[string]string{"lib": strings.Repeat("f", 40)}, files: map[string]string{
		".gitmodules": "[submodule \"lib\"]\n\tpath = lib\n\turl = ../golib.git\n",
		"go.mod":      "module example.com/gosub\n\ngo 1.22\n\nrequire example.com/lib v0.0.0\n\nreplace example.com/lib => ./lib\n",
		"main.go": `package main
import ("fmt"; "net/http"; "os"; "example.com/lib")
func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, lib.Message()) })
	http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"), nil)
}`,
	}},
	"owner/golib": {commit: strings.Repeat("f", 40), submodules: map[string]string{"assets": strings.Repeat("1", 40)}, files: map[string]string{
		".gitmodules": "[submodule \"assets\"]\n\tpath = assets\n\turl = git@github.com:owner/goassets.git\n",
		"go.mod":      "module example.com/lib\n\ngo 1.22\n",
		"lib.go":      "package lib\n\nimport \"example.com/lib/assets\"\n\nfunc Message() string { return \"from submodule\" + assets.Suffix }\n",
	}},
	"owner/goassets": {commit: strings.Repeat("1", 40), files: map[string]string{
		"assets.go": "package assets\n\nconst Suffix = \" (nested)\"\n",
	}},
	"owner/goapi": {commit: strings.Repeat("a", 40), files: map[string]string{
		"go.mod": "module example.com/goapi\n\ngo 1.22\n",
		"main.go": `package main
import ("fmt"; "net/http"; "os")
func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "go ok") })
	http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"), nil)
}`,
		"static/logo.txt": "asset",
	}},
	"owner/site": {commit: strings.Repeat("b", 40), files: map[string]string{
		"package.json":   `{"name":"site","private":true,"scripts":{"build":"mkdir -p dist && printf 'node ok' > dist/index.html"}}`,
		"vite.config.ts": "export default {}",
	}},
	"owner/rsapi": {commit: strings.Repeat("c", 40), files: map[string]string{
		"Cargo.toml": "[package]\nname = \"rsapi\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"src/main.rs": `use std::io::{Read, Write};
fn main() {
    let port = std::env::var("PORT").unwrap();
    let listener = std::net::TcpListener::bind(format!("127.0.0.1:{}", port)).unwrap();
    for stream in listener.incoming() {
        let mut s = stream.unwrap();
        let mut buf = [0u8; 1024];
        let _ = s.read(&mut buf);
        let _ = s.write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 7\r\nConnection: close\r\n\r\nrust ok");
    }
}`,
	}},
}

// runBuildE2E starts a master fed by a fake GitHub and one real builder,
// waits for the release of repo, and serves it on a replica. It returns the
// release and what the replica answered.
func runBuildE2E(t *testing.T, repo string, kind string, platforms []string) (Manifest, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("compiles a real project")
	}
	tool := map[string]string{"go": "go", "node": "bun", "rust": "cargo"}[kind]
	if _, err := exec.LookPath(tool); err != nil {
		t.Skipf("%s not installed", tool)
	}
	gh := fakeGitHub(t, e2eRepos)
	oldAPI, oldClient := githubAPI, httpClient
	githubAPI, httpClient = gh.URL, gh.Client()
	t.Cleanup(func() { githubAPI, httpClient = oldAPI, oldClient })

	key, pub := testKeys(t)
	target := Target{Repository: repo, Branch: "main"}
	dataDir := t.TempDir()
	cfg := &Config{
		MasterToken: "replica-token", WebhookSecret: "hook", MaxBodyBytes: 1 << 20, HistorySize: 10,
		GitHubToken: "gh-token", BuilderToken: "builder-token", SigningKey: key,
		Targets: map[string]Target{target.Key(): target}, Concurrency: 2, BuildTimeout: 3 * time.Minute,
		DataDir: dataDir, Retention: 3, JavaDefault: 21, JavaDistributions: map[string]string{}, Platforms: platforms,
	}
	store, _ := OpenStore(filepath.Join(dataDir, "releases"), 3)
	releases := NewHub("release", 0)
	orchestrator := NewOrchestrator(cfg, store, releases, NewDispatcher(cfg.BuilderToken, store, 1<<30))
	master := httptest.NewServer(NewServer(cfg, NewHub("deploy", 1), releases, store, orchestrator).Handler())
	t.Cleanup(master.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	orchestrator.Start(ctx) // builds the target: it has no release yet

	agent := NewBuildAgent(&BuilderConfig{MasterURL: master.URL, Token: "builder-token", Name: "local", Platform: PlatformID(),
		Kinds: []string{kind}, DataDir: t.TempDir(), Cache: true, JavaDistributions: map[string]string{}})
	go agent.Run(ctx)

	var release SignedRelease
	for deadline := time.Now().Add(4 * time.Minute); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if r, ok := store.Latest(target); ok {
			release = r
			break
		}
		if st := orchestrator.Status()[target.Key()]; st.State == "failed" {
			t.Fatalf("%s failed: %s", target.Key(), st.Error)
		}
	}
	if release.ID == "" {
		t.Fatalf("%s: no release; status %+v", target.Key(), orchestrator.Status()[target.Key()])
	}

	fake := filepath.Join(t.TempDir(), "openresty")
	os.WriteFile(fake, []byte("#!/bin/sh\nif [ \"$1\" = \"-t\" ]; then exit 0; fi\ntrap '' HUP\nwhile true; do sleep 1; done\n"), 0o755)
	port := freePortPair(t)
	rcfg := &ReplicaConfig{
		MasterURL: master.URL, Token: "replica-token", PublicKey: pub, Target: target, Port: port,
		DataDir: t.TempDir(), PresetsDir: "../presets", NginxDir: "../cli/nginx",
		OpenResty: fake, ConfDir: filepath.Join(t.TempDir(), "conf"), ReadyTimeout: 30 * time.Second,
	}
	os.MkdirAll(filepath.Join(rcfg.DataDir, "releases"), 0o755)
	replica := NewReplica(rcfg)
	replica.nodeModules = ""
	defer replica.runtime.Stop()
	if err := replica.Apply(context.Background()); err != nil {
		t.Fatalf("replica: %v", err)
	}
	res, err := http.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	return release.Parsed, strings.TrimSpace(string(body))
}

// TestGoBuilderEndToEnd: one builder cross-compiles for every platform.
func TestGoBuilderEndToEnd(t *testing.T) {
	m, body := runBuildE2E(t, "owner/goapi", "go", []string{PlatformID(), otherPlatform()})
	if len(m.Artifacts) != 2 || body != "go ok" {
		t.Fatalf("packages %v, served %q", m.Artifacts, body)
	}
}

// TestNodeBuilderEndToEnd: a static site is one portable package.
func TestNodeBuilderEndToEnd(t *testing.T) {
	m, body := runBuildE2E(t, "owner/site", "node", []string{PlatformID(), otherPlatform()})
	if _, ok := m.Artifacts[PlatformAny]; !ok || len(m.Artifacts) != 1 || body != "node ok" {
		t.Fatalf("packages %v, served %q", m.Artifacts, body)
	}
}

// TestRustBuilderEndToEnd: Rust builds natively on this platform's builder.
func TestRustBuilderEndToEnd(t *testing.T) {
	m, body := runBuildE2E(t, "owner/rsapi", "rust", []string{PlatformID()})
	if _, ok := m.Artifacts[PlatformID()]; !ok || body != "rust ok" {
		t.Fatalf("packages %v, served %q", m.Artifacts, body)
	}
}

// TestMissingBuilderFailsClearly: a native job for a platform no builder
// serves must fail with a message naming what is missing.
func TestMissingBuilderFailsClearly(t *testing.T) {
	repos := map[string]fakeRepo{"owner/rsapi": {commit: strings.Repeat("d", 40), files: map[string]string{
		"Cargo.toml": "[package]\nname = \"rsapi\"\n",
	}}}
	gh := fakeGitHub(t, repos)
	oldAPI, oldClient := githubAPI, httpClient
	githubAPI, httpClient = gh.URL, gh.Client()
	t.Cleanup(func() { githubAPI, httpClient = oldAPI, oldClient })

	key, _ := testKeys(t)
	target := Target{Repository: "owner/rsapi", Branch: "main"}
	cfg := &Config{GitHubToken: "gh-token", BuilderToken: "b", SigningKey: key,
		Targets: map[string]Target{target.Key(): target}, Concurrency: 1, BuildTimeout: time.Second,
		DataDir: t.TempDir(), Platforms: []string{"linux-x64"}}
	store, _ := OpenStore(filepath.Join(cfg.DataDir, "releases"), 3)
	o := NewOrchestrator(cfg, store, NewHub("release", 0), NewDispatcher("b", store, 1<<20))
	_, err := o.run(context.Background(), target, o.states[target.Key()])
	if err == nil || !strings.Contains(err.Error(), "no builder took rust/linux-x64") {
		t.Fatalf("got %v", err)
	}
}

// TestGoBuilderWithSubmodules: the master fills in a submodule and its nested
// submodule; the builder compiles the combined tree.
func TestGoBuilderWithSubmodules(t *testing.T) {
	_, body := runBuildE2E(t, "owner/gosub", "go", []string{PlatformID()})
	if body != "from submodule (nested)" {
		t.Fatalf("served %q", body)
	}
}

func TestGitmodulesParsingAndSafety(t *testing.T) {
	mods := parseGitmodules([]byte("[submodule \"a\"]\n\tpath = vendor/a\n\turl = ../a.git\n[submodule \"b\"]\n  url = https://github.com/Other/B\n  path = b\n"))
	if len(mods) != 2 || mods[0].path != "vendor/a" || mods[1].url != "https://github.com/Other/B" {
		t.Fatalf("parsed %+v", mods)
	}
	for raw, want := range map[string]string{
		"../lib.git":                       "owner/lib",
		"./tools.git":                      "owner/app/tools",
		"git@github.com:Other/Thing.git":   "other/thing",
		"https://github.com/other/thing":   "other/thing",
		"ssh://git@github.com/other/thing": "other/thing",
	} {
		got, err := submoduleRepository(raw, "owner/app")
		if raw == "./tools.git" {
			if err == nil {
				t.Errorf("%s resolved to nested path %q", raw, got)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("%s -> %q, %v (want %s)", raw, got, err, want)
		}
	}
	if _, err := submoduleRepository("https://gitlab.com/x/y.git", "owner/app"); err == nil || !strings.Contains(err.Error(), "only GitHub") {
		t.Errorf("non-GitHub submodule: %v", err)
	}
	for _, bad := range []string{"../evil", "/etc", "a/../../b", "", "."} {
		if _, err := safeSubmodulePath(bad); err == nil {
			t.Errorf("unsafe path %q accepted", bad)
		}
	}

	// Rejected before anything is fetched.
	o := &Orchestrator{cfg: &Config{}}
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{".gitmodules": "[submodule \"x\"]\n path = ../../outside\n url = ../x.git\n"})
	if _, err := o.AddSubmodules(context.Background(), "owner/app", strings.Repeat("a", 40), dir, 0); err == nil || !strings.Contains(err.Error(), "unsafe submodule path") {
		t.Fatalf("traversal: %v", err)
	}
	writeTree(t, dir, map[string]string{".gitmodules": "[submodule \"x\"]\n path = x\n url = https://gitlab.com/x.git\n"})
	if _, err := o.AddSubmodules(context.Background(), "owner/app", strings.Repeat("a", 40), dir, 0); err == nil || !strings.Contains(err.Error(), "only GitHub") {
		t.Fatalf("non-GitHub: %v", err)
	}
	if _, err := o.AddSubmodules(context.Background(), "owner/app", "x", dir, maxSubmoduleDepth); err == nil {
		t.Fatal("depth limit not enforced")
	}
}
