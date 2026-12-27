package tray

import (
	"context"
	"embed"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

//go:embed icons/ok.ico icons/busy.ico icons/problem.ico icons/paused.ico
var icons embed.FS

var iconFiles = map[Look]string{OK: "ok", Busy: "busy", Problem: "problem", Paused: "paused"}

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	registerClassEx        = user32.NewProc("RegisterClassExW")
	unregisterClass        = user32.NewProc("UnregisterClassW")
	createWindowEx         = user32.NewProc("CreateWindowExW")
	destroyWindow          = user32.NewProc("DestroyWindow")
	defWindowProc          = user32.NewProc("DefWindowProcW")
	getMessage             = user32.NewProc("GetMessageW")
	translateMessage       = user32.NewProc("TranslateMessage")
	dispatchMessage        = user32.NewProc("DispatchMessageW")
	postMessage            = user32.NewProc("PostMessageW")
	postQuitMessage        = user32.NewProc("PostQuitMessage")
	registerWindowMessage  = user32.NewProc("RegisterWindowMessageW")
	createPopupMenu        = user32.NewProc("CreatePopupMenu")
	appendMenu             = user32.NewProc("AppendMenuW")
	setMenuDefaultItem     = user32.NewProc("SetMenuDefaultItem")
	trackPopupMenu         = user32.NewProc("TrackPopupMenu")
	destroyMenu            = user32.NewProc("DestroyMenu")
	getCursorPos           = user32.NewProc("GetCursorPos")
	setForegroundWindow    = user32.NewProc("SetForegroundWindow")
	getSystemMetrics       = user32.NewProc("GetSystemMetrics")
	createIconFromResource = user32.NewProc("CreateIconFromResourceEx")
	destroyIcon            = user32.NewProc("DestroyIcon")
	messageBox             = user32.NewProc("MessageBoxW")
	setWindowsHookEx       = user32.NewProc("SetWindowsHookExW")
	unhookWindowsHookEx    = user32.NewProc("UnhookWindowsHookEx")
	callNextHookEx         = user32.NewProc("CallNextHookEx")
	setDlgItemText         = user32.NewProc("SetDlgItemTextW")
	shellNotifyIcon        = shell32.NewProc("Shell_NotifyIconW")
	getModuleHandle        = kernel32.NewProc("GetModuleHandleW")
)

