package main

import (
	"archive/zip"
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestQueuedJobSurvivesDeletedSource(t *testing.T) {
	inbox, _ := newTestReceiver(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "report.txt")
	os.WriteFile(src, []byte("quarterly numbers"), 0600)
	j, err := newQueuedJob([]string{src}, "target", "", "direct", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Stash) != 1 || !isStashDir(j.Stash[0]) {
		t.Fatalf("stash %v", j.Stash)
	}
	os.Remove(src) // the user deletes the original after queueing
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runJob(ctx, j.ID, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(inbox, "report.txt")); string(got) != "quarterly numbers" {
		t.Fatalf("got %q", got)
	}
	if _, err := os.Stat(j.Stash[0]); !os.IsNotExist(err) {
		t.Fatal("stash not removed after delivery")
	}
	if done, _ := loadJob(j.ID); done.State != "complete" || done.label() != "report.txt" {
		t.Fatalf("job %s %q", done.State, done.label())
	}
}

func TestCancelQueuedJobRemovesStash(t *testing.T) {
	newTestReceiver(t)
	src := filepath.Join(t.TempDir(), "a.txt")
	os.WriteFile(src, []byte("a"), 0600)
	j, err := newQueuedJob([]string{src}, "target", "", "direct", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cancelJob(j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(j.Stash[0]); !os.IsNotExist(err) {
		t.Fatal("stash kept after cancel")
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatal("original must never be touched")
	}
}

func TestReceiveNotifies(t *testing.T) {
	newTestReceiver(t)
	notified.Lock()
	notified.titles = nil
	notified.Unlock()
	runTestJob(t, writeFile(t, []byte("hello")))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		notified.Lock()
		got := strings.Join(notified.titles, "|")
		notified.Unlock()
		if strings.Contains(got, "Received from") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no notification for a received transfer")
}

func pngBytes(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 128, 255})
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

func TestQRGalleryPreviewsAndSafety(t *testing.T) {
	server := newBrowserServer(t)
	root := filepath.Join(t.TempDir(), "trip")
	os.MkdirAll(root, 0700)
	os.WriteFile(filepath.Join(root, "a.png"), pngBytes(800, 600), 0600)
	os.WriteFile(filepath.Join(root, "notes.md"), []byte("# Day 1 <script>x</script>"), 0600)
	os.WriteFile(filepath.Join(root, "page.html"), []byte("<script>alert(1)</script>"), 0600)
	os.WriteFile(filepath.Join(root, "blob.bin"), []byte{0, 1, 2, 3}, 0600)
	h, err := createOffer([]string{root}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(root) // the originals are gone; the QR link keeps working
	base := server.URL + "/h/get/" + h.Code
	code, body, _ := get(t, base, nil)
	if code != 200 || !strings.Contains(body, "4 files") || !strings.Contains(body, "Download all (ZIP)") || !strings.Contains(body, "/t/0") {
		t.Fatalf("gallery %d %s", code, body)
	}
	kinds := map[string]string{}
	for _, f := range h.Files {
		kinds[filepath.Base(f.Path)] = f.Kind
	}
	if kinds["a.png"] != "image" || kinds["notes.md"] != "text" || kinds["page.html"] != "text" || kinds["blob.bin"] != "other" {
		t.Fatalf("kinds %v", kinds)
	}
	index := func(name string) string {
		for i, f := range h.Files {
			if filepath.Base(f.Path) == name {
				return string(rune('0' + i))
			}
		}
		t.Fatalf("no %s", name)
		return ""
	}
	// Thumbnail: a small JPEG, cached.
	if code, body, hdr := get(t, base+"/t/"+index("a.png"), nil); code != 200 || hdr.Get("Content-Type") != "image/jpeg" || len(body) == 0 {
		t.Fatalf("thumb %d %s", code, hdr.Get("Content-Type"))
	}
	// Text preview is escaped.
	if code, body, _ := get(t, base+"/v/"+index("notes.md"), nil); code != 200 || strings.Contains(body, "<script>x") || !strings.Contains(body, "# Day 1") {
		t.Fatalf("text viewer %d", code)
	}
	// HTML is never rendered as a page on this origin.
	if _, body, hdr := get(t, base+"/f/"+index("page.html"), nil); !strings.HasPrefix(hdr.Get("Content-Type"), "text/plain") || !strings.Contains(hdr.Get("Content-Security-Policy"), "sandbox") || body != "<script>alert(1)</script>" {
		t.Fatalf("html served as %q / %q", hdr.Get("Content-Type"), hdr.Get("Content-Security-Policy"))
	}
	if _, _, hdr := get(t, base+"/f/"+index("a.png"), nil); hdr.Get("Content-Type") != "image/png" || !strings.HasPrefix(hdr.Get("Content-Disposition"), "inline") {
		t.Fatalf("image served as %q", hdr.Get("Content-Type"))
	}
	if _, _, hdr := get(t, base+"/f/"+index("a.png")+"?dl=1", nil); !strings.HasPrefix(hdr.Get("Content-Disposition"), "attachment") {
		t.Fatal("download not an attachment")
	}
	// Everything as a streamed ZIP.
	code, body, _ = get(t, base+"/zip", nil)
	zr, err := zip.NewReader(strings.NewReader(body), int64(len(body)))
	if code != 200 || err != nil || len(zr.File) != 4 {
		t.Fatalf("zip %d %v", code, err)
	}
	for _, f := range zr.File {
		if f.Name == "trip/notes.md" {
			rc, _ := f.Open()
			b, _ := io.ReadAll(rc)
			if string(b) != "# Day 1 <script>x</script>" {
				t.Fatalf("zip content %q", b)
			}
		}
	}
	if h2, _ := loadHandoff(h.Code); h2.Downloads != 2 {
		t.Fatalf("downloads %d", h2.Downloads)
	}
	// Extend, then stop: the copy is deleted at once.
	before := h.Expires
	if h2, err := extendHandoff(h.Code, 30*time.Minute); err != nil || h2.Expires.Sub(before) != 30*time.Minute {
		t.Fatalf("extend %v", err)
	}
	closeHandoff(h.Code)
	if _, err := os.Stat(h.Stash[0]); !os.IsNotExist(err) {
		t.Fatal("stash kept after stop")
	}
	if code, _, _ := get(t, base, nil); code != 404 {
		t.Fatalf("stopped link still served: %d", code)
	}
}

func TestExpiredQRIsPruned(t *testing.T) {
	newBrowserServer(t)
	src := filepath.Join(t.TempDir(), "x.txt")
	os.WriteFile(src, []byte("x"), 0600)
	h, err := createOffer([]string{src}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	modifyHandoff(h.Code, func(h *Handoff) error { h.Expires = time.Now().Add(-time.Second); return nil })
	if _, err := extendHandoff(h.Code, time.Hour); err == nil {
		t.Fatal("expired link was extended")
	}
	pruneHandoffs()
	if _, err := os.Stat(h.Stash[0]); !os.IsNotExist(err) {
		t.Fatal("expired stash kept")
	}
	if _, err := loadHandoff(h.Code); err == nil {
		t.Fatal("expired link kept")
	}
}

func TestOrientRotates(t *testing.T) {
	src := downscale(image.NewRGBA(image.Rect(0, 0, 40, 20)), 100)
	if b := orient(src, 6).Bounds(); b.Dx() != 20 || b.Dy() != 40 {
		t.Fatalf("rotated bounds %v", b)
	}
	if b := downscale(image.NewRGBA(image.Rect(0, 0, 4000, 1000)), 360).Bounds(); b.Dx() != 360 || b.Dy() != 90 {
		t.Fatalf("downscaled bounds %v", b)
	}
}
