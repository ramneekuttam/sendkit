package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

type terminal struct {
	tty   *os.File
	state string
}

func openTerminal() (*terminal, error) {
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("interactive mode needs a terminal; use --to and --method: %w", err)
	}
	cmd := exec.Command("stty", "-g")
	cmd.Stdin = f
	b, err := cmd.Output()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &terminal{tty: f, state: strings.TrimSpace(string(b))}, nil
}
func (t *terminal) raw() error {
	// -isig delivers Ctrl-C as a key, so we can restore the terminal and clean up.
	c := exec.Command("stty", "-echo", "-icanon", "-isig", "min", "1", "time", "0")
	c.Stdin = t.tty
	return c.Run()
}
func (t *terminal) normal() { c := exec.Command("stty", t.state); c.Stdin = t.tty; _ = c.Run() }
func (t *terminal) close()  { t.normal(); t.tty.Close() }
func (t *terminal) width() int {
	c := exec.Command("stty", "size")
	c.Stdin = t.tty
	b, err := c.Output()
	var rows, cols int
	if err != nil || func() bool { _, e := fmt.Sscan(string(b), &rows, &cols); return e != nil }() || cols < 20 {
		return 80
	}
	return cols
}

// keys streams key presses in raw mode until the terminal is closed.
func (t *terminal) keys() <-chan byte {
	ch := make(chan byte, 4)
	go func() {
		for {
			b, err := t.key()
			if err != nil {
				close(ch)
				return
			}
			select {
			case ch <- b:
			default:
			}
		}
	}()
	return ch
}
func (t *terminal) key() (byte, error) {
	b := make([]byte, 1)
	_, err := t.tty.Read(b)
	if err != nil {
		return 0, err
	}
	if b[0] == 27 {
		// Escape sequences are read one byte at a time in raw mode.
		_, err = t.tty.Read(b)
		if err != nil {
			return 27, nil
		}
		if b[0] == '[' {
			_, err = t.tty.Read(b)
			if err != nil {
				return 27, nil
			}
			return b[0], nil
		}
		return 27, nil
	}
	return b[0], nil
}
func (t *terminal) choose(title string, items []string) (int, error) {
	if err := t.raw(); err != nil {
		return -1, err
	}
	defer t.normal()
	filter := ""
	selected := 0
	for {
		var matches []int
		for i, item := range items {
			if strings.Contains(strings.ToLower(item), strings.ToLower(filter)) {
				matches = append(matches, i)
			}
		}
		if selected >= len(matches) {
			selected = 0
		}
		fmt.Fprint(t.tty, "\x1b[2J\x1b[H", title, "\n\n")
		for n, i := range matches {
			marker := "  "
			if n == selected {
				marker = "› "
			}
			fmt.Fprintf(t.tty, "%s%s\n", marker, items[i])
		}
		if len(matches) == 0 {
			fmt.Fprintln(t.tty, "  No matches")
		}
		fmt.Fprintf(t.tty, "\nFilter: %s_\n↑↓ move   type to filter   Enter select   Backspace erase   Ctrl-C cancel\n", filter)
		key, err := t.key()
		if err != nil {
			return -1, err
		}
		switch key {
		case 'A':
			if selected > 0 {
				selected--
			}
		case 'B':
			if selected < len(matches)-1 {
				selected++
			}
		case 13, 10:
			if len(matches) > 0 {
				return matches[selected], nil
			}
		case 3, 27:
			return -1, fmt.Errorf("cancelled")
		case 127, 8:
			if len(filter) > 0 {
				filter = filter[:len(filter)-1]
			}
		default:
			if key >= 32 && key < 127 {
				filter += string(key)
			}
		}
	}
}
func promptLine(t *terminal, label string) (string, error) {
	t.normal()
	fmt.Fprint(t.tty, "\x1b[2J\x1b[H", label, " ")
	var b []byte
	one := make([]byte, 1)
	for {
		_, err := t.tty.Read(one)
		if err != nil {
			return "", err
		}
		if one[0] == '\n' || one[0] == '\r' {
			break
		}
		b = append(b, one[0])
	}
	return strings.TrimSpace(string(b)), nil
}
func humanSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v := float64(n)
	for _, unit := range []string{"KiB", "MiB", "GiB", "TiB"} {
		v /= 1024
		if v < 1024 {
			return fmt.Sprintf("%.1f %s", v, unit)
		}
	}
	return fmt.Sprintf("%.1f PiB", v/1024)
}
func progressLine(j Job, speed float64, width int) string {
	pct := 0.0
	if j.Total > 0 {
		pct = float64(j.Done) / float64(j.Total)
	}
	barWidth := 20
	filled := int(pct * float64(barWidth))
	bar := strings.Repeat("█", filled) + strings.Repeat("░", barWidth-filled)
	line := fmt.Sprintf("%s %3.0f%%  %s / %s", bar, pct*100, humanSize(j.Done), humanSize(j.Total))
	switch j.State {
	case "transferring":
		if speed > 0 {
			line += fmt.Sprintf("  %s/s", humanSize(int64(speed)))
			if j.Total > j.Done {
				line += "  ~" + (time.Duration(float64(j.Total-j.Done)/speed) * time.Second).Round(time.Second).String() + " left"
			}
		}
	case "waiting":
		line += "  waiting: " + j.Error
	default:
		line += "  " + j.State
	}
	if r := []rune(line); len(r) > width-1 {
		line = string(r[:width-2]) + "…"
	}
	return line
}

