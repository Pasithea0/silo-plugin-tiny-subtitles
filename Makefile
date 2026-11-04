# Tiny Subtitles — a Silo plugin that generates subtitles on the machine that
# hosts Silo: an on-device speech recognizer, then Desert Ant Align for the
# word timings.
BINARY := plugin
GO ?= go
VERSION ?= $(shell git describe --tags --always 2>/dev/null | sed 's/^v//')
LDFLAGS := -s -w -X main.version=$(VERSION)
PLATFORMS := linux/amd64 linux/arm64

.PHONY: build test vet fmt fmt-check manifest package package-all clean

build:
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) .

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -w .

fmt-check:
	@unformatted=$$(gofmt -l .); if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi

# Prints the manifest the host reads at install time, including the checksum
# of the binary in this tree.
manifest: build
	./$(BINARY) manifest

package:
	VERSION=$(VERSION) scripts/package.sh linux/amd64

package-all:
	@for platform in $(PLATFORMS); do \
		VERSION=$(VERSION) scripts/package.sh $${platform%%/*} $${platform##*/} dist; \
	done

clean:
	rm -f $(BINARY)
	rm -rf dist
