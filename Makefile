VERSION ?= 0.1.0
BINARY  := bin/hipe
PREFIX  ?= /usr/local
PKG     := ./cmd/hipe
LDFLAGS := -s -w -X github.com/arpnghosh/hipe/internal/app.Version=$(VERSION)

.PHONY: all build test race bench vet clean install \
        install-systemd install-openrc install-runit install-sysvinit install-s6

all: build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY) $(PKG)

vet:
	go vet ./...

test:
	go test -v ./...

race:
	go test -v -race ./...

bench:
	go test -bench=. -benchmem ./...

clean:
	rm -rf bin/

install: build
	install -Dm755 $(BINARY) $(DESTDIR)$(PREFIX)/bin/hipe
	install -Dm644 init/config/hipe.conf $(DESTDIR)/etc/hipe/hipe.conf
	install -Dm644 init/udev/99-hipe.rules $(DESTDIR)/etc/udev/rules.d/99-hipe.rules

install-systemd: install
	install -Dm644 init/systemd/hipe.service $(DESTDIR)/etc/systemd/system/hipe.service

install-openrc: install
	install -Dm755 init/openrc/hipe $(DESTDIR)/etc/init.d/hipe

install-runit: install
	install -Dm755 init/runit/run $(DESTDIR)/etc/sv/hipe/run
	install -Dm755 init/runit/finish $(DESTDIR)/etc/sv/hipe/finish

install-sysvinit: install
	install -Dm755 init/sysvinit/hipe $(DESTDIR)/etc/init.d/hipe

install-s6: install
	install -Dm755 init/s6/run $(DESTDIR)/etc/s6/sv/hipe/run
	install -Dm644 init/s6/type $(DESTDIR)/etc/s6/sv/hipe/type
