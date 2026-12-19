package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Tailscale is the trust boundary: WireGuard authenticates every packet's source
// address, so `tailscale whois` on the remote IP identifies the calling device and
// its owner. Devices signed in to the same Tailscale account trust each other
// without pasting tokens.

type tsNode struct {
	HostName string   `json:"HostName"`
	DNSName  string   `json:"DNSName"`
	OS       string   `json:"OS"`
	IPs      []string `json:"TailscaleIPs"`
	Online   bool     `json:"Online"`
	UserID   int64    `json:"UserID"`
	Tags     []string `json:"Tags"`
}

type tsStatus struct {
	BackendState string             `json:"BackendState"`
	Self         *tsNode            `json:"Self"`
	Peer         map[string]*tsNode `json:"Peer"`
}

// Identity is the verified Tailscale owner of a remote address.
type Identity struct {
	UserID int64
	Login  string
	Node   string
	Tagged bool // a tagged device: its UserID is the tailnet's shared "tagged-devices" user, not a person
}

// Replaced in tests.
var tailscaleCmd = func(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "tailscale", args...).Output()
}

func tailscaleStatus() (*tsStatus, error) {
	b, err := tailscaleCmd("status", "--json")
	if err != nil && len(b) == 0 {
		return nil, fmt.Errorf("tailscale status: %w (is Tailscale installed and running?)", err)
	}
	var st tsStatus
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("tailscale status: %w", err)
	}
	if st.Self == nil || len(st.Self.IPs) == 0 || (st.BackendState != "" && st.BackendState != "Running") {
		return nil, fmt.Errorf("tailscale is not connected (state %q); run `tailscale up`", st.BackendState)
	}
	return &st, nil
}

func (n *tsNode) ipv4() string {
	for _, ip := range n.IPs {
		if strings.Contains(ip, ".") {
			return ip
		}
	}
	if len(n.IPs) > 0 {
		return n.IPs[0]
	}
	return ""
}

// name is the device's unique tailnet machine name, e.g. "desktop" for desktop.example.ts.net.
func (n *tsNode) name() string {
	if d := strings.TrimSuffix(n.DNSName, "."); d != "" {
		return strings.SplitN(d, ".", 2)[0]
	}
	return n.HostName
}

func (n *tsNode) matches(target string) bool {
	target = strings.ToLower(strings.TrimSuffix(target, "."))
	if target == strings.ToLower(n.name()) || target == strings.ToLower(n.HostName) || target == strings.ToLower(strings.TrimSuffix(n.DNSName, ".")) {
		return true
	}
	for _, ip := range n.IPs {
		if ip == target {
			return true
		}
	}
	return false
}

// selfTailscaleIP returns this machine's Tailscale IPv4 address.
func selfTailscaleIP() (string, error) {
	st, err := tailscaleStatus()
	if err != nil {
		return "", err
	}
	ip := st.Self.ipv4()
	if ip == "" {
		return "", fmt.Errorf("this device has no Tailscale address yet")
	}
	return ip, nil
}

func inTailnetRange(ip net.IP) bool {
	_, v4, _ := net.ParseCIDR("100.64.0.0/10")
	_, v6, _ := net.ParseCIDR("fd7a:115c:a1e0::/48")
	return ip != nil && (v4.Contains(ip) || v6.Contains(ip))
}

// Replaced in tests.
var whoisFunc = func(ip string) (Identity, error) {
	b, err := tailscaleCmd("whois", "--json", ip)
	if err != nil {
		return Identity{}, fmt.Errorf("whois %s: %w", ip, err)
	}
	var w struct {
		Node struct {
			Name string   `json:"Name"`
			User int64    `json:"User"`
			Tags []string `json:"Tags"`
		} `json:"Node"`
		UserProfile struct {
			LoginName string `json:"LoginName"`
		} `json:"UserProfile"`
	}
	if err := json.Unmarshal(b, &w); err != nil || w.Node.User == 0 {
		return Identity{}, fmt.Errorf("whois %s: unrecognised response", ip)
	}
	return Identity{UserID: w.Node.User, Login: w.UserProfile.LoginName, Node: strings.TrimSuffix(w.Node.Name, "."), Tagged: len(w.Node.Tags) > 0}, nil
}

