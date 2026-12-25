package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func scalerFor(max map[string]int) *Scaler {
	return &Scaler{cfg: &ScalerConfig{Name: "host-a", Platform: "linux-x64", Max: max}}
}

func container(name, kind string) dockerContainer {
	return dockerContainer{ID: name, Names: []string{"/" + name}, Labels: map[string]string{"nexcore.scaler": "host-a", "nexcore.kind": kind}}
}

func TestScalerPlan(t *testing.T) {
	s := scalerFor(map[string]int{"node": 2, "rust": 1, "go": 1, "java": 1})
	d := Demand{Jobs: []DemandJob{
		{Kind: "node", Platform: "linux-x64", Native: true, State: "queued"},
		{Kind: "node", Platform: "linux-x64", Native: true, State: "queued"},
		{Kind: "node", Platform: PlatformAny, State: "queued"},
		{Kind: "rust", Platform: "linux-arm64", Native: true, State: "queued"}, // another host's job
		{Kind: "go", Platform: "linux-arm64", State: "queued"},                 // cross-compiled: any host
	}}
	got := s.Plan(d, nil)
	if fmt.Sprint(got) != "map[go:1 node:2]" {
		t.Fatalf("first plan %v", got)
	}
	// The two node builders are starting (not yet claimed): no more for now.
	mine := []dockerContainer{container("n1", "node"), container("n2", "node"), container("g1", "go")}
	if got := s.Plan(d, mine); len(got) != 0 {
		t.Fatalf("over-started while builders were starting: %v", got)
	}
	// n1 took a job; n2 exited after its job; one node job is still queued.
	d = Demand{Jobs: []DemandJob{
		{Kind: "node", Platform: "linux-x64", Native: true, State: "building", Builder: "n1"},
		{Kind: "node", Platform: PlatformAny, State: "queued"},
	}}
	if got := s.Plan(d, []dockerContainer{container("n1", "node")}); got["node"] != 1 {
		t.Fatalf("should start one more node builder: %v", got)
	}
	// The limit holds even with a long queue.
	var many []DemandJob
	for i := 0; i < 10; i++ {
		many = append(many, DemandJob{Kind: "java", Platform: PlatformAny, State: "queued"})
	}
	if got := s.Plan(Demand{Jobs: many}, nil); got["java"] != 1 {
		t.Fatalf("java limit ignored: %v", got)
	}
}

// fakeDocker serves the Docker Engine API on a Unix socket.
type fakeDocker struct {
	mu         sync.Mutex
	pulls      []string
	creates    []map[string]any
	containers []dockerContainer
}

func (f *fakeDocker) serve(t *testing.T) string {
	dir, err := os.MkdirTemp("", "nxd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == "GET" && r.URL.Path == "/containers/json":
			json.NewEncoder(w).Encode(f.containers)
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/images/"):
			if slices.Contains(f.pulls, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/images/"), "/json")) {
				fmt.Fprint(w, `{}`)
			} else {
				http.Error(w, `{"message":"No such image"}`, 404)
			}
		case r.Method == "POST" && r.URL.Path == "/images/create":
			f.pulls = append(f.pulls, r.URL.Query().Get("fromImage"))
			fmt.Fprint(w, `{"status":"Pulling"}`+"\n"+`{"status":"Done"}`)
		case r.Method == "POST" && r.URL.Path == "/containers/create":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			f.creates = append(f.creates, body)
			name := r.URL.Query().Get("name")
			labels := map[string]string{}
			for k, v := range body["Labels"].(map[string]any) {
				labels[k] = v.(string)
			}
			f.containers = append(f.containers, dockerContainer{ID: name, Names: []string{"/" + name}, Labels: labels})
			fmt.Fprintf(w, `{"Id":%q}`, name)
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	})}
	go srv.Serve(listener)
	t.Cleanup(func() { srv.Close() })
	return socket
}

