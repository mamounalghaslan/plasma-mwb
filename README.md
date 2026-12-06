# plasma-mwb

Mouse Without Borders client for KDE Plasma.

Share your Windows keyboard and mouse with a Plasma / Wayland machine using only
[PowerToys Mouse Without Borders](https://learn.microsoft.com/en-us/windows/powertoys/mouse-without-borders)
on the Windows side — nothing extra to install there.

## Built on bketelsen/mwb

The protocol work in this project is not original. `mwbd` is derived from
**[bketelsen/mwb](https://github.com/bketelsen/mwb)** (MIT), which reverse
engineered the Mouse Without Borders wire protocol and implemented the
handshake, packet encoding, machine matrix, and `uinput` injection that make
talking to PowerToys possible at all. That is the hard part, and it was solved
there first.

What this project adds is the desktop integration: a D-Bus control surface, a
Plasma system tray applet, KWallet-backed key storage, and a systemd user
service. If you want the protocol implementation, go read the upstream project.

## Status

Working and in daily use. The `mwbd` daemon speaks the MWB wire protocol,
injects input through `uinput`, and publishes state and controls on the session
bus. The `local.mwb` applet lives in the system tray and drives it.

Verified against a real PowerToys peer, not a mock: the security key can be set
from the widget with no environment file present, it lands in KWallet, and the
handshake succeeds. The service survives a reboot, reaching a completed
handshake ~350ms after session start with the key read from the wallet.

## Architecture

Two pieces, because a Plasma applet cannot open raw sockets or write to
`/dev/uinput` — and shouldn't, since it runs inside `plasmashell`:

| Piece | What it is | Role |
|---|---|---|
| `mwbd` | Go daemon, systemd **user** service | Speaks the MWB wire protocol, injects input via `uinput`, publishes state on D-Bus |
| `local.mwb` | QML plasmoid, system tray | Status icon, connect/disconnect, "input is here" indicator, configuration |

They talk over D-Bus on `io.github.mamounalghaslan.PlasmaMwb`.

The applet stores nothing of its own. Host and machine name live in the
daemon's `config.toml`; the security key lives in KWallet. A second copy in the
applet's own config would be a second source of truth that silently drifts.

## Requirements

- KDE Plasma 6
- `uinput` kernel module, with access to `/dev/uinput`
- Go 1.25+ (to build `mwbd`)
- A Windows machine running PowerToys Mouse Without Borders

## Install

1. `make install` builds `mwbd`, installs it to `~/.local/bin/mwbd`, installs
   the systemd user unit to `~/.config/systemd/user/plasma-mwb.service`, and
   installs (or upgrades) the `local.mwb` applet. Run it again any time to pick
   up changes — it's idempotent. `make uninstall` reverses all three.
2. Start the daemon: `systemctl --user enable --now plasma-mwb.service`. No
   configuration file is needed first: with none, the daemon starts and waits
   for the widget to give it a host.
3. Add the widget: "Configure System Tray…" → "Entries" → enable
   "Mouse Without Borders".
4. Open the widget's settings (the **Configure…** button in its popup) and set
   the Windows machine's address and the shared security key. That is the whole
   configuration.

> **After `make install`, restart `plasmashell`** (`kquitapp6 plasmashell && kstart plasmashell`)
> if the applet was already loaded. `kpackagetool6` updates the package on disk,
> but a running `plasmashell` keeps the previously compiled QML in memory.

## Using the widget

The tray icon reflects the daemon's state, and the popup shows:

- connection state, the peer's name, and how long the link has been up
- which machine is driving: both machines' names with an arrow from the one
  whose mouse and keyboard are in use to the one they control, the driving
  side in bold (green while Windows drives this machine, the theme's highlight
  colour while this machine drives Windows), and a plain line between them
  while each machine uses its own input
- the Windows machine's address and this machine's name
- errors as they happen, in the widget rather than only in the journal
- a connect/disconnect toggle and a route into settings

### Controlling Windows from this machine

By default the input only flows one way: the Windows machine can drive this
one. To go the other way, open the widget's settings and tick **Let this machine
control the Windows machine**. It takes effect at once, and is remembered
across restarts (it is the `control_windows` key below).

With it on, pushing the pointer through the screen edge that faces Windows
hands this machine's mouse and keyboard over to it, and the popup's arrow
points from this machine to Windows. This uses the desktop's InputCapture portal, so it needs Plasma 6.1
or newer on Wayland.

- **Permission.** Plasma asks for permission the first time. Tick the remember
  option in that dialog so it is not asked again; without it the dialog comes
  back every time the daemon starts. Plasma 6.1 to 6.6 cannot remember the
  approval at all (the dialog has no such option there), so it appears on each
  connection; Plasma 6.7 and later can.
- **Escape hatch.** Press Meta+Shift+Escape to take the pointer back at any
  time.
- **Notification.** Each time the pointer crosses to Windows, a "Mouse Without
  Borders" notification says which machine you are controlling and reminds you
  of the escape shortcut. `make install` turns off the portal's own "KDE
  Portal Integration" popup for input capture, which said the same thing less
  clearly; that setting covers every app that uses input capture, and
  `make uninstall` turns it back on.
- **Key repeat.** A key held down repeats on Windows after 600 ms, 25 times a
  second (Plasma's default timing; the daemon generates the repeats, as
  Windows does not repeat injected keys). Shift, Ctrl, Alt, Meta, Caps Lock and
  Num Lock do not repeat.
- **Scrolling.** A mouse wheel scrolls Windows one notch per notch. Touchpad
  scrolling sends one wheel notch for every 15 pixels of finger travel, the
  Wayland convention, so it moves in notch-sized steps on Windows.
- **Which edge.** The daemon works out which edge faces Windows from the
  machine layout Mouse Without Borders shares. If it cannot, the widget says so
  and suggests setting `control_edge`.
- **Problems** are shown in the widget, prefixed `capture:`, with a hint: the
  permission was refused (allow it, or turn the option off), the edge is
  unknown (set `control_edge` in `config.toml`), or the portal is missing.

The icon stays in the panel even when disconnected, deliberately: the one
control that matters when the link is down is the one you cannot click on a
hidden icon. Set the tray entry to "Hidden" if you'd rather it collapse.

## Configuration

The widget is the supported way to configure this. `~/.config/plasma-mwb/config.toml`
is written by the daemon; edit it by hand only for settings the widget does not
expose:

| Key | Meaning |
|---|---|
| `host` | The Windows machine, by hostname or IP. Also set by the widget. |
| `name` | This machine's name in Mouse Without Borders. Defaults to the system hostname, truncated to the 15 bytes MWB puts on the wire. Also set by the widget. |
| `port` | The MWB **base** port, default `15100`. The daemon connects on `port + 1`, so the default dials `15101` — set the base port here, not the message port. |
| `autoconnect` | Set to `false` to start disconnected and wait for you to press Connect in the widget. Defaults to `true`. Setting a host from the widget still connects, since that is an explicit action. |
| `target_screen` | Confine the remote pointer to one output (a connector name such as `HDMI-A-1`) instead of the whole desktop. Unset means the whole desktop. |
| `control_windows` | Set to `true` to let this machine drive the Windows machine: a barrier is armed on the screen edge that leads to it, and pushing the pointer through hands this machine's mouse and keyboard over. Defaults to `false`. Also set by the widget's "Let this machine control the Windows machine" checkbox. Plasma asks for permission the first time; tick the remember option in that dialog so it is not asked again. Meta+Shift+Escape takes the pointer back at any time. Needs Plasma 6.1 or newer on Wayland. |
| `control_edge` | Which edge leads to Windows: `left`, `right`, `top` or `bottom`. Unset means "work it out from the machine layout Mouse Without Borders shares"; set it if that fails. Any other value does not stop the daemon: it is ignored with a warning in the log while `control_windows` is off, and shown in the widget as a `capture: control_edge` error while it is on. |
| `windows_screen` | The size of the whole Windows desktop as `WIDTHxHEIGHT`, all its monitors together: two screens side by side, 2560x1440 and 1920x1200, make `4480x1440`. Mouse Without Borders never says it, and the pointer moves at the same speed across and down only when it is right. Unset means 16:9. Also set by the widget's "Windows screen size" field. An unreadable value does not stop the daemon: it is ignored with a warning in the log. |
| `capture_restore_token` | Written by the daemon after you approve the permission dialog, so it is not shown again. Delete the line to be asked again. |

Never put the security key in this file: `mwbd` **refuses to load** a
`config.toml` containing a key field rather than quietly reading a secret out
of a plaintext file. Restart the daemon after editing by hand
(`systemctl --user restart plasma-mwb.service`).

For development, `MWB_SECURITY_KEY` in the daemon's environment overrides the
wallet-stored key. If you set it via `~/.config/plasma-mwb/env` for the systemd
unit (user services don't inherit your shell environment), that file must be
`chmod 600` — it holds the key in plaintext.

## D-Bus interface

Service `io.github.mamounalghaslan.PlasmaMwb`, path
`/io/github/mamounalghaslan/PlasmaMwb`, interface
`io.github.mamounalghaslan.PlasmaMwb1`.

| Member | Signature | Notes |
|---|---|---|
| `Connect` | — | Idempotent; resets the reconnect backoff |
| `Disconnect` | — | Stops reconnecting until `Connect` |
| `SetConfig` | `ss` | host, machine name. Persists and redials. Rejects an empty host |
| `SetSecurityKey` | `s` | Writes to KWallet. **Write-only — there is no getter, by design** |
| `ClearSecurityKey` | — | Removes it from the wallet |
| `SetControlWindows` | `b` | Turns reverse control on or off: persists `control_windows` and starts or stops the capture session. Fails if no host is configured |
| `SetWindowsScreen` | `s` | Sets the Windows desktop size (`WIDTHxHEIGHT`, or empty for 16:9): persists `windows_screen` and applies it at once. Fails for an unreadable size or if no host is configured |
| `State` | `s` | `disconnected`, `connecting`, `connected`, `error` |
| `Configured` | `b` | True when a host **and** a key are both available |
| `Host`, `MachineName`, `RemoteName` | `s` | |
| `ConnectedSince` | `x` | Unix seconds; `0` when not connected |
| `Direction` | `s` | Where input goes: `local` (each machine its own), `remote-here` (Windows drives this machine) or `here-remote` (this machine drives Windows) |
| `HasFocus` | `b` | **Deprecated**, derived: true exactly when `Direction` is `remote-here`. Kept for one release so an older applet keeps working; use `Direction` |
| `ControlWindows` | `b` | Mirrors `control_windows` in the config |
| `WindowsScreen` | `s` | Mirrors `windows_screen` in the config |
| `LastError` | `s` | Empty when healthy. Reverse-control failures start with `capture:` (permission refused, unknown edge, portal unavailable) |

All properties emit `PropertiesChanged`.

## Development

```
make build     # build ./mwbd
make test      # go test ./...
make install   # install daemon, unit, and applet
make uninstall # remove all three
```

`mwbd` flags:

| Flag | Purpose |
|---|---|
| `--config PATH` | Override the config file location |
| `--debug` | Debug logging |
| `--fake` | Publish synthetic state on D-Bus; no network, no uinput. For working on the applet without a Windows peer |
| `--probe-uinput` | Create the virtual devices, report, and exit. For diagnosing permissions |
| `--probe-capture EDGE` | Capture the local mouse and keyboard at `left`, `right`, `top` or `bottom` and print what arrives. See Diagnostics |
| `--timeout DURATION` | With `--probe-capture`: how long to wait for the pointer to reach the edge (default `30s`) |
| `--restore-token TOKEN` | With `--probe-capture`: the token a previous run printed, to skip the permission dialog |

When working on the QML, remember that `plasmawindowed local.mwb` reads
`~/.local/share/plasma/plasmoids/local.mwb`, **never** the source tree. Always
`kpackagetool6 --type Plasma/Applet --upgrade plasmoid` first, or you will be
testing the previously installed code.

In `--fake` mode the directions cycle through `local`, `remote-here`,
`here-remote` and a `capture:` error (a different one each lap), and
`SetControlWindows` only flips the published property: nothing is written and
no capture session starts.

Note that `--fake` pins `Configured` to true. Anything that depends on the
unconfigured state has to be exercised against a real daemon.

## Diagnostics

`mwbd --probe-uinput` creates and destroys the virtual mouse and keyboard, which
shows whether `/dev/uinput` is usable.

`mwbd --probe-capture right` checks the other direction, taking this machine's
mouse and keyboard through the desktop's InputCapture portal. It arms a barrier
on the chosen edge; push the pointer into that edge and it prints each motion,
button, scroll and key it receives. Press Escape, wait out `--timeout`, or use
KWin's own escape hatch, Meta+Shift+Escape, and the pointer is put back just
inside the edge. Ctrl+C does the same.

The first run shows a one-time permission dialog from the desktop and prints a
restore token. Pass it as `--restore-token TOKEN` next time to skip the dialog.
Needs a Wayland session on Plasma 6.1 or newer.

## Troubleshooting

**Nothing happens / "connection refused".** PowerToys MWB must be running on
Windows and the machine must be reachable. Remember the port offset: with the
default `port = 15100`, the daemon dials **15101**.

**The link drops whenever Windows locks.** Mouse Without Borders closes its
port while Windows is locked, so the daemon sees "connection refused". It
redials every second while the port refuses, and logs only the first refusal,
so the link comes back within about a second of unlocking. Other failures (an
unreachable host, a timeout) still back off, up to 30 seconds.

**"no security key set".** Set it in the widget's settings. If you set
`MWB_SECURITY_KEY` instead, note it overrides the wallet.

**The widget shows "service is not running".** `systemctl --user status plasma-mwb.service`,
and `journalctl --user -u plasma-mwb.service -b` for why.

**Input doesn't inject.** `mwbd --probe-uinput` reports whether the virtual
devices can be created; failures here are almost always `/dev/uinput`
permissions.

**Changes to the applet don't appear.** Restart `plasmashell` — see the note
under Install.

### Controlling Windows from this machine

**The pointer is stuck on Windows.** Press Meta+Shift+Escape: KWin ends the
capture and the pointer comes back here. Crossing the edge again captures
again. The daemon also hands the pointer back by itself whenever the capture
can no longer work: the link to Windows drops, the portal or the compositor
restarts, the monitor with the barrier goes away, or the daemon is stopped.

**The permission dialog keeps coming back.** Tick the remember option in the
dialog. Without it the desktop issues no restore token, so the dialog is shown
again every time the daemon starts or rebuilds its session. Plasma 6.1 to 6.6
has no remember option: its portal cannot issue a token, so the dialog appears
on each connection, and the log says so.

**"permission denied in the portal dialog".** The dialog was refused. The
daemon will not ask again until you untick and tick **Let this machine control
the Windows machine** in the widget's settings.

**"cannot tell which edge leads to …" or "edge is shared with another
output".** The daemon could not work out which screen edge faces Windows from
the layout Mouse Without Borders shares, or the edge it picked is shared by two
monitors. Set `control_edge` (`left`, `right`, `top` or `bottom`) in
`config.toml`.

**"input capture portal not available".** The desktop has no InputCapture
portal: it needs Plasma 6.1 or newer on Wayland. Windows can still drive this
machine. If it shows up after controlling Windows was working, the portal has
stopped; the daemon keeps trying (every 30 seconds at the slowest) and clears the message once
the portal is back.

**"the input capture session ended".** The portal or the compositor went away
under the daemon. It hands the pointer back and keeps trying to open a new
session; the message clears once it has.

**The pointer will not come back from Windows / the log mentions
NextMachine.** Turn off **Move mouse relatively** in Mouse Without Borders on
Windows. In that mode Windows asks this machine to switch instead of switching
itself, which the daemon does not support; it logs this once per connection.

**A window stays stuck to the pointer after crossing mid-drag.** KWin 6.7.x can
start the capture while a mouse button is held; this is a compositor issue,
fixed in later KWin. The daemon never replays that press on Windows, and
releases any button Windows saw pressed when the pointer comes back, but the
drag on this side is KWin's to end. Click once to drop it, or update KWin.

## Known limitations

- **A dead link can still read as "connected."** `RecvPacket` sets no read
  deadline, so if the peer vanishes without closing the socket while nothing is
  being sent, the state can remain `connected` with no traffic flowing.
  Disconnect and reconnect from the widget to recover. Sends do time out: a
  packet that cannot be written within 2 seconds closes the connection, so
  while this machine drives Windows a vanished peer hands the pointer back at
  once and the daemon starts reconnecting.
- **Wayland only** in practice; developed and used on Plasma 6 / Wayland.

## Security

MWB's wire protocol encrypts payloads with AES-CBC using a fixed (all-zero) IV
and a key derived from the shared security key. A fixed IV means identical
plaintext blocks encrypt to identical ciphertext blocks, which leaks structure
to a network observer. This is inherent to the upstream MWB protocol, not
something this client can fix without breaking interoperability with PowerToys
on Windows. **Treat this transport as suitable for a trusted LAN only** — never
expose it to the open internet or an untrusted network.

The security key itself is handled carefully: it is never written to
`config.toml`, never logged, and never read back into the UI. The settings
field shows a placeholder when a key is stored, never the value.

## Credits

- **[bketelsen/mwb](https://github.com/bketelsen/mwb)** — the MWB protocol
  implementation and uinput injection this daemon is derived from. Without it
  this project would not exist.
- **[PowerToys Mouse Without Borders](https://github.com/microsoft/PowerToys)** —
  the Windows side, and the protocol this speaks.

This project was 100% co-authored with **Claude Opus 5**.

## License

MIT — see [LICENSE](LICENSE). Retains the upstream copyright for derived code.
