package ntfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// The test program plays the helper, without administrator rights and with a
// made up drive.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == HelperCommand {
		openDrive = func(ctx context.Context, d string) (*Index, error) {
			if d == "X:" {
				return nil, errors.New("access\nis denied")
			}
			return Read(ctx, bytes.NewReader(sample()))
		}
		os.Exit(RunHelper(os.Args[2:]))
	}
	os.Exit(m.Run())
}

func start(t *testing.T, change func(params string) string) {
	old := launch
	t.Cleanup(func() { launch = old })
	launch = func(exe, params string) (windows.Handle, error) {
		c := exec.Command(exe, strings.Fields(change(params))...)
		if err := c.Start(); err != nil {
			return 0, err
		}
		h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(c.Process.Pid))
		go c.Wait()
		return h, err
	}
}

func TestAsk(t *testing.T) {
	start(t, func(p string) string { return p })
	for range 3 {
		got, err := Ask(t.Context(), []string{"C:", "X:", "D:"})
		if err != nil || len(got) != 2 {
			t.Fatal(got, err)
		}
		check(t, got["C:"])
		check(t, got["D:"])
	}
	if _, err := Ask(t.Context(), []string{"X:"}); err == nil || err.Error() != "access is denied" {
		t.Error(err)
	}
}

func TestAskFails(t *testing.T) {
	start(t, func(p string) string { return HelperCommand + " nonsense C:" })
	if _, err := Ask(t.Context(), []string{"C:"}); err == nil || !strings.Contains(err.Error(), "ended early") {
		t.Error(err)
	}
	launch = func(string, string) (windows.Handle, error) { return 0, ErrDeclined }
	if _, err := Ask(t.Context(), []string{"C:"}); !errors.Is(err, ErrDeclined) {
		t.Error(err)
	}
	// Another program answers first.
	launch = func(exe, params string) (windows.Handle, error) {
		c := exec.Command(exe, strings.Fields(params)...)
		if err := c.Start(); err != nil {
			return 0, err
		}
		go c.Wait()
		return windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(os.Getpid()))
	}
	if _, err := Ask(t.Context(), []string{"C:"}); err == nil || !strings.Contains(err.Error(), "something else") {
		t.Error(err)
	}
	// A helper that never answers.
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	launch = func(string, string) (windows.Handle, error) {
		return windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(os.Getpid()))
	}
	if _, err := Ask(ctx, []string{"C:"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
}

func TestDrives(t *testing.T) {
	for _, d := range []string{"", "C", `C:\`, "c:", `\\x\y`, "1:"} {
		if Supported(d) {
			t.Error(d)
		}
	}
	if _, err := Open(t.Context(), `C:\Windows`); err == nil {
		t.Error("opened a folder")
	}
	if !Elevated() {
		if _, err := Open(t.Context(), "C:"); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Error(err)
		}
	}
	if RunHelper([]string{`\\server\pipe\x`, "C:"}) != 2 {
		t.Error("the helper connects anywhere")
	}
}