const (
	wmDestroy     = 0x0002
	wmClose       = 0x0010
	wmNull        = 0x0000
	wmContextMenu = 0x007B
	wmApp         = 0x8000
	msgIcon       = wmApp + 1 // something happened to the icon
	msgState      = wmApp + 2 // there is a new state to show
	ninSelect     = 0x0400    // clicked
	ninKeySelect  = 0x0401    // chosen with the keyboard

	nimAdd, nimModify, nimDelete, nimSetVersion = 0, 1, 2, 4
	nifMessage, nifIcon, nifTip, nifShowTip     = 0x1, 0x2, 0x4, 0x80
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

// wndClassEx is WNDCLASSEXW.
type wndClassEx struct {
	size, style                        uint32
	proc                               uintptr
	classExtra, windowExtra            int32
	instance, icon, cursor, background uintptr
	menuName, className                *uint16
	smallIcon                          uintptr
}

type point struct{ x, y int32 }

type message struct {
	window         uintptr
	id             uint32
	wParam, lParam uintptr
	time           uint32
	at             point
	private        uint32
}

type trayIcon struct {
	o       Options
	window  uintptr
	icons   map[Look]uintptr
	created uint32 // Explorer started again and forgot the icon

	mu    sync.Mutex
	state State
}

// The window procedure cannot be given anything, and callbacks are never freed,
// so there is one of each.
var (
	running  sync.Mutex
	current  *trayIcon
	callback = sync.OnceValue(func() uintptr {
		return windows.NewCallback(func(window, id, wParam, lParam uintptr) uintptr {
			return current.handle(window, uint32(id), wParam, lParam)
		})
	})
)

func run(ctx context.Context, o Options) error {
	if !running.TryLock() {
		return errors.New("there is an icon already")
	}
	defer running.Unlock()
	runtime.LockOSThread() // a window belongs to a thread
	defer runtime.UnlockOSThread()

	t := &trayIcon{o: o, icons: map[Look]uintptr{}, state: State{Tip: "Stowaway"}}
	size, _, _ := getSystemMetrics.Call(49) // SM_CXSMICON
	for look, name := range iconFiles {
		icon, err := loadIcon(name, int(size))
		if err != nil {
			return err
		}
		defer destroyIcon.Call(icon)
		t.icons[look] = icon
	}
	current = t
	name := windows.StringToUTF16Ptr("StowawayTray")
	instance, _, _ := getModuleHandle.Call(0)
	class := wndClassEx{proc: callback(), instance: instance, className: name}
	class.size = uint32(unsafe.Sizeof(class))
	if ok, _, err := registerClassEx.Call(uintptr(unsafe.Pointer(&class))); ok == 0 {
		return fmt.Errorf("the tray icon: %w", err)
	}
	defer unregisterClass.Call(uintptr(unsafe.Pointer(name)), instance)
	created, _, _ := registerWindowMessage.Call(uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("TaskbarCreated"))))
	t.created = uint32(created)
	// Never shown. Not a message-only window, because those do not hear of a
	// taskbar that was created again.
	window, _, err := createWindowEx.Call(0, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("Stowaway"))),
		0, 0, 0, 0, 0, 0, 0, instance, 0)
	if window == 0 {
		return fmt.Errorf("the tray icon: %w", err)
	}
	t.window = window
	t.show(nimAdd) // fails before the taskbar is there; then its message follows

	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		states := o.States
		for {
			select {
			case s, ok := <-states:
				if !ok {
					states = nil
					continue
				}
				t.mu.Lock()
				t.state = s
				t.mu.Unlock()
				postMessage.Call(window, msgState, 0, 0)
			case <-ctx.Done():
				postMessage.Call(window, wmClose, 0, 0)
				return
			case <-stopped:
				return
			}
		}
	}()
	var m message
	for {
		switch got, _, err := getMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0); int32(got) {
		case -1:
			return err
		case 0:
			return nil
		}
		translateMessage.Call(uintptr(unsafe.Pointer(&m)))
		dispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func (t *trayIcon) handle(window uintptr, id uint32, wParam, lParam uintptr) uintptr {
	switch id {
	case msgIcon:
		switch uint32(lParam) & 0xffff {
		case ninSelect, ninKeySelect:
			for _, i := range t.o.Menu() {
				if i.Main && i.Do != nil {
					go i.Do()
				}
			}
		case wmContextMenu:
			t.menu()
		}
		return 0
	case msgState:
		if !t.show(nimModify) {
			t.show(nimAdd)
		}
		return 0
	case wmClose:
		t.show(nimDelete)
		destroyWindow.Call(window)
		return 0
	case wmDestroy:
		postQuitMessage.Call(0)
		return 0
	case t.created:
		t.show(nimAdd)
		return 0
	}
	r, _, _ := defWindowProc.Call(window, uintptr(id), wParam, lParam)
	return r
}

func (t *trayIcon) show(how uintptr) bool {
	t.mu.Lock()
	s := t.state
	t.mu.Unlock()
	d := notifyIconData{window: t.window, id: 1, flags: nifMessage | nifIcon | nifTip | nifShowTip,
		callbackMessage: msgIcon, icon: t.icons[s.Look], version: 4}
	d.size = uint32(unsafe.Sizeof(d))
	tip := windows.StringToUTF16(s.Tip)
	if len(tip) > len(d.tip) {
		tip = append(tip[:len(d.tip)-2:len(d.tip)-2], 0x2026, 0) // an ellipsis
	}
	copy(d.tip[:], tip)
	ok, _, _ := shellNotifyIcon.Call(how, uintptr(unsafe.Pointer(&d)))
	if ok != 0 && how == nimAdd {
		shellNotifyIcon.Call(nimSetVersion, uintptr(unsafe.Pointer(&d)))
	}
	return ok != 0
}

