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
    readonly property bool hasFocus: { revision; return _read("HasFocus", false) === true; }
    // `real`, not `int`: D-Bus signature 'x' is a 64-bit integer, and during the
    // initial bulk property refresh the value arrives as a Plasma::DBus::INT64
    // that QML cannot assign to an int -- it logs "Unable to assign
    // Plasma::DBus::INT64 to int" and falls back to the default. A `real` is a
    // double, exact for integers well past any Unix timestamp, and Number()
    // coerces the wrapper. Measured: 8 warnings before this change, 0 after.
    readonly property real connectedSince: { revision; return Number(_read("ConnectedSince", 0)); }
    readonly property string lastError: { revision; return _read("LastError", ""); }
    readonly property bool configured: { revision; return _read("Configured", false) === true; }

    function _read(key, fallback) {
        if (!props.properties) {
            return fallback;
        }
        const v = props.properties[key];
        return (v === undefined || v === null) ? fallback : v;
    }

    function _call(member, args) {
        DBus.SessionBus.asyncCall({
            service: root.serviceName,
            path: root.objectPath,
            iface: root.interfaceName,
            member: member,
            arguments: args === undefined ? [] : args
        });
    }

    function connect() { _call("Connect"); }
    function disconnect() { _call("Disconnect"); }
    function setConfig(host, name) { _call("SetConfig", [host, name]); }
    function setSecurityKey(key) { _call("SetSecurityKey", [key]); }
    function clearSecurityKey() { _call("ClearSecurityKey"); }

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
