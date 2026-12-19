package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// QR offers: a page listing the shared files with previews, a viewer for each
// file, per-file downloads (resumable) and a ZIP of everything, streamed on the fly.
// The files are served from a stash, so the originals can be deleted or moved.

type OfferFile struct {
	Path  string `json:"path"`  // display path, e.g. "album/day1/a.jpg"
	Local string `json:"local"` // where it is stored
	Size  int64  `json:"size"`
	Kind  string `json:"kind"` // image | video | audio | pdf | text | other
}

var kindByExt = map[string]string{
	".jpg": "image", ".jpeg": "image", ".png": "image", ".gif": "image", ".webp": "image", ".avif": "image", ".bmp": "image", ".svg": "image", ".heic": "image", ".heif": "image",
	".mp4": "video", ".m4v": "video", ".webm": "video", ".mov": "video", ".mkv": "video", ".ogv": "video",
	".mp3": "audio", ".m4a": "audio", ".aac": "audio", ".ogg": "audio", ".oga": "audio", ".opus": "audio", ".wav": "audio", ".flac": "audio",
	".pdf": "pdf",
}

// Types a browser may show inline. Anything else (HTML especially) is only ever
// downloaded or shown as plain text, so a shared file can't run script on this page.
var inlineType = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif", ".bmp": "image/bmp", ".svg": "image/svg+xml", ".heic": "image/heic", ".heif": "image/heif",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime", ".mkv": "video/x-matroska", ".ogv": "video/ogg",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".aac": "audio/aac", ".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg", ".wav": "audio/wav", ".flac": "audio/flac",
	".pdf": "application/pdf",
}

// fileKind decides how a file is previewed: by extension, else by sniffing for text.
func fileKind(local string, size int64) string {
	if k, ok := kindByExt[strings.ToLower(filepath.Ext(local))]; ok {
		return k
	}
	f, err := os.Open(local)
	if err != nil {
		return "other"
	}
	defer f.Close()
	buf := make([]byte, 4096)
	n, _ := io.ReadFull(f, buf)
	buf = buf[:n]
	if n == 0 && size > 0 {
		return "other"
	}
	if bytes.IndexByte(buf, 0) >= 0 {
		return "other"
	}
	// A multi-byte character may be cut at the end of the sample.
	for i := 0; i < 4 && len(buf) > 0 && !utf8.Valid(buf); i++ {
		buf = buf[:len(buf)-1]
	}
	if !utf8.Valid(buf) {
		return "other"
	}
	return "text"
}

// createOffer stashes paths and lists their files for the QR page.
func createOffer(paths []string, ttl time.Duration) (Handoff, error) {
	if _, _, err := collect(paths); err != nil {
		return Handoff{}, err
	}
	id, err := randomHex(8)
	if err != nil {
		return Handoff{}, err
	}
	dirs, stashed, err := makeStash("h-"+id, paths, copyProgress("Keeping a copy for the QR link"))
	if err != nil {
		return Handoff{}, err
	}
	sources, total, err := collect(stashed)
	if err != nil {
		removeStash(dirs)
		return Handoff{}, err
	}
	var files []OfferFile
	for _, src := range sources {
		if !src.Entry.Dir {
			files = append(files, OfferFile{Path: src.Entry.Path, Local: src.Local, Size: src.Entry.Size, Kind: fileKind(src.Local, src.Entry.Size)})
		}
	}
	if len(files) == 0 {
		removeStash(dirs)
		return Handoff{}, fmt.Errorf("nothing to share: no files in %s", strings.Join(paths, ", "))
	}
	name := filepath.Base(filepath.Clean(paths[0]))
	if len(paths) > 1 {
		name = fmt.Sprintf("%d items", len(paths))
	}
	h, err := createHandoff(Handoff{Kind: "offer", Name: name, Size: total, Files: files, Stash: dirs}, ttl)
	if err != nil {
		removeStash(dirs)
	}
	return h, err
}

// copyProgress reports copies that can't be hard links, which take time for big files.
func copyProgress(what string) func(copied, total int64) {
	last := time.Now()
	return func(copied, total int64) {
		if time.Since(last) > 500*time.Millisecond {
			fmt.Fprintf(os.Stderr, "\r\x1b[2K%s: %s / %s", what, humanSize(copied), humanSize(total))
			last = time.Now()
		}
	}
}

