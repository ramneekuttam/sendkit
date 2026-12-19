package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeCommands(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dataDir(), "commands.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func listCommands(t *testing.T, url string) map[string]commandView {
	t.Helper()
	code, body, _ := get(t, url+"/h/api/commands", nil)
	if code != 200 {
		t.Fatalf("commands %d %s", code, body)
	}
	var res struct {
		Commands []commandView `json:"commands"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatal(err)
	}
	out := map[string]commandView{}
	for _, c := range res.Commands {
		out[c.ID] = c
	}
	return out
}

func postJSON(t *testing.T, url, body string) int {
	t.Helper()
	res := call(t, "POST", url, strings.NewReader(body), map[string]string{"Content-Type": "application/json"})
	res.Body.Close()
	return res.StatusCode
}

func waitState(t *testing.T, url, id, want string) commandView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c := listCommands(t, url)[id]; c.State == want {
			return c
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s never reached %s", id, want)
	return commandView{}
}

func TestCommandsRunFromAllowlistOnly(t *testing.T) {
	url := newWidgetServer(t)
	commandRunner = &runner{runs: map[string]commandRun{}}
	if len(listCommands(t, url)) != 0 {
		t.Fatal("missing commands.json should be an empty list")
	}
	writeCommands(t, `[
		{"id": "hello", "label": "Hello", "token": "hi", "run": ["sh", "-c", "echo hello from $0"], "confirm": true},
		{"id": "boom", "label": "Boom", "run": ["sh", "-c", "echo bad >&2; exit 3"]},
		{"id": "slow", "label": "Slow", "run": ["sleep", "5"], "timeout": "200ms"}
	]`)
	cmds := listCommands(t, url)
	if cmds["hello"].State != "idle" || cmds["hello"].Token != "hi" || cmds["boom"].Token != "boo" || !cmds["hello"].Confirm || cmds["boom"].Confirm {
		t.Fatalf("listing %+v", cmds)
	}

	if code := postJSON(t, url+"/h/api/run/hello", `{}`); code != 202 {
		t.Fatalf("run hello %d", code)
	}
	if c := waitState(t, url, "hello", "ok"); !strings.Contains(c.Tail, "hello from sh") {
		t.Fatalf("hello output %q", c.Tail)
	}

	postJSON(t, url+"/h/api/run/boom", `{}`)
	if c := waitState(t, url, "boom", "fail"); c.Exit != 3 || !strings.Contains(c.Tail, "bad") {
		t.Fatalf("boom %+v", c)
	}

	postJSON(t, url+"/h/api/run/slow", `{}`)
	if code := postJSON(t, url+"/h/api/run/slow", `{}`); code != 409 {
		t.Fatalf("second run of a running command got %d", code)
	}
	if c := waitState(t, url, "slow", "fail"); !strings.Contains(c.Tail, "timed out") {
		t.Fatalf("slow %+v", c)
	}

	if code := postJSON(t, url+"/h/api/run/rm", `{}`); code != 404 {
		t.Fatalf("unlisted command got %d", code)
	}
	res := call(t, "POST", url+"/h/api/run/hello", strings.NewReader("x"), map[string]string{"Content-Type": "text/plain"})
	res.Body.Close()
	if res.StatusCode != 415 {
		t.Fatalf("non-JSON run got %d", res.StatusCode)
	}
}

func TestCommandsNeedSameAccount(t *testing.T) {
	url := newWidgetServer(t)
	writeCommands(t, `[{"id": "hello", "label": "Hello", "run": ["true"]}]`)
	setOwner(t, 2)
	if code, _, _ := get(t, url+"/h/api/commands", nil); code != 403 {
		t.Fatalf("other account listed commands: %d", code)
	}
	if code := postJSON(t, url+"/h/api/run/hello", `{}`); code != 403 {
		t.Fatalf("other account ran a command: %d", code)
	}
}

func TestCommandsRejectBadConfig(t *testing.T) {
	url := newWidgetServer(t)
	for _, bad := range []string{
		`not json`,
		`[{"id": "", "run": ["true"]}]`,
		`[{"id": "a b", "run": ["true"]}]`,
		`[{"id": "x", "run": []}]`,
		`[{"id": "x", "run": ["true"]}, {"id": "x", "run": ["true"]}]`,
		`[{"id": "x", "run": ["true"], "timeout": "48h"}]`,
	} {
		writeCommands(t, bad)
		if code, _, _ := get(t, url+"/h/api/commands", nil); code != 500 {
			t.Errorf("config %s: got %d, want 500", bad, code)
		}
	}
}

func TestPhoneClipSetsClipboard(t *testing.T) {
	url := newWidgetServer(t)
	var got string
	old := setDesktopClipboard
	t.Cleanup(func() { setDesktopClipboard = old })
	setDesktopClipboard = func(text string) error { got = text; return nil }

	res := call(t, "POST", url+"/h/api/clip", strings.NewReader(`{"text": "ssh gg@host"}`), map[string]string{"Content-Type": "application/json"})
	var out struct{ Copied bool }
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	if res.StatusCode != 200 || !out.Copied || got != "ssh gg@host" {
		t.Fatalf("clip %d %+v %q", res.StatusCode, out, got)
	}

	setDesktopClipboard = func(string) error { return errors.New("no display") }
	res = call(t, "POST", url+"/h/api/clip", strings.NewReader(`{"text": "x"}`), map[string]string{"Content-Type": "application/json"})
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	if res.StatusCode != 200 || out.Copied {
		t.Fatalf("clip without display %d %+v", res.StatusCode, out)
	}

	if code := postJSON(t, url+"/h/api/clip", `{"text": ""}`); code != 400 {
		t.Fatalf("empty text got %d", code)
	}
	res = call(t, "POST", url+"/h/api/clip", strings.NewReader(`text=x`), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	res.Body.Close()
	if res.StatusCode != 415 {
		t.Fatalf("form post got %d", res.StatusCode)
	}
}
