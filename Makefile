# techo5-addon-soloist build system
GO ?= go
CC_ARMHF ?= arm-linux-gnueabihf-gcc
STRIP_ARMHF ?= arm-linux-gnueabihf-strip

.PHONY: all build shim runtime upx test clean

all: build shim runtime

build:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 $(GO) build -trimpath -ldflags="-s -w" -o dist/techo5-soloist-arm ./cmd/techo5-soloist

shim:
	cd shim && $(CC_ARMHF) -O2 -Wall -Wextra -fPIC -o libpulse.so.0 libpulse.c -shared -Wl,-soname,libpulse.so.0 -ldl -lpthread
	$(STRIP_ARMHF) --strip-unneeded shim/libpulse.so.0

runtime: shim

# Optional: compress the program with UPX (it unpacks itself in RAM when started).
upx: build
	cp dist/techo5-soloist-arm dist/techo5-soloist-arm.full
	upx -9 -q dist/techo5-soloist-arm
	./scripts/build-runtime.sh dist/glibc-armhf.tar.gz

test:
	$(GO) vet ./...
	$(GO) test -v ./...

clean:
	rm -rf dist shim/libpulse.so.0
