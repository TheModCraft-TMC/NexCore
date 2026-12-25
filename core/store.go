package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var releaseIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Store keeps the last N signed releases per target on disk. Packages are
// stored once by hash under blobs/ and shared between releases. It is the
// registry replicas pull from.
type Store struct {
	dir       string
	retention int

	mu       sync.RWMutex
	byID     map[string]SignedRelease
	byTarget map[string][]SignedRelease // ordered by sequence, oldest first
}

func OpenStore(dir string, retention int) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "blobs"), 0o750); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, retention: retention, byID: map[string]SignedRelease{}, byTarget: map[string][]SignedRelease{}}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".incoming-") {
			os.Remove(filepath.Join(dir, name))
			continue
		}
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || !releaseIDPattern.MatchString(id) {
			continue
		}
		release, err := s.readMetadata(id)
		if err != nil {
			log.Printf("[store] skipping %s: %v", name, err)
			continue
		}
		s.index(release)
	}
	for key := range s.byTarget {
		s.prune(key)
	}
	s.collectBlobs()
	return s, nil
}

// BlobPath is where the package with this SHA-256 is stored.
func (s *Store) BlobPath(sha string) string    { return filepath.Join(s.dir, "blobs", sha+".tar.gz") }
func (s *Store) metadataPath(id string) string { return filepath.Join(s.dir, id+".json") }

// IncomingPath returns a temporary file path inside the store directory, so
// Add can rename it into place atomically.
func (s *Store) IncomingPath() string {
	b := make([]byte, 8)
	rand.Read(b)
	return filepath.Join(s.dir, ".incoming-"+hex.EncodeToString(b))
}

func decodeManifest(release *SignedRelease) error {
	raw, err := base64.StdEncoding.DecodeString(release.Manifest)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, &release.Parsed)
}

func (s *Store) readMetadata(id string) (SignedRelease, error) {
	raw, err := os.ReadFile(s.metadataPath(id))
	if err != nil {
		return SignedRelease{}, err
	}
	var release SignedRelease
	if err := json.Unmarshal(raw, &release); err != nil {
		return SignedRelease{}, err
	}
	if release.ID != id {
		return SignedRelease{}, fmt.Errorf("metadata does not match its file name")
	}
	if err := decodeManifest(&release); err != nil || release.Parsed.Format != ReleaseFormat {
		return SignedRelease{}, fmt.Errorf("unsupported release metadata")
	}
	for _, a := range release.Parsed.Artifacts {
		if _, err := os.Stat(s.BlobPath(a.SHA256)); err != nil {
			return SignedRelease{}, err
		}
	}
	return release, nil
}

func (s *Store) index(release SignedRelease) {
	key := Target{release.Parsed.Repository, release.Parsed.Branch}.Key()
	s.byID[release.ID] = release
	list := append(s.byTarget[key], release)
	sort.Slice(list, func(i, j int) bool { return list[i].Parsed.Sequence < list[j].Parsed.Sequence })
	s.byTarget[key] = list
}

func (s *Store) prune(key string) {
	list := s.byTarget[key]
	for len(list) > s.retention {
		old := list[0]
		list = list[1:]
		delete(s.byID, old.ID)
		os.Remove(s.metadataPath(old.ID))
	}
	s.byTarget[key] = list
}

// collectBlobs deletes packages no retained release refers to.
func (s *Store) collectBlobs() {
	used := map[string]bool{}
	for _, release := range s.byID {
		for _, a := range release.Parsed.Artifacts {
			used[a.SHA256] = true
		}
	}
	entries, _ := os.ReadDir(filepath.Join(s.dir, "blobs"))
	for _, entry := range entries {
		if sha, ok := strings.CutSuffix(entry.Name(), ".tar.gz"); !ok || !used[sha] {
			os.Remove(filepath.Join(s.dir, "blobs", entry.Name()))
		}
	}
}

// Add stores a signed release. incoming maps each artifact's SHA-256 to the
// file holding it; the files are moved into the store.
func (s *Store) Add(release SignedRelease, incoming map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		for _, file := range incoming {
			os.Remove(file)
		}
	}()
	if _, exists := s.byID[release.ID]; exists {
		return nil
	}
	for _, a := range release.Parsed.Artifacts {
		if exists(s.BlobPath(a.SHA256)) {
			continue
		}
		file, ok := incoming[a.SHA256]
		if !ok {
			return fmt.Errorf("package %s missing", a.SHA256[:12])
		}
		if err := os.Rename(file, s.BlobPath(a.SHA256)); err != nil {
			return err
		}
	}
	raw, _ := json.Marshal(release)
	if err := os.WriteFile(s.metadataPath(release.ID), raw, 0o640); err != nil {
		return err
	}
	s.index(release)
	s.prune(Target{release.Parsed.Repository, release.Parsed.Branch}.Key())
	s.collectBlobs()
	return nil
}

func (s *Store) Latest(t Target) (SignedRelease, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	list := s.byTarget[t.Key()]
	if len(list) == 0 {
		return SignedRelease{}, false
	}
	return list[len(list)-1], true
}

func (s *Store) Get(id string) (SignedRelease, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	release, ok := s.byID[id]
	return release, ok
}
