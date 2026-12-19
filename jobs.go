package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Job struct {
	ID              string    `json:"id"`
	Paths           []string  `json:"paths"`
	Target          string    `json:"target"`
	Address         string    `json:"address,omitempty"`
	Method          string    `json:"method"`
	ZipMode         string    `json:"zip_mode"`
	ArchiveName     string    `json:"archive_name,omitempty"`
	State           string    `json:"state"`
	Error           string    `json:"error,omitempty"`
	Total           int64     `json:"total"`
	Done            int64     `json:"done"`
	Started         time.Time `json:"started"`
	Updated         time.Time `json:"updated"`
	CancelRequested bool      `json:"cancel_requested,omitempty"`
	Saved           []string  `json:"saved,omitempty"`
	// Queued jobs send from a stash (Sendkit's own copy of the files) and wait as
	// long as it takes for the device to come online.
	Queued bool     `json:"queued,omitempty"`
	Stash  []string `json:"stash,omitempty"`
	// Names are the original items, for display; Paths may point into the stash.
	Names []string `json:"names,omitempty"`
}

// label names what the job sends: "report.pdf", or "report.pdf and 2 more".
func (j Job) label() string {
	if len(j.Names) > 0 {
		return summarize(j.Names)
	}
	return summarize(j.Paths)
}

// Active states are picked up by the worker; paused jobs wait for `send retry`.
func (j Job) active() bool {
	switch j.State {
	case "queued", "preparing", "hashing", "transferring", "waiting", "verifying":
		return true
	}
	return false
}

var jobsMu sync.Mutex

func jobPath(id string) string { return filepath.Join(dataDir(), "jobs", id+".json") }
func validJobID(id string) bool {
	return len(id) == 16 && strings.Trim(id, "0123456789abcdef") == ""
}
func loadJob(id string) (Job, error) {
	var j Job
	if !validJobID(id) {
		return j, fmt.Errorf("invalid job ID")
	}
	b, err := os.ReadFile(jobPath(id))
	if err != nil {
		return j, err
	}
	err = json.Unmarshal(b, &j)
	return j, err
}
func saveJob(j Job) error {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	j.Updated = time.Now()
	return writeJSON(jobPath(j.ID), j)
}
func newJob(paths []string, target, address, method, zipMode, archiveName string) (Job, error) {
	id, err := randomHex(8)
	if err != nil {
		return Job{}, err
	}
	j := Job{ID: id, Paths: paths, Target: target, Address: address, Method: method, ZipMode: zipMode, ArchiveName: archiveName, State: "queued", Started: time.Now()}
	return j, saveJob(j)
}

// newQueuedJob stashes paths first, so the job survives the originals being deleted or moved.
func newQueuedJob(paths []string, target, address, method, zipMode, archiveName string, progress func(copied, total int64)) (Job, error) {
	id, err := randomHex(8)
	if err != nil {
		return Job{}, err
	}
	dirs, stashed, err := makeStash("j-"+id, paths, progress)
	if err != nil {
		return Job{}, err
	}
	j := Job{ID: id, Paths: stashed, Names: paths, Target: target, Address: address, Method: method, ZipMode: zipMode, ArchiveName: archiveName,
		State: "queued", Started: time.Now(), Queued: true, Stash: dirs}
	if err := saveJob(j); err != nil {
		removeStash(dirs)
		return Job{}, err
	}
	return j, nil
}

// releaseJobFiles deletes what a finished or cancelled job no longer needs.
func releaseJobFiles(j Job) {
	_ = os.RemoveAll(filepath.Join(dataDir(), "packages", j.ID))
	removeStash(j.Stash)
}
func listJobs() ([]Job, error) {
	files, err := filepath.Glob(filepath.Join(dataDir(), "jobs", "*.json"))
	if err != nil {
		return nil, err
	}
	var out []Job
	for _, f := range files {
		j, err := loadJob(strings.TrimSuffix(filepath.Base(f), ".json"))
		if err == nil {
			out = append(out, j)
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Started.After(out[k].Started) })
	return out, nil
}
func cancelJob(id string) error {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	j, err := loadJob(id)
	if err != nil {
		return err
	}
	switch j.State {
	case "complete", "failed", "cancelled":
		return fmt.Errorf("job is already %s", j.State)
	}
	// Nobody is working on it (paused, or queued with no service running): cancel now.
	if unlock, ok := lockJob(id); ok {
		unlock()
		j.State = "cancelled"
		releaseJobFiles(j)
	}
	j.CancelRequested = true
	return writeJSON(jobPath(j.ID), j)
}

