package ntfs

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ErrDeclined means that the user did not allow the helper to run.
var ErrDeclined = errors.New("permission was not given")

// HelperCommand starts the helper. It is not for people.
const HelperCommand = "read-file-table"

var (
	driveName = regexp.MustCompile(`^[A-Z]:$`)
	pipeName  = regexp.MustCompile(`^\\\\\.\\pipe\\stowaway-[0-9a-f]{32}$`)
)

// Replaced in tests, which cannot ask for permission.
var (
	openDrive = Open
	launch    = runElevated
)

// Elevated reports whether this process may read drives itself.
func Elevated() bool { return windows.GetCurrentProcessToken().IsElevated() }

// Supported reports whether a drive such as C: is a local one with NTFS.
func Supported(drive string) bool {
	if !driveName.MatchString(drive) {
		return false
	}
	root := windows.StringToUTF16Ptr(drive + `\`)
	if t := windows.GetDriveType(root); t != windows.DRIVE_FIXED && t != windows.DRIVE_REMOVABLE {
		return false
	}
	var kind [32]uint16
	return windows.GetVolumeInformation(root, nil, 0, nil, nil, nil, &kind[0], uint32(len(kind))) == nil &&
		windows.UTF16ToString(kind[:]) == "NTFS"
}

// Open reads the table of a drive in this process, which has to be Elevated.
func Open(ctx context.Context, drive string) (*Index, error) {
	if !driveName.MatchString(drive) {
		return nil, fmt.Errorf("%q is not a drive", drive)
	}
	// One handle does one thing at a time, so there is one for each reader.
	var files handles
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	for range readers {
		f, err := openVolumeFile(drive)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return Read(ctx, files)
}

type handles []*os.File

func (h handles) ReadAt(b []byte, off int64) (int, error) {
	return h[off/piece%int64(len(h))].ReadAt(b, off)
}

func openVolumeFile(drive string) (*os.File, error) {
	// For reading only: with this handle nothing can be changed on the drive.
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(`\\.\`+drive), windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_SEQUENTIAL_SCAN, 0)
	if err != nil {
		return nil, fmt.Errorf("opening drive %s: %w", drive, err)
	}
	return os.NewFile(uintptr(h), drive), nil
}

// RunHelper is the process with administrator rights. It reads the tables of
// the drives and sends the names, sizes, and dates to the pipe. It does nothing
// else, and takes no files or settings from anywhere.
func RunHelper(args []string) int {
	if len(args) < 2 || !pipeName.MatchString(args[0]) {
		return 2
	}
	// Anonymous: whoever holds the other end cannot act in our name.
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(args[0]), windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.SECURITY_SQOS_PRESENT|windows.SECURITY_ANONYMOUS, 0)
	if err != nil {
		return 1
	}
	pipe := os.NewFile(uintptr(h), "pipe")
	defer pipe.Close()
	for _, drive := range args[1:] {
		x, err := openDrive(context.Background(), drive)
		if err != nil {
			msg := err.Error()
			fmt.Fprintf(pipe, "\x01%s\n", strings.ReplaceAll(msg, "\n", " "))
			continue
		}
		if _, err := pipe.Write([]byte{0}); err != nil {
			return 1
		}
		if x.write(pipe) != nil {
			return 1
		}
	}
	return 0
}

// Ask reads the tables of drives with a helper, for which Windows asks the user.
func Ask(ctx context.Context, drives []string) (map[string]*Index, error) {
	var id [16]byte
	rand.Read(id[:])
	name := `\\.\pipe\stowaway-` + hex.EncodeToString(id[:])
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	// This user, and administrators, as the helper may run as another one.
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + user.User.Sid.String() + ")(A;;GA;;;BA)(A;;GA;;;SY)")
	if err != nil {
		return nil, err
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	pipe, err := windows.CreateNamedPipe(windows.StringToUTF16Ptr(name),
		windows.PIPE_ACCESS_INBOUND|windows.FILE_FLAG_FIRST_PIPE_INSTANCE|windows.FILE_FLAG_OVERLAPPED,
		windows.PIPE_TYPE_BYTE|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 0, 4<<20, 0, sa)
	if err != nil {
		return nil, fmt.Errorf("the pipe for the helper: %w", err)
	}
	owned := true // until f has it
	defer func() {
		if owned {
			windows.CloseHandle(pipe)
		}
	}()
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(event)
	ov := &windows.Overlapped{HEvent: event}
	// The system writes to ov later on, so it must not move, as things on the stack do.
	var pin runtime.Pinner
	pin.Pin(ov)
	defer pin.Unpin()
	err = windows.ConnectNamedPipe(pipe, ov)
	waiting := errors.Is(err, windows.ERROR_IO_PENDING)
	if err != nil && !waiting && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		return nil, err
	}
	done := false
	defer func() {
		if waiting && !done { // the system still writes to ov
			windows.CancelIoEx(pipe, ov)
			var n uint32
			windows.GetOverlappedResult(pipe, ov, &n, true)
		}
	}()

	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	proc, err := launch(exe, HelperCommand+" "+name+" "+strings.Join(drives, " "))
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(proc)
	for waiting {
		n, err := windows.WaitForMultipleObjects([]windows.Handle{event, proc}, false, 200)
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case n == windows.WAIT_OBJECT_0:
			done, waiting = true, false
		case n == windows.WAIT_OBJECT_0+1:
			return nil, errors.New("the helper that reads the file table ended early")
		case err != nil:
			return nil, err
		}
	}
	// Nobody but our helper may tell us what is on the drives.
	var client uint32
	pid, err := windows.GetProcessId(proc)
	if err == nil {
		err = windows.GetNamedPipeClientProcessId(pipe, &client)
	}
	if err != nil || client != pid {
		return nil, errors.New("something else than the helper has answered")
	}
	// Only now, as the runtime must not see the end of the operation above.
	f := os.NewFile(uintptr(pipe), "pipe")
	owned = false
	defer f.Close()
	in := bufio.NewReaderSize(f, 1<<20)                  // one for all drives, as it reads ahead
	stop := context.AfterFunc(ctx, func() { f.Close() }) // and the helper ends when it cannot write
	defer stop()
	out := map[string]*Index{}
	var failed error
	for _, d := range drives {
		x, err := receive(in)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var said helperError
		if errors.As(err, &said) {
			failed = err
		} else if err != nil {
			return nil, fmt.Errorf("reading from the helper: %w", err)
		} else {
			out[d] = x
		}
	}
	if len(out) == 0 {
		return nil, failed
	}
	return out, nil
}

type helperError string

func (e helperError) Error() string { return string(e) }

func receive(in *bufio.Reader) (*Index, error) {
	kind, err := in.ReadByte()
	if err != nil {
		return nil, err
	}
	if kind == 0 {
		return readIndex(in)
	}
	msg, err := in.ReadSlice('\n')
	if err != nil {
		return nil, err
	}
	return nil, helperError(strings.TrimSpace(string(msg)))
}

type shellExecuteInfo struct {
	size, mask              uint32
	hwnd                    windows.HWND
	verb, file, params, dir *uint16
	show                    int32
	instApp                 windows.Handle
	idList                  uintptr
	class                   *uint16
	keyClass                windows.Handle
	hotKey                  uint32
	icon, process           windows.Handle
}

var shellExecuteEx = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW")

func runElevated(exe, params string) (windows.Handle, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE) == nil {
		defer windows.CoUninitialize()
	}
	e, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return 0, err
	}
	const noClose, noAsync, noUI = 0x40, 0x100, 0x400
	i := shellExecuteInfo{mask: noClose | noAsync | noUI, verb: windows.StringToUTF16Ptr("runas"), file: e,
		params: windows.StringToUTF16Ptr(params)}
	i.size = uint32(unsafe.Sizeof(i))
	ok, _, err := shellExecuteEx.Call(uintptr(unsafe.Pointer(&i)))
	switch {
	case ok != 0 && i.process != 0:
		return i.process, nil
	case errors.Is(err, windows.ERROR_CANCELLED):
		return 0, ErrDeclined
	case ok != 0:
		return 0, errors.New("the helper that reads the file table did not start")
	}
	return 0, fmt.Errorf("starting the helper that reads the file table: %w", err)
}
