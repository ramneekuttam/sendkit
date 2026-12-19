package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Protocol 3: files upload in parallel, manifests carry mtimes instead of hashes,
// and each upload carries its SHA-256 as a trailer.
const protocolVersion = 3

// A stalled connection is dropped after this long without data, so the sender can reconnect and resume.
const idleTimeout = 60 * time.Second

type Manifest struct {
	ID      string  `json:"id"`
	Entries []Entry `json:"entries"`
}
type Resume struct {
	Offsets []int64  `json:"offsets"`
	Done    bool     `json:"done,omitempty"`
	Saved   []string `json:"saved,omitempty"`
}

// receiverJob is the durable state of one incoming transfer.
type receiverJob struct {
	Manifest Manifest          `json:"manifest"`
	From     string            `json:"from,omitempty"`
	Plan     map[string]string `json:"plan,omitempty"` // top-level name → final inbox path
	Done     bool              `json:"done,omitempty"`
	Saved    []string          `json:"saved,omitempty"`
}

type receiver struct {
	cfg  Settings
	mu   sync.Mutex // guards jobs, kick functions and publishing into the inbox
	jobs map[string]*jobLock
}

// jobLock coordinates one incoming transfer. Manifest and finish requests hold it
// exclusively; file uploads share it, and each file has its own slot so the same
// file is never written by two connections.
type jobLock struct {
	sync.RWMutex
	files map[int]*fileSlot // guarded by receiver.mu

	cacheMu sync.Mutex
	cache   *receiverJob // the job's state, so uploads don't re-read it from disk
}

type fileSlot struct {
	sync.Mutex
	kick func() // aborts the upload holding this slot; guarded by receiver.mu
}

func (r *receiver) lockFor(id string) *jobLock {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.jobs == nil {
		r.jobs = map[string]*jobLock{}
	}
	l := r.jobs[id]
	if l == nil {
		l = &jobLock{files: map[int]*fileSlot{}}
		r.jobs[id] = l
	}
	return l
}

// waitFor polls try until it succeeds or the deadline passes.
func waitFor(try func() bool, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for !try() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true
}

// acquire takes the job's lock exclusively. Uploads stuck on dead connections are
// aborted rather than waited for, so a reconnecting sender resumes at once.
func (r *receiver) acquire(w http.ResponseWriter, id string, wait time.Duration) (*jobLock, bool) {
	l := r.lockFor(id)
	if l.TryLock() {
		return l, true
	}
	r.mu.Lock()
	for _, f := range l.files {
		if f.kick != nil {
			f.kick()
		}
	}
	r.mu.Unlock()
	if !waitFor(l.TryLock, wait) {
		http.Error(w, "transfer busy; retry", 423)
		return nil, false
	}
	return l, true
}

// acquireFile takes file i's slot (aborting a stale upload of the same file) and shares the job's lock.
func (r *receiver) acquireFile(w http.ResponseWriter, id string, i int, wait time.Duration) (*jobLock, *fileSlot, bool) {
	l := r.lockFor(id)
	r.mu.Lock()
	slot := l.files[i]
	if slot == nil {
		slot = &fileSlot{}
		l.files[i] = slot
	}
	r.mu.Unlock()
	if !slot.TryLock() {
		r.mu.Lock()
		if slot.kick != nil {
			slot.kick()
		}
		r.mu.Unlock()
		if !waitFor(slot.TryLock, wait) {
			http.Error(w, "transfer busy; retry", 423)
			return nil, nil, false
		}
	}
	if !waitFor(l.TryRLock, wait) {
		slot.Unlock()
		http.Error(w, "transfer busy; retry", 423)
		return nil, nil, false
	}
	return l, slot, true
}

// job returns the transfer's state, from memory when possible.
func (l *jobLock) job(id string) (receiverJob, error) {
	l.cacheMu.Lock()
	defer l.cacheMu.Unlock()
	if l.cache != nil {
		return *l.cache, nil
	}
	rj, err := loadReceiverJob(id)
	if err == nil {
		l.cache = &rj
	}
	return rj, err
}

