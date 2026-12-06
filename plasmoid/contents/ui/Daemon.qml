// plasmoid/contents/ui/Daemon.qml
//
// The applet's entire D-Bus surface. Nothing else in this package imports
// org.kde.plasma.workspace.dbus, because that module carries no API stability
// guarantee: if it changes, this is the only file that changes with it.
import QtQuick
import org.kde.plasma.workspace.dbus as DBus

Item {
    id: root

    readonly property string serviceName: "io.github.mamounalghaslan.PlasmaMwb"
    readonly property string objectPath: "/io/github/mamounalghaslan/PlasmaMwb"
    readonly property string interfaceName: "io.github.mamounalghaslan.PlasmaMwb1"

    // revision advances on every PropertiesChanged. Derived properties read it
    // so their bindings re-run, rather than relying on the property map to
    // notify per key.
    property int revision: 0

    readonly property bool running: watcher.registered

    readonly property string state: {
        revision;
        if (!running) {
            return "unavailable";
        }
        return _read("State", "disconnected");
    }

    readonly property string host: { revision; return _read("Host", ""); }
    readonly property string machineName: { revision; return _read("MachineName", ""); }
    readonly property string remoteName: { revision; return _read("RemoteName", ""); }
    // Where input goes: "local", "remote-here" (Windows drives this machine) or
    // "here-remote" (this machine drives Windows). A daemon older than
    // Direction publishes only the boolean HasFocus, which meant exactly
    // "remote-here", so fall back to it rather than showing "local" while input
    // is in fact crossing over.
    readonly property string direction: {
        revision;
        const d = _read("Direction", "");
        if (d === "local" || d === "remote-here" || d === "here-remote") {
            return d;
        }
        return _read("HasFocus", false) === true ? "remote-here" : "local";
    }
    // True while the peer drives this machine. Kept for callers that only care
    // about that one state.
    readonly property bool hasFocus: direction === "remote-here"
    // Mirrors control_windows in the daemon's config: whether this machine may
    // take its mouse and keyboard over to the Windows machine.
    readonly property bool controlWindows: { revision; return _read("ControlWindows", false) === true; }
    // Mirrors windows_screen: the Windows desktop's size as WIDTHxHEIGHT, all
    // its monitors together. Empty means the daemon assumes 16:9.
    readonly property string windowsScreen: { revision; return _read("WindowsScreen", ""); }
    // `real`, not `int`: D-Bus signature 'x' is a 64-bit integer, and during the
    // initial bulk property refresh the value arrives as a Plasma::DBus::INT64
    // that QML cannot assign to an int -- it logs "Unable to assign
    // Plasma::DBus::INT64 to int" and falls back to the default. A `real` is a
    // double, exact for integers well past any Unix timestamp, and Number()
    // coerces the wrapper. Measured: 8 warnings before this change, 0 after.
    readonly property real connectedSince: { revision; return Number(_read("ConnectedSince", 0)); }
    readonly property string lastError: { revision; return _read("LastError", ""); }
    readonly property bool configured: { revision; return _read("Configured", false) === true; }

    // Keep-awake: the daemon's three settings, what Plasma's own automatic
    // lock is set to, and the live status. The minute counts are D-Bus 'u'
    // and may arrive wrapped like INT64 above, so Number() coerces them; an
    // `int` property holds any value in range (1-60, or 0 for "never locks").
    readonly property bool keepAwake: { revision; return _read("KeepAwake", false) === true; }
    readonly property bool keepAwakeMatchLock: { revision; return _read("KeepAwakeMatchLock", false) === true; }
    readonly property int keepAwakeMinutes: { revision; return Number(_read("KeepAwakeMinutes", 0)); }
    // 0 means Plasma's automatic screen lock is off.
    readonly property int localLockMinutes: { revision; return Number(_read("LocalLockMinutes", 0)); }
    readonly property bool keepingAwake: { revision; return _read("KeepingAwake", false) === true; }
    readonly property string keepAwakeError: { revision; return _read("KeepAwakeError", ""); }

    // The `running` guard belongs here, not on one property: DBus.Properties
    // keeps its last-read map when the name owner vanishes, so without it every
    // property below would go on reporting whatever the dead daemon last said.
    // The visible symptom was a tray icon showing "service offline" with the
    // "input is here" dot still lit. Every reader depends on `revision`, which
    // the watcher bumps on registration changes, so these bindings re-run.
    function _read(key, fallback) {
        if (!running || !props.properties) {
            return fallback;
        }
        const v = props.properties[key];
        return (v === undefined || v === null) ? fallback : v;
    }

    // The reject callback is handed the Plasma::DBusPendingReply itself, whose
    // `error` is a Plasma::DBusError with `name` and `message`. Measured, not
    // assumed: stringifying the argument directly yields
    // "Plasma::DBusPendingReply(0x55…)", which is worse than no message at all.
    //
    // A bare DBusError is accepted too, because this module carries no API
    // stability guarantee. Either way the rest of the applet only ever sees a
    // string: no D-Bus type escapes this file.
    function _errorText(err) {
        if (err === undefined || err === null) {
            return i18n("the service did not answer");
        }
        if (typeof err === "string") {
            return err;
        }
        const e = (err.error !== undefined && err.error !== null) ? err.error : err;
        if (e.message !== undefined && String(e.message).length > 0) {
            return String(e.message);
        }
        if (e.name !== undefined && String(e.name).length > 0) {
            return String(e.name);
        }
        return i18n("the service refused the request");
    }

    // onOk and onError are optional. Both are worth passing for anything the
    // daemon can refuse: a locked or missing wallet fails SetSecurityKey and
    // ClearSecurityKey, and every call fails with NameHasNoOwner while mwbd is
    // down. Dropping the reply reported "Security key removed." for a secret
    // that is still in the wallet.
    function _call(member, args, onOk, onError) {
        DBus.SessionBus.asyncCall({
            service: root.serviceName,
            path: root.objectPath,
            iface: root.interfaceName,
            member: member,
            arguments: args === undefined ? [] : args
        }, function() {
            if (onOk) {
                onOk();
            }
        }, function(err) {
            // A reply can land after the applet is torn down -- closing the
            // config dialog with a call in flight does exactly that. Reaching
            // through a destroyed root throws a TypeError that swallows the
            // caller's onError along with it.
            if (!root) {
                return;
            }
            const text = root._errorText(err);
            console.warn("plasma-mwb:", member, "failed:", text);
            if (onError) {
                onError(text);
            }
        });
    }

    function connect(onOk, onError) { _call("Connect", [], onOk, onError); }
    function disconnect(onOk, onError) { _call("Disconnect", [], onOk, onError); }
    function setConfig(host, name, onOk, onError) { _call("SetConfig", [host, name], onOk, onError); }
    function setControlWindows(on, onOk, onError) { _call("SetControlWindows", [on], onOk, onError); }
    function setWindowsScreen(size, onOk, onError) { _call("SetWindowsScreen", [size], onOk, onError); }
    // The third argument must be a D-Bus uint32: a plain JS number goes out as
    // a double, and the daemon rejects the call (signature 'bbu').
    function setKeepAwake(enabled, matchLock, minutes, onOk, onError) {
        _call("SetKeepAwake", [enabled, matchLock, new DBus.uint32(minutes)], onOk, onError);
    }
    function setSecurityKey(key, onOk, onError) { _call("SetSecurityKey", [key], onOk, onError); }
    function clearSecurityKey(onOk, onError) { _call("ClearSecurityKey", [], onOk, onError); }

    DBus.DBusServiceWatcher {
        id: watcher
        busType: DBus.BusType.Session
        watchedService: root.serviceName
        onRegisteredChanged: {
            // A daemon that just appeared has properties we have never read.
            if (registered) {
                props.updateAll();
            }
            root.revision++;
        }
    }

    DBus.Properties {
        id: props
        busType: DBus.BusType.Session
        service: root.serviceName
        path: root.objectPath
        iface: root.interfaceName

        onPropertiesChanged: root.revision++
        onRefreshed: root.revision++
    }
}
