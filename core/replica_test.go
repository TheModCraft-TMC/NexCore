package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testKeys(t *testing.T) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	private, public, err := GenerateKeys()
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ParsePrivateKey(private)
	pub, err := ParsePublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return key, pub
}

func TestCheckRelease(t *testing.T) {
	key, pub := testKeys(t)
	cfg := &ReplicaConfig{PublicKey: pub, Target: Target{Repository: "owner/site", Branch: "main"}}
	mk := func(edit func(*Manifest), signer ed25519.PrivateKey) SignedRelease {
		m := NewManifest(cfg.Target, "0123456789abcdef", "vue", map[string]Artifact{PlatformID(): {SHA256: strings.Repeat("a", 64), Size: 10, NodeModules: "137"}})
		if edit != nil {
			edit(&m)
		}
		r, _ := SignManifest(m, signer)
		return r
	}
	if _, _, err := CheckRelease(mk(nil, key), cfg, nil, "137"); err != nil {
		t.Fatalf("valid release rejected: %v", err)
	}
	other, _ := testKeys(t)
	cases := map[string]SignedRelease{
		"signature is invalid": mk(nil, other),
		"not owner/site@main":  mk(func(m *Manifest) { m.Repository = "owner/evil" }, key),
		"no package for": mk(func(m *Manifest) {
			m.Artifacts = map[string]Artifact{"linux-mips": {SHA256: strings.Repeat("a", 64), Size: 1}}
		}, key),
		"unknown framework": mk(func(m *Manifest) { m.Framework = "../../etc" }, key),
		"module ABI": mk(func(m *Manifest) {
			m.Artifacts = map[string]Artifact{PlatformID(): {SHA256: strings.Repeat("a", 64), Size: 10, NodeModules: "1"}}
		}, key),
		"invalid": mk(func(m *Manifest) { m.Artifacts = map[string]Artifact{PlatformID(): {SHA256: "short", Size: 10}} }, key),
	}
	for want, release := range cases {
		if _, _, err := CheckRelease(release, cfg, nil, "137"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
	if _, _, err := CheckRelease(mk(nil, key), cfg, &replicaState{Sequence: time.Now().Add(time.Hour).UnixMilli()}, "137"); err == nil {
		t.Error("older release accepted")
	}
	swapped := mk(nil, key)
	swapped.ID = strings.Repeat("b", 64)
	if _, _, err := CheckRelease(swapped, cfg, nil, "137"); err == nil {
		t.Error("swapped id accepted")
	}
}

func TestDownloadVerified(t *testing.T) {
	data := []byte("package bytes")
	sum := sha256.Sum256(data)
	m := Artifact{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}
	file := filepath.Join(t.TempDir(), "p")
	if err := DownloadVerified(bytes.NewReader(data), file, m); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{[]byte("tampered bytes"), append(data, data...), data[:5]} {
		if err := DownloadVerified(bytes.NewReader(bad), file, m); err == nil {
			t.Errorf("%q accepted", bad)
		}
		if exists(file) {
			t.Error("rejected download left on disk")
		}
	}
}

func evilArchive(t *testing.T, entries []tar.Header) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "evil.tar.gz")
	out, _ := os.Create(file)
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	for _, h := range entries {
		h := h
		if h.Typeflag == tar.TypeReg {
			h.Size = 1
		}
		tw.WriteHeader(&h)
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte("x"))
		}
	}
	tw.Close()
	gz.Close()
	out.Close()
	return file
}

func TestExtractRejectsEscapes(t *testing.T) {
	cases := map[string][]tar.Header{
		"dotdot":        {{Name: "../evil", Typeflag: tar.TypeReg, Mode: 0o644}},
		"absolute":      {{Name: "/etc/evil", Typeflag: tar.TypeReg, Mode: 0o644}},
		"abs symlink":   {{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc"}},
		"escaping link": {{Name: "a/link", Typeflag: tar.TypeSymlink, Linkname: "../../x"}},
		"write through": {
			{Name: "dir", Typeflag: tar.TypeDir, Mode: 0o755},
			{Name: "inner", Typeflag: tar.TypeSymlink, Linkname: "dir"},
			{Name: "inner/file", Typeflag: tar.TypeReg, Mode: 0o644},
		},
		"device": {{Name: "dev", Typeflag: tar.TypeChar}},
	}
	for name, entries := range cases {
		dir := filepath.Join(t.TempDir(), "out")
		if err := Extract(evilArchive(t, entries), dir); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPackExtractRoundTrip(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{"dist/index.html": "<h1>ok</h1>", "node_modules/a/i.js": "a"})
	os.MkdirAll(filepath.Join(src, "node_modules/.bin"), 0o755)
	os.Symlink("../a/i.js", filepath.Join(src, "node_modules/.bin/a"))
	archive := filepath.Join(t.TempDir(), "p.tar.gz")
	if _, _, err := PackPaths(src, []string{"dist", "node_modules"}, archive); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "app")
	if err := Extract(archive, out); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(out, "node_modules/.bin/a"))
	if err != nil || string(raw) != "a" {
		t.Fatalf("symlink round trip: %q %v", raw, err)
	}
}

func TestRenderNginxWithRealTemplates(t *testing.T) {
	for _, fw := range Frameworks {
		rt := fw.Runtime("/nonexistent", 3001)
		conf, err := RenderNginx("../cli/nginx", "../presets", fw.NginxPreset(), "/data/r/www", 3001, rt.DiskCache)
		if err != nil {
			t.Fatalf("%s: %v", fw.ID, err)
		}
		if strings.Contains(conf, "__") && strings.Contains(conf, "__PORT__") || strings.Contains(conf, "__PRESET_BLOCK__") || strings.Contains(conf, "__OUTPUT_DIR__") {
			t.Errorf("%s: unreplaced token", fw.ID)
		}
		if !strings.Contains(conf, "127.0.0.1:3001") || !strings.Contains(conf, "root  /data/r/www;") {
			t.Errorf("%s: port or root missing", fw.ID)
		}
		if rt.DiskCache != strings.Contains(conf, "body_filter_by_lua_block") {
			t.Errorf("%s: lua block mismatch", fw.ID)
		}
		if rt.DiskCache != strings.Contains(conf, `proxy_set_header Accept-Encoding "";`) {
			t.Errorf("%s: upstream compression should be disabled only when caching HTML", fw.ID)
		}
		// A replica behind a TLS-ending proxy keeps the scheme that proxy forwards; $scheme alone is always http.
		if strings.Contains(conf, "X-Forwarded-Proto $scheme") || !strings.Contains(conf, "X-Forwarded-Proto $nexcore_forwarded_proto") {
			t.Errorf("%s: X-Forwarded-Proto must keep the forwarded scheme", fw.ID)
		}
	}
}

func freePortPair(t *testing.T) int {
	for i := 0; i < 50; i++ {
		a, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			continue
		}
		port := a.Addr().(*net.TCPAddr).Port
		b, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port+1)))
		a.Close()
		if err == nil {
			b.Close()
			return port
		}
	}
	t.Fatal("no free port pair")
	return 0
}

