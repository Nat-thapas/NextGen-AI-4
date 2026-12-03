package python

import (
	"maps"
	"path"
	"slices"
	"strconv"

	"nextgen-ai-executor/executor/src/filecache"
	"nextgen-ai-executor/executor/src/sandbox"
)

// Input files (see ExecFile) come from the file cache and are put into each
// case's working directory:
//
//   - high isolation: the box itself (/box), next to submission.py;
//   - medium and low isolation: cases/<i> inside the box, one directory per
//     case of the batch or set. Every case gets its own directory, even
//     without input files, and runs (or, for unit tests, its test runs) with
//     it as the working directory.
//
// How depends on Config.InputFileMode:
//
//   - mount (default): each file is bind-mounted read-only from the cache, one
//     mount per file and case (sandbox.ExecOptions.ReadOnlyFiles). Nothing is
//     copied, and the program can't change, replace or delete the files. This
//     binds files with isolate's directory rules, which isolate documents for
//     directories only; CheckInputFileMounts verifies it works at startup.
//   - copy: each distinct file is copied into the box once and hard-linked for
//     the other cases of the box, with mode 0444. Copies use box space, and
//     with isolate in setuid mode (executor not root), box files belong to the
//     sandbox user, so a program can chmod a copy and change it, for every
//     case of its medium batch.
//
// The working directories are writable in both modes.

// copiedFilePerm is the mode of copied input files. Copies within a box are
// hard links, so they must not be writable.
const copiedFilePerm = 0444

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

// boxFiles collects the input files and working directories of one sandbox.
type boxFiles struct {
	dirs  []string
	files map[string]string // path in the box -> cached file
}

func newBoxFiles() *boxFiles {
	return &boxFiles{files: map[string]string{}}
}

// add puts files into dir (relative to the box; "" is the box itself). A
// non-empty dir is created even if there are no files.
func (b *boxFiles) add(dir string, files []ExecFile) {
	if dir != "" {
		b.dirs = append(b.dirs, dir)
	}
	for _, f := range files {
		b.files[path.Join(dir, f.Path)] = filecache.Path(f.Sha256)
	}
}

// apply adds the collected directories and files to options, as mounts or
// copies depending on Config.InputFileMode. InputFilePaths must be set.
func (b *boxFiles) apply(options *sandbox.ExecOptions) {
	options.Dirs = append(options.Dirs, b.dirs...)
	if len(b.files) == 0 {
		return
	}

	if Config.InputFileMode == InputFileModeCopy {
		// Copy each cached file once (sorted, so the copy is always made at
		// the same path), then hard-link it for its other uses.
		copied := map[string]string{} // cached file -> its copy in the box
		options.InputFileLinks = map[string]string{}
		for _, name := range slices.Sorted(maps.Keys(b.files)) {
			source := b.files[name]
			if first, ok := copied[source]; ok {
				options.InputFileLinks[name] = first
				continue
			}
			copied[source] = name
			options.InputFilePaths[name] = sandbox.ExecFilePath{Path: source, Perm: copiedFilePerm}
		}
		return
	}

	options.ReadOnlyFiles = maps.Clone(b.files)
}
