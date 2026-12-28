package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestModuleTargets(t *testing.T) {
	targets, err := ParseTargets("Owner/API@main, owner/api@main#mc-api owner/api#services/web")
	if err != nil || len(targets) != 3 {
		t.Fatalf("targets %v, %v", targets, err)
	}
	for _, key := range []string{"owner/api@main", "owner/api@main#mc-api", "owner/api@main#services/web"} {
		if _, ok := targets[key]; !ok {
			t.Errorf("%s missing from %v", key, targets)
		}
	}
	for _, bad := range []string{"#", "#../x", "#/etc", "#-Dx", "#a/../b", "#a/", "#a:b", "#.git"} {
		if _, err := ParseTargets("owner/api@main" + bad); err == nil {
			t.Errorf("module %q accepted", bad)
		}
	}
}

// TestPushBuildsEveryModule: one push queues the repository and its modules of
// that branch only.
func TestPushBuildsEveryModule(t *testing.T) {
	targets, _ := ParseTargets("owner/api@main,owner/api@main#a,owner/api@main#b,owner/api@dev#a,owner/other@main#a")
	o := NewOrchestrator(&Config{Targets: targets}, nil, nil, nil)
	if !o.RequestPush(Target{Repository: "owner/api", Branch: "main"}, "push") {
		t.Fatal("push matched no target")
	}
	for key, status := range o.Status() {
		want := "idle"
		if strings.HasPrefix(key, "owner/api@main") {
			want = "queued"
		}
		if status.State != want {
			t.Errorf("%s is %s, want %s", key, status.State, want)
		}
	}
	if o.RequestPush(Target{Repository: "owner/none", Branch: "main"}, "push") {
		t.Error("unknown repository reported as building")
	}
}

// TestModuleReleasesStaySeparate: a replica only gets, and only accepts, the
// release of its own module.
func TestModuleReleasesStaySeparate(t *testing.T) {
	key, pub := testKeys(t)
	dir := t.TempDir()
	store, _ := OpenStore(dir, 1) // retention counts per module
	src := t.TempDir()
	writeTree(t, src, map[string]string{"target/app.jar": "jar"})
	a := Target{Repository: "owner/api", Branch: "main", Module: "a"}
	b := Target{Repository: "owner/api", Branch: "main", Module: "b"}
	whole := Target{Repository: "owner/api", Branch: "main"}
	byTarget := map[Target]SignedRelease{}
	for _, target := range []Target{a, b} {
		incoming := store.IncomingPath()
		digest, size, err := PackPaths(src, []string{"target/app.jar"}, incoming)
		if err != nil {
			t.Fatal(err)
		}
		release, _ := SignManifest(NewManifest(target, "feedface", "vue", oneArtifact(PlatformAny, digest, size)), key)
		if err := store.Add(release, map[string]string{digest: incoming}); err != nil {
			t.Fatal(err)
		}
		byTarget[target] = release
	}
	store, _ = OpenStore(dir, 1)
	for target, release := range byTarget {
		if latest, ok := store.Latest(target); !ok || latest.ID != release.ID {
			t.Errorf("latest of %s is wrong", target.Key())
		}
	}
	if _, ok := store.Latest(whole); ok {
		t.Error("a module release was served for the whole repository")
	}
	if _, _, err := CheckRelease(byTarget[a], &ReplicaConfig{PublicKey: pub, Target: a}, nil, ""); err != nil {
		t.Errorf("own module refused: %v", err)
	}
	for _, other := range []Target{b, whole} {
		if _, _, err := CheckRelease(byTarget[a], &ReplicaConfig{PublicKey: pub, Target: other}, nil, ""); err == nil {
			t.Errorf("release of a accepted by %s", other.Key())
		}
	}
	releases := NewHub("release", 0)
	sub := &subscriber{target: b, ch: make(chan Event, 1)}
	releases.subs[sub] = struct{}{}
	if _, notified := releases.Publish(a, nil); notified != 0 {
		t.Error("release of a announced to b")
	}
}

// TestBuilderWithoutModuleSupport: an older builder ignores the module and
// would upload another package; the master must refuse it.
func TestBuilderWithoutModuleSupport(t *testing.T) {
	store, _ := OpenStore(filepath.Join(t.TempDir(), "releases"), 3)
	for name, header := range map[string]string{"old": "", "wrong": "b", "current": "a"} {
		d := NewDispatcher("b", store, 1<<20)
		j := d.Enqueue(JobSpec{Repository: "owner/api", Branch: "main", Module: "a", Kind: "java"}, "")
		d.mu.Lock()
		j.state, j.builder, d.queue = "building", name, nil
		d.mu.Unlock()
		mux := http.NewServeMux()
		d.Routes(mux)
		req := httptest.NewRequest("POST", "/builders/jobs/"+j.spec.ID+"/result", strings.NewReader("package"))
		req.Header.Set("Authorization", "Bearer "+j.spec.Token)
		if header != "" {
			req.Header.Set("X-Nexcore-Module", header)
		}
		mux.ServeHTTP(httptest.NewRecorder(), req)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		select {
		case outcome := <-j.outcome:
			if (outcome.err == nil) != (name == "current") {
				t.Errorf("%s builder: %v", name, outcome.err)
			}
		case <-ctx.Done():
			t.Errorf("%s builder: no outcome", name)
		}
		cancel()
	}
}
