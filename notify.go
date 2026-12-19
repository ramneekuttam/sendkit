package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Desktop notifications go through notify-send. They are skipped quietly when
// there is no desktop session, and can be turned off with
// `send settings set notifications off`.

// notifyAction is a button on a notification; clicking it opens Path.
type notifyAction struct{ Label, Path string }

// Replaced in tests.
var notifyFunc = sendNotification

func notify(title, body, icon string, actions ...notifyAction) {
	if s, err := readConfig(); err == nil && s.Quiet {
		return
	}
	go notifyFunc(title, body, icon, actions)
}

func sendNotification(title, body, icon string, actions []notifyAction) {
	if _, err := exec.LookPath("notify-send"); err != nil {
		return
	}
	env := os.Environ()
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		bus := fmt.Sprintf("/run/user/%d/bus", os.Getuid())
		if _, err := os.Stat(bus); err != nil {
			return
		}
		env = append(env, "DBUS_SESSION_BUS_ADDRESS=unix:path="+bus)
	}
	args := []string{"--app-name=Sendkit", "--icon=" + icon, title, body}
	for i, a := range actions {
		args = append(args, fmt.Sprintf("--action=%d=%s", i, a.Label))
	}
	// With actions, notify-send waits until the notification is clicked or dismissed.
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	cmd := exec.CommandContext(ctx, "notify-send", args...)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		if len(actions) > 0 {
			// Older notify-send without --action: show it without buttons.
			cmd = exec.CommandContext(ctx, "notify-send", args[:4]...)
			cmd.Env = env
			_ = cmd.Run()
		}
		return
	}
	choice := strings.TrimSpace(string(out))
	for i, a := range actions {
		if choice == fmt.Sprint(i) {
			open := exec.Command("xdg-open", a.Path)
			open.Env = env
			_ = open.Start()
			go func() { _ = open.Wait() }()
		}
	}
}

// Batching: a browser that uploads fifty photos produces one notification, sent a
// few seconds after the last file arrives.
var batches = struct {
	sync.Mutex
	m map[string]*notifyBatch
}{m: map[string]*notifyBatch{}}

type notifyBatch struct {
	items []string
	timer *time.Timer
}

const batchDelay = 4 * time.Second

func notifyBatched(key string, item string, flush func(items []string)) {
	batches.Lock()
	defer batches.Unlock()
	b := batches.m[key]
	if b == nil {
		b = &notifyBatch{}
		batches.m[key] = b
		b.timer = time.AfterFunc(batchDelay, func() {
			batches.Lock()
			items := b.items
			delete(batches.m, key)
			batches.Unlock()
			flush(items)
		})
	} else {
		b.timer.Reset(batchDelay)
	}
	b.items = append(b.items, item)
}

// Someone watching a job or QR link in a terminal already sees what happens, so it
// isn't notified as well. Watchers touch a marker file while they run.
func watchMarker(id string) string { return filepath.Join(dataDir(), "watch", id) }

func touchWatch(id string) {
	p := watchMarker(id)
	now := time.Now()
	if os.Chtimes(p, now, now) != nil {
		_ = os.MkdirAll(filepath.Dir(p), 0700)
		_ = os.WriteFile(p, nil, 0600)
	}
}

func endWatch(id string) { _ = os.Remove(watchMarker(id)) }

func watched(id string) bool {
	fi, err := os.Stat(watchMarker(id))
	return err == nil && time.Since(fi.ModTime()) < 5*time.Second
}

// summarize names the first item and counts the rest: "photo.jpg and 4 more".
func summarize(items []string) string {
	if len(items) == 0 {
		return ""
	}
	s := filepath.Base(items[0])
	if len(items) > 1 {
		s += fmt.Sprintf(" and %d more", len(items)-1)
	}
	return s
}

// shortNode turns "laptop.tail1234.ts.net" into "laptop".
func shortNode(name string) string {
	if name == "" {
		return "another device"
	}
	return strings.SplitN(strings.TrimSuffix(name, "."), ".", 2)[0]
}
