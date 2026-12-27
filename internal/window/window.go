// Package window shows the page of Stowaway in a window of its own on Windows,
// drawn by the WebView2 that comes with the system. Everywhere else, and where
// WebView2 is missing, the page opens in a browser.
package window

import "errors"

const (
	// Command is what tells the launcher to show the window.
	Command = "window"
	// Folder is where WebView2 keeps its files, in the home folder.
	Folder = "window"
)

// ErrMissing says that this computer cannot show the window.
var ErrMissing = errors.New("this computer has no WebView2")

// Options describes the window.
type Options struct {
	Home string // of the settings: there is one window for each
	URL  string // signs in and shows the page
	// Link returns another such address, when the sign-in has ended.
	Link func() (string, error)
	// Open shows an address of another site in the browser.
	Open func(url string) error
	// Browser shows the page in the browser. The window closes.
	Browser func() error

	hidden bool // for tests
}

// Show shows the window and returns when it is closed. If there is one already,
// it comes to the front and Show returns at once.
func Show(o Options) error { return show(o) }
