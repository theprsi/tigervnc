# Clipboard file transfer (vncxfer)

Copy files, folders or an image on one side and paste them on the other,
in both directions, while the VNC session keeps running. Text still goes
through the normal VNC clipboard.

It works with any VNC server (TightVNC, macOS Screen Sharing, ...) because the
files don't go through VNC: a small helper, `vncxfer`, runs in the remote
desktop session and the viewer connects to it directly on port **5960**.

## How it behaves

- **Local → remote**: copy in Finder/Explorer, then click into the viewer.
  The transfer starts in the background; once it's verified the files are
  put on the remote clipboard as real files (CF_HDROP / file URLs), so Ctrl+V
  in Explorer or Cmd+V in Finder pastes them.
- **Remote → local**: copy in the session, then leave the viewer (click
  another window). The files are fetched and put on the local clipboard
  when ready. If you copied something else locally in the meantime, they are
  only saved, not put on the clipboard.
- **Images** (screenshots, copied pictures) travel the same way.
- Received files are kept in `Downloads/TigerVNC Transfers/<date time>/`
  on the receiving machine.
- While a transfer runs, the window title shows it, e.g.
  `cu-win-01 — ↓ 203 files · 41.3/67.7 MB · 61% ██████░░░░ · 1.2 MB/s · 0:22 left`,
  and on macOS the Dock icon gets a progress bar.
- **F8 → File transfers (status)...** opens the manager: queue and history,
  per-file progress, pause/resume, cancel, retry, remove, open folder. The
  **Helper** tab runs checks on the remote helper and fixes what it can.

## Installing the helper on a remote machine

Run it in the remote **desktop session** (it needs that session's
clipboard), as the user who is logged in there.

Windows (Win+R or PowerShell):

    powershell -ep bypass -c "irm https://github.com/theprsi/tigervnc/releases/download/vncxfer-v1/install.ps1 | iex"

macOS (Terminal):

    curl -fsSL https://github.com/theprsi/tigervnc/releases/download/vncxfer-v1/install.sh | sh

The script checks the download's SHA-256, then `vncxfer install --pair`:

| | Windows | macOS |
|---|---|---|
| binary | `%LOCALAPPDATA%\vncxfer\vncxfer.exe` | `~/Library/Application Support/vncxfer/vncxfer` |
| autostart | task "TigerVNC transfer helper": at logon, plus a watchdog every minute that restarts it if it stopped | LaunchAgent `com.theprsi.vncxfer` (restarted after a crash) |
| firewall | inbound TCP 5960 from the tailnet only (100.64.0.0/10, fd7a:115c:a1e0::/48); UAC prompt if not admin | nothing needed unless the macOS firewall is on (`doctor` prints the command) |
| log | `%LOCALAPPDATA%\vncxfer\helper.log` | `~/Library/Logs/vncxfer.log` |
| state | `%APPDATA%\vncxfer` | `~/Library/Application Support/vncxfer` |

Finally it shows a **pairing token** and puts it on the remote clipboard for 20
seconds. A viewer that is connected and focused picks it up through the VNC
clipboard and stores it (Keychain / Credential Manager, item
`vncxfer:<host>`); nothing else to do. Otherwise use **Helper → Pair with
token...** and paste it.

You don't have to type any of this: if the helper is missing, **Helper →
Fix selected** shows the command with **Copy** (it reaches the remote
clipboard when you click into the session) and, for Windows, **Run it for
me** (opens Win+R in the session and types it).

Uninstall: `vncxfer uninstall` (Windows: remove the firewall rule as admin
if it says so).

## Checking and repairing (`doctor`)

On the remote machine:

    vncxfer doctor          # installed, autostart, firewall, listening, version, session
    vncxfer doctor --fix    # reinstall what is broken

From the viewer, **Helper → Run checks** shows the same from the outside:

