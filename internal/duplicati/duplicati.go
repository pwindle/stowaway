// Package duplicati reads what Duplicati was told to back up, and what its
// databases say about how often files change. It only reads, and it never
// touches the addresses, keys and passphrases next to them.
package duplicati

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"stowaway/internal/backupapp"
	"stowaway/internal/repo"
)

// ErrNotFound means that there is no Duplicati here.
var ErrNotFound = fmt.Errorf("Duplicati %w", backupapp.ErrNotFound)

// ErrBusy means that Duplicati is writing one of its databases.
var ErrBusy = errors.New("Duplicati is running a backup; try again when it is done")

const serverDB = "Duplicati-server.sqlite"

// DefaultDirs are the places where Duplicati may keep its databases: of the
// user, and of the service.
func DefaultDirs() []string {
	var dirs []string
	add := func(base string, more ...string) {
		if base != "" {
			dirs = append(dirs, filepath.Join(append([]string{base}, more...)...))
		}
	}
	home, _ := os.UserHomeDir()
	add(os.Getenv("DUPLICATI_HOME"))
	switch runtime.GOOS {
	case "windows":
		add(os.Getenv("LOCALAPPDATA"), "Duplicati")
		add(os.Getenv("ProgramData"), "Duplicati")
	case "darwin":
		add(home, "Library", "Application Support", "Duplicati")
		add(home, ".config", "Duplicati")
		dirs = append(dirs, "/usr/local/share/Duplicati")
	default:
		config := os.Getenv("XDG_CONFIG_HOME")
		if config == "" && home != "" {
			config = filepath.Join(home, ".config")
		}
		add(config, "Duplicati")
		dirs = append(dirs, "/var/lib/Duplicati", "/var/lib/duplicati")
	}
	return dirs
}

func notEmpty(name string) bool {
	st, err := os.Stat(name)
	return err == nil && st.Size() > 0
}

// open opens a database without ever changing it or getting in the way of
// Duplicati.
func open(name string) (*sql.DB, error) {
	if !notEmpty(name) {
		return nil, ErrNotFound
	}
	mode := "immutable=1" // no locks, and no files next to it
	switch {
	case notEmpty(name + "-journal"):
		// Reading it properly takes a lock that would make the backup of Duplicati fail.
		return nil, ErrBusy
	case notEmpty(name + "-wal"):
		mode = "mode=ro" // the newest part is in the other file; readers do not lock out writers here
	}
	path := filepath.ToSlash(name)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: mode + "&_pragma=query_only(1)"}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

type job struct {
	id       int64
	name, db string
	sources  []string
	filters  []filter
}

type filter struct {
	include bool
	text    string
}

type installation struct {
	jobs         []job
	files, bytes int64 // what Duplicati says it protects
}

// load reads the list of backups from the first of dirs that has one.
func load(dirs []string) (*installation, error) {
	for _, dir := range dirs {
		name := filepath.Join(dir, serverDB)
		if !notEmpty(name) {
			continue
		}
		db, err := open(name)
		if err != nil {
			return nil, err
		}
		in, err := readServer(db, dir)
		db.Close()
		if err != nil {
			return nil, fmt.Errorf("reading the settings of Duplicati: %w", err)
		}
		if len(in.jobs) > 0 {
			return in, nil
		}
	}
	return nil, ErrNotFound
}

func query(db *sql.DB, text string, row func(scan func(...any) error) error, args ...any) error {
	return queryContext(context.Background(), db, text, row, args...)
}

