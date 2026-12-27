package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"stowaway/internal/app"
	"stowaway/internal/crypto"
	"stowaway/internal/repo"
)

// readSecret resolves "env:NAME" or "file:PATH". Secrets are never taken from
// the command line itself, where other programs can see them.
func (c *cli) readSecret(ref string) (string, error) {
	kind, name, ok := strings.Cut(ref, ":")
	switch {
	case ok && kind == "env" && name != "":
		v := os.Getenv(name)
		if v == "" {
			return "", fmt.Errorf("the environment variable %s is empty or not set", name)
		}
		return v, nil
	case ok && kind == "file" && name != "":
		b, err := os.ReadFile(c.abs(name))
		if err != nil {
			return "", fmt.Errorf("reading the secret file: %w", err)
		}
		v := strings.TrimRight(string(b), "\r\n")
		if v == "" {
			return "", fmt.Errorf("the file %s is empty", name)
		}
		return v, nil
	}
	// The value is not repeated: it may be the secret itself.
	return "", usagef("Secrets are given as env:NAME or file:PATH, never as the value itself.")
}

// keyFile reserves a new file for a recovery key before the key exists, so that
// a bad path cannot lose it.
type keyFile struct {
	f    *os.File
	path string
	done bool
}

func (c *cli) newKeyFile(path string) (*keyFile, error) {
	path = c.abs(path)
	f, err := app.CreatePrivate(path)
	if errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("%s already exists; choose a new file for the recovery key", path)
	}
	if err != nil {
		return nil, fmt.Errorf("creating the recovery key file: %w", err)
	}
	return &keyFile{f: f, path: path}, nil
}

func (k *keyFile) write(c *cli, key string) {
	_, err := fmt.Fprintln(k.f, key)
	if err = errors.Join(err, k.f.Sync(), k.f.Close()); err != nil {
		// The key cannot be shown again, so it must not be lost.
		c.note("Could not write %s: %v\nWrite down this recovery key now: %s", escape(k.path), err, key)
		k.done = true
		return
	}
	k.done = true
	c.note("The recovery key is in %s. Move it somewhere safe, away from this computer.", escape(k.path))
}

// discard removes the file if no key was written to it.
func (k *keyFile) discard() {
	if k != nil && !k.done {
		k.f.Close()
		os.Remove(k.path)
	}
}

// choosePassphrase offers a suggestion or takes one typed twice.
func (c *cli) choosePassphrase() (string, error) {
	suggestion := crypto.SuggestPassphrase()
	c.note("\nThe passphrase protects your backup. Without it or the recovery key, nobody can restore your files.")
	c.note("Suggestion: %s", suggestion)
	for {
		p, err := c.askSecret("Press Enter to use the suggestion, or type your own passphrase")
		if err != nil {
			return "", err
		}
		if p == "" {
			c.note("Using the suggested passphrase. Write it down or put it in a password manager now.")
			return suggestion, nil
		}
		if err := crypto.CheckPassphrase(p); err != nil {
			c.note("%s.", capitalize(err.Error()))
			continue
		}
		again, err := c.askSecret("Type it again")
		if err != nil {
			return "", err
		}
		if again == p {
			return p, nil
		}
		c.note("The two entries differ. Start again.")
	}
}

// showRecoveryKey shows the key once and checks that it was written down.
func (c *cli) showRecoveryKey(key string, pick int) error {
	c.note("\nRecovery key. It opens your backup if you forget the passphrase, and it is shown only now:\n\n    %s\n", key)
	c.note("Write it down and keep it away from this computer.")
	groups := strings.Split(key, "-")
	pick %= len(groups)
	for {
		s, err := c.ask(fmt.Sprintf("To confirm, type group %d of the key", pick+1), "")
		if err != nil {
			return err
		}
		if strings.EqualFold(s, groups[pick]) {
			return nil
		}
		c.note("That does not match. Check what you wrote down.")
	}
}

