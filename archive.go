package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type Entry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	Hash string `json:"hash,omitempty"` // only sent by protocol-2 senders; newer ones send it per file
	Dir  bool   `json:"dir,omitempty"`
	// Mtime identifies this version of the file (a change restarts the transfer) and is kept on the copy.
	Mtime int64 `json:"mtime,omitempty"`
}
type Source struct {
	Entry Entry
	Local string
}

func collect(paths []string) ([]Source, int64, error) {
	var out []Source
	var total int64
	seen := make(map[string]bool)
	for _, input := range paths {
		root := filepath.Clean(input)
		info, err := os.Lstat(root)
		if err != nil {
			return nil, 0, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, 0, fmt.Errorf("symlinks are not sent: %s", root)
		}
		base := filepath.Base(root)
		err = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("symlinks are not sent: %s", p)
			}
			if !fi.IsDir() && !fi.Mode().IsRegular() {
				return fmt.Errorf("special files are not sent: %s", p)
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			name := base
			if rel != "." {
				name += "/" + filepath.ToSlash(rel)
			}
			if seen[name] {
				return fmt.Errorf("duplicate destination path %s", name)
			}
			seen[name] = true
			s := Source{Entry: Entry{Path: name, Size: fi.Size(), Dir: fi.IsDir()}, Local: p}
			if fi.IsDir() {
				s.Entry.Size = 0
			} else {
				s.Entry.Mtime = fi.ModTime().UnixNano()
				total += fi.Size()
			}
			out = append(out, s)
			return nil
		})
		if err != nil {
			return nil, 0, err
		}
	}
	return out, total, nil
}

func fileHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func safeName(name string) bool {
	if name == "" || strings.Contains(name, "\\") || strings.ContainsRune(name, 0) || filepath.IsAbs(name) {
		return false
	}
	for _, p := range strings.Split(name, "/") {
		if p == "" || p == "." || p == ".." {
			return false
		}
	}
	return true
}
func createZip(dest string, paths []string) error {
	sources, _, err := collect(paths)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	// Build beside the destination and rename at the end, so an interrupted build
	// never leaves a truncated archive that a resumed job would reuse.
	f, err := os.CreateTemp(filepath.Dir(dest), ".zip-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		f.Close()
		if err != nil {
			os.Remove(tmp)
		}
	}()
	zw := zip.NewWriter(f)
	for _, s := range sources {
		name := s.Entry.Path
		if s.Entry.Dir {
			name += "/"
		}
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		if fi, e := os.Stat(s.Local); e == nil {
			h.Modified = fi.ModTime()
		}
		if s.Entry.Dir || precompressed(name) {
			h.Method = zip.Store
		}
		w, e := zw.CreateHeader(h)
		if e != nil {
			err = e
			break
		}
		if !s.Entry.Dir {
			var in *os.File
			in, e = os.Open(s.Local)
			if e == nil {
				_, e = io.Copy(w, in)
				in.Close()
			}
			if e != nil {
				err = e
				break
			}
		}
	}
	if e := zw.Close(); err == nil {
		err = e
	}
	if e := f.Sync(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(tmp, dest)
	}
	return err
}

// Compressing these again costs CPU and saves almost nothing.
var precompressedExt = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".heic": true, ".heif": true, ".avif": true,
	".mp4": true, ".mov": true, ".mkv": true, ".webm": true, ".avi": true, ".m4v": true, ".3gp": true,
	".mp3": true, ".m4a": true, ".aac": true, ".ogg": true, ".opus": true, ".flac": true,
	".zip": true, ".gz": true, ".tgz": true, ".bz2": true, ".xz": true, ".zst": true, ".7z": true, ".rar": true,
	".jar": true, ".apk": true, ".docx": true, ".xlsx": true, ".pptx": true, ".odt": true, ".epub": true, ".pdf": true,
}

func precompressed(name string) bool {
	return precompressedExt[strings.ToLower(filepath.Ext(name))]
}

func prepare(j Job) ([]Source, int64, error) {
	if j.ZipMode == "" {
		return collect(j.Paths)
	}
	base := filepath.Join(dataDir(), "packages", j.ID)
	if err := os.MkdirAll(base, 0700); err != nil {
		return nil, 0, err
	}
	var paths []string
	if j.ZipMode == "together" {
		name := j.ArchiveName
		if name == "" {
			name = "bundle.zip"
		}
		if !strings.HasSuffix(strings.ToLower(name), ".zip") {
			name += ".zip"
		}
		if !safeName(name) || strings.Contains(name, "/") {
			return nil, 0, fmt.Errorf("invalid archive name")
		}
		p := filepath.Join(base, name)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			if err = createZip(p, j.Paths); err != nil {
				return nil, 0, err
			}
		}
		paths = append(paths, p)
	} else {
		for i, p := range j.Paths {
			name := fmt.Sprintf("%02d-%s.zip", i+1, filepath.Base(filepath.Clean(p)))
			out := filepath.Join(base, name)
			if _, err := os.Stat(out); os.IsNotExist(err) {
				if err = createZip(out, []string{p}); err != nil {
					return nil, 0, err
				}
			}
			paths = append(paths, out)
		}
	}
	return collect(paths)
}
