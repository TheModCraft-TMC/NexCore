package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ReleaseFormat versions the signed manifest. Version 2 carries one package
// per platform.
const ReleaseFormat = "nexcore-release/2"

// PlatformAny marks a package that runs on every platform: static sites, and
// Java jars (which bring a pinned runtime per platform).
const PlatformAny = "any"

// Artifact is one package of a release, pinned by hash.
type Artifact struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	// NodeModules is the Node module ABI the package was built for, when it
	// runs on Node; replicas on another Node major reject it.
	NodeModules string `json:"nodeModules,omitempty"`
}

// Manifest is signed by the master and verified by replicas. The signature
// covers the exact JSON bytes.
type Manifest struct {
	Format     string `json:"format"`
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	Module     string `json:"module,omitempty"`
	Commit     string `json:"commit"`
	Framework  string `json:"framework"`
	Sequence   int64  `json:"sequence"`
	CreatedAt  string `json:"createdAt"`
	// Artifacts maps a platform (linux-x64, linux-arm64, or "any") to its package.
	Artifacts map[string]Artifact `json:"artifacts"`
	// Runtime pins the Java runtime per replica platform (Java frameworks).
	Runtime *RuntimeSpec `json:"runtime,omitempty"`
}

// Target is what the release was built from.
func (m Manifest) Target() Target { return Target{m.Repository, m.Branch, m.Module} }

// ArtifactFor returns the package a replica on platform should run.
func (m Manifest) ArtifactFor(platform string) (Artifact, bool) {
	if a, ok := m.Artifacts[platform]; ok {
		return a, true
	}
	a, ok := m.Artifacts[PlatformAny]
	return a, ok
}

// SignedRelease is what the master stores and serves.
type SignedRelease struct {
	ID        string   `json:"id"`
	Manifest  string   `json:"manifest"`  // base64 of the signed JSON bytes
	Signature string   `json:"signature"` // base64 Ed25519 signature
	Parsed    Manifest `json:"-"`
}

// ─── Keys ─────────────────────────────────────────────────────────────────────

// GenerateKeys returns base64 DER keys (PKCS#8 private, SPKI public), the
// single-line format both the master and the Node replica accept.
func GenerateKeys() (privateB64, publicB64 string, err error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return "", "", err
	}
	publicDER, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(privateDER), base64.StdEncoding.EncodeToString(publicDER), nil
}

func ParsePrivateKey(value string) (ed25519.PrivateKey, error) {
	text := strings.TrimSpace(strings.ReplaceAll(value, `\n`, "\n"))
	var der []byte
	if block, _ := pem.Decode([]byte(text)); block != nil {
		der = block.Bytes
	} else {
		decoded, err := base64.StdEncoding.DecodeString(text)
		if err != nil {
			return nil, fmt.Errorf("RELEASE_SIGNING_KEY is neither PEM nor base64 DER")
		}
		der = decoded
	}
	key, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("RELEASE_SIGNING_KEY: %w", err)
	}
	private, ok := key.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("RELEASE_SIGNING_KEY must be an Ed25519 key")
	}
	return private, nil
}

func PublicKeyB64(private ed25519.PrivateKey) string {
	der, _ := x509.MarshalPKIXPublicKey(private.Public())
	return base64.StdEncoding.EncodeToString(der)
}

// ─── Manifest ─────────────────────────────────────────────────────────────────

// PlatformID uses Node's names (process.platform-process.arch) so replicas can
// compare it with their own.
func PlatformID() string {
	arch := runtime.GOARCH
	switch arch {
	case "amd64":
		arch = "x64"
	case "386":
		arch = "ia32"
	}
	return runtime.GOOS + "-" + arch
}

func SignManifest(m Manifest, key ed25519.PrivateKey) (SignedRelease, error) {
	bytes, err := json.Marshal(m)
	if err != nil {
		return SignedRelease{}, err
	}
	digest := sha256.Sum256(bytes)
	return SignedRelease{
		ID:        hex.EncodeToString(digest[:]),
		Manifest:  base64.StdEncoding.EncodeToString(bytes),
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(key, bytes)),
		Parsed:    m,
	}, nil
}

func VerifyRelease(r SignedRelease, public ed25519.PublicKey) (Manifest, error) {
	bytes, err := base64.StdEncoding.DecodeString(r.Manifest)
	if err != nil {
		return Manifest{}, fmt.Errorf("manifest is not base64")
	}
	signature, err := base64.StdEncoding.DecodeString(r.Signature)
	if err != nil || !ed25519.Verify(public, bytes, signature) {
		return Manifest{}, fmt.Errorf("release signature is invalid")
	}
	var m Manifest
	if err := json.Unmarshal(bytes, &m); err != nil || m.Format != ReleaseFormat {
		return Manifest{}, fmt.Errorf("unsupported release manifest")
	}
	digest := sha256.Sum256(bytes)
	if r.ID != hex.EncodeToString(digest[:]) {
		return Manifest{}, fmt.Errorf("release id does not match its manifest")
	}
	if len(m.Artifacts) == 0 {
		return Manifest{}, fmt.Errorf("release has no packages")
	}
	for platform, a := range m.Artifacts {
		if !releaseIDPattern.MatchString(a.SHA256) || a.Size < 1 {
			return Manifest{}, fmt.Errorf("release package for %s is invalid", platform)
		}
	}
	return m, nil
}

