package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type PublicShare struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	TokenHash   string    `json:"token_hash"`
	Expires     time.Time `json:"expires"`
	MaxBrowsers int       `json:"max_browsers"`
	Concurrent  int       `json:"concurrent"`
	Size        int64     `json:"size"`
	Revoked     bool      `json:"revoked,omitempty"`
}
type PublicSessions struct {
	Clients map[string]map[string]bool `json:"clients"`
}

func publicRoot() string               { return filepath.Join(dataDir(), "public") }
func hexHash(s string) string          { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func shareMeta(root, id string) string { return filepath.Join(root, "meta", id+".json") }
func shareBlob(root, id string) string { return filepath.Join(root, "items", id, "blob") }
func readShare(root, id string) (PublicShare, error) {
	var s PublicShare
	if len(id) != 16 || strings.Trim(id, "0123456789abcdef") != "" {
		return s, fmt.Errorf("invalid share ID")
	}
	b, err := os.ReadFile(shareMeta(root, id))
	if err != nil {
		return s, err
	}
	err = json.Unmarshal(b, &s)
	return s, err
}
func stagePublic(paths []string, ttl time.Duration, maxBrowsers, concurrent int, maxSize int64) (PublicShare, string, error) {
	if ttl < time.Minute || ttl > 7*24*time.Hour || maxBrowsers < 1 || maxBrowsers > 100 || concurrent < 1 || concurrent > maxBrowsers || maxSize < 1 || maxSize > 10<<30 {
		return PublicShare{}, "", fmt.Errorf("invalid link limits")
	}
	sources, total, err := collect(paths)
	if err != nil {
		return PublicShare{}, "", err
	}
	if total > maxSize {
		return PublicShare{}, "", fmt.Errorf("item %s exceeds link limit %s", humanSize(total), humanSize(maxSize))
	}
	id, err := randomHex(8)
	if err != nil {
		return PublicShare{}, "", err
	}
	secret, err := randomHex(32)
	if err != nil {
		return PublicShare{}, "", err
	}
	root := publicRoot()
	itemDir := filepath.Join(root, "items", id)
	if err := os.MkdirAll(itemDir, 0755); err != nil {
		return PublicShare{}, "", err
	}
	var staged string
	var name string
	if len(paths) == 1 && !sources[0].Entry.Dir && len(sources) == 1 {
		name = filepath.Base(paths[0])
		staged = filepath.Join(itemDir, "blob")
		in, e := os.Open(paths[0])
		if e != nil {
			return PublicShare{}, "", e
		}
		defer in.Close()
		out, e := os.OpenFile(staged, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return PublicShare{}, "", e
		}
		actual, e := io.Copy(out, io.LimitReader(in, maxSize+1))
		if e == nil {
			e = out.Sync()
		}
		out.Close()
		if e != nil || actual > maxSize {
			os.RemoveAll(itemDir)
			return PublicShare{}, "", fmt.Errorf("staging failed or source grew beyond limit")
		}
		total = actual
	} else {
		name = "bundle.zip"
		staged = filepath.Join(itemDir, "blob")
		if err := createZip(staged, paths); err != nil {
			os.RemoveAll(itemDir)
			return PublicShare{}, "", err
		}
		fi, e := os.Stat(staged)
		if e != nil {
			return PublicShare{}, "", e
		}
		total = fi.Size()
		if total > maxSize {
			os.RemoveAll(itemDir)
			return PublicShare{}, "", fmt.Errorf("archive exceeds link limit")
		}
	}
	// A gateway container mounts only this staged tree read-only.
	if err := os.Chmod(staged, 0444); err != nil {
		return PublicShare{}, "", err
	}
	share := PublicShare{ID: id, Name: name, TokenHash: hexHash(secret), Expires: time.Now().Add(ttl), MaxBrowsers: maxBrowsers, Concurrent: concurrent, Size: total}
	if err := writeJSON(shareMeta(root, id), share); err != nil {
		return PublicShare{}, "", err
	}
	if err := os.Chmod(filepath.Join(root, "meta"), 0755); err != nil {
		return PublicShare{}, "", err
	}
	if err := os.Chmod(shareMeta(root, id), 0444); err != nil {
		return PublicShare{}, "", err
	}
	return share, secret, nil
}

func revokeShare(id string) error {
	root := publicRoot()
	s, err := readShare(root, id)
	if err != nil {
		return err
	}
	s.Revoked = true
	if err := writeJSON(shareMeta(root, id), s); err != nil {
		return err
	}
	return os.Chmod(shareMeta(root, id), 0444)
}
func listShares() ([]PublicShare, error) {
	files, err := filepath.Glob(filepath.Join(publicRoot(), "meta", "*.json"))
	if err != nil {
		return nil, err
	}
	var shares []PublicShare
	for _, f := range files {
		s, err := readShare(publicRoot(), strings.TrimSuffix(filepath.Base(f), ".json"))
		if err == nil {
			shares = append(shares, s)
		}
	}
	return shares, nil
}
func prunePublic() (int, error) {
	shares, err := listShares()
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, s := range shares {
		if s.Revoked || time.Now().After(s.Expires) {
			if err := os.RemoveAll(filepath.Join(publicRoot(), "items", s.ID)); err != nil {
				return removed, err
			}
			removed++
		}
	}
	return removed, nil
}

func createPublicLink(paths []string, s Settings, ttl time.Duration, browsers, concurrent int, maxBytes int64) error {
	if s.PublicURL == "" {
		return fmt.Errorf("public URL not configured; run `send link url https://your-funnel-host` after setting up the isolated gateway")
	}
	if t, err := openTerminal(); err == nil {
		defer t.close()
		for {
			_, total, e := collect(paths)
			if e != nil {
				return e
			}
			summary := fmt.Sprintf("PUBLIC LINK · %d items · %s\nExpires: %s · Browsers: %d · Simultaneous: %d · Max: %s\nOnly a staged copy will be accessible.", len(paths), humanSize(total), ttl, browsers, concurrent, humanSize(maxBytes))
			i, e := t.choose(summary, []string{"Create link", "Settings", "Cancel"})
			if e != nil {
				return e
			}
			if i == 2 {
				return fmt.Errorf("cancelled")
			}
			if i == 0 {
				break
			}
			setting, e := t.choose("Public link settings", []string{"Expiry (e.g. 1h, 30m)", "Maximum enrolled browsers", "Simultaneous downloads", "Maximum item bytes"})
			if e != nil {
				return e
			}
			value, e := promptLine(t, "New value:")
			if e != nil {
				return e
			}
			switch setting {
			case 0:
				d, e := time.ParseDuration(value)
				if e != nil {
					return e
				}
				ttl = d
			case 1:
				n, e := strconv.Atoi(value)
				if e != nil {
					return e
				}
				browsers = n
			case 2:
				n, e := strconv.Atoi(value)
				if e != nil {
					return e
				}
				concurrent = n
			case 3:
				n, e := strconv.ParseInt(value, 10, 64)
				if e != nil {
					return e
				}
				maxBytes = n
			}
		}
	}
	share, token, err := stagePublic(paths, ttl, browsers, concurrent, maxBytes)
	if err != nil {
		return err
	}
	url := handoffURL(s.PublicURL, "/s/"+share.ID+"#token="+token)
	fmt.Printf("Share %s · %s · expires %s\nEnrolled browsers: %d · simultaneous: %d\nLink: %s\nRevoke: send link revoke %s\n", share.ID, share.Name, share.Expires.Format(time.RFC822), browsers, concurrent, url, share.ID)
	fmt.Print(qrText(url))
	return nil
}
