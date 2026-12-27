package window

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/wailsapp/go-webview2/pkg/edge"
	"github.com/wailsapp/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"stowaway/internal/tray"
)

var (
	user32 = windows.NewLazySystemDLL("user32.dll")
	gdi32  = windows.NewLazySystemDLL("gdi32.dll")
	dwmapi = windows.NewLazySystemDLL("dwmapi.dll")
	shell  = windows.NewLazySystemDLL("shell32.dll")

	setDpiContext    = user32.NewProc("SetProcessDpiAwarenessContext")
	getDpiForSystem  = user32.NewProc("GetDpiForSystem")
	registerClassEx  = user32.NewProc("RegisterClassExW")
	createWindowEx   = user32.NewProc("CreateWindowExW")
	destroyWindow    = user32.NewProc("DestroyWindow")
	defWindowProc    = user32.NewProc("DefWindowProcW")
	getMessage       = user32.NewProc("GetMessageW")
	translateMessage = user32.NewProc("TranslateMessage")
	dispatchMessage  = user32.NewProc("DispatchMessageW")
	postMessage      = user32.NewProc("PostMessageW")
	postQuitMessage  = user32.NewProc("PostQuitMessage")
	showWindow       = user32.NewProc("ShowWindow")
	isIconic         = user32.NewProc("IsIconic")
	setForeground    = user32.NewProc("SetForegroundWindow")
	setWindowPos     = user32.NewProc("SetWindowPos")
	getClientRect    = user32.NewProc("GetClientRect")
	systemParameters = user32.NewProc("SystemParametersInfoW")
	findWindowEx     = user32.NewProc("FindWindowExW")
	setProp          = user32.NewProc("SetPropW")
	getProp          = user32.NewProc("GetPropW")
	loadCursor       = user32.NewProc("LoadCursorW")
	createSolidBrush = gdi32.NewProc("CreateSolidBrush")
	setWindowAttr    = dwmapi.NewProc("DwmSetWindowAttribute")
	extractIconEx    = shell.NewProc("ExtractIconExW")
	className, _     = windows.UTF16PtrFromString("StowawayWindow")
	windowTitle, _   = windows.UTF16PtrFromString("Stowaway")
	homeProp, _      = windows.UTF16PtrFromString("StowawayHome")
	errAlreadyThere  = errors.New("there is a window already")
	colorDark        = uintptr(0x1b170e) // the background of the page, as BGR
	colorLight       = uintptr(0xe9eeec)
)

const (
	wmDestroy    = 0x0002
	wmMove       = 0x0003
	wmSize       = 0x0005
	wmSetFocus   = 0x0007
	wmClose      = 0x0010
	wmDpiChanged = 0x02E0
	wmApp        = 0x8000
	msgDo        = wmApp + 1 // there is something to do on the thread of the window
	msgClose     = wmApp + 2 // close without asking

	swHide, swShow, swRestore = 0, 5, 9
)

type rect struct{ left, top, right, bottom int32 }

type wndClassEx struct {
	size, style                        uint32
	proc                               uintptr
	classExtra, windowExtra            int32
	instance, icon, cursor, background uintptr
	menuName, className                *uint16
	smallIcon                          uintptr
}

type message struct {
	window         uintptr
	id             uint32
	wParam, lParam uintptr
	time           uint32
	x, y           int32
	private        uint32
}

type view struct {
	o       Options
	window  uintptr
	browser *edge.Chromium
	guard   string // what is lost if the window closes now
	signed  time.Time
	todo    chan func()
}

// The window procedure cannot be given anything, so there is one window.
var (
	current *view
	once    sync.Mutex
)

