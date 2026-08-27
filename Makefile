BINARY := mwbd
PREFIX ?= $(HOME)/.local

.PHONY: build test install clean

build:
	go build -o $(BINARY) ./cmd/mwbd

test:
	go test ./...

install: build
	install -Dm755 $(BINARY) $(PREFIX)/bin/$(BINARY)
	install -Dm644 packaging/plasma-mwb.service \
		$(HOME)/.config/systemd/user/plasma-mwb.service
	systemctl --user daemon-reload

clean:
	rm -f $(BINARY)
