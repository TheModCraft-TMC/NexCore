package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDetectJavaVersion(t *testing.T) {
	cases := map[string]map[string]string{
		"17": {"pom.xml": "<properties><java.version>17</java.version></properties>"},
		"21": {"pom.xml": "<maven.compiler.release>21</maven.compiler.release><java.version>17</java.version>"},
		"8":  {"pom.xml": "<maven.compiler.target>1.8</maven.compiler.target>"},
		"25": {"build.gradle.kts": "java { toolchain { languageVersion = JavaLanguageVersion.of(25) } }"},
		"11": {"build.gradle": "sourceCompatibility = '11'"},
		"23": {"build.gradle.kts": "kotlin { jvmToolchain(23) }"},
		"99": {"pom.xml": "<java.version>${custom}</java.version>"}, // falls back
	}
	for want, files := range cases {
		root := t.TempDir()
		writeTree(t, root, files)
		if got := DetectJavaVersion(root, 99); strconv.Itoa(got) != want {
			t.Errorf("%v: got %d, want %s", files, got, want)
		}
	}
}

func TestSpringDetectionAndJar(t *testing.T) {
	// A Spring project with frontend tooling at the root (e.g. Vaadin/Hilla)
	// is still a Spring project.
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"pom.xml":        "<parent><artifactId>spring-boot-starter-parent</artifactId></parent>",
		"vite.config.ts": "export default {}",
		"package.json":   "{}",
	})
	if fw := DetectFramework(root); fw == nil || fw.ID != "spring-maven" || fw.NginxPreset() != "proxy" {
		t.Fatalf("detected %+v", fw)
	}
	gradle := t.TempDir()
	writeTree(t, gradle, map[string]string{"build.gradle.kts": `plugins { id("org.springframework.boot") version "3.5.0" }`})
	if fw := DetectFramework(gradle); fw == nil || fw.ID != "spring-gradle" {
		t.Fatalf("gradle detected %+v", fw)
	}
	plain := t.TempDir()
	writeTree(t, plain, map[string]string{"pom.xml": "<project/>"})
	if fw := DetectFramework(plain); fw != nil {
		t.Fatalf("non-Spring pom detected as %s", fw.ID)
	}

	writeTree(t, root, map[string]string{"target/app-1.0.jar": "jar", "target/app-1.0-plain.jar": "plain", "target/app-1.0-sources.jar": "src"})
	if jar, err := FindBootJar(root, "target"); err != nil || jar != "target/app-1.0.jar" {
		t.Fatalf("jar = %q, %v", jar, err)
	}
	writeTree(t, root, map[string]string{"target/other.jar": "jar"})
	if _, err := FindBootJar(root, "target"); err == nil {
		t.Fatal("two runnable jars accepted")
	}
	rt := Frameworks[0].Runtime(t.TempDir(), 3001)
	if rt.Command[0] != "java" || !strings.Contains(strings.Join(rt.Command, " "), "--server.port=3001") || rt.DiskCache {
		t.Fatalf("spring runtime %+v", rt)
	}
}

// fakeJRE builds a tar.gz shaped like a vendor JRE whose bin/java starts a
// static HTTP server on the --server.port it is given.
func fakeJRE(t *testing.T) []byte {
	t.Helper()
	script := "#!/bin/sh\nfor a; do case $a in --server.port=*) p=${a#*=};; esac; done\n" +
		"cd \"$(dirname \"$0\")\" && exec python3 -m http.server \"$p\" --bind 127.0.0.1\n"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "jdk-21-jre/", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: "jdk-21-jre/bin/", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: "jdk-21-jre/bin/java", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(script))})
	tw.Write([]byte(script))
	tw.WriteHeader(&tar.Header{Name: "jdk-21-jre/legal/LICENSE", Typeflag: tar.TypeSymlink, Linkname: "../bin/java"})
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// vendorServer fakes the Adoptium and Azul metadata APIs plus the download.
func vendorServer(t *testing.T, archive []byte) (*httptest.Server, *int32) {
	var downloads int32
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v3/assets/latest/21/hotspot"):
			fmt.Fprintf(w, `[{"release_name":"jdk-21","binary":{"package":{"name":"temurin.tar.gz","link":"%s/dl/temurin.tar.gz","checksum":"%s","size":%d}}}]`, srv.URL, sha(archive), len(archive))
		case r.URL.Path == "/metadata/v1/zulu/packages/":
			fmt.Fprint(w, `[{"package_uuid":"77f55901-4b37-4583-b8eb-43dcad574d64"}]`)
		case r.URL.Path == "/metadata/v1/zulu/packages/77f55901-4b37-4583-b8eb-43dcad574d64":
			fmt.Fprintf(w, `{"name":"zulu.tar.gz","download_url":"%s/dl/zulu.tar.gz","sha256_hash":"%s","size":%d}`, srv.URL, sha(archive), len(archive))
		case strings.HasPrefix(r.URL.Path, "/dl/"):
			atomic.AddInt32(&downloads, 1)
			w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	return srv, &downloads
}

