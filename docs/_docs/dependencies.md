---
layout: default
title: Dependencies
description: Every piece of third-party software easywall uses, what it is for, and which of the two processes it runs in.
---

# Dependencies

Everything easywall uses that somebody else wrote, and why. There are no version
numbers here: they change weekly, and
[`go.mod`](https://github.com/jp1337/easywall/blob/main/go.mod) and
[`package.json`](https://github.com/jp1337/easywall/blob/main/package.json) hold
the current ones.

| Where it runs | What that means |
|---|---|
| **Core** | as root, with no network listener |
| **Web** | unprivileged, reachable from the network |

Both are single Go binaries with their libraries compiled in. There is no
interpreter, no database and no library to install beside them.

## On your server

| Package | What for | Needed by |
|---|---|---|
| Linux kernel with nftables | does the filtering | everything |
| `nftables` | the `nft` command checks and loads [custom rules]({{ '/docs/features/custom-rules/' | relative_url }}). All other rules go to the kernel directly | Debian package, container |
| `ca-certificates` | verifies HTTPS when easywall fetches something | Debian package |
| `openssl` | generates the cookie signing key once, at installation | Debian package |
| `adduser` | creates the unprivileged account | Debian package |
| `logrotate` | rotates the log files; recommended, not required | Debian package |
| Alpine Linux | the base of the image | container |
| `supervisor` | runs both processes in one container | container |
| `tini` | passes signals on and reaps ended processes | container |
| `tzdata` | your time zone | container |

## Compiled into the core

| Library | What for | Licence |
|---|---|---|
| `github.com/google/nftables` | builds the rules and sends them to the kernel | Apache-2.0 |
| `github.com/mdlayher/netlink` | the kernel connection underneath | MIT |
| `github.com/florianl/go-nflog/v2` | receives the packets the firewall refused, for [Blocked traffic]({{ '/docs/features/blocked-traffic/' | relative_url }}) | MIT |
| `github.com/BurntSushi/toml` | reads the configuration files | MIT |
| `golang.org/x/sys` | Linux system calls | BSD-3-Clause |

These bring in `github.com/mdlayher/socket` (MIT), `golang.org/x/net` and
`golang.org/x/sync` (both BSD-3-Clause).

## Compiled into the web interface

| Library | What for | Licence |
|---|---|---|
| `github.com/go-chi/chi/v5` | maps an address to its page | MIT |
| `github.com/gorilla/sessions` | the signed session cookie | BSD-3-Clause |
| `github.com/go-webauthn/webauthn` | passkeys as a [second factor]({{ '/docs/features/two-factor/' | relative_url }}) | BSD-3-Clause |
| `github.com/boombuler/barcode` | the QR code for an authenticator app | MIT |
| `golang.org/x/crypto` | password hashing (Argon2id) and certificates from an authority such as Let's Encrypt | BSD-3-Clause |
| `golang.org/x/time` | limits sign-in attempts | BSD-3-Clause |
| `github.com/nicksnyder/go-i18n/v2` | the translations | MIT |
| `golang.org/x/text` | language names and text normalisation | BSD-3-Clause |
| `github.com/BurntSushi/toml` | reads the configuration files | MIT |

Three of them bring in more:

| Brought in by | Libraries |
|---|---|
| `github.com/go-webauthn/webauthn` | `github.com/go-webauthn/x`, `github.com/google/uuid` (BSD-3-Clause) · `github.com/google/go-tpm` (Apache-2.0) · `github.com/fxamacker/cbor/v2`, `github.com/x448/float16`, `github.com/go-viper/mapstructure/v2`, `github.com/golang-jwt/jwt/v5`, `github.com/tinylib/msgp`, `github.com/philhofer/fwd` (MIT) |
| `github.com/gorilla/sessions` | `github.com/gorilla/securecookie` (BSD-3-Clause) |
| `golang.org/x/crypto` | `golang.org/x/net`, `golang.org/x/sys` (BSD-3-Clause) |

## In your browser

Served by easywall itself. Nothing is loaded from another host, unless you switch on
`cloudflare_web_analytics`.

| Asset | What for | Licence |
|---|---|---|
| `htmx.org` | updates parts of a page without reloading it | 0BSD |
| `flag-icons` | the country flags | MIT |
| Inter, JetBrains Mono | the two typefaces | OFL-1.1 |

## Only to build and test

None of this reaches your server.

| Tool | What for |
|---|---|
| Go | compiles both binaries; its standard library provides HTTPS and TLS |
| `tailwindcss`, `@tailwindcss/cli` | generate the stylesheets |
| `playwright-core` | checks the interface in a real browser |
| `subset-font` | embeds the fonts in the documentation's diagrams |
| `github.com/descope/virtualwebauthn` | plays the passkey in tests |
| `github.com/google/go-cmp` | compares values in a library's tests |

## Services easywall contacts

A dependency can also be somebody else's server. Every request easywall can
make, and how to switch it off, is
[listed under Security]({{ '/docs/security/' | relative_url }}#every-request-that-goes-out).

## How they are kept current

Every change is checked against the Go vulnerability database, and updates are
raised automatically. What happens with a finding is on the
[Security]({{ '/docs/security/' | relative_url }}) page.
