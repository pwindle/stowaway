// Command stowaway-setup installs Stowaway for the current user. The release
// tool puts the programs into it.
package main

import (
	"bytes"
	"compress/gzip"
	"embed"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"stowaway/internal/install"
	"stowaway/internal/repo"
	"stowaway/internal/tray"
	"stowaway/internal/update"
)

//go:embed payload
var payload embed.FS

func main() {
	f := flag.NewFlagSet("stowaway-setup", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	silent := f.Bool("silent", false, "ask and show nothing")
	dir := f.String("dir", "", "install into this folder")
	err := f.Parse(os.Args[1:])
	if err == nil {
		err = setup(*dir, *silent)
	}
	if err != nil {
		if !*silent {
			tray.Tell("Stowaway was not installed", err.Error())
		}
		os.Exit(1)
	}
}

func setup(dir string, silent bool) error {
	files := map[string][]byte{}
	for _, name := range []string{update.Program, update.Launcher} {
		b, err := payload.ReadFile("payload/" + name + ".gz")
		if err != nil {
			return errors.New("this installer was built without the programs; use tools/release")
		}
		z, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return err
		}
		if files[name], err = io.ReadAll(z); err != nil {
			return err
		}
	}
	p, err := install.Usual(dir)
	if err != nil {
		return err
	}
	if !silent && !tray.Ask("Install Stowaway "+repo.Version+"?", "It is installed for you only and needs no administrator.\n\nFolder: "+p.Dir+"\n\nNothing is backed up until you have chosen what and where.", "Install", "Cancel") {
		return nil
	}
	running, err := install.Install(p, files)
	open := exec.Command(filepath.Join(p.Dir, update.Launcher), "ui")
	if silent {
		open.Args = []string{open.Path, "serve", "--background"}
	}
	if running || err == nil && !silent {
		err = errors.Join(err, open.Start())
	}
	return err
}
