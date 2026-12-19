package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Remote commands for the phone widget. Only commands listed in commands.json (next to
// config.json) can run, each as an argv list without a shell, as the user running the
// service. Like the rest of the widget API, only devices on this device's own Tailscale
// account may list or run them.
//
//   GET  /h/api/commands      the allowlist with each command's last run
//   POST /h/api/run/<id>      start one; 409 if it is already running
//   POST /h/api/clip          {"text": "…"} from the phone into this PC's clipboard
//
// commands.json:
//
//   [
//     {"id": "backup", "label": "Backup", "token": "bak", "run": ["/home/me/bin/backup.sh"], "timeout": "30m"},
//     {"id": "off", "label": "Shut down", "token": "off", "run": ["systemctl", "poweroff"], "confirm": true}
//   ]

type Command struct {
	ID      string   `json:"id"`
	Label   string   `json:"label"`
	Token   string   `json:"token,omitempty"` // short code shown on the key, e.g. "bak"
	Run     []string `json:"run"`
	Timeout string   `json:"timeout,omitempty"` // default 10m, at most 24h
	Dir     string   `json:"dir,omitempty"`
	Confirm bool     `json:"confirm,omitempty"` // the widget asks before running it
}

type commandRun struct {
	State    string    `json:"state"` // idle | running | ok | fail
	Started  time.Time `json:"started,omitempty"`
	Finished time.Time `json:"finished,omitempty"`
	Exit     int       `json:"exit,omitempty"`
	Tail     string    `json:"tail,omitempty"` // last lines of output
}

type commandView struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Token   string `json:"token"`
	Confirm bool   `json:"confirm,omitempty"`
	commandRun
}

const (
	defaultCommandTimeout = 10 * time.Minute
	maxCommandTimeout     = 24 * time.Hour
	commandTailBytes      = 2 << 10
	maxPhoneClip          = 1 << 20
)

func commandsPath() string { return filepath.Join(dataDir(), "commands.json") }

// loadCommands reads the allowlist on every request, so edits apply without a restart.
// A missing file is an empty list.
func loadCommands() ([]Command, error) {
	b, err := os.ReadFile(commandsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cmds []Command
	if err := json.Unmarshal(b, &cmds); err != nil {
		return nil, fmt.Errorf("commands.json: %w", err)
	}
	seen := map[string]bool{}
	for i, c := range cmds {
		if c.ID == "" || strings.ContainsAny(c.ID, "/ ") || seen[c.ID] {
			return nil, fmt.Errorf("commands.json: entry %d needs a unique id without spaces or slashes", i+1)
		}
		if len(c.Run) == 0 || c.Run[0] == "" {
			return nil, fmt.Errorf("commands.json: %s has no run command", c.ID)
		}
		if _, err := c.timeout(); err != nil {
			return nil, fmt.Errorf("commands.json: %s: %w", c.ID, err)
		}
		seen[c.ID] = true
	}
	return cmds, nil
}

func (c Command) timeout() (time.Duration, error) {
	if c.Timeout == "" {
		return defaultCommandTimeout, nil
	}
	d, err := time.ParseDuration(c.Timeout)
	if err != nil || d <= 0 || d > maxCommandTimeout {
		return 0, fmt.Errorf("timeout must be a duration up to 24h, like 30m")
	}
	return d, nil
}

func (c Command) token() string {
	if c.Token != "" {
		return c.Token
	}
	if len(c.ID) > 3 {
		return c.ID[:3]
	}
	return c.ID
}

// runner keeps the last run of each command in memory; a restart resets them to idle.
type runner struct {
	mu   sync.Mutex
	runs map[string]commandRun
}

var commandRunner = &runner{runs: map[string]commandRun{}}

func (rn *runner) get(id string) commandRun {
	rn.mu.Lock()
	defer rn.mu.Unlock()
	if r, ok := rn.runs[id]; ok {
		return r
	}
	return commandRun{State: "idle"}
}

// start runs c in the background. It reports false if c is already running.
func (rn *runner) start(c Command) (commandRun, bool) {
	rn.mu.Lock()
	if rn.runs[c.ID].State == "running" {
		r := rn.runs[c.ID]
		rn.mu.Unlock()
		return r, false
	}
	run := commandRun{State: "running", Started: time.Now()}
	rn.runs[c.ID] = run
	rn.mu.Unlock()

	go func() {
		timeout, _ := c.timeout()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, c.Run[0], c.Run[1:]...)
		cmd.Dir = c.Dir
		var out tailBuffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		done := commandRun{State: "ok", Started: run.Started, Finished: time.Now(), Tail: out.String()}
		if err != nil {
			done.State, done.Exit = "fail", -1
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				done.Exit = exitErr.ExitCode()
			}
			if ctx.Err() != nil {
				done.Tail = strings.TrimSpace(done.Tail + "\n(timed out after " + timeout.String() + ")")
			} else if done.Exit == -1 {
				done.Tail = strings.TrimSpace(done.Tail + "\n" + err.Error())
			}
			notify(c.Label+" failed", lastLine(done.Tail), "dialog-error")
		}
		rn.mu.Lock()
		rn.runs[c.ID] = done
		rn.mu.Unlock()
	}()
	return run, true
}