func queryContext(ctx context.Context, db *sql.DB, text string, row func(scan func(...any) error) error, args ...any) error {
	rows, err := db.QueryContext(ctx, text, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := row(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}

// readServer names each column, so that nothing secret is read by accident.
func readServer(db *sql.DB, dir string) (*installation, error) {
	in := &installation{}
	err := query(db, `SELECT "ID", "Name", "DBPath" FROM "Backup" ORDER BY "ID"`, func(scan func(...any) error) error {
		var j job
		if err := scan(&j.id, &j.name, &j.db); err != nil {
			return err
		}
		if !filepath.IsAbs(j.db) {
			j.db = filepath.Join(dir, j.db)
		}
		in.jobs = append(in.jobs, j)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range in.jobs {
		j := &in.jobs[i]
		err := query(db, `SELECT "Path" FROM "Source" WHERE "BackupID" = ?`, func(scan func(...any) error) error {
			var p string
			err := scan(&p)
			j.sources = append(j.sources, p)
			return err
		}, j.id)
		if err != nil {
			return nil, err
		}
		// Those of all backups (-1) come after its own.
		err = query(db, `SELECT "Include", "Expression" FROM "Filter" WHERE "BackupID" IN (?, -1) ORDER BY "BackupID" < 0, "Order"`, func(scan func(...any) error) error {
			var f filter
			err := scan(&f.include, &f.text)
			j.filters = append(j.filters, f)
			return err
		}, j.id)
		if err != nil {
			return nil, err
		}
	}
	if len(in.jobs) == 1 { // several may contain the same files
		_ = query(db, `SELECT "Name", "Value" FROM "Metadata" WHERE "BackupID" = ? AND "Name" IN ('SourceFilesCount', 'SourceFilesSize')`, func(scan func(...any) error) error {
			var name, value string
			if err := scan(&name, &value); err != nil {
				return err
			}
			if n, err := strconv.ParseInt(value, 10, 64); err == nil && name == "SourceFilesCount" {
				in.files = n
			} else if err == nil {
				in.bytes = n
			}
			return nil
		}, in.jobs[0].id)
	}
	return in, nil
}

// Load reads the settings. exists reports whether a file or folder is there.
func Load(dirs []string, exists func(path string) bool) (*backupapp.Settings, error) {
	in, err := load(dirs)
	if err != nil {
		return nil, err
	}
	s := backupapp.NewSettings()
	s.Files, s.Bytes = in.files, in.bytes
	var odd []string // what has no equivalent
	var sources []string
	for i := range in.jobs {
		j := &in.jobs[i]
		var there []string
		for _, src := range j.sources {
			p, ok := expand(src)
			switch {
			case !ok || !filepath.IsAbs(p):
				odd = append(odd, src)
			case exists(p):
				there = append(there, trim(p))
			default:
				s.Notes = append(s.Notes, "Duplicati also backs up "+p+", which is not there now.")
			}
		}
		j.sources = there
		sources = append(sources, there...)
	}
	s.Sources = backupapp.Outer(sources)
	if len(s.Sources) == 0 {
		return nil, errors.New("the settings of Duplicati name no folder that is still there")
	}
	if len(in.jobs) > 1 {
		s.Notes = append(s.Notes, fmt.Sprintf("Duplicati has %d backups. Stowaway makes one of them.", len(in.jobs)))
	}

	rules := make([][]string, len(in.jobs))
	gone, partial := 0, 0
	for i, j := range in.jobs {
		r, unknown := translate(j.filters)
		odd = append(odd, unknown...)
		for _, p := range r {
			if filepath.IsAbs(p) && !strings.ContainsAny(p, "*?") && !exists(p) {
				gone++
			} else {
				rules[i] = append(rules[i], p)
			}
		}
	}
	// Exclusions hold for everything in Stowaway, but for one backup in Duplicati.
	for i := range in.jobs {
		for _, p := range rules[i] {
			if slices.Contains(s.Excludes, p) {
				continue
			}
			elsewhere := false
			for k, other := range in.jobs {
				if k == i || slices.Contains(rules[k], p) {
					continue
				}
				elsewhere = elsewhere || !filepath.IsAbs(p) || slices.ContainsFunc(other.sources, func(src string) bool {
					return backupapp.Inside(p, src) || backupapp.Inside(src, p)
				})
			}
			if elsewhere {
				partial++
			} else {
				s.Excludes = append(s.Excludes, p)
			}
		}
	}
	s.Own = slices.Clone(s.Excludes)
	if partial > 0 {
		s.Notes = append(s.Notes, fmt.Sprintf("Exclusions that only some of the backups have, and that would leave out files of the others, were not taken over: %d.", partial))
	}
	if gone > 0 {
		s.Notes = append(s.Notes, fmt.Sprintf("Exclusions of folders that no longer exist were left out: %d.", gone))
	}
	slices.Sort(odd)
	if odd = slices.Compact(odd); len(odd) > 0 {
		more := ""
		if len(odd) > 5 {
			odd, more = odd[:5], fmt.Sprintf(", and %d more", len(odd)-5)
		}
		s.Notes = append(s.Notes, "Stowaway has no exact equivalent for these rules, so it backs up more rather than less: "+strings.Join(odd, "   ")+more)
	}
	return s, nil
}

func trim(p string) string {
	if t := strings.TrimRight(p, `\/`); t != "" && !strings.HasSuffix(t, ":") {
		return t
	}
	return p
}

// expand replaces names such as %MY_DOCUMENTS%. ok is false if one is not known.
func expand(p string) (string, bool) {
	if strings.HasPrefix(p, "@") { // a source that is not on this computer
		return p, false
	}
	parts := strings.Split(p, "%")
	if len(parts)%2 == 0 {
		return p, true // a percent sign in a name
	}
	for i := 1; i < len(parts); i += 2 {
		v := folderFor(parts[i])
		if v == "" {
			v = os.Getenv(parts[i])
		}
		if v == "" {
			return p, false
		}
		parts[i] = v
	}
	return filepath.Clean(strings.Join(parts, "")) + ending(p), true
}

// ending is the separator at the end of a folder, which Clean takes away.
func ending(p string) string {
	if len(p) > 0 && os.IsPathSeparator(p[len(p)-1]) {
		return string(filepath.Separator)
	}
	return ""
}

// translate turns filters into exclude patterns. In Duplicati the first filter
// that fits decides, an asterisk also crosses folders, and the pattern has to
// fit the whole path, which ends in a separator for a folder. What cannot be
// said in the same way is returned in odd: leaving out too little costs a
// little money, leaving out too much loses files.
func translate(filters []filter) (patterns, odd []string) {
	loose := false // something was included that cannot be translated
	for _, f := range filters {
		text, known := expand(f.text)
		if strings.HasPrefix(f.text, "@") {
			text, known = expand(f.text[1:])
		}
		if f.include {
			if known && filepath.IsAbs(text) && !strings.ContainsAny(text, "*?") {
				patterns = append(patterns, "!"+text)
			} else {
				loose = true
				odd = append(odd, "+"+f.text)
			}
			continue
		}
		p := ""
		if known {
			p = pattern(text)
		}
		if p == "" || loose {
			odd = append(odd, "-"+f.text)
			continue
		}
		if !slices.Contains(patterns, p) {
			patterns = append(patterns, p)
		}
	}
	// An exception is of no use before anything is left out, or alone.
	if !slices.ContainsFunc(patterns, func(p string) bool { return p[0] != '!' }) {
		patterns = nil
	}
	return patterns, odd
}

// pattern translates one expression, or returns "".
func pattern(e string) string {
	const sep = string(filepath.Separator)
	if e == "" || strings.ContainsAny(e[:1], "[{!") {
		return ""
	}
	if !strings.ContainsAny(e, "*?") {
		if filepath.IsAbs(e) {
			return e
		}
		return ""
	}
	name := func(s string) bool { return s != "" && strings.Trim(s, "*?. ") != "" && !strings.ContainsAny(s, `\/:`) }
	if dir, ok := strings.CutSuffix(e, sep+"*"); ok && filepath.IsAbs(dir) && !strings.ContainsAny(dir, "*?") && filepath.Dir(dir) != dir && !strings.HasSuffix(dir, ":") {
		return dir + sep // everything in a folder
	}
	if rest, ok := strings.CutPrefix(e, "*"+sep); ok {
		rest = strings.TrimSuffix(rest, "*")
		if dir, ok := strings.CutSuffix(rest, sep); ok && name(dir) {
			return dir + "/"
		}
		if name(rest) && !strings.HasSuffix(e, "*") {
			return rest
		}
		return ""
	}
	if rest, ok := strings.CutPrefix(e, "*"); ok && name(rest) && !strings.HasSuffix(rest, "*") {
		return e // ends in it, such as *.iso
	}
	return ""
}

// HasHistory reports whether there is a database to measure with.
func HasHistory(dirs []string) bool {
	in, err := load(dirs)
	return err == nil && slices.ContainsFunc(in.jobs, func(j job) bool { return notEmpty(j.db) })
}

// ReadHistory reads the databases of all backups. excluded says which files the
// new backup will not contain; nil: none. progress may be nil; it is told how
// many bytes were read, roughly.
func ReadHistory(ctx context.Context, dirs []string, excluded func(file string) bool, policies []repo.Policy, now time.Time, progress func(done, total int64)) (*backupapp.History, error) {
	in, err := load(dirs)
	if err != nil {
		return nil, err
	}
	tally := backupapp.NewTally(policies, now)
	jobs := slices.DeleteFunc(in.jobs, func(j job) bool { return !notEmpty(j.db) })
	if len(jobs) == 0 {
		return nil, ErrNotFound
	}
	sizes := make([]int64, len(jobs))
	for i, j := range jobs {
		if st, err := os.Stat(j.db); err == nil {
			sizes[i] = st.Size()
			tally.LogBytes += st.Size()
		}
	}
	var before int64
	seen := map[string]int{} // files of the backups before, so that none counts twice
	for i, j := range jobs {
		skip := func(path string) bool {
			if len(jobs) > 1 {
				if by, ok := seen[path]; ok && by != i {
					return true
				}
				seen[path] = i
			}
			return excluded != nil && excluded(path)
		}
		err := readJob(ctx, j.db, skip, tally, now, func(part float64) {
			if progress != nil {
				progress(before+int64(part*float64(sizes[i])), tally.LogBytes)
			}
		})
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, ErrBusy) {
			return nil, err
		}
		if err != nil {
			return nil, fmt.Errorf("reading the database of the Duplicati backup %q: %w", j.name, err)
		}
		before += sizes[i]
	}
	return tally.Finish(), nil
}

// content is a version of a file. Several files with the same content are one.
type content struct {
	size  int64
	from  int64
	last  int // the backup it was last seen in, counting from 1
	place string
}

func readJob(ctx context.Context, name string, skip func(string) bool, tally *backupapp.Tally, now time.Time, progress func(float64)) error {
	db, err := open(name)
	if err != nil {
		return err
	}
	defer db.Close()

	// Backups that were stopped early lack files that were not deleted.
	full := ""
	err = query(db, `SELECT "name" FROM pragma_table_info('Fileset') WHERE "name" = 'IsFullBackup'`, func(scan func(...any) error) error {
		full = ` WHERE "IsFullBackup" <> 0`
		return nil
	})
	if err != nil {
		return err
	}
	type set struct{ id, t int64 }
	var sets []set
	err = queryContext(ctx, db, `SELECT "ID", "Timestamp" FROM "Fileset"`+full+` ORDER BY "Timestamp", "ID"`, func(scan func(...any) error) error {
		var s set
		err := scan(&s.id, &s.t)
		sets = append(sets, s)
		return err
	})
	if err != nil || len(sets) == 0 {
		return err
	}

	var all []content
	index := map[int64]int{}     // by blockset
	versionOf := map[int64]int{} // by file; a file with new contents has a new ID
	places := map[string]string{}
	err = queryContext(ctx, db, `SELECT f."ID", f."Path", f."BlocksetID", b."Length" FROM "File" f JOIN "Blockset" b ON b."ID" = f."BlocksetID" WHERE b."Length" > 0`, func(scan func(...any) error) error {
		var id, blocks, size int64
		var path string
		if err := scan(&id, &path, &blocks, &size); err != nil {
			return err
		}
		if skip(path) {
			return nil
		}
		k, ok := index[blocks]
		if !ok {
			k = len(all)
			index[blocks] = k
			place := backupapp.FolderOf(path)
			if _, ok := places[place]; !ok {
				place = strings.Clone(place)
				places[place] = place
			}
			all = append(all, content{size: size, place: places[place]})
		}
		versionOf[id] = k
		return nil
	})
	if err != nil {
		return err
	}
	if first := time.Unix(sets[0].t, 0).UTC(); tally.Since.IsZero() || first.Before(tally.Since) {
		tally.Since = first
	}
	month := now.Add(-30 * 24 * time.Hour).Unix()
	for i, s := range sets {
		no := i + 1
		err := queryContext(ctx, db, `SELECT "FileID" FROM "FilesetEntry" WHERE "FilesetID" = ?`, func(scan func(...any) error) error {
			var id int64
			if err := scan(&id); err != nil {
				return err
			}
			k, ok := versionOf[id]
			if !ok {
				return nil
			}
			c := &all[k]
			if c.last < i || c.last == 0 { // new, or back after it was gone
				c.from = s.t
				if s.t > month {
					tally.MonthBytes += c.size
				}
			}
			c.last = no
			return nil
		}, s.id)
		if err != nil {
			return err
		}
		if i > 0 {
			for k := range all {
				if c := &all[k]; c.last == i {
					tally.Retire(c.from, s.t, c.size, c.place)
				}
			}
		}
		progress(float64(no) / float64(len(sets)))
	}
	for _, c := range all {
		if c.last == len(sets) {
			tally.Bytes += c.size
		}
	}
	return nil
}
