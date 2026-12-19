package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newWidgetServer is a browser server whose client is on this device's own account (user 1).
func newWidgetServer(t *testing.T) string {
	t.Helper()
	server := newBrowserServer(t)
	oldSelf := selfUserFunc
	selfUserFunc = func() (int64, error) { return 1, nil }
	identityCache.Lock()
	identityCache.self = 0
	identityCache.Unlock()
	t.Cleanup(func() {
		selfUserFunc = oldSelf
		identityCache.Lock()
		identityCache.self = 0
		identityCache.Unlock()
	})
	return server.URL
}

func setOwner(t *testing.T, user int64) {
	t.Helper()
	whoisFunc = func(string) (Identity, error) { return Identity{UserID: user, Node: "phone"}, nil }
	identityCache.Lock()
	identityCache.m = map[string]cachedIdentity{}
	identityCache.Unlock()
}

func TestWidgetInboxListsLiveLinks(t *testing.T) {
	url := newWidgetServer(t)
	file := filepath.Join(t.TempDir(), "report.pdf")
	os.WriteFile(file, []byte("0123456789"), 0600)
	offer, err := createOffer([]string{file}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	clip, _ := createHandoff(Handoff{Kind: "clip", Text: "secret text"}, time.Minute)
	gone, _ := createHandoff(Handoff{Kind: "clip", Text: "old"}, time.Minute)
	closeHandoff(gone.Code)

	code, body, h := get(t, url+"/h/api/inbox", nil)
	if code != 200 || !strings.HasPrefix(h.Get("Content-Type"), "application/json") {
		t.Fatalf("inbox %d %s", code, body)
	}
	if strings.Contains(body, "secret text") {
		t.Fatal("inbox leaks clip text")
	}
	var res inboxResponse
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatal(err)
	}
	if res.Device != "pc" || res.Waiting != 2 || len(res.Items) != 2 {
		t.Fatalf("unexpected inbox: %+v", res)
	}
	byCode := map[string]inboxItem{}
	for _, it := range res.Items {
		byCode[it.Code] = it
	}
	o := byCode[offer.Code]
	if o.Kind != "offer" || o.Name != "report.pdf" || o.Size != 10 || o.Files != 1 || !strings.HasSuffix(o.URL, "/h/get/"+offer.Code) {
		t.Fatalf("offer item %+v", o)
	}
	if c := byCode[clip.Code]; c.Kind != "clip" || !strings.HasSuffix(c.URL, "/h/clip/"+clip.Code) {
		t.Fatalf("clip item %+v", c)
	}
}

func TestWidgetAPINeedsSameAccount(t *testing.T) {
	url := newWidgetServer(t)
	setOwner(t, 2)
	if code, _, _ := get(t, url+"/h/api/inbox", nil); code != 403 {
		t.Fatalf("other account got inbox: %d", code)
	}
	res := call(t, "POST", url+"/h/api/receive", strings.NewReader(`{}`), map[string]string{"Content-Type": "application/json"})
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatalf("other account opened inbox: %d", res.StatusCode)
	}
	if len(liveHandoffs()) != 0 {
		t.Fatal("link created for another account")
	}
}

func TestWidgetReceiveOpensUploadLink(t *testing.T) {
	url := newWidgetServer(t)
	res := call(t, "POST", url+"/h/api/receive", strings.NewReader(`{"minutes": 5}`), map[string]string{"Content-Type": "application/json"})
	defer res.Body.Close()
	var out receiveResponse
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil || res.StatusCode != 201 {
		t.Fatalf("receive %d %v", res.StatusCode, err)
	}
	if !strings.HasSuffix(out.URL, "/h/put/"+out.Code) || time.Until(out.Expires) > 5*time.Minute || time.Until(out.Expires) < 4*time.Minute {
		t.Fatalf("bad link %+v", out)
	}
	h, err := loadHandoff(out.Code)
	if err != nil || h.Kind != "upload" || !h.live() || h.MaxBytes != widgetUploadMax {
		t.Fatalf("stored handoff %+v %v", h, err)
	}
	if code, _, _ := get(t, url+"/h/put/"+out.Code, nil); code != 200 {
		t.Fatalf("upload page %d", code)
	}

	// An empty body uses the QR expiry setting.
	res2 := call(t, "POST", url+"/h/api/receive", nil, map[string]string{"Content-Type": "application/json"})
	res2.Body.Close()
	if res2.StatusCode != 201 {
		t.Fatalf("empty body %d", res2.StatusCode)
	}
}

func TestWidgetReceiveRejectsBadRequests(t *testing.T) {
	url := newWidgetServer(t)
	cases := []struct {
		method, ctype, body string
		want                int
	}{
		{"GET", "", "", 405},
		{"POST", "application/x-www-form-urlencoded", "minutes=5", 415},
		{"POST", "text/plain", `{"minutes":5}`, 415},
		{"POST", "application/json", `{"minutes": 99999}`, 400},
		{"POST", "application/json", `{"minutes": -1}`, 400},
		{"POST", "application/json", `not json`, 400},
	}
	for _, c := range cases {
		headers := map[string]string{}
		if c.ctype != "" {
			headers["Content-Type"] = c.ctype
		}
		res := call(t, c.method, url+"/h/api/receive", strings.NewReader(c.body), headers)
		res.Body.Close()
		if res.StatusCode != c.want {
			t.Errorf("%s %s %q: got %d, want %d", c.method, c.ctype, c.body, res.StatusCode, c.want)
		}
	}
	if len(liveHandoffs()) != 0 {
		t.Fatal("a rejected request created a link")
	}
}

// All tagged devices share one Tailscale user ID, so a tagged device must never count as
// the same account as this one, whatever its user ID.
func TestTaggedDevicesAreNotSameAccount(t *testing.T) {
	url := newWidgetServer(t)
	whoisFunc = func(string) (Identity, error) { return Identity{UserID: 1, Node: "server", Tagged: true}, nil }
	identityCache.Lock()
	identityCache.m = map[string]cachedIdentity{}
	identityCache.Unlock()
	if code, _, _ := get(t, url+"/h/api/inbox", nil); code != 403 {
		t.Fatalf("tagged device with the same user ID got %d, want 403", code)
	}
}
