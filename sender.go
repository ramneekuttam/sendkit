package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type peerTarget struct{ Name, Address, Token string }

// Tailnet traffic must never go through an HTTP proxy from the environment.
var transferClient = &http.Client{Transport: &http.Transport{
	Proxy:               nil,
	DialContext:         (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	MaxIdleConnsPerHost: parallelFiles + 2,
	IdleConnTimeout:     90 * time.Second,
	// Bigger buffers mean fewer syscalls per MiB than the 4 KiB defaults.
	WriteBufferSize: 256 << 10,
	ReadBufferSize:  64 << 10,
}}

type statusError struct {
	code int
	msg  string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%d %s: %s", e.code, http.StatusText(e.code), e.msg)
}

var errSourceChanged = errors.New("source file changed while sending; re-checking it")

// retryable separates passing trouble (network drops, receiver restarting) from
// problems that waiting won't fix (not trusted, disk full, bad request).
func retryable(err error) bool {
	var ve *versionError
	if errors.As(err, &ve) {
		return false
	}
	var se *statusError
	if errors.As(err, &se) {
		switch se.code {
		case 409, 423, 429, 404, 502, 503, 504:
			return true
		}
		return se.code >= 500 && se.code != 507
	}
	return !errors.Is(err, errCancelled)
}

func describe(p peerTarget, err error) error {
	var ve *versionError
	if errors.As(err, &ve) {
		return fmt.Errorf("%s %v", p.Name, ve)
	}
	var se *statusError
	if errors.As(err, &se) {
		switch se.code {
		case 401, 403:
			return fmt.Errorf("%s refused this device: %s", p.Name, se.msg)
		case 507:
			return fmt.Errorf("%s: %s", p.Name, se.msg)
		}
		return fmt.Errorf("%s: %w", p.Name, err)
	}
	return fmt.Errorf("can't reach %s at %s (is Sendkit running there? check `systemctl --user status sendkit`): %v", p.Name, p.Address, err)
}

func resolveTarget(s Settings, name, address string) (peerTarget, error) {
	for _, p := range s.Peers {
		if strings.EqualFold(p.Name, name) {
			return peerTarget{p.Name, p.Address, p.Token}, nil
		}
	}
	if address != "" {
		return peerTarget{Name: name, Address: address}, nil
	}
	st, err := tailscaleStatus()
	if err != nil {
		return peerTarget{}, err
	}
	if st.Self.matches(name) {
		return peerTarget{}, fmt.Errorf("%s is this device", name)
	}
	for _, n := range st.Peer {
		if n.matches(name) && n.ipv4() != "" {
			return peerTarget{Name: n.name(), Address: "http://" + net.JoinHostPort(n.ipv4(), listenPort(s))}, nil
		}
	}
	return peerTarget{}, fmt.Errorf("no device named %q in your tailnet; see `send devices`", name)
}

func request(ctx context.Context, p peerTarget, method, path string, body io.Reader, length int64, headers map[string]string) (*http.Response, error) {
	if body == nil || length == 0 {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, method, p.Address+path, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = length
	if p.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.Token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return transferClient.Do(req)
}

func checkStatus(res *http.Response, want int) error {
	if res.StatusCode == want {
		return nil
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 512))
	return &statusError{res.StatusCode, strings.TrimSpace(string(b))}
}

func callJSON(ctx context.Context, p peerTarget, method, path string, in, out any, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	res, err := request(ctx, p, method, path, bytes.NewReader(body), int64(len(body)), map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return err
	}
	if err := checkStatus(res, 200); err != nil {
		return err
	}
	defer res.Body.Close()
	return json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(out)
}

// probePeer asks a device whether it runs Sendkit and trusts this device.
func probePeer(ctx context.Context, p peerTarget) (string, error) {
	var hello struct {
		Name     string `json:"name"`
		Protocol int    `json:"protocol"`
	}
	if err := callJSON(ctx, p, "GET", "/v1/hello", nil, &hello, 3*time.Second); err != nil {
		return "", err
	}
	if hello.Protocol != protocolVersion {
		return hello.Name, &versionError{theirs: hello.Protocol}
	}
	return hello.Name, nil
}

// versionError means the other device runs an incompatible Sendkit version.
type versionError struct{ theirs int }

func (e *versionError) Error() string {
	return fmt.Sprintf("runs a different Sendkit version (protocol %d, this device %d); install the same version on both", e.theirs, protocolVersion)
}

type backoff struct{ d time.Duration }

func (b *backoff) next() time.Duration {
	if b.d == 0 {
		b.d = 2 * time.Second
	} else if b.d *= 2; b.d > 30*time.Second {
		b.d = 30 * time.Second
	}
	return b.d
}
func (b *backoff) reset() { b.d = 0 }

// pause waits d, waking early if the job is cancelled.
func pause(ctx context.Context, j *Job, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if err := checkCancel(ctx, j); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return nil
}

// buildManifest packages the job's sources and lists them. It only stats files:
// content hashes are computed while sending, so data starts moving at once.
func buildManifest(j *Job) ([]Source, int64, Manifest, error) {
	updateJob(j, "preparing", j.Done, j.Total, nil)
	sources, total, err := prepare(*j)
	if err != nil {
		return nil, 0, Manifest{}, err
	}
	m := Manifest{ID: j.ID, Entries: make([]Entry, 0, len(sources))}
	for _, src := range sources {
		m.Entries = append(m.Entries, src.Entry)
	}
	return sources, total, m, nil
}

// parallelFiles is how many files upload at once. It hides per-file round trips
// and disk syncs when a folder holds many small files.
const parallelFiles = 4

func sendDirect(ctx context.Context, j *Job) error {
	s, err := readConfig()
	if err != nil {
		return err
	}
	peer, err := resolveTarget(s, j.Target, j.Address)
	if err != nil {
		return err
	}
	sources, total, manifest, err := buildManifest(j)
	if err != nil {
		return err
	}
	rebuild := func() error {
		sources, total, manifest, err = buildManifest(j)
		return err
	}
	var wait backoff
	verifyFailures := 0
	versionChecked := false
	retry := func(done int64, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		updateJob(j, "waiting", done, total, err)
		return pause(ctx, j, wait.next())
	}
	for {
		if err := checkCancel(ctx, j); err != nil {
			return err
		}
		if !versionChecked {
			if _, err := probePeer(ctx, peer); err != nil {
				var ve *versionError
				if errors.As(err, &ve) || !retryable(err) {
					return describe(peer, err)
				}
				if err := retry(j.Done, describe(peer, err)); err != nil {
					return err
				}
				continue
			}
			versionChecked = true
		}
		var state Resume
		err := callJSON(ctx, peer, "POST", "/v1/manifest", manifest, &state, 2*time.Minute)
		if err == nil && len(state.Offsets) != len(sources) {
			err = fmt.Errorf("receiver returned an invalid resume state")
		}
		var se *statusError
		if err != nil && (!retryable(err) || (errors.As(err, &se) && se.code == 409)) {
			return describe(peer, err)
		}
		if err != nil {
			if err := retry(j.Done, describe(peer, err)); err != nil {
				return err
			}
			continue
		}
		var done int64
		for i, src := range sources {
			if !src.Entry.Dir {
				if state.Offsets[i] < 0 || state.Offsets[i] > src.Entry.Size {
					return fmt.Errorf("receiver returned an invalid offset")
				}
				done += state.Offsets[i]
			}
		}
		if !state.Done {
			updateJob(j, "transferring", done, total, nil)
			sent, sendErr := uploadFiles(ctx, peer, j, sources, state.Offsets, done, total)
			if sent > 0 {
				wait.reset()
			}
			switch {
			case errors.Is(sendErr, errSourceChanged):
				if err := rebuild(); err != nil {
					return err
				}
				continue
			case errors.As(sendErr, &se) && se.code == 422:
				// The receiver's copy didn't match what was read here; it discarded it. Send it again.
				if verifyFailures++; verifyFailures > 3 {
					return fmt.Errorf("%s: data kept failing verification; check the disks on both devices", peer.Name)
				}
				continue
			case sendErr != nil:
				if errors.Is(sendErr, errCancelled) || ctx.Err() != nil {
					return firstErr(ctx.Err(), sendErr)
				}
				if !retryable(sendErr) {
					return describe(peer, sendErr)
				}
				if err := retry(done+sent, fmt.Errorf("connection interrupted, resuming: %v", describe(peer, sendErr))); err != nil {
					return err
				}
				continue
			}
			updateJob(j, "verifying", total, total, nil)
		}
		var result Resume
		err = callJSON(ctx, peer, "POST", "/v1/finish/"+j.ID, nil, &result, 30*time.Minute)
		if errors.As(err, &se) && se.code == 422 {
			// Some received files weren't verified. The receiver discarded them; re-read and resend them.
			if verifyFailures++; verifyFailures > 3 {
				return fmt.Errorf("%s: data kept failing verification; check the disks on both devices", peer.Name)
			}
			if err := rebuild(); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			if !retryable(err) {
				return describe(peer, err)
			}
			if err := retry(total, describe(peer, err)); err != nil {
				return err
			}
			continue
		}
		j.Saved = result.Saved
		updateJob(j, "complete", total, total, nil)
		return nil
	}
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// uploadFiles uploads every unfinished file, several at a time. One goroutine reports
// progress and watches for cancel requests; the first failure stops the rest.
// It returns the bytes sent in this attempt.
func uploadFiles(ctx context.Context, p peerTarget, j *Job, sources []Source, offsets []int64, base, total int64) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var sent atomic.Int64
	var cancelled atomic.Bool
	watcher := make(chan struct{})
	go func() {
		defer close(watcher)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if latest, err := loadJob(j.ID); err == nil && latest.CancelRequested {
				cancelled.Store(true)
				cancel()
				return
			}
			updateJob(j, "transferring", base+sent.Load(), total, nil)
		}
	}()

	var (
		once     sync.Once
		firstErr error
		wg       sync.WaitGroup
	)
	work := make(chan int)
	for w := 0; w < parallelFiles; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				if err := putFile(ctx, p, j, i, sources[i], offsets[i], &sent); err != nil {
					once.Do(func() { firstErr = err })
					cancel()
				}
			}
		}()
	}
