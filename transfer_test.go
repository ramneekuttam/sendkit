package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

const testToken = "a-secret-token-long-enough-for-the-test"

// newTestReceiver starts a receiver and pairs this test "device" with it by token.
func newTestReceiver(t *testing.T) (string, *httptest.Server) {
	t.Helper()
	t.Setenv("SENDKIT_HOME", t.TempDir())
	inbox := t.TempDir()
	server := httptest.NewServer((&receiver{cfg: Settings{Name: "target", Inbox: inbox, Token: testToken}}).handler())
	t.Cleanup(server.Close)
	if err := saveConfig(Settings{Name: "me", Inbox: t.TempDir(), Peers: []Peer{{Name: "target", Address: server.URL, Token: testToken}}}); err != nil {
		t.Fatal(err)
	}
	return inbox, server
}

func call(t *testing.T, method, url string, body io.Reader, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func writeFile(t *testing.T, content []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(p, content, 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func runTestJob(t *testing.T, path string) Job {
	t.Helper()
	j, err := newJob([]string{path}, "target", "", "direct", "", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := sendDirect(ctx, &j); err != nil {
		t.Fatal(err)
	}
	if j.State != "complete" {
		t.Fatalf("state %s", j.State)
	}
	return j
}

func TestAuthAndValidation(t *testing.T) {
	_, server := newTestReceiver(t)
	m, _ := json.Marshal(Manifest{ID: "0123456789abcdef", Entries: []Entry{{Path: "../private", Size: 1, Hash: hex.EncodeToString(make([]byte, 32))}}})
	for _, tc := range []struct {
		token string
		want  int
	}{{"wrong", 403}, {"", 403}, {testToken, 400}} {
		res := call(t, "POST", server.URL+"/v1/manifest", bytes.NewReader(m), map[string]string{"Authorization": "Bearer " + tc.token})
		res.Body.Close()
		if res.StatusCode != tc.want {
			t.Fatalf("token %q: got %d want %d", tc.token, res.StatusCode, tc.want)
		}
	}
}

func TestSameTailscaleAccountNeedsNoToken(t *testing.T) {
	_, server := newTestReceiver(t)
	testClientIP = "100.64.0.9"
	defer func() { testClientIP = "" }()
	oldWhois, oldSelf := whoisFunc, selfUserFunc
	defer func() { whoisFunc, selfUserFunc = oldWhois, oldSelf }()
	selfUserFunc = func() (int64, error) { return 42, nil }
	for _, tc := range []struct {
		owner int64
		want  int
	}{{7, 403}, {42, 200}} {
		identityCache.Lock()
		identityCache.m = map[string]cachedIdentity{}
		identityCache.self = 0
		identityCache.Unlock()
		owner := tc.owner
		whoisFunc = func(string) (Identity, error) { return Identity{UserID: owner, Node: "laptop"}, nil }
		res := call(t, "GET", server.URL+"/v1/hello", nil, nil)
		res.Body.Close()
		if res.StatusCode != tc.want {
			t.Fatalf("owner %d: got %d want %d", tc.owner, res.StatusCode, tc.want)
		}
	}
}

func TestResumeAndPublish(t *testing.T) {
	inbox, server := newTestReceiver(t)
	content := bytes.Repeat([]byte("0123456789"), 700000)
	path := writeFile(t, content)
	j, err := newJob([]string{path}, "target", "", "direct", "", "")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an earlier attempt that delivered the first 2 MB, then dropped.
	_, _, m, err := buildManifest(&j)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	res := call(t, "POST", server.URL+"/v1/manifest", bytes.NewReader(b), map[string]string{"Authorization": "Bearer " + testToken})
	res.Body.Close()
	partial := filepath.Join(inbox, ".sendkit-partial", j.ID, "payload.bin")
	if err := os.WriteFile(partial, content[:2<<20], 0600); err != nil {
		t.Fatal(err)
	}
	if err := sendDirect(context.Background(), &j); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(inbox, "payload.bin"))
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("published file differs: %v", err)
	}
	if len(j.Saved) != 1 || j.Saved[0] != filepath.Join(inbox, "payload.bin") {
		t.Fatalf("saved %v", j.Saved)
	}
	// Re-sending a finished job is a no-op; a new job never overwrites.
	if err := sendDirect(context.Background(), &j); err != nil {
		t.Fatal(err)
	}
	runTestJob(t, path)
	if _, err := os.Stat(filepath.Join(inbox, "payload (1).bin")); err != nil {
		t.Fatal("second copy should be saved alongside, not overwrite")
	}
	if _, err := os.Stat(filepath.Join(inbox, "payload (2).bin")); err == nil {
		t.Fatal("finished job was published twice")
	}
}

func TestCorruptPartialIsResent(t *testing.T) {
	inbox, server := newTestReceiver(t)
	content := bytes.Repeat([]byte("abcdefgh"), 300000)
	path := writeFile(t, content)
	j, _ := newJob([]string{path}, "target", "", "direct", "", "")
	_, _, m, err := buildManifest(&j)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	call(t, "POST", server.URL+"/v1/manifest", bytes.NewReader(b), map[string]string{"Authorization": "Bearer " + testToken}).Body.Close()
	bad := bytes.Repeat([]byte{'X'}, 1<<20)
	if err := os.WriteFile(filepath.Join(inbox, ".sendkit-partial", j.ID, "payload.bin"), bad, 0600); err != nil {
		t.Fatal(err)
	}
	if err := sendDirect(context.Background(), &j); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(inbox, "payload.bin"))
	if !bytes.Equal(got, content) {
		t.Fatal("corrupt data was not replaced")
	}
}

func TestStalledConnectionIsTakenOver(t *testing.T) {
	inbox, server := newTestReceiver(t)
	content := bytes.Repeat([]byte("z"), 3<<20)
	path := writeFile(t, content)
	j, _ := newJob([]string{path}, "target", "", "direct", "", "")
	_, _, m, err := buildManifest(&j)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	call(t, "POST", server.URL+"/v1/manifest", bytes.NewReader(b), map[string]string{"Authorization": "Bearer " + testToken}).Body.Close()
	// An old connection sends part of the file and then hangs, holding the job.
	pr, pw := io.Pipe()
	req, _ := http.NewRequest("PUT", server.URL+"/v1/file/"+j.ID+"/0", pr)
	req.ContentLength = int64(len(content))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("X-Offset", "0")
	go func() {
		if res, err := http.DefaultClient.Do(req); err == nil {
			res.Body.Close()
		}
	}()
	pw.Write(content[:1<<20])
	defer pw.Close()
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := sendDirect(ctx, &j); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 20*time.Second {
		t.Fatalf("took over too slowly: %s", time.Since(start))
	}
	got, _ := os.ReadFile(filepath.Join(inbox, "payload.bin"))
	if !bytes.Equal(got, content) {
		t.Fatal("content differs")
	}
}

func TestChangedSourceRestartsCleanly(t *testing.T) {
	inbox, server := newTestReceiver(t)
	path := writeFile(t, []byte("version one"))
	j, _ := newJob([]string{path}, "target", "", "direct", "", "")
	_, _, m, err := buildManifest(&j)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	call(t, "POST", server.URL+"/v1/manifest", bytes.NewReader(b), map[string]string{"Authorization": "Bearer " + testToken}).Body.Close()
	// The file is edited before the transfer resumes.
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(path, []byte("version two, longer"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := sendDirect(context.Background(), &j); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(inbox, "payload.bin"))
	if string(got) != "version two, longer" {
		t.Fatalf("got %q", got)
	}
}

func TestFoldersAndEmptyFiles(t *testing.T) {
	inbox, _ := newTestReceiver(t)
	root := filepath.Join(t.TempDir(), "project")
	os.MkdirAll(filepath.Join(root, "sub", "empty-dir"), 0700)
	os.WriteFile(filepath.Join(root, "sub", "a.txt"), []byte("a"), 0600)
	os.WriteFile(filepath.Join(root, "zero"), nil, 0600)
	runTestJob(t, root)
	for _, p := range []string{"project/sub/a.txt", "project/zero", "project/sub/empty-dir"} {
		if _, err := os.Stat(filepath.Join(inbox, p)); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(inbox, ".sendkit-partial"))
	if len(entries) != 0 {
		t.Fatal("staging left behind")
	}
}

func TestOffsetConflictReportsSize(t *testing.T) {
	_, server := newTestReceiver(t)
	content := []byte("hello world")
	h := sha256.Sum256(content)
	m := Manifest{ID: "00112233445566ff", Entries: []Entry{{Path: "f", Size: int64(len(content)), Hash: hex.EncodeToString(h[:])}}}
	b, _ := json.Marshal(m)
	auth := map[string]string{"Authorization": "Bearer " + testToken}
	call(t, "POST", server.URL+"/v1/manifest", bytes.NewReader(b), auth).Body.Close()
	res := call(t, "PUT", server.URL+"/v1/file/"+m.ID+"/0", bytes.NewReader(content[5:]), map[string]string{"Authorization": "Bearer " + testToken, "X-Offset": "5"})
	res.Body.Close()
	if res.StatusCode != 409 || res.Header.Get("X-Offset") != strconv.Itoa(0) {
		t.Fatalf("got %d offset %q", res.StatusCode, res.Header.Get("X-Offset"))
	}
}

func TestManySmallFilesInParallelKeepMtimes(t *testing.T) {
	inbox, _ := newTestReceiver(t)
	root := filepath.Join(t.TempDir(), "many")
	os.MkdirAll(root, 0700)
	when := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	for i := 0; i < 60; i++ {
		p := filepath.Join(root, fmt.Sprintf("f%02d.txt", i))
		os.WriteFile(p, bytes.Repeat([]byte{byte('a' + i%26)}, 1000+i*37), 0600)
		os.Chtimes(p, when, when)
	}
	runTestJob(t, root)
	for i := 0; i < 60; i++ {
		p := filepath.Join(inbox, "many", fmt.Sprintf("f%02d.txt", i))
		got, err := os.ReadFile(p)
		if err != nil || !bytes.Equal(got, bytes.Repeat([]byte{byte('a' + i%26)}, 1000+i*37)) {
			t.Fatalf("%s differs: %v", p, err)
		}
		if fi, _ := os.Stat(p); !fi.ModTime().Equal(when) {
			t.Fatalf("%s mtime %v, want %v", p, fi.ModTime(), when)
		}
	}
}

// A protocol-2 sender puts checksums in the manifest and sends no trailer; it must still work.
func TestManifestChecksumStillAccepted(t *testing.T) {
	inbox, server := newTestReceiver(t)
	content := []byte("from an older sender")
	h := sha256.Sum256(content)
	m := Manifest{ID: "00112233445566aa", Entries: []Entry{{Path: "old.txt", Size: int64(len(content)), Hash: hex.EncodeToString(h[:])}}}
	b, _ := json.Marshal(m)
	auth := map[string]string{"Authorization": "Bearer " + testToken}
	call(t, "POST", server.URL+"/v1/manifest", bytes.NewReader(b), auth).Body.Close()
	res := call(t, "PUT", server.URL+"/v1/file/"+m.ID+"/0", bytes.NewReader(content), map[string]string{"Authorization": "Bearer " + testToken, "X-Offset": "0"})
	res.Body.Close()
	if res.StatusCode != 204 {
		t.Fatalf("upload: %d", res.StatusCode)
	}
	res = call(t, "POST", server.URL+"/v1/finish/"+m.ID, nil, auth)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("finish: %d", res.StatusCode)
	}
	if got, _ := os.ReadFile(filepath.Join(inbox, "old.txt")); !bytes.Equal(got, content) {
		t.Fatal("content differs")
	}
}

func TestWrongChecksumIsRejected(t *testing.T) {
	_, server := newTestReceiver(t)
	content := []byte("payload")
	m := Manifest{ID: "00112233445566bb", Entries: []Entry{{Path: "x", Size: int64(len(content))}}}
	b, _ := json.Marshal(m)
	auth := map[string]string{"Authorization": "Bearer " + testToken}
	call(t, "POST", server.URL+"/v1/manifest", bytes.NewReader(b), auth).Body.Close()
	req, _ := http.NewRequest("PUT", server.URL+"/v1/file/"+m.ID+"/0", bytes.NewReader(content))
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("X-Offset", "0")
	req.Header.Set("X-Length", strconv.Itoa(len(content)))
	req.Trailer = http.Header{checksumTrailer: {hex.EncodeToString(make([]byte, 32))}}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 422 {
		t.Fatalf("got %d, want 422", res.StatusCode)
	}
	res = call(t, "POST", server.URL+"/v1/manifest", bytes.NewReader(b), auth)
	var state Resume
	json.NewDecoder(res.Body).Decode(&state)
	res.Body.Close()
	if state.Offsets[0] != 0 {
		t.Fatalf("rejected data kept: offset %d", state.Offsets[0])
	}
}

func TestVersionMismatchIsReported(t *testing.T) {
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"name":"old","protocol":2}`))
	}))
	defer old.Close()
	_, err := probePeer(context.Background(), peerTarget{Name: "old", Address: old.URL})
	var ve *versionError
	if !errors.As(err, &ve) || retryable(err) {
		t.Fatalf("got %v", err)
	}
}