| check | fix |
|---|---|
| helper reachable on host:5960 | Install / start: the bootstrap command above |
| version (protocol) matches | Update helper: the viewer pushes the build it ships with; the helper replaces itself and restarts (Windows: within a minute, through the task) |
| paired | Pair: runs `vncxfer pair` in the session; the token comes back over the VNC clipboard |
| clipboard access (desktop session, not session 0) | reinstall |
| start at logon | Repair (re-registers the task / LaunchAgent) |
| firewall | Repair (UAC prompt on the remote on Windows) |

## Security

- The helper only listens on tailnet (100.64.0.0/10, Tailscale IPv6) and
  private LAN addresses, never on public ones, and it never runs without
  authentication.
- TLS 1.3 with the helper's self-signed certificate **pinned** by its
  SHA-256 (part of the pairing token), and a 32-byte pre-shared key the
  client proves with an HMAC over a TLS exporter value, so the proof is
  bound to that one connection. Failed attempts are delayed by a second.
- Paired clients can read only paths that were on the helper's clipboard
  and write only inside its staging folder; relative paths from the other
  side are checked (`filepath.IsLocal`) before use.
- The pairing token is a secret: anyone with it and network access to port
  5960 can exchange clipboard files with that desktop. To revoke all pairings,
  delete `helper-cert.pem`, `helper-key.pem` and `pairing.key` from the state
  folder and restart the helper, then pair again.

## Transfer engine

- 8 MiB chunks over 8 parallel TLS streams; each chunk carries its SHA-256.
- Compression (deflate, fastest level) only when a 64 KiB probe shrinks by
  10% or more, so archives, media and most binaries are sent as-is.
- Whole-file check at the end: SHA-256 over the per-chunk hashes, computed
  on both sides from the files on disk. On a mismatch only the differing
  chunks are re-sent.
- Resume: a dropped stream reconnects with backoff and continues; downloads
  keep a journal of finished chunks and uploads ask the helper which chunks it
  has, so a viewer restart resumes interrupted jobs too.
- The FLTK viewer doesn't do any of this itself: it starts `vncxfer agent`
  per connection and talks to it over an authenticated localhost socket with
  one-line messages, so a slow disk or network never blocks the session.

Measured (2026-12-01):

| path | size | vncxfer | baseline |
|---|---|---|---|
| Mac → cu-win-01 (tailnet via DERP relay, ~100 ms) | 256 MB | 1.2 MB/s | scp 0.9 MB/s |
| Mac helper → laly-dt (tailnet, direct, 4 ms) | 3 GB | 18.0 MB/s | scp 16 MB/s |
| laly-dt → Mac helper, helper killed mid-way | 3 GB | 29.1 MB/s, resumed, verified | |
| loopback on the Mac | 3.4 GB, 2004 files | ~1 GB/s | |

The relayed path to cu-win-01 is the limit there, not the engine: a direct
tailnet connection to that VM (UDP to it currently fails, so it falls back to
DERP) would raise it a lot.

## Building

    vncxfer/build.sh 0.2.0     # dist/: darwin universal, windows amd64, install scripts, SHA256SUMS
    cd vncxfer && go test ./...

`make dmg` and the Windows installer pick the binaries up from
`vncxfer/dist`. For a development build put `vncxfer` (Windows:
`vncxfer.exe`) next to the `vncviewer` binary. Release assets live on the
`vncxfer-v1` release of theprsi/tigervnc; the install scripts pin the
SHA-256 of the binaries uploaded with them, so upload all of `dist/`
together.

CLI for scripting and testing (token in `VNCXFER_PAIR`):

    vncxfer info <host>
    vncxfer get <host>              # fetch what is on the remote clipboard
    vncxfer put <host> <paths...>   # send files; they land on the remote clipboard
    vncxfer resume <host>           # continue the last interrupted job

## Limits

- Linux: the CLI and transfers build, but there is no clipboard or
  autostart support yet (no Linux viewer or remote was needed).
- Connections through `-via` SSH tunnels or Unix sockets don't get file
  transfer (the helper would have to be tunnelled too).
- File names containing `:` are rejected (unsafe on Windows).
- Symlinks are skipped; empty folders are kept.
- Received files stay in `TigerVNC Transfers` until you delete them.
