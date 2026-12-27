package repo

import "runtime"

// ExcludeGroup is a kind of large data that many people do not want to pay for,
// because it can be downloaded or built again. Nothing in one is left out unless
// the user chooses it.
type ExcludeGroup struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Help     string   `json:"help"`
	Patterns []string `json:"patterns"`
	// Keep are patterns for what cannot be downloaded again. It is backed up even
	// inside a folder that the group leaves out.
	Keep []string `json:"keep,omitempty"`
	// Beside are folders with ordinary names that only the file next to them gives away.
	Beside []BesideRule `json:"beside,omitempty"`
	// Unless are files that say that the files next to them, and up to two folders
	// further down, are the user's own.
	Unless []string `json:"unless,omitempty"`
}

// BesideRule leaves out folders if one of the files, given by name or as
// *.ending, is in the same folder.
type BesideRule struct {
	Files   []string `json:"files"`
	Folders []string `json:"folders"`
}

// GroupPrefix and the ID of an ExcludeGroup make an exclude pattern that stands
// for the group. With a colon and a pattern after it, it means that what matches
// the pattern belongs to the group as well.
const GroupPrefix = "group:"

// ExcludeGroups lists the groups for this system. Where two match, the first one counts.
func ExcludeGroups() []ExcludeGroup { return excludeGroups(runtime.GOOS) }

