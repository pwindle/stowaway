package app

import (
	"context"
	"errors"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32          = windows.NewLazySystemDLL("user32.dll")
	createWindowEx  = user32.NewProc("CreateWindowExW")
	destroyWindow   = user32.NewProc("DestroyWindow")
	loadIcon        = user32.NewProc("LoadIconW")
	peekMessage     = user32.NewProc("PeekMessageW")
	dispatchMessage = user32.NewProc("DispatchMessageW")
	shellNotifyIcon = windows.NewLazySystemDLL("shell32.dll").NewProc("Shell_NotifyIconW")
)

// notifyIconData is NOTIFYICONDATAW.
type notifyIconData struct {
	size            uint32
	window          uintptr
	id              uint32
	flags           uint32
	callbackMessage uint32
	icon            uintptr
	tip             [128]uint16
	state           uint32
	stateMask       uint32
	info            [256]uint16
	version         uint32
	infoTitle       [64]uint16
	infoFlags       uint32
	guid            windows.GUID
	balloonIcon     uintptr
}

// fill copies s, cut to fit, with a terminating zero.
func fill(dst []uint16, s string) {
	u, err := windows.UTF16FromString(s)
	if err != nil {
		return
	}
	if len(u) > len(dst) {
		u = u[:len(dst)]
		u[len(u)-2], u[len(u)-1] = 0x2026, 0 // an ellipsis
	}
	copy(dst, u)
}

// desktopNotify shows a notification through an icon that is in the tray only
// for as long as that takes.
func desktopNotify(ctx context.Context, title, text string) error {
	runtime.LockOSThread() // a window belongs to a thread
	defer runtime.UnlockOSThread()
	class, _ := windows.UTF16PtrFromString("Static")
	const messageOnly = ^uintptr(2) // HWND_MESSAGE
	window, _, err := createWindowEx.Call(0, uintptr(unsafe.Pointer(class)), 0, 0, 0, 0, 0, 0, messageOnly, 0, 0, 0)
	if window == 0 {
		return err
	}
	defer destroyWindow.Call(window)
	icon, _, _ := loadIcon.Call(0, 32515) // IDI_WARNING
	const (
		add, remove             = 0, 2
		hasIcon, hasTip, hasMsg = 2, 4, 16
		warning                 = 2
	)
	d := notifyIconData{window: window, id: 1, flags: hasIcon | hasTip | hasMsg, icon: icon, infoFlags: warning}
	d.size = uint32(unsafe.Sizeof(d))
	fill(d.tip[:], "Stowaway")
	fill(d.infoTitle[:], title)
	fill(d.info[:], text)
	if ok, _, _ := shellNotifyIcon.Call(add, uintptr(unsafe.Pointer(&d))); ok == 0 {
		return errors.New("Windows did not show the notification")
	}
	defer shellNotifyIcon.Call(remove, uintptr(unsafe.Pointer(&d)))
	// The notification goes away with its icon.
	var msg [64]byte // MSG is 48 bytes
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end) && ctx.Err() == nil; time.Sleep(50 * time.Millisecond) {
		for {
			if got, _, _ := peekMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, 1); got == 0 {
				break
			}
			dispatchMessage.Call(uintptr(unsafe.Pointer(&msg)))
		}
	}
	return nil
}
