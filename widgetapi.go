package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A small JSON API for phone widgets. Only devices on this device's own Tailscale
// account may use it (paired tokens are not enough): it lists every live QR link and
// can open the inbox for uploads.
//
//   GET  /h/api/inbox    live QR links on this device: downloads waiting, text, open upload links
//   POST /h/api/receive  open the inbox for uploads; returns the page to open

type inboxItem struct {
	Code      string    `json:"code"`
	Kind      string    `json:"kind"` // offer | clip | upload
	Title     string    `json:"title"`
	Name      string    `json:"name,omitempty"`
	Files     int       `json:"files,omitempty"`
	Size      int64     `json:"size,omitempty"`
	Downloads int       `json:"downloads,omitempty"`
	Received  int       `json:"received,omitempty"`
	From      string    `json:"from,omitempty"`
	Expires   time.Time `json:"expires"`
	URL       string    `json:"url"`
}

type inboxResponse struct {
	Device  string      `json:"device"`
	Waiting int         `json:"waiting"` // offers and text a phone can pick up
	Items   []inboxItem `json:"items"`
	Updated time.Time   `json:"updated"`
}

type receiveResponse struct {
	Code    string    `json:"code"`
	URL     string    `json:"url"`
	Dest    string    `json:"dest"`
	Max     int64     `json:"max_bytes"`
	Expires time.Time `json:"expires"`
}

const (
	widgetUploadMax      = 10 << 30
	widgetUploadMaxTTL   = 24 * time.Hour
	widgetUploadMinTTL   = time.Minute
	widgetRequestBodyMax = 4 << 10
)

func (r *receiver) registerWidgetAPI(mux *http.ServeMux) {
	guard := func(method string, h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			browserHeaders(w)
			if req.Method != method {
				w.Header().Set("Allow", method)
				apiErr(w, http.StatusMethodNotAllowed, "use "+method)
				return
			}
			if !sameOwner(req) {
				apiErr(w, http.StatusForbidden, "only devices on this Tailscale account can use this")
				return
			}
			h(w, req)
		}
	}
	mux.HandleFunc("/h/api/inbox", guard("GET", r.handleInbox))
	mux.HandleFunc("/h/api/receive", guard("POST", r.handleReceive))
	mux.HandleFunc("/h/api/commands", guard("GET", r.handleCommands))
	mux.HandleFunc("/h/api/run/", guard("POST", r.handleRun))
	mux.HandleFunc("/h/api/clip", guard("POST", r.handlePhoneClip))
}

func (r *receiver) handleInbox(w http.ResponseWriter, req *http.Request) {
	base := "http://" + req.Host
	res := inboxResponse{Device: r.cfg.Name, Items: []inboxItem{}, Updated: time.Now()}
	for _, h := range liveHandoffs() {
		it := inboxItem{Code: h.Code, Kind: h.Kind, Title: handoffTitle(h), From: h.From, Expires: h.Expires}
		switch h.Kind {
		case "offer":
			it.Name, it.Size, it.Files, it.Downloads = h.Name, h.Size, len(offerFiles(h)), h.Downloads
			it.URL = base + "/h/get/" + h.Code
			res.Waiting++
		case "upload":
			it.Name, it.Received = filepath.Base(h.Dest), len(h.Received)
			it.URL = base + "/h/put/" + h.Code
		case "clip":
			// handoffTitle previews the text; the widget only gets a label and the link.
			it.Title = "Text"
			it.URL = base + "/h/clip/" + h.Code
			res.Waiting++
		default:
			continue
		}
		res.Items = append(res.Items, it)
	}
	writeJSONResponse(w, res)
}

// handleReceive opens the inbox for uploads, like `send receive`. The body is optional:
// {"minutes": 30}. JSON is required so a web page can't trigger it with a plain form post.
func (r *receiver) handleReceive(w http.ResponseWriter, req *http.Request) {
	if !strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") {
		apiErr(w, http.StatusUnsupportedMediaType, "send Content-Type: application/json")
		return
	}
	var body struct {
		Minutes int `json:"minutes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, widgetRequestBodyMax)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		apiErr(w, http.StatusBadRequest, "body must be JSON like {\"minutes\": 30}")
		return
	}
	ttl := qrTTL(r.cfg)
	if body.Minutes != 0 {
		ttl = time.Duration(body.Minutes) * time.Minute
	}
	if ttl < widgetUploadMinTTL || ttl > widgetUploadMaxTTL {
		apiErr(w, http.StatusBadRequest, "minutes must be between 1 and 1440")
		return
	}
	dest := r.cfg.Inbox
	if fi, err := os.Stat(dest); err != nil || !fi.IsDir() {
		apiErr(w, http.StatusInternalServerError, "the inbox folder is missing")
		return
	}
	h, err := createHandoff(Handoff{Kind: "upload", Dest: dest, MaxBytes: widgetUploadMax}, ttl)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, "could not open an upload link")
		return
	}
	w.WriteHeader(http.StatusCreated)
	writeJSONResponse(w, receiveResponse{Code: h.Code, URL: "http://" + req.Host + "/h/put/" + h.Code, Dest: filepath.Base(dest), Max: h.MaxBytes, Expires: h.Expires})
}

func apiErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
