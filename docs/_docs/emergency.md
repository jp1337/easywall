---
layout: default
title: Security Emergency
description: A serious hole is announced, or somebody was in your easywall. What to do, in order.
---

# Security Emergency

The firewall keeps filtering without the web interface. So the first step is
always the same: **take the interface off the network.**

## A serious hole is announced

**1. Stop the interface.** The rules in force stay in force.

| Installed with | Command |
|---|---|
| Debian package | `sudo systemctl disable --now easywall-web` |
| Docker | `docker compose exec easywall supervisorctl stop easywall-web` — a restart of the container starts it again |

**2. Update** as soon as the [release](https://github.com/jp1337/easywall/releases)
is out: [Debian]({{ '/docs/installation/debian/' | relative_url }}),
[Docker]({{ '/docs/installation/docker/' | relative_url }}).

**3. Start it again:** `sudo systemctl enable --now easywall-web`, or
`docker compose up -d`.

## Keep it off the network for good

A hole nobody knows yet cannot be reached through a closed door. Pick one:

| | How |
|---|---|
| Only through SSH | `bind_addr = "127.0.0.1:12227"` in `web.toml`, restart, then `ssh -L 12227:127.0.0.1:12227 your-server` and open `https://localhost:12227` |
| Only from your networks | give the rule for port 12227 its [sources]({{ '/docs/features/ports/' | relative_url }}) — your VPN, your office |

## Somebody was in

Whoever controls the web interface can do what you can do in it: change rules,
apply them and confirm them. They cannot read root's files or stop the core. Go
through this on the console:

1. **Stop the interface**, as above, and update.
2. **Reset the account** in `/etc/easywall/web.toml`: empty `password`,
   `session_key`, `totp_secret` and `recovery_codes`, and delete
   `/var/lib/easywall/web/passkeys.json`. Everybody is signed out, and the
   [first-run wizard]({{ '/docs/installation/first-run/' | relative_url }}) starts again.
3. **Check the other settings in that file** — `bind_addr`, `trusted_proxies`
   and the notification address above all.
4. **Replace the certificate** and its key: the web interface can read both. For
   the self-signed one, delete `/etc/easywall/ssl`'s contents.
5. **Compare the rules**: `sudo nft list table inet easywall`, and the
   [audit log]({{ '/docs/features/audit-log/' | relative_url }}) for every apply you did not make.

## Report one

Privately, please:
[open a security advisory](https://github.com/jp1337/easywall/security/advisories/new).