feed:
	for i, src := range sources {
		if src.Entry.Dir || offsets[i] >= src.Entry.Size {
			continue
		}
		select {
		case work <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
	cancel()
	<-watcher
	if cancelled.Load() {
		return sent.Load(), errCancelled
	}
	return sent.Load(), firstErr
}

// hashingReader reads a file section, hashes it and counts it. At the end it checks
// that the file didn't change while it was read, then fills in the checksum trailer.
type hashingReader struct {
	r       io.Reader
	f       *os.File
	src     Source
	h       hash.Hash
	n       atomic.Int64
	sent    *atomic.Int64
	trailer http.Header
	eof     atomic.Bool
	changed atomic.Bool
}

func (c *hashingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	if n > 0 {
		c.h.Write(b[:n])
		c.n.Add(int64(n))
		c.sent.Add(int64(n))
	}
	if err == io.EOF && !c.eof.Load() {
		sum := hex.EncodeToString(c.h.Sum(nil))
		if fi, e := c.f.Stat(); e != nil || fi.Size() != c.src.Entry.Size || fi.ModTime().UnixNano() != c.src.Entry.Mtime {
			// Make the receiver reject this copy; the sender then starts over with the new version.
			c.changed.Store(true)
			sum = "changed"
		}
		c.trailer.Set(checksumTrailer, sum)
		c.eof.Store(true)
	}
	return n, err
}

const checksumTrailer = "X-Sha256"

// After the body is sent, the receiver flushes the file to disk. That can be slow on
// big files and slow disks, so it gets much longer than a data stall before giving up.
const flushTimeout = 10 * time.Minute

// putFile streams one file from offset in a single request, with its SHA-256 as a
// trailer. A watchdog drops the connection if it stalls.
func putFile(ctx context.Context, p peerTarget, j *Job, i int, src Source, offset int64, sent *atomic.Int64) error {
	f, err := os.Open(src.Local)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() != src.Entry.Size || fi.ModTime().UnixNano() != src.Entry.Mtime {
		return errSourceChanged
	}
	// The checksum covers the whole file, so a resumed upload first hashes what the receiver already has.
	h := sha256.New()
	if offset > 0 {
		if _, err := io.Copy(h, io.NewSectionReader(f, 0, offset)); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	length := src.Entry.Size - offset
	body := &hashingReader{r: io.NewSectionReader(f, offset, length), f: f, src: src, h: h, sent: sent, trailer: http.Header{checksumTrailer: nil}}
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stalled atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		last, lastAt := int64(-1), time.Now()
		for {
			select {
			case <-reqCtx.Done():
				return
			case <-ticker.C:
			}
			limit := idleTimeout
			if body.eof.Load() {
				limit = flushTimeout
			}
			if n := body.n.Load(); n != last {
				last, lastAt = n, time.Now()
			} else if time.Since(lastAt) > limit {
				stalled.Store(true)
				cancel()
				return
			}
		}
	}()
	req, err := http.NewRequestWithContext(reqCtx, "PUT", fmt.Sprintf("%s/v1/file/%s/%d", p.Address, j.ID, i), body)
	if err != nil {
		return err
	}
	// Trailers need chunked encoding, so the length travels in a header.
	req.ContentLength = -1
	req.Trailer = body.trailer
	req.Header.Set("X-Offset", strconv.FormatInt(offset, 10))
	req.Header.Set("X-Length", strconv.FormatInt(length, 10))
	if p.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.Token)
	}
	res, err := transferClient.Do(req)
	cancel()
	wg.Wait()
	switch {
	case body.changed.Load():
		if err == nil {
			res.Body.Close()
		}
		return errSourceChanged
	case stalled.Load():
		return fmt.Errorf("no data moved for %s", idleTimeout)
	case err != nil:
		return err
	}
	if err := checkStatus(res, 204); err != nil {
		return err
	}
	res.Body.Close()
	return nil
}

