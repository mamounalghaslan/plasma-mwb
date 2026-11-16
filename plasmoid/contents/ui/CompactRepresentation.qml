// plasmoid/contents/ui/CompactRepresentation.qml
pragma ComponentBehavior: Bound

import QtQuick
import QtQuick.Layouts
import org.kde.plasma.plasmoid
import org.kde.kirigami as Kirigami

MouseArea {
    id: compact

    // Bound in main.qml. Neither can be reached implicitly from here.
    required property PlasmoidItem plasmoidItem
    required property Daemon daemon

    property bool wasExpanded: false

    Layout.minimumWidth: Kirigami.Units.iconSizes.small
    Layout.minimumHeight: Kirigami.Units.iconSizes.small

    hoverEnabled: true
    acceptedButtons: Qt.LeftButton
    // The tray collapses the popup on press, so the pre-press state is what
    // decides whether this click opens or closes it.
    onPressed: wasExpanded = compact.plasmoidItem.expanded
    onClicked: compact.plasmoidItem.expanded = !wasExpanded

    Kirigami.Icon {
        id: icon
        anchors.fill: parent
        source: Plasmoid.icon
        active: compact.containsMouse
    }

    // Focus indicator: input is not local. Green while Windows drives this
    // machine, the highlight colour while this machine drives Windows --
    // the same two colours as the popup's driving strip.
    Rectangle {
        visible: compact.daemon.direction !== "local"
        width: Math.round(parent.width / 4)
        height: width
        radius: width / 2
        color: compact.daemon.direction === "here-remote"
            ? Kirigami.Theme.highlightColor
            : Kirigami.Theme.positiveTextColor
        anchors {
            right: parent.right
            bottom: parent.bottom
        }
    }
}
