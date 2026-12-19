package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The public gateway is the only part of Sendkit that faces the internet, through
// Tailscale Funnel. It runs in its own locked-down container and can read nothing but
// the staged copies under --root (mounted read-only) and write nothing but enrolment
// state under --state.
//
// Abuse limits, on top of each link's own expiry, browser and simultaneous-download limits:
//
//   - open connections, all visitors            MaxConns
//   - simultaneous downloads, all visitors      MaxDownloads
//   - simultaneous downloads, one visitor       PerIPDownloads
//   - requests per minute, one visitor          PerIPRequests
//   - link claims per minute, one visitor       PerIPClaims
//   - link claims per minute, all visitors      GlobalClaims
//   - bytes served per link                     size × browsers × 3 (at least 16 MiB)
//   - a download that stalls for StallTimeout is dropped, so a slow reader can't hold a slot
//
// A "visitor" is one IPv4 address or one IPv6 /64, taken from X-Forwarded-For when the
// request comes through a local proxy (Funnel, then Docker).

type gatewayLimits struct {
	MaxConns       int
	MaxDownloads   int
	PerIPDownloads int
	PerIPRequests  int
	PerIPClaims    int
	GlobalClaims   int
	StallTimeout   time.Duration
}

var defaultGatewayLimits = gatewayLimits{
	MaxConns:       128,
	MaxDownloads:   8,
	PerIPDownloads: 2,
	PerIPRequests:  120,
	PerIPClaims:    10,
	GlobalClaims:   120,
	StallTimeout:   30 * time.Second,
}

const (
	minLinkBudget   = 16 << 20
	maxTrackedIPs   = 20000
	rateLimitWindow = time.Minute
)

type gateway struct {
	root, state string
	limits      gatewayLimits

	requests *windowLimiter
	claims   *windowLimiter

	mu        sync.Mutex
	active    map[string]int   // downloads running, by share
	activeIP  map[string]int   // downloads running, by visitor
	downloads int              // downloads running, all visitors
	served    map[string]int64 // bytes served, by share (since the gateway started)
}

func newGateway(root, state string, limits gatewayLimits) *gateway {
	return &gateway{
		root: root, state: state, limits: limits,
		requests: newWindowLimiter(limits.PerIPRequests, 0),
		claims:   newWindowLimiter(limits.PerIPClaims, limits.GlobalClaims),
		active:   map[string]int{}, activeIP: map[string]int{}, served: map[string]int64{},
	}
}

// windowLimiter counts events per key in fixed one-minute windows, with an optional
// total across all keys. When it tracks too many keys at once it refuses new ones, so a
// flood from many addresses can't exhaust memory.
type windowLimiter struct {
	mu          sync.Mutex
	perKey, all int
	start       time.Time
	total       int
	counts      map[string]int
}

func newWindowLimiter(perKey, all int) *windowLimiter {
	return &windowLimiter{perKey: perKey, all: all, counts: map[string]int{}}
}

func (l *windowLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.start) >= rateLimitWindow {
		l.start, l.total, l.counts = now, 0, map[string]int{}
	}
	n, known := l.counts[key]
	if !known && len(l.counts) >= maxTrackedIPs {
		return false
	}
	if n >= l.perKey || (l.all > 0 && l.total >= l.all) {
		return false
	}
	l.counts[key] = n + 1
	l.total++
	return true
}

// visitor identifies who sent a request, for limits and the log. Behind Funnel and Docker
// the connection comes from a local proxy, which appends the real client address as the
// last X-Forwarded-For entry; earlier entries come from the client and are ignored.
func visitor(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			parts := strings.Split(xff[len(xff)-1], ",")
			if fwd := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); fwd != nil {
				ip = fwd
			}
		}
	}
	if ip == nil {
		return host
	}
	if ip.To4() == nil {
		// One IPv6 user usually holds a whole /64.
		return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
	}
	return ip.String()
}

func publicHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
}

const publicPage = `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Download shared file</title><style>body{font:1rem system-ui;max-width:38rem;margin:4rem auto;padding:1rem;background:#111827;color:#f9fafb}button{font:inherit;padding:.8rem 1rem}#message{white-space:pre-wrap}</style><h1>Shared file</h1><p id="message">Checking link…</p><button id="download" hidden>Download</button><script src="/public.js"></script></html>`
const publicJS = `(async()=>{
 const id=location.pathname.split('/').pop(), msg=document.getElementById('message'), button=document.getElementById('download');
 const fragment=new URLSearchParams(location.hash.slice(1)), token=fragment.get('token');
 if(token){history.replaceState(null,'',location.pathname);const response=await fetch('/api/claim/'+id,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({token})});if(!response.ok){msg.textContent=response.status==429?'Too many attempts. Try again in a minute.':'Link unavailable or browser limit reached.';return;}}
 const response=await fetch('/api/info/'+id);if(!response.ok){msg.textContent='Link expired, revoked, or this browser is not enrolled.';return;}
 const info=await response.json();msg.textContent=info.name+' · '+Math.round(info.size/1048576)+' MiB · expires '+new Date(info.expires).toLocaleString();
 button.hidden=false;button.onclick=()=>{location.href='/api/download/'+id};
})().catch(()=>{document.getElementById('message').textContent='Could not open this link.'});`