// TestReplicaEndToEnd publishes two signed static releases on a test master and
// checks that the replica verifies, unpacks, serves, and swaps ports.
func TestReplicaEndToEnd(t *testing.T) {
	key, pub := testKeys(t)
	dataDir := t.TempDir()
	storeDir := t.TempDir()
	target := Target{Repository: "owner/site", Branch: "main"}

	fake := filepath.Join(t.TempDir(), "openresty")
	os.WriteFile(fake, []byte("#!/bin/sh\nif [ \"$1\" = \"-t\" ]; then exit 0; fi\ntrap '' HUP\nwhile true; do sleep 1; done\n"), 0o755)

	store, _ := OpenStore(storeDir, 3)
	releases := NewHub("release", 0)
	master := httptest.NewServer(NewServer(&Config{MasterToken: "tok", WebhookSecret: "s", MaxBodyBytes: 1 << 20}, NewHub("deploy", 1), releases, store, nil).Handler())
	defer master.Close()

	publish := func(body string) {
		src := t.TempDir()
		writeTree(t, src, map[string]string{"vite.config.ts": "", "dist/index.html": body})
		incoming := store.IncomingPath()
		sha, size, err := PackPaths(src, []string{"dist"}, incoming)
		if err != nil {
			t.Fatal(err)
		}
		release, _ := SignManifest(NewManifest(target, "c0ffee"+body, "vue", oneArtifact(PlatformAny, sha, size)), key)
		if err := store.Add(release, map[string]string{sha: incoming}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}

	port := freePortPair(t)
	cfg := &ReplicaConfig{
		MasterURL: master.URL, Token: "tok", PublicKey: pub, Target: target, Port: port,
		DataDir: dataDir, PresetsDir: "../presets", NginxDir: "../cli/nginx",
		OpenResty: fake, ConfDir: filepath.Join(t.TempDir(), "conf"),
	}
	replica := NewReplica(cfg)
	replica.nodeModules = "" // static release; no ABI pin
	os.MkdirAll(filepath.Join(dataDir, "releases"), 0o755)
	defer replica.runtime.Stop()

	fetch := func(p int) string {
		res, err := http.Get("http://127.0.0.1:" + strconv.Itoa(p) + "/")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return string(raw)
	}

	publish("one")
	if err := replica.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fetch(port); got != "one" {
		t.Fatalf("first release served %q", got)
	}
	site, _ := os.ReadFile(filepath.Join(cfg.ConfDir, "sites-enabled", "default"))
	if !strings.Contains(string(site), "127.0.0.1:"+strconv.Itoa(port)) {
		t.Fatal("nginx not pointed at first port")
	}

	publish("two")
	if err := replica.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fetch(port + 1); got != "two" {
		t.Fatalf("second release served %q", got)
	}
	site, _ = os.ReadFile(filepath.Join(cfg.ConfDir, "sites-enabled", "default"))
	if !strings.Contains(string(site), "127.0.0.1:"+strconv.Itoa(port+1)) {
		t.Fatal("nginx not switched to second port")
	}
	if st := replica.readState(); st == nil || !strings.HasSuffix(st.Commit, "two") {
		t.Fatalf("state = %+v", st)
	}

	// A tampered package on the master is refused and "two" keeps serving.
	publish("three")
	latest, _ := store.Latest(target)
	os.WriteFile(store.BlobPath(latest.Parsed.Artifacts[PlatformAny].SHA256), []byte("tampered"), 0o640)
	if err := replica.Apply(context.Background()); err == nil {
		t.Fatal("tampered package accepted")
	}
	if got := fetch(port + 1); got != "two" {
		t.Fatalf("site changed after rejected package: %q", got)
	}
	if st := replica.readState(); st == nil || !strings.HasSuffix(st.Commit, "two") {
		t.Fatalf("state changed after rejected package: %+v", st)
	}
}
