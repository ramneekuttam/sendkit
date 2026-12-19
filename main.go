package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// version is set at release build time with -ldflags "-X main.version=v1.2.3".
var version = "dev"

func usage() {
	fmt.Fprintln(os.Stderr, `sendkit: send files between your Tailscale devices from the terminal

  send PATH...                  pick a device and send (arrow keys)
  send [-z|-zi] [--to DEVICE] [--method direct|taildrop|qr] [--name ARCHIVE] PATH...
  send --queue [--to DEVICE] PATH...
                                queue it: sent in the background from a safe copy, whenever the device is online
  send queue                    view queued and background sends; watch, retry or cancel them
  send qr [--expiry 30m] PATH...
                                QR code: preview and download on any tailnet device's browser
  send qr list                  view active QR links; show again, extend or stop them
  send qr extend CODE 1h | qr stop CODE
  send receive [--here|--dir DIR] [--max 10G] [--expiry 30m]
                                QR code: upload from a phone/iPad browser into this computer
  send devices                  list tailnet devices and whether Sendkit can reach them
  send status [JOB_ID]          list jobs or watch one
  send cancel JOB_ID | retry JOB_ID
  send clip [--from-system]     share text via QR; clipcopy 123456 fetches it elsewhere
  send setup [--name NAME] [--inbox DIR] [--listen tailscale:8787]
  send serve                    run the receiver and background worker
  send service install          install the systemd user service
  send identity                 show this device's address and pairing token
  send peer add NAME ADDRESS | peer list | peer remove NAME
                                only needed for devices on a *different* Tailscale account
  send settings [set KEY VALUE] edit defaults (qr-expiry 30m, notifications on|off, …)
  send link ...                 optional public internet links via Funnel (see README)
  send version                  show the version; use the same one on every computer

Devices signed in to the same Tailscale account find and trust each other automatically.`)
}