func (g *gateway) sessionFile(id string) string { return filepath.Join(g.state, id+".json") }

func (g *gateway) sessions(id string) PublicSessions {
	s := PublicSessions{Clients: map[string]map[string]bool{}}
	if b, err := os.ReadFile(g.sessionFile(id)); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	if s.Clients == nil {
		s.Clients = map[string]map[string]bool{}
	}
	return s
}

func cookieValue(r *http.Request, id string) string {
	c, err := r.Cookie("sk_" + id)
	if err != nil {
		return ""
	}
	return c.Value
}

// liveShare returns the share if it exists, has not expired and was not revoked.
// readShare validates id before it is used in any path.
func (g *gateway) liveShare(id string) (PublicShare, bool) {
	s, err := readShare(g.root, id)
	return s, err == nil && !s.Revoked && time.Now().Before(s.Expires)
}

// enrolled reports whether this browser claimed the share. Call with g.mu held.
func (g *gateway) enrolled(r *http.Request, id string) bool {
	c := cookieValue(r, id)
	return c != "" && g.sessions(id).Clients[hexHash(c)] != nil
}

func budget(s PublicShare) int64 {
	b := s.Size * int64(max(s.MaxBrowsers, 1)) * 3
	return max(b, minLinkBudget)
}

func tooMany(w http.ResponseWriter, msg string) {
	w.Header().Set("Retry-After", "60")
	http.Error(w, msg, http.StatusTooManyRequests)
}

