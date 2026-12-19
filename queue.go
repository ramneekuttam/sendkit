package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// queueSend stashes the files and leaves the job to the background service, which
// sends it whenever the device is reachable.
func queueSend(paths []string, to, address, method, zipMode, archiveName string) error {
	j, err := newQueuedJob(paths, to, address, method, zipMode, archiveName, copyProgress("Keeping a copy to send later"))
	fmt.Fprint(os.Stderr, "\r\x1b[2K")
	if err != nil {
		return err
	}
	fmt.Printf("Queued %s for %s (job %s).\n", j.label(), to, j.ID)
	fmt.Printf("Sendkit keeps its own copy until it's delivered, so you can delete or move the originals:\n  %s\n", strings.Join(j.Stash, "\n  "))
	if serviceAlive() {
		fmt.Println("It's sent in the background as soon as possible; you'll get a notification. Manage it with: send queue")
	} else {
		fmt.Printf("The background service isn't running on this computer, so it waits until it starts:\n  systemctl --user start sendkit\nOr send it from this terminal now: send status %s\n", j.ID)
	}
	return nil
}

// pendingJobs lists queued jobs not yet delivered, and any other unfinished sends.
func pendingJobs() []Job {
	jobs, _ := listJobs()
	var out []Job
	for _, j := range jobs {
		switch j.State {
		case "complete", "cancelled":
			continue
		}
		if j.Queued || j.active() || j.State == "failed" || j.State == "paused" {
			out = append(out, j)
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Started.Before(out[k].Started) })
	return out
}

