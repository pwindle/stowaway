package repo

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode"
)

// Exclude patterns:
//
//	*.iso              a name without a slash matches anywhere
//	/C/Users/me/Temp   a path matches exactly that file or folder
//	C:\Users\me\*.vhdx native paths work too
//	/home/**/cache     * and ? stay inside one name, ** crosses folders
//	build/             a trailing slash matches folders only
//	!C:\Games\mine     an exception: this is backed up although a folder above is excluded
//	group:games        everything in one of the ExcludeGroups
//	group:games:D:\X\  D:\X belongs to that group too, so what the group keeps is kept there
//
// Excluding a folder excludes everything in it, but for exceptions and for what
// the group keeps. Matching ignores case on Windows and macOS.
type excluder struct {
	rules            []*ruleSet // the plain patterns first, then one for each group in use
	self             []string   // native paths of our own cache
	cacheDirs, marks bool
	// Set if the caller calls marker itself, after it has listed a folder.
	markersLater bool
	fold         func(string) string
	texts        []string // as given, without the default ones
}

// ruleSet is a number of patterns with the same exceptions.
type ruleSet struct {
	any, dirs patternSet // for everything, and for folders only
	keep      *keepSet   // nil: no exceptions
	// Folders that are left out if their folder also has a file that gives them
	// away, by the folded name or by the ending of that file.
	besideName, besideExt map[string][]string
	// Folded names that switch the patterns off for the files next to them and a
	// few folders down. ownLike are those with an asterisk, cut there.
	own     map[string]bool
	ownLike [][2]string
}

// ownDepth is for how many levels a file in own counts, with its own folder.
const ownDepth = 3

func (rs *ruleSet) isOwn(key string) bool {
	if rs.own[key] {
		return true
	}
	for _, p := range rs.ownLike {
		if len(key) >= len(p[0])+len(p[1]) && strings.HasPrefix(key, p[0]) && strings.HasSuffix(key, p[1]) {
			return true
		}
	}
	return false
}

// keepSet are exceptions.
type keepSet struct {
	any, dirs patternSet
	deep      bool           // they may match at any depth
	leads     *regexp.Regexp // folders on the way to a match
}

func (k *keepSet) match(snap, name string, dir bool) bool {
	return k.any.match(snap, name) || dir && k.dirs.match(snap, name)
}

func (k *keepSet) leadsOn(snap string) bool {
	return k.deep || k.leads != nil && k.leads.MatchString(snap)
}

// listing is what the names in a folder say about each other. nil: nothing.
type listing struct {
	out map[string]bool // folded names of folders
	own []int           // for every rule set for how many levels it is switched off for files
}

// scope is what is known about a folder whose entries are to be decided about.
// The zero value is a folder that is backed up.
type scope struct {
	sift *keepSet // see excluder.enter
	up   *listing // of the folder above
}

// look reads the names in a folder. up is what it said about the folder above.
func (e *excluder) look(up *listing, entries []*fsEntry) *listing {
	var l *listing
	if up != nil {
		for i, n := range up.own {
			if n > 1 {
				if l == nil {
					l = &listing{own: make([]int, len(e.rules))}
				}
				l.own[i] = n - 1
			}
		}
	}
	for i, rs := range e.rules {
		if rs.besideName == nil && rs.own == nil {
			continue
		}
		for _, c := range entries {
			key := e.fold(c.name)
			names := rs.besideName[key]
			if j := strings.LastIndexByte(key, '.'); j >= 0 && len(names) == 0 {
				names = rs.besideExt[key[j:]]
			}
			own := rs.isOwn(foldCase(c.name))
			if len(names) == 0 && !own {
				continue
			}
			if l == nil {
				l = &listing{own: make([]int, len(e.rules))}
			}
			if own {
				l.own[i] = ownDepth
			}
			for _, n := range names {
				if l.out == nil {
					l.out = map[string]bool{}
				}
				l.out[n] = true
			}
		}
	}
	return l
}