// offerFiles lists an offer's files, including offers made by older versions.
func offerFiles(h Handoff) []OfferFile {
	if len(h.Files) > 0 {
		return h.Files
	}
	if h.Path != "" {
		return []OfferFile{{Path: h.Name, Local: h.Path, Size: h.Size, Kind: fileKind(h.Path, h.Size)}}
	}
	return nil
}

// shownName drops the folder every file shares (the page title already names it).
func shownName(files []OfferFile, f OfferFile) string {
	top, rest, nested := strings.Cut(f.Path, "/")
	if !nested {
		return f.Path
	}
	for _, o := range files {
		if !strings.HasPrefix(o.Path, top+"/") {
			return f.Path
		}
	}
	return rest
}

// singleFile reports whether the offer is one file rather than a folder or several items.
func singleFile(files []OfferFile) bool {
	return len(files) == 1 && !strings.Contains(files[0].Path, "/")
}

func zipName(h Handoff) string {
	if strings.HasSuffix(strings.ToLower(h.Name), ".zip") {
		return h.Name
	}
	return h.Name + ".zip"
}

// galleryLimit caps how many tiles one page shows; the ZIP always holds everything.
const galleryLimit = 500

type tile struct {
	Name, Size, Kind, Label, View, Thumb string
}

func fileLabel(f OfferFile) string {
	switch f.Kind {
	case "video":
		return "▶"
	case "audio":
		return "♪"
	}
	if ext := strings.TrimPrefix(filepath.Ext(f.Path), "."); ext != "" && len(ext) <= 5 {
		return strings.ToUpper(ext)
	}
	return "FILE"
}

func (b *browserServer) offer(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/h/get/")
	code, action, _ := strings.Cut(rest, "/")
	h, ok := liveHandoff(w, r, code, "offer")
	if !ok {
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		http.Error(w, "method", 405)
		return
	}
	files := offerFiles(h)
	base := "/h/get/" + h.Code
	verb, arg, _ := strings.Cut(action, "/")
	index := func() (OfferFile, int, bool) {
		i, err := strconv.Atoi(arg)
		if err != nil || i < 0 || i >= len(files) {
			http.NotFound(w, r)
			return OfferFile{}, 0, false
		}
		return files[i], i, true
	}
	switch verb {
	case "":
		renderPage(w, 200, galleryData(h, files))
	case "dl":
		// The main Download button: the file itself, or a ZIP of several (or of a folder).
		if singleFile(files) {
			serveOfferFile(w, r, h, files[0], true)
		} else {
			serveZip(w, r, h, files)
		}
	case "zip":
		serveZip(w, r, h, files)
	case "f":
		if f, _, ok := index(); ok {
			serveOfferFile(w, r, h, f, r.URL.Query().Get("dl") == "1")
		}
	case "t":
		if f, _, ok := index(); ok {
			serveThumb(w, r, h, f, arg)
		}
	case "v":
		f, i, ok := index()
		if !ok {
			return
		}
		data := pageData(h)
		data["Kind"], data["Wide"] = "viewer", "wide"
		data["Name"], data["Size"], data["FileKind"] = shownName(files, f), humanSize(f.Size), f.Kind
		data["Raw"] = fmt.Sprintf("%s/f/%d", base, i)
		data["DL"] = fmt.Sprintf("%s/f/%d?dl=1", base, i)
		data["Back"] = base
		if i > 0 {
			data["Prev"] = fmt.Sprintf("%s/v/%d", base, i-1)
		}
		if i < len(files)-1 {
			data["Next"] = fmt.Sprintf("%s/v/%d", base, i+1)
		}
		if f.Kind == "text" {
			text, truncated := readText(f.Local, 256<<10)
			data["Text"], data["Truncated"] = text, truncated
		}
		renderPage(w, 200, data)
	default:
		http.NotFound(w, r)
	}
}

func galleryData(h Handoff, files []OfferFile) map[string]any {
	data := pageData(h)
	data["Kind"], data["Wide"] = "gallery", "wide"
	count := "1 file"
	if len(files) != 1 {
		count = fmt.Sprintf("%d files", len(files))
	}
	data["Count"] = count
	data["DownloadLabel"] = "Download"
	if !singleFile(files) {
		data["DownloadLabel"] = "Download all (ZIP)"
	}
	var tiles []tile
	for i, f := range files {
		if i == galleryLimit {
			data["More"] = len(files) - galleryLimit
			break
		}
		t := tile{Name: shownName(files, f), Size: humanSize(f.Size), Kind: f.Kind, Label: fileLabel(f), View: fmt.Sprintf("/h/get/%s/v/%d", h.Code, i)}
		if f.Kind == "image" {
			t.Thumb = fmt.Sprintf("/h/get/%s/t/%d", h.Code, i)
		}
		tiles = append(tiles, t)
	}
	data["Files"] = tiles
	return data
}