func (c *cli) keys(f *flags, args []string) error {
	label := f.String("label", "passphrase", "a `name` for a new passphrase")
	pass := f.String("passphrase", "", "new passphrase as `env:NAME or file:PATH`")
	keyPath := f.String("recovery-key-file", "", "write a new recovery key to this new `file`")
	yes := f.Bool("yes", false, "do not ask for confirmation")
	asJSON := f.json()
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	want := map[string]int{"list": 1, "add-passphrase": 1, "add-recovery": 1, "remove": 2}
	if len(pos) == 0 || want[pos[0]] != len(pos) {
		return usagef("Use \"keys list\", \"keys add-passphrase\", \"keys add-recovery\" or \"keys remove <id>\".")
	}
	var newPass string
	var file *keyFile
	defer func() { file.discard() }()
	switch pos[0] {
	case "add-passphrase":
		switch {
		case *pass != "":
			if newPass, err = c.readSecret(*pass); err != nil {
				return err
			}
			if err := crypto.CheckPassphrase(newPass); err != nil {
				return err
			}
		case !c.inTTY:
			return usagef("Give the new passphrase with --passphrase env:NAME or file:PATH.")
		}
	case "add-recovery":
		if *keyPath == "" && !c.inTTY {
			return usagef("Give --recovery-key-file for the new key.")
		}
	}
	a, r, err := c.openRepo()
	if err != nil {
		return err
	}
	defer a.Close()

	var added repo.KeyInfo
	switch pos[0] {
	case "list":
		list, err := r.Keys(c.ctx)
		if err != nil {
			return err
		}
		if *asJSON {
			return c.printJSON(orEmpty(list))
		}
		var rows [][]string
		for _, k := range list {
			rows = append(rows, []string{k.ID, k.Kind, k.Label, formatTime(k.Created), keyNote(k)})
		}
		c.table([]column{{title: "ID"}, {title: "KIND"}, {title: "NAME"}, {title: "CREATED"}, {title: ""}}, rows)
		return nil
	case "add-passphrase":
		if newPass == "" {
			if newPass, err = c.choosePassphrase(); err != nil {
				return err
			}
		}
		if added, err = r.AddPassphrase(c.ctx, *label, newPass); err != nil {
			return err
		}
	case "add-recovery":
		if *keyPath != "" {
			if file, err = c.newKeyFile(*keyPath); err != nil {
				return err
			}
		}
		key, info, err := r.AddRecoveryKey(c.ctx)
		if err != nil {
			return err
		}
		added = info
		if file != nil {
			file.write(c, key)
		} else if err := c.showRecoveryKey(key, randomIndex()); err != nil {
			return err
		}
	case "remove":
		if !*yes {
			if !c.inTTY {
				return usagef("Add --yes to remove a key.")
			}
			ok, err := c.confirm("After this the key can no longer open the backup. Remove it?")
			if err != nil || !ok {
				return errors.Join(err, exitStatus{exitError, "Nothing was removed."})
			}
		}
		list, err := r.Keys(c.ctx)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(list, func(k repo.KeyInfo) bool { return k.ID == pos[1] && k.Current }) {
			return errors.New("this computer uses this key: without it backups would stop. Remove it from another computer")
		}
		if err := r.RemoveKey(c.ctx, pos[1]); err != nil {
			return err
		}
		c.note("Removed.")
		return nil
	}
	if *asJSON {
		return c.printJSON(added)
	}
	c.say("Added %s %s.", added.Kind, added.ID)
	return nil
}

// keyNote is what "keys list" says about a key besides its description.
func keyNote(k repo.KeyInfo) string {
	var notes []string
	if k.Damaged {
		notes = append(notes, "DAMAGED: remove it and add a new one")
	}
	if k.Current {
		notes = append(notes, "in use here")
	}
	return strings.Join(notes, "; ")
}

func randomIndex() int {
	return int(crypto.RandomHex(1)[0])
}

func (c *cli) unlock(f *flags, args []string) error {
	force := f.Bool("force", false, "remove every lock, even ones that look active")
	yes := f.Bool("yes", false, "do not ask for confirmation")
	if err := f.none(args); err != nil {
		return err
	}
	if *force && !*yes {
		if !c.inTTY {
			return usagef("Add --yes to remove active locks.")
		}
		ok, err := c.confirm("Removing an active lock can damage the backup. Is nothing else running, on any computer?")
		if err != nil || !ok {
			return errors.Join(err, exitStatus{exitError, "No locks were removed."})
		}
	}
	a, r, err := c.openRepo()
	if err != nil {
		return err
	}
	defer a.Close()
	n, err := r.BreakLocks(c.ctx, *force)
	if err != nil {
		return err
	}
	c.say("Removed %d stale locks.", n)
	return nil
}
