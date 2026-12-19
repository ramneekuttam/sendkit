# Sendkit

Send files between your Tailscale devices from the terminal. Computers send to each other directly with resumable, checksummed transfers. Phones and iPads get a QR code that opens a page in their browser, so they need no app besides Tailscale. No Tailscale Serve, Funnel or public URL is needed for any of it.

```bash
send report.pdf photos/      # pick a device, done
send --queue --to laptop big.iso   # delivered whenever the laptop is next online
send qr album/               # scan with a phone: gallery, previews, download
send receive                 # scan with a phone: upload into this computer
```

### Why not Taildrop, LocalSend or croc?

- **Taildrop** is built into Tailscale, and Sendkit offers it as a destination. It has no queue for devices that are offline, no browser page for a phone to download from or upload into, and nothing like `send qr` for sharing a folder as a gallery.
- **LocalSend** needs its app on every device and the same local network.
- **croc** relays through a public server and needs a code typed on the other side.

Sendkit stays inside your tailnet, trusts devices by your Tailscale account instead of codes or tokens, resumes interrupted transfers, and reaches phones through the browser. It is Linux only for now.

## How it works

- **Trust comes from Tailscale.** Each computer listens only on its Tailscale address. When a request arrives, Sendkit asks `tailscale whois` who sent it. Devices signed in to the **same Tailscale account** trust each other automatically, so there are no tokens to copy. A device on another account can be paired by token (`send peer add`).
- **Transfers resume.** Each file is streamed in one request, up to four files at a time. If the connection drops, the laptop sleeps or either side restarts, the sender asks the receiver how much it already has and continues from there. A connection that stalls for 60 s is dropped and resumed. Every file is checked end to end with SHA-256, computed on both sides while the data streams, so sending starts at once and nothing is re-read at the end. A file that fails the check, or that changed while it was being sent, is sent again. Received files keep their modification times.
- **Nothing is overwritten.** Received items appear directly in the inbox. If a name is already taken, the new one is saved as `name (1).ext`.
- **Queued sends survive deleted files.** Choosing *Queue* (or `send --queue`) keeps Sendkit's own copy of the files and sends it in the background whenever the device is online, even if it is asleep now. The copy is a hard link when it's on the same disk (instant, no extra space), otherwise a real copy. It lives in `~/.local/share/sendkit/stash`, or `<disk>/.sendkit-stash` for files on another disk, and is deleted once delivered or cancelled. Note that a hard link still follows *edits* made in place to the original; it only protects against deleting or moving it.
- **Notifications.** A desktop notification appears when something arrives, when a background or queued send finishes or fails, and when someone downloads a QR share. There's no notification for things you're already watching in a terminal. Turn them off with `send settings set notifications off`.
- **QR pages are tailnet-only.** They are served on `http://<tailscale-ip>:8787`, so only devices on your tailnet can reach them. The traffic is encrypted by WireGuard. Each link also carries a random 128-bit code and expires.
- **No service required.** If the background service isn't running, `send` does the job in the terminal you're using. With the service running, transfers continue in the background and survive reboots.

## Install (each Linux computer)

Tailscale must be installed and signed in. Download a binary from [Releases](../../releases), or build it (Go 1.22 or newer):

```bash
go build -trimpath -o send .
mkdir -p ~/.local/bin
install -m 0755 send ~/.local/bin/send
ln -sf send ~/.local/bin/clip
ln -sf send ~/.local/bin/clipcopy

send setup                          # name = Tailscale machine name, inbox = ~/Incoming
send service install
systemctl --user daemon-reload
systemctl --user enable --now sendkit
sudo loginctl enable-linger "$USER" # keep receiving while logged out
```

`send setup --name desktop --inbox ~/Downloads/Incoming` changes the name or inbox. The listen address defaults to `tailscale:8787`, meaning this machine's current Tailscale IP. The service waits for Tailscale at boot instead of crashing. **Install the same version on every computer**, because older Sendkit versions use a different protocol.

Check that each computer can see the others:

```bash
send devices
```

## Send

```bash
send report.pdf photos/            # pick a device with the arrow keys
send -z --name work.zip folder/ a.txt   # one ZIP
send -zi folder1/ folder2/          # a ZIP per item
send --to desktop folder/           # skip the picker
send --queue --to laptop big.iso    # send whenever the laptop is next online
send queue                          # queued and background sends: watch, retry, cancel
send status                         # all jobs
send status JOB_ID                  # watch one
send cancel JOB_ID
send retry JOB_ID
```

