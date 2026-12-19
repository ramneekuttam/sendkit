package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newBrowserServer serves the pages to a client that appears to be a tailnet device.
func newBrowserServer(t *testing.T) *httptest.Server {
	t.Helper()
	t.Setenv("SENDKIT_HOME", t.TempDir())
	testClientIP = "100.64.0.9"
	oldWhois := whoisFunc
	whoisFunc = func(string) (Identity, error) { return Identity{UserID: 1, Node: "phone"}, nil }
	identityCache.Lock()
	identityCache.m = map[string]cachedIdentity{}
	identityCache.Unlock()
	t.Cleanup(func() { testClientIP = ""; whoisFunc = oldWhois })
	server := httptest.NewServer((&receiver{cfg: Settings{Name: "pc", Inbox: t.TempDir(), Token: testToken}}).handler())
	t.Cleanup(server.Close)
	return server
}

func get(t *testing.T, url string, headers map[string]string) (int, string, http.Header) {
	t.Helper()
	res := call(t, "GET", url, nil, headers)
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), res.Header
}

func TestBrowserPagesNeedTailnet(t *testing.T) {
	server := newBrowserServer(t)
	clip, _ := createHandoff(Handoff{Kind: "clip", Text: "hi"}, time.Minute)
	testClientIP = ""
	identityCache.Lock()
	identityCache.m = map[string]cachedIdentity{}
	identityCache.Unlock()
	if code, _, _ := get(t, server.URL+"/h/clip/"+clip.Code, nil); code != 403 {
		t.Fatalf("non-tailnet client got %d", code)
	}
}

func TestClipEscapedAndExpires(t *testing.T) {
	server := newBrowserServer(t)
	clip, err := createHandoff(Handoff{Kind: "clip", Text: "a <b> literal"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	code, body, h := get(t, server.URL+"/h/clip/"+clip.Code, nil)
	if code != 200 || strings.Contains(body, "<b> literal") || !strings.Contains(h.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("clip page unsafe: %d", code)
	}
	if code, body, _ := get(t, server.URL+"/h/api/clip/"+clip.Code, nil); code != 200 || body != "a <b> literal" {
		t.Fatalf("api %d %q", code, body)
	}
	closeHandoff(clip.Code)
	if code, _, _ := get(t, server.URL+"/h/clip/"+clip.Code, nil); code != 404 {
		t.Fatalf("closed clip still served: %d", code)
	}
}

func TestQROfferDownloadAndRange(t *testing.T) {
	server := newBrowserServer(t)
	file := filepath.Join(t.TempDir(), "photo café.jpg")
	os.WriteFile(file, []byte("0123456789"), 0600)
	h, err := createOffer([]string{file}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if code, body, _ := get(t, server.URL+"/h/get/"+h.Code, nil); code != 200 || !strings.Contains(body, "photo café.jpg") {
		t.Fatalf("page %d", code)
	}
	code, body, hdr := get(t, server.URL+"/h/get/"+h.Code+"/dl", nil)
	if code != 200 || body != "0123456789" || !strings.Contains(hdr.Get("Content-Disposition"), "attachment") {
		t.Fatalf("download %d %q %q", code, body, hdr.Get("Content-Disposition"))
	}
	if code, body, _ := get(t, server.URL+"/h/get/"+h.Code+"/dl", map[string]string{"Range": "bytes=5-"}); code != 206 || body != "56789" {
		t.Fatalf("resume %d %q", code, body)
	}
	if h, _ := loadHandoff(h.Code); h.Downloads != 1 {
		t.Fatalf("downloads %d", h.Downloads)
	}
	// Folders are packed into a ZIP.
	dir := filepath.Join(t.TempDir(), "album")
	os.MkdirAll(dir, 0700)
	os.WriteFile(filepath.Join(dir, "a.jpg"), []byte("a"), 0600)
	z, err := createOffer([]string{dir}, time.Minute)
	if err != nil || zipName(z) != "album.zip" {
		t.Fatalf("zip offer %v %q", err, z.Name)
	}
	if code, body, _ := get(t, server.URL+"/h/get/"+z.Code+"/dl", nil); code != 200 || !strings.HasPrefix(body, "PK") {
		t.Fatalf("zip download %d %q", code, body)
	}
}

func TestBrowserUpload(t *testing.T) {
	server := newBrowserServer(t)
	dest := t.TempDir()
	os.WriteFile(filepath.Join(dest, "note.txt"), []byte("existing"), 0600)
	h, _ := createHandoff(Handoff{Kind: "upload", Dest: dest, MaxBytes: 30}, time.Minute)
	put := func(name, body string) int {
		res := call(t, "PUT", server.URL+"/h/put/"+h.Code+"/file?name="+name, strings.NewReader(body), nil)
		res.Body.Close()
		return res.StatusCode
	}
	if code := put("note.txt", "hello"); code != 200 {
		t.Fatalf("upload %d", code)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "note.txt")); string(b) != "existing" {
		t.Fatal("existing file overwritten")
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "note (1).txt")); string(b) != "hello" {
		t.Fatal("upload not saved alongside")
	}
	if code := put("trip/day1/a.jpg", "aa"); code != 200 {
		t.Fatalf("folder upload %d", code)
	}
	if code := put("trip/b.jpg", "bb"); code != 200 {
		t.Fatalf("folder upload %d", code)
	}
	if _, err := os.Stat(filepath.Join(dest, "trip", "day1", "a.jpg")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, "trip", "b.jpg")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"../evil", "/etc/passwd", ".sendkit-upload-x", "a/../../b"} {
		if code := put(bad, "x"); code != 400 {
			t.Fatalf("%q accepted: %d", bad, code)
		}
	}
	if code := put("big.bin", strings.Repeat("x", 40)); code != 413 {
		t.Fatalf("over-limit upload got %d", code)
	}
	stored, _ := loadHandoff(h.Code)
	if len(stored.Received) != 3 || stored.ReceivedBytes != 9 {
		t.Fatalf("received %v %d", stored.Received, stored.ReceivedBytes)
	}
	leftovers, _ := filepath.Glob(filepath.Join(dest, ".sendkit-upload-*"))
	if len(leftovers) != 0 {
		t.Fatal("temporary upload files left behind")
	}
	var saved map[string]string
	res := call(t, "PUT", server.URL+"/h/put/"+h.Code+"/file?name=x.txt", strings.NewReader("x"), nil)
	json.NewDecoder(res.Body).Decode(&saved)
	res.Body.Close()
	if saved["saved"] != "x.txt" {
		t.Fatalf("response %v", saved)
	}
}

