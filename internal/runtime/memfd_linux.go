package runtime

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

// memfdCreateNR is the memfd_create syscall number. It is not exported by every
// Go release's syscall package.
func memfdCreateNR() uintptr {
	switch runtime.GOARCH {
	case "arm":
		return 385
	case "386":
		return 356
	case "amd64":
		return 319
	case "arm64":
		return 279
	default:
		return 279
	}
}

// Memfd creates an anonymous memory file. TECHO5 mounts the add-on's scratch folder
// (TECHO5_ADDON_TMP) with noexec, so Soloist cannot be executed from there. A memfd
// is not on that mount, so the loader can run the program through /proc/self/fd/<n>.
func Memfd(name string) (*os.File, error) {
	namep, err := syscall.BytePtrFromString(name)
	if err != nil {
		return nil, err
	}
	fd, _, errno := syscall.Syscall(memfdCreateNR(), uintptr(unsafe.Pointer(namep)), 0, 0)
	if errno != 0 {
		return nil, fmt.Errorf("memfd_create: %w", errno)
	}
	return os.NewFile(fd, "memfd:"+name), nil
}
