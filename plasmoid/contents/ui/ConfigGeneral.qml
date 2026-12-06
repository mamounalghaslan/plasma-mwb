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

    // A click on the reverse-control box replaces its `checked` binding, so
    // this is what keeps it following the daemon afterwards: after a restart,
    // or a change made from elsewhere.
    Connections {
        target: daemon
        function onControlWindowsChanged() {
            controlBox.checked = daemon.controlWindows;
        }
        // Same reasoning for the keep-awake controls: a click breaks the
        // binding, and these put them back on the daemon's values.
        function onKeepAwakeChanged() {
            keepBox.checked = daemon.keepAwake;
        }
        function onKeepAwakeMatchLockChanged() {
            matchBox.checked = daemon.keepAwakeMatchLock;
        }
        function onKeepAwakeMinutesChanged() {
            page.minutes = daemon.keepAwakeMinutes;
        }
    }

    // The user's own idle-minutes choice, as the daemon holds it. Kept apart
    // from what the spin box shows: with "match this machine's screen lock"
    // ticked the box shows Plasma's lock timeout, but the user's value is still
    // what gets sent, so unticking it brings their number back.
    property int minutes: daemon.keepAwakeMinutes

    // Whether the lock timeout, not the user's number, is what takes effect.
    readonly property bool matchLocked: matchBox.checked && daemon.localLockMinutes > 0
    readonly property bool keepAwakeAvailable: daemon.running && daemon.host.length > 0

    // The two hooks Plasma's config dialog looks for on the current page, both
    // read out of AppletConfiguration.qml:
    //
    //   saveConfig()   — called by the footer Apply *and* by OK. A page that
    //                    only defines apply() is never called at all, so OK
    //                    closed the dialog having sent nothing.
    //   unsavedChanges — one of the three terms in the footer Apply button's
    //                    enabled state. Nothing here is stored in the applet's
    //                    own config (main.xml is deliberately empty), so there
    //                    are no cfg_* properties for the other two terms to
    //                    notice, and without this the footer Apply stayed grey
    //                    and the "discard unsaved changes?" prompt never fired.
    property bool unsavedChanges: configChanged || screenChanged || keyField.text.length > 0

    readonly property bool screenChanged: screenField.text.trim() !== daemon.windowsScreen

    // An empty name field means "leave the name alone", which is exactly what
    // the daemon does with an empty name in SetConfig. Counting it as a change
    // would leave the page permanently dirty — footer Apply stuck on, a discard
    // prompt on every close — for a change that can never be applied.
    readonly property bool configChanged: hostField.text !== daemon.host
        || (nameField.text.length > 0 && nameField.text !== daemon.machineName)

    // Validated here rather than left to the daemon, because OK triggers Apply
    // and then closes the dialog unconditionally — anything refused at this
    // point can no longer be explained on screen. So the complaint is live: it
    // appears as soon as the user empties the field, before they reach OK.
    readonly property string validationError: {
        if (hostField.text.trim().length === 0) {
            return i18n("Enter the address of the Windows machine.");
        }
        const screen = screenField.text.trim();
        if (screen.length > 0 && !/^[0-9]+ *[xX×] *[0-9]+$/.test(screen)) {
            return i18n("Enter the Windows screen size as width x height, like 2560x1440.");
        }
        return "";
    }

    // Suppresses the validation message until the user has actually touched the
    // form, so opening the settings on a fresh install is not greeted in red.
    property bool touched: false

    // Result of the last operation, set from the D-Bus reply — never before it.
    property string status: ""
    property bool statusIsError: false

    readonly property bool showValidation: touched && validationError.length > 0

    // No anchors: SimpleKCM is a Kirigami.ScrollablePage and manages its
    // single content child's geometry. Stock config pages do the same.
    Kirigami.FormLayout {

        QQC2.TextField {
            id: hostField
            Kirigami.FormData.label: i18n("Windows address:")
            placeholderText: i18n("Hostname or IP address")
            text: daemon.host
            // textEdited, not textChanged: this must not fire when the daemon
            // publishes its own host into the field.
            onTextEdited: page.touched = true
        }

        QQC2.TextField {
            id: nameField
            Kirigami.FormData.label: i18n("This machine's name:")
            placeholderText: i18n("Name shown in Mouse Without Borders")
            // MWB truncates machine names on the wire; stopping the user here
            // is clearer than silently shortening it later.
            maximumLength: 15
            text: daemon.machineName
            onTextEdited: page.touched = true
        }

        QQC2.TextField {
            id: keyField
            Kirigami.FormData.label: i18n("Security key:")
            echoMode: TextInput.Password
            placeholderText: daemon.configured
                ? i18n("Stored — type to replace")
                : i18n("From Mouse Without Borders on Windows")
            text: ""
            onTextEdited: page.touched = true
        }

        QQC2.Label {
            Layout.maximumWidth: Kirigami.Units.gridUnit * 20
            wrapMode: Text.WordWrap
            font: Kirigami.Theme.smallFont
            text: i18n("The key is stored in KWallet and never written to disk in plain text.")
        }

        Item { Kirigami.FormData.isSection: true }

        // Applied the moment it is toggled, not with Apply/OK: it is a switch,
        // not a field, and the daemon opens or closes the capture session as
        // soon as it hears. Nothing is stored in the applet; the box follows
        // the daemon's property.
        QQC2.CheckBox {
            id: controlBox
            Kirigami.FormData.label: i18n("Reverse control:")
            text: i18n("Let this machine control the Windows machine")
            // Setting control_windows with no config to put it in is refused.
            enabled: daemon.running && daemon.host.length > 0
            checked: daemon.controlWindows
            onToggled: {
                // The user's click replaces the binding above, so the box
                // would stop following the daemon. Re-bound below.
                daemon.setControlWindows(checked, function() {
                    if (!page) { return; } // see _sendKey
                    page.report("", false);
                }, function(err) {
                    if (!page) { return; }
                    controlBox.checked = Qt.binding(function() { return daemon.controlWindows; });
                    page.report(i18n("Could not change reverse control: %1", err), true);
                });
            }
        }

        QQC2.Label {
            Layout.maximumWidth: Kirigami.Units.gridUnit * 20
            wrapMode: Text.WordWrap
            font: Kirigami.Theme.smallFont
            text: i18n("When the pointer crosses the shared screen edge, this machine's mouse and keyboard drive Windows. Plasma asks for permission the first time; tick the remember option in that dialog so it is not asked again. Press Meta+Shift+Escape to take the pointer back at any time.")
        }

        Item { Kirigami.FormData.isSection: true }

        // Applied the moment it is toggled, like the reverse-control box above
        // and for the same reasons: it is a switch, nothing is stored in the
        // applet, and the controls follow the daemon's properties. Every change
        // sends all three values together, because SetKeepAwake takes them as
        // one setting.
        QQC2.CheckBox {
            id: keepBox
            Kirigami.FormData.label: i18n("Keep awake:")
            text: i18n("Keep the Windows machine awake while I'm using this machine")
            // The daemon refuses the setting with no host to put it in.
            enabled: page.keepAwakeAvailable
            checked: daemon.keepAwake
            onToggled: page.sendKeepAwake(keepBox.checked, matchBox.checked, page.minutes)
        }

        // Shown whether or not the box is ticked on this page: it is the
        // daemon's own account of why keeping awake is not working.
        QQC2.Label {
            Layout.maximumWidth: Kirigami.Units.gridUnit * 20
            wrapMode: Text.WordWrap
            visible: daemon.keepAwake && daemon.keepAwakeError.length > 0
            color: Kirigami.Theme.negativeTextColor
            text: daemon.keepAwakeError
        }

        RowLayout {
            enabled: page.keepAwakeAvailable && keepBox.checked
            spacing: Kirigami.Units.smallSpacing

            QQC2.Label {
                text: i18n("Stop after this machine is idle for")
            }

            QQC2.SpinBox {
                id: minutesBox
                from: 1
                to: page.matchLocked ? Math.max(60, daemon.localLockMinutes) : 60
                editable: true
                // The lock timeout is not the user's to change here.
                enabled: !page.matchLocked
                value: page.matchLocked ? daemon.localLockMinutes : page.minutes
                onValueModified: {
                    page.minutes = value;
                    // Editing replaced the binding; the box must keep
                    // following the lock setting when Match is toggled.
                    minutesBox.value = Qt.binding(function() {
                        return page.matchLocked ? daemon.localLockMinutes : page.minutes;
                    });
                    page.sendKeepAwake(keepBox.checked, matchBox.checked, page.minutes);
                }
            }

            QQC2.Label {
                text: i18n("min")
            }

            QQC2.Label {
                visible: page.matchLocked
                font: Kirigami.Theme.smallFont
                text: i18n("(from this machine's lock settings)")
            }
        }

        QQC2.CheckBox {
            id: matchBox
            text: i18n("Match this machine's screen lock")
            enabled: page.keepAwakeAvailable && keepBox.checked
            checked: daemon.keepAwakeMatchLock
            onToggled: page.sendKeepAwake(keepBox.checked, matchBox.checked, page.minutes)
        }

        QQC2.Label {
            Layout.maximumWidth: Kirigami.Units.gridUnit * 20
            wrapMode: Text.WordWrap
            font: Kirigami.Theme.smallFont
            visible: matchBox.checked && daemon.localLockMinutes === 0
            text: i18n("This machine never locks by itself; using %1 min.", page.minutes)
        }

        QQC2.Label {
            Layout.maximumWidth: Kirigami.Units.gridUnit * 20
            wrapMode: Text.WordWrap
            font: Kirigami.Theme.smallFont
            text: i18n("Sends the same keep-awake signal Mouse Without Borders uses between Windows machines. Windows still locks once you have been away for this long, or as soon as this machine locks.")
        }

        // Applied with Apply/OK like the other fields. The daemon cannot
        // learn it: Mouse Without Borders never says how big the Windows
        // desktop is, and a wrong shape moves the pointer faster one way.
        QQC2.TextField {
            id: screenField
            Kirigami.FormData.label: i18n("Windows screen size:")
            placeholderText: i18n("16:9 if empty, e.g. 2560x1440")
            enabled: daemon.running && daemon.host.length > 0
            text: daemon.windowsScreen
            onTextEdited: page.touched = true
        }

        QQC2.Label {
            Layout.maximumWidth: Kirigami.Units.gridUnit * 20
            wrapMode: Text.WordWrap
            font: Kirigami.Theme.smallFont
            text: i18n("Width x height of the whole Windows desktop. With two monitors side by side, add their widths and take the taller height: 2560x1440 and 1920x1200 make 4480x1440. Set it if the pointer moves faster across Windows than up and down.")
        }

        Item { Kirigami.FormData.isSection: true }

        RowLayout {
            QQC2.Button {
                text: i18n("Apply")
                // Deliberately not also gated on validationError: a disabled
                // button explains nothing, and clicking this one is how the
                // user finds out what is wrong.
                enabled: page.unsavedChanges
                icon.name: "dialog-ok-apply"
                onClicked: page.saveConfig()
            }

            QQC2.Button {
                text: i18n("Forget key")
                enabled: daemon.configured
                icon.name: "edit-delete"
                onClicked: {
                    page.touched = true;
                    daemon.clearSecurityKey(function() {
                        if (!page) { return; } // see _sendKey
                        keyField.text = "";
                        page.report(i18n("Security key removed."), false);
                    }, function(err) {
                        if (!page) { return; }
                        // The old code said "Security key removed." here
                        // unconditionally. Against a locked wallet that is a
                        // false assurance about a secret that is still stored.
                        page.report(i18n("Could not remove the security key: %1", err), true);
                    });
                }
            }
        }

        QQC2.Label {
            id: feedback
            Layout.maximumWidth: Kirigami.Units.gridUnit * 20
            wrapMode: Text.WordWrap
            visible: text.length > 0
            color: (page.showValidation || page.statusIsError)
                ? Kirigami.Theme.negativeTextColor
                : Kirigami.Theme.textColor
            // A live complaint about the form outranks the result of whatever
            // was last sent.
            text: page.showValidation ? page.validationError : page.status
        }
    }

    // One call for the whole keep-awake setting. On a refusal the controls are
    // put back on the daemon's values, which is what it still holds.
    function sendKeepAwake(enabled, matchLock, minutes) {
        daemon.setKeepAwake(enabled, matchLock, Math.min(60, Math.max(1, minutes)), function() {
            if (!page) { return; } // see _sendKey
            page.report("", false);
        }, function(err) {
            if (!page) { return; }
            keepBox.checked = Qt.binding(function() { return daemon.keepAwake; });
            matchBox.checked = Qt.binding(function() { return daemon.keepAwakeMatchLock; });
            page.minutes = Qt.binding(function() { return daemon.keepAwakeMinutes; });
            page.report(i18n("Could not change keep-awake: %1", err), true);
        });
    }

    function report(text, isError) {
        page.status = text;
        page.statusIsError = isError;
    }

    // saveConfig is the name Plasma calls; apply() is kept because the in-page
    // button and any muscle memory from the previous version use it.
    function apply() {
        page.saveConfig();
    }

    function saveConfig() {
        page.touched = true;
        if (!page.unsavedChanges) {
            return; // OK on an untouched page: nothing to send, nothing to claim
        }
        // Order matters: when the service dies its properties are dropped, so
        // the host field blanks and validationError becomes "enter an address".
        // Reporting that would blame the user for the daemon being down.
        if (!daemon.running) {
            // Otherwise every call below fails with a raw NameHasNoOwner.
            page.report(i18n("The service is not running. Start it with: systemctl --user start plasma-mwb"), true);
            return;
        }
        if (page.validationError.length > 0) {
            page.report(page.validationError, true);
            return;
        }

        const key = keyField.text;
        const onlyScreen = !page.configChanged && key.length === 0;
        if (page.screenChanged) {
            daemon.setWindowsScreen(screenField.text.trim(), function() {
                if (!page) { return; } // see _sendKey
                if (onlyScreen) {
                    page.report(i18n("Settings saved."), false);
                }
            }, function(err) {
                if (!page) { return; }
                page.report(i18n("Could not set the Windows screen size: %1", err), true);
            });
            if (onlyScreen) {
                return;
            }
        }
        if (page.configChanged) {
            daemon.setConfig(hostField.text, nameField.text, function() {
                if (!page) { return; } // see _sendKey
                page._sendKey(key);
            }, function(err) {
                if (!page) { return; }
                page.report(i18n("Could not save the settings: %1", err), true);
            });
            return;
        }
        page._sendKey(key);
    }

    // Chained after SetConfig rather than sent alongside it: the daemon refuses
    // a key while it has no host, so on a first-time setup the two calls have
    // to land in this order. Only ever called with a key the user just typed —
    // an untouched field must not round-trip the stored secret.
    function _sendKey(key) {
        if (key.length === 0) {
            page.report(i18n("Settings saved."), false);
            return;
        }
        daemon.setSecurityKey(key, function() {
            // OK applies and then closes the dialog, so a reply can arrive
            // after this page has been destroyed. A destroyed QObject reads as
            // falsy from QML, which is the only way to notice.
            if (!page) { return; }
            keyField.text = "";
            page.report(i18n("Settings saved."), false);
        }, function(err) {
            if (!page) { return; }
            // The field keeps its contents so the user can retry after
            // unlocking the wallet.
            page.report(i18n("Could not store the security key: %1", err), true);
        });
    }
}
