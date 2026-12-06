# make install: build, sign, install and restart the worker.
#
# Signing matters on macOS: the worker asks once for access to protected
# folders (Documents, Desktop) and to control apps (Mail). macOS remembers
# the answer for a signed app across rebuilds, but treats every unsigned
# build as a new app and asks again. Create a code-signing certificate once
# (Keychain Access > Certificate Assistant > Create a Certificate: name
# "MachineFriends Local", Self-Signed Root, Code Signing) and every
# `make install` is signed with it (an untrusted self-signed certificate is
# fine: macOS only needs to recognise the same one each time). Without one
# it installs unsigned.

BIN  ?= $(HOME)/.local/bin/machinefriends
SIGN ?= MachineFriends Local
ID   := com.machinefriends.machinefriends

.PHONY: build install sign test

build:
	go build -o machinefriends .

install:
	mkdir -p $(dir $(BIN))
	go build -o $(BIN).new .
	@if security find-identity -p codesigning | grep -q '"$(SIGN)"'; then \
		codesign --force --sign "$(SIGN)" --identifier $(ID) $(BIN).new && echo "signed with $(SIGN)"; \
	else \
		echo "not signed: no code-signing certificate called \"$(SIGN)\" (see the Makefile); macOS may ask for permissions again"; \
	fi
	mv $(BIN).new $(BIN)
	@if [ -f $(HOME)/Library/LaunchAgents/com.machinefriends.worker.plist ]; then $(BIN) worker restart; \
	else echo "start the worker with: $(BIN) worker install"; fi

test:
	go test -race ./...