After you pick a computer, choose **Send now** or **Queue**. Computers that ran Sendkit before also appear while they're offline, and can only be queued.

The picker lists the following:

| Destination | When it appears |
| --- | --- |
| Your other computers (Sendkit) | They run Sendkit and trust this device |
| Taildrop | Phones, tablets and other devices that accept Taildrop |
| QR code | Always. Scan it to download in any tailnet device's browser |
| Public link | Only after you set up the optional Funnel gateway (below) |

While a transfer runs: `b` sends it to the background (when the service runs), `x` cancels it, and Ctrl-C pauses it when it is running in the foreground. A paused or failed job continues with `send retry JOB_ID`.

## Phone and iPad (QR, no app besides Tailscale)

The phone needs the Tailscale app, connected to the same tailnet.

```bash
send qr video.mp4                   # phone scans → preview and download (supports resume)
send qr --expiry 3h album/          # a gallery of every file, plus "Download all" as a ZIP
send qr list                        # active QR links: show again, extend, stop
send qr extend 3fa9 2h              # use the first few characters shown by `send qr list`
send receive                        # phone scans → choose files → saved into the inbox
send receive --here                 # …saved into the current directory instead
send receive --dir ~/Pictures --max 20G --expiry 1h
```

The download page shows a gallery with thumbnails. Tapping a file previews it: images, video, audio, text and PDF. Each file downloads on its own, or all of them as a ZIP. A QR link expires after 30 minutes by default (`send settings set qr-expiry 1h`). While it's showing, press `e` to add 30 minutes. The shared files are kept as a separate copy, as for queued sends, so deleting the originals doesn't break the link. That copy is deleted as soon as the link expires or you stop it.

The upload page accepts several files, or whole folders where the browser allows it (Android Chrome; iOS Safari supports files only). It shows progress, speed and time left, and retries a dropped connection. The terminal lists each file as it arrives. Press `q` to close the link, or `b` to leave it open until it expires (needs the service).

## Text

```bash
clip                       # paste text, Ctrl-D: prints a QR + a 6-digit code
clip --from-system         # share this machine's clipboard
clipcopy 482913            # on another computer: fetch it into the clipboard
```

The text page has a Copy button. Text links expire after 30 minutes.

The QR link carries a long random code, since nobody types it. The 6-digit code is only for typing into `clipcopy`, so it has tighter rules: it works **once**, for **10 minutes**, only from devices on your account or paired with you, and each device gets 10 tries a minute (30 for all devices together).

## Widget API (phones on your own account)

JSON endpoints on the same `http://<tailscale-ip>:8787` listener, for a phone widget. They answer only devices signed in to **this device's own Tailscale account**. Devices paired with a token can't use them. They need the service to be running.

```bash
# Live QR links: files waiting, text, open upload links. `waiting` counts offers + text.
curl http://desktop:8787/h/api/inbox
# {"device":"desktop","waiting":1,"items":[{"code":"…","kind":"offer","title":"Download · report.pdf (1 file, 2.1 MB)",
#   "name":"report.pdf","files":1,"size":2201234,"expires":"…","url":"http://100.x.y.z:8787/h/get/…"}],"updated":"…"}

# Open the inbox for uploads, like `send receive`. Open the returned url in the phone's browser.
curl -X POST -H 'Content-Type: application/json' -d '{"minutes":30}' http://desktop:8787/h/api/receive
# {"code":"…","url":"http://100.x.y.z:8787/h/put/…","dest":"Incoming","max_bytes":10737418240,"expires":"…"}
```

- `kind` is `offer` (files to download), `clip` (text) or `upload` (an open upload link). Text items don't include the text itself. Open `url` to read it.
- The body of `/h/api/receive` is optional. Without `minutes` the link lasts as long as the QR expiry setting. The limit is 1–1440 minutes and 10 GB per link, saved into the inbox. The request must send `Content-Type: application/json`, so a web page can't trigger it with a plain form.
- Uploads through a link opened this way trigger the usual "Received" desktop notification. They also show in `send qr list`, where you can extend or stop the link.

**Text into this computer's clipboard.** `POST /h/api/clip` with `{"text": "…"}` (up to 1 MiB) copies it and shows a notification. The reply is `{"copied": true}`, or `false` when the service can't reach a desktop clipboard; the text is then shown in the notification instead.

