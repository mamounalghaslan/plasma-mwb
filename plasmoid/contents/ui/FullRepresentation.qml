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
    Layout.preferredHeight: Kirigami.Units.gridUnit * 16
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

    // The same names main.qml uses for the tray icon, so the popup and the
    // panel never disagree about what state we are in. Verified against Breeze
    // on 2026-08-27 -- do not substitute symbolic variants, they are not in
    // the theme.
    readonly property string statusIcon: {
        switch (daemon.state) {
        case "connected":   return "input-mouse";
        case "connecting":  return "network-connect";
        case "error":       return "state-error";
        default:            return "network-disconnect";
        }
    }

    readonly property string statusText: {
        switch (daemon.state) {
        case "connected":   return i18n("Connected");
        case "connecting":  return i18n("Connecting…");
        case "error":       return i18n("Not connected");
        default:            return i18n("Disconnected");
        }
    }

    // The detail belongs under the heading, not in a row of its own: "who and
    // for how long" is one thought, and splitting it across two form rows was
    // what left the popup looking like a table with nothing in it.
    readonly property string statusSubtitle: {
        switch (daemon.state) {
        case "connected":
            if (daemon.remoteName.length > 0 && daemon.connectedSince > 0) {
                return i18n("%1 · %2", daemon.remoteName,
                            formatUptime(now - daemon.connectedSince));
            }
            return daemon.remoteName.length > 0 ? daemon.remoteName : daemon.host;
        case "connecting":
            return i18n("Reaching %1…", daemon.host);
        default:
            return daemon.host.length > 0 ? daemon.host : i18n("No host configured");
        }
    }

    // Either machine can be the one whose mouse and keyboard are driving, so
    // the popup names both and draws an arrow from the driver to the driven.
    // A one-word state ("Here" / "Windows") left the user to work out who
    // controls whom. Names fall back to plain words before the first Hi.
    readonly property string localLabel: daemon.machineName.length > 0
        ? daemon.machineName : i18n("This PC")
    readonly property string remoteLabel: daemon.remoteName.length > 0
        ? daemon.remoteName : i18n("Windows")
    readonly property bool hereDrives: daemon.direction === "here-remote"
    readonly property bool remoteDrives: daemon.direction === "remote-here"

    readonly property string drivingSentence: {
        if (hereDrives) {
            return i18n("You're controlling %1 from this machine", remoteLabel);
        }
        if (remoteDrives) {
            return i18n("%1 is controlling this machine", remoteLabel);
        }
        return i18n("Each machine uses its own mouse and keyboard");
    }

    // Colours come from the theme, never hex: the highlight colour when this
    // machine drives, positive (green) when Windows drives. The same pair the
    // tray icon's corner dot uses.
    readonly property color drivingColor: hereDrives
        ? Kirigami.Theme.highlightColor
        : Kirigami.Theme.positiveTextColor

    // A short action for the failures the user can do something about. These
    // match the messages mwbd publishes for reverse control exactly, or by a
    // prefix only that message has (the strings are constants in
    // cmd/mwbd/capture.go, and a test there checks they appear here).
    // Anything else gets no hint rather than a wrong one: an unrelated error
    // that merely contains "permission denied" must not send the user to the
    // portal dialog.
    function errorHint(err) {
        if (err === "capture: permission denied in the portal dialog") {
            return i18n("Allow input capture in the portal dialog, or turn the option off");
        }
        if (err.startsWith("capture: cannot tell which edge leads to ")
                || err.startsWith("capture: place the barrier: edge is shared with another output")) {
            return i18n("Set control_edge in config.toml");
        }
        if (err === "capture: input capture portal not available (Plasma 6.1+ on Wayland)") {
            return i18n("Requires Plasma 6.1 or newer on Wayland");
        }
        return "";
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
    RowLayout {
        Layout.fillWidth: true
        Layout.topMargin: Kirigami.Units.smallSpacing
        visible: full.daemon.running
        spacing: Kirigami.Units.largeSpacing

        Kirigami.Icon {
            source: full.statusIcon
            Layout.preferredWidth: Kirigami.Units.iconSizes.large
            Layout.preferredHeight: Kirigami.Units.iconSizes.large
            Layout.alignment: Qt.AlignVCenter
        }

        ColumnLayout {
            Layout.fillWidth: true
            spacing: 0

            Kirigami.Heading {
                Layout.fillWidth: true
                level: 3
                elide: Text.ElideRight
                text: full.statusText
            }

            PlasmaComponents.Label {
                Layout.fillWidth: true
                elide: Text.ElideRight
                opacity: 0.7
                font: Kirigami.Theme.smallFont
                visible: text.length > 0
                text: full.statusSubtitle
            }
        }
    }

    // Who is driving whom. When input is crossing over, this is the single
    // fact the popup exists to report, so it gets its own row rather than a
    // dot in the header's corner.
    ColumnLayout {
        Layout.fillWidth: true
        Layout.topMargin: Kirigami.Units.largeSpacing
        visible: full.daemon.running && full.daemon.state === "connected"
        spacing: Kirigami.Units.smallSpacing

        RowLayout {
            Layout.fillWidth: true
            spacing: Kirigami.Units.largeSpacing

            // Equal preferred widths keep the arrow centred however long
            // either name is; a long name elides instead of pushing it.
            PlasmaComponents.Label {
                Layout.fillWidth: true
                Layout.preferredWidth: 1
                horizontalAlignment: Text.AlignRight
                elide: Text.ElideRight
                font.bold: full.hereDrives
                color: full.hereDrives ? full.drivingColor : Kirigami.Theme.textColor
                text: full.localLabel
            }

            Kirigami.Icon {
                visible: full.hereDrives || full.remoteDrives
                source: full.hereDrives ? "go-next" : "go-previous"
                color: full.drivingColor
                Layout.preferredWidth: Kirigami.Units.iconSizes.smallMedium
                Layout.preferredHeight: Kirigami.Units.iconSizes.smallMedium
                Layout.alignment: Qt.AlignVCenter
            }

            // Neither machine drives the other: a plain divider, no arrow.
            Kirigami.Separator {
                visible: !full.hereDrives && !full.remoteDrives
                Layout.preferredWidth: Kirigami.Units.iconSizes.smallMedium
                Layout.alignment: Qt.AlignVCenter
            }

            PlasmaComponents.Label {
                Layout.fillWidth: true
                Layout.preferredWidth: 1
                horizontalAlignment: Text.AlignLeft
                elide: Text.ElideRight
                font.bold: full.remoteDrives
                color: full.remoteDrives ? full.drivingColor : Kirigami.Theme.textColor
                text: full.remoteLabel
            }
        }

        PlasmaComponents.Label {
            Layout.fillWidth: true
            horizontalAlignment: Text.AlignHCenter
            wrapMode: Text.WordWrap
            opacity: 0.7
            font: Kirigami.Theme.smallFont
            text: full.drivingSentence
        }
    }

    // Only while the daemon is actually sending keep-awake signals.
    PlasmaComponents.Label {
        Layout.fillWidth: true
        horizontalAlignment: Text.AlignHCenter
        wrapMode: Text.WordWrap
        visible: full.daemon.running && full.daemon.keepingAwake
        opacity: 0.7
        font: Kirigami.Theme.smallFont
        text: i18n("Keeping %1 awake", full.remoteLabel)
    }

    // A styled banner rather than red body text: an error is a different kind
    // of thing from a label, and it should not read as one.
    Kirigami.InlineMessage {
        Layout.fillWidth: true
        visible: full.daemon.running && full.daemon.lastError.length > 0
        type: Kirigami.MessageType.Error
        text: {
            const hint = full.errorHint(full.daemon.lastError);
            return hint.length > 0
                ? full.daemon.lastError + "\n" + hint
                : full.daemon.lastError;
        }
    }

    // Shown whatever the connection state: a failure here is why the Windows
    // machine may lock, and it is not one of lastError's reverse-control kind.
    Kirigami.InlineMessage {
        Layout.fillWidth: true
        visible: full.daemon.running && full.daemon.keepAwake
            && full.daemon.keepAwakeError.length > 0
        type: Kirigami.MessageType.Warning
        text: full.daemon.keepAwakeError
    }

    Kirigami.InlineMessage {
        Layout.fillWidth: true
        visible: full.daemon.running && !full.daemon.configured
            && full.daemon.lastError.length === 0
        type: Kirigami.MessageType.Information
        text: i18n("Set a host and security key to connect.")
    }

    Kirigami.FormLayout {
        Layout.fillWidth: true
        Layout.topMargin: Kirigami.Units.smallSpacing
        visible: full.daemon.running

        PlasmaComponents.Label {
            Kirigami.FormData.label: i18n("Windows address:")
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
    }

    Item { Layout.fillHeight: true }

    // One footer, one row. The hint used to sit *after* the button row and
    // beside the next one, which is why the buttons looked stacked and the
    // text looked stranded.
    Kirigami.Separator {
        Layout.fillWidth: true
        visible: full.daemon.running
    }

    RowLayout {
        Layout.fillWidth: true
        visible: full.daemon.running
        spacing: Kirigami.Units.smallSpacing

        PlasmaComponents.Button {
            icon.name: "configure"
            text: i18n("Configure…")
            flat: true
            onClicked: Plasmoid.internalAction("configure").trigger()
        }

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

    // The service-down case gets its own footer: the placeholder above already
    // says what to do, but Configure must stay reachable to fix a bad host.
    RowLayout {
        Layout.fillWidth: true
        visible: !full.daemon.running
        Item { Layout.fillWidth: true }
        PlasmaComponents.Button {
            icon.name: "configure"
            text: i18n("Configure…")
            onClicked: Plasmoid.internalAction("configure").trigger()
        }
    }
}