// saveJob writes the transfer's state to disk and memory. Callers hold the lock exclusively.
func (l *jobLock) saveJob(id string, rj receiverJob) error {
	l.cacheMu.Lock()
	defer l.cacheMu.Unlock()
	l.cache = nil
	if err := writeJSON(receiverJobPath(id), rj); err != nil {
		return err
	}
	l.cache = &rj
	return nil
}

func (r *receiver) staging(id string) string {
	return filepath.Join(r.cfg.Inbox, ".sendkit-partial", id)
}
func (r *receiver) filePath(m Manifest, i int) string {
	return filepath.Join(r.staging(m.ID), filepath.FromSlash(m.Entries[i].Path))
}

// Each file's running checksum lives beside the staged files, under a name a manifest can't use.
func (r *receiver) statePath(id string, i int, kind string) string {
	return filepath.Join(r.staging(id), ".sendkit-state", fmt.Sprintf("%d.%s", i, kind))
}

// hashState is a file's SHA-256 state after its first Offset bytes, saved so a
// resumed upload doesn't have to re-read what is already on disk.
type hashState struct {
	Offset int64  `json:"offset"`
	State  []byte `json:"state"`
}

// resumeHash returns a hash of the file's first offset bytes, from the saved state when it matches.
func (r *receiver) resumeHash(id string, i int, path string, offset int64) (hash.Hash, error) {
	h := sha256.New()
	if offset == 0 {
		return h, nil
	}
	var st hashState
	if b, err := os.ReadFile(r.statePath(id, i, "partial")); err == nil && json.Unmarshal(b, &st) == nil && st.Offset == offset {
		if u, ok := h.(encoding.BinaryUnmarshaler); ok && u.UnmarshalBinary(st.State) == nil {
			return h, nil
		}
		h.Reset()
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, offset)); err != nil {
		return nil, err
	}
	return h, nil
}

func (r *receiver) saveHash(id string, i int, offset int64, h hash.Hash) {
	m, ok := h.(encoding.BinaryMarshaler)
	if !ok {
		return
	}
	state, err := m.MarshalBinary()
	if err != nil {
		return
	}
	_ = writeJSONFile(r.statePath(id, i, "partial"), hashState{offset, state}, false)
}

// discard empties file i and forgets its checksum, so it is sent again from the start.
func (r *receiver) discard(m Manifest, i int) {
	_ = os.Truncate(r.filePath(m, i), 0)
	_ = os.Remove(r.statePath(m.ID, i, "partial"))
	_ = os.Remove(r.statePath(m.ID, i, "ok"))
}

// errorWriter remembers whether a write failed, so a short write isn't mistaken for a slow sender.
type errorWriter struct {
	w      io.Writer
	failed bool
}

func (e *errorWriter) Write(b []byte) (int, error) {
	n, err := e.w.Write(b)
	if err != nil {
		e.failed = true
	}
	return n, err
}
func receiverJobPath(id string) string {
	return filepath.Join(dataDir(), "receiver-jobs", id+".json")
}
func loadReceiverJob(id string) (receiverJob, error) {
	var rj receiverJob
	b, err := os.ReadFile(receiverJobPath(id))
	if err != nil {
		return rj, err
	}
	err = json.Unmarshal(b, &rj)
	return rj, err
}

// auth admits devices on this device's own Tailscale account, or a peer holding this
// receiver's pairing token (for devices on another account).
func (r *receiver) auth(w http.ResponseWriter, req *http.Request) bool {
	if provided := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "); provided != "" && r.cfg.Token != "" {
		if len(provided) == len(r.cfg.Token) && subtle.ConstantTimeCompare([]byte(provided), []byte(r.cfg.Token)) == 1 {
			return true
		}
	}
	if sameOwner(req) {
		return true
	}
	http.Error(w, "this device does not trust the sender: use the same Tailscale account, or pair with `send peer add`", http.StatusForbidden)
	return false
}

