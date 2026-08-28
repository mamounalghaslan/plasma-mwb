# plasma-mwb

Mouse Without Borders client for Plasma.

Share your Windows keyboard and mouse with a KDE Plasma / Wayland machine, using
only [PowerToys Mouse Without Borders](https://learn.microsoft.com/en-us/windows/powertoys/mouse-without-borders)
on the Windows side — no extra software to install there.

## Status

The `mwbd` daemon and the `local.mwb` Plasma applet are both implemented. The
daemon speaks the MWB wire protocol, injects input via `uinput`, and publishes
state and controls on the session bus. The applet lives in the system tray and
drives the daemon over D-Bus: connection status, connect/disconnect, an
"input is here" indicator, and configuration (host and security key).

## Architecture

Two pieces, because a Plasma applet cannot open raw sockets or write to
`/dev/uinput` — and shouldn't, since it runs inside `plasmashell`:

| Piece | What it is | Role |
|---|---|---|
| `mwbd` | Go daemon, systemd **user** service | Speaks the MWB wire protocol, injects input via `uinput`, publishes state on D-Bus |
| `local.mwb` | QML plasmoid, system tray | Status icon, connect/disconnect, "input is here" indicator, configuration |

They talk over D-Bus on `io.github.mamounalghaslan.PlasmaMwb`.

`mwbd` is derived from [bketelsen/mwb](https://github.com/bketelsen/mwb) (MIT),
which implements the MWB protocol and uinput injection. This project adds the
D-Bus control surface and the Plasma integration.

## Requirements

- KDE Plasma 6
- `uinput` kernel module, with access to `/dev/uinput`
- Go 1.25+ (to build `mwbd`)
- A Windows machine running PowerToys Mouse Without Borders

## Install

1. `make install` builds `mwbd`, installs it to `~/.local/bin/mwbd`, installs
   the systemd user unit to `~/.config/systemd/user/plasma-mwb.service`, and
   installs (or upgrades) the `local.mwb` Plasma applet. Run it again any
   time to pick up changes — it's idempotent. `make uninstall` reverses all
   three.
2. Start the daemon: `systemctl --user enable --now plasma-mwb.service`.
3. Add the widget: open the system tray's own configuration ("Configure
   System Tray..." → "Entries" or the tray's overflow arrow), and enable
   "Mouse Without Borders" so its icon appears in the tray.
4. Open the widget's settings and set the remote host and the shared
   security key there. The key is stored in KWallet, never in
   `config.toml` — `config.toml` only ever holds non-secret settings such as
   `host`, `name`, and `port`.

For development, `MWB_SECURITY_KEY` in the daemon's environment overrides the
wallet-stored key. If you use `~/.config/plasma-mwb/env` to set it for the
systemd unit (`systemd` user services don't inherit your shell environment),
that file must be `chmod 600` since it holds the key in plaintext.

## Configuration

1. Create `~/.config/plasma-mwb/config.toml` with `host` and `name`.
   `port` is optional and is the MWB **base** port (default `15100`); the
   daemon connects on `port + 1`, so the default dials `15101`. Set the base
   port here, not the message port. Never put the security key in this file
   — see Install above for where it lives.
2. `make install && systemctl --user enable --now plasma-mwb.service`, then
   set the host and security key from the applet's settings.

## Security

MWB's wire protocol encrypts payloads with AES-CBC using a fixed
(all-zero) IV and a key derived from the shared security key. A fixed IV
means identical plaintext blocks encrypt to identical ciphertext blocks,
which leaks structure to a network observer. This is an inherent property
of the upstream MWB protocol, not something this client can fix
unilaterally without breaking interoperability with PowerToys MWB on
Windows. Treat this transport as appropriate for a trusted LAN only —
never expose it to the open internet or an untrusted network.

## License

MIT — see [LICENSE](LICENSE). Retains the upstream copyright for derived code.