func TestScalerStartsHardenedBuilders(t *testing.T) {
	store, _ := OpenStore(t.TempDir(), 3)
	d := NewDispatcher("builder-token", store, 1<<20)
	d.Enqueue(JobSpec{Kind: "node", Platform: PlatformAny, TimeoutSeconds: 60}, "")
	d.Enqueue(JobSpec{Kind: "node", Platform: PlatformAny, TimeoutSeconds: 60}, "")
	d.Enqueue(JobSpec{Kind: "rust", Platform: "linux-arm64", Native: true, TimeoutSeconds: 60}, "")
	mux := http.NewServeMux()
	d.Routes(mux)
	master := httptest.NewServer(mux)
	defer master.Close()

	docker := &fakeDocker{}
	socket := docker.serve(t)
	s := NewScaler(&ScalerConfig{
		MasterURL: master.URL, BuilderMasterURL: "http://master:8080", Token: "builder-token", Name: "host-a",
		Platform: "linux-x64", Max: map[string]int{"node": 5, "rust": 2}, Image: "reg/nexcore:builder-{kind}-1.0",
		Network: "nexcore", CacheVolume: "shared-cache", MemoryBytes: 1 << 30, DockerSocket: socket,
		BuilderEnv: []string{"JAVA_DISTRIBUTIONS=linux-x64=zulu"},
	})
	if err := s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(docker.creates) != 2 || fmt.Sprint(docker.pulls) != "[reg/nexcore:builder-node-1.0]" {
		t.Fatalf("creates=%d pulls=%v (rust job is for another platform)", len(docker.creates), docker.pulls)
	}
	body := docker.creates[0]
	env := fmt.Sprint(body["Env"])
	for _, want := range []string{"MASTER_URL=http://master:8080", "BUILDER_TOKEN=builder-token", "BUILDER_ONCE=true",
		"BUILDER_CACHE_DIR=" + builderCacheMount, "JAVA_DISTRIBUTIONS=linux-x64=zulu"} {
		if !strings.Contains(env, want) {
			t.Errorf("env missing %s: %s", want, env)
		}
	}
	host := body["HostConfig"].(map[string]any)
	if host["AutoRemove"] != true || fmt.Sprint(host["CapDrop"]) != "[ALL]" || fmt.Sprint(host["SecurityOpt"]) != "[no-new-privileges:true]" ||
		host["NetworkMode"] != "nexcore" || host["Memory"] != float64(1<<30) || !strings.Contains(fmt.Sprint(host["Mounts"]), "shared-cache") {
		t.Fatalf("host config %v", host)
	}
	if body["Labels"].(map[string]any)["nexcore.kind"] != "node" {
		t.Fatalf("labels %v", body["Labels"])
	}

	// Next tick: both builders are starting; nothing more is started.
	if err := s.Tick(context.Background()); err != nil || len(docker.creates) != 2 {
		t.Fatalf("second tick: %v, creates=%d", err, len(docker.creates))
	}

	bad := NewScaler(&ScalerConfig{MasterURL: master.URL, Token: "wrong", Name: "x", DockerSocket: socket, Max: map[string]int{"node": 1}, Image: "{kind}"})
	if err := bad.Tick(context.Background()); err == nil || !strings.Contains(err.Error(), "rejected BUILDER_TOKEN") {
		t.Fatalf("wrong token: %v", err)
	}
}

func TestBuilderOnceAndIdleExit(t *testing.T) {
	store, _ := OpenStore(t.TempDir(), 3)
	d := NewDispatcher("builder-token", store, 1<<20)
	source := filepath.Join(t.TempDir(), "src.tar.gz")
	os.WriteFile(source, githubTarball(t, strings.Repeat("a", 40), map[string]string{"x": "y"}), 0o600)
	// A job this builder cannot build fails fast, which still counts as its one job.
	j := d.Enqueue(JobSpec{Kind: "go", Framework: "nope", Platform: PlatformAny, TimeoutSeconds: 60}, source)
	mux := http.NewServeMux()
	d.Routes(mux)
	master := httptest.NewServer(mux)
	defer master.Close()

	cfg := &BuilderConfig{MasterURL: master.URL, Token: "builder-token", Name: "once", Platform: PlatformID(), Kinds: []string{"go"},
		DataDir: t.TempDir(), Once: true, IdleExit: 2 * time.Second}
	done := make(chan error, 1)
	go func() { done <- NewBuildAgent(cfg).Run(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("one-job builder did not exit after its job")
	}
	if outcome := <-j.outcome; outcome.err == nil {
		t.Fatal("job should have failed on this builder")
	}

	// With nothing to do, it exits after its idle time.
	started := time.Now()
	go func() { done <- NewBuildAgent(cfg).Run(context.Background()) }()
	select {
	case <-done:
		if time.Since(started) > 8*time.Second {
			t.Fatalf("idle exit took %s", time.Since(started))
		}
	case <-time.After(15 * time.Second):
		t.Fatal("idle builder did not exit")
	}

	res, _ := http.Get(master.URL + "/builders/demand")
	if res.StatusCode != 401 {
		t.Fatalf("demand without token: %d", res.StatusCode)
	}
}