func NewManifest(t Target, commit, framework string, artifacts map[string]Artifact) Manifest {
	now := time.Now()
	return Manifest{
		Format:     ReleaseFormat,
		Repository: t.Repository,
		Branch:     t.Branch,
		Module:     t.Module,
		Commit:     commit,
		Framework:  framework,
		Sequence:   now.UnixMilli(),
		CreatedAt:  now.UTC().Format(time.RFC3339Nano),
		Artifacts:  artifacts,
	}
}

// ParsePlatform splits "linux-x64" into Go's GOOS and GOARCH.
func ParsePlatform(platform string) (goos, goarch string, err error) {
	goos, arch, ok := strings.Cut(platform, "-")
	if !ok || goos == "" {
		return "", "", fmt.Errorf("invalid platform %q", platform)
	}
	switch arch {
	case "x64":
		return goos, "amd64", nil
	case "arm64":
		return goos, "arm64", nil
	case "ia32":
		return goos, "386", nil
	}
	return "", "", fmt.Errorf("unsupported platform %q", platform)
}

// ─── Packing ──────────────────────────────────────────────────────────────────

// excluded reports paths that are never shipped: VCS data and build caches.
func excluded(rel string, isDir bool) bool {
	base := filepath.Base(rel)
	if base == ".git" || base == ".turbo" {
		return true
	}
	// Build caches: node_modules/.cache, .next/cache, dist/cache, ...
	if isDir && (base == ".cache" || (base == "cache" && isBuildDir(filepath.Dir(rel)))) {
		return true
	}
	return false
}

func isBuildDir(dir string) bool {
	switch filepath.Base(dir) {
	case ".next", "dist", ".nuxt":
		return true
	}
	return false
}

// PackPaths writes a gzip'd tar of the given paths (relative to root) and
// returns its SHA-256 and size. Symlinks are kept only when they stay inside
// root; anything else is copied as the file it points to.
func PackPaths(root string, paths []string, out string) (string, int64, error) {
	return packPaths(root, paths, out, excluded)
}

// PackSource packs a source tree completely (only .git is left out), for
// handing a repository with its submodules to builders.
func PackSource(root string, paths []string, out string) (string, int64, error) {
	return packPaths(root, paths, out, func(rel string, _ bool) bool { return filepath.Base(rel) == ".git" })
}

func packPaths(root string, paths []string, out string, skip func(rel string, isDir bool) bool) (string, int64, error) {
	file, err := os.OpenFile(out, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()

	hash := sha256.New()
	counter := &countingWriter{w: io.MultiWriter(file, hash)}
	gz := gzip.NewWriter(counter)
	tw := tar.NewWriter(gz)
	seen := map[string]bool{}

	add := func(rel string, info fs.FileInfo) error {
		if seen[rel] {
			return nil
		}
		seen[rel] = true
		full := filepath.Join(root, rel)
		link := ""
		if info.Mode()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(full)
			if err != nil {
				return err
			}
			resolved := target
			if !filepath.IsAbs(resolved) {
				resolved = filepath.Join(filepath.Dir(full), target)
			}
			if inside(root, resolved) && !filepath.IsAbs(target) {
				link = target
			} else if info, err = os.Stat(full); err != nil {
				return nil // dangling link outside the package: drop it
			} else if info.IsDir() {
				return nil // never pull outside directories into a package
			}
		}
		header, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			header.Name += "/"
		}
		header.Uid, header.Gid, header.Uname, header.Gname = 0, 0, "", ""
		header.ModTime = time.Unix(0, 0)
		header.AccessTime, header.ChangeTime = time.Time{}, time.Time{}
		header.Format = tar.FormatPAX
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if header.Typeflag == tar.TypeReg {
			src, err := os.Open(full)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, src)
			src.Close()
			return err
		}
		return nil
	}

	for _, p := range paths {
		start := filepath.Join(root, p)
		err := filepath.WalkDir(start, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			if skip(rel, d.IsDir()) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			return add(rel, info)
		})
		if err != nil {
			return "", 0, fmt.Errorf("packing %s: %w", p, err)
		}
	}
	if err := tw.Close(); err != nil {
		return "", 0, err
	}
	if err := gz.Close(); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hash.Sum(nil)), counter.n, file.Sync()
}

func inside(root, path string) bool {
	rel, err := filepath.Rel(root, filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