func jobStatus(j Job) string {
	switch j.State {
	case "queued":
		return "waiting to start"
	case "waiting":
		if j.Queued {
			return "waiting for " + j.Target
		}
		return "waiting to reconnect"
	case "transferring":
		if j.Total > 0 {
			return fmt.Sprintf("sending · %.0f%%", 100*float64(j.Done)/float64(j.Total))
		}
		return "sending"
	case "failed":
		return "failed · " + j.Error
	}
	return j.State
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func jobRow(j Job) string {
	kind := "send"
	if j.Queued {
		kind = "queued"
	}
	return fmt.Sprintf("%-14s %-32s %9s  %-6s %-8s %s", clip(j.Target, 14), clip(j.label(), 32), humanSize(j.Total), kind, ago(j.Started), clip(jobStatus(j), 48))
}

func queueCommand(args []string) error {
	switch {
	case len(args) == 2 && args[0] == "cancel":
		return cancelJob(args[1])
	case len(args) == 1 && (args[0] == "list" || args[0] == "ls"):
		return printQueue()
	case len(args) > 0:
		return fmt.Errorf("usage: send queue [list | cancel JOB_ID]")
	}
	t, err := openTerminal()
	if err != nil {
		return printQueue()
	}
	defer t.close()
	for {
		jobs := pendingJobs()
		if len(jobs) == 0 {
			fmt.Fprintln(t.tty, "\x1b[2J\x1b[HNothing queued or in progress. Queue a send by choosing “Queue” after picking a device, or with: send --queue PATH")
			return nil
		}
		title := fmt.Sprintf("Queue · %d item(s)", len(jobs))
		if !serviceAlive() {
			title += "\n⚠ The background service isn't running here, so nothing is being sent: systemctl --user start sendkit"
		}
		var rows []string
		for _, j := range jobs {
			rows = append(rows, jobRow(j))
		}
		rows = append(rows, "Done")
		i, err := t.choose(title, rows)
		if err != nil || i == len(jobs) {
			return nil
		}
		j := jobs[i]
		const watch, retry, cancel, back = "Watch progress", "Retry now", "Cancel it", "Back"
		var actions []string
		if j.active() {
			actions = append(actions, watch)
		} else {
			actions = append(actions, retry)
		}
		actions = append(actions, cancel, back)
		details := fmt.Sprintf("%s → %s via %s · %s\n%s\nStatus: %s", j.label(), j.Target, j.Method, humanSize(j.Total), strings.Join(j.Names, ", "), jobStatus(j))
		if j.Queued && len(j.Stash) > 0 {
			details += "\nSafe copy: " + strings.Join(j.Stash, ", ")
		}
		k, err := t.choose(details, actions)
		if err != nil {
			continue
		}
		switch actions[k] {
		case watch:
			t.normal()
			fmt.Fprint(t.tty, "\x1b[2J\x1b[H")
			if serviceAlive() {
				_ = watchJob(j.ID, nil, nil)
			} else {
				_ = followJob(j.ID)
			}
			waitEnter(t)
		case retry:
			j.State, j.Error, j.CancelRequested = "queued", "", false
			if err := saveJob(j); err != nil {
				return err
			}
		case cancel:
			if err := cancelJob(j.ID); err != nil {
				fmt.Fprintln(t.tty, err)
				waitEnter(t)
			}
		}
	}
}

func printQueue() error {
	jobs := pendingJobs()
	if len(jobs) == 0 {
		fmt.Println("Nothing queued or in progress.")
		return nil
	}
	if !serviceAlive() {
		fmt.Println("(background service is not running on this computer, so nothing is being sent)")
	}
	for _, j := range jobs {
		fmt.Printf("%s  %s\n", j.ID, jobRow(j))
	}
	return nil
}

func waitEnter(t *terminal) {
	t.normal()
	fmt.Fprint(t.tty, "\r\nPress Enter to go back. ")
	one := make([]byte, 1)
	for {
		if _, err := t.tty.Read(one); err != nil || one[0] == '\n' || one[0] == '\r' {
			return
		}
	}
}

// QR links: list, show again, extend, stop.

func handoffLink(s Settings, h Handoff) string {
	base, err := browserBase(s)
	if err != nil {
		base = "http://<this device>"
	}
	switch h.Kind {
	case "offer":
		return base + "/h/get/" + h.Code
	case "upload":
		return base + "/h/put/" + h.Code
	}
	return base + "/h/clip/" + h.Code
}

func handoffTitle(h Handoff) string {
	switch h.Kind {
	case "offer":
		n := len(offerFiles(h))
		files := "1 file"
		if n != 1 {
			files = fmt.Sprintf("%d files", n)
		}
		return fmt.Sprintf("Download · %s (%s, %s)", h.Name, files, humanSize(h.Size))
	case "upload":
		return fmt.Sprintf("Upload into %s (%d received)", filepath.Base(h.Dest), len(h.Received))
	}
	return "Text · " + clip(strings.Join(strings.Fields(h.Text), " "), 30)
}

func handoffRow(h Handoff) string {
	left := time.Until(h.Expires).Round(time.Minute)
	extra := ""
	if h.Kind == "offer" {
		extra = fmt.Sprintf(" · %d download(s)", h.Downloads)
	}
	return fmt.Sprintf("%s  %-48s until %s (%s left)%s", h.Code[:6], clip(handoffTitle(h), 48), h.Expires.Format("15:04 Mon"), left, extra)
}

func liveHandoffs() []Handoff {
	var out []Handoff
	for _, h := range listHandoffs() {
		if h.live() {
			out = append(out, h)
		}
	}
	return out
}

// findHandoff accepts a link's code or the first few characters shown by `send qr list`.
func findHandoff(prefix string) (Handoff, error) {
	prefix = strings.ToLower(prefix)
	var found []Handoff
	for _, h := range liveHandoffs() {
		if len(prefix) >= 4 && strings.HasPrefix(h.Code, prefix) {
			found = append(found, h)
		}
	}
	switch len(found) {
	case 0:
		return Handoff{}, fmt.Errorf("no active QR link %q; see `send qr list`", prefix)
	case 1:
		return found[0], nil
	}
	return Handoff{}, fmt.Errorf("%q matches several links; give more of the code", prefix)
}

func qrManageCommand(args []string) error {
	s, err := readConfig()
	if err != nil {
		return err
	}
	switch {
	case args[0] == "extend" && len(args) == 3:
		h, err := findHandoff(args[1])
		if err != nil {
			return err
		}
		d, err := time.ParseDuration(args[2])
		if err != nil || d <= 0 {
			return fmt.Errorf("give a duration like 30m or 2h")
		}
		if h, err = extendHandoff(h.Code, d); err != nil {
			return err
		}
		fmt.Printf("Available until %s.\n", h.Expires.Format("15:04 Mon 2 Jan"))
		return nil
	case args[0] == "stop" && len(args) == 2:
		h, err := findHandoff(args[1])
		if err != nil {
			return err
		}
		closeHandoff(h.Code)
		fmt.Println("Stopped; its copy of the files was deleted.")
		return nil
	case args[0] != "list" && args[0] != "ls" || len(args) != 1:
		return fmt.Errorf("usage: send qr list | qr extend CODE DURATION | qr stop CODE")
	}
	t, err := openTerminal()
	if err != nil {
		hs := liveHandoffs()
		if len(hs) == 0 {
			fmt.Println("No active QR links.")
		}
		for _, h := range hs {
			fmt.Println(handoffRow(h))
		}
		return nil
	}
	defer t.close()
	for {
		hs := liveHandoffs()
		if len(hs) == 0 {
			fmt.Fprintln(t.tty, "\x1b[2J\x1b[HNo active QR links.")
			return nil
		}
		title := fmt.Sprintf("Active QR links · %d", len(hs))
		if !serviceAlive() {
			title += "\n⚠ The background service isn't running, so these links only work while the terminal that made them is open."
		}
		var rows []string
		for _, h := range hs {
			rows = append(rows, handoffRow(h))
		}
		rows = append(rows, "Done")
		i, err := t.choose(title, rows)
		if err != nil || i == len(hs) {
			return nil
		}
		h := hs[i]
		const show, ext30, ext2h, ext1d, stop, back = "Show the QR code", "Extend +30 min", "Extend +2 hours", "Extend +1 day", "Stop it now (deletes its copy of the files)", "Back"
		actions := []string{show, ext30, ext2h, ext1d, stop, back}
		k, err := t.choose(handoffTitle(h)+"\nAvailable until "+h.Expires.Format("15:04 Mon 2 Jan"), actions)
		if err != nil {
			continue
		}
		var extend time.Duration
		switch actions[k] {
		case show:
			t.normal()
			fmt.Fprint(t.tty, "\x1b[2J\x1b[H")
			link := handoffLink(s, h)
			fmt.Fprintf(t.tty, "\n%s\n\n%s\n  %s\n  Available until %s\n", handoffTitle(h), qrText(link), link, h.Expires.Format("15:04 Mon"))
			waitEnter(t)
		case ext30:
			extend = 30 * time.Minute
		case ext2h:
			extend = 2 * time.Hour
		case ext1d:
			extend = 24 * time.Hour
		case stop:
			closeHandoff(h.Code)
		}
		if extend > 0 {
			if _, err := extendHandoff(h.Code, extend); err != nil {
				fmt.Fprintln(t.tty, err)
				waitEnter(t)
			}
		}
	}
}