func show(o Options) error {
	if v, err := webviewloader.GetAvailableCoreWebView2BrowserVersionString(""); err != nil || v == "" {
		return ErrMissing
	}
	free, err := only(o.Home)
	if errors.Is(err, errAlreadyThere) {
		return nil
	}
	if err != nil {
		return err
	}
	defer free()
	if !once.TryLock() {
		return errAlreadyThere
	}
	defer once.Unlock()
	data := filepath.Join(o.Home, Folder)
	if err := prepareProfile(data); err != nil {
		return err
	}
	runtime.LockOSThread() // a window belongs to a thread
	defer runtime.UnlockOSThread()
	// S_FALSE, which is 1, says that it was done before.
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil && !errors.Is(err, windows.Errno(1)) {
		return fmt.Errorf("the window: %w", err)
	}
	defer windows.CoUninitialize()
	log.SetOutput(io.Discard) // the library is talkative

	v := &view{o: o, todo: make(chan func(), 16)}
	current = v
	defer func() { current = nil }()
	if err := v.create(); err != nil {
		return err
	}
	b := edge.NewChromium()
	b.DataPath = data
	// The library ends the program after an error, or waits for ever.
	b.SetErrorCallback(func(err error) {
		if o.hidden {
			panic(err)
		}
		if o.Browser() != nil {
			tray.Tell("Stowaway", "The window could not be shown: "+err.Error())
		}
		os.Exit(1)
	})
	b.MessageCallback = func(text string, _ *edge.ICoreWebView2, _ *edge.ICoreWebView2WebMessageReceivedEventArgs) {
		v.hear(text)
	}
	b.ProcessFailedCallback = func(_ *edge.ICoreWebView2, args *edge.ICoreWebView2ProcessFailedEventArgs) {
		if kind, err := args.GetProcessFailedKind(); err == nil && kind <= edge.COREWEBVIEW2_PROCESS_FAILED_KIND_RENDER_PROCESS_EXITED {
			v.later(func() {
				tray.Tell("Stowaway", "The window has to close because of a problem with WebView2. Your backups are not affected. Open Stowaway again from its icon.")
				destroyWindow.Call(v.window)
			})
		}
	}
	b.Embed(v.window)
	v.browser = b
	if c := b.GetController().GetICoreWebView2Controller3(); c != nil {
		c.PutShouldDetectMonitorScaleChanges(true) // the library turns it off, and then everything is tiny on sharp screens
	}
	if s, err := b.GetSettings(); err == nil {
		s.PutAreDevToolsEnabled(false)
		s.PutIsStatusBarEnabled(false)
	}
	v.resize()
	v.signed = time.Now() // not earlier, as starting can take long
	b.Navigate(o.URL)
	v.focus()

	var m message
	for {
		r, _, err := getMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) < 0 {
			return err
		}
		if r == 0 {
			return nil
		}
		translateMessage.Call(uintptr(unsafe.Pointer(&m)))
		dispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
}

