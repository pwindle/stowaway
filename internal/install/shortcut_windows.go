package install

import (
	"fmt"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	coCreateInstance = windows.NewLazySystemDLL("ole32.dll").NewProc("CoCreateInstance")

	clsidShellLink  = windows.GUID{Data1: 0x00021401, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidShellLink    = windows.GUID{Data1: 0x000214F9, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidPersistFile  = windows.GUID{Data1: 0x0000010B, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	errShortcutFail = "making a shortcut: error %#x"
)

// comObject is any COM interface: a pointer to a table of functions.
type comObject struct{ table *[32]uintptr }

func (o *comObject) call(method int, args ...uintptr) error {
	r, _, _ := syscall.SyscallN(o.table[method], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	if int32(r) < 0 {
		return fmt.Errorf(errShortcutFail, uint32(r))
	}
	return nil
}

// makeShortcut writes a .lnk file that runs target with args.
func makeShortcut(path, target, args, description string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	switch err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err {
	case nil, syscall.Errno(1): // S_FALSE: it was already
		defer windows.CoUninitialize()
	default:
		return err
	}
	// The numbers are places in the tables of IUnknown, IShellLinkW and IPersistFile.
	const (
		queryInterface, release                        = 0, 2
		setDescription, setWorkDir, setArgs, setTarget = 7, 9, 11, 20
		save                                           = 6
	)
	var link, file *comObject
	const inProcess = 1
	if r, _, _ := coCreateInstance.Call(uintptr(unsafe.Pointer(&clsidShellLink)), 0, inProcess, uintptr(unsafe.Pointer(&iidShellLink)), uintptr(unsafe.Pointer(&link))); int32(r) < 0 {
		return fmt.Errorf(errShortcutFail, uint32(r))
	}
	defer link.call(release)
	for _, s := range []struct {
		method int
		text   string
	}{{setTarget, target}, {setArgs, args}, {setDescription, description}, {setWorkDir, filepath.Dir(target)}} {
		p, err := windows.UTF16PtrFromString(s.text)
		if err != nil {
			return err
		}
		if err := link.call(s.method, uintptr(unsafe.Pointer(p))); err != nil {
			return err
		}
	}
	if err := link.call(queryInterface, uintptr(unsafe.Pointer(&iidPersistFile)), uintptr(unsafe.Pointer(&file))); err != nil {
		return err
	}
	defer file.call(release)
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return file.call(save, uintptr(unsafe.Pointer(p)), 1)
}
