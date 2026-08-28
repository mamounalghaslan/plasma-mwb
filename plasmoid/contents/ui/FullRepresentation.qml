// plasmoid/contents/ui/FullRepresentation.qml
pragma ComponentBehavior: Bound

import QtQuick
import QtQuick.Layouts
// Required for the `Plasmoid` attached property. It is NOT ambient in every
// file of the applet -- without this import `Plasmoid` is an undefined name,
// and the Configure button's onClicked died with
// "ReferenceError: Plasmoid is not defined" where only the QML log saw it.
import org.kde.plasma.plasmoid
import org.kde.plasma.components as PlasmaComponents
import org.kde.plasma.extras as PlasmaExtras
import org.kde.kirigami as Kirigami

ColumnLayout {
    id: full

    // Bound in main.qml; `root` is not in scope in a separate file.
    required property Daemon daemon

    Layout.preferredWidth: Kirigami.Units.gridUnit * 20
    Layout.preferredHeight: Kirigami.Units.gridUnit * 12
    spacing: Kirigami.Units.smallSpacing

    // Uptime is derived from a Unix timestamp, so it needs a tick to stay
    // current while the popup is open. The timer stops when it is not.
    property int now: Math.floor(Date.now() / 1000)
    Timer {
        interval: 1000
        running: full.visible && full.daemon.state === "connected"
        repeat: true
        onTriggered: full.now = Math.floor(Date.now() / 1000)
    }

    function formatUptime(seconds) {
        if (seconds < 0) {
            return "";
        }
        const h = Math.floor(seconds / 3600);
        const m = Math.floor((seconds % 3600) / 60);
        const s = seconds % 60;
        if (h > 0) {
            return i18n("%1h %2m", h, m);
        }
        if (m > 0) {
            return i18n("%1m %2s", m, s);
        }
        return i18n("%1s", s);
    }

    // ---- Service missing: say so, offer a hint, offer nothing else. ----
    PlasmaExtras.PlaceholderMessage {
        Layout.fillWidth: true
        Layout.fillHeight: true
        visible: !full.daemon.running
        iconName: "state-offline"
        text: i18n("The Mouse Without Borders service is not running")
        explanation: i18n("Start it with: systemctl --user start plasma-mwb")
    }

    // ---- Service present ----
    Kirigami.FormLayout {
        Layout.fillWidth: true
        visible: full.daemon.running

        PlasmaComponents.Label {
            Kirigami.FormData.label: i18n("Status:")
            text: {
                switch (full.daemon.state) {
                case "connected":    return i18n("Connected");
                case "connecting":   return i18n("Connecting…");
                case "error":        return i18n("Error");
                default:             return i18n("Disconnected");
                }
            }
        }

        PlasmaComponents.Label {
            Kirigami.FormData.label: i18n("Host:")
            text: full.daemon.host.length > 0 ? full.daemon.host : i18n("Not configured")
        }

        PlasmaComponents.Label {
            Kirigami.FormData.label: i18n("Remote machine:")
            visible: full.daemon.remoteName.length > 0
            text: full.daemon.remoteName
        }

        PlasmaComponents.Label {
            Kirigami.FormData.label: i18n("This machine:")
            visible: full.daemon.machineName.length > 0
            text: full.daemon.machineName
        }

        PlasmaComponents.Label {
            Kirigami.FormData.label: i18n("Connected for:")
            visible: full.daemon.state === "connected" && full.daemon.connectedSince > 0
            text: full.formatUptime(full.now - full.daemon.connectedSince)
        }

        RowLayout {
            Kirigami.FormData.label: i18n("Input:")
            visible: full.daemon.state === "connected"
            spacing: Kirigami.Units.smallSpacing

            Rectangle {
                width: Math.round(Kirigami.Units.iconSizes.small / 2)
                height: width
                radius: width / 2
                color: full.daemon.hasFocus
                    ? Kirigami.Theme.positiveTextColor
                    : Kirigami.Theme.disabledTextColor
            }

            PlasmaComponents.Label {
                text: full.daemon.hasFocus
                    ? i18n("On this machine")
                    : i18n("On the remote machine")
            }
        }
    }

    PlasmaComponents.Label {
        Layout.fillWidth: true
        visible: full.daemon.running && full.daemon.lastError.length > 0
        wrapMode: Text.WordWrap
        color: Kirigami.Theme.negativeTextColor
        text: full.daemon.lastError
    }

    Item {
        Layout.fillHeight: true
        visible: full.daemon.running
    }

    RowLayout {
        Layout.fillWidth: true
        visible: full.daemon.running

        Item { Layout.fillWidth: true }

        PlasmaComponents.Button {
            enabled: full.daemon.configured
            icon.name: full.daemon.state === "disconnected"
                ? "network-connect"
                : "network-disconnect"
            text: full.daemon.state === "disconnected"
                ? i18n("Connect")
                : i18n("Disconnect")
            onClicked: {
                if (full.daemon.state === "disconnected") {
                    full.daemon.connect();
                } else {
                    full.daemon.disconnect();
                }
            }
        }
    }

    PlasmaComponents.Label {
        Layout.fillWidth: true
        visible: full.daemon.running && !full.daemon.configured
        wrapMode: Text.WordWrap
        font: Kirigami.Theme.smallFont
        text: i18n("Set a host and security key in this widget's settings to connect.")
    }

    RowLayout {
        Layout.fillWidth: true
        Item { Layout.fillWidth: true }
        PlasmaComponents.Button {
            icon.name: "configure"
            text: i18n("Configure…")
            onClicked: Plasmoid.internalAction("configure").trigger()
        }
    }
}