// enter decides about an entry of a folder. in is what enter said about that
// folder: nil if it is backed up, or else the exceptions to look for in it. l is
// what look said about it. The entry is excluded for the reason why, or it is a
// folder that is excluded but for exceptions, or both results are nil.
func (e *excluder) enter(in *keepSet, l *listing, native, snap, name string, dir bool) (why string, sift *keepSet) {
	const pattern = "matches an exclude pattern"
	if in != nil {
		switch {
		case in.match(snap, name, dir):
			if dir {
				return e.special(native), nil
			}
			return "", nil
		case dir && in.leadsOn(snap):
			return e.special(native), in
		}
		return pattern, nil
	}
	for i, rs := range e.rules {
		hit := rs.any.match(snap, name) || dir && rs.dirs.match(snap, name)
		if hit && !dir && l != nil && l.own[i] > 0 {
			hit = false
		}
		if !hit && dir && l != nil && rs.besideName != nil {
			hit = l.out[e.fold(name)]
		}
		switch {
		case !hit || rs.keep != nil && rs.keep.match(snap, name, dir):
		case dir && rs.keep != nil && rs.keep.leadsOn(snap):
			return e.special(native), rs.keep
		default:
			return pattern, nil
		}
	}
	if dir {
		return e.special(native), nil
	}
	return "", nil
}

// decide is enter for files on this computer. What a restore that was killed left
// behind is never backed up: it is a part of a file that the backup has.
func (e *excluder) decide(in *keepSet, l *listing, native, snap, name string, dir bool) (why string, sift *keepSet) {
	if !dir && strings.HasPrefix(name, partialStart) {
		return "was left behind by an interrupted restore", nil
	}
	return e.enter(in, l, native, snap, name, dir)
}

// special says why a folder must be left out whatever the patterns say.
func (e *excluder) special(native string) string {
	for _, s := range e.self {
		if s == native {
			return "is Stowaway's own cache"
		}
	}
	if e.markersLater {
		return ""
	}
	return e.marker(native)
}

const cacheMarker = "CACHEDIR.TAG"

// mayBeMarked reports whether marker can find something in a folder that was
// listed, or that could not be: a marker can be there all the same. Some systems
// ignore case, so this always does. marker has the last word.
func mayBeMarked(entries []*fsEntry, err error) bool {
	return err != nil || slices.ContainsFunc(entries, func(e *fsEntry) bool {
		return strings.EqualFold(e.name, cacheMarker) || strings.EqualFold(e.name, localMarker)
	})
}

// marker says why a folder must be left out because of a file in it.
func (e *excluder) marker(native string) string {
	if e.marks {
		if _, err := os.Lstat(filepath.Join(native, localMarker)); err == nil {
			return "is a Stowaway backup destination"
		}
	}
	if e.cacheDirs && isCacheDir(native) {
		return "is marked as a cache (CACHEDIR.TAG)"
	}
	return ""
}

// patternSet finds out quickly that a file matches nothing, which is the usual
// case: only few patterns need a regular expression, and only some of those apply.
type patternSet struct {
	fold       func(string) string       // makes names that differ only in case equal, if the system does
	exact      map[string]bool           // folded names
	exts       map[string]bool           // folded endings from the last dot on, as in *.iso
	names      *regexp.Regexp            // the other names
	pathsNamed map[string]*regexp.Regexp // paths by their last part, folded
	paths      *regexp.Regexp            // the other paths
}

func (s *patternSet) match(snap, name string) bool {
	key := s.fold(name)
	if s.exact[key] || s.names != nil && s.names.MatchString(name) {
		return true
	}
	if i := strings.LastIndexByte(key, '.'); i >= 0 && s.exts[key[i:]] {
		return true
	}
	if re := s.pathsNamed[key]; re != nil && re.MatchString(snap) {
		return true
	}
	return s.paths != nil && s.paths.MatchString(snap)
}

