# plasma-mwb

Mouse Without Borders client for Plasma.

Share your Windows keyboard and mouse with a KDE Plasma / Wayland machine, using
only [PowerToys Mouse Without Borders](https://learn.microsoft.com/en-us/windows/powertoys/mouse-without-borders)
on the Windows side — no extra software to install there.

## Status

Early design. Nothing is implemented yet.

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

## Configuration

1. Create `~/.config/plasma-mwb/config.toml` with `host` and `name`.
2. Create `~/.config/plasma-mwb/env` containing `MWB_SECURITY_KEY=<key>`,
   then `chmod 600 ~/.config/plasma-mwb/env` — systemd user services don't
   inherit your shell environment, so the key has to come from this file.
3. `make install && systemctl --user enable --now plasma-mwb`

## License

MIT — see [LICENSE](LICENSE). Retains the upstream copyright for derived code.
