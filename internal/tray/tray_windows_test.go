package tray

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestPickImage(t *testing.T) {
	b, err := icons.ReadFile("icons/ok.ico")
	if err != nil {
		t.Fatal(err)
	}
	sizes := map[int]int{}
	for _, want := range []int{1, 16, 17, 20, 32, 33, 48, 64, 200} {
		sizes[want] = len(pickImage(b, want))
		if sizes[want] == 0 {
			t.Errorf("no image of size %d", want)
		}
	}
	if sizes[1] != sizes[16] || sizes[17] != sizes[20] || sizes[33] != len(pickImage(b, 40)) || sizes[200] != sizes[64] || sizes[16] == sizes[64] {
		t.Error(sizes)
	}
	for n := range 60 {
		pickImage(b[:n], 16) // damaged files must not panic
	}
	for look := range Paused + 1 {
		if icon, err := loadIcon(iconFiles[look], 16); err != nil {
			t.Error(err)
		} else {
			destroyIcon.Call(icon)
		}
	}
}

// ownWindow finds the window of this process, never that of a Stowaway that
// happens to run on the same computer.
func ownWindow() uintptr {
	find, owner := user32.NewProc("FindWindowExW"), user32.NewProc("GetWindowThreadProcessId")
	class := uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("StowawayTray")))
	for w, _, _ := find.Call(0, 0, class, 0); w != 0; w, _, _ = find.Call(0, w, class, 0) {
		var pid uint32
		owner.Call(w, uintptr(unsafe.Pointer(&pid)))
		if pid == windows.GetCurrentProcessId() {
			return w
		}
	}
	return 0
}

// It shows a real icon for a moment, where there is a taskbar.
func TestRun(t *testing.T) {
	if os.Getenv("STOWAWAY_TRAY") == "off" {
		t.Skip("not wanted here")
	}
	for range 2 { // also a second time in the same process
		ctx, cancel := context.WithCancel(context.Background())
		states := make(chan State, 2)
		clicked := make(chan struct{}, 1)
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, Options{States: states, Menu: func() []Item {
				return []Item{{Text: "Open", Main: true, Do: func() { clicked <- struct{}{} }}, {}, {Text: "Nothing"}}
			}})
		}()
		var window uintptr
		for end := time.Now().Add(10 * time.Second); window == 0 && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			window = ownWindow()
		}
		if window == 0 {
			t.Fatal("no window")
		}
		states <- State{Problem, strings.Repeat("long ", 100)}
		postMessage.Call(window, msgIcon, 0, ninSelect)
		select {
		case <-clicked:
		case <-time.After(10 * time.Second):
			t.Error("a click did nothing")
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("it does not end")
		}
	}

}