// watchJob shows a job's progress. foreground is non-nil when this process runs
// the job itself (no background service); cancelling it pauses the job.
func watchJob(id string, foreground context.CancelFunc, finished <-chan error) error {
	t, err := openTerminal()
	if err != nil {
		return watchPlain(id, finished)
	}
	defer t.close()
	if err := t.raw(); err != nil {
		return err
	}
	width := t.width()
	keys := t.keys()
	if foreground != nil {
		fmt.Fprint(t.tty, "x cancel · Ctrl-C pause (no background service, so keep this terminal open)\r\n")
	} else {
		fmt.Fprint(t.tty, "b / Ctrl-C leave it running in the background · x cancel\r\n")
	}
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	lastDone, lastAt, speed := int64(-1), time.Now(), 0.0
	defer endWatch(id)
	for {
		touchWatch(id)
		j, err := loadJob(id)
		if err != nil {
			return err
		}
		now := time.Now()
		if lastDone < 0 || j.Done < lastDone {
			lastDone, lastAt = j.Done, now
		} else if j.Done > lastDone {
			instant := float64(j.Done-lastDone) / now.Sub(lastAt).Seconds()
			if speed == 0 {
				speed = instant
			} else {
				speed = 0.8*speed + 0.2*instant
			}
			lastDone, lastAt = j.Done, now
		} else if now.Sub(lastAt) > 5*time.Second {
			speed = 0
		}
		fmt.Fprint(t.tty, "\r\x1b[2K", progressLine(j, speed, width))
		switch j.State {
		case "complete":
			fmt.Fprintf(t.tty, "\r\n✓ Sent to %s\r\n", j.Target)
			for _, p := range j.Saved {
				fmt.Fprintf(t.tty, "  saved as %s\r\n", p)
			}
			return nil
		case "failed", "cancelled", "paused":
			fmt.Fprintf(t.tty, "\r\n%s: %s\r\n", j.State, j.Error)
			if j.State == "failed" {
				fmt.Fprintf(t.tty, "Retry with: send retry %s\r\n", j.ID)
				return fmt.Errorf("transfer failed")
			}
			return nil
		}
		select {
		case key, ok := <-keys:
			if !ok {
				return nil
			}
			switch {
			case key == 'x':
				_ = cancelJob(id)
			case foreground == nil && (key == 'b' || key == 3):
				fmt.Fprintf(t.tty, "\r\nContinuing in the background. Check with: send status %s\r\n", id)
				return nil
			case foreground != nil && key == 3:
				foreground()
				if finished != nil {
					<-finished
				}
			case foreground != nil && key == 'b':
				fmt.Fprint(t.tty, "\r\x1b[2KNo background service here; install it with `send service install`.\r\n")
			}
		case <-finished:
			finished = nil // the job has stopped; one more pass reports its final state
		case <-ticker.C:
		}
	}
}

func watchPlain(id string, finished <-chan error) error {
	for {
		j, err := loadJob(id)
		if err != nil {
			return err
		}
		switch j.State {
		case "complete":
			fmt.Fprintf(os.Stderr, "Sent %s to %s\n", humanSize(j.Total), j.Target)
			return nil
		case "failed", "cancelled", "paused":
			return fmt.Errorf("%s: %s", j.State, j.Error)
		}
		if finished == nil {
			fmt.Fprintf(os.Stderr, "Queued job %s; the background service will send it.\n", j.ID)
			return nil
		}
		select {
		case <-finished:
			finished = nil
			if j, err = loadJob(id); err == nil && j.active() {
				return fmt.Errorf("stopped: %s", j.Error)
			}
		case <-time.After(2 * time.Second):
			fmt.Fprintf(os.Stderr, "%s  %s / %s  %s\n", j.State, humanSize(j.Done), humanSize(j.Total), j.Error)
		}
	}
}