func validManifest(m Manifest) error {
	if !validJobID(m.ID) || len(m.Entries) == 0 || len(m.Entries) > 100000 {
		return fmt.Errorf("invalid manifest")
	}
	seen := make(map[string]bool)
	for _, e := range m.Entries {
		if !safeName(e.Path) || seen[e.Path] || e.Size < 0 || e.Size > 1<<43 {
			return fmt.Errorf("invalid entry")
		}
		// Hidden names starting with ".sendkit-" are reserved for staging.
		if strings.HasPrefix(e.Path, ".sendkit-") {
			return fmt.Errorf("reserved name")
		}
		seen[e.Path] = true
		if !e.Dir && e.Hash != "" {
			if len(e.Hash) != 64 {
				return fmt.Errorf("invalid checksum")
			}
			if _, err := hex.DecodeString(e.Hash); err != nil {
				return err
			}
		}
	}
	// A file can't also be used as a directory in the same transfer.
	isFile := map[string]bool{}
	for _, e := range m.Entries {
		isFile[e.Path] = !e.Dir
	}
	for _, e := range m.Entries {
		for dir := filepath.Dir(filepath.FromSlash(e.Path)); dir != "."; dir = filepath.Dir(dir) {
			if isFile[filepath.ToSlash(dir)] {
				return fmt.Errorf("entry %s is inside a file", e.Path)
			}
		}
	}
	return nil
}

func sameManifest(a, b Manifest) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func (r *receiver) handleHello(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"name": r.cfg.Name, "protocol": protocolVersion})
}

func (r *receiver) handleManifest(w http.ResponseWriter, req *http.Request) {
	if req.Method != "POST" {
		http.Error(w, "method", 405)
		return
	}
	var m Manifest
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 32<<20)).Decode(&m); err != nil {
		http.Error(w, "bad manifest", 400)
		return
	}
	if err := validManifest(m); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	l, ok := r.acquire(w, m.ID, time.Minute)
	if !ok {
		return
	}
	defer l.Unlock()
	rj, err := l.job(m.ID)
	switch {
	case err == nil && (rj.Done || rj.Plan != nil):
		// Completed, or verified and part-way through publishing: nothing left to upload.
		if !sameManifest(rj.Manifest, m) {
			http.Error(w, "this transfer already completed with different content", 409)
			return
		}
		res := Resume{Offsets: make([]int64, len(m.Entries)), Done: rj.Done, Saved: rj.Saved}
		for i, e := range m.Entries {
			res.Offsets[i] = e.Size
		}
		writeJSONResponse(w, res)
		return
	case err == nil && !sameManifest(rj.Manifest, m):
		// The sender's files changed since it started (or it re-hashed after a
		// failed check). Start this job over rather than refusing it forever.
		_ = os.RemoveAll(r.staging(m.ID))
	case err != nil && !errors.Is(err, os.ErrNotExist):
		http.Error(w, "receiver state unreadable", 500)
		return
	}
	res := Resume{Offsets: make([]int64, len(m.Entries))}
	var needed uint64
	for i, e := range m.Entries {
		if e.Dir {
			continue
		}
		if fi, err := os.Stat(r.filePath(m, i)); err == nil {
			if fi.Size() > e.Size {
				r.discard(m, i)
			} else {
				res.Offsets[i] = fi.Size()
			}
		}
		needed += uint64(e.Size - res.Offsets[i])
	}
	if err := os.MkdirAll(r.staging(m.ID), 0700); err != nil {
		http.Error(w, "storage", 500)
		return
	}
	if free := freeSpace(r.staging(m.ID)); needed > free {
		http.Error(w, fmt.Sprintf("not enough disk space on receiver: need %s, have %s", humanSize(int64(needed)), humanSize(int64(free))), 507)
		return
	}
	from := ""
	if id, err := remoteIdentity(req); err == nil {
		from = id.Node
	}
	if err := l.saveJob(m.ID, receiverJob{Manifest: m, From: from}); err != nil {
		http.Error(w, "storage", 500)
		return
	}
	writeJSONResponse(w, res)
}