func sendTaildrop(ctx context.Context, j *Job) error {
	updateJob(j, "preparing", 0, 0, nil)
	sources, total, err := prepare(*j)
	if err != nil {
		return err
	}
	// Taildrop accepts files only. Pack folders as archives, regardless of the ZIP flag.
	if j.ZipMode == "" {
		var paths []string
		for i, p := range j.Paths {
			st, err := os.Stat(p)
			if err != nil {
				return err
			}
			if st.IsDir() {
				out := fmt.Sprintf("%s/packages/%s/%02d-%s.zip", dataDir(), j.ID, i+1, st.Name())
				if _, err := os.Stat(out); os.IsNotExist(err) {
					if err := createZip(out, []string{p}); err != nil {
						return err
					}
				}
				paths = append(paths, out)
			} else {
				paths = append(paths, p)
			}
		}
		if sources, total, err = collect(paths); err != nil {
			return err
		}
	}
	target := j.Target
	if j.Address != "" {
		target = j.Address
	}
	updateJob(j, "transferring", 0, total, nil)
	var done int64
	for _, src := range sources {
		if src.Entry.Dir {
			continue
		}
		var wait backoff
		for attempt := 1; ; attempt++ {
			if err := checkCancel(ctx, j); err != nil {
				return err
			}
			out, err := exec.CommandContext(ctx, "tailscale", "file", "cp", src.Local, target+":").CombinedOutput()
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			msg := fmt.Errorf("taildrop %s: %s", src.Entry.Path, strings.TrimSpace(string(out)))
			if attempt >= 4 && !j.Queued {
				return fmt.Errorf("%v (open the Tailscale app on %s and try `send retry %s`)", msg, j.Target, j.ID)
			}
			if j.Queued && attempt >= 4 {
				msg = fmt.Errorf("waiting for %s to come online (%v)", j.Target, msg)
			}
			updateJob(j, "waiting", done, total, msg)
			if err := pause(ctx, j, wait.next()*2); err != nil {
				return err
			}
		}
		done += src.Entry.Size
		updateJob(j, "transferring", done, total, nil)
	}
	updateJob(j, "complete", total, total, nil)
	return nil
}