// Replaced in tests.
var selfUserFunc = func() (int64, error) {
	st, err := tailscaleStatus()
	if err != nil {
		return 0, err
	}
	if len(st.Self.Tags) > 0 {
		// All tagged devices share one user ID, so a tagged device owns nothing: same-account
		// trust is off and other devices must pair with a token.
		return 0, nil
	}
	return st.Self.UserID, nil
}

// testClientIP makes tests' loopback clients appear to come from this tailnet address.
var testClientIP string

type cachedIdentity struct {
	id      Identity
	err     error
	expires time.Time
}

var identityCache = struct {
	sync.Mutex
	m    map[string]cachedIdentity
	self int64
}{m: map[string]cachedIdentity{}}

func remoteIdentity(req *http.Request) (Identity, error) {
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil {
		return Identity{}, err
	}
	ip := net.ParseIP(host)
	if testClientIP != "" && ip.IsLoopback() {
		ip = net.ParseIP(testClientIP)
	}
	if !inTailnetRange(ip) {
		return Identity{}, fmt.Errorf("%s is not a Tailscale address", host)
	}
	key := ip.String()
	identityCache.Lock()
	c, ok := identityCache.m[key]
	identityCache.Unlock()
	if ok && time.Now().Before(c.expires) {
		return c.id, c.err
	}
	id, err := whoisFunc(key)
	ttl := 2 * time.Minute
	if err != nil {
		ttl = 5 * time.Second
	}
	identityCache.Lock()
	identityCache.m[key] = cachedIdentity{id, err, time.Now().Add(ttl)}
	identityCache.Unlock()
	return id, err
}

func selfUser() (int64, error) {
	identityCache.Lock()
	cached := identityCache.self
	identityCache.Unlock()
	if cached != 0 {
		return cached, nil
	}
	id, err := selfUserFunc()
	if err != nil {
		return 0, err
	}
	identityCache.Lock()
	identityCache.self = id
	identityCache.Unlock()
	return id, nil
}

// sameOwner reports whether the request comes from a device on this device's own Tailscale account.
func sameOwner(req *http.Request) bool {
	id, err := remoteIdentity(req)
	if err != nil {
		return false
	}
	self, err := selfUser()
	return err == nil && self != 0 && !id.Tagged && id.UserID == self
}

// onTailnet reports whether the request comes from any device on this tailnet.
func onTailnet(req *http.Request) bool {
	_, err := remoteIdentity(req)
	return err == nil
}

// resolveListen turns "tailscale:8787" into the current Tailscale IP and validates fixed addresses.
func resolveListen(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q", listen)
	}
	if host == "tailscale" || host == "" {
		ip, err := selfTailscaleIP()
		if err != nil {
			return "", err
		}
		return net.JoinHostPort(ip, port), nil
	}
	if !tailnetHost(host) {
		return "", fmt.Errorf("receiver must bind to a Tailscale IP or loopback")
	}
	return listen, nil
}

func listenPort(s Settings) string {
	if _, port, err := net.SplitHostPort(s.Listen); err == nil && port != "" {
		return port
	}
	return "8787"
}

type taildropTarget struct {
	IP, Name string
	Offline  bool
}

// taildropTargets lists the devices that can take a Taildrop right now.
func taildropTargets() []taildropTarget {
	var out []taildropTarget
	for _, t := range taildropTargetsAll() {
		if !t.Offline {
			out = append(out, t)
		}
	}
	return out
}

// taildropTargetsAll also lists offline devices, which a queued job can wait for.
func taildropTargetsAll() []taildropTarget {
	b, err := tailscaleCmd("file", "cp", "--targets")
	if err != nil {
		return nil
	}
	var out []taildropTarget
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) < 2 || net.ParseIP(fields[0]) == nil {
			continue
		}
		// A third column (e.g. "offline; last seen …") means the device can't receive now.
		offline := len(fields) > 2 && strings.Contains(fields[2], "offline")
		out = append(out, taildropTarget{IP: fields[0], Name: fields[1], Offline: offline})
	}
	return out
}
