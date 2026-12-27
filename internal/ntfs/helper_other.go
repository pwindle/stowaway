//go:build !windows

package ntfs

import (
	"context"
	"errors"
)

// HelperCommand starts the helper. It is not for people.
const HelperCommand = "read-file-table"

var (
	ErrDeclined  = errors.New("permission was not given")
	errNoWindows = errors.New("this works on Windows only")
)

func Elevated() bool                                                      { return false }
func Supported(drive string) bool                                         { return false }
func Open(ctx context.Context, drive string) (*Index, error)              { return nil, errNoWindows }
func Ask(ctx context.Context, drives []string) (map[string]*Index, error) { return nil, errNoWindows }
func RunHelper(args []string) int                                         { return 1 }
