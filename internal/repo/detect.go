package repo

import (
	"bytes"
	"cmp"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Suggestion is a folder, or a file, that is not in a usual place but by its
// content belongs to one of the ExcludeGroups: a game copied to another drive, a
// model under a name of its own.
type Suggestion struct {
	Group   string `json:"group"`
	Path    string `json:"path"`    // native
	Pattern string `json:"pattern"` // the exclude pattern that leaves it out
	Why     string `json:"why"`     // what gave it away
	Files   int64  `json:"files"`   // that would be left out
	Bytes   int64  `json:"bytes"`
	Kept    int64  `json:"kept"` // files that would stay, such as saved games
	// Personal counts what would be left out although it looks like the user's own
	// work. PersonalFiles are some of that.
	Personal      int64       `json:"personal"`
	PersonalFiles []FileUsage `json:"personal_files,omitempty"`
}

// FileUsage is one file.
type FileUsage struct {
	Path    string    `json:"path"` // native
	Bytes   int64     `json:"bytes"`
	ModTime time.Time `json:"mod_time"`
	Why     string    `json:"why,omitempty"` // it matters: one of the constants, or empty
}

// Reasons for which something in a group may matter.
const (
	WhyDatabase = "database" // Path is a folder or a file
	WhyDisk     = "disk"     // a virtual disk that is in use
	WhyWork     = "work"     // a document or the like
	WhyChanged  = "changed"  // since the program around it was installed
)

// gameClues are files and folders that only games have.
var gameClues = map[string]string{
	"steam_api.dll": "", "steam_api64.dll": "", "libsteam_api.so": "", "libsteam_api.dylib": "", "steam_appid.txt": "", "steam_emu.ini": "",
	"unityplayer.dll": "", "unityplayer.so": "", "eossdk-win64-shipping.dll": "", "microsoftgame.config": "", "galaxy64.dll": "", "galaxy.dll": "",
	"bink2w64.dll": "", "binkw32.dll": "", "binkw64.dll": "", "uplay_r1_loader64.dll": "", "uplay_r2_loader64.dll": "", "upc_r2_loader64.dll": "",
	".egstore": "", ".itch": "", "easyanticheat": "", "battleye": "", "gameassembly.dll": "", "fmodstudio.dll": "",
}

// programClues are left by installers.
var programClues = map[string]string{"unins000.exe": "", "unins000.dat": "", "uninstall.exe": "", "uninst.exe": "", "uninstaller.exe": ""}

// modelClues are next to config.json if that describes a model.
var modelClues = map[string]bool{
	"tokenizer.json": true, "tokenizer_config.json": true, "tokenizer.model": true, "generation_config.json": true, "preprocessor_config.json": true,
	"model_index.json": true, "model.safetensors.index.json": true, "pytorch_model.bin": true, "pytorch_model.bin.index.json": true, "special_tokens_map.json": true,
}

// projectClues say that somebody makes something here.
var projectClues = map[string]bool{
	".git": true, ".hg": true, ".svn": true, ".plastic": true, "projectsettings": true, "project.godot": true, "cmakelists.txt": true, "package.json": true,
}

// innerNames are folders in which programs keep their parts. The program is
// further up.
var innerNames = map[string]bool{
	"bin": true, "bin32": true, "bin64": true, "binaries": true, "win32": true, "win64": true, "wingdk": true, "x86": true, "x64": true, "x86_64": true, "linux": true,
	"engine": true, "plugins": true, "game": true, "gamedata": true, "data": true, "redist": true, "_redist": true, "thirdparty": true, "steamworks": true, "content": true,
	"paks": true, "retail": true, "release": true, "lib": true, "libs": true, "system": true, "runtime": true, "managed": true, "native": true, "windows": true,
	"windowsnoeditor": true, "windowsclient": true, "steam": true, "sdk": true, "support": true, "dll": true, "dlls": true, "__installer": true, "client": true,
}

// commonPlaces are folders that hold many different things.
var commonPlaces = map[string]bool{
	"desktop": true, "documents": true, "downloads": true, "users": true, "games": true, "program files": true, "program files (x86)": true, "programs": true,
	"appdata": true, "local": true, "roaming": true, "locallow": true, "programdata": true, "apps": true, "tools": true, "home": true, "opt": true, "onedrive": true, "my documents": true,
}

// detector collects clues while the files are walked. It is safe for concurrent use.
type detector struct {
	least    int64 // smaller things are not worth a question
	training *ruleSet

	mu       sync.Mutex
	clues    []clue
	projects map[string]bool      // folders in which somebody makes something
	trained  map[string]bool      // folders with notes of a training run
	engines  map[string]bool      // folders with a folder Engine
	big      map[string]usageNode // folders of at least that size
	saves    []FolderUsage        // what a game would keep
}

type clue struct {
	path, group, why string
	file             int64 // the size, if it is about a single file
}

func newDetector(least int64) *detector {
	d := &detector{least: least, training: &ruleSet{own: map[string]bool{}},
		projects: map[string]bool{}, trained: map[string]bool{}, engines: map[string]bool{}, big: map[string]usageNode{}}
	for _, n := range trainingFiles {
		if a, b, ok := strings.Cut(n, "*"); ok {
			d.training.ownLike = append(d.training.ownLike, [2]string{a, b})
		} else {
			d.training.own[n] = true
		}
	}
	return d
}

// file looks into a large file whose name says nothing.
func (d *detector) file(path string, e *fsEntry) {
	key := strings.ToLower(e.name)
	switch key[strings.LastIndexByte(key, '.')+1:] {
	case "vhd":
		if e.size >= d.least {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.clues = append(d.clues, clue{path, "disk_images", "it is a virtual disk", e.size})
		}
		return
	case key, "bin", "part", "dat", "model":
	default:
		if !strings.HasPrefix(key, "sha256-") {
			return
		}
	}
	if e.size < d.least || e.cloud { // reading would download it
		return
	}
	if name := modelByContent(path); name != "" {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.clues = append(d.clues, clue{path, "ai_models", "it is a model in the format " + name, e.size})
	}
}

// look finds clues in the names of what is in a folder.
func (d *detector) look(dir string, entries []*fsEntry) {
	var found []clue
	project, engine, config, model, trained, blobs, manifests := false, false, false, "", false, false, false
	add := func(group, name string) {
		if !slices.ContainsFunc(found, func(c clue) bool { return c.group == group && c.path == dir }) {
			found = append(found, clue{path: dir, group: group, why: "it contains " + name})
		}
	}
	for _, e := range entries {
		if e.err != nil {
			continue
		}
		key, isDir := strings.ToLower(e.name), e.typ == TypeDir
		ext := key[strings.LastIndexByte(key, '.')+1:]
		if _, ok := gameClues[key]; ok {
			add("games", e.name)
		}
		if _, ok := programClues[key]; ok {
			add("system", e.name)
		}
		switch {
		case projectClues[key] || ext == "uproject" || ext == "sln" || ext == "csproj" || ext == "vcxproj":
			project = true
		case strings.HasPrefix(key, "goggame-") && (ext == "info" || ext == "id"),
			strings.HasSuffix(key, "-win64-shipping.exe"), strings.HasSuffix(key, "-wingdk-shipping.exe"):
			add("games", e.name)
		case isDir && key == "engine":
			engine = true
		case isDir && key == "blobs":
			blobs = true
		case isDir && key == "manifests":
			manifests = true
		case key == "config.json":
			config = true
		case modelClues[key]:
			model = e.name
		case d.training.isOwn(key):
			trained = true
		}
	}
	if config && model != "" {
		found = append(found, clue{path: dir, group: "ai_models", why: "it contains config.json and " + model})
	}
	if blobs && manifests {
		found = append(found, clue{path: dir, group: "ai_models", why: "it is laid out like the models of Ollama"})
	}
	if len(found) == 0 && !project && !engine && !trained {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.clues = append(d.clues, found...)
	if project {
		d.projects[dir] = true
	}
	if trained {
		d.trained[dir] = true
	}
	if engine {
		d.engines[dir] = true
	}
}

// modelByContent names the format of an AI model, by its first bytes.
func modelByContent(path string) string {
	f, err := openForRead(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b := make([]byte, 64)
	n, _ := io.ReadFull(f, b)
	b = b[:n]
	switch {
	case bytes.HasPrefix(b, []byte("GGUF")):
		return "GGUF"
	case bytes.HasPrefix(b, []byte("lmgg")), bytes.HasPrefix(b, []byte("tjgg")), bytes.HasPrefix(b, []byte("fmgg")):
		return "GGML"
	case len(b) == 64 && b[8] == '{' && b[9] == '"' && b[5] == 0 && b[6] == 0 && b[7] == 0:
		return "safetensors"
	}
	return ""
}

func (d *detector) folder(path string, n usageNode) {
	if n.bytes >= d.least {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.big[path] = n
	}
}

func (d *detector) save(path string, files, bytes int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.saves = append(d.saves, FolderUsage{path, files, bytes})
}

// root is the folder of the whole program, given one of its parts.
func (d *detector) root(path string) string {
	for {
		name, up := strings.ToLower(filepath.Base(path)), filepath.Dir(path)
		if up == path || !innerNames[name] && !strings.HasSuffix(name, "_data") && !d.engines[up] {
			return path
		}
		path = up
	}
}

// inside reports whether path is dir or in it.
func inside(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}

// suggestions makes sense of the clues.
func (d *detector) suggestions(sources []string) []Suggestion {
	order := []string{"games", "ai_models", "disk_images", "system"} // a game has an uninstaller too
	slices.SortStableFunc(d.clues, func(a, b clue) int {
		return cmp.Or(cmp.Compare(slices.Index(order, a.group), slices.Index(order, b.group)), cmp.Compare(len(a.path), len(b.path)), cmp.Compare(a.path, b.path))
	})
	home, _ := os.UserHomeDir()
	out := []Suggestion{}
	for _, c := range d.clues {
		s := Suggestion{Group: c.group, Path: c.path, Why: c.why, Files: 1, Bytes: c.file}
		sep := string(filepath.Separator)
		if c.file == 0 {
			if c.group != "ai_models" {
				s.Path = d.root(c.path)
			}
			n := d.big[s.Path]
			s.Files, s.Bytes = n.files, n.bytes
			if c.group == "games" {
				for _, k := range d.saves {
					if inside(k.Path, s.Path) {
						s.Files, s.Bytes, s.Kept = s.Files-k.Files, s.Bytes-k.Bytes, s.Kept+k.Files
					}
				}
			}
		} else {
			sep = ""
		}
		name := strings.ToLower(filepath.Base(s.Path))
		switch {
		case s.Bytes < d.least, c.file == 0 && commonPlaces[name], inside(home, s.Path), filepath.Dir(s.Path) == s.Path,
			slices.ContainsFunc(sources, func(src string) bool { return inside(src, s.Path) }),
			slices.ContainsFunc(out, func(o Suggestion) bool { return inside(s.Path, o.Path) || inside(o.Path, s.Path) }):
			continue
		}
		if c.group == "ai_models" && d.ownModel(s.Path) || c.group != "ai_models" && d.inProject(s.Path, home) {
			continue
		}
		s.Pattern = GroupPrefix + c.group + ":" + s.Path + sep
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b Suggestion) int { return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), cmp.Compare(a.Path, b.Path)) })
	return out
}

// resultNames are folders into which programs that train models write.
var resultNames = map[string]bool{
	"out": true, "output": true, "outputs": true, "runs": true, "results": true, "checkpoints": true, "training": true, "trained": true, "finetuned": true, "lightning_logs": true,
}

// ownModel reports whether a model may have been trained here, so that it cannot
// be downloaded again.
func (d *detector) ownModel(path string) bool {
	for i := 0; ; i++ {
		if i < ownDepth && d.trained[path] || resultNames[strings.ToLower(filepath.Base(path))] {
			return true
		}
		up := filepath.Dir(path)
		if up == path {
			return false
		}
		path = up
	}
}

func (d *detector) inProject(path, home string) bool {
	for {
		// A stray package.json in the home folder does not make all of it a project.
		if d.projects[path] && !inside(home, path) && !commonPlaces[strings.ToLower(filepath.Base(path))] {
			return true
		}
		up := filepath.Dir(path)
		if up == path {
			return false
		}
		path = up
	}
}