**Remote commands.** A phone can run commands you list in `~/.config/sendkit/commands.json`, and nothing else. Each runs as an argument list, without a shell, as your user. The file is read on every request, so edits apply at once.

```json
[
  {"id": "screen-off", "label": "Screen off", "token": "scr", "run": ["xset", "dpms", "force", "off"]},
  {"id": "mute", "label": "Mute", "run": ["wpctl", "set-mute", "@DEFAULT_AUDIO_SINK@", "toggle"]},
  {"id": "shutdown", "label": "Shut down", "token": "off", "run": ["systemctl", "poweroff"], "confirm": true}
]
```

- `GET /h/api/commands` lists them, each with its last run: `state` is `idle`, `running`, `ok` or `fail`, with the exit code and the last 2 KB of output.
- `POST /h/api/run/ID` starts one and returns 202, or 409 if it is already running. A failed run shows a desktop notification.
- `timeout` defaults to `10m` (at most `24h`); `dir` sets the working directory. `confirm: true` asks the client to confirm before running it; the server does not enforce it.
- Runs are kept in memory, so a restart resets them to `idle`.

## Devices on a different Tailscale account

On the receiver, `send identity` prints its address and a private token. On the sender, run `send peer add NAME ADDRESS` and paste the token at the hidden prompt. Use `send peer list` and `send peer remove NAME` to manage pairings.

## Optional: public internet links (Funnel) — experimental

This is the only part of Sendkit that faces the public internet, so it is opt-in and off by default. It is only for people **outside** your tailnet. The sender stages a copy of exactly one file, or a ZIP of the selection. A separate, locked-down gateway serves only that staged copy. Each link expires and has limits on how many browsers can enroll and download at once.

```bash
docker build -f Dockerfile.gateway -t sendkit-gateway .
mkdir -p "$(send link root)"
docker volume create sendkit-gateway-state
docker run -d --name sendkit-gateway --restart unless-stopped \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  --pids-limit 64 --memory 128m --cpus 1 --ulimit nofile=512:512 \
  -p 127.0.0.1:8899:8899 \
  --mount "type=bind,src=$(send link root),dst=/shares,readonly" \
  --mount type=volume,src=sendkit-gateway-state,dst=/state \
  sendkit-gateway
tailscale funnel --bg 8899
send link url https://YOUR-NODE.YOUR-TAILNET.ts.net

send link report.pdf
send link --expiry 30m --browsers 3 --concurrent 1 report.pdf
send link list | send link revoke ID | send link prune
```

Abuse limits, on top of each link's expiry, browser limit and simultaneous-download limit:

| Limit | Default | Flag on `send gateway` |
| --- | --- | --- |
| Open connections, everyone | 128 | `--max-connections` |
| Simultaneous downloads, everyone | 8 | `--max-downloads` |
| Simultaneous downloads, one visitor | 2 | `--per-visitor-downloads` |
| Requests per minute, one visitor | 120 | `--per-visitor-requests` |
| Link claims per minute | 10 per visitor, 120 in total | |
| Data served per link | file size × browsers × 3 (at least 16 MiB) | |
| Stalled download | dropped after 30 s without progress | |

A visitor is one IPv4 address or one IPv6 /64, taken from the address Funnel forwards. `docker logs sendkit-gateway` shows each enrolment and download with the visitor's address. If every line shows the same private address, the forwarded address isn't arriving and the per-visitor limits apply to everyone together.

## Upgrading

- This version uses protocol 3. Update **every** computer, then restart the service on each (`systemctl --user restart sendkit`). `send devices` shows computers that still run an older version.
- A transfer that was part-way through when you upgrade starts over from the beginning. Let running transfers finish first.

## Limitations

- Linux only for now (`stty`, systemd, `flock`, `statfs`).
- Browser uploads restart a file from the beginning if the connection drops. Computer-to-computer transfers and single-file browser downloads resume. The "Download all" ZIP is built while it downloads, so it restarts if interrupted.
- Thumbnails are made for JPEG, PNG and GIF. Other images (HEIC, WebP) are shown as-is if the browser supports them.
- Nearby Wi-Fi without Tailscale, Bluetooth and image clipboard are not implemented.

## Security

See [SECURITY.md](SECURITY.md) for the trust model and how to report a problem.

## License

[MIT](LICENSE)
