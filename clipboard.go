package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The desktop clipboard is reached through whichever of these tools is installed.
var (
	clipboardReaders = [][]string{{"wl-paste", "--no-newline"}, {"xclip", "-selection", "clipboard", "-o"}, {"xsel", "--clipboard", "--output"}}
	clipboardWriters = [][]string{{"wl-copy"}, {"xclip", "-selection", "clipboard"}, {"xsel", "--clipboard", "--input"}}
)

// systemClipboard returns the text on the desktop clipboard.
func systemClipboard() (string, error) {
	for _, candidate := range clipboardReaders {
		if _, err := exec.LookPath(candidate[0]); err != nil {
			continue
		}
		if b, err := exec.Command(candidate[0], candidate[1:]...).Output(); err == nil {
			return string(b), nil
		}
	}
	return "", fmt.Errorf("no usable system clipboard; paste into `clip` instead")
}

// putClipboard copies text for the person at the terminal. Without a desktop clipboard
// it prints the text instead, so it can still be copied by hand.
func putClipboard(text string) error {
	if err := writeClipboard(text, nil); err == nil {
		fmt.Fprintln(os.Stderr, "Copied to clipboard.")
		return nil
	}
	fmt.Print(text)
	return fmt.Errorf("no desktop clipboard in this session; text was printed instead")
}

// setDesktopClipboard copies text from inside the background service, which prints nothing.
// A user service often lacks WAYLAND_DISPLAY and DISPLAY, so it falls back to the usual ones.
// Replaced in tests.
var setDesktopClipboard = func(text string) error {
	return writeClipboard(text, desktopEnv())
}

// writeClipboard runs the first clipboard tool that works. A nil env means this process's own.
func writeClipboard(text string, env []string) error {
	for _, candidate := range clipboardWriters {
		if _, err := exec.LookPath(candidate[0]); err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cmd := exec.CommandContext(ctx, candidate[0], candidate[1:]...)
		cmd.Env = env
		cmd.Stdin = strings.NewReader(text)
		err := cmd.Run()
		cancel()
		if err == nil {
			return nil
		}
	}
	return errors.New("no desktop clipboard reachable")
}

func desktopEnv() []string {
	env := os.Environ()
	if os.Getenv("WAYLAND_DISPLAY") == "" {
		if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
			if _, err := os.Stat(filepath.Join(rt, "wayland-0")); err == nil {
				env = append(env, "WAYLAND_DISPLAY=wayland-0")
			}
		}
	}
	if os.Getenv("DISPLAY") == "" {
		env = append(env, "DISPLAY=:0")
	}
	return env
}
