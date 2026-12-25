package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// GitHub's source tarballs leave submodule directories empty. The master,
// which holds the GitHub token, fills them in before handing the source to
// builders: for every entry in .gitmodules it asks GitHub for the commit the
// superproject pins at that path, downloads that repository at that commit,
// and recurses into its own submodules. Builders still never contact GitHub.

const maxSubmoduleDepth = 5

type submodule struct{ name, path, url string }

var (
	gitmodulesSection = regexp.MustCompile(`^\s*\[submodule\s+"([^"]+)"\]\s*$`)
	gitmodulesValue   = regexp.MustCompile(`^\s*(path|url)\s*=\s*(.+?)\s*$`)
)

func parseGitmodules(raw []byte) []submodule {
	var mods []submodule
	var current *submodule
	for _, line := range strings.Split(string(raw), "\n") {
		if m := gitmodulesSection.FindStringSubmatch(line); m != nil {
			mods = append(mods, submodule{name: m[1]})
			current = &mods[len(mods)-1]
			continue
		}
		if m := gitmodulesValue.FindStringSubmatch(line); m != nil && current != nil {
			if m[1] == "path" {
				current.path = m[2]
			} else {
				current.url = m[2]
			}
		}
	}
	return mods
}

// submoduleRepository resolves a .gitmodules url (absolute or relative to the
// superproject) to a GitHub owner/repo.
func submoduleRepository(rawURL, superproject string) (string, error) {
	if strings.HasPrefix(rawURL, "./") || strings.HasPrefix(rawURL, "../") {
		base, _ := url.Parse("https://github.com/" + superproject + "/")
		ref, err := url.Parse(rawURL)
		if err != nil {
			return "", err
		}
		rawURL = base.ResolveReference(ref).String()
	}
	if repo := NormalizeRepository(rawURL); repo != "" {
		return repo, nil
	}
	return "", fmt.Errorf("only GitHub submodules are supported, not %q", rawURL)
}

// safeSubmodulePath rejects paths that would leave the repository.
func safeSubmodulePath(p string) (string, error) {
	clean := path.Clean(strings.TrimSpace(p))
	if p == "" || clean == "." || path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "\\") {
		return "", fmt.Errorf("unsafe submodule path %q", p)
	}
	return clean, nil
}

// submoduleCommit asks GitHub which commit repository@ref pins at path.
func (o *Orchestrator) submoduleCommit(ctx context.Context, repository, ref, subPath string) (string, error) {
	segments := strings.Split(subPath, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	res, err := o.github(ctx, "/repos/"+repository+"/contents/"+strings.Join(segments, "/")+"?ref="+url.QueryEscape(ref), "application/vnd.github+json")
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var entry struct {
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&entry); err != nil {
		return "", err
	}
	if entry.Type != "submodule" || !commitSHA.MatchString(entry.SHA) {
		return "", fmt.Errorf("%s is listed in .gitmodules but is not a submodule in %s@%s", subPath, repository, short(ref))
	}
	return entry.SHA, nil
}

// AddSubmodules fills the submodules of repository@ref into dir, recursively.
// It returns how many were added.
func (o *Orchestrator) AddSubmodules(ctx context.Context, repository, ref, dir string, depth int) (int, error) {
	raw, err := os.ReadFile(filepath.Join(dir, ".gitmodules"))
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if depth >= maxSubmoduleDepth {
		return 0, fmt.Errorf("submodules nested deeper than %d levels", maxSubmoduleDepth)
	}
	added := 0
	for _, mod := range parseGitmodules(raw) {
		subPath, err := safeSubmodulePath(mod.path)
		if err != nil {
			return added, err
		}
		subRepo, err := submoduleRepository(mod.url, repository)
		if err != nil {
			return added, fmt.Errorf("submodule %s: %w", subPath, err)
		}
		commit, err := o.submoduleCommit(ctx, repository, ref, subPath)
		if err != nil {
			return added, fmt.Errorf("submodule %s: %w", subPath, err)
		}
		dest := filepath.Join(dir, filepath.FromSlash(subPath))
		if !inside(dir, dest) {
			return added, fmt.Errorf("unsafe submodule path %q", mod.path)
		}
		if entries, err := os.ReadDir(dest); err == nil && len(entries) > 0 {
			return added, fmt.Errorf("submodule path %s is not empty in the source", subPath)
		}
		if info, err := os.Lstat(dest); err == nil && !info.IsDir() {
			return added, fmt.Errorf("submodule path %s is not a directory in the source", subPath)
		}

		staging, err := os.MkdirTemp(filepath.Dir(dir), ".submodule-")
		if err != nil {
			return added, err
		}
		archive := filepath.Join(staging, "source.tar.gz")
		err = o.FetchSource(ctx, Target{Repository: subRepo}, commit, archive)
		if err == nil {
			err = Extract(archive, filepath.Join(staging, "src"))
		}
		var subRoot string
		if err == nil {
			subRoot, err = singleRoot(filepath.Join(staging, "src"))
		}
		if err == nil {
			os.Remove(dest)
			if err = os.MkdirAll(filepath.Dir(dest), 0o755); err == nil {
				err = os.Rename(subRoot, dest)
			}
		}
		os.RemoveAll(staging)
		if err != nil {
			return added, fmt.Errorf("submodule %s (%s@%s): %w", subPath, subRepo, short(commit), err)
		}
		added++
		nested, err := o.AddSubmodules(ctx, subRepo, commit, dest, depth+1)
		added += nested
		if err != nil {
			return added, fmt.Errorf("submodule %s: %w", subPath, err)
		}
	}
	return added, nil
}
