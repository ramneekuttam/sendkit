package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type gatewayFixture struct {
	t      *testing.T
	g      *gateway
	url    string
	share  PublicShare
	secret string
}

func newGatewayFixture(t *testing.T, limits gatewayLimits, size int64, browsers, concurrent int) *gatewayFixture {
	t.Helper()
	t.Setenv("SENDKIT_HOME", t.TempDir())
	file := filepath.Join(t.TempDir(), "item.bin")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	f.Close()
	share, secret, err := stagePublic([]string{file}, time.Hour, browsers, concurrent, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	g := newGateway(publicRoot(), t.TempDir(), limits)
	server := httptest.NewServer(g.handler())
	t.Cleanup(server.Close)
	return &gatewayFixture{t: t, g: g, url: server.URL, share: share, secret: secret}
}

func (fx *gatewayFixture) do(method, path, body, from string, cookie *http.Cookie) *http.Response {
	fx.t.Helper()
	r, _ := http.NewRequest(method, fx.url+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if from != "" {
		r.Header.Set("X-Forwarded-For", from)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		fx.t.Fatal(err)
	}
	return res
}

func (fx *gatewayFixture) claim(from string) (*http.Cookie, int) {
	fx.t.Helper()
	data, _ := json.Marshal(map[string]string{"token": fx.secret})
	res := fx.do("POST", "/api/claim/"+fx.share.ID, string(data), from, nil)
	res.Body.Close()
	if len(res.Cookies()) == 0 {
		return nil, res.StatusCode
	}
	return res.Cookies()[0], res.StatusCode
}

func status(fx *gatewayFixture, method, path, from string, cookie *http.Cookie) int {
	res := fx.do(method, path, "", from, cookie)
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res.StatusCode
}

func TestVisitorAddress(t *testing.T) {
	cases := []struct{ remote, xff, want string }{
		{"203.0.113.5:4000", "", "203.0.113.5"},
		// A direct client can't choose its own address with X-Forwarded-For.
		{"203.0.113.5:4000", "198.51.100.1", "203.0.113.5"},
		// Through a local proxy (Funnel, Docker), the last entry is the real client.
		{"127.0.0.1:4000", "198.51.100.1", "198.51.100.1"},
		{"172.17.0.1:4000", "6.6.6.6, 198.51.100.1", "198.51.100.1"},
		{"172.17.0.1:4000", "not-an-ip", "172.17.0.1"},
		// One IPv6 user holds a /64.
		{"127.0.0.1:4000", "2001:db8:1:2:aaaa::1", "2001:db8:1:2::/64"},
		{"127.0.0.1:4000", "2001:db8:1:2:bbbb::9", "2001:db8:1:2::/64"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := visitor(r); got != c.want {
			t.Errorf("remote %s xff %q: got %s, want %s", c.remote, c.xff, got, c.want)
		}
	}
}

func TestGatewayClaimLimits(t *testing.T) {
	limits := defaultGatewayLimits
	limits.PerIPClaims, limits.GlobalClaims = 3, 5
	fx := newGatewayFixture(t, limits, 10, 100, 1)

	// Wrong tokens count too, so guessing is slow.
	for i := 0; i < 3; i++ {
		res := fx.do("POST", "/api/claim/"+fx.share.ID, `{"token":"bad"}`, "198.51.100.1", nil)
		res.Body.Close()
	}
	if _, code := fx.claim("198.51.100.1"); code != 429 {
		t.Fatalf("4th claim from one visitor got %d, want 429", code)
	}
	if _, code := fx.claim("198.51.100.2"); code != 204 {
		t.Fatalf("another visitor was blocked: %d", code)
	}
	fx.claim("198.51.100.3")
	if _, code := fx.claim("198.51.100.4"); code != 429 {
		t.Fatalf("claims past the global limit got %d, want 429", code)
	}

	res := fx.do("POST", "/api/claim/"+fx.share.ID, `{}`, "198.51.100.9", nil)
	res.Body.Close()
	r, _ := http.NewRequest("POST", fx.url+"/api/claim/"+fx.share.ID, strings.NewReader("token=x"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, _ = http.DefaultClient.Do(r)
	res.Body.Close()
	if res.StatusCode != 415 {
		t.Fatalf("form-encoded claim got %d, want 415", res.StatusCode)
	}
}

func TestGatewayRequestRateLimit(t *testing.T) {
	limits := defaultGatewayLimits
	limits.PerIPRequests = 5
	fx := newGatewayFixture(t, limits, 10, 1, 1)
	for i := 0; i < 5; i++ {
		if code := status(fx, "GET", "/s/"+fx.share.ID, "198.51.100.1", nil); code != 200 {
			t.Fatalf("request %d got %d", i+1, code)
		}
	}
	if code := status(fx, "GET", "/s/"+fx.share.ID, "198.51.100.1", nil); code != 429 {
		t.Fatalf("6th request got %d, want 429", code)
	}
	if code := status(fx, "GET", "/s/"+fx.share.ID, "198.51.100.2", nil); code != 200 {
		t.Fatalf("other visitor got %d", code)
	}
}

func TestGatewayDownloadLimits(t *testing.T) {
	fx := newGatewayFixture(t, defaultGatewayLimits, 1000, 2, 1)
	cookie, code := fx.claim("198.51.100.1")
	if code != 204 {
		t.Fatalf("claim %d", code)
	}
	path := "/api/download/" + fx.share.ID
	busy := func(set func(), want int, what string) {
		t.Helper()
		fx.g.mu.Lock()
		set()
		fx.g.mu.Unlock()
		if got := status(fx, "GET", path, "198.51.100.1", cookie); got != want {
			t.Fatalf("%s: got %d, want %d", what, got, want)
		}
		fx.g.mu.Lock()
		fx.g.active, fx.g.activeIP, fx.g.downloads, fx.g.served = map[string]int{}, map[string]int{}, 0, map[string]int64{}
		fx.g.mu.Unlock()
	}
	busy(func() {}, 200, "free gateway")
	busy(func() { fx.g.active[fx.share.ID] = 1 }, 429, "link's simultaneous limit")
	busy(func() { fx.g.activeIP["198.51.100.1"] = defaultGatewayLimits.PerIPDownloads }, 429, "visitor's simultaneous limit")
	busy(func() { fx.g.downloads = defaultGatewayLimits.MaxDownloads }, 429, "server-wide limit")
	busy(func() { fx.g.served[fx.share.ID] = budget(fx.share) }, 429, "link's transfer budget")

	// Finished downloads release their slots and count their bytes.
	for i := 0; i < 3; i++ {
		if got := status(fx, "GET", path, "198.51.100.1", cookie); got != 200 {
			t.Fatalf("download %d got %d", i+1, got)
		}
	}
	fx.g.mu.Lock()
	defer fx.g.mu.Unlock()
	if fx.g.downloads != 0 || len(fx.g.activeIP) != 0 || fx.g.active[fx.share.ID] != 0 || fx.g.served[fx.share.ID] != 3000 {
		t.Fatalf("slots not released or bytes not counted: downloads %d, visitors %v, link %d, served %d",
			fx.g.downloads, fx.g.activeIP, fx.g.active[fx.share.ID], fx.g.served[fx.share.ID])
	}
}

func TestGatewayDropsStalledDownload(t *testing.T) {
	limits := defaultGatewayLimits
	limits.StallTimeout = 200 * time.Millisecond
	// Larger than the socket buffers, so the server really blocks on a reader that stops.
	fx := newGatewayFixture(t, limits, 64<<20, 1, 1)
	cookie, _ := fx.claim("198.51.100.1")
	res := fx.do("GET", "/api/download/"+fx.share.ID, "", "198.51.100.1", cookie)
	defer res.Body.Close()
	time.Sleep(time.Second) // read nothing
	n, err := io.Copy(io.Discard, res.Body)
	if err == nil && n == 64<<20 {
		t.Fatal("stalled download was not dropped")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		fx.g.mu.Lock()
		free := fx.g.downloads == 0 && fx.g.active[fx.share.ID] == 0
		fx.g.mu.Unlock()
		if free {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stalled download kept its slot")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWindowLimiterBoundsMemory(t *testing.T) {
	l := newWindowLimiter(5, 0)
	now := time.Now()
	for i := 0; i < maxTrackedIPs; i++ {
		l.allow(fmt.Sprint(i), now)
	}
	if l.allow("one-more", now) {
		t.Fatal("limiter tracked more visitors than its cap")
	}
	if !l.allow("one-more", now.Add(rateLimitWindow)) {
		t.Fatal("limiter did not reset after its window")
	}
}

func TestDownloadNameIsEncoded(t *testing.T) {
	fx := newGatewayFixture(t, defaultGatewayLimits, 10, 1, 1)
	cookie, _ := fx.claim("198.51.100.1")
	res := fx.do("GET", "/api/download/"+fx.share.ID, "", "198.51.100.1", cookie)
	res.Body.Close()
	if got := res.Header.Get("Content-Disposition"); got != `attachment; filename=item.bin` {
		t.Fatalf("Content-Disposition %q", got)
	}
	if res.Header.Get("Content-Security-Policy") == "" || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("security headers missing on download")
	}
}
