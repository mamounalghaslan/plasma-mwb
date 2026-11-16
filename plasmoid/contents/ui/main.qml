// plasmoid/contents/ui/main.qml
import QtQuick
import org.kde.plasma.plasmoid
import org.kde.plasma.core as PlasmaCore

PlasmoidItem {
    id: root

    readonly property Daemon daemon: Daemon {}

    // Icon names verified against Breeze on 2026-08-27. Do not substitute
    // "dialog-error-symbolic" — it is not in the theme.
    readonly property string iconName: {
        if (!daemon.running) {
            return "state-offline";
        }
        switch (daemon.state) {
        case "connected":   return "input-mouse";
        case "connecting":  return "network-connect";
        case "error":       return "state-error";
        default:            return "network-disconnect";
        }
    }

    Plasmoid.icon: iconName

    // Never Passive. An earlier rule collapsed the icon into the tray's overflow
    // whenever the link was down, which buried the one control that matters in
    // that state -- you cannot click Connect on an icon you cannot see. It also
    // hid the applet in the ordinary steady state, since a daemon running under
    // the systemd unit sits in "disconnected" until the peer appears. Active
    // keeps it in the panel; a user who wants it hidden sets the tray entry to
    // Hidden, which is where that choice belongs.
    Plasmoid.status: daemon.state === "error"
        ? PlasmaCore.Types.NeedsAttentionStatus
        : PlasmaCore.Types.ActiveStatus

    toolTipMainText: i18n("Mouse Without Borders")
    toolTipSubText: {
        if (!daemon.running) {
            return i18n("Service not running");
        }
        switch (daemon.state) {
        case "connected":
            switch (daemon.direction) {
            case "remote-here":
                return i18n("Receiving input from %1", daemon.remoteName);
            case "here-remote":
                return i18n("Controlling %1", daemon.remoteName);
            default:
                return i18n("Connected to %1", daemon.remoteName);
            }
        case "connecting":
            return i18n("Connecting to %1…", daemon.host);
        case "error":
            return daemon.lastError;
        default:
            return i18n("Disconnected");
        }
    }

    // Sub-files cannot see this file's ids, so everything they need is bound
    // here explicitly.
    compactRepresentation: CompactRepresentation {
        plasmoidItem: root
        daemon: root.daemon
    }

    fullRepresentation: FullRepresentation {
        daemon: root.daemon
    }
}
