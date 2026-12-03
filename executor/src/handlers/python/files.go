package python

import (
	"path"
	"strconv"

	"nextgen-ai-executor/executor/src/filecache"
	"nextgen-ai-executor/executor/src/sandbox"
)

// Input files (see ExecFile) come from the file cache and are placed in each
// case's working directory:
//
//   - high isolation: the box itself (/box), next to submission.py;
//   - medium and low isolation: cases/<i> inside the box, one directory per
//     case of the batch or set. Every case gets its own directory, even
//     without input files, and runs (or, for unit tests, its test runs) with
//     it as the working directory.
//
// Input files are read-only (0444) and the working directories writable.

// inputFilePerm is the mode of input files in the box. Copies of the same file
// within a box are hard links, so it must not be writable, not even by the
// owner: with isolate in user-namespace mode (setuid isolate with subid_user,
// executor not running as root), files the executor writes into the box are
// owned by the sandbox user. That owner could still chmod a file and change
// it; only the other cases of the same medium batch would see that.
const inputFilePerm = 0444

// caseDir is the working directory of case i of a medium batch or low set,
// relative to the box.
func caseDir(i int) string { return "cases/" + strconv.Itoa(i) }

// mergeFiles returns a set's files plus a case's files. A case's file replaces
// the set's file with the same path.
func mergeFiles(setFiles []ExecFile, caseFiles []ExecFile) []ExecFile {
	if len(caseFiles) == 0 {
		return setFiles
	}
	if len(setFiles) == 0 {
		return caseFiles
	}
	merged := make([]ExecFile, 0, len(setFiles)+len(caseFiles))
	overridden := make(map[string]bool, len(caseFiles))
	for _, f := range caseFiles {
		overridden[f.Path] = true
	}
	for _, f := range setFiles {
		if !overridden[f.Path] {
			merged = append(merged, f)
		}
	}
	return append(merged, caseFiles...)
}

// fileHashes returns the hash of every input file in the request.
func (d *ExecData) fileHashes() []string {
	var hashes []string
	add := func(files []ExecFile) {
		for _, f := range files {
			hashes = append(hashes, f.Sha256)
		}
	}
	for _, set := range d.StdioSets {
		add(set.Files)
		for _, c := range set.Cases {
			add(c.Files)
		}
	}
	for _, set := range d.UnitSets {
		add(set.Files)
		for _, c := range set.Cases {
			add(c.Files)
		}
	}
	return hashes
}

// boxFiles collects the input files of one sandbox. The first use of each
// cached file is copied from the cache; later uses in the same box are hard
// links to that copy, so a file shared by the cases of a batch takes up space
// only once.
type boxFiles struct {
	dirs  []string
	paths map[string]sandbox.ExecFilePath
	links map[string]string
	first map[string]string // sha256 -> path of its copy in the box
}

func newBoxFiles() *boxFiles {
	return &boxFiles{
		paths: map[string]sandbox.ExecFilePath{},
		links: map[string]string{},
		first: map[string]string{},
	}
}

// add puts files into dir (relative to the box; "" is the box itself). A
// non-empty dir is created even if there are no files.
func (b *boxFiles) add(dir string, files []ExecFile) {
	if dir != "" {
		b.dirs = append(b.dirs, dir)
	}
	for _, f := range files {
		name := path.Join(dir, f.Path)
		if target, ok := b.first[f.Sha256]; ok {
			b.links[name] = target
			continue
		}
		b.first[f.Sha256] = name
		b.paths[name] = sandbox.ExecFilePath{Path: filecache.Path(f.Sha256), Perm: inputFilePerm}
	}
}

// apply adds the collected files to options. InputFilePaths must already be set.
func (b *boxFiles) apply(options *sandbox.ExecOptions) {
	options.Dirs = append(options.Dirs, b.dirs...)
	for name, p := range b.paths {
		options.InputFilePaths[name] = p
	}
	if len(b.links) > 0 {
		if options.InputFileLinks == nil {
			options.InputFileLinks = map[string]string{}
		}
		for name, target := range b.links {
			options.InputFileLinks[name] = target
		}
	}
}
