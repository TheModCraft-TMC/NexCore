package main

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Java runtimes are never baked into images. The master resolves an exact
// JDK (to build) and JREs (one per replica platform) from the vendors'
// metadata APIs, and records each JRE's URL, SHA-256 and size in the signed
// manifest. Replicas download the JRE for their platform and accept it only
// if it matches. A Spring Boot jar is platform independent, so one build
// serves amd64 and arm64 replicas alike.

// JavaPackage is one vendor archive, pinned by hash.
type JavaPackage struct {
	Vendor string `json:"vendor"`
	Name   string `json:"name"`
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// RuntimeSpec is the signed runtime requirement of a release.
type RuntimeSpec struct {
	Kind     string                 `json:"kind"` // "java"
	Version  int                    `json:"version"`
	Packages map[string]JavaPackage `json:"packages"` // by platform, e.g. linux-arm64
}

// PlatformJVM marks packages that run on any platform with a matching runtime.
const PlatformJVM = "jvm"

var (
	adoptiumAPI = "https://api.adoptium.net"
	azulAPI     = "https://api.azul.com"
	mavenRepo   = "https://repo.maven.apache.org/maven2"
)

var httpClient = &http.Client{Timeout: 10 * time.Minute}

// ─── Version detection ────────────────────────────────────────────────────────

var javaVersionPatterns = map[string][]*regexp.Regexp{
	"pom.xml": {
		regexp.MustCompile(`<maven\.compiler\.release>\s*(\d+)\s*<`),
		regexp.MustCompile(`<java\.version>\s*(?:1\.)?(\d+)\s*<`),
		regexp.MustCompile(`<release>\s*(\d+)\s*</release>`),
		regexp.MustCompile(`<maven\.compiler\.target>\s*(?:1\.)?(\d+)\s*<`),
	},
	"build.gradle": {
		regexp.MustCompile(`JavaLanguageVersion\.of\(\s*(\d+)\s*\)`),
		regexp.MustCompile(`jvmToolchain\(\s*(\d+)\s*\)`),
		regexp.MustCompile(`JavaVersion\.VERSION_(?:1_)?(\d+)`),
		regexp.MustCompile(`(?:source|target)Compatibility\s*=\s*['"]?(?:1\.)?(\d+)`),
	},
}

// DetectJavaVersion reads the Java release a project targets from pom.xml or
// build.gradle(.kts), falling back to fallback.
func DetectJavaVersion(root string, fallback int) int {
	files := map[string]string{
		"pom.xml":          "pom.xml",
		"build.gradle":     "build.gradle",
		"build.gradle.kts": "build.gradle",
	}
	for _, name := range []string{"pom.xml", "build.gradle.kts", "build.gradle"} {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			continue
		}
		for _, pattern := range javaVersionPatterns[files[name]] {
			if m := pattern.FindSubmatch(raw); m != nil {
				if v, err := strconv.Atoi(string(m[1])); err == nil && v >= 8 && v < 100 {
					return v
				}
			}
		}
	}
	return fallback
}

// ─── Vendor resolution ────────────────────────────────────────────────────────

func vendorArch(platform string) (string, error) {
	switch platform {
	case "linux-x64":
		return "x64", nil
	case "linux-arm64":
		return "aarch64", nil
	}
	return "", fmt.Errorf("no Java runtime builds for platform %s", platform)
}

func getJSON(ctx context.Context, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	res, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned HTTP %d", req.URL.Host, res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out)
}

// ResolveJava finds the newest GA archive of the given vendor, Java feature
// version, platform and kind ("jre" or "jdk").
func ResolveJava(ctx context.Context, vendor string, version int, platform, kind string) (JavaPackage, error) {
	arch, err := vendorArch(platform)
	if err != nil {
		return JavaPackage{}, err
	}
	var pkg JavaPackage
	switch vendor {
	case "temurin":
		var assets []struct {
			ReleaseName string `json:"release_name"`
			Binary      struct {
				Package struct {
					Name     string `json:"name"`
					Link     string `json:"link"`
					Checksum string `json:"checksum"`
					Size     int64  `json:"size"`
				} `json:"package"`
			} `json:"binary"`
		}
		q := url.Values{"architecture": {arch}, "image_type": {kind}, "os": {"linux"}, "vendor": {"eclipse"}}
		if err := getJSON(ctx, fmt.Sprintf("%s/v3/assets/latest/%d/hotspot?%s", adoptiumAPI, version, q.Encode()), &assets); err != nil {
			return JavaPackage{}, fmt.Errorf("temurin %d %s %s: %w", version, kind, platform, err)
		}
		if len(assets) == 0 {
			return JavaPackage{}, fmt.Errorf("temurin has no Java %d %s for %s", version, kind, platform)
		}
		p := assets[0].Binary.Package
		pkg = JavaPackage{Vendor: vendor, Name: p.Name, URL: p.Link, SHA256: p.Checksum, Size: p.Size}
	case "zulu":
		q := url.Values{
			"java_version": {strconv.Itoa(version)}, "os": {"linux-glibc"}, "arch": {arch},
			"archive_type": {"tar.gz"}, "java_package_type": {kind}, "javafx_bundled": {"false"},
			"crac_supported": {"false"}, "latest": {"true"}, "release_status": {"ga"},
			"availability_types": {"CA"}, "certifications": {"tck"}, "page": {"1"}, "page_size": {"1"},
		}
		var list []struct {
			UUID string `json:"package_uuid"`
		}
		if err := getJSON(ctx, azulAPI+"/metadata/v1/zulu/packages/?"+q.Encode(), &list); err != nil {
			return JavaPackage{}, fmt.Errorf("zulu %d %s %s: %w", version, kind, platform, err)
		}
		if len(list) == 0 || !regexp.MustCompile(`^[0-9a-f-]{36}$`).MatchString(list[0].UUID) {
			return JavaPackage{}, fmt.Errorf("zulu has no Java %d %s for %s", version, kind, platform)
		}
		var detail struct {
			Name   string `json:"name"`
			URL    string `json:"download_url"`
			SHA256 string `json:"sha256_hash"`
			Size   int64  `json:"size"`
		}
		if err := getJSON(ctx, azulAPI+"/metadata/v1/zulu/packages/"+list[0].UUID, &detail); err != nil {
			return JavaPackage{}, fmt.Errorf("zulu package: %w", err)
		}
		pkg = JavaPackage{Vendor: vendor, Name: detail.Name, URL: detail.URL, SHA256: detail.SHA256, Size: detail.Size}
	default:
		return JavaPackage{}, fmt.Errorf("unknown Java distribution %q (use temurin or zulu)", vendor)
	}
	if err := pkg.Validate(); err != nil {
		return JavaPackage{}, fmt.Errorf("%s returned an unusable package: %w", vendor, err)
	}
	return pkg, nil
}