// prepareProfile writes what a new profile must have before it is first used.
// Without it, Chromium looks whether the Windows password is blank by signing in
// with an empty one. Windows counts that as a failed attempt, and enough of them
// lock the account.
func prepareProfile(data string) error {
	for _, dir := range []string{data, filepath.Join(data, "EBWebView")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(filepath.Join(dir, "Local State"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, err = f.WriteString(`{"password_manager":{"os_password_blank":false,"os_password_last_changed":"99999999999999999"}}`)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

func homeID(home string) uintptr {
	h := fnv.New32a()
	h.Write([]byte(strings.ToLower(filepath.Clean(home))))
	return uintptr(h.Sum32() | 1)
}

// only makes sure that there is one window for home, and shows the other one.
func only(home string) (free func(), err error) {
	name, _ := windows.UTF16PtrFromString(fmt.Sprintf(`Local\StowawayWindow-%x`, homeID(home)))
	mutex, err := windows.CreateMutex(nil, false, name)
	if err == nil {
		return func() { windows.CloseHandle(mutex) }, nil
	}
	if !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil, err
	}
	windows.CloseHandle(mutex)
	for range 50 { // it may have just started
		for _, w := range all() {
			if id, _, _ := getProp.Call(w, uintptr(unsafe.Pointer(homeProp))); id == homeID(home) {
				if min, _, _ := isIconic.Call(w); min != 0 {
					showWindow.Call(w, swRestore)
				}
				setForeground.Call(w)
				return nil, errAlreadyThere
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, errors.New("the window of Stowaway does not answer")
}

// all finds the windows of every Stowaway of this user.
func all() (found []uintptr) {
	for w := uintptr(0); ; {
		if w, _, _ = findWindowEx.Call(0, w, uintptr(unsafe.Pointer(className)), 0); w == 0 {
			return found
		}
		found = append(found, w)
	}
}

// Close closes the window of home.
func Close(home string) {
	for _, w := range all() {
		if id, _, _ := getProp.Call(w, uintptr(unsafe.Pointer(homeProp))); id == homeID(home) {
			postMessage.Call(w, msgClose, 0, 0)
		}
	}
}

// CloseFrom closes the windows of the programs in dir.
func CloseFrom(dir string) {
	for _, w := range all() {
		var pid uint32
		windows.GetWindowThreadProcessId(windows.HWND(w), &pid)
		p, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
		if err != nil {
			continue
		}
		buf := make([]uint16, windows.MAX_LONG_PATH)
		n := uint32(len(buf))
		err = windows.QueryFullProcessImageName(p, 0, &buf[0], &n)
		windows.CloseHandle(p)
		if err == nil && strings.EqualFold(filepath.Dir(windows.UTF16ToString(buf[:n])), filepath.Clean(dir)) {
			postMessage.Call(w, msgClose, 0, 0)
		}
	}
}

// darkApps says whether programs should be dark.
func darkApps() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	light, _, err := k.GetIntegerValue("AppsUseLightTheme")
	return err == nil && light == 0
}

var procedure = sync.OnceValue(func() uintptr {
	return windows.NewCallback(func(window, id, w, l uintptr) uintptr {
		if v := current; v != nil && (v.window == 0 || v.window == window) {
			if v.handle(window, uint32(id), l) {
				return 0
			}
		}
		r, _, _ := defWindowProc.Call(window, id, w, l)
		return r
	})
})

func (v *view) create() error {
	const perMonitorV2 = ^uintptr(3) // -4
	setDpiContext.Call(perMonitorV2) // fails if the manifest said so already

	var module windows.Handle
	if err := windows.GetModuleHandleEx(0, nil, &module); err != nil {
		return err
	}
	color := colorLight
	if darkApps() {
		color = colorDark
	}
	brush, _, _ := createSolidBrush.Call(color)
	const arrow = 32512
	cursor, _, _ := loadCursor.Call(0, arrow)
	c := wndClassEx{proc: procedure(), instance: uintptr(module), cursor: cursor, background: brush, className: className}
	c.size = uint32(unsafe.Sizeof(c))
	if exe, err := os.Executable(); err == nil {
		if p, err := windows.UTF16PtrFromString(exe); err == nil {
			extractIconEx.Call(uintptr(unsafe.Pointer(p)), 0, uintptr(unsafe.Pointer(&c.icon)), uintptr(unsafe.Pointer(&c.smallIcon)), 1)
		}
	}
	if r, _, err := registerClassEx.Call(uintptr(unsafe.Pointer(&c))); r == 0 && !errors.Is(err, windows.ERROR_CLASS_ALREADY_EXISTS) {
		return fmt.Errorf("the window: %w", err)
	}

	// In the middle of the screen, without the taskbar.
	area := rect{0, 0, 1280, 800}
	const workArea = 0x30
	systemParameters.Call(workArea, 0, uintptr(unsafe.Pointer(&area)), 0)
	dpi, _, _ := getDpiForSystem.Call()
	if dpi == 0 {
		dpi = 96
	}
	width := min(area.right-area.left, int32(1200*dpi/96))
	height := min(area.bottom-area.top, int32(860*dpi/96))
	const overlapped, clipChildren = 0x00CF0000, 0x02000000
	w, _, err := createWindowEx.Call(0, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(windowTitle)), overlapped|clipChildren,
		uintptr(area.left+(area.right-area.left-width)/2), uintptr(area.top+(area.bottom-area.top-height)/2), uintptr(width), uintptr(height),
		0, 0, uintptr(module), 0)
	if w == 0 {
		return fmt.Errorf("the window: %w", err)
	}
	v.window = w
	setProp.Call(w, uintptr(unsafe.Pointer(homeProp)), homeID(v.o.Home))
	v.titleBar(color == colorDark)
	if !v.o.hidden {
		showWindow.Call(w, swShow)
		setForeground.Call(w)
	}
	return nil
}

func (v *view) titleBar(dark bool) {
	on := int32(0)
	if dark {
		on = 1
	}
	const immersiveDark = 20
	setWindowAttr.Call(v.window, immersiveDark, uintptr(unsafe.Pointer(&on)), unsafe.Sizeof(on))
}

// handle returns false for what Windows should do itself.
func (v *view) handle(window uintptr, id uint32, l uintptr) bool {
	switch id {
	case wmSize:
		v.resize()
	case wmMove:
		if v.browser != nil {
			v.browser.NotifyParentWindowPositionChanged()
		}
	case wmSetFocus:
		v.focus()
	case wmDpiChanged:
		r := *(**rect)(unsafe.Pointer(&l)) // where Windows suggests to put it
		const noZOrder, noActivate = 0x4, 0x10
		setWindowPos.Call(window, 0, uintptr(r.left), uintptr(r.top), uintptr(r.right-r.left), uintptr(r.bottom-r.top), noZOrder|noActivate)
		return true
	case msgDo:
		for {
			select {
			case do := <-v.todo:
				do()
			default:
				return true
			}
		}
	case wmClose:
		if v.guard == "" || tray.Ask("Close Stowaway?", v.guard, "Close anyway", "Stay") {
			destroyWindow.Call(window)
		}
		return true
	case msgClose:
		destroyWindow.Call(window)
		return true
	case wmDestroy:
		if v.browser != nil {
			v.browser.ShuttingDown()
			v.browser = nil
		}
		postQuitMessage.Call(0)
		return true
	}
	return false
}

// The methods of the library end the program when something fails, which may
// happen to these while the window is hidden or closing. So they are not used.
func (v *view) resize() {
	if v.browser == nil {
		return
	}
	var r edge.Rect
	getClientRect.Call(v.window, uintptr(unsafe.Pointer(&r)))
	v.browser.GetController().PutBounds(r)
}

func (v *view) focus() {
	if v.browser != nil {
		v.browser.GetController().MoveFocus(edge.COREWEBVIEW2_MOVE_FOCUS_REASON_PROGRAMMATIC)
	}
}

// later has do run on the thread of the window.
func (v *view) later(do func()) {
	v.todo <- do
	postMessage.Call(v.window, msgDo, 0, 0)
}

// hear is told what the page wants, see static/js/host.js. It must not wait, or
// the page would.
func (v *view) hear(text string) {
	what, rest, _ := strings.Cut(text, " ")
	switch what {
	case "open":
		// Only ever a web page, and never a program.
		if u, err := url.Parse(rest); err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil {
			go v.o.Open(u.String())
		}
	case "theme":
		v.titleBar(rest == "dark")
	case "guard":
		v.guard = rest
	case "browser":
		go func() {
			if err := v.o.Browser(); err != nil {
				tray.Tell("Stowaway", err.Error())
				return
			}
			postMessage.Call(v.window, msgClose, 0, 0)
		}()
	case "locked", "again":
		if what == "locked" && time.Since(v.signed) < 30*time.Second {
			return // it does not help, so the page says what to do
		}
		v.signed, v.guard = time.Now(), ""
		go func() {
			link, err := v.o.Link()
			v.later(func() {
				switch {
				case err != nil:
					tray.Tell("Stowaway", err.Error())
				case v.browser != nil:
					v.signed = time.Now()
					v.browser.Navigate(link)
				}
			})
		}()
	}
}