func TestPublicLinkScopeAndEnrollment(t *testing.T) {
	t.Setenv("SENDKIT_HOME", t.TempDir())
	file := filepath.Join(t.TempDir(), "only.txt")
	if err := os.WriteFile(file, []byte("public item"), 0600); err != nil {
		t.Fatal(err)
	}
	share, secret, err := stagePublic([]string{file}, time.Hour, 1, 1, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	g := newGateway(publicRoot(), t.TempDir(), defaultGatewayLimits)
	server := httptest.NewServer(g.handler())
	defer server.Close()
	req := func(method, path, body string, cookie *http.Cookie) *http.Response {
		t.Helper()
		r, _ := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := req("GET", "/api/download/"+share.ID, "", nil)
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatalf("unauthorized download %d", res.StatusCode)
	}
	res = req("POST", "/api/claim/"+share.ID, `{"token":"bad"}`, nil)
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatalf("wrong token %d", res.StatusCode)
	}
	data, _ := json.Marshal(map[string]string{"token": secret})
	res = req("POST", "/api/claim/"+share.ID, string(data), nil)
	res.Body.Close()
	if res.StatusCode != 204 || len(res.Cookies()) == 0 {
		t.Fatalf("claim %d", res.StatusCode)
	}
	cookie := res.Cookies()[0]
	res = req("POST", "/api/claim/"+share.ID, string(data), nil)
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatalf("extra browser accepted: %d", res.StatusCode)
	}
	res = req("GET", "/api/download/"+share.ID, "", cookie)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(b) != "public item" {
		t.Fatalf("download %d %s", res.StatusCode, b)
	}
	if err := revokeShare(share.ID); err != nil {
		t.Fatal(err)
	}
	res = req("GET", "/api/download/"+share.ID, "", cookie)
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatalf("revoked link worked: %d", res.StatusCode)
	}
}

func TestNoPublicDirectPeer(t *testing.T) {
	for _, host := range []string{"8.8.8.8", "0.0.0.0", "192.168.1.5", "example.com"} {
		if tailnetHost(host) {
			t.Fatalf("accepted unsafe host %s", host)
		}
	}
	for _, host := range []string{"100.101.102.103", "fd7a:115c:a1e0::123", "device.tailnet.ts.net", "127.0.0.1"} {
		if !tailnetHost(host) {
			t.Fatalf("rejected tailnet host %s", host)
		}
	}
}

func TestTaildropTargetParsing(t *testing.T) {
	old := tailscaleCmd
	defer func() { tailscaleCmd = old }()
	tailscaleCmd = func(...string) ([]byte, error) {
		return []byte("100.64.0.10\tdesktop\n100.64.0.11\ttablet\toffline; last seen 52h ago\n100.64.0.12\tphone\n"), nil
	}
	got := taildropTargets()
	if len(got) != 2 || got[0].Name != "desktop" || got[1].IP != "100.64.0.12" {
		t.Fatalf("%+v", got)
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"10G": 10 << 30, "500M": 500 << 20, "1.5GiB": 3 << 29, "2048": 2048} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Fatalf("%s: %d %v", in, got, err)
		}
	}
}