func useVendorServer(t *testing.T, srv *httptest.Server) {
	oldA, oldZ, oldC := adoptiumAPI, azulAPI, httpClient
	adoptiumAPI, azulAPI, httpClient = srv.URL, srv.URL, srv.Client()
	t.Cleanup(func() { adoptiumAPI, azulAPI, httpClient = oldA, oldZ, oldC; srv.Close() })
}

func TestResolveAndEnsureJava(t *testing.T) {
	archive := fakeJRE(t)
	srv, downloads := vendorServer(t, archive)
	useVendorServer(t, srv)
	ctx := context.Background()

	temurin, err := ResolveJava(ctx, "temurin", 21, "linux-x64", "jre")
	if err != nil || temurin.SHA256 != sha(archive) || temurin.Size != int64(len(archive)) {
		t.Fatalf("temurin = %+v, %v", temurin, err)
	}
	zulu, err := ResolveJava(ctx, "zulu", 21, "linux-arm64", "jre")
	if err != nil || zulu.Vendor != "zulu" || !strings.HasSuffix(zulu.URL, "/dl/zulu.tar.gz") {
		t.Fatalf("zulu = %+v, %v", zulu, err)
	}
	if _, err := ResolveJava(ctx, "temurin", 21, "darwin-arm64", "jre"); err == nil {
		t.Fatal("unsupported platform resolved")
	}

	cache := t.TempDir()
	home, err := EnsureJava(ctx, cache, temurin)
	if err != nil || !exists(filepath.Join(home, "bin", "java")) {
		t.Fatalf("EnsureJava: %q %v", home, err)
	}
	if again, err := EnsureJava(ctx, cache, temurin); err != nil || again != home || atomic.LoadInt32(downloads) != 1 {
		t.Fatalf("cache miss: %q %v downloads=%d", again, err, *downloads)
	}

	tampered := zulu
	tampered.SHA256 = strings.Repeat("0", 64)
	if _, err := EnsureJava(ctx, t.TempDir(), tampered); err == nil {
		t.Fatal("download with wrong checksum accepted")
	}
	insecure := zulu
	insecure.URL = strings.Replace(zulu.URL, "https://", "http://", 1)
	if _, err := EnsureJava(ctx, t.TempDir(), insecure); err == nil {
		t.Fatal("plain http runtime accepted")
	}
}

func TestCheckJVMRelease(t *testing.T) {
	key, pub := testKeys(t)
	cfg := &ReplicaConfig{PublicKey: pub, Target: Target{Repository: "owner/api", Branch: "main"}}
	pkg := JavaPackage{Vendor: "zulu", Name: "jre", URL: "https://cdn.example/jre.tar.gz", SHA256: strings.Repeat("c", 64), Size: 10}
	sign := func(runtime *RuntimeSpec) SignedRelease {
		m := NewManifest(cfg.Target, "abc", "spring-maven", oneArtifact(PlatformAny, strings.Repeat("a", 64), 10))
		m.Runtime = runtime
		r, _ := SignManifest(m, key)
		return r
	}
	both := &RuntimeSpec{Kind: "java", Version: 21, Packages: map[string]JavaPackage{"linux-x64": pkg, "linux-arm64": pkg, PlatformID(): pkg}}
	if _, _, err := CheckRelease(sign(both), cfg, nil, "137"); err != nil {
		t.Fatalf("jvm release rejected on %s: %v", PlatformID(), err)
	}
	if _, _, err := CheckRelease(sign(nil), cfg, nil, ""); err == nil {
		t.Fatal("jvm release without runtime accepted")
	}
	other := &RuntimeSpec{Kind: "java", Version: 21, Packages: map[string]JavaPackage{"linux-s390x": pkg}}
	if _, _, err := CheckRelease(sign(other), cfg, nil, ""); err == nil || !strings.Contains(err.Error(), "no Java runtime for") {
		t.Fatalf("missing platform runtime: %v", err)
	}
}