// handleFile streams the remainder of one file, starting at X-Offset, straight to disk,
// hashing it on the way. If the connection drops, everything written so far is kept
// and the sender resumes from there. At the end the hash must match the sender's.
func (r *receiver) handleFile(w http.ResponseWriter, req *http.Request) {
	if req.Method != "PUT" {
		http.Error(w, "method", 405)
		return
	}
	parts := strings.Split(strings.TrimPrefix(req.URL.Path, "/v1/file/"), "/")
	if len(parts) != 2 || !validJobID(parts[0]) {
		http.Error(w, "path", 400)
		return
	}
	id := parts[0]
	i, err := strconv.Atoi(parts[1])
	if err != nil || i < 0 {
		http.Error(w, "index", 400)
		return
	}
	l, slot, ok := r.acquireFile(w, id, i, 10*time.Second)
	if !ok {
		return
	}
	defer l.RUnlock()
	defer slot.Unlock()
	rc := http.NewResponseController(w)
	body := &deadlineReader{r: req.Body, rc: rc}
	r.mu.Lock()
	slot.kick = func() { body.stop.Store(true); _ = rc.SetReadDeadline(time.Now()) }
	r.mu.Unlock()
	defer func() { r.mu.Lock(); slot.kick = nil; r.mu.Unlock() }()

	rj, err := l.job(id)
	if err != nil || rj.Done || rj.Plan != nil {
		http.Error(w, "unknown job", 404)
		return
	}
	m := rj.Manifest
	if i >= len(m.Entries) || m.Entries[i].Dir {
		http.Error(w, "invalid index", 400)
		return
	}
	e := m.Entries[i]
	offset, err := strconv.ParseInt(req.Header.Get("X-Offset"), 10, 64)
	length := req.ContentLength
	if v := req.Header.Get("X-Length"); v != "" {
		length, err = strconv.ParseInt(v, 10, 64)
	}
	if err != nil || offset < 0 || offset > e.Size || length != e.Size-offset {
		http.Error(w, "invalid range", 400)
		return
	}
	p := r.filePath(m, i)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		http.Error(w, "storage", 500)
		return
	}
	if err := os.MkdirAll(filepath.Dir(r.statePath(id, i, "")), 0700); err != nil {
		http.Error(w, "storage", 500)
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		http.Error(w, "storage", 500)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.Error(w, "storage", 500)
		return
	}
	if info.Size() != offset {
		w.Header().Set("X-Offset", strconv.FormatInt(info.Size(), 10))
		http.Error(w, "offset conflict", 409)
		return
	}
	h, err := r.resumeHash(id, i, p, offset)
	if err != nil {
		http.Error(w, "storage", 500)
		return
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		http.Error(w, "storage", 500)
		return
	}
	_ = os.Remove(r.statePath(id, i, "ok"))
	out := &errorWriter{w: f}
	n, copyErr := io.CopyBuffer(io.MultiWriter(out, h), io.LimitReader(body, length), make([]byte, 1<<20))
	syncErr := f.Sync()
	if syncErr == nil && !out.failed {
		r.saveHash(id, i, offset+n, h)
	} else {
		// The disk and the checksum may disagree; a resume re-reads the file instead.
		_ = os.Remove(r.statePath(id, i, "partial"))
	}
	if copyErr != nil || syncErr != nil || n != length {
		// Keep the written prefix on disk; the sender asks for offsets and continues.
		w.Header().Set("X-Offset", strconv.FormatInt(offset+n, 10))
		http.Error(w, "incomplete upload", 409)
		return
	}
	// Read to the end of the body, which is where the sender's checksum arrives.
	if extra, err := io.Copy(io.Discard, io.LimitReader(body, 1)); err != nil || extra > 0 {
		w.Header().Set("X-Offset", strconv.FormatInt(e.Size, 10))
		http.Error(w, "body longer than declared", 400)
		return
	}
	want := req.Trailer.Get(checksumTrailer)
	if want == "" {
		want = e.Hash // protocol-2 senders put it in the manifest
	}
	got := hex.EncodeToString(h.Sum(nil))
	if want != got {
		r.discard(m, i)
		http.Error(w, "checksum mismatch; send the file again", 422)
		return
	}
	if err := os.WriteFile(r.statePath(id, i, "ok"), []byte(got), 0600); err != nil {
		http.Error(w, "storage", 500)
		return
	}
	_ = os.Remove(r.statePath(id, i, "partial"))
	w.Header().Set("X-Offset", strconv.FormatInt(e.Size, 10))
	w.WriteHeader(204)
}