func excludeGroups(goos string) []ExcludeGroup {
	system := map[string][]string{
		"windows": {
			"/*/Windows/", "/*/Windows.old/", "/*/$WINDOWS.~BT/", "/*/$Windows.~WS/", "/*/ESD/", "/*/Recovery/", "/*/i386/", "/*/MSOCache/",
			"/*/Program Files/", "/*/Program Files (x86)/", "/*/ProgramData/Package Cache/",
			"/*/Users/*/AppData/Local/Programs/", "/*/Users/*/scoop/apps/",
			"/*/Users/*/scoop/cache/", "/*/ProgramData/chocolatey/", "/*/AMD/", "/*/Intel/", "/*/NVIDIA/",
		},
		"darwin": {"/Applications/", "/System/", "/Library/Developer/", "/usr/", "/opt/homebrew/", "/bin/", "/sbin/"},
	}[goos]
	if system == nil {
		system = []string{"/usr/", "/lib/", "/lib64/", "/bin/", "/sbin/", "/boot/", "/snap/", "/var/lib/snapd/", "/var/lib/flatpak/"}
	}
	return []ExcludeGroup{
		{ID: "games", Name: "Installed games",
			Help: "Steam, Epic, GOG, Xbox, Riot, EA, Ubisoft and similar. The stores download them again. " +
				"Saved games stay in the backup, even those inside the folder of a game.",
			Patterns: []string{
				"steamapps/common/", "steamapps/workshop/", "steamapps/shadercache/", "steamapps/downloading/", "steamapps/temp/",
				"/*/XboxGames/", "/*/Riot Games/", "/*/Epic Games/", "/*/GOG Games/", "/*/EA Games/", "/*/Origin Games/",
				"/*/Games/Epic Games/", "/*/Games/GOG Games/", "GOG Galaxy/Games/", "Ubisoft Game Launcher/games/",
				"/*/Program Files*/Epic Games/", "/*/Program Files*/EA Games/", "/*/Program Files*/Origin Games/",
				"/*/Program Files*/Rockstar Games/", "/*/Program Files*/ModifiableWindowsApps/",
				"/*/Program Files*/World of Warcraft/", "/*/Program Files*/Overwatch/", "/*/Program Files*/Diablo*/",
				"/*/Program Files*/StarCraft*/", "/*/Program Files*/Hearthstone/", "/*/Program Files*/Call of Duty*/",
				".minecraft/assets/", ".minecraft/libraries/", ".minecraft/versions/",
			},
			Keep: saveGames},
		{ID: "ai_models", Name: "AI models",
			Help: "Model files of LM Studio, Ollama, ComfyUI, Hugging Face and others, which can be downloaded again. " +
				"Models next to the notes of a training run stay in the backup. If you train models in another way, keep this off.",
			Patterns: []string{
				"*.gguf", "*.ggml", "*.safetensors", "*.ckpt", ".ollama/models/", ".lmstudio/models/", ".cache/lm-studio/",
				".cache/huggingface/", ".cache/torch/", ".cache/whisper/", ".insightface/models/", ".keras/models/",
				"ComfyUI/models/", "stable-diffusion-webui*/models/",
			},
			Unless: trainingFiles},
		{ID: "blockchain", Name: "Blockchain data",
			Help: "Copies of public chains and plot files, which the network or your computer can make again. Wallets and keys are still backed up.",
			Patterns: []string{
				"*.plot", ".chia/*/db/", "Bitcoin/blocks/", "Bitcoin/chainstate/", "Bitcoin/indexes/", "Litecoin/blocks/", "Litecoin/chainstate/",
				"Ethereum/geth/chaindata/", "bitmonero/lmdb/",
			}},
		{ID: "build", Name: "Developer downloads and build results",
			Help: "Packages, compiler caches and results that your tools fetch or build again: node_modules, Gradle, Maven, NuGet, Cargo, Go, pip, Bazel. " +
				"Folders with ordinary names like bin or target count only next to a project file.",
			Patterns: []string{
				"node_modules/", "__pycache__/", ".venv/", ".tox/", ".gradle/caches/", ".gradle/wrapper/", ".m2/repository/", ".nuget/packages/",
				".cargo/registry/", ".cargo/git/", ".rustup/toolchains/", "go/pkg/mod/", ".conda/pkgs/", "*conda3/pkgs/", "_bazel_*/",
				"Lib/site-packages/", "lib/python*/site-packages/",
				".npm/_cacache/", ".bun/install/cache/", ".conan2/p/", "AppData/Local/npm-cache/", "AppData/Local/pip/cache/",
				"AppData/Local/go-build/", "AppData/Local/Yarn/Cache/", "AppData/Local/pnpm/store/", "AppData/Local/pnpm-cache/", "AppData/Local/uv/cache/",
				"AppData/Local/ms-playwright/", "AppData/Local/Android/Sdk/", "AppData/Local/electron/Cache/", "Library/Developer/Xcode/DerivedData/",
				"dist-newstyle/", ".stack-work/", ".dart_tool/", ".terraform/", ".zig-cache/", ".parcel-cache/", ".ccache/", ".mypy_cache/", ".pytest_cache/", ".ruff_cache/",
			},
			Beside: []BesideRule{
				{[]string{"Cargo.toml", "pom.xml"}, []string{"target"}},
				{[]string{"build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts"}, []string{"build", ".gradle"}},
				{[]string{"*.csproj", "*.vbproj", "*.fsproj"}, []string{"bin", "obj"}},
				{[]string{"*.sln", "*.slnx", "*.vcxproj"}, []string{".vs", "x64", "Debug", "Release"}},
				{[]string{"package.json"}, []string{".next", ".nuxt", ".turbo", ".angular", ".svelte-kit", "bower_components"}},
				{[]string{"ProjectSettings"}, []string{"Library", "Temp", "Logs", "obj"}}, // Unity
				{[]string{"*.uproject"}, []string{"Intermediate", "DerivedDataCache", "Binaries"}},
				{[]string{"project.godot"}, []string{".godot", ".import"}},
				{[]string{"CMakeCache.txt"}, []string{"CMakeFiles", "_deps"}},
				{[]string{"composer.lock"}, []string{"vendor"}},
				{[]string{"Podfile.lock"}, []string{"Pods"}},
				{[]string{"pubspec.yaml"}, []string{"build"}},
				{[]string{"mix.exs"}, []string{"_build", "deps"}},
				{[]string{"build.zig"}, []string{"zig-cache", "zig-out"}},
				{[]string{"platformio.ini"}, []string{".pio"}},
				{[]string{"conda-meta"}, []string{"Lib", "Library", "DLLs", "pkgs", "bin", "include", "share", "Scripts"}},
			}},
		{ID: "installers", Name: "Installers in Downloads",
			Help:     "Setup programs and system images in the Downloads folder. Documents, pictures and archives there stay in the backup.",
			Patterns: installers(goos)},
		{ID: "caches", Name: "Caches of apps",
			Help:     "Copies of pages, music and pictures that browsers, chat and media apps keep to be faster. They fill up again by themselves.",
			Patterns: caches(goos),
			// Windows puts all the data of some apps in there, not only caches.
			Keep: []string{"/*/Users/*/AppData/Local/Packages/*/LocalCache/Local/", "/*/Users/*/AppData/Local/Packages/*/LocalCache/Roaming/"}},
		{ID: "disk_images", Name: "Virtual machines and disk images",
			Help: "Look before you choose this: a virtual machine can hold real work, and WSL keeps its whole Linux home folder in a .vhdx file.",
			// Not *.vhd: source code in VHDL ends like that too. See detector.file.
			Patterns: []string{"*.vhdx", "*.avhdx", "*.avhd", "*.vmrs", "*.vmem", "*.vmdk", "*.vdi", "*.qcow2", "*.hds", "*.vsv", "*.vmsn", "*.vmss", "*.iso", "*.dmg", "*.wim", "*.esd"}},
		{ID: "system", Name: "The system and installed programs",
			Help: "Windows (or the system you use) and Program Files, which you would install again anyway: a computer cannot be started from this backup. " +
				"What Steam keeps there for you, such as saved games and screenshots, stays in the backup.",
			Patterns: system,
			Keep:     []string{"/*/Program Files*/Steam/userdata/"}},
		{ID: "program_types", Name: "Program files and logs, wherever they are",
			Help: "Every file ending in exe, dll, sys, msi, cab, ost, log and a few more. Other backup services leave these out from the start. " +
				"Keep this off if you have programs that you wrote, or that nobody offers for download any more.",
			Patterns: []string{"*.exe", "*.dll", "*.dl_", "*.sys", "*.msi", "*.cab", "*.ost", "*.log", "*.o", "*.wab~", "*.qtch", "*.ithmb", "*.menudata", "*.appicon", "*.appinfo"}},
	}
}