// tailBuffer keeps only the last commandTailBytes of output.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > commandTailBytes {
		t.buf = t.buf[len(t.buf)-commandTailBytes:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(bytes.ToValidUTF8(t.buf, nil)))
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

func (r *receiver) handleCommands(w http.ResponseWriter, req *http.Request) {
	cmds, err := loadCommands()
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	views := make([]commandView, 0, len(cmds))
	for _, c := range cmds {
		views = append(views, commandView{ID: c.ID, Label: c.Label, Token: c.token(), Confirm: c.Confirm, commandRun: commandRunner.get(c.ID)})
	}
	writeJSONResponse(w, map[string]any{"device": r.cfg.Name, "commands": views})
}

func (r *receiver) handleRun(w http.ResponseWriter, req *http.Request) {
	if !strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") {
		apiErr(w, http.StatusUnsupportedMediaType, "send Content-Type: application/json")
		return
	}
	id := strings.TrimPrefix(req.URL.Path, "/h/api/run/")
	cmds, err := loadCommands()
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, c := range cmds {
		if c.ID != id {
			continue
		}
		run, started := commandRunner.start(c)
		view := commandView{ID: c.ID, Label: c.Label, Token: c.token(), Confirm: c.Confirm, commandRun: run}
		w.Header().Set("Content-Type", "application/json")
		if !started {
			w.WriteHeader(http.StatusConflict)
		} else {
			w.WriteHeader(http.StatusAccepted)
		}
		_ = json.NewEncoder(w).Encode(view)
		return
	}
	apiErr(w, http.StatusNotFound, "no command "+id+" in commands.json")
}

// handlePhoneClip puts text from the phone into this PC's clipboard. If the service has
// no desktop session to reach, it says so and shows the text in a notification instead.
// The text is never written to the service log.
func (r *receiver) handlePhoneClip(w http.ResponseWriter, req *http.Request) {
	if !strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") {
		apiErr(w, http.StatusUnsupportedMediaType, "send Content-Type: application/json")
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxPhoneClip+4096)).Decode(&body); err != nil {
		apiErr(w, http.StatusBadRequest, "body must be JSON like {\"text\": \"…\"}")
		return
	}
	if body.Text == "" || len(body.Text) > maxPhoneClip {
		apiErr(w, http.StatusBadRequest, "text must be 1 byte to 1 MiB")
		return
	}
	who := "phone"
	if id, err := remoteIdentity(req); err == nil && id.Node != "" {
		who = shortNode(id.Node)
	}
	copied := setDesktopClipboard(body.Text) == nil
	if copied {
		notify("Clipboard from "+who, clip(strings.Join(strings.Fields(body.Text), " "), 120), "edit-paste")
	} else {
		notify("Text from "+who+" (clipboard unavailable)", clip(body.Text, 400), "edit-paste")
	}
	writeJSONResponse(w, map[string]any{"copied": copied})
}