func (g *gateway) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/public.js", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, "method", 405)
			return
		}
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		fmt.Fprint(w, publicJS)
	})
	mux.HandleFunc("/s/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, "method", 405)
			return
		}
		if _, ok := g.liveShare(strings.TrimPrefix(r.URL.Path, "/s/")); !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, publicPage)
	})
	mux.HandleFunc("/api/claim/", g.claim)
	mux.HandleFunc("/api/info/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, "method", 405)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/info/")
		s, ok := g.liveShare(id)
		g.mu.Lock()
		ok = ok && g.enrolled(r, id)
		g.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			Name    string    `json:"name"`
			Size    int64     `json:"size"`
			Expires time.Time `json:"expires"`
		}{s.Name, s.Size, s.Expires})
	})
	mux.HandleFunc("/api/download/", g.download)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		publicHeaders(w)
		if !g.requests.allow(visitor(r), time.Now()) {
			tooMany(w, "too many requests")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (g *gateway) claim(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method", 405)
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		http.Error(w, "send Content-Type: application/json", 415)
		return
	}
	who := visitor(r)
	if !g.claims.allow(who, time.Now()) {
		log.Printf("claim refused (rate limit) from %s", who)
		tooMany(w, "too many attempts")
		return
	}
	// The body is tiny; don't let a client trickle it in to hold a connection.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(10 * time.Second))
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/claim/")
	s, ok := g.liveShare(id)
	if !ok || len(body.Token) != 64 || subtle.ConstantTimeCompare([]byte(hexHash(body.Token)), []byte(s.TokenHash)) != 1 {
		log.Printf("claim refused (bad link or token) from %s", who)
		http.Error(w, "link unavailable", 403)
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	sessions := g.sessions(id)
	if current := cookieValue(r, id); current != "" && sessions.Clients[hexHash(current)] != nil {
		w.WriteHeader(204)
		return
	}
	if len(sessions.Clients) >= s.MaxBrowsers {
		log.Printf("claim refused (browser limit) for %s from %s", id, who)
		http.Error(w, "browser limit reached", 403)
		return
	}
	value, err := randomHex(32)
	if err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	sessions.Clients[hexHash(value)] = map[string]bool{"enrolled": true}
	if err := writeJSON(g.sessionFile(id), sessions); err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	log.Printf("browser %d/%d enrolled for %s from %s", len(sessions.Clients), s.MaxBrowsers, id, who)
	http.SetCookie(w, &http.Cookie{Name: "sk_" + id, Value: value, Path: "/", Expires: s.Expires, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.WriteHeader(204)
}

func (g *gateway) download(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		http.Error(w, "method", 405)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/download/")
	who := visitor(r)
	s, ok := g.liveShare(id)

	g.mu.Lock()
	switch {
	case !ok || !g.enrolled(r, id):
		g.mu.Unlock()
		http.NotFound(w, r)
		return
	case g.served[id] >= budget(s):
		g.mu.Unlock()
		log.Printf("download refused (link's transfer budget used) for %s from %s", id, who)
		http.Error(w, "this link has been downloaded too many times", 429)
		return
	case g.active[id] >= s.Concurrent:
		g.mu.Unlock()
		tooMany(w, "simultaneous limit for this link reached")
		return
	case g.activeIP[who] >= g.limits.PerIPDownloads:
		g.mu.Unlock()
		tooMany(w, "too many downloads from your address")
		return
	case g.downloads >= g.limits.MaxDownloads:
		g.mu.Unlock()
		tooMany(w, "server busy, try again shortly")
		return
	}
	g.active[id]++
	g.activeIP[who]++
	g.downloads++
	g.mu.Unlock()

	out := &meteredWriter{ResponseWriter: w, rc: http.NewResponseController(w), stall: g.limits.StallTimeout}
	defer func() {
		g.mu.Lock()
		g.active[id]--
		if g.activeIP[who]--; g.activeIP[who] <= 0 {
			delete(g.activeIP, who)
		}
		g.downloads--
		g.served[id] += out.n
		g.mu.Unlock()
		log.Printf("download of %s by %s: %s sent", id, who, humanSize(out.n))
	}()

	f, err := os.Open(shareBlob(g.root, id))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(s.Name)})
	if disposition == "" {
		disposition = "attachment"
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", disposition)
	http.ServeContent(out, r, s.Name, time.Time{}, &expiryReader{ReadSeeker: f, expires: s.Expires, root: g.root, id: id})
}

// meteredWriter counts the bytes sent and keeps pushing the write deadline forward while
// data flows, so a download can take as long as it needs but a stalled one is dropped.
type meteredWriter struct {
	http.ResponseWriter
	rc    *http.ResponseController
	stall time.Duration
	n     int64
}

func (m *meteredWriter) Write(b []byte) (int, error) {
	_ = m.rc.SetWriteDeadline(time.Now().Add(m.stall))
	n, err := m.ResponseWriter.Write(b)
	m.n += int64(n)
	return n, err
}

// expiryReader stops a download in progress when its link expires or is revoked.
type expiryReader struct {
	io.ReadSeeker
	expires   time.Time
	root, id  string
	lastCheck time.Time
}

func (e *expiryReader) Read(b []byte) (int, error) {
	if !time.Now().Before(e.expires) {
		return 0, fmt.Errorf("share expired")
	}
	if time.Since(e.lastCheck) > 250*time.Millisecond {
		s, err := readShare(e.root, e.id)
		if err != nil || s.Revoked {
			return 0, fmt.Errorf("share revoked")
		}
		e.lastCheck = time.Now()
	}
	return e.ReadSeeker.Read(b)
}

// limitListener accepts at most n connections at once; the rest wait in the kernel backlog.
type limitListener struct {
	net.Listener
	slots chan struct{}
}

func (l *limitListener) Accept() (net.Conn, error) {
	l.slots <- struct{}{}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &limitedConn{Conn: c, release: func() { <-l.slots }}, nil
}

type limitedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

func runGateway(ctx context.Context, root, state, listen string, limits gatewayLimits) error {
	if root == "" || state == "" {
		return fmt.Errorf("gateway requires --root and --state")
	}
	if listen == "" {
		listen = "127.0.0.1:8899"
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	if host != "127.0.0.1" && host != "localhost" && host != "::1" && !(host == "0.0.0.0" && os.Getenv("SENDKIT_GATEWAY_CONTAINER") == "1") {
		return fmt.Errorf("gateway must bind loopback; use a restricted reverse proxy")
	}
	if limits.MaxConns < 1 || limits.MaxDownloads < 1 || limits.PerIPDownloads < 1 {
		return fmt.Errorf("gateway limits must be at least 1")
	}
	if err := os.MkdirAll(state, 0700); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	ln = &limitListener{Listener: ln, slots: make(chan struct{}, limits.MaxConns)}
	defer ln.Close()
	srv := &http.Server{
		Handler:           newGateway(root, state, limits).handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(io.Discard, "", 0), // TLS and connection noise
	}
	go func() { <-ctx.Done(); _ = srv.Shutdown(context.Background()) }()
	log.Printf("public gateway listening on %s · %d connections · %d downloads (%d per visitor) · %d requests/min per visitor",
		ln.Addr(), limits.MaxConns, limits.MaxDownloads, limits.PerIPDownloads, limits.PerIPRequests)
	return srv.Serve(ln)
}
