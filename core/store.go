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

// Store keeps the last N signed packages per target on disk. It is the
// "registry" replicas pull from.
type Store struct {
	dir       string
	retention int

	mu       sync.RWMutex
	byID     map[string]SignedRelease
	byTarget map[string][]SignedRelease // ordered by sequence, oldest first
}

func OpenStore(dir string, retention int) (*Store, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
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
	return s, nil
}

func (s *Store) ArtifactPath(id string) string { return filepath.Join(s.dir, id+".tar.gz") }
func (s *Store) metadataPath(id string) string { return filepath.Join(s.dir, id+".json") }

// IncomingPath returns a temporary file path inside the store directory, so
// Add can rename it into place atomically.
func (s *Store) IncomingPath() string {
	b := make([]byte, 8)
	rand.Read(b)
	return filepath.Join(s.dir, ".incoming-"+hex.EncodeToString(b))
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
	manifestBytes, err := base64.StdEncoding.DecodeString(release.Manifest)
	if err != nil {
		return SignedRelease{}, err
	}
	if err := json.Unmarshal(manifestBytes, &release.Parsed); err != nil {
		return SignedRelease{}, err
	}
	if release.Parsed.SHA256 != id || release.ID != id {
		return SignedRelease{}, fmt.Errorf("metadata does not match its file name")
	}
	if _, err := os.Stat(s.ArtifactPath(id)); err != nil {
		return SignedRelease{}, err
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
		os.Remove(s.ArtifactPath(old.ID))
		os.Remove(s.metadataPath(old.ID))
	}
	s.byTarget[key] = list
}

// Add moves a finished package from incoming into the store.
func (s *Store) Add(release SignedRelease, incoming string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.byID[release.ID]; exists {
		os.Remove(incoming)
		return nil
	}
	if err := os.Rename(incoming, s.ArtifactPath(release.ID)); err != nil {
		return err
	}
	raw, _ := json.Marshal(release)
	if err := os.WriteFile(s.metadataPath(release.ID), raw, 0o640); err != nil {
		os.Remove(s.ArtifactPath(release.ID))
		return err
	}
	s.index(release)
	s.prune(Target{release.Parsed.Repository, release.Parsed.Branch}.Key())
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
