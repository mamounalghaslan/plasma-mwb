BINARY := mwbd
PREFIX ?= $(HOME)/.local
APPLET := local.mwb

.PHONY: build test install install-daemon install-applet uninstall clean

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

clean:
	rm -f $(BINARY)
