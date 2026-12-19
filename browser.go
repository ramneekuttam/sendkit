package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

// Browser handoffs (QR codes) are served by the same listener as transfers, on this
// device's Tailscale address. Any device signed in to your tailnet can open them:
// no Tailscale Serve, Funnel, or public URL. The tailnet encrypts the traffic, and
// every link also carries an unguessable 128-bit code that expires.

type Handoff struct {
	Code    string    `json:"code"`
	Kind    string    `json:"kind"` // clip | offer | upload
	Expires time.Time `json:"expires"`
	Closed  bool      `json:"closed,omitempty"`
	From    string    `json:"from,omitempty"`
	// clip. Short is the 6-digit code for `clipcopy`, usable once until ShortExpires.
	Text         string    `json:"text,omitempty"`
	Short        string    `json:"short,omitempty"`
	ShortExpires time.Time `json:"short_expires,omitempty"`
	// offer: files for browsers to preview and download, served from a stash.
	// Older offers have a single Path instead of Files.
	Name      string      `json:"name,omitempty"`
	Path      string      `json:"path,omitempty"`
	Size      int64       `json:"size,omitempty"`
	Downloads int         `json:"downloads,omitempty"`
	Files     []OfferFile `json:"files,omitempty"`
	Stash     []string    `json:"stash,omitempty"`
	// upload: browsers add files into Dest
	Dest          string            `json:"dest,omitempty"`
	MaxBytes      int64             `json:"max_bytes,omitempty"`
	ReceivedBytes int64             `json:"received_bytes,omitempty"`
	Received      []string          `json:"received,omitempty"`
	Folders       map[string]string `json:"folders,omitempty"`
}

var handoffMu sync.Mutex

func handoffPath(code string) string { return filepath.Join(dataDir(), "handoffs", code+".json") }
func validCode(code string) bool {
	return len(code) == 32 && strings.Trim(code, "0123456789abcdef") == ""
}
func loadHandoff(code string) (Handoff, error) {
	var h Handoff
	if !validCode(code) {
		return h, fmt.Errorf("invalid code")
	}
	b, err := os.ReadFile(handoffPath(code))
	if err != nil {
		return h, err
	}
	err = json.Unmarshal(b, &h)
	return h, err
}
func (h Handoff) live() bool { return !h.Closed && time.Now().Before(h.Expires) }

func createHandoff(h Handoff, ttl time.Duration) (Handoff, error) {
	code, err := randomHex(16)
	if err != nil {
		return Handoff{}, err
	}
	h.Code, h.Expires = code, time.Now().Add(ttl)
	if s, err := readConfig(); err == nil {
		h.From = s.Name
	}
	handoffMu.Lock()
	defer handoffMu.Unlock()
	return h, writeJSON(handoffPath(code), h)
}

// modifyHandoff applies f to the stored handoff under the lock.
func modifyHandoff(code string, f func(*Handoff) error) (Handoff, error) {
	handoffMu.Lock()
	defer handoffMu.Unlock()
	h, err := loadHandoff(code)
	if err != nil {
		return h, err
	}
	if err := f(&h); err != nil {
		return h, err
	}
	return h, writeJSON(handoffPath(code), h)
}

// closeHandoff stops a link at once and deletes its copy of the files.
func closeHandoff(code string) {
	h, err := modifyHandoff(code, func(h *Handoff) error { h.Closed = true; return nil })
	if err == nil {
		removeStash(h.Stash)
	}
}

// maxHandoffTTL caps how far a link's expiry can be pushed out.
const maxHandoffTTL = 7 * 24 * time.Hour

// extendHandoff moves a live link's expiry later by d.
func extendHandoff(code string, d time.Duration) (Handoff, error) {
	return modifyHandoff(code, func(h *Handoff) error {
		if !h.live() {
			return fmt.Errorf("this link has already expired")
		}
		next := h.Expires.Add(d)
		if limit := time.Now().Add(maxHandoffTTL); next.After(limit) {
			next = limit
		}
		h.Expires = next
		return nil
	})
}