// saveGames are the names under which games store what the player did.
var saveGames = []string{
	"save/", "saves/", "savegame/", "savegames/", "save games/", "saved games/", "savedgames/", "savedata/", "save data/", "save_data/",
	"savefiles/", "playerdata/", "players/", "userdata/", "screenshots/",
	"*.sav", "*.save", "*.savegame", "*.ess", "*.fos", "*.d2s", "*.lsv", "*.rpgsave", "*.rmmzsave", "*.rvdata2_save",
}

// trainingFiles are written next to a model by the programs that train it.
var trainingFiles = []string{
	"trainer_state.json", "training_args.bin", "optimizer.pt", "optimizer.bin", "scheduler.pt", "adapter_config.json", "training_config.json", "train_state.json", "random_states_0.pkl",
	"train*.json", "train*.jsonl", "train*.log", "events.out.tfevents*",
}

func installers(goos string) []string {
	folder, exts := "/*/Users/*/Downloads/", []string{"exe", "msi", "msix", "msixbundle", "appx", "appxbundle", "iso", "img", "cab"}
	switch goos {
	case "darwin":
		folder, exts = "/Users/*/Downloads/", []string{"dmg", "pkg", "iso"}
	case "linux":
		folder, exts = "/home/*/Downloads/", []string{"deb", "rpm", "AppImage", "iso", "img", "run"}
	}
	for i, e := range exts {
		exts[i] = folder + "*." + e
	}
	return exts
}

func caches(goos string) []string {
	switch goos {
	case "windows":
		var out []string
		for _, n := range []string{"Cache", "Caches", "CachedData", "Code Cache", "GPUCache", "GrShaderCache", "ShaderCache", "DawnCache", "DawnGraphiteCache", "DawnWebGPUCache",
			"DXCache", "GLCache", "D3DSCache", "CacheStorage", "ScriptCache", "component_crx_cache", "cache2", "startupCache", "blob_storage", "Crashpad", "CrashDumps", "INetCache", "TempState"} {
			out = append(out, "/*/Users/*/AppData/**/"+n+"/")
		}
		return append(out,
			"/*/Users/*/AppData/Roaming/Adobe/Common/Media Cache*/", "/*/Users/*/AppData/Roaming/Adobe/Common/Peak Files/",
			"/*/Users/*/AppData/Local/Spotify/Storage/", "/*/Users/*/AppData/Local/Spotify/Data/",
			"/*/Users/*/AppData/Local/Microsoft/Windows/Explorer/", "/*/Users/*/AppData/Local/Packages/*/LocalCache/",
			"/*/Users/*/AppData/Local/SquirrelTemp/", "/*/ProgramData/NVIDIA Corporation/Downloader/", "/*/ProgramData/Backblaze/bzdata/")
	case "darwin":
		return []string{"/Library/Caches/", "/Users/*/Library/**/Cache/", "/Users/*/Library/**/Code Cache/", "/Users/*/Library/**/GPUCache/", "/Users/*/Library/**/CacheStorage/"}
	}
	return []string{"/home/*/.config/**/Cache/", "/home/*/.config/**/Code Cache/", "/home/*/.config/**/GPUCache/", "/home/*/.config/**/CacheStorage/", "/home/*/.var/app/*/cache/"}
}