// foldCase maps names that differ only in case to the same string, by the rule
// that regular expressions use.
func foldCase(s string) string {
	return strings.Map(func(r rune) rune {
		if r < unicode.MaxASCII && (r < 'a' || r > 'z') {
			return r
		}
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, s)
}

// ignoresCaseOn says whether names that differ only in case are the same there.
func ignoresCaseOn(goos string) bool { return goos == "windows" || goos == "darwin" }

func newPatternSet(anyCase bool, pats []pattern) (patternSet, error) {
	flags, fold := "(?s)", func(name string) string { return name }
	if anyCase {
		flags, fold = "(?si)", foldCase
	}
	s := patternSet{
		fold:  fold,
		exact: map[string]bool{}, exts: map[string]bool{}, pathsNamed: map[string]*regexp.Regexp{},
	}
	compile := func(list []string) (*regexp.Regexp, error) {
		if len(list) == 0 {
			return nil, nil
		}
		re, err := regexp.Compile(flags + "^(?:" + strings.Join(list, "|") + ")$")
		if err != nil {
			return nil, fmt.Errorf("exclude patterns: %w", err)
		}
		return re, nil
	}
	var names, paths []string
	named := map[string][]string{}
	for _, p := range pats {
		last := fold(p.text[strings.LastIndexByte(p.text, '/')+1:])
		ext, isExt := strings.CutPrefix(last, "*.")
		switch literal := !strings.ContainsAny(last, "*?"); {
		case p.isPath && literal:
			named[last] = append(named[last], p.re)
		case p.isPath:
			paths = append(paths, p.re)
		case literal:
			s.exact[last] = true
		case isExt && !strings.ContainsAny(ext, "*?."):
			s.exts["."+ext] = true
		default:
			names = append(names, p.re)
		}
	}
	var err error
	if s.names, err = compile(names); err != nil {
		return s, err
	}
	if s.paths, err = compile(paths); err != nil {
		return s, err
	}
	for last, list := range named {
		if s.pathsNamed[last], err = compile(list); err != nil {
			return s, err
		}
	}
	return s, nil
}

// localMarker is written by the "local" storage backend into its root. Backing
// up a backup into itself would never end.
const localMarker = ".stowaway-destination"

// DefaultExcludes lists what is skipped by default on this system: only things
// that the system recreates by itself. Nothing personal is ever on this list,
// and every skipped item is counted and can be listed.
func DefaultExcludes() []string { return defaultExcludes(runtime.GOOS) }

func defaultExcludes(goos string) []string {
	switch goos {
	case "windows":
		return []string{
			"/*/pagefile.sys", "/*/hiberfil.sys", "/*/swapfile.sys", "/*/DumpStack.log.tmp",
			"/*/$Recycle.Bin/", "/*/$Recycler/", "/*/Recycler/", "/*/System Volume Information/", "/*/$WinREAgent/", "/*/Config.Msi/",
			"/*/Windows/Temp/", "/*/Windows/SoftwareDistribution/Download/",
			"/*/ProgramData/Microsoft/Windows/WER/", "/*/ProgramData/Microsoft/Windows/Caches/", "/*/ProgramData/Microsoft/Windows/DeviceMetadataCache/",
			"/*/ProgramData/Microsoft/Windows/Power Efficiency Diagnostics/", "/*/ProgramData/Microsoft/Diagnosis/", "/*/ProgramData/Microsoft/Storage Health/",
			"/*/ProgramData/Microsoft/Search/Data/", "/*/ProgramData/Microsoft/Network/Downloader/", "/*/ProgramData/USOPrivate/", "/*/ProgramData/USOShared/",
			"/*/ProgramData/Microsoft/Windows Defender/Scans/", "/*/ProgramData/Microsoft/Windows Defender/Definition Updates/",
			"/*/Users/*/AppData/Local/Microsoft/Windows/WER/", "/*/Users/*/AppData/Local/Microsoft/Windows/Caches/",
			"/*/Users/*/AppData/Local/Microsoft/Windows/Explorer/iconcache_*.db", "/*/Users/*/AppData/Local/IconCache.db",
			"/*/Users/*/AppData/LocalLow/Microsoft/CryptnetUrlCache/", "Thumbs.db",
			"/*/Users/*/AppData/Local/Temp/",
			"/*/Users/*/AppData/Local/CrashDumps/",
			"/*/Users/*/AppData/Local/Microsoft/Windows/INetCache/",
			"/*/Users/*/AppData/Local/Microsoft/Windows/WebCache/",
			"/*/Users/*/AppData/Local/Microsoft/Windows/Explorer/thumbcache_*.db",
			"/*/Users/*/AppData/Local/**/User Data/*/Cache/",
			"/*/Users/*/AppData/Local/**/User Data/*/Code Cache/",
			"/*/Users/*/AppData/Local/**/User Data/*/GPUCache/",
			"/*/Users/*/AppData/Local/Mozilla/Firefox/Profiles/*/cache2/",
		}
	case "darwin":
		return []string{
			"/dev/", "/private/var/vm/", "/private/var/folders/", "/private/tmp/", "/System/Volumes/",
			"/.Spotlight-V100/", "/.fseventsd/", "/.Trashes/", "/Volumes/*/.Spotlight-V100/",
			"/Volumes/*/.fseventsd/", "/Volumes/*/.Trashes/", "/Users/*/.Trash/", "/Users/*/Library/Caches/",
			".DS_Store",
		}
	}
	return []string{
		"/proc/", "/sys/", "/dev/", "/run/", "/tmp/", "/var/tmp/", "/var/cache/", "/swapfile", "/swap.img",
		"lost+found/", "/home/*/.cache/", "/root/.cache/", "/home/*/.local/share/Trash/",
	}
}

func newExcluder(o BackupOptions) (*excluder, error) {
	return newExcluderFor(runtime.GOOS, o)
}

func newExcluderFor(goos string, o BackupOptions) (*excluder, error) {
	e := &excluder{marks: true, texts: o.Excludes, fold: func(s string) string { return s }}
	if ignoresCaseOn(goos) {
		e.fold = foldCase
	}
	var plain, except []string
	inGroup := map[string][]string{}
	groups := excludeGroups(goos)
	for _, text := range o.Excludes {
		text = strings.TrimSpace(text)
		if t, ok := strings.CutPrefix(text, "!"); ok {
			if p, err := compilePattern(goos, t); err != nil || !p.isPath || strings.HasPrefix(p.text, "/**") {
				return nil, fmt.Errorf("exclude pattern %q: an exception needs a full path", text)
			}
			except = append(except, t)
			continue
		}
		rest, ok := strings.CutPrefix(text, GroupPrefix)
		if !ok {
			plain = append(plain, text)
			continue
		}
		id, bound, isBound := strings.Cut(rest, ":")
		i := slices.IndexFunc(groups, func(g ExcludeGroup) bool { return g.ID == id })
		if i < 0 {
			var known []string
			for _, g := range groups {
				known = append(known, g.ID)
			}
			return nil, fmt.Errorf("exclude pattern %q: there is no such group; the groups are %s", text, strings.Join(known, ", "))
		}
		if !isBound {
			inGroup[id] = append(inGroup[id], groups[i].Patterns...)
			inGroup[id] = append(inGroup[id], "") // marks that all of it is meant
		} else if p, err := compilePattern(goos, bound); err != nil || p.re == "" {
			return nil, errors.Join(err, fmt.Errorf("exclude pattern %q: a path has to follow the group", text))
		} else {
			inGroup[id] = append(inGroup[id], bound)
		}
	}
	if !o.NoDefaultExcludes {
		plain = append(plain, defaultExcludes(goos)...)
		e.cacheDirs = true
	}
	add := func(g *ExcludeGroup, pats []string) error {
		rs := &ruleSet{}
		var err error
		if rs.any, rs.dirs, _, err = compileAll(goos, ignoresCaseOn(goos), pats); err != nil {
			return err
		}
		keep := slices.Clone(except)
		if g != nil {
			keep = append(keep, g.Keep...)
			if slices.Contains(pats, "") {
				rs.beside(e.fold, g.Beside)
				rs.own = map[string]bool{}
				for _, n := range g.Unless {
					if a, b, ok := strings.Cut(foldCase(n), "*"); ok {
						rs.ownLike = append(rs.ownLike, [2]string{a, b})
					} else {
						rs.own[a] = true
					}
				}
			}
		}
		if len(keep) > 0 {
			// What protects files ignores case everywhere: a game for Windows says
			// Saves on Linux too. What leaves files out is as strict as the system.
			k := &keepSet{}
			var all []pattern
			if k.any, k.dirs, all, err = compileAll(goos, true, keep); err != nil {
				return err
			}
			if err := k.lead(all); err != nil {
				return err
			}
			rs.keep = k
		}
		e.rules = append(e.rules, rs)
		return nil
	}
	if err := add(nil, plain); err != nil {
		return nil, err
	}
	for i := range groups {
		if pats := inGroup[groups[i].ID]; pats != nil {
			if err := add(&groups[i], pats); err != nil {
				return nil, err
			}
		}
	}
	return e, nil
}

func (rs *ruleSet) beside(fold func(string) string, rules []BesideRule) {
	rs.besideName, rs.besideExt = map[string][]string{}, map[string][]string{}
	for _, r := range rules {
		var dirs []string
		for _, d := range r.Folders {
			dirs = append(dirs, fold(d))
		}
		for _, f := range r.Files {
			if ext, ok := strings.CutPrefix(f, "*"); ok {
				rs.besideExt[fold(ext)] = append(rs.besideExt[fold(ext)], dirs...)
			} else {
				rs.besideName[fold(f)] = append(rs.besideName[fold(f)], dirs...)
			}
		}
	}
}

func compileAll(goos string, anyCase bool, texts []string) (any, dirs patternSet, all []pattern, err error) {
	var a, d []pattern
	for _, text := range texts {
		p, err := compilePattern(goos, text)
		if err != nil {
			return any, dirs, nil, err
		}
		switch {
		case p.re == "":
			continue
		case p.dirOnly:
			d = append(d, p)
		default:
			a = append(a, p)
		}
		all = append(all, p)
	}
	if any, err = newPatternSet(anyCase, a); err != nil {
		return any, dirs, nil, err
	}
	dirs, err = newPatternSet(anyCase, d)
	return any, dirs, all, err
}

// lead finds out which folders have to be searched for matches.
func (k *keepSet) lead(pats []pattern) error {
	var list []string
	for _, p := range pats {
		if !p.isPath {
			k.deep = true
			return nil
		}
		prefix := ""
		for part := range strings.SplitSeq(p.text[1:strings.LastIndexByte(p.text, '/')+1], "/") {
			if strings.Contains(part, "**") {
				if prefix == "" {
					k.deep = true
					return nil
				}
				list = append(list, globRegexp(prefix)+"/.*")
				break
			}
			if part != "" {
				prefix += "/" + part
				list = append(list, globRegexp(prefix))
			}
		}
	}
	if len(list) == 0 {
		return nil
	}
	var err error
	k.leads, err = regexp.Compile("(?si)^(?:" + strings.Join(list, "|") + ")$")
	return err
}

// CheckExclude reports whether a pattern is usable.
func CheckExclude(pattern string) error {
	_, err := newExcluder(BackupOptions{Excludes: []string{pattern}, NoDefaultExcludes: true})
	return err
}

type pattern struct {
	text            string // with forward slashes, without a slash at the end
	re              string // empty for a comment
	isPath, dirOnly bool
}

func compilePattern(goos, p string) (pattern, error) {
	orig, isPath, dirOnly := p, false, false
	p = strings.TrimSpace(p)
	if p == "" || strings.HasPrefix(p, "#") {
		return pattern{}, nil
	}
	if strings.HasPrefix(p, "!") {
		return pattern{}, fmt.Errorf("exclude pattern %q: an exception has only one exclamation mark", orig)
	}
	if goos == "windows" {
		p = strings.ReplaceAll(p, `\`, "/")
		if len(p) >= 2 && p[1] == ':' && isLetter(p[0]) {
			p = "/" + p[:1] + p[2:]
		} else if strings.HasPrefix(p, "//") {
			p = "/UNC" + p[1:]
		}
	}
	if strings.HasSuffix(p, "/") {
		dirOnly = true
		p = strings.TrimRight(p, "/")
	}
	if p == "" || p == "**" || p == "*" || p == "/*" || p == "/**" {
		return pattern{}, fmt.Errorf("exclude pattern %q would exclude everything", orig)
	}
	isPath = strings.Contains(p, "/")
	if isPath && !strings.HasPrefix(p, "/") {
		p = "/**/" + p
	}
	return pattern{p, globRegexp(p), isPath, dirOnly}, nil
}

func globRegexp(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); {
		switch {
		case strings.HasPrefix(p[i:], "/**/"):
			b.WriteString("/(?:.*/)?")
			i += 4
		case strings.HasPrefix(p[i:], "**"):
			b.WriteString(".*")
			i += 2
		case p[i] == '*':
			b.WriteString("[^/]*")
			i++
		case p[i] == '?':
			b.WriteString("[^/]")
			i++
		default:
			j := i + 1
			for j < len(p) && p[j] != '*' && p[j] != '?' && p[j] != '/' {
				j++
			}
			b.WriteString(regexp.QuoteMeta(p[i:j]))
			i = j
		}
	}
	return b.String()
}

func isCacheDir(dir string) bool {
	const sig = "Signature: 8a477f597d28d172789f06886806bc55"
	f, err := os.Open(filepath.Join(dir, cacheMarker))
	if err != nil {
		return false
	}
	defer f.Close()
	b := make([]byte, len(sig))
	n, _ := f.Read(b)
	return string(b[:n]) == sig
}
