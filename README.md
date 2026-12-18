# bitBang CLI

[![Tests](https://github.com/richlegrand/bitbang-cli/actions/workflows/tests.yml/badge.svg)](https://github.com/richlegrand/bitbang-cli/actions/workflows/tests.yml)
[![Release](https://badgen.net/github/release/richlegrand/bitbang-cli)](https://github.com/richlegrand/bitbang-cli/releases/latest)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

This is part of the [bitBang](https://github.com/richlegrand/bitbang) project.

`bitbang` is a single static binary remote-access multitool. Run it on your machine and 
then from any browser get an interactive shell, file browser, and full proxy (reach web apps
on that machine's network). Beyond the browser, it does TCP port forwarding, file copy, and terminal sharing. It requires no account.

![Install bitbang, run bitbang serve, and open the printed URL in a browser to get a shell, a file browser, and a proxy to the machine's network](assets/demo.webp)

On the machine you want to reach:

```
curl -sSfL bitba.ng/install | sh
bitbang serve
```

`serve` prints a URL. Open it in any browser and you get a terminal, a file browser, and a proxy to that machine's network -- or reach the same machine from another terminal with `bitbang connect <url>`, which adds port forwarding (`-L`) and file copy (`bitbang cp`). The connection is end-to-end encrypted and peer-to-peer; the `bitba.ng` server introduces the two ends, then steps aside. The [whitepaper](https://github.com/richlegrand/bitbang/blob/main/whitepaper.md) covers the design in depth.

## How it compares

|                                | ngrok                  | Tailscale                      | bitBang CLI          |
| ------------------------------ | ---------------------- | ------------------------------ | ------------------- |
| Setup before first use         | Account + authtoken    | Account + login on each device | Run one command |
| To share something, you run    | a web server, plus ngrok | their client on both machines | `bitbang serve` |
| What a browser on the far end gets | the web server you were already running | nothing -- it needs their client | a terminal, a file browser, and web apps on the remote network |
| Data path                      | their servers          | P2P (relay fallback)           | P2P (relay fallback) |
| End-to-end encrypted           | Not by default         | Yes                            | Yes             |

Why not just use SSH? The 
[FAQ](https://github.com/richlegrand/bitbang/blob/main/FAQ.md#how-bitbang-cli-compares) 
answers this and other questions.


## Recipes

- [Share your media library with family (Jellyfin)](https://github.com/richlegrand/bitbang/blob/main/cookbook.md#share-your-media-library-with-family-jellyfin)
- [Share a 10 GB file without uploading it anywhere](https://github.com/richlegrand/bitbang/blob/main/cookbook.md#share-files-without-uploading-them-anywhere)
- [Show someone the error you are stuck on](https://github.com/richlegrand/bitbang/blob/main/cookbook.md#show-someone-the-error-you-are-stuck-on)
- [Give someone access that expires](https://github.com/richlegrand/bitbang/blob/main/cookbook.md#give-someone-access-that-expires)
- [Check your agent session from your phone (Claude Code, tmux)](https://github.com/richlegrand/bitbang/blob/main/cookbook.md#check-your-agent-session-from-your-phone-claude-code-tmux)
- [Get files onto your Raspberry Pi](https://github.com/richlegrand/bitbang/blob/main/cookbook.md#get-files-onto-your-raspberry-pi)
- [Mount your home NAS from anywhere (SMB)](https://github.com/richlegrand/bitbang/blob/main/cookbook.md#mount-your-home-nas-from-anywhere-smb)

More recipes are in the [cookbook](https://github.com/richlegrand/bitbang/blob/main/cookbook.md): accessing home services, remote desktops, databases, robots, 
ESP32 devices.

## Using `bitbang`

Every connection has two ends: a **listener** (`bitbang serve`, running on the machine being reached) and a **connector** (a browser, or the `bitbang` CLI, on the machine doing the reaching). One listener URL serves both kinds of connector.

### The listener: `bitbang serve`

```
bitbang serve                    # everything: shell + proxy + files + forward
bitbang serve shell              # just a terminal
bitbang serve files ~/share      # just a directory (-files-upload to allow uploads)
bitbang serve proxy localhost:8080       # just one web app, straight at the URL
bitbang serve proxy a.lan:80,b.lan:80    # ...or several, chosen in the browser
bitbang serve forward 127.0.0.1:22       # just TCP, for `connect -L`

bitbang serve shell files ~/share proxy nas.lan:8096   # any combination
```

Each prints a QR code, URL and a pairing code. The mode picks what the
listener can do at all: `serve shell` has no forwarding to grant, and a
forward-only listener never starts a shell, so there is nothing to escalate
to.

One **default** worth knowing: **forwarding and the proxy reach any host:port the
listener can reach**, not only the one you had in mind, so a link handed out
for a database also reaches the rest of that network. Naming targets after the
word narrows it -- `forward db.internal:5432` reaches that and nothing else.
[What a forwarding listener exposes](https://github.com/richlegrand/bitbang/blob/main/cookbook.md#what-a-forwarding-listener-exposes)
has the details.

Everything bitBang stores about itself (the identity that fixes your URL, the
link table, saved devices) lives in `~/.bitbang`. For a service, `-home` or
`BITBANG_HOME` sets the directory, and systemd's `StateDirectory=` needs
nothing else; see [CLI.md](CLI.md#where-bitbang-keeps-its-files).

### Sharing a running session: `bitbang share`

`serve shell` starts a new shell. `share` publishes a tmux session that is
already running:

```
bitbang share                    # publish the current tmux session
bitbang share --read-only        # publish without a control URL
bitbang share status|stop|rotate
```

It prints a **Control URL**, which can type, and a **View URL**, which only
watches. `--ttl 1h` makes the share expire. Hosting needs tmux 3.2+ (Linux,
macOS or WSL). [CLI.md](CLI.md#bitbang-share----publish-a-running-tmux-session)
has the rest.

### Handing out limited access: `bitbang link`

One listener, one URL, and as many **access links** as you need. Each is a
separate code on the URL, granting a subset of what the listener offers
and optionally lapsing at a specified time:

```
bitbang link edit                # add entries in $EDITOR
bitbang link ls                  # what you have handed out
bitbang link rm <label>          # revoke one
bitbang link qr <label>          # its URL and QR code
```

```json
[
  {"label": "ana",  "grant": "files", "expires": "2026-09-01T00:00:00Z"},
  {"label": "ben",  "grant": "files /srv/photos"},
  {"label": "dev",  "grant": "shell forward 127.0.0.1:5432"}
]
```

```
  0) owner  files forward proxy shell
     https://bitba.ng/8ach_I7oQk2vBb9xYzT0Lw#_vtQ0JCPe7s
  1) ana    files  expires in 6d
     https://bitba.ng/8ach_I7oQk2vBb9xYzT0Lw#T-Ty_HhvLfY
  2) ben    files /srv/photos
     https://bitba.ng/8ach_I7oQk2vBb9xYzT0Lw#L6La8OzBO74
  3) dev    forward 127.0.0.1:5432 shell
     https://bitba.ng/8ach_I7oQk2vBb9xYzT0Lw#8kmI3LYzB7E
```

A grant can only narrow what the listener serves, down to one folder, one
forward target or one command. Revoking or expiring a link closes the
sessions already using it.
[Give someone access that expires](https://github.com/richlegrand/bitbang/blob/main/cookbook.md#give-someone-access-that-expires)
walks through it, and [CLI.md](CLI.md#bitbang-link----access-links-for-a-listener)
has the fields.

### Pairing with a 6-digit code

When you can't paste a URL or scan a QR code, such as when you're on the phone, or within yelling distance, `bitbang serve` also prints a short **pairing code**. The other party opens `bitba.ng/<code>` (or runs `bitbang connect <code>`), their screen shows a second 6-digit number, and they read *that* one back to you. You type it in to approve. A machine-in-the-middle can't make the two numbers match, and pairing saves the device connection credentials for next time, e.g. `bitbang connect nas1`.  If you know [Magic Wormhole](https://github.com/magic-wormhole/magic-wormhole), the shape is similar -- a spoken code that securely introduces two machines.

![Server prints a 5-minute pairing code; the other party enters it at bitba.ng, their screen shows a 6-digit challenge to read aloud, and typing it back on the serving machine approves the connection](assets/pairing.webp)

### Connecting from a browser

Open the URL. Depending on what's served, you get:

- **Shell** -- a full terminal in the page (colors, resize, copy/paste).
- **Files** -- browse, preview, download, and upload.
- **Proxy** -- type a LAN address (`nas.local`, `192.168.1.10:8080`, `localhost:3000/admin`) and use the app as if you were local. Logins, cookies, uploads, and streaming all work.

<!-- TODO: per-feature demos -->
<!-- ![Remote shell in a browser tab](assets/shell.webp) -->
<!-- ![Streaming Jellyfin through the proxy](assets/jellyfin.webp) -->

### Connecting from the CLI

```
bitbang connect <url>                                   # interactive shell
bitbang connect <url> -- tail -f /var/log/syslog        # one-shot command
bitbang connect <url> -L 15432:db.internal:5432         # local TCP forwarding
bitbang connect <url> -L 14450:nas.local:445 -L 15900:[fd00::20]:5900
bitbang cp <url>:/var/log/app.log ./app.log             # copy files, scp-style
bitbang cp - <url>:/tmp/firmware.bin < firmware.bin     # stdin/stdout work too
```

`-L` forwards **TCP only**, like `ssh -L`, and needs a listener serving
`forward`. It binds `127.0.0.1` unless you pass `-g`, which makes the forwarded
port reachable from your local network -- and anyone who reaches it gets
whatever the tunnel reaches, with no bitBang credential in front of it.

Every successful connect or pairing is saved to `~/.bitbang/devices.json`, so from then on a short name is enough: `bitbang connect nas1`.

### Bring your own TURN

Most connections go straight peer-to-peer. When both ends sit behind a NAT
that won't hole-punch, the traffic needs a relay, and by default that's ours,
which is time and resource limited (we only have modest bandwidth).
You can supply your own TURN server and avoid these limitations if you wish.
`-ice-servers` points the listener at your own TURN server:

```
bitbang serve -ice-servers ~/turn.json
```

Both ends then use your relay, and ours is never involved. Any coturn, or a
hosted provider like Cloudflare or Twilio, works. A relay only ever sees
ciphertext, ours included. [CLI.md](CLI.md#bring-your-own-turn) has the file
format.

## Platform support

One binary per platform, no runtime dependencies. Everything works
everywhere except the two rows called out below.

|                                          | Linux | macOS | Windows |
| ---------------------------------------- | :---: | :---: | :-----: |
| Shell, files, proxy (`bitbang serve`)     |  yes  |  yes  |   yes   |
| TCP forwarding (`-L`)                     |  yes  |  yes  |   yes   |
| Access links -- grant, expiry, revocation |  yes  |  yes  |   yes   |
| Bring your own TURN                       |  yes  |  yes  |   yes   |
| Pairing with a 6-digit code               |  yes  |  yes  |   yes   |
| The listener console (Enter)              |  yes  |  yes  |   yes   |
| `bitbang connect`, `bitbang cp`           |  yes  |  yes  |   yes   |
| Viewing a shared session                  |  yes  |  yes  |   yes   |
| **Hosting a share** (`bitbang share`)     |  yes  |  yes  |  no *   |
| **Terminal resize while connected**       |  yes  |  yes  |  no **  |

\* `bitbang share` publishes a tmux session, so hosting one needs tmux --
Linux, macOS, or WSL. Native Windows can still open share URLs with
`bitbang connect`.

\*\* A Windows connector does not notice its terminal being resized, so the
remote shell keeps the size it started with until you reconnect. Unix
gets this from `SIGWINCH`, which Windows has no equivalent of.

## Security

- **End-to-end encrypted.** All traffic rides WebRTC's DTLS, peer to peer. A TURN relay, if one is needed, sees ciphertext only.
- **The secret never touches the server.** The access code lives in the URL fragment (`#…`), which browsers never send, and the listener checks it itself.
- **The URL is a bearer credential.** Anyone who has it gets whatever you chose to serve -- a shell, if you ran `serve shell`. Share it accordingly, narrow it with [access links](#handing-out-limited-access-bitbang-link), or add a PIN (`--pin`).
- **The CLI doesn't trust the server's code.** A browser runs JavaScript served by the signaling server; `bitbang connect` is a binary you installed and checksummed.
- **No account, no telemetry.**

The FAQ's [Trust and security](https://github.com/richlegrand/bitbang/blob/main/FAQ.md#trust-and-security)
answers the usual questions, and
[Minimal-Trust Signaling](https://github.com/richlegrand/bitbang/blob/main/trustless-signaling.md)
covers how the two ends authenticate each other so the server can't insert
itself.

## Install

```
curl -sSfL bitba.ng/install | sh
```

Linux and macOS. Detects your OS and arch (`amd64`, `arm64`, and `armv7` on Linux), downloads the binary from the latest [GitHub release](https://github.com/richlegrand/bitbang-cli/releases), verifies its SHA-256 against the release's `checksums.txt`, and installs to `~/.local/bin/bitbang`. `bitba.ng/install` redirects to [`install.sh`](install.sh) in this repo; the FAQ's [Isn't `curl | sh` risky?](https://github.com/richlegrand/bitbang/blob/main/FAQ.md#isnt-curl--sh-risky) explains the rest.

Pin a version, change the location, or read the script before running it:

```
curl -sSfL bitba.ng/install | sh -s -- --version 0.5.0
curl -sSfL bitba.ng/install | sh -s -- --prefix /usr/local/bin

curl -sSfL bitba.ng/install -o install.sh && less install.sh && sh install.sh
```

Release tags have no `v` prefix (`0.5.0`, not `v0.5.0`).

Windows builds are published as `bitbang-windows-amd64.exe` and
`bitbang-windows-arm64.exe`. Download the appropriate binary from Releases,
rename it to `bitbang.exe`, and place it on your `PATH`.
**Build from source:** see [below](#building-from-source).

**macOS and Gatekeeper.** The install one-liner above is unaffected: `curl` does
not set the `com.apple.quarantine` attribute, so the binary it fetches runs
normally. If you instead download `bitbang-darwin-arm64` from the Releases page
in a browser, macOS quarantines it and refuses to open it, because the release
binaries are not notarized. Clear it with either of:

```
xattr -d com.apple.quarantine ./bitbang-darwin-arm64
```

or right-click the file in Finder and choose Open, which offers a one-time
override. Alternatively, build from source, which never quarantines.

**Windows and SmartScreen.** The same thing happens on Windows, for the same
reason. A browser download attaches Mark-of-the-Web, so the first run shows
*"Windows protected your PC"* -- choose **More info**, then **Run anyway**. The
release binaries are not code-signed, so this is expected rather than a sign
anything is wrong. Fetching the `.exe` with `curl` or PowerShell's
`Invoke-WebRequest` does not attach it, and neither does building from source.

## Command reference

Every subcommand and flag lives in **[CLI.md](CLI.md)**, and `bitbang <command>
--help` prints the same thing at the terminal.

## Building from source

Requires Go 1.25+. Pure Go, statically linked (`CGO_ENABLED=0`) -- trivial cross-compilation, no runtime dependencies.

```
go build ./cmd/bitbang/

# cross-compile:
GOOS=linux   GOARCH=arm64        go build -o bitbang-arm64 ./cmd/bitbang/
GOOS=linux   GOARCH=arm GOARM=7  go build -o bitbang-armv7 ./cmd/bitbang/
GOOS=windows GOARCH=amd64        go build -o bitbang.exe   ./cmd/bitbang/
GOOS=darwin  GOARCH=arm64        go build -o bitbang-macos ./cmd/bitbang/
```

From Windows Command Prompt:

```bat
go build -o bitbang.exe .\cmd\bitbang
go test .\...
run_tests.cmd unit
```

Shell commands, file sharing, proxying, and the CLI client are supported on
Windows. Interactive browser and CLI shells use Windows ConPTY, including
terminal input echo, line editing, VT output, and resize events. ConPTY requires
Windows 10 version 1809 or Windows Server 2019 or later.

## Diagrams

<p align="center">
  <img src="assets/bitbang-cli-shell-files.png" alt="bitbang CLI shell and file sharing" width="760">
  <img src="assets/bitbang-cli-proxy.png" alt="bitbang CLI proxy operation" width="720">  
</p>

## Roadmap

Shipping today: **shell, files, and proxy**, reachable from the browser or the CLI, plus **TCP port forwarding**, scp-style file copy, **ad-hoc pairing** with a saved device table, **terminal sharing** (`bitbang share`), and **access links** (`bitbang link`) that narrow and expire what a URL grants. Designed and on the way:

- **Serial bridging** -- drive a remote `/dev/ttyUSB0` from a local virtual port (e.g. run Arduino IDE over the internet). An issue has been opened [here](https://github.com/richlegrand/bitbang-cli/issues/3).
- **Remote desktop** -- screen over a WebRTC video track, keyboard/mouse over the data channel.

## License

MIT -- see [LICENSE](LICENSE). Third-party libraries retain their own licenses.
The binary includes Go libraries such as Pion WebRTC (MIT) and Go's `x/`
packages (BSD 3-Clause).

## Contributing

Issues and PRs welcome. Recipes live in the
[cookbook](https://github.com/richlegrand/bitbang/blob/main/cookbook.md), in
the bitbang repo, because they span every project; adding one is a PR there.