// updateJob records progress. It keeps a concurrent cancel request and clears a stale error once things recover.
// Progress-only updates (same state and error) skip fsync: losing one after a crash only loses a progress figure.
func updateJob(j *Job, state string, done, total int64, err error) {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	if latest, e := loadJob(j.ID); e == nil && latest.CancelRequested {
		j.CancelRequested = true
	}
	prevState, prevErr := j.State, j.Error
	j.State, j.Done, j.Total = state, done, total
	if err != nil {
		j.Error = err.Error()
	} else if state != "waiting" {
		j.Error = ""
	}
	j.Updated = time.Now()
	_ = writeJSONFile(jobPath(j.ID), *j, j.State != prevState || j.Error != prevErr)
}

var errCancelled = errors.New("cancelled")

func checkCancel(ctx context.Context, j *Job) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	latest, err := loadJob(j.ID)
	if err == nil && latest.CancelRequested {
		return errCancelled
	}
	return nil
}

// lockJob takes an exclusive, process-wide lock so the background service and a
// foreground `send` never work on the same job at once. The kernel drops the lock if
// the process dies.
func lockJob(id string) (func(), bool) {
	dir := filepath.Join(dataDir(), "jobs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, false
	}
	f, err := os.OpenFile(filepath.Join(dir, id+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, false
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, true
}

// notifyJobResult tells the desktop how a background job ended, unless someone is watching it.
func notifyJobResult(id string) {
	j, err := loadJob(id)
	if err != nil || watched(id) {
		return
	}
	switch j.State {
	case "complete":
		notify("Sent to "+j.Target, j.label()+" · "+humanSize(j.Total), "document-send")
	case "failed":
		notify("Couldn't send to "+j.Target, j.label()+"\n"+j.Error+"\nTry again with: send retry "+j.ID, "dialog-error")
	}
}

func heartbeatPath() string { return filepath.Join(dataDir(), "service.alive") }
func touchHeartbeat() {
	_ = os.MkdirAll(dataDir(), 0700)
	now := time.Now()
	if err := os.Chtimes(heartbeatPath(), now, now); err != nil {
		_ = os.WriteFile(heartbeatPath(), []byte(fmt.Sprint(os.Getpid())), 0600)
	}
}

// serviceAlive reports whether `send serve` is running on this computer.
func serviceAlive() bool {
	fi, err := os.Stat(heartbeatPath())
	return err == nil && time.Since(fi.ModTime()) < 8*time.Second
}

// runJob performs one job if nobody else is. When ctx is cancelled the job is
// left resumable: paused for a foreground run, untouched for a service shutdown.
func runJob(ctx context.Context, id string, foreground bool) error {
	unlock, ok := lockJob(id)
	if !ok {
		return nil
	}
	defer unlock()
	j, err := loadJob(id)
	if err != nil {
		return err
	}
	if !j.active() {
		return nil
	}
	if j.CancelRequested {
		updateJob(&j, "cancelled", j.Done, j.Total, errCancelled)
		releaseJobFiles(j)
		return nil
	}
	switch j.Method {
	case "direct":
		err = sendDirect(ctx, &j)
	case "taildrop":
		err = sendTaildrop(ctx, &j)
	default:
		err = fmt.Errorf("unknown method %q", j.Method)
	}
	switch {
	case err == nil:
		releaseJobFiles(j)
	case errors.Is(err, errCancelled):
		updateJob(&j, "cancelled", j.Done, j.Total, errCancelled)
		releaseJobFiles(j)
	case ctx.Err() != nil:
		if foreground {
			updateJob(&j, "paused", j.Done, j.Total, fmt.Errorf("paused; resume with `send retry %s`", j.ID))
		}
	default:
		updateJob(&j, "failed", j.Done, j.Total, err)
	}
	return err
}
