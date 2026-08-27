// plasmoid/contents/ui/main.qml
import QtQuick
import QtQuick.Layouts
import org.kde.plasma.plasmoid
import org.kde.plasma.components as PlasmaComponents
import org.kde.kirigami as Kirigami

PlasmoidItem {
    id: root

    readonly property Daemon daemon: Daemon {}

    Plasmoid.icon: "input-mouse"

    toolTipMainText: i18n("Mouse Without Borders")
    toolTipSubText: daemon.running ? daemon.state : i18n("Service not running")

    fullRepresentation: ColumnLayout {
        Layout.preferredWidth: Kirigami.Units.gridUnit * 18
        Layout.preferredHeight: Kirigami.Units.gridUnit * 10

        PlasmaComponents.Label { text: "running: " + root.daemon.running }
        PlasmaComponents.Label { text: "state: " + root.daemon.state }
        PlasmaComponents.Label { text: "host: " + root.daemon.host }
        PlasmaComponents.Label { text: "machineName: " + root.daemon.machineName }
        PlasmaComponents.Label { text: "remoteName: " + root.daemon.remoteName }
        PlasmaComponents.Label { text: "hasFocus: " + root.daemon.hasFocus }
        PlasmaComponents.Label { text: "connectedSince: " + root.daemon.connectedSince }
        PlasmaComponents.Label { text: "lastError: " + root.daemon.lastError }
        PlasmaComponents.Label { text: "configured: " + root.daemon.configured }
    }

    // Verification probe. Nobody can read a window from a shell, so the same
    // values the labels show are also logged. Steps 3-5 grep for these lines.
    // Task 3 deletes this file wholesale, probe included.
    Connections {
        target: root.daemon
        function onRevisionChanged() {
            console.log("mwb-probe",
                "running=" + root.daemon.running,
                "state=" + root.daemon.state,
                "host=" + root.daemon.host,
                "remote=" + root.daemon.remoteName,
                "focus=" + root.daemon.hasFocus,
                "since=" + root.daemon.connectedSince,
                "configured=" + root.daemon.configured,
                "err=" + root.daemon.lastError)
        }
    }
}