func readText(local string, limit int64) (string, bool) {
	f, err := os.Open(local)
	if err != nil {
		return "", false
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, limit+1))
	truncated := int64(len(b)) > limit
	if truncated {
		b = b[:limit]
	}
	return strings.ToValidUTF8(string(b), "�"), truncated
}

// countDownload records a download when a browser starts one (not when it resumes).
func countDownload(r *http.Request, h Handoff, what string) {
	if rg := r.Header.Get("Range"); r.Method != "GET" || (rg != "" && !strings.HasPrefix(rg, "bytes=0-")) {
		return
	}
	_, _ = modifyHandoff(h.Code, func(h *Handoff) error { h.Downloads++; return nil })
	if watched(h.Code) {
		return
	}
	who := "another device"
	if id, err := remoteIdentity(r); err == nil {
		who = shortNode(id.Node)
	}
	notifyBatched("dl-"+h.Code+"-"+who, what, func(items []string) {
		notify(who+" is downloading", summarize(items), "folder-download")
	})
}

// serveOfferFile sends one file, inline for previews or as a download.
func serveOfferFile(w http.ResponseWriter, r *http.Request, h Handoff, f OfferFile, download bool) {
	file, err := os.Open(f.Local)
	if err != nil {
		http.Error(w, "the file is no longer available on "+h.From, 404)
		return
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		http.Error(w, "file unavailable", 404)
		return
	}
	name := path.Base(f.Path)
	ext := strings.ToLower(filepath.Ext(name))
	ctype, inline := inlineType[ext]
	switch {
	case download:
		ctype = "application/octet-stream"
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		countDownload(r, h, name)
	case inline:
		w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": name}))
	case f.Kind == "text":
		ctype = "text/plain; charset=utf-8"
	default:
		ctype = "application/octet-stream"
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	w.Header().Set("Content-Type", ctype)
	if ext == ".pdf" && !download {
		// Browsers' PDF viewers don't run in a sandboxed document. PDF scripts can't reach this page either way.
		w.Header().Del("Content-Security-Policy")
	} else {
		// A shared file (an SVG, say) opened directly must not run script on this origin.
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'")
	}
	http.ServeContent(w, r, "", fi.ModTime(), file)
}

// serveZip streams a ZIP of the files. It is built while it downloads, so nothing extra is stored.
func serveZip(w http.ResponseWriter, r *http.Request, h Handoff, files []OfferFile) {
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": zipName(h)}))
	if r.Method == "HEAD" {
		return
	}
	countDownload(r, h, zipName(h))
	zw := zip.NewWriter(w)
	for _, f := range files {
		in, err := os.Open(f.Local)
		if err != nil {
			continue
		}
		hdr := &zip.FileHeader{Name: f.Path, Method: zip.Deflate}
		if fi, err := in.Stat(); err == nil {
			hdr.Modified = fi.ModTime()
		}
		if precompressed(f.Path) {
			hdr.Method = zip.Store
		}
		out, err := zw.CreateHeader(hdr)
		if err == nil {
			_, err = io.Copy(out, in)
		}
		in.Close()
		if err != nil {
			return // the browser went away
		}
	}
	_ = zw.Close()
}

// Thumbnails keep the gallery quick over a slow link. They are made on first
// request and cached beside the stash; formats Go can't decode fall back to the file.
var thumbSlots = make(chan struct{}, 2)

const thumbSize = 360

func serveThumb(w http.ResponseWriter, r *http.Request, h Handoff, f OfferFile, index string) {
	var cache string
	if len(h.Stash) > 0 && isStashDir(h.Stash[0]) {
		cache = filepath.Join(h.Stash[0], ".thumbs", index+".jpg")
		if b, err := os.ReadFile(cache); err == nil {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(b)
			return
		}
	}
	thumbSlots <- struct{}{}
	b, err := makeThumb(f.Local, thumbSize)
	<-thumbSlots
	if err != nil {
		serveOfferFile(w, r, h, f, false)
		return
	}
	if cache != "" && os.MkdirAll(filepath.Dir(cache), 0700) == nil {
		_ = os.WriteFile(cache, b, 0600)
	}
	w.Header().Set("Content-Type", "image/jpeg")
	_, _ = w.Write(b)
}

func makeThumb(local string, max int) ([]byte, error) {
	f, err := os.Open(local)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cfg, format, err := image.DecodeConfig(f)
	if err != nil {
		return nil, err
	}
	if cfg.Width*cfg.Height > 80_000_000 {
		return nil, fmt.Errorf("image too large to thumbnail")
	}
	if cfg.Width <= max && cfg.Height <= max && format != "jpeg" {
		return nil, fmt.Errorf("already small")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	img, _, err := image.Decode(f)
	if err != nil {
		return nil, err
	}
	thumb := downscale(img, max)
	if format == "jpeg" {
		if _, err := f.Seek(0, io.SeekStart); err == nil {
			thumb = orient(thumb, jpegOrientation(f))
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, thumb, &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// downscale shrinks img to fit in max×max by averaging each block of source pixels.
func downscale(img image.Image, max int) *image.RGBA {
	b := img.Bounds()
	sw, sh := b.Dx(), b.Dy()
	scale := float64(max) / float64(sw)
	if s := float64(max) / float64(sh); s < scale {
		scale = s
	}
	if scale > 1 {
		scale = 1
	}
	dw, dh := int(float64(sw)*scale+0.5), int(float64(sh)*scale+0.5)
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		y0, y1 := b.Min.Y+y*sh/dh, b.Min.Y+(y+1)*sh/dh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < dw; x++ {
			x0, x1 := b.Min.X+x*sw/dw, b.Min.X+(x+1)*sw/dw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			// Sample at most 4×4 points per block: plenty for a thumbnail, and fast.
			var r, g, bl, a, n uint64
			stepY, stepX := (y1-y0+3)/4, (x1-x0+3)/4
			for sy := y0; sy < y1; sy += stepY {
				for sx := x0; sx < x1; sx += stepX {
					cr, cg, cb, ca := img.At(sx, sy).RGBA()
					r, g, bl, a, n = r+uint64(cr), g+uint64(cg), bl+uint64(cb), a+uint64(ca), n+1
				}
			}
			i := dst.PixOffset(x, y)
			dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2], dst.Pix[i+3] = uint8(r/n>>8), uint8(g/n>>8), uint8(bl/n>>8), uint8(a/n>>8)
		}
	}
	return dst
}

// jpegOrientation reads the EXIF orientation (1–8) of a JPEG, or 1 if there is none.
func jpegOrientation(r io.Reader) int {
	b := make([]byte, 128<<10)
	n, _ := io.ReadFull(r, b)
	b = b[:n]
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xD8 {
		return 1
	}
	for i := 2; i+4 <= len(b); {
		if b[i] != 0xFF {
			return 1
		}
		marker, size := b[i+1], int(binary.BigEndian.Uint16(b[i+2:]))
		if marker == 0xDA || size < 2 || i+2+size > len(b) {
			return 1
		}
		seg := b[i+4 : i+2+size]
		if marker == 0xE1 && len(seg) > 14 && string(seg[:6]) == "Exif\x00\x00" {
			return exifOrientation(seg[6:])
		}
		i += 2 + size
	}
	return 1
}

func exifOrientation(t []byte) int {
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	off := int(bo.Uint32(t[4:]))
	if off+2 > len(t) {
		return 1
	}
	count := int(bo.Uint16(t[off:]))
	for k := 0; k < count; k++ {
		e := off + 2 + k*12
		if e+12 > len(t) {
			return 1
		}
		if bo.Uint16(t[e:]) == 0x0112 {
			if v := int(bo.Uint16(t[e+8:])); v >= 1 && v <= 8 {
				return v
			}
			return 1
		}
	}
	return 1
}

// orient applies an EXIF orientation, so phone photos aren't shown sideways.
func orient(src *image.RGBA, o int) *image.RGBA {
	if o <= 1 || o > 8 {
		return src
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch o {
			case 2:
				dx, dy = w-1-x, y
			case 3:
				dx, dy = w-1-x, h-1-y
			case 4:
				dx, dy = x, h-1-y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = h-1-y, x
			case 7:
				dx, dy = h-1-y, w-1-x
			case 8:
				dx, dy = y, w-1-x
			}
			si, di := src.PixOffset(x, y), dst.PixOffset(dx, dy)
			copy(dst.Pix[di:di+4], src.Pix[si:si+4])
		}
	}
	return dst
}