func listHandoffs() []Handoff {
	files, _ := filepath.Glob(filepath.Join(dataDir(), "handoffs", "*.json"))
	var out []Handoff
	for _, f := range files {
		if h, err := loadHandoff(strings.TrimSuffix(filepath.Base(f), ".json")); err == nil {
			out = append(out, h)
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Expires.Before(out[k].Expires) })
	return out
}

// pruneHandoffs deletes expired or closed links and their files as soon as they end.
func pruneHandoffs() {
	files, _ := filepath.Glob(filepath.Join(dataDir(), "handoffs", "*.json"))
	for _, f := range files {
		code := strings.TrimSuffix(filepath.Base(f), ".json")
		h, err := loadHandoff(code)
		if err == nil && h.live() {
			continue
		}
		if err == nil {
			removeStash(h.Stash)
		}
		_ = os.RemoveAll(filepath.Join(dataDir(), "qr", code))
		_ = os.Remove(f)
	}
	builds, _ := filepath.Glob(filepath.Join(dataDir(), "qr", "build-*"))
	for _, b := range builds {
		if fi, err := os.Stat(b); err == nil && time.Since(fi.ModTime()) > 24*time.Hour {
			_ = os.RemoveAll(b)
		}
	}
}

// qrText draws a QR code with explicit colours so it scans on dark and light terminals alike.
func qrText(url string) string {
	q, err := qrcode.New(url, qrcode.Medium)
	if err != nil {
		return "(QR unavailable)\n"
	}
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimRight(q.ToSmallString(false), "\n"), "\n") {
		b.WriteString("  \x1b[97;40m" + line + "\x1b[0m\n")
	}
	return b.String()
}

func handoffURL(base, path string) string { return strings.TrimRight(base, "/") + path }

// browserBase is the address other tailnet devices use to reach this device's pages.
func browserBase(s Settings) (string, error) {
	addr, err := resolveListen(s.Listen)
	if err != nil {
		return "", err
	}
	return "http://" + addr, nil
}

func textPrompt() (string, error) {
	fmt.Fprintln(os.Stderr, "Paste text, then press Ctrl-D on a new line:")
	b, err := io.ReadAll(io.LimitReader(os.Stdin, (1<<20)+1))
	if err != nil {
		return "", err
	}
	if len(b) > 1<<20 {
		return "", fmt.Errorf("text exceeds 1 MiB")
	}
	return string(b), nil
}

