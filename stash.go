package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A stash is Sendkit's own copy of the files being queued or shared by QR, so
// deleting, moving or renaming the originals doesn't break the transfer. Where the
// stash is on the same disk as the source it is made of hard links: instant and
// taking no extra space. Otherwise the files are copied.
//
// Stashes live in ~/.local/share/sendkit/stash, or in a hidden .sendkit-stash folder
// at the top of another disk, so that hard links work there too. Each stash is
// removed once its job is delivered or cancelled, or its QR link expires.

const stashDirName = ".sendkit-stash"

func defaultStashRoot() string {
	if v := os.Getenv("SENDKIT_HOME"); v != "" {
		return filepath.Join(v, "stash")
	}
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return filepath.Join(dataDir(), "stash")
		}
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "sendkit", "stash")
}

func deviceOf(path string) (uint64, bool) {
	var st syscall.Stat_t
	if syscall.Stat(path, &st) != nil {
		return 0, false
	}
	return uint64(st.Dev), true
}

var stashRootsMu sync.Mutex

func stashRootsPath() string { return filepath.Join(dataDir(), "stash-roots.json") }

// stashRoots lists every folder that may hold stashes.
func stashRoots() []string {
	stashRootsMu.Lock()
	defer stashRootsMu.Unlock()
	roots := []string{defaultStashRoot()}
	var extra []string
	if b, err := os.ReadFile(stashRootsPath()); err == nil && json.Unmarshal(b, &extra) == nil {
		for _, r := range extra {
			if filepath.Base(r) == stashDirName && filepath.IsAbs(r) {
				roots = append(roots, r)
			}
		}
	}
	return roots
}

func rememberStashRoot(root string) {
	for _, r := range stashRoots() {
		if r == root {
			return
		}
	}
	stashRootsMu.Lock()
	defer stashRootsMu.Unlock()
	var extra []string
	if b, err := os.ReadFile(stashRootsPath()); err == nil {
		_ = json.Unmarshal(b, &extra)
	}
	_ = writeJSON(stashRootsPath(), append(extra, root))
}

// stashRootFor picks where to stash src: the default folder when it is on the same
// disk, otherwise a hidden folder at the top of src's disk if that is writable.
func stashRootFor(src string) string {
	def := defaultStashRoot()
	_ = os.MkdirAll(def, 0700)
	dev, ok := deviceOf(src)
	if !ok {
		return def
	}
	if d, ok := deviceOf(def); ok && d == dev {
		return def
	}
	top := src
	for {
		parent := filepath.Dir(top)
		if parent == top {
			break
		}
		if d, ok := deviceOf(parent); !ok || d != dev {
			break
		}
		top = parent
	}
	if fi, err := os.Stat(top); err != nil || !fi.IsDir() {
		return def
	}
	root := filepath.Join(top, stashDirName)
	if err := os.MkdirAll(root, 0700); err != nil {
		return def
	}
	if probe, err := os.CreateTemp(root, ".probe-"); err == nil {
		probe.Close()
		os.Remove(probe.Name())
	} else {
		return def
	}
	rememberStashRoot(root)
	return root
}

// makeStash copies paths into stashes named id, one per disk involved. It returns
// the stash folders and the stashed path for each input, in the same order.
func makeStash(id string, paths []string, progress func(copied, total int64)) ([]string, []string, error) {
	_, total, err := collect(paths)
	if err != nil {
		return nil, nil, err
	}
	dirs := map[string]bool{}
	var dirList []string
	out := make([]string, len(paths))
	cleanup := func() {
		for _, d := range dirList {
			_ = os.RemoveAll(d)
		}
	}
	var copied int64
	for i, p := range paths {
		root := stashRootFor(p)
		dir := filepath.Join(root, id)
		if !dirs[dir] {
			dirs[dir] = true
			dirList = append(dirList, dir)
		}
		dest := filepath.Join(dir, fmt.Sprint(i), filepath.Base(filepath.Clean(p)))
		out[i] = dest
		src := filepath.Clean(p)
		err := filepath.Walk(src, func(path string, fi os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if fi.IsDir() && fi.Name() == stashDirName {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(src, path)
			if err != nil {
				return err
			}
			target := filepath.Join(dest, rel)
			if fi.IsDir() {
				return os.MkdirAll(target, 0700)
			}
			if !fi.Mode().IsRegular() {
				return fmt.Errorf("special files are not sent: %s", path)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				return err
			}
			if os.Link(path, target) == nil {
				return nil
			}
			if free := freeSpace(filepath.Dir(target)); uint64(fi.Size()) > free {
				return fmt.Errorf("not enough disk space to keep a copy of %s", path)
			}
			if err := copyFile(path, target, fi); err != nil {
				return err
			}
			copied += fi.Size()
			if progress != nil {
				progress(copied, total)
			}
			return nil
		})
		if err != nil {
			cleanup()
			return nil, nil, err
		}
	}
	return dirList, out, nil
}

func copyFile(src, dst string, fi os.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err := io.CopyBuffer(out, in, make([]byte, 1<<20)); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, time.Now(), fi.ModTime())
}

// isStashDir reports whether dir is a stash Sendkit made, so nothing else is ever deleted.
func isStashDir(dir string) bool {
	dir = filepath.Clean(dir)
	parent := filepath.Dir(dir)
	name := filepath.Base(dir)
	if !(strings.HasPrefix(name, "j-") || strings.HasPrefix(name, "h-")) {
		return false
	}
	for _, r := range stashRoots() {
		if parent == filepath.Clean(r) {
			return true
		}
	}
	return false
}

func removeStash(dirs []string) {
	for _, d := range dirs {
		if isStashDir(d) {
			_ = os.RemoveAll(d)
		}
	}
}

// pruneStashes removes stashes whose job or QR link is gone or finished. A stash
// younger than ten minutes may belong to a job or link still being created.
func pruneStashes() {
	live := map[string]bool{}
	jobs, _ := listJobs()
	for _, j := range jobs {
		if j.State != "complete" && j.State != "cancelled" {
			for _, d := range j.Stash {
				live[filepath.Clean(d)] = true
			}
		}
	}
	for _, h := range listHandoffs() {
		if h.live() {
			for _, d := range h.Stash {
				live[filepath.Clean(d)] = true
			}
		}
	}
	for _, root := range stashRoots() {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			dir := filepath.Join(root, e.Name())
			if live[dir] || !isStashDir(dir) {
				continue
			}
			if fi, err := os.Stat(dir); err == nil && time.Since(fi.ModTime()) > 10*time.Minute {
				_ = os.RemoveAll(dir)
			} else if errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
	}
}
