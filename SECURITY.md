# Security

## Trust model

- **Sendkit listens only on this device's Tailscale address** (`tailscale:8787` by default). Nothing is reachable from the internet or the local network unless you set up the optional public gateway.
- **Who may do what is decided by Tailscale.** For each request, Sendkit asks the local Tailscale daemon (`tailscale whois`) which node and user sent it.
  - Devices signed in to the **same Tailscale account** as this one are trusted: they can send files here and use the widget API.
  - A device on **another account** is trusted only after you pair it with a token (`send peer add`). Paired devices can send files, but can't use the widget API or run commands.
  - Tagged devices (`tag:…`) have no user, so they are never treated as the same account.
- **QR pages** (`/h/...`) are reachable by any device on your tailnet that has the link. Each link carries a random 128-bit code and expires. Consider your tailnet's ACLs to be the outer wall.
- **Remote commands** run only if listed in `~/.config/sendkit/commands.json`, as an argument list without a shell, as your user. The phone can choose *which* listed command runs, never *what* it runs. Don't list a command that takes its behaviour from input you don't control.
- **State-changing endpoints** require `Content-Type: application/json`, so a web page in a browser on your tailnet can't trigger them with a plain form.

## Public gateway

`send link` with the gateway container is the only feature meant to face the public internet, through Tailscale Funnel. It is experimental and off unless you run it. It serves only a staged, read-only copy of what you shared, from a container with no capabilities, a read-only filesystem and no access to anything else. Links expire, are limited in how many browsers can claim them, and can be revoked. It also caps connections, downloads and requests per visitor and in total, limits how much data each link can serve, and drops stalled downloads; the README lists the limits. Each link's secret is a 256-bit token kept in the URL fragment, which browsers never send to the server, and the gateway stores only its hash.

## Reporting a problem

Please report security issues privately through GitHub's **Report a vulnerability** button (Security tab) rather than in a public issue.