const pageStyle = `:root{color-scheme:light dark;--bg:#f6f7f9;--card:#fff;--fg:#14171c;--muted:#5d6673;--line:#dde1e6;--accent:#2457d6;--ok:#127a3f;--bad:#b42318}
@media (prefers-color-scheme:dark){:root{--bg:#0f1115;--card:#181b21;--fg:#eef0f3;--muted:#9aa3ae;--line:#2a2f37;--accent:#6f9bff;--ok:#4cc38a;--bad:#ff7b72}}
*{box-sizing:border-box}body{margin:0;font:16px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif;background:var(--bg);color:var(--fg);padding:max(16px,env(safe-area-inset-top)) 16px 32px}
main{max-width:34rem;margin:6vh auto 0;background:var(--card);border:1px solid var(--line);border-radius:14px;padding:24px}
h1{font-size:1.3rem;margin:0 0 4px;overflow-wrap:anywhere}.meta{color:var(--muted);margin:0 0 20px;font-size:.92rem}
.btn{display:block;width:100%;text-align:center;padding:14px;border-radius:10px;background:var(--accent);color:#fff;font:inherit;font-weight:600;text-decoration:none;border:0;cursor:pointer;margin-top:10px;position:relative;overflow:hidden}
.btn.secondary{background:transparent;color:var(--accent);border:1px solid var(--line)}
.btn input{position:absolute;inset:0;opacity:0;cursor:pointer}
pre{white-space:pre-wrap;overflow-wrap:anywhere;background:var(--bg);border:1px solid var(--line);padding:12px;border-radius:10px;max-height:50vh;overflow:auto;font-size:.9rem}
ul{list-style:none;padding:0;margin:18px 0 0}li{border-top:1px solid var(--line);padding:10px 0;font-size:.92rem}
.name{overflow-wrap:anywhere}.st{color:var(--muted);font-variant-numeric:tabular-nums}.ok{color:var(--ok)}.bad{color:var(--bad)}
progress{width:100%;height:6px;margin-top:6px;accent-color:var(--accent)}.hint{color:var(--muted);font-size:.85rem;margin-top:16px}
main.wide{max-width:64rem;margin-top:3vh}
.grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(130px,1fr));gap:10px;margin-top:20px}
.tile{display:flex;flex-direction:column;min-width:0;text-decoration:none;color:inherit;border:1px solid var(--line);border-radius:10px;overflow:hidden;background:var(--bg)}
.thumb{aspect-ratio:1;display:flex;align-items:center;justify-content:center;background:var(--line);color:var(--muted);font-weight:700;font-size:1.3rem;overflow:hidden}
.thumb img{width:100%;height:100%;object-fit:cover;display:block}
.cap{font-size:.8rem;padding:6px 8px 0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}.sub{font-size:.75rem;color:var(--muted);padding:0 8px 8px}
.preview{display:block;max-width:100%;max-height:70vh;margin:0 auto;border-radius:10px}video.preview{width:100%;background:#000}audio.preview{width:100%}
.nav{display:flex;gap:18px;margin:0 0 14px;font-size:.92rem}.nav a{color:var(--accent);text-decoration:none}.nav .sp{flex:1}`

