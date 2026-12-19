package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// Short codes let `clipcopy 482913` fetch text shared with `clip` without typing the
// link's 32-character code. Links and QR codes keep the long code; a short code is extra
// and is held to much tighter rules, because a million possibilities can be guessed:
//
//   - it works for shortCodeTTL at most, and only once;
//   - it is redeemed with POST /v1/clip, which only devices on this account or paired
//     with a token may call (anyone else on the tailnet gets 403);
//   - each device gets shortCodeTries guesses a minute, and all of them together
//     shortCodeTriesAll, so the odds of guessing a live code before it expires stay
//     below 1 in 3,000.

const (
	shortCodeTTL      = 10 * time.Minute
	shortCodeTries    = 10
	shortCodeTriesAll = 30
)

var shortCodeLimiter = newWindowLimiter(shortCodeTries, shortCodeTriesAll)

func validShortCode(s string) bool {
	return len(s) == 6 && strings.Trim(s, "0123456789") == ""
}

// newShortCode picks a uniformly random 6-digit code that no live clip on this device uses.
func newShortCode() (string, error) {
	inUse := map[string]bool{}
	for _, h := range liveHandoffs() {
		if h.Short != "" {
			inUse[h.Short] = true
		}
	}
	for range 20 {
		n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		if err != nil {
			return "", err
		}
		if code := fmt.Sprintf("%06d", n.Int64()); !inUse[code] {
			return code, nil
		}
	}
	return "", fmt.Errorf("could not pick a free short code")
}

// takeShortClip returns the text for a live short code on this device and retires the code.
func takeShortClip(code string) (string, bool) {
	if !validShortCode(code) {
		return "", false
	}
	handoffMu.Lock()
	defer handoffMu.Unlock()
	now := time.Now()
	for _, h := range listHandoffs() {
		if h.Kind != "clip" || !h.live() || h.Short == "" || h.Short != code || !now.Before(h.ShortExpires) {
			continue
		}
		h.Short, h.ShortExpires = "", time.Time{}
		if err := writeJSON(handoffPath(h.Code), h); err != nil {
			return "", false
		}
		return h.Text, true
	}
	return "", false
}

// handleShortClip serves POST /v1/clip {"code": "482913"} to trusted devices.
func (r *receiver) handleShortClip(w http.ResponseWriter, req *http.Request) {
	if req.Method != "POST" {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	who := req.RemoteAddr
	if id, err := remoteIdentity(req); err == nil && id.Node != "" {
		who = id.Node
	}
	if !shortCodeLimiter.allow(who, time.Now()) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many attempts; wait a minute", http.StatusTooManyRequests)
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 256)).Decode(&body); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	text, ok := takeShortClip(body.Code)
	if !ok {
		http.Error(w, "no text with that code", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, text)
}

// fetchShortClip asks one device for the text behind a short code.
func fetchShortClip(p peerTarget, code string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	body := strings.NewReader(fmt.Sprintf(`{"code":%q}`, code))
	res, err := request(ctx, p, "POST", "/v1/clip", body, int64(body.Len()), map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return "", fmt.Errorf("%s", strings.TrimSpace(string(msg)))
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	if err != nil {
		return "", err
	}
	if len(b) > 1<<20 {
		return "", fmt.Errorf("text too large")
	}
	return string(b), nil
}

// clipcopyShort finds a short code on this device or on the other Sendkit computers.
func clipcopyShort(s Settings, code string) error {
	if text, ok := takeShortClip(code); ok {
		return putClipboard(text)
	}
	tokens := map[string]string{}
	for _, p := range s.Peers {
		tokens[strings.ToLower(p.Name)] = p.Token
	}
	var lastErr error
	for _, d := range discover(s) {
		if d.Method != "direct" {
			continue
		}
		text, err := fetchShortClip(peerTarget{Name: d.Name, Address: d.Address, Token: tokens[strings.ToLower(d.Name)]}, code)
		if err == nil {
			return putClipboard(text)
		}
		if strings.Contains(err.Error(), "too many") {
			lastErr = fmt.Errorf("%s: %v", d.Name, err)
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("no device has text with code %s (codes work once, for %d minutes)", code, int(shortCodeTTL.Minutes()))
}
