package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func redeem(t *testing.T, url, code string) (int, string) {
	t.Helper()
	res := call(t, "POST", url+"/v1/clip", strings.NewReader(`{"code":"`+code+`"}`), map[string]string{"Content-Type": "application/json"})
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	return res.StatusCode, string(b)
}

func TestShortCodeWorksOnceForTrustedDevices(t *testing.T) {
	url := newWidgetServer(t)
	shortCodeLimiter = newWindowLimiter(shortCodeTries, shortCodeTriesAll)
	code, err := newShortCode()
	if err != nil || !validShortCode(code) {
		t.Fatalf("code %q %v", code, err)
	}
	if _, err := createHandoff(Handoff{Kind: "clip", Text: "ssh me@box", Short: code, ShortExpires: time.Now().Add(shortCodeTTL)}, time.Hour); err != nil {
		t.Fatal(err)
	}

	setOwner(t, 2)
	if status, _ := redeem(t, url, code); status != http.StatusForbidden {
		t.Fatalf("device on another account got %d, want 403", status)
	}
	setOwner(t, 1)
	if status, text := redeem(t, url, code); status != 200 || text != "ssh me@box" {
		t.Fatalf("redeem %d %q", status, text)
	}
	if status, _ := redeem(t, url, code); status != 404 {
		t.Fatalf("second use got %d, want 404", status)
	}
}

func TestShortCodeExpires(t *testing.T) {
	url := newWidgetServer(t)
	shortCodeLimiter = newWindowLimiter(shortCodeTries, shortCodeTriesAll)
	// The link itself still lives; only the short code has run out.
	if _, err := createHandoff(Handoff{Kind: "clip", Text: "x", Short: "123456", ShortExpires: time.Now().Add(-time.Second)}, time.Hour); err != nil {
		t.Fatal(err)
	}
	if status, _ := redeem(t, url, "123456"); status != 404 {
		t.Fatalf("expired short code got %d, want 404", status)
	}
}

func TestShortCodeGuessingIsLimited(t *testing.T) {
	url := newWidgetServer(t)
	shortCodeLimiter = newWindowLimiter(shortCodeTries, shortCodeTriesAll)
	for i := 0; i < shortCodeTries; i++ {
		if status, _ := redeem(t, url, "000000"); status != 404 {
			t.Fatalf("guess %d got %d", i+1, status)
		}
	}
	if status, _ := redeem(t, url, "000000"); status != http.StatusTooManyRequests {
		t.Fatalf("guess past the limit got %d, want 429", status)
	}
}

func TestShortCodesAreUnique(t *testing.T) {
	t.Setenv("SENDKIT_HOME", t.TempDir())
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		code, err := newShortCode()
		if err != nil {
			t.Fatal(err)
		}
		if seen[code] {
			t.Fatalf("code %s handed out twice", code)
		}
		seen[code] = true
		if _, err := createHandoff(Handoff{Kind: "clip", Text: "x", Short: code, ShortExpires: time.Now().Add(time.Minute)}, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
}