// deadlineReader extends the connection's read deadline while data keeps arriving.
type deadlineReader struct {
	r    io.Reader
	rc   *http.ResponseController
	last time.Time
	stop atomic.Bool
}

func (d *deadlineReader) Read(b []byte) (int, error) {
	if d.stop.Load() {
		return 0, fmt.Errorf("superseded by a newer connection")
	}
	if time.Since(d.last) > time.Second {
		_ = d.rc.SetReadDeadline(time.Now().Add(idleTimeout))
		d.last = time.Now()
	}
	return d.r.Read(b)
}

// uniqueName returns dir/name, or "name (1).ext", "name (2).ext", … if taken.
func uniqueName(dir, name string, taken map[string]bool) (string, error) {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if ext == name {
		stem, ext = name, ""
	}
	for n := 0; n < 10000; n++ {
		candidate := name
		if n > 0 {
			candidate = fmt.Sprintf("%s (%d)%s", stem, n, ext)
		}
		p := filepath.Join(dir, candidate)
		if taken[p] {
			continue
		}
		if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
			return p, nil
		}
	}
	return "", fmt.Errorf("too many files named %s", name)
}

func (r *receiver) handleFinish(w http.ResponseWriter, req *http.Request) {
	if req.Method != "POST" {
		http.Error(w, "method", 405)
		return
	}
	id := strings.TrimPrefix(req.URL.Path, "/v1/finish/")
	if !validJobID(id) {
		http.Error(w, "id", 400)
		return
	}
	l, ok := r.acquire(w, id, time.Minute)
	if !ok {
		return
	}
	defer l.Unlock()
	rj, err := l.job(id)
	if err != nil {
		http.Error(w, "unknown job", 404)
		return
	}
	if rj.Done {
		writeJSONResponse(w, Resume{Done: true, Saved: rj.Saved})
		return
	}
	m := rj.Manifest
	if rj.Plan == nil {
		var bad []int
		for i, e := range m.Entries {
			if e.Dir {
				continue
			}
			p := r.filePath(m, i)
			if e.Size == 0 {
				_ = os.MkdirAll(filepath.Dir(p), 0700)
				if f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0600); err == nil {
					f.Close()
				}
			}
			fi, err := os.Stat(p)
			if err != nil || fi.Size() != e.Size {
				http.Error(w, "incomplete file", 409)
				return
			}
			if !r.verified(m, i) {
				// Discard only the unverified file; the sender re-checks its source and resends it.
				r.discard(m, i)
				bad = append(bad, i)
				continue
			}
			if e.Mtime > 0 {
				_ = os.Chtimes(p, time.Now(), time.Unix(0, e.Mtime))
			}
		}
		if len(bad) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(422)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "checksum mismatch", "entries": bad})
			return
		}
		for i, e := range m.Entries {
			if e.Dir {
				if err := os.MkdirAll(r.filePath(m, i), 0700); err != nil {
					http.Error(w, "storage", 500)
					return
				}
			}
		}
		// Decide every final name first and record the plan, so a crash part-way
		// through publishing resumes instead of losing files.
		r.mu.Lock()
		plan := map[string]string{}
		taken := map[string]bool{}
		for _, e := range m.Entries {
			top := strings.SplitN(e.Path, "/", 2)[0]
			if _, ok := plan[top]; ok {
				continue
			}
			dest, err := uniqueName(r.cfg.Inbox, top, taken)
			if err != nil {
				r.mu.Unlock()
				http.Error(w, err.Error(), 500)
				return
			}
			plan[top], taken[dest] = dest, true
		}
		r.mu.Unlock()
		rj.Plan = plan
		if err := l.saveJob(id, rj); err != nil {
			http.Error(w, "storage", 500)
			return
		}
	}
	var saved []string
	for _, e := range m.Entries {
		top := strings.SplitN(e.Path, "/", 2)[0]
		dest := rj.Plan[top]
		if e.Path != top || dest == "" {
			continue
		}
		src := filepath.Join(r.staging(id), top)
		if _, err := os.Lstat(src); err == nil {
			if err := os.Rename(src, dest); err != nil {
				http.Error(w, "storage", 500)
				return
			}
		} else if _, err := os.Lstat(dest); err != nil {
			http.Error(w, "staged file missing", 500)
			return
		}
		saved = append(saved, dest)
	}
	_ = os.RemoveAll(r.staging(id))
	_ = os.Remove(filepath.Dir(r.staging(id))) // only succeeds once no other transfer is staged
	rj.Done, rj.Saved = true, saved
	_ = l.saveJob(id, rj)
	var size int64
	for _, e := range m.Entries {
		size += e.Size
	}
	var actions []notifyAction
	if len(saved) == 1 {
		actions = append(actions, notifyAction{"Open", saved[0]})
	}
	actions = append(actions, notifyAction{"Show in folder", r.cfg.Inbox})
	notify("Received from "+shortNode(rj.From), summarize(saved)+" · "+humanSize(size), "folder-download", actions...)
	writeJSONResponse(w, Resume{Done: true, Saved: saved})
}

