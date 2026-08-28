// plasmoid/contents/config/config.qml
import QtQuick
import org.kde.plasma.configuration

ConfigModel {
    ConfigCategory {
        name: i18n("General")
        icon: "input-mouse"
        source: "ConfigGeneral.qml"
    }
}
