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

    // Keep the icon in the tray when connected or broken; let it collapse into
    // the overflow when there is nothing to say.
    Plasmoid.status: {
        if (!daemon.running || daemon.state === "disconnected") {
            return PlasmaCore.Types.PassiveStatus;
        }
        if (daemon.state === "error") {
            return PlasmaCore.Types.NeedsAttentionStatus;
        }
        return PlasmaCore.Types.ActiveStatus;
    }

    toolTipMainText: i18n("Mouse Without Borders")
    toolTipSubText: {
        if (!daemon.running) {
            return i18n("Service not running");
        }
        switch (daemon.state) {
        case "connected":
            return daemon.hasFocus
                ? i18n("Receiving input from %1", daemon.remoteName)
                : i18n("Connected to %1", daemon.remoteName);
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
