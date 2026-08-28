// plasmoid/contents/ui/ConfigGeneral.qml
import QtQuick
import QtQuick.Controls as QQC2
import QtQuick.Layouts
import org.kde.kirigami as Kirigami
import org.kde.kcmutils as KCM

KCM.SimpleKCM {
    id: page

    // The config dialog instantiates this page on its own, outside the
    // PlasmoidItem's object tree: it gets the `Plasmoid` attached property (the
    // Applet) but no route to main.qml's `daemon`. No stock Plasma 6 applet
    // uses `plasmoid.rootItem` — checked against every plasmoid installed here.
    //
    // So the page owns its own facade. Daemon.qml is stateless over D-Bus, so a
    // second instance is just a second property watcher, and the "all D-Bus in
    // one file" constraint still holds: this file imports no D-Bus module.
    Daemon { id: daemon }

    // Drives the Apply button. Nothing is stored locally, so there are no
    // cfg_<name> properties for Plasma's own Apply to act on.
    readonly property bool dirty: hostField.text !== daemon.host
        || nameField.text !== daemon.machineName
        || keyField.text.length > 0

    // No anchors: SimpleKCM is a Kirigami.ScrollablePage and manages its
    // single content child's geometry. Stock config pages do the same.
    Kirigami.FormLayout {

        QQC2.TextField {
            id: hostField
            Kirigami.FormData.label: i18n("Windows host:")
            placeholderText: i18n("Hostname or IP address")
            text: daemon.host
        }

        QQC2.TextField {
            id: nameField
            Kirigami.FormData.label: i18n("This machine's name:")
            placeholderText: i18n("Name shown in Mouse Without Borders")
            // MWB truncates machine names on the wire; stopping the user here
            // is clearer than silently shortening it later.
            maximumLength: 15
            text: daemon.machineName
        }

        QQC2.TextField {
            id: keyField
            Kirigami.FormData.label: i18n("Security key:")
            echoMode: TextInput.Password
            placeholderText: daemon.configured
                ? i18n("Stored — type to replace")
                : i18n("From Mouse Without Borders on Windows")
            text: ""
        }

        QQC2.Label {
            Layout.maximumWidth: Kirigami.Units.gridUnit * 20
            wrapMode: Text.WordWrap
            font: Kirigami.Theme.smallFont
            text: i18n("The key is stored in KWallet and never written to disk in plain text.")
        }

        Item { Kirigami.FormData.isSection: true }

        RowLayout {
            QQC2.Button {
                text: i18n("Apply")
                enabled: page.dirty
                icon.name: "dialog-ok-apply"
                onClicked: page.apply()
            }

            QQC2.Button {
                text: i18n("Forget key")
                enabled: daemon.configured
                icon.name: "edit-delete"
                onClicked: {
                    daemon.clearSecurityKey();
                    keyField.text = "";
                    feedback.text = i18n("Security key removed.");
                }
            }
        }

        QQC2.Label {
            id: feedback
            Layout.maximumWidth: Kirigami.Units.gridUnit * 20
            wrapMode: Text.WordWrap
            visible: text.length > 0
            text: ""
        }
    }

    function apply() {
        // The daemon rejects an empty host, but Daemon.qml sends over
        // asyncCall with no reply handler, so that rejection never comes back
        // and the page would cheerfully report success for a change that did
        // not happen. Catch it here, where the user can still see it.
        if (hostField.text.trim().length === 0) {
            feedback.text = i18n("Enter the address of the Windows machine.");
            return;
        }
        if (hostField.text !== daemon.host || nameField.text !== daemon.machineName) {
            daemon.setConfig(hostField.text, nameField.text);
        }
        // Only when the user typed something. An untouched field must not
        // round-trip the stored secret.
        if (keyField.text.length > 0) {
            daemon.setSecurityKey(keyField.text);
            keyField.text = "";
        }
        feedback.text = i18n("Settings sent to the service.");
    }
}
