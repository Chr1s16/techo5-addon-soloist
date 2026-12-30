CC ?= arm-linux-gnueabihf-gcc
CFLAGS ?= -O2 -Wall -Wextra -fPIC
LDFLAGS ?= -shared -Wl,-soname,libpulse.so.0 -ldl -lpthread

all: libpulse.so.0

libpulse.so.0: libpulse.c pa_abi.h
	$(CC) $(CFLAGS) -o $@ libpulse.c $(LDFLAGS)
	arm-linux-gnueabihf-strip --strip-unneeded $@

clean:
	rm -f libpulse.so.0

.PHONY: all clean
