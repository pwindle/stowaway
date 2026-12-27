//go:build !windows

package app

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

func desktopNotify(ctx context.Context, title, text string) error {
	cmd := exec.CommandContext(ctx, "notify-send", "--app-name=Stowaway", "--", title, text)
	if runtime.GOOS == "darwin" {
		// The text is passed as an argument, so nothing in it is run as script.
		cmd = exec.CommandContext(ctx, "/usr/bin/osascript",
			"-e", "on run argv", "-e", "display notification (item 2 of argv) with title (item 1 of argv)", "-e", "end run",
			title, text)
	}
	out, err := cmd.CombinedOutput()
	if errors.Is(err, exec.ErrNotFound) {
		return errors.New("notify-send is not installed, so no desktop notification can be shown")
	}
	if err != nil {
		return fmt.Errorf("showing a notification: %w %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