func (t *trayIcon) menu() {
	menu, _, _ := createPopupMenu.Call()
	if menu == 0 {
		return
	}
	defer destroyMenu.Call(menu)
	items := t.o.Menu()
	for i, item := range items {
		const greyed, separator = 0x1, 0x800
		var flags uintptr
		switch {
		case item.Text == "":
			flags = separator
		case item.Do == nil:
			flags = greyed
		}
		appendMenu.Call(menu, flags, uintptr(i+1), uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(item.Text))))
		if item.Main {
			setMenuDefaultItem.Call(menu, uintptr(i+1), 0)
		}
	}
	var at point
	getCursorPos.Call(uintptr(unsafe.Pointer(&at)))
	// Both calls around it are needed for the menu to close when clicking
	// elsewhere; see the documentation of TrackPopupMenu.
	setForegroundWindow.Call(t.window)
	const rightButton, bottomAlign, returnChoice = 0x2, 0x20, 0x100
	n, _, _ := trackPopupMenu.Call(menu, rightButton|bottomAlign|returnChoice, uintptr(at.x), uintptr(at.y), 0, t.window, 0)
	postMessage.Call(t.window, wmNull, 0, 0)
	if i := int(int32(n)) - 1; i >= 0 && i < len(items) && items[i].Do != nil {
		go items[i].Do() // it may take long, or show a question
	}
}

// loadIcon makes an icon of the size closest to, but not below, the wanted one.
func loadIcon(name string, size int) (uintptr, error) {
	b, err := icons.ReadFile("icons/" + name + ".ico")
	if err != nil {
		return 0, err
	}
	data := pickImage(b, size)
	if data == nil {
		return 0, fmt.Errorf("the icon %s is damaged", name)
	}
	icon, _, err := createIconFromResource.Call(uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), 1, 0x30000, uintptr(size), uintptr(size), 0)
	if icon == 0 {
		return 0, fmt.Errorf("the icon %s: %w", name, err)
	}
	return icon, nil
}

// pickImage finds an image in the directory at the start of an .ico file.
func pickImage(b []byte, size int) []byte {
	if len(b) < 6 {
		return nil
	}
	best, bestSize := []byte(nil), 0
	for i := range int(binary.LittleEndian.Uint16(b[4:])) {
		at := 6 + 16*i
		if at+16 > len(b) {
			return nil
		}
		w := int(b[at])
		if w == 0 {
			w = 256
		}
		n, from := uint64(binary.LittleEndian.Uint32(b[at+8:])), uint64(binary.LittleEndian.Uint32(b[at+12:]))
		if n == 0 || from+n > uint64(len(b)) {
			return nil
		}
		if best == nil || bestSize < size && w > bestSize || w >= size && w < bestSize {
			best, bestSize = b[from:from+n], w
		}
	}
	return best
}

func box(title, text string, flags uintptr) uintptr {
	const foreground = 0x10000
	r, _, _ := messageBox.Call(0, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(text))),
		uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(title))), flags|foreground)
	return r
}

// Ask shows a question with two answers and reports whether it was yes. Closing
// it means no.
func Ask(title, text, yes, no string) bool {
	const okCancel, question = 0x1, 0x20
	// Windows has fixed words for the buttons, so they are changed right before
	// the message shows. The hook is for this thread only.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	thread := windows.GetCurrentThreadId()
	labels.Store(thread, [2]string{yes, no})
	defer labels.Delete(thread)
	const whCBT = 5
	if hook, _, _ := setWindowsHookEx.Call(whCBT, labelHook(), 0, uintptr(thread)); hook != 0 {
		defer unhookWindowsHookEx.Call(hook)
	}
	return box(title, text, okCancel|question) == idOK
}

const idOK, idCancel = 1, 2

// labels are the words for the buttons, by thread.
var labels sync.Map

// labelHook is made once, as Go never frees a callback.
var labelHook = sync.OnceValue(func() uintptr {
	return windows.NewCallback(func(code int32, w, l uintptr) uintptr {
		const activate = 5
		if code == activate {
			// Only the message has both buttons. Setting the same words twice does no harm.
			if v, ok := labels.Load(windows.GetCurrentThreadId()); ok {
				for i, id := range []uintptr{idOK, idCancel} {
					setDlgItemText.Call(w, id, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(v.([2]string)[i]))))
				}
			}
		}
		r, _, _ := callNextHookEx.Call(0, uintptr(code), w, l)
		return r
	})
})

// Tell shows a message.
func Tell(title, text string) { box(title, text, 0x40) }
