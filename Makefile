BINARY := mwbd
PREFIX ?= $(HOME)/.local
APPLET := local.mwb

.PHONY: build test install install-daemon install-applet uninstall clean

# The portal announces every input capture with its own "KDE Portal
# Integration" popup, whose text cannot be changed. mwbd posts a Mouse Without
# Borders notification instead, so the portal's popup is switched off: the
# same setting as unticking it under System Settings > Notifications >
# KDE Portal Integration > Input Capture Started. It applies to every app
# that uses input capture, and uninstall turns it back on.
PORTAL_NOTIFYRC := xdg-desktop-portal-kde.notifyrc
PORTAL_EVENT := Event/inputcapturestarted

build:
	go build -o $(BINARY) ./cmd/mwbd

test:
	go test ./...

install: install-daemon install-applet

install-daemon: build
	install -Dm755 $(BINARY) $(PREFIX)/bin/$(BINARY)
	install -Dm644 packaging/plasma-mwb.service \
		$(HOME)/.config/systemd/user/plasma-mwb.service
	systemctl --user daemon-reload
	kwriteconfig6 --file $(PORTAL_NOTIFYRC) --group $(PORTAL_EVENT) --key Action ""

# kpackagetool6 has no idempotent install, so upgrade first and fall back to a
# fresh install when the applet is not present yet.
install-applet:
	kpackagetool6 --type Plasma/Applet --upgrade plasmoid \
		|| kpackagetool6 --type Plasma/Applet --install plasmoid

uninstall:
	-systemctl --user disable --now plasma-mwb.service
	-kpackagetool6 --type Plasma/Applet --remove $(APPLET)
	rm -f $(PREFIX)/bin/$(BINARY)
	rm -f $(HOME)/.config/systemd/user/plasma-mwb.service
	systemctl --user daemon-reload
	-kwriteconfig6 --file $(PORTAL_NOTIFYRC) --group $(PORTAL_EVENT) --key Action --delete

clean:
	rm -f $(BINARY)