var pageTemplate = template.Must(template.New("page").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover"><title>{{.Title}}</title><style>` + pageStyle + `</style></head><body><main class="{{.Wide}}">
{{if eq .Kind "clip"}}<h1>Text from {{.From}}</h1><p class="meta">Available until {{.Expires}}</p><pre id="text">{{.Text}}</pre><button class="btn" id="copy">Copy text</button>
{{else if eq .Kind "gallery"}}<h1>{{.Name}}</h1><p class="meta">{{.Count}} · {{.Size}} · from {{.From}} · available until {{.Expires}}</p><a class="btn" href="{{.Download}}" download>{{.DownloadLabel}}</a>
<div class="grid">{{range .Files}}<a class="tile" href="{{.View}}"><div class="thumb">{{if .Thumb}}<img loading="lazy" src="{{.Thumb}}" alt="">{{else}}{{.Label}}{{end}}</div><div class="cap">{{.Name}}</div><div class="sub">{{.Size}}</div></a>{{end}}</div>
{{if .More}}<p class="hint">…and {{.More}} more files. “Download all” includes every file.</p>{{end}}<p class="hint">Tap a file to preview it. On iPhone and iPad, downloads go to Files › Downloads.</p>
{{else if eq .Kind "viewer"}}<p class="nav"><a href="{{.Back}}">← All files</a><span class="sp"></span>{{if .Prev}}<a href="{{.Prev}}">‹ Previous</a>{{end}}{{if .Next}}<a href="{{.Next}}">Next ›</a>{{end}}</p><h1>{{.Name}}</h1><p class="meta">{{.Size}} · available until {{.Expires}}</p>
{{if eq .FileKind "image"}}<a href="{{.Raw}}"><img class="preview" src="{{.Raw}}" alt=""></a>{{else if eq .FileKind "video"}}<video class="preview" src="{{.Raw}}" controls playsinline preload="metadata"></video>{{else if eq .FileKind "audio"}}<audio class="preview" src="{{.Raw}}" controls preload="metadata"></audio>{{else if eq .FileKind "pdf"}}<a class="btn secondary" href="{{.Raw}}" target="_blank" rel="noopener">Open PDF</a>{{else if eq .FileKind "text"}}<pre>{{.Text}}</pre>{{if .Truncated}}<p class="hint">Showing the first 256 KB. Download it for the rest.</p>{{end}}{{else}}<p class="meta">No preview for this kind of file.</p>{{end}}
<a class="btn" href="{{.DL}}" download>Download</a>
{{else if eq .Kind "upload"}}<h1>Send files to {{.From}}</h1><p class="meta">Saved into “{{.Dest}}” · up to {{.Limit}} · open until {{.Expires}}</p><label class="btn">Choose files<input id="files" type="file" multiple></label><label class="btn secondary" id="folderLabel" hidden>Choose a folder<input id="folder" type="file" webkitdirectory multiple></label><ul id="list"></ul><p class="hint">Keep this page open until every file shows “Saved”.</p>
{{else}}<h1>{{.Title}}</h1><p class="meta">{{.Text}}</p>{{end}}
</main><script src="/h/app.js"></script></body></html>`))

const appJS = `(()=>{
const $=id=>document.getElementById(id);
const copy=$('copy');
if(copy)copy.addEventListener('click',async()=>{const t=$('text').textContent;
 try{await navigator.clipboard.writeText(t)}catch(e){const a=document.createElement('textarea');a.value=t;a.setAttribute('readonly','');a.style.position='fixed';a.style.opacity='0';document.body.appendChild(a);a.select();a.setSelectionRange(0,t.length);document.execCommand('copy');a.remove()}
 copy.textContent='Copied'});
const files=$('files');if(!files)return;
const folder=$('folder'),list=$('list');if('webkitdirectory' in folder)$('folderLabel').hidden=false;
let queue=Promise.resolve(),busy=0;
addEventListener('beforeunload',e=>{if(busy){e.preventDefault();e.returnValue=''}});
const size=n=>{const u=['B','KB','MB','GB','TB'];let i=0;while(n>=1024&&i<4){n/=1024;i++}return (i?n.toFixed(1):n)+' '+u[i]};
const dur=s=>s<60?Math.ceil(s)+' s':s<3600?Math.ceil(s/60)+' min':(s/3600).toFixed(1)+' h';
function row(name,total){const li=document.createElement('li');li.innerHTML='<div class="name"></div><progress max="1" value="0"></progress><div class="st">Waiting…</div>';li.querySelector('.name').textContent=name+' · '+size(total);list.appendChild(li);return li}
function send(f,name,li,attempt){return new Promise(done=>{
 const st=li.querySelector('.st'),bar=li.querySelector('progress'),x=new XMLHttpRequest(),t0=Date.now();
 x.open('PUT',location.pathname.replace(/\/$/,'')+'/file?name='+encodeURIComponent(name));
 x.upload.onprogress=e=>{if(!e.lengthComputable)return;bar.value=e.loaded/e.total;const s=(Date.now()-t0)/1000,v=e.loaded/Math.max(s,.001);
  st.textContent=Math.floor(100*e.loaded/e.total)+'% · '+size(v)+'/s'+(v>0&&e.loaded<e.total?' · '+dur((e.total-e.loaded)/v)+' left':'')};
 x.onload=()=>{if(x.status===200){bar.value=1;st.className='st ok';st.textContent='Saved'}else{st.className='st bad';st.textContent=x.responseText.trim()||('Failed ('+x.status+')')}done()};
 x.onerror=()=>{if(attempt<3){st.textContent='Connection lost, retrying…';setTimeout(()=>send(f,name,li,attempt+1).then(done),2000)}else{st.className='st bad';st.textContent='Failed: connection lost';done()}};
 x.send(f)})}
function add(list){for(const f of list){const name=f.webkitRelativePath||f.name,li=row(name,f.size);busy++;queue=queue.then(()=>send(f,name,li,1)).then(()=>busy--)}}
files.onchange=()=>{add(files.files);files.value=''};folder.onchange=()=>{add(folder.files);folder.value=''};
})();`

func browserHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; img-src 'self'; media-src 'self'; connect-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'")
}

type browserServer struct{}

func (b *browserServer) register(mux *http.ServeMux) {
	guard := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			browserHeaders(w)
			if !onTailnet(r) {
				http.Error(w, "only devices on this tailnet can open this page", http.StatusForbidden)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/h/app.js", guard(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		fmt.Fprint(w, appJS)
	}))
	mux.HandleFunc("/h/clip/", guard(b.page("/h/clip/", "clip")))
	mux.HandleFunc("/h/get/", guard(b.offer))
	mux.HandleFunc("/h/put/", guard(b.upload))
	mux.HandleFunc("/h/api/clip/", guard(func(w http.ResponseWriter, r *http.Request) {
		h, ok := liveHandoff(w, r, strings.TrimPrefix(r.URL.Path, "/h/api/clip/"), "clip")
		if !ok {
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, h.Text)
	}))
}

func liveHandoff(w http.ResponseWriter, r *http.Request, code, kind string) (Handoff, bool) {
	if r.Method != "GET" && r.Method != "HEAD" && r.Method != "PUT" {
		http.Error(w, "method", 405)
		return Handoff{}, false
	}
	h, err := loadHandoff(code)
	if err != nil || h.Kind != kind || !h.live() {
		renderPage(w, http.StatusNotFound, map[string]any{"Kind": "gone", "Title": "Link expired", "Text": "This link has expired or was closed. Ask for a new QR code."})
		return h, false
	}
	return h, true
}

func renderPage(w http.ResponseWriter, status int, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = pageTemplate.Execute(w, data)
}

func pageData(h Handoff) map[string]any {
	return map[string]any{"Kind": h.Kind, "From": h.From, "Expires": h.Expires.Format("15:04 Mon 2 Jan"), "Text": h.Text, "Name": h.Name, "Size": humanSize(h.Size), "Title": "Sendkit", "Dest": filepath.Base(h.Dest), "Limit": humanSize(h.MaxBytes - h.ReceivedBytes), "Download": "/h/get/" + h.Code + "/dl"}
}

func (b *browserServer) page(prefix, kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h, ok := liveHandoff(w, r, strings.TrimPrefix(r.URL.Path, prefix), kind)
		if ok {
			renderPage(w, 200, pageData(h))
		}
	}
}

func validUploadName(name string) bool {
	if len(name) > 1024 || !safeName(name) {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if len(part) > 255 || strings.HasPrefix(part, ".sendkit-") || strings.ContainsAny(part, "\x00\r\n") {
			return false
		}
	}
	return true
}

// placeFile moves tmp into dir under name without ever replacing an existing file.
func placeFile(tmp, dir, name string) (string, error) {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if stem == "" {
		stem, ext = name, ""
	}
	for n := 0; n < 10000; n++ {
		candidate := name
		if n > 0 {
			candidate = fmt.Sprintf("%s (%d)%s", stem, n, ext)
		}
		dest := filepath.Join(dir, candidate)
		err := os.Link(tmp, dest)
		if err == nil {
			_ = os.Remove(tmp)
			return dest, nil
		}
		if errors.Is(err, os.ErrExist) {
			continue
		}
		// Filesystems without hard links (FAT/exFAT): check, then rename.
		if _, statErr := os.Lstat(dest); errors.Is(statErr, os.ErrNotExist) {
			return dest, os.Rename(tmp, dest)
		}
	}
	return "", fmt.Errorf("too many files named %s", name)
}

func (b *browserServer) upload(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/h/put/")
	code, action, _ := strings.Cut(rest, "/")
	h, ok := liveHandoff(w, r, code, "upload")
	if !ok {
		return
	}
	if action == "" && r.Method == "GET" {
		renderPage(w, 200, pageData(h))
		return
	}
	if action != "file" || r.Method != "PUT" {
		http.NotFound(w, r)
		return
	}
	name := r.URL.Query().Get("name")
	if !validUploadName(name) {
		http.Error(w, "invalid file name", 400)
		return
	}
	size := r.ContentLength
	if size < 0 {
		http.Error(w, "file size required", 411)
		return
	}
	if free := freeSpace(h.Dest); uint64(size) > free {
		http.Error(w, "not enough disk space on "+h.From, 507)
		return
	}
	// Reserve quota before receiving, so parallel uploads can't exceed the limit.
	if _, err := modifyHandoff(code, func(h *Handoff) error {
		if h.ReceivedBytes+size > h.MaxBytes {
			return fmt.Errorf("over limit")
		}
		h.ReceivedBytes += size
		return nil
	}); err != nil {
		http.Error(w, "this file exceeds the remaining upload limit", 413)
		return
	}
	release := func() {
		_, _ = modifyHandoff(code, func(h *Handoff) error { h.ReceivedBytes -= size; return nil })
	}
	tmp, err := os.CreateTemp(h.Dest, ".sendkit-upload-")
	if err != nil {
		release()
		http.Error(w, "cannot write to destination", 500)
		return
	}
	body := &deadlineReader{r: io.LimitReader(r.Body, size), rc: http.NewResponseController(w)}
	n, err := io.CopyBuffer(tmp, body, make([]byte, 1<<20))
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil || n != size {
		os.Remove(tmp.Name())
		release()
		http.Error(w, "upload interrupted", 400)
		return
	}
	var saved string
	_, err = modifyHandoff(code, func(h *Handoff) error {
		dir, base := h.Dest, name
		if top, inner, nested := strings.Cut(name, "/"); nested {
			// Folder uploads: give each top-level folder one fresh name for the whole session.
			if h.Folders == nil {
				h.Folders = map[string]string{}
			}
			root := h.Folders[top]
			if root == "" {
				var err error
				if root, err = mkdirUnique(h.Dest, top); err != nil {
					return err
				}
				h.Folders[top] = root
			}
			dir = filepath.Join(root, filepath.Dir(filepath.FromSlash(inner)))
			base = filepath.Base(inner)
			if err := os.MkdirAll(dir, 0700); err != nil {
				return err
			}
		}
		var err error
		if saved, err = placeFile(tmp.Name(), dir, base); err != nil {
			return err
		}
		h.Received = append(h.Received, saved)
		return nil
	})
	if err != nil {
		os.Remove(tmp.Name())
		release()
		http.Error(w, "could not save file", 500)
		return
	}
	if !watched(code) {
		who := "a browser"
		if id, err := remoteIdentity(r); err == nil {
			who = shortNode(id.Node)
		}
		dest := h.Dest
		notifyBatched("up-"+code, saved, func(items []string) {
			n := fmt.Sprintf("%d files", len(items))
			if len(items) == 1 {
				n = "1 file"
			}
			notify("Received "+n+" from "+who, summarize(items), "folder-download", notifyAction{"Show in folder", dest})
		})
	}
	writeJSONResponse(w, map[string]string{"saved": filepath.Base(saved)})
}

func mkdirUnique(parent, name string) (string, error) {
	for n := 0; n < 10000; n++ {
		candidate := name
		if n > 0 {
			candidate = fmt.Sprintf("%s (%d)", name, n)
		}
		p := filepath.Join(parent, candidate)
		err := os.Mkdir(p, 0700)
		if err == nil {
			return p, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("too many folders named %s", name)
}

// withServer makes sure this device is serving its pages while fn runs: through the
// background service if it's up, otherwise by serving from this process.
func withServer(s Settings, fn func(ctx context.Context) error) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if serviceAlive() {
		return fn(ctx)
	}
	addr, err := resolveListen(s.Listen)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("can't serve on %s: %w", addr, err)
	}
	srv := newHTTPServer(&receiver{cfg: s})
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	fmt.Fprintln(os.Stderr, "(Background service not running: serving from this terminal. Keep it open.)")
	return fn(ctx)
}

func newHTTPServer(r *receiver) *http.Server {
	return &http.Server{Handler: r.handler(), ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute}
}
