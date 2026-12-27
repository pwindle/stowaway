package repo

import "strings"

// personalExts are endings of files that people make themselves and cannot
// download again. Kinds that programs bring along in numbers, such as .txt, .html,
// .png, or .jpg, are here only if they are nearly always the user's own.
var personalExts = extSet(`
	doc docx docm dotx odt ott rtf pages xls xlsx xlsm xlsb ods numbers ppt pptx pptm odp key pdf epub
	one onepkg pub vsd vsdx tex bib ipynb
	jpg jpeg heic heif cr2 cr3 nef arw dng raf orf rw2 pef srw tif tiff
	psd psb ai indd afphoto afdesign afpub kra xcf clip procreate sketch fig cdr
	mov mp4 m4v mkv avi mts m2ts 3gp flac aif aiff m4a
	als flp logicx band cpr ptx rpp aup3 prproj aep drp veg kdenlive
	blend max ma mb c4d zpr ztl skp dwg dxf step stp f3d sldprt sldasm 3dm fcstd stl
	kdbx kdb 1pif pfx p12 gpg asc pst mbox eml msg vcf ics
	qbw qbb qdf gnucash ofx tax2024 tax2025 tax2026 lrcat catalog cocatalog
`)

// containerExts are files that act as disks. They are large, and change a little
// every time they are used.
var containerExts = extSet("hc tc vc img vhd vhdx avhdx vmdk vdi qcow2 sparseimage luks")

func extSet(list string) map[string]bool {
	m := map[string]bool{}
	for _, e := range strings.Fields(list) {
		m[e] = true
	}
	return m
}

func extOf(name string) string {
	return strings.ToLower(name[strings.LastIndexByte(name, '.')+1:])
}

func isPersonal(name string) bool {
	return !strings.HasPrefix(name, "~$") && strings.Contains(name, ".") && personalExts[extOf(name)]
}

func isContainer(name string) bool { return containerExts[extOf(name)] }

// workExts are the personal kinds that programs, games and packages hardly ever
// bring along, so that one of them in such a folder deserves a look.
var workExts = extSet(`
	docx docm odt pages xlsx xlsm ods pptx odp key one vsdx
	cr2 cr3 nef arw dng raf orf rw2 heic
	psd psb ai indd afphoto afdesign afpub kra xcf clip procreate
	als flp logicx cpr ptx rpp prproj aep drp veg kdenlive blend skp dwg f3d sldprt sldasm
	kdbx kdb pst mbox eml qbw qbb qdf gnucash lrcat cocatalog
`)

// photoExts are what cameras write.
var photoExts = extSet(`cr2 cr3 nef arw dng raf orf rw2 heic`)

// programExts are the parts of a program that only its maker changes, and
// passingExts what programs write that nobody misses.
var (
	programExts = extSet(`exe dll so dylib pak`)
	passingExts = extSet(`log tmp temp cache lock lck pid dmp etl old bak trace`)
)

func isWork(name string) bool {
	if name == "wallet.dat" {
		return true
	}
	return !strings.HasPrefix(name, "~$") && strings.Contains(name, ".") && workExts[extOf(name)]
}

// vendored reports whether a path with forward slashes is in a folder of
// packages, samples or templates, which come with documents of their own.
func vendored(path string) bool {
	path = strings.ToLower(path)
	if name := path[strings.LastIndexByte(path, '/')+1:]; strings.Contains(name, "license") || strings.Contains(name, "readme") || strings.Contains(name, "eula") {
		return true
	}
	for _, part := range []string{"/node_modules/", "/site-packages/", "/templates/", "/template/", "/samples/", "/sample/", "/examples/", "/test/", "/tests/", "/testdata/", "/testcerts/", "/go/pkg/mod/", "/resources/", "/assets/", "/docs/", "/doc/", "/help/", "/windows/"} {
		if strings.Contains(path, part) {
			return true
		}
	}
	return false
}