func (p JavaPackage) Validate() error {
	u, err := url.Parse(p.URL)
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "":
		return fmt.Errorf("package URL must be https")
	case !releaseIDPattern.MatchString(strings.ToLower(p.SHA256)):
		return fmt.Errorf("package has no SHA-256")
	case p.Size < 1 || p.Size > 1<<30:
		return fmt.Errorf("package has an invalid size")
	}
	return nil
}

// ─── Verified download cache ──────────────────────────────────────────────────

func download(ctx context.Context, rawURL, file string, h hash.Hash, wantHex string, size, maxSize int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	res, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", req.URL.Host, res.StatusCode)
	}
	out, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	// The pinned hash is the integrity check. Vendor-reported sizes can be
	// approximate (Azul's are), so size only caps the download.
	limit := maxSize
	if size > 0 {
		limit = size + size/20 + 1<<20
	}
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(res.Body, limit+1))
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err == nil && (n > limit || hex.EncodeToString(h.Sum(nil)) != strings.ToLower(wantHex)) {
		err = fmt.Errorf("download %s does not match its pinned checksum", filepath.Base(req.URL.Path))
	}
	if err != nil {
		os.Remove(file)
	}
	return err
}

// unpackCached downloads and unpacks an archive once into cacheDir/<key> and
// returns the single top-level directory inside it.
func unpackCached(ctx context.Context, cacheDir, key, rawURL string, h func() hash.Hash, wantHex string, size, maxSize int64) (string, error) {
	dir := filepath.Join(cacheDir, key)
	if top, err := os.ReadFile(filepath.Join(dir, ".complete")); err == nil {
		return filepath.Join(dir, string(top)), nil
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(cacheDir, ".staging-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	archive := filepath.Join(staging, "archive.tar.gz")
	if err := download(ctx, rawURL, archive, h(), wantHex, size, maxSize); err != nil {
		return "", err
	}
	unpacked := filepath.Join(staging, "out")
	if err := Extract(archive, unpacked); err != nil {
		return "", err
	}
	os.Remove(archive)
	entries, err := os.ReadDir(unpacked)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return "", fmt.Errorf("%s does not contain a single top-level directory", filepath.Base(rawURL))
	}
	top := entries[0].Name()
	if err := os.WriteFile(filepath.Join(unpacked, ".complete"), []byte(top), 0o644); err != nil {
		return "", err
	}
	os.RemoveAll(dir)
	if err := os.Rename(unpacked, dir); err != nil {
		return "", err
	}
	return filepath.Join(dir, top), nil
}

// EnsureJava returns a verified, unpacked Java home for pkg.
func EnsureJava(ctx context.Context, cacheDir string, pkg JavaPackage) (string, error) {
	if err := pkg.Validate(); err != nil {
		return "", err
	}
	home, err := unpackCached(ctx, cacheDir, strings.ToLower(pkg.SHA256), pkg.URL, sha256.New, pkg.SHA256, pkg.Size, pkg.Size)
	if err != nil {
		return "", fmt.Errorf("java runtime %s: %w", pkg.Name, err)
	}
	if !exists(filepath.Join(home, "bin", "java")) {
		return "", fmt.Errorf("java runtime %s has no bin/java", pkg.Name)
	}
	return home, nil
}

// EnsureMaven provides Maven for projects without a Maven wrapper, verified
// against the SHA-512 published next to it on Maven Central.
func EnsureMaven(ctx context.Context, cacheDir, version string) (string, error) {
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(version) {
		return "", fmt.Errorf("invalid MAVEN_VERSION %q", version)
	}
	base := fmt.Sprintf("%s/org/apache/maven/apache-maven/%s/apache-maven-%s-bin.tar.gz", mavenRepo, version, version)
	if dir := filepath.Join(cacheDir, "maven-"+version); exists(filepath.Join(dir, ".complete")) {
		top, _ := os.ReadFile(filepath.Join(dir, ".complete"))
		return filepath.Join(dir, string(top)), nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+".sha512", nil)
	if err != nil {
		return "", err
	}
	res, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
	res.Body.Close()
	sum := strings.Fields(string(raw))
	if res.StatusCode != http.StatusOK || len(sum) == 0 || len(sum[0]) != 128 {
		return "", fmt.Errorf("maven %s: no published SHA-512", version)
	}
	return unpackCached(ctx, cacheDir, "maven-"+version, base, sha512.New, sum[0], 0, 64<<20)
}
