package main

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Extract unpacks a gzip'd tar into dir (which must not exist yet). It only
// accepts directories, regular files, and relative symlinks that resolve inside
// dir, and refuses absolute paths, "..", and writes through symlinks, even
// though callers only extract packages whose hash matched a signed manifest.
func Extract(archive, dir string) error {
	file, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gz.Close()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}

	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(strings.TrimPrefix(header.Name, "./"))
		if name == "." {
			continue
		}
		if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("package entry %q escapes the release directory", header.Name)
		}
		target := filepath.Join(root, filepath.FromSlash(name))
		// Refuse to write through a symlink created by an earlier entry.
		if err := noSymlinkParents(root, filepath.Dir(target)); err != nil {
			return err
		}

		switch header.Typeflag {
		case tar.TypeXGlobalHeader:
			continue // GitHub tarballs start with one (it holds the commit id)
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(0o644)
			if header.Mode&0o111 != 0 {
				mode = 0o755
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, tr)
			if closeErr := out.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return err
			}
		case tar.TypeSymlink:
			link := header.Linkname
			resolved := filepath.Join(filepath.Dir(target), filepath.FromSlash(link))
			if filepath.IsAbs(link) || !inside(root, resolved) {
				return fmt.Errorf("package symlink %q -> %q escapes the release directory", header.Name, link)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(link, target); err != nil {
				return err
			}
		default:
			return fmt.Errorf("package entry %q has unsupported type %c", header.Name, header.Typeflag)
		}
	}
}

func noSymlinkParents(root, dir string) error {
	for current := dir; current != root && inside(root, current); current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("package writes through symlink %s", current)
		}
	}
	return nil
}
