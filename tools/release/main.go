// Command release builds what is offered for download: installers for Windows,
// programs for the other systems, and the signed file that tells installed
// copies about it. See docs/RELEASING.md.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"stowaway/internal/app"
	"stowaway/internal/update"
)

const (
	keyEnv    = "STOWAWAY_RELEASE_KEY"
	publicKey = "internal/update/key.pub"
	payload   = "cmd/stowaway-setup/payload"
	winres    = "github.com/tc-hib/go-winres@v0.3.3"
)

func main() {
	err := errors.New("usage: release keygen <secret file> | release build -version 1.2.3 [flags]")
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "keygen":
			err = keygen(os.Args[2:])
		case "build":
			err = build(os.Args[2:])
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
}

// keygen makes the key that signs updates. Installed copies only accept updates
// signed with it, so whoever has it can run programs on all those computers.
func keygen(args []string) error {
	if len(args) != 1 {
		return errors.New("name one file for the secret key, outside of this folder")
	}
	here, err := filepath.Abs(".")
	if err != nil {
		return err
	}
	path, err := filepath.Abs(args[0])
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(here, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("keep the secret key outside of the source folder, or it ends up published")
	}
	if b, err := os.ReadFile(publicKey); err != nil || len(bytes.TrimSpace(b)) > 0 {
		return errors.Join(err, fmt.Errorf("%s has a key already; with another one, copies that are installed could never update again", publicKey))
	}
	seed := make([]byte, update.SeedSize)
	rand.Read(seed)
	key, err := update.NewSigningKey(seed)
	if err != nil {
		return err
	}
	f, err := app.CreatePrivate(path) // fails if it exists
	if err != nil {
		return err
	}
	_, err = f.WriteString(base64.StdEncoding.EncodeToString(seed) + "\n")
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.WriteFile(publicKey, []byte(key.Public()+"\n"), 0o644); err != nil {
		return err
	}
	fmt.Printf("The secret key is in %s. Keep a copy somewhere safe: without it, nobody can publish updates.\nThe public key is in %s and belongs into the repository.\n", path, publicKey)
	return nil
}

func signingKey(file string) (*update.SigningKey, error) {
	text := os.Getenv(keyEnv)
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		text = string(b)
	}
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
	if err != nil {
		return nil, errors.New("the secret key is damaged")
	}
	return update.NewSigningKey(seed)
}

type builder struct {
	version, out, sign string
}

func build(args []string) error {
	f := flag.NewFlagSet("build", flag.ContinueOnError)
	b := builder{}
	f.StringVar(&b.version, "version", "", "the new `version`, such as 1.2.3")
	f.StringVar(&b.out, "out", "dist", "put the results into this `folder`")
	f.StringVar(&b.sign, "sign", "", "`command` that signs a Windows program; the file is added at its end")
	keyFile := f.String("key", "", "`file` with the secret key for updates (default $"+keyEnv+")")
	notes := f.String("notes", "", "what is new, in a sentence or two")
	only := f.String("only", "windows/amd64,windows/arm64,linux/amd64,linux/arm64,darwin/amd64,darwin/arm64", "systems to build for")
	if err := f.Parse(args); err != nil {
		return err
	}
	if !update.Newer(b.version, "0.0.0") {
		return fmt.Errorf("%q is not a version such as 1.2.3", b.version)
	}
	key, err := signingKey(*keyFile)
	if err != nil {
		return err
	}
	if key != nil {
		public, err := os.ReadFile(publicKey)
		if err != nil || strings.TrimSpace(string(public)) != key.Public() {
			return errors.Join(err, fmt.Errorf("the secret key does not belong to %s, so installed copies would refuse the update", publicKey))
		}
	}
	if err := os.MkdirAll(b.out, 0o755); err != nil {
		return err
	}
	r := update.Release{Version: b.version, Date: time.Now().UTC().Truncate(time.Second), Notes: *notes, Files: map[string][]update.File{}}
	for _, system := range strings.Split(*only, ",") {
		goos, arch, ok := strings.Cut(strings.TrimSpace(system), "/")
		if !ok {
			return fmt.Errorf("unknown system %q", system)
		}
		fmt.Println("building for", system)
		if goos == "windows" {
			r.Files[system], err = b.windows(arch)
		} else {
			err = b.other(goos, arch)
			r.Files[system] = []update.File{} // only to say that there is a version
		}
		if err != nil {
			return fmt.Errorf("%s: %w", system, err)
		}
	}
	if key == nil {
		fmt.Println("No secret key was given, so there is no update.json: installed copies will not hear of this version.")
		return nil
	}
	feed, err := key.Sign(r)
	if err != nil {
		return err
	}
	if _, err := update.Open(feed, key.Public()); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(b.out, "update.json"), feed, 0o644)
}

func (b *builder) windows(arch string) ([]update.File, error) {
	suffix := "-" + b.version + "-windows-" + arch + ".exe"
	var files []update.File
	for _, p := range []struct{ name, dir, about, console string }{
		{update.Program, "stowaway", "Stowaway backup", "cli"},
		{update.Launcher, "stowaway-open", "Stowaway", "gui"},
	} {
		out := filepath.Join(b.out, strings.TrimSuffix(p.name, ".exe")+suffix)
		if err := b.program(arch, "cmd/"+p.dir, out, p.about, p.console); err != nil {
			return nil, err
		}
		data, err := os.ReadFile(out)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		files = append(files, update.File{Name: p.name, URL: filepath.Base(out), Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])})
		var z bytes.Buffer
		w, _ := gzip.NewWriterLevel(&z, gzip.BestCompression)
		w.Write(data)
		w.Close()
		packed := filepath.Join(payload, p.name+".gz")
		if err := os.WriteFile(packed, z.Bytes(), 0o644); err != nil {
			return nil, err
		}
		defer os.Remove(packed)
	}
	return files, b.program(arch, "cmd/stowaway-setup", filepath.Join(b.out, "stowaway-setup"+suffix), "Stowaway installer", "gui")
}

// program builds one Windows program with its icon and version, and signs it.
func (b *builder) program(arch, dir, out, about, kind string) error {
	res := filepath.Join(dir, "rsrc")
	if err := run(nil, "go", "run", winres, "simply", "--arch", arch, "--out", res, "--icon", "internal/tray/icons/app.ico", "--manifest", kind,
		"--product-version", b.version, "--file-version", b.version, "--product-name", "Stowaway", "--file-description", about,
		"--original-filename", filepath.Base(dir)+".exe"); err != nil {
		return err
	}
	defer os.Remove(res + "_windows_" + arch + ".syso")
	flags := "-s -w -X stowaway/internal/repo.Version=" + b.version
	if kind == "gui" {
		flags += " -H windowsgui"
	}
	if err := b.compile("windows", arch, dir, out, flags); err != nil {
		return err
	}
	if b.sign == "" {
		return nil
	}
	command := strings.Fields(b.sign)
	return run(nil, command[0], append(command[1:], out)...)
}

func (b *builder) other(goos, arch string) error {
	out := filepath.Join(b.out, "stowaway-"+b.version+"-"+goos+"-"+arch)
	return b.compile(goos, arch, "cmd/stowaway", out, "-s -w -X stowaway/internal/repo.Version="+b.version)
}

func (b *builder) compile(goos, arch, dir, out, flags string) error {
	return run([]string{"GOOS=" + goos, "GOARCH=" + arch, "CGO_ENABLED=0"}, "go", "build", "-trimpath", "-ldflags", flags, "-o", out, "./"+dir)
}

func run(env []string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}