func runServer(ctx context.Context, s Settings) error {
	go workerLoop(ctx, s.Inbox)
	srv := newHTTPServer(&receiver{cfg: s})
	go func() { <-ctx.Done(); _ = srv.Shutdown(context.Background()) }()
	warned := false
	for {
		addr, err := resolveListen(s.Listen)
		var ln net.Listener
		if err == nil {
			ln, err = net.Listen("tcp", addr)
		}
		if err != nil {
			// Normal at boot: Tailscale may not have an address yet. Keep trying.
			if !warned {
				fmt.Fprintf(os.Stderr, "Waiting for Tailscale before listening: %v\n", err)
				warned = true
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(3 * time.Second):
			}
			continue
		}
		fmt.Printf("Sendkit %s listening on %s; inbox %s\n", s.Name, ln.Addr(), s.Inbox)
		err = srv.Serve(ln)
		if ctx.Err() != nil || errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func workerLoop(ctx context.Context, inbox string) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var mu sync.Mutex
	active := map[string]bool{}
	// Queued jobs may wait a long time for a device, so they don't hold up sends started now.
	sem, queuedSem := make(chan struct{}, 3), make(chan struct{}, 16)
	var lastPrune, lastLinkPrune time.Time
	for {
		touchHeartbeat()
		if time.Since(lastLinkPrune) > 30*time.Second {
			// Expired QR links and their copies of the files go promptly.
			pruneHandoffs()
			lastLinkPrune = time.Now()
		}
		if time.Since(lastPrune) > time.Hour {
			_, _ = prunePublic()
			pruneReceiver(inbox)
			pruneStashes()
			lastPrune = time.Now()
		}
		jobs, _ := listJobs()
		for _, j := range jobs {
			mu.Lock()
			busy := active[j.ID]
			mu.Unlock()
			if busy || !j.active() {
				continue
			}
			slots := sem
			if j.Queued {
				slots = queuedSem
			}
			select {
			case slots <- struct{}{}:
			default:
				continue
			}
			mu.Lock()
			active[j.ID] = true
			mu.Unlock()
			go func(id string) {
				defer func() { <-slots; mu.Lock(); delete(active, id); mu.Unlock() }()
				_ = runJob(ctx, id, false)
				if ctx.Err() == nil {
					notifyJobResult(id)
				}
			}(j.ID)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func serviceInstall() error {
	if _, err := readConfig(); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	unit := `[Unit]
Description=Sendkit file receiver and transfer worker
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
ExecStart=` + exe + ` serve
Restart=always
RestartSec=5
NoNewPrivileges=yes
PrivateTmp=yes

[Install]
WantedBy=default.target
`
	if err := os.WriteFile(filepath.Join(dir, "sendkit.service"), []byte(unit), 0600); err != nil {
		return err
	}
	fmt.Println("Installed the user service. Start it with:")
	fmt.Println("  systemctl --user daemon-reload && systemctl --user enable --now sendkit")
	fmt.Println("If it was already running: systemctl --user restart sendkit")
	fmt.Println("To keep receiving while logged out: sudo loginctl enable-linger", os.Getenv("USER"))
	return nil
}

type destination struct {
	Label, Name, Method, Address string
	Offline                      bool // can only be queued
}

// Computers that answered as Sendkit before are remembered, so they can be picked
// (and queued for) while they are offline.
func knownDevicesPath() string { return filepath.Join(dataDir(), "known-devices.json") }

func loadKnownDevices() map[string]string {
	known := map[string]string{}
	if b, err := os.ReadFile(knownDevicesPath()); err == nil {
		_ = json.Unmarshal(b, &known)
	}
	return known
}

// discover finds where files can go: tailnet computers running Sendkit that trust
// this device, Taildrop targets (phones, tablets), and browser QR.
func discover(s Settings) []destination {
	d, _ := discoverDetailed(s)
	return d
}

// discoverDetailed also reports why each reachable-but-unusable computer was skipped.
func discoverDetailed(s Settings) ([]destination, map[string]error) {
	type probe struct {
		d   destination
		err error
	}
	var candidates []destination
	seenAddr := map[string]bool{}
	for _, p := range s.Peers {
		candidates = append(candidates, destination{Name: p.Name, Method: "direct", Address: p.Address})
		seenAddr[p.Address] = true
	}
	st, _ := tailscaleStatus()
	if st != nil {
		for _, n := range st.Peer {
			osName := strings.ToLower(n.OS)
			if !n.Online || n.ipv4() == "" || osName == "ios" || osName == "android" {
				continue
			}
			addr := "http://" + net.JoinHostPort(n.ipv4(), listenPort(s))
			if !seenAddr[addr] {
				candidates = append(candidates, destination{Name: n.name(), Method: "direct", Address: addr})
			}
		}
	}
	results := make([]probe, len(candidates))
	var wg sync.WaitGroup
	for i, c := range candidates {
		wg.Add(1)
		go func(i int, c destination) {
			defer wg.Done()
			t, err := resolveTarget(s, c.Name, c.Address)
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
				_, err = probePeer(ctx, t)
				cancel()
			}
			results[i] = probe{c, err}
		}(i, c)
	}
	wg.Wait()
	var out []destination
	ready := map[string]bool{}
	reasons := map[string]error{}
	for _, r := range results {
		if r.err != nil {
			reasons[r.d.Address] = r.err
		}
		if r.err == nil && !ready[strings.ToLower(r.d.Name)] {
			r.d.Label = fmt.Sprintf("%-22s Sendkit · resumable, to its Incoming folder", r.d.Name)
			out = append(out, r.d)
			ready[strings.ToLower(r.d.Name)] = true
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Name < out[k].Name })
	known := loadKnownDevices()
	changed := false
	for _, d := range out {
		if known[d.Name] != d.Address {
			known[d.Name], changed = d.Address, true
		}
	}
	if changed {
		_ = writeJSON(knownDevicesPath(), known)
	}
	var offline []destination
	for _, t := range taildropTargetsAll() {
		if ready[strings.ToLower(t.Name)] {
			continue
		}
		if t.Offline {
			offline = append(offline, destination{Label: fmt.Sprintf("%-22s offline · queue it, sent when it's back (Taildrop)", t.Name), Name: t.Name, Method: "taildrop", Address: t.IP, Offline: true})
			continue
		}
		out = append(out, destination{Label: fmt.Sprintf("%-22s Taildrop · arrives via the Tailscale app", t.Name), Name: t.Name, Method: "taildrop", Address: t.IP})
	}
	if st != nil {
		for _, n := range st.Peer {
			addr, ok := known[n.name()]
			if n.Online || !ok || ready[strings.ToLower(n.name())] {
				continue
			}
			offline = append(offline, destination{Label: fmt.Sprintf("%-22s offline · queue it, sent when it's back", n.name()), Name: n.name(), Method: "direct", Address: addr, Offline: true})
		}
	}
	sort.Slice(offline, func(i, k int) bool { return offline[i].Name < offline[k].Name })
	out = append(out, offline...)
	out = append(out, destination{Label: fmt.Sprintf("%-22s download on any tailnet device's browser", "QR code"), Name: "qr", Method: "qr"})
	if s.PublicURL != "" {
		out = append(out, destination{Label: fmt.Sprintf("%-22s expiring internet link via Funnel", "Public link"), Name: "public", Method: "public"})
	}
	return out, reasons
}

func devicesCommand() error {
	s, err := readConfig()
	if err != nil {
		return err
	}
	st, err := tailscaleStatus()
	if err != nil {
		return err
	}
	fmt.Printf("This device: %s (%s)\n\n", st.Self.name(), st.Self.ipv4())
	ready := map[string]bool{}
	found, reasons := discoverDetailed(s)
	for _, d := range found {
		if d.Method == "direct" {
			ready[d.Address] = true
		}
	}
	var names []string
	byName := map[string]*tsNode{}
	for _, n := range st.Peer {
		names = append(names, n.name())
		byName[n.name()] = n
	}
	sort.Strings(names)
	for _, name := range names {
		n := byName[name]
		addr := "http://" + net.JoinHostPort(n.ipv4(), listenPort(s))
		status := "offline"
		switch {
		case ready[addr]:
			status = "Sendkit ready"
		case !n.Online:
		case n.UserID != st.Self.UserID:
			status = "online · other account (pair with `send peer add`)"
		case strings.EqualFold(n.OS, "ios") || strings.EqualFold(n.OS, "android"):
			status = "online · Taildrop / QR"
		default:
			status = "online · Sendkit not running there"
			var se *statusError
			var ve *versionError
			if errors.As(reasons[addr], &ve) {
				status = "online · runs a different Sendkit version; install the same one on both"
			} else if errors.As(reasons[addr], &se) {
				switch se.code {
				case 403:
					status = "online · Sendkit there does not trust this device"
				case 401, 404:
					status = "online · runs an older Sendkit; install the new version there"
				}
			}
		}
		fmt.Printf("  %-22s %-16s %-8s %s\n", name, n.ipv4(), n.OS, status)
	}
	return nil
}

// parseSize accepts plain bytes or a K/M/G/T suffix (binary units).
func parseSize(v string) (int64, error) {
	v = strings.TrimSuffix(strings.TrimSuffix(strings.ToUpper(strings.TrimSpace(v)), "B"), "I")
	mult := int64(1)
	if n := len(v); n > 0 {
		switch v[n-1] {
		case 'K':
			mult = 1 << 10
		case 'M':
			mult = 1 << 20
		case 'G':
			mult = 1 << 30
		case 'T':
			mult = 1 << 40
		}
		if mult > 1 {
			v = v[:n-1]
		}
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f <= 0 {
		return 0, fmt.Errorf("invalid size %q (try 500M or 4G)", v)
	}
	return int64(f * float64(mult)), nil
}

func sendFiles(args []string) error {
	f := flag.NewFlagSet("send", flag.ContinueOnError)
	to := f.String("to", "", "device name")
	method := f.String("method", "", "direct, taildrop, or qr")
	zipTogether := f.Bool("z", false, "one ZIP")
	zipIndividual := f.Bool("zi", false, "individual ZIPs")
	name := f.String("name", "", "ZIP name")
	yes := f.Bool("yes", false, "accept large transfer")
	queue := f.Bool("queue", false, "queue it: send in the background from a safe copy, whenever the device is online")
	if err := f.Parse(args); err != nil {
		return err
	}
	if *zipTogether && *zipIndividual {
		return fmt.Errorf("choose -z or -zi")
	}
	paths := f.Args()
	if len(paths) == 0 {
		usage()
		return fmt.Errorf("provide one or more files or folders")
	}
	s, err := readConfig()
	if err != nil {
		return err
	}
	var absolute []string
	for _, p := range paths {
		a, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		absolute = append(absolute, a)
	}
	_, total, err := collect(absolute)
	if err != nil {
		return err
	}
	zipMode := ""
	if *zipTogether {
		zipMode = "together"
	}
	if *zipIndividual {
		zipMode = "individual"
	}
	address := ""
	if *to == "" && *method != "qr" {
		t, err := openTerminal()
		if err != nil {
			return err
		}
		defer t.close()
		fmt.Fprintln(t.tty, "Looking for devices…")
		choices := discover(s)
		var labels []string
		for _, c := range choices {
			labels = append(labels, c.Label)
		}
		i, err := t.choose(fmt.Sprintf("Send %d item(s) · %s", len(paths), humanSize(total)), labels)
		if err != nil {
			return err
		}
		*to, *method, address = choices[i].Name, choices[i].Method, choices[i].Address
		offline := choices[i].Offline
	confirm:
		for *method == "direct" || *method == "taildrop" {
			zipLabel := map[string]string{"": "no", "together": "one ZIP", "individual": "ZIP each item"}[zipMode]
			const sendNow, queueIt, settings, cancel = "Send now", "Queue · sent in the background from a safe copy, even if the files are deleted", "Settings", "Cancel"
			options := []string{sendNow, queueIt, settings, cancel}
			if offline {
				options = []string{"Queue · sent when " + *to + " is back online", settings, cancel}
			}
			i, err = t.choose(fmt.Sprintf("To %s via %s · %s · ZIP: %s\n%s", *to, *method, humanSize(total), zipLabel, strings.Join(paths, ", ")), options)
			if err != nil {
				return err
			}
			switch options[i] {
			case cancel:
				return fmt.Errorf("cancelled")
			case sendNow:
				break confirm
			case settings:
			default:
				*queue = true
				break confirm
			}
			setting := []string{"Keep original files/folders", "Make one ZIP", "ZIP each item", "Rename ZIP"}
			selected, err := t.choose("Transfer settings", setting)
			if err != nil {
				return err
			}
			switch selected {
			case 0:
				zipMode = ""
			case 1:
				zipMode = "together"
			case 2:
				zipMode = "individual"
			case 3:
				*name, err = promptLine(t, "Archive name:")
				if err != nil {
					return err
				}
				zipMode = "together"
			}
		}
	}
	switch *method {
	case "qr":
		return shareQR(absolute, s, qrTTL(s))
	case "public":
		ttl, b, c, m := linkDefaults(s)
		return createPublicLink(absolute, s, ttl, b, c, m)
	case "":
		// --to without --method: Sendkit if the device answers, otherwise Taildrop.
		*method = "direct"
		if t, err := resolveTarget(s, *to, ""); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, perr := probePeer(ctx, t)
			cancel()
			if perr != nil {
				for _, td := range taildropTargetsAll() {
					if strings.EqualFold(td.Name, *to) {
						*method, address = "taildrop", td.IP
					}
				}
			}
		}
	case "direct", "taildrop":
	default:
		return fmt.Errorf("unsupported method %q", *method)
	}
	if *method == "direct" {
		t, err := resolveTarget(s, *to, address)
		if err != nil {
			return err
		}
		*to, address = t.Name, t.Address
	}
	if total >= s.WarnBytes && !*yes {
		t, err := openTerminal()
		if err != nil {
			return fmt.Errorf("large transfer (%s); repeat with --yes", humanSize(total))
		}
		i, err := t.choose(fmt.Sprintf("Large transfer: %s. Continue?", humanSize(total)), []string{"Continue", "Cancel"})
		t.close()
		if err != nil {
			return err
		}
		if i != 0 {
			return fmt.Errorf("cancelled")
		}
	}
	if *queue {
		return queueSend(absolute, *to, address, *method, zipMode, *name)
	}
	j, err := newJob(absolute, *to, address, *method, zipMode, *name)
	if err != nil {
		return err
	}
	fmt.Printf("Sending to %s (job %s)\n", *to, j.ID)
	return followJob(j.ID)
}

// followJob shows a job's progress. Without a background service, this process runs it.
func followJob(id string) error {
	if serviceAlive() {
		return watchJob(id, nil, nil)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sig)
	go func() {
		select {
		case <-sig:
			cancel()
		case <-ctx.Done():
		}
	}()
	finished := make(chan error)
	go func() { _ = runJob(ctx, id, true); close(finished) }()
	return watchJob(id, cancel, finished)
}

// waitHandoff shows live activity for a QR handoff until it expires or the user stops it.
func waitHandoff(ctx context.Context, code string, report func(h Handoff, seen int) int) error {
	t, err := openTerminal()
	var keys <-chan byte
	if err == nil {
		defer t.close()
		if t.raw() == nil {
			keys = t.keys()
		}
	}
	background := serviceAlive()
	if background {
		fmt.Fprintln(os.Stderr, "q / Ctrl-C stop sharing · e +30 min · b keep it available in the background until it expires")
	} else {
		fmt.Fprintln(os.Stderr, "q / Ctrl-C stop sharing · e +30 min")
	}
	defer endWatch(code)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sig)
	seen := 0
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		h, err := loadHandoff(code)
		if err != nil {
			return err
		}
		touchWatch(code)
		seen = report(h, seen)
		if !h.live() {
			fmt.Fprint(os.Stderr, "\r\nLink expired.\r\n")
			if !background {
				pruneHandoffs()
			}
			return nil
		}
		select {
		case k, ok := <-keys:
			if !ok {
				keys = nil
				continue
			}
			if k == 'e' || k == '+' {
				if h, err := extendHandoff(code, 30*time.Minute); err == nil {
					fmt.Fprintf(os.Stderr, "\r\x1b[2KExtended: available until %s.\r\n", h.Expires.Format("15:04 Mon"))
				}
				continue
			}
			if k == 'b' && background {
				fmt.Fprintf(os.Stderr, "\r\nStill available until %s.\r\n", h.Expires.Format("15:04"))
				return nil
			}
			if k == 'q' || k == 3 || k == 27 {
				closeHandoff(code)
				fmt.Fprint(os.Stderr, "\r\nStopped sharing.\r\n")
				return nil
			}
		case <-sig:
			closeHandoff(code)
			return nil
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func printQR(title, link string, details string) {
	fmt.Printf("\n%s\n\n%s\n  %s\n  %s\n  Open with the Tailscale app connected on the phone/iPad.\n\n", title, qrText(link), link, details)
}

func shareQR(paths []string, s Settings, ttl time.Duration) error {
	base, err := browserBase(s)
	if err != nil {
		return err
	}
	if !serviceAlive() {
		// Nothing else cleans up here: drop links (and copies) left by a terminal that was closed mid-share.
		pruneHandoffs()
		pruneStashes()
	}
	h, err := createOffer(paths, ttl)
	if err != nil {
		return err
	}
	return withServer(s, func(ctx context.Context) error {
		printQR("Scan to download "+h.Name, base+"/h/get/"+h.Code, fmt.Sprintf("%s · available until %s", humanSize(h.Size), h.Expires.Format("15:04")))
		return waitHandoff(ctx, h.Code, func(h Handoff, seen int) int {
			if h.Downloads > seen {
				fmt.Fprintf(os.Stderr, "\r\x1b[2KDownloads started: %d", h.Downloads)
			}
			return h.Downloads
		})
	})
}

func receiveCommand(args []string) error {
	f := flag.NewFlagSet("receive", flag.ContinueOnError)
	here := f.Bool("here", false, "save into the current directory")
	dir := f.String("dir", "", "save into DIR")
	maxFlag := f.String("max", "10G", "maximum total upload size")
	expiry := f.Duration("expiry", 30*time.Minute, "how long the QR stays valid")
	if err := f.Parse(args); err != nil {
		return err
	}
	max, err := parseSize(*maxFlag)
	if err != nil {
		return err
	}
	if *expiry < time.Minute || *expiry > 24*time.Hour {
		return fmt.Errorf("expiry must be between 1m and 24h")
	}
	s, err := readConfig()
	if err != nil {
		return err
	}
	dest := s.Inbox
	if *here {
		dest = "."
	}
	if *dir != "" {
		dest = *dir
	}
	if dest, err = filepath.Abs(dest); err != nil {
		return err
	}
	if fi, err := os.Stat(dest); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dest)
	}
	probe, err := os.CreateTemp(dest, ".sendkit-upload-")
	if err != nil {
		return fmt.Errorf("can't write into %s: %w", dest, err)
	}
	probe.Close()
	os.Remove(probe.Name())
	base, err := browserBase(s)
	if err != nil {
		return err
	}
	h, err := createHandoff(Handoff{Kind: "upload", Dest: dest, MaxBytes: max}, *expiry)
	if err != nil {
		return err
	}
	return withServer(s, func(ctx context.Context) error {
		printQR("Scan to send files to "+s.Name, base+"/h/put/"+h.Code, fmt.Sprintf("Saves into %s · up to %s · open until %s", dest, humanSize(max), h.Expires.Format("15:04")))
		return waitHandoff(ctx, h.Code, func(h Handoff, seen int) int {
			for _, p := range h.Received[seen:] {
				size := ""
				if fi, err := os.Stat(p); err == nil {
					size = humanSize(fi.Size())
				}
				fmt.Fprintf(os.Stderr, "\r\x1b[2K✓ received %s  %s\r\n", p, size)
			}
			return len(h.Received)
		})
	})
}

func clipCommand(args []string) error {
	f := flag.NewFlagSet("clip", flag.ContinueOnError)
	fromSystem := f.Bool("from-system", false, "read this machine's clipboard")
	if err := f.Parse(args); err != nil {
		return err
	}
	s, err := readConfig()
	if err != nil {
		return err
	}
	var content string
	if *fromSystem {
		content, err = systemClipboard()
	} else {
		content, err = textPrompt()
	}
	if err != nil {
		return err
	}
	if content == "" {
		return fmt.Errorf("no text supplied")
	}
	if len(content) > 1<<20 {
		return fmt.Errorf("text exceeds 1 MiB")
	}
	preview := content
	if r := []rune(preview); len(r) > 200 {
		preview = string(r[:200]) + "…"
	}
	fmt.Printf("Preview (%d bytes):\n%s\n", len(content), preview)
	base, err := browserBase(s)
	if err != nil {
		return err
	}
	short, err := newShortCode()
	if err != nil {
		return err
	}
	h, err := createHandoff(Handoff{Kind: "clip", Text: content, Short: short, ShortExpires: time.Now().Add(shortCodeTTL)}, 30*time.Minute)
	if err != nil {
		return err
	}
	return withServer(s, func(ctx context.Context) error {
		printQR("Scan to open the text", base+"/h/clip/"+h.Code,
			fmt.Sprintf("On another computer: clipcopy %s  (works once, for %d minutes)", short, int(shortCodeTTL.Minutes())))
		if serviceAlive() {
			fmt.Printf("Available until %s.\n", h.Expires.Format("15:04"))
			return nil
		}
		return waitHandoff(ctx, h.Code, func(Handoff, int) int { return 0 })
	})
}

func fetchClip(base, code string) (string, error) {
	res, err := transferClient.Get(base + "/h/api/clip/" + code)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", fmt.Errorf("%s", res.Status)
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

func clipcopyCommand(arg string) error {
	s, err := readConfig()
	if err != nil {
		return err
	}
	if strings.HasPrefix(arg, "http://") || strings.HasPrefix(arg, "https://") {
		u, err := url.Parse(arg)
		if err != nil || !tailnetHost(u.Hostname()) || !strings.HasPrefix(u.Path, "/h/clip/") {
			return fmt.Errorf("not a Sendkit text link on your tailnet")
		}
		text, err := fetchClip(u.Scheme+"://"+u.Host, strings.TrimPrefix(u.Path, "/h/clip/"))
		if err != nil {
			return err
		}
		return putClipboard(text)
	}
	if validShortCode(arg) {
		return clipcopyShort(s, arg)
	}
	if !validCode(arg) {
		return fmt.Errorf("invalid code: use the 6-digit code `clip` printed, or its link")
	}
	if h, err := loadHandoff(arg); err == nil && h.Kind == "clip" && h.live() {
		return putClipboard(h.Text)
	}
	// Ask the other Sendkit computers on the tailnet.
	for _, d := range discover(s) {
		if d.Method != "direct" {
			continue
		}
		if text, err := fetchClip(d.Address, arg); err == nil {
			return putClipboard(text)
		}
	}
	return fmt.Errorf("no device has text with that code (it may have expired)")
}

func main() {
	if name := filepath.Base(os.Args[0]); name == "clip" {
		os.Args = append([]string{os.Args[0], "clip"}, os.Args[1:]...)
	} else if name == "clipcopy" {
		os.Args = append([]string{os.Args[0], "clipcopy"}, os.Args[1:]...)
	}
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "send:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}
	switch args[0] {
	case "help", "-h", "--help":
		usage()
		return nil
	case "version", "--version":
		fmt.Printf("sendkit %s (protocol %d)\n", version, protocolVersion)
		return nil
	case "setup":
		f := flag.NewFlagSet("setup", flag.ContinueOnError)
		name := f.String("name", "", "device name")
		inbox := f.String("inbox", "", "inbox")
		listen := f.String("listen", "", "receiver address")
		if err := f.Parse(args[1:]); err != nil {
			return err
		}
		return setup(*name, *inbox, *listen)
	case "identity":
		s, err := readConfig()
		if err != nil {
			return err
		}
		addr, err := resolveListen(s.Listen)
		if err != nil {
			addr = s.Listen + " (" + err.Error() + ")"
		}
		fmt.Printf("%s  %s\nPairing token (only for devices on a different Tailscale account): %s\nKeep this token private.\n", s.Name, addr, s.Token)
		return nil
	case "devices":
		return devicesCommand()
	case "peer":
		switch {
		case len(args) == 4 && args[1] == "add":
			t, err := openTerminal()
			if err != nil {
				return err
			}
			defer t.close()
			// Read the token from the terminal, not argv or shell history.
			_ = t.raw()
			fmt.Fprint(t.tty, "Receiver token (input hidden): ")
			var b []byte
			one := make([]byte, 1)
			for {
				if _, err := t.tty.Read(one); err != nil {
					return err
				}
				if one[0] == 3 {
					return fmt.Errorf("cancelled")
				}
				if one[0] == '\r' || one[0] == '\n' {
					break
				}
				b = append(b, one[0])
			}
			t.normal()
			fmt.Fprintln(t.tty)
			return addPeer(args[2], args[3], strings.TrimSpace(string(b)))
		case len(args) == 2 && args[1] == "list":
			s, err := readConfig()
			if err != nil {
				return err
			}
			if len(s.Peers) == 0 {
				fmt.Println("No paired peers. Devices on your own Tailscale account don't need pairing; see `send devices`.")
			}
			for _, p := range s.Peers {
				fmt.Printf("%-20s %s\n", p.Name, p.Address)
			}
			return nil
		case len(args) == 3 && (args[1] == "remove" || args[1] == "rm"):
			return removePeer(args[2])
		}
		return fmt.Errorf("usage: send peer add NAME ADDRESS | peer list | peer remove NAME")
	case "serve":
		s, err := readConfig()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runServer(ctx, s)
	case "service":
		if len(args) == 2 && args[1] == "install" {
			return serviceInstall()
		}
		return fmt.Errorf("usage: send service install")
	case "status":
		if len(args) > 1 {
			j, err := loadJob(args[1])
			if err != nil {
				return err
			}
			if j.active() && !serviceAlive() {
				return followJob(j.ID)
			}
			return watchJob(j.ID, nil, nil)
		}
		jobs, err := listJobs()
		if err != nil {
			return err
		}
		if !serviceAlive() {
			fmt.Println("(background service is not running on this computer)")
		}
		for _, j := range jobs {
			method := j.Method
			if j.Queued {
				method += " (queued)"
			}
			line := fmt.Sprintf("%s  %-12s  %10s / %-10s  %-19s %s  %s", j.ID, j.State, humanSize(j.Done), humanSize(j.Total), method, j.Target, j.label())
			if j.Error != "" && j.State != "complete" {
				line += "  · " + j.Error
			}
			fmt.Println(line)
		}
		return nil
	case "cancel":
		if len(args) != 2 {
			return fmt.Errorf("usage: send cancel JOB_ID")
		}
		return cancelJob(args[1])
	case "retry":
		if len(args) != 2 {
			return fmt.Errorf("usage: send retry JOB_ID")
		}
		j, err := loadJob(args[1])
		if err != nil {
			return err
		}
		if j.State != "failed" && j.State != "cancelled" && j.State != "paused" {
			return fmt.Errorf("job is %s", j.State)
		}
		j.State, j.Error, j.CancelRequested = "queued", "", false
		if err := saveJob(j); err != nil {
			return err
		}
		return followJob(j.ID)
	case "queue":
		return queueCommand(args[1:])
	case "qr":
		if len(args) > 1 {
			switch args[1] {
			case "list", "ls", "extend", "stop":
				return qrManageCommand(args[1:])
			}
		}
		s, err := readConfig()
		if err != nil {
			return err
		}
		f := flag.NewFlagSet("qr", flag.ContinueOnError)
		expiry := f.Duration("expiry", qrTTL(s), "how long the QR stays valid")
		if err := f.Parse(args[1:]); err != nil {
			return err
		}
		if len(f.Args()) == 0 {
			return fmt.Errorf("usage: send qr [--expiry 1h] PATH...")
		}
		if *expiry < time.Minute || *expiry > 7*24*time.Hour {
			return fmt.Errorf("expiry must be between 1m and 168h")
		}
		var paths []string
		for _, p := range f.Args() {
			a, err := filepath.Abs(p)
			if err != nil {
				return err
			}
			paths = append(paths, a)
		}
		return shareQR(paths, s, *expiry)
	case "receive":
		return receiveCommand(args[1:])
	case "clip":
		return clipCommand(args[1:])
	case "clipcopy":
		if len(args) != 2 {
			return fmt.Errorf("usage: send clipcopy CODE_OR_URL")
		}
		return clipcopyCommand(args[1])
	case "handoff":
		return fmt.Errorf("`send handoff url` is no longer needed: QR pages are served directly on your Tailscale address")
	case "gateway":
		f := flag.NewFlagSet("gateway", flag.ContinueOnError)
		root := f.String("root", "", "staged shares (read-only)")
		state := f.String("state", "", "writable session state")
		listen := f.String("listen", "127.0.0.1:8899", "loopback bind")
		limits := defaultGatewayLimits
		f.IntVar(&limits.MaxConns, "max-connections", limits.MaxConns, "open connections, all visitors")
		f.IntVar(&limits.MaxDownloads, "max-downloads", limits.MaxDownloads, "simultaneous downloads, all visitors")
		f.IntVar(&limits.PerIPDownloads, "per-visitor-downloads", limits.PerIPDownloads, "simultaneous downloads per visitor")
		f.IntVar(&limits.PerIPRequests, "per-visitor-requests", limits.PerIPRequests, "requests per minute per visitor")
		if err := f.Parse(args[1:]); err != nil {
			return err
		}
		return runGateway(context.Background(), *root, *state, *listen, limits)
	case "settings":
		return settingsCommand(args[1:])
	case "link":
		return linkCommand(args[1:])
	default:
		return sendFiles(args)
	}
}

func linkCommand(args []string) error {
	if len(args) == 1 && args[0] == "root" {
		fmt.Println(publicRoot())
		return nil
	}
	if len(args) == 1 && args[0] == "prune" {
		n, err := prunePublic()
		if err == nil {
			fmt.Printf("Removed staged files for %d expired or revoked links\n", n)
		}
		return err
	}
	if len(args) == 1 && args[0] == "list" {
		shares, err := listShares()
		if err != nil {
			return err
		}
		for _, v := range shares {
			status := "active"
			if v.Revoked {
				status = "revoked"
			} else if time.Now().After(v.Expires) {
				status = "expired"
			}
			fmt.Printf("%s  %-8s  %-24s  %s\n", v.ID, status, v.Name, v.Expires.Format(time.RFC822))
		}
		return nil
	}
	if len(args) == 2 && args[0] == "revoke" {
		return revokeShare(args[1])
	}
	if len(args) == 2 && args[0] == "url" {
		base, e := publicBase(args[1])
		if e != nil {
			return e
		}
		s, err := readConfig()
		if err != nil {
			return err
		}
		s.PublicURL = base
		return saveConfig(s)
	}
	s, err := readConfig()
	if err != nil {
		return err
	}
	defaultTTL, defaultBrowsers, defaultConcurrent, defaultMax := linkDefaults(s)
	f := flag.NewFlagSet("link", flag.ContinueOnError)
	expiry := f.Duration("expiry", defaultTTL, "lifetime")
	browsers := f.Int("browsers", defaultBrowsers, "enrolled browsers")
	concurrent := f.Int("concurrent", defaultConcurrent, "simultaneous downloads")
	max := f.Int64("max", defaultMax, "maximum staged bytes")
	if err := f.Parse(args); err != nil {
		return err
	}
	if len(f.Args()) == 0 {
		return fmt.Errorf("usage: send link [settings] PATH...")
	}
	var paths []string
	for _, p := range f.Args() {
		a, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		paths = append(paths, a)
	}
	return createPublicLink(paths, s, *expiry, *browsers, *concurrent, *max)
}