// verified reports whether file i was checked against the sender's checksum when it arrived.
func (r *receiver) verified(m Manifest, i int) bool {
	e := m.Entries[i]
	if e.Size == 0 {
		return true
	}
	ok, err := os.ReadFile(r.statePath(m.ID, i, "ok"))
	if err == nil {
		return len(ok) == 64 && (e.Hash == "" || string(ok) == e.Hash)
	}
	// Nothing recorded (e.g. received by an older version): only a manifest checksum can vouch for it.
	if e.Hash == "" {
		return false
	}
	h, err := fileHash(r.filePath(m, i))
	return err == nil && h == e.Hash
}

func writeJSONResponse(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (r *receiver) handler() http.Handler {
	mux := http.NewServeMux()
	guard := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			if r.auth(w, req) {
				h(w, req)
			}
		}
	}
	mux.HandleFunc("/v1/hello", guard(r.handleHello))
	mux.HandleFunc("/v1/health", guard(r.handleHello))
	mux.HandleFunc("/v1/manifest", guard(r.handleManifest))
	mux.HandleFunc("/v1/file/", guard(r.handleFile))
	mux.HandleFunc("/v1/finish/", guard(r.handleFinish))
	mux.HandleFunc("/v1/clip", guard(r.handleShortClip))
	(&browserServer{}).register(mux)
	r.registerWidgetAPI(mux)
	return mux
}

// pruneReceiver removes abandoned partial transfers and old receipts.
func pruneReceiver(inbox string) {
	files, _ := filepath.Glob(filepath.Join(dataDir(), "receiver-jobs", "*.json"))
	for _, f := range files {
		fi, err := os.Stat(f)
		if err != nil {
			continue
		}
		id := strings.TrimSuffix(filepath.Base(f), ".json")
		rj, err := loadReceiverJob(id)
		age := time.Since(fi.ModTime())
		if (err == nil && rj.Done && age > 30*24*time.Hour) || (err == nil && !rj.Done && age > 7*24*time.Hour) {
			_ = os.RemoveAll(filepath.Join(inbox, ".sendkit-partial", id))
			_ = os.Remove(f)
		}
	}
}

func freeSpace(path string) uint64 {
	var s syscall.Statfs_t
	if syscall.Statfs(path, &s) != nil {
		return 0
	}
	return s.Bavail * uint64(s.Bsize)
}