// TestReplicaRunsJavaRelease drives a Spring-style release end to end: the
// replica downloads the pinned runtime over TLS, verifies it, and runs the
// jar with it behind the fake OpenResty.
func TestReplicaRunsJavaRelease(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 needed for the fake JRE")
	}
	archive := fakeJRE(t)
	vendor, _ := vendorServer(t, archive)
	useVendorServer(t, vendor)

	key, pub := testKeys(t)
	target := Target{Repository: "owner/api", Branch: "main"}
	store, _ := OpenStore(t.TempDir(), 3)
	releases := NewHub("release", 0)
	master := httptest.NewServer(NewServer(&Config{MasterToken: "tok", WebhookSecret: "s", MaxBodyBytes: 1 << 20}, NewHub("deploy", 1), releases, store, nil).Handler())
	defer master.Close()

	src := t.TempDir()
	writeTree(t, src, map[string]string{"pom.xml": "spring-boot", "target/api-1.0.jar": "jar bytes", "target/index.html": "unused"})
	incoming := store.IncomingPath()
	digest, size, err := PackPaths(src, []string{"target/api-1.0.jar"}, incoming)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := ResolveJava(context.Background(), "temurin", 21, "linux-x64", "jre")
	if err != nil {
		t.Fatal(err)
	}
	m := NewManifest(target, "feedface", "spring-maven", oneArtifact(PlatformAny, digest, size))
	m.Runtime = &RuntimeSpec{Kind: "java", Version: 21, Packages: map[string]JavaPackage{PlatformID(): pkg}}
	release, _ := SignManifest(m, key)
	if err := store.Add(release, map[string]string{digest: incoming}); err != nil {
		t.Fatal(err)
	}

	fake := filepath.Join(t.TempDir(), "openresty")
	os.WriteFile(fake, []byte("#!/bin/sh\nif [ \"$1\" = \"-t\" ]; then exit 0; fi\ntrap '' HUP\nwhile true; do sleep 1; done\n"), 0o755)
	port := freePortPair(t)
	dataDir := t.TempDir()
	cfg := &ReplicaConfig{
		MasterURL: master.URL, Token: "tok", PublicKey: pub, Target: target, Port: port,
		DataDir: dataDir, PresetsDir: "../presets", NginxDir: "../cli/nginx",
		OpenResty: fake, ConfDir: filepath.Join(t.TempDir(), "conf"),
		HealthPath: "/", ReadyTimeout: 20 * time.Second, JavaOpts: []string{"-Xmx64m"},
	}
	os.MkdirAll(filepath.Join(dataDir, "releases"), 0o755)
	replica := NewReplica(cfg)
	defer replica.runtime.Stop()

	if err := replica.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, err := http.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/java")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("app server answered %d", res.StatusCode)
	}
	site, _ := os.ReadFile(filepath.Join(cfg.ConfDir, "sites-enabled", "default"))
	if !strings.Contains(string(site), "proxy_pass         http://127.0.0.1:"+strconv.Itoa(port)) || strings.Contains(string(site), "body_filter_by_lua") {
		t.Fatalf("spring nginx config wrong:\n%s", site)
	}
	entries, _ := os.ReadDir(filepath.Join(dataDir, "runtimes"))
	if len(entries) != 1 {
		t.Fatalf("runtime cache has %d entries", len(entries))
	}
}

// TestRealVendorRuntimes downloads real JREs. Opt in: NEXCORE_NETWORK_TESTS=1.
func TestRealVendorRuntimes(t *testing.T) {
	if os.Getenv("NEXCORE_NETWORK_TESTS") != "1" {
		t.Skip("set NEXCORE_NETWORK_TESTS=1 to download real runtimes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for _, c := range []struct{ vendor, platform string }{{"temurin", "linux-x64"}, {"zulu", "linux-arm64"}} {
		pkg, err := ResolveJava(ctx, c.vendor, 21, c.platform, "jre")
		if err != nil {
			t.Fatal(err)
		}
		home, err := EnsureJava(ctx, t.TempDir(), pkg)
		if err != nil {
			t.Fatalf("%s %s: %v", c.vendor, c.platform, err)
		}
		t.Logf("%s %s: %s -> %s", c.vendor, c.platform, pkg.Name, home)
	}
	_ = io.Discard
}
