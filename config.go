package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Peer struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Token   string `json:"token"`
}

type Settings struct {
	Name           string `json:"name"`
	Inbox          string `json:"inbox"`
	Listen         string `json:"listen"`
	HandoffURL     string `json:"handoff_url,omitempty"` // unused since QR moved onto the tailnet listener; kept so old configs load
	PublicURL      string `json:"public_url,omitempty"`
	Token          string `json:"token"`
	WarnBytes      int64  `json:"warn_bytes"`
	LinkTTL        string `json:"link_ttl,omitempty"`
	LinkBrowsers   int    `json:"link_browsers,omitempty"`
	LinkConcurrent int    `json:"link_concurrent,omitempty"`
	LinkMaxBytes   int64  `json:"link_max_bytes,omitempty"`
	Peers          []Peer `json:"peers"`
	QRTTL          string `json:"qr_ttl,omitempty"` // how long QR links last unless extended; default 30m
	Quiet          bool   `json:"quiet,omitempty"`  // no desktop notifications
}

const defaultQRTTL = 30 * time.Minute

func qrTTL(s Settings) time.Duration {
	if d, err := time.ParseDuration(s.QRTTL); err == nil && d >= time.Minute {
		return d
	}
	return defaultQRTTL
}

func dataDir() string {
	if v := os.Getenv("SENDKIT_HOME"); v != "" {
		return v
	}
	d, err := os.UserConfigDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "sendkit")
	}
	return filepath.Join(d, "sendkit")
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func writeJSON(path string, v any) error { return writeJSONFile(path, v, true) }

// writeJSONFile replaces path atomically; durable also flushes it to disk first.
func writeJSONFile(path string, v any, durable bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(0600); err == nil {
		_, err = tmp.Write(b)
	}
	if err == nil && durable {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func readConfig() (Settings, error) {
	var s Settings
	b, err := os.ReadFile(filepath.Join(dataDir(), "config.json"))
	if err != nil {
		return s, fmt.Errorf("run `send setup` first: %w", err)
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, err
	}
	return s, nil
}

func saveConfig(s Settings) error { return writeJSON(filepath.Join(dataDir(), "config.json"), s) }

func setup(name, inbox, listen string) error {
	s, err := readConfig()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if name == "" {
		name = s.Name
	}
	if name == "" {
		if st, err := tailscaleStatus(); err == nil {
			name = st.Self.name()
		} else {
			name, _ = os.Hostname()
		}
	}
	if inbox == "" {
		inbox = s.Inbox
	}
	if inbox == "" {
		home, _ := os.UserHomeDir()
		inbox = filepath.Join(home, "Incoming")
	}
	inbox, err = filepath.Abs(inbox)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(inbox, 0700); err != nil {
		return err
	}
	if s.Token == "" {
		s.Token, err = randomHex(32)
		if err != nil {
			return err
		}
	}
	if listen == "" {
		listen = "tailscale:8787"
	}
	if host, _, err := net.SplitHostPort(listen); err != nil || (host != "tailscale" && !tailnetHost(host)) {
		return fmt.Errorf("listen must be tailscale:PORT, a Tailscale IP, or loopback")
	}
	s.Name, s.Inbox, s.Listen = name, inbox, listen
	if s.WarnBytes == 0 {
		s.WarnBytes = 2 << 30
	}
	if s.LinkTTL == "" {
		s.LinkTTL = "1h"
	}
	if s.LinkBrowsers == 0 {
		s.LinkBrowsers = 5
	}
	if s.LinkConcurrent == 0 {
		s.LinkConcurrent = 2
	}
	if s.LinkMaxBytes == 0 {
		s.LinkMaxBytes = 1 << 30
	}
	if err := saveConfig(s); err != nil {
		return err
	}
	fmt.Printf("Configured %s. Inbox: %s\nReceiver: %s\n", s.Name, s.Inbox, s.Listen)
	if _, err := resolveListen(listen); err != nil {
		fmt.Println("Warning:", err)
	}
	return nil
}

func tailnetHost(host string) bool {
	if host == "127.0.0.1" || host == "::1" || host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return inTailnetRange(ip)
	}
	return strings.HasSuffix(strings.ToLower(host), ".ts.net")
}
func publicBase(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" || !strings.HasSuffix(strings.ToLower(u.Hostname()), ".ts.net") {
		return "", fmt.Errorf("public URL must be an HTTPS Tailscale Funnel hostname")
	}
	return strings.TrimRight(raw, "/"), nil
}

func normalizePeerAddress(address string) (string, error) {
	if !strings.HasPrefix(address, "http://") {
		address = "http://" + address
	}
	if strings.Contains(address, "@") || strings.Contains(address, "?") || strings.Contains(address, "#") {
		return "", fmt.Errorf("invalid peer address")
	}
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || !tailnetHost(u.Hostname()) {
		return "", fmt.Errorf("peer must use a Tailscale address")
	}
	if u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), "8787")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// addPeer pairs with a device on a different Tailscale account. Devices on the
// same account find and trust each other automatically and need no pairing.
func addPeer(name, address, token string) error {
	if name == "" || address == "" || len(token) < 32 {
		return fmt.Errorf("peer needs a name, an address, and the receiver's token")
	}
	address, err := normalizePeerAddress(address)
	if err != nil {
		return err
	}
	s, err := readConfig()
	if err != nil {
		return err
	}
	if token == s.Token {
		return fmt.Errorf("that is this device's own token; run `send identity` on the other device")
	}
	if st, err := tailscaleStatus(); err == nil {
		u, _ := url.Parse(address)
		if st.Self.matches(u.Hostname()) || strings.EqualFold(name, st.Self.name()) {
			return fmt.Errorf("%s is this device; add the other device instead", u.Hostname())
		}
	}
	for _, p := range s.Peers {
		if strings.EqualFold(p.Name, name) {
			return fmt.Errorf("peer %q already exists; remove it first with `send peer remove %s`", name, name)
		}
	}
	s.Peers = append(s.Peers, Peer{Name: name, Address: address, Token: token})
	return saveConfig(s)
}

func removePeer(name string) error {
	s, err := readConfig()
	if err != nil {
		return err
	}
	kept := s.Peers[:0]
	for _, p := range s.Peers {
		if !strings.EqualFold(p.Name, name) {
			kept = append(kept, p)
		}
	}
	if len(kept) == len(s.Peers) {
		return fmt.Errorf("no paired peer named %q", name)
	}
	s.Peers = kept
	return saveConfig(s)
}
