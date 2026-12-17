package sandbox

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"nextgen-ai-executor/executor/src/utils/logger"
)

// Control groups (ISOLATE_CGROUP=on, the default; off is for development
// only).
//
// Programs run by isolate: the box's isolate commands get --cg (only those:
// see executeInBox). isolate puts the
// program into the box's cgroup (<root>/box-<id>), limits its memory with
// --cg-mem (and turns swap off for it), and measures the CPU time and peak
// memory of all its processes. isolate doesn't use the other controllers, so
// the executor writes pids.max and cpu.max to the box's cgroup before each run.
//
// Programs run by injection (inject.go): the box doesn't use isolate's
// cgroups, so the anchor gets isolate's limits without them (it's alone in
// the box). The program has its own cgroup, <root>/executor-<id>,
// with all of its limits, and the fork server's job moves itself into its
// leaf, program, before it runs anything. For a medium batch
// (ExecOptions.CaseLimits), the program is the batch runner, and the cgroup
// also holds one cgroup per case (case-<i>) with the case's own limits.
//
// Creating and removing cgroups is slow under load: the kernel does it under
// a global lock, ~1-2 ms each with 16 programs running at once (writing a
// limit takes ~0.02 ms). So a box's program cgroups are kept from one run to
// the next, and each run's measurements are taken from its start: CPU time
// and OOM kills as differences, the memory peak by resetting it, which needs
// Linux 6.12+. On older kernels they are created and removed for every run
// instead. Memory still charged to a reused cgroup (page cache, kernel
// objects) doesn't count in the peak, and a cgroup left with more than a
// little is replaced (see cgroupKeepThreshold). The runner
// gets file descriptors of each case's cgroup.procs, cpu.stat and cgroup.kill,
// opened by the fork server (root), and moves each case into its cgroup
// before the case runs anything. The kernel checks a write to cgroup.procs
// against the credentials the file was opened with (Linux 5.16+), so the
// runner, which runs as the sandbox user, can use them but can't open any
// cgroup file itself (and gets no directory, which could be used to leave its
// chroot).

// cgroupControllers must be enabled for the children of isolate's cgroup root.
var cgroupControllers = []string{"cpu", "memory", "pids"}

// cpuPeriod is the cpu.max period, in microseconds.
const cpuPeriod = 100000

// cgroupRemoveTimeout bounds how long removing a cgroup waits for its killed
// processes to exit.
const cgroupRemoveTimeout = 2 * time.Second

// cgroupRoot is isolate's cgroup root (cg_root), set by initCgroup.
var cgroupRoot string

// cgroupReuse is whether program cgroups are kept from one run to the next,
// which needs the kernel to reset a cgroup's memory peak (Linux 6.12+). Set
// by initCgroup.
var cgroupReuse bool

// CgroupStats are a cgroup's measurements.
type CgroupStats struct {
	CPU       time.Duration // CPU time of all its processes
	Memory    int           // peak memory, bytes
	OOMKilled bool          // a process in it was killed by the OOM killer
}

// initCgroup checks that control groups can be used, and removes program
// cgroups left behind by a previous run.
func initCgroup() error {
	if !Config.Cgroup {
		logger.Logger.Warn("sandbox: control groups are off (ISOLATE_CGROUP=off): memory, CPU and process limits are only approximated. Use this for development only")
		return nil
	}
	hint := "set ISOLATE_CGROUP=off for development (not supported in production); see the README"
	if os.Geteuid() != 0 {
		return fmt.Errorf("ISOLATE_CGROUP=on needs the executor to run as root, to write the sandboxes' cgroup limits; %s", hint)
	}
	out, err := exec.Command(Config.Path.Isolate, "--cg", "--print-cg-root").CombinedOutput()
	if err != nil {
		return fmt.Errorf("isolate --print-cg-root failed: %w (output: %q); %s", err, out, hint)
	}
	root := strings.TrimSpace(string(out))
	control, err := os.ReadFile(filepath.Join(root, "cgroup.subtree_control"))
	if err != nil {
		return fmt.Errorf("isolate's cgroup root %s isn't usable: %w; %s", root, err, hint)
	}
	enabled := strings.Fields(string(control))
	for _, c := range cgroupControllers {
		if !slices.Contains(enabled, c) {
			return fmt.Errorf("the %s controller isn't enabled for isolate's cgroups (%s/cgroup.subtree_control has %q, needs %s); %s",
				c, root, strings.TrimSpace(string(control)), strings.Join(cgroupControllers, ", "), hint)
		}
	}
	cgroupRoot = root

	leftovers, _ := filepath.Glob(filepath.Join(root, "executor-*"))
	for _, dir := range leftovers {
		if err := removeCgroup(dir); err != nil {
			return fmt.Errorf("failed to remove leftover cgroup %s: %w", dir, err)
		}
	}
	reuse, err := canResetMemoryPeak()
	if err != nil {
		return fmt.Errorf("failed to probe the cgroups: %w; %s", err, hint)
	}
	cgroupReuse = reuse
	if reuse {
		logger.Logger.Info("sandbox: control groups on", "root", root)
	} else {
		logger.Logger.Warn("sandbox: control groups on, but the kernel can't reset a cgroup's memory peak (Linux 6.12+): program cgroups are created and removed for every run, which is slower under load", "root", root)
	}
	return nil
}

// canResetMemoryPeak reports whether the kernel can reset a cgroup's
// memory.peak (Linux 6.12+; before, the file is read-only).
func canResetMemoryPeak() (bool, error) {
	dir := filepath.Join(cgroupRoot, "executor-probe")
	if err := os.Mkdir(dir, 0755); err != nil {
		return false, err
	}
	defer func() {
		if err := removeCgroup(dir); err != nil {
			logger.Logger.Warn("sandbox: failed to remove cgroup", "cgroup", dir, "error", err)
		}
	}()
	err := writeCgroupFile(dir, "memory.peak", "reset\n")
	return err == nil, nil
}

func boxCgroupPath(boxId string) string     { return filepath.Join(cgroupRoot, "box-"+boxId) }
func programCgroupPath(boxId string) string { return filepath.Join(cgroupRoot, "executor-"+boxId) }

func writeCgroupFile(dir string, name string, value string) error {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(value)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("failed to write %q to %s: %w", value, filepath.Join(dir, name), err)
	}
	return nil
}

// cgroupLimits returns the cgroup files and values for the processes and
// CPUs limits of l, and its memory limit (with swap off) if memory is set.
// isolate sets the memory of its own box cgroups.
func cgroupLimits(l ExecLimit, memory bool) [][2]string {
	pids := "max"
	if l.Processes >= 0 {
		pids = strconv.Itoa(l.Processes)
	}
	cpu := "max " + strconv.Itoa(cpuPeriod)
	if l.CPUs > 0 {
		cpu = strconv.Itoa(max(1000, int(l.CPUs*cpuPeriod))) + " " + strconv.Itoa(cpuPeriod)
	}
	limits := [][2]string{{"pids.max", pids}, {"cpu.max", cpu}}
	if memory {
		mem := "max"
		if l.Memory >= 0 {
			mem = strconv.Itoa(l.Memory)
		}
		limits = append(limits, [2]string{"memory.max", mem}, [2]string{"memory.swap.max", "0"})
	}
	return limits
}

// setCgroupLimits writes cgroupLimits(l, memory) to the cgroup dir.
func setCgroupLimits(dir string, l ExecLimit, memory bool) error {
	for _, kv := range cgroupLimits(l, memory) {
		if err := writeLimit(dir, kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

// writeLimit writes a limit file. Without swap accounting, memory.swap.max
// doesn't exist, and there's nothing to turn off.
func writeLimit(dir string, name string, value string) error {
	err := writeCgroupFile(dir, name, value)
	if name == "memory.swap.max" && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// readCgroupKey reads the value of key in the flat-keyed cgroup file name.
func readCgroupKey(dir string, name string, key string) (int64, error) {
	content, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return 0, err
	}
	n, ok := cgroupKey(content, key)
	if !ok {
		return 0, fmt.Errorf("%s has no %s", filepath.Join(dir, name), key)
	}
	return n, nil
}

// cgroupKey returns the value of key in a flat-keyed cgroup file ("key value" lines).
func cgroupKey(content []byte, key string) (int64, bool) {
	for line := range bytes.Lines(content) {
		k, v, ok := strings.Cut(strings.TrimSpace(string(line)), " ")
		if ok && k == key {
			n, err := strconv.ParseInt(v, 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// removeCgroup kills every process in the cgroup dir and removes it with its
// descendants. It does nothing if dir doesn't exist.
func removeCgroup(dir string) error {
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := writeCgroupFile(dir, "cgroup.kill", "1"); err != nil {
		logger.Logger.Warn("sandbox: failed to kill a cgroup's processes", "cgroup", dir, "error", err)
	}
	// The killed processes take a moment to exit.
	deadline := time.Now().Add(cgroupRemoveTimeout)
	for {
		err := removeCgroupTree(dir)
		if err == nil || !errors.Is(err, syscall.EBUSY) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(time.Millisecond)
	}
}

func removeCgroupTree(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			if err := removeCgroupTree(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	if err := syscall.Rmdir(dir); err != nil && !errors.Is(err, syscall.ENOENT) {
		return fmt.Errorf("failed to remove cgroup %s: %w", dir, err)
	}
	return nil
}

// cgroupNode is one of a program's cgroups.
type cgroupNode struct {
	dir string
	// peak is its memory.peak, opened read-write when cgroups are reused:
	// writing to it resets the peak seen through this file descriptor.
	peak *os.File
	// written are the limits last written to it, which aren't written again.
	written map[string]string
	// oomFile and oomKey are where its OOM kills are counted (see oomEvents).
	oomFile, oomKey string
	// The measurements at the start of the run: cpu.stat's usage_usec, the
	// memory peak (the usage when it was reset) and the OOM kills.
	baseCPU    int64
	baseMemory int64
	baseOOM    int64
}

// newCgroupNode creates the cgroup dir, whose OOM kills are counted in
// events (see oomEvents).
func newCgroupNode(dir string, events oomEvents) (*cgroupNode, error) {
	if err := os.Mkdir(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create cgroup: %w", err)
	}
	flag := os.O_RDONLY
	if cgroupReuse {
		flag = os.O_RDWR
	}
	peak, err := os.OpenFile(filepath.Join(dir, "memory.peak"), flag, 0)
	if err != nil {
		return nil, err
	}
	return &cgroupNode{dir: dir, peak: peak, written: map[string]string{}, oomFile: events[0], oomKey: events[1]}, nil
}

// setLimits writes the limits of l that changed since the last run.
func (n *cgroupNode) setLimits(l ExecLimit) error {
	for _, kv := range cgroupLimits(l, true) {
		if n.written[kv[0]] == kv[1] {
			continue
		}
		delete(n.written, kv[0]) // unknown if the write fails
		if err := writeLimit(n.dir, kv[0], kv[1]); err != nil {
			return err
		}
		n.written[kv[0]] = kv[1]
	}
	return nil
}

// oomEvents is the file and key a cgroup's OOM kills are counted with. The
// kernel counts an OOM kill (oom_kill) in the cgroup of the process it killed
// and its ancestors, whichever limit was hit, and the limit being hit (oom)
// in the cgroup whose limit it is.
type oomEvents [2]string

var (
	// oomKilled: a process in the cgroup (a case's) was killed.
	oomKilled = oomEvents{"memory.events", "oom_kill"}
	// oomLimitHit: the cgroup's own limit was hit (the program's: not its
	// cases' limits, which a medium batch's program measurements mustn't
	// count).
	oomLimitHit = oomEvents{"memory.events.local", "oom"}
)

// begin records the measurements at the start of a run: the CPU time if cpu
// is set, the memory peak (after resetting it) and OOM kills if memory is.
// A new cgroup's measurements start at zero, so this only matters when
// cgroups are reused.
func (n *cgroupNode) begin(cpu bool, memory bool) error {
	if !cgroupReuse {
		return nil
	}
	var err error
	if cpu {
		if n.baseCPU, err = readCgroupKey(n.dir, "cpu.stat", "usage_usec"); err != nil {
			return err
		}
	}
	if memory {
		if _, err := n.peak.WriteAt([]byte("reset\n"), 0); err != nil {
			return fmt.Errorf("failed to reset %s: %w", n.peak.Name(), err)
		}
		if n.baseMemory, err = n.readPeak(); err != nil {
			return err
		}
		if n.baseOOM, err = readCgroupKey(n.dir, n.oomFile, n.oomKey); err != nil {
			return err
		}
	}
	return nil
}

func (n *cgroupNode) readPeak() (int64, error) {
	buf := make([]byte, 32)
	k, err := n.peak.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	peak, err := strconv.ParseInt(strings.TrimSpace(string(buf[:k])), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("malformed %s %q: %w", n.peak.Name(), buf[:k], err)
	}
	return peak, nil
}

// cpu returns the CPU time of its processes since begin.
func (n *cgroupNode) cpu() (time.Duration, error) {
	usec, err := readCgroupKey(n.dir, "cpu.stat", "usage_usec")
	return time.Duration(usec-n.baseCPU) * time.Microsecond, err
}

// memory returns its peak memory since begin, and whether it had OOM kills
// since (see oomEvents).
func (n *cgroupNode) memory() (int, bool, error) {
	peak, err := n.readPeak()
	if err != nil {
		return 0, false, err
	}
	kills, err := readCgroupKey(n.dir, n.oomFile, n.oomKey)
	if err != nil {
		return 0, false, err
	}
	return int(max(0, peak-n.baseMemory)), kills > n.baseOOM, nil
}

// programCgroup is the cgroup of an injected program (see the top of this
// file): top, executor-<box id>, with the program's limits, holds program,
// where the program runs (a batch runner without its cases), and case-<i>,
// with the limits of a batch's case i.
type programCgroup struct {
	dir   string
	top   *cgroupNode
	leaf  *cgroupNode
	cases []*cgroupNode // created as needed: the first used are this run's
	used  int
}

// programCgroups are the program cgroups kept for the next run, by box ID.
var programCgroups = struct {
	sync.Mutex
	m map[string]*programCgroup
}{m: map[string]*programCgroup{}}

// acquireProgramCgroup gets the cgroup of a program injected into box boxId,
// with limit, and a cgroup for each of cases with its limits, ready to run.
// Give it back with release.
func acquireProgramCgroup(boxId string, limit ExecLimit, cases []ExecLimit) (*programCgroup, error) {
	// A box runs one program at a time, so nothing else uses its entry.
	programCgroups.Lock()
	c := programCgroups.m[boxId]
	delete(programCgroups.m, boxId)
	programCgroups.Unlock()
	if c == nil {
		var err error
		if c, err = createProgramCgroup(boxId); err != nil {
			return nil, err
		}
	}
	if err := c.begin(limit, cases); err != nil {
		c.discard()
		return nil, err
	}
	return c, nil
}

func createProgramCgroup(boxId string) (*programCgroup, error) {
	dir := programCgroupPath(boxId)
	// Left behind if the executor was killed before removing it.
	if err := removeCgroup(dir); err != nil {
		return nil, err
	}
	c := &programCgroup{dir: dir}
	err := func() (err error) {
		if c.top, err = newCgroupNode(dir, oomLimitHit); err != nil {
			return err
		}
		// A cgroup whose children use controllers can't hold processes
		// itself: the program gets its own leaf.
		if err := writeCgroupFile(dir, "cgroup.subtree_control", "+"+strings.Join(cgroupControllers, " +")); err != nil {
			return err
		}
		c.leaf, err = newCgroupNode(filepath.Join(dir, "program"), oomKilled)
		return err
	}()
	if err != nil {
		c.discard()
		return nil, err
	}
	return c, nil
}

func (c *programCgroup) begin(limit ExecLimit, cases []ExecLimit) error {
	for i := len(c.cases); i < len(cases); i++ {
		n, err := newCgroupNode(filepath.Join(c.top.dir, "case-"+strconv.Itoa(i)), oomKilled)
		if err != nil {
			return err
		}
		c.cases = append(c.cases, n)
	}
	c.used = len(cases)
	if err := c.top.setLimits(limit); err != nil {
		return err
	}
	for i, l := range cases {
		if err := c.cases[i].setLimits(l); err != nil {
			return err
		}
	}
	if err := c.top.begin(false, true); err != nil {
		return err
	}
	if err := c.leaf.begin(true, false); err != nil {
		return err
	}
	for _, n := range c.cases[:c.used] {
		if err := n.begin(true, true); err != nil {
			return err
		}
	}
	return nil
}

// cgroupKeepThreshold is how much of the programs' memory (see leftover) may
// still be charged to a cgroup after a run (page cache of files a program was
// the first to read) for it to be kept for the next run. A cgroup charged for
// more is removed instead: what's left would count against the next
// program's limit. (Asking the kernel to reclaim it, memory.reclaim, can take
// minutes.) Removing it leaves the charges to its parent, as without reuse.
const cgroupKeepThreshold = 4 << 20

// caseDirs are the cgroups of this run's cases.
func (c *programCgroup) caseDirs() []string {
	dirs := make([]string, c.used)
	for i, n := range c.cases[:c.used] {
		dirs[i] = n.dir
	}
	return dirs
}

// stats reads the measurements of the program and of each case since begin.
// The program's CPU time is its leaf's (a batch runner's own), its memory
// and OOM kills are the whole cgroup's (with the cases).
func (c *programCgroup) stats() (CgroupStats, []CgroupStats, error) {
	var program CgroupStats
	var err error
	if program.CPU, err = c.leaf.cpu(); err != nil {
		return program, nil, err
	}
	if program.Memory, program.OOMKilled, err = c.top.memory(); err != nil {
		return program, nil, err
	}
	if c.used == 0 {
		return program, nil, nil
	}
	cases := make([]CgroupStats, c.used)
	for i, n := range c.cases[:c.used] {
		if cases[i].CPU, err = n.cpu(); err != nil {
			return program, nil, err
		}
		if cases[i].Memory, cases[i].OOMKilled, err = n.memory(); err != nil {
			return program, nil, err
		}
	}
	return program, cases, nil
}

// release gives the cgroup back after the run, once the program has ended:
// it is kept for the box's next program if cgroups are reused (and it could
// be emptied), removed otherwise.
func (c *programCgroup) release(boxId string) {
	if !cgroupReuse {
		c.discard()
		return
	}
	if err := emptyCgroup(c.dir); err != nil {
		logger.Logger.Warn("sandbox: failed to empty the program's cgroup, removing it", "cgroup", c.dir, "error", err)
		c.discard()
		return
	}
	charged, err := c.leftover()
	if err != nil || charged > cgroupKeepThreshold {
		c.discard()
		return
	}
	programCgroups.Lock()
	programCgroups.m[boxId] = c
	programCgroups.Unlock()
}

// leftover is the memory of the programs' still charged to the cgroup:
// anonymous memory and files (page cache and tmpfs), not the kernel's own
// structures (e.g. those of the case cgroups, charged to their parent).
func (c *programCgroup) leftover() (int64, error) {
	content, err := os.ReadFile(filepath.Join(c.dir, "memory.stat"))
	if err != nil {
		return 0, err
	}
	anon, ok1 := cgroupKey(content, "anon")
	file, ok2 := cgroupKey(content, "file")
	if !ok1 || !ok2 {
		return 0, fmt.Errorf("%s has no anon or file", filepath.Join(c.dir, "memory.stat"))
	}
	return anon + file, nil
}

// discard removes the cgroup.
func (c *programCgroup) discard() {
	for _, n := range append([]*cgroupNode{c.top, c.leaf}, c.cases...) {
		if n != nil && n.peak != nil {
			n.peak.Close()
		}
	}
	if err := removeCgroup(c.dir); err != nil {
		logger.Logger.Warn("sandbox: failed to remove the program's cgroup", "cgroup", c.dir, "error", err)
	}
}

// emptyCgroup makes sure no process is left in the cgroup dir (or its
// descendants): ending the run normally kills them all already.
func emptyCgroup(dir string) error {
	populated := func() (bool, error) {
		n, err := readCgroupKey(dir, "cgroup.events", "populated")
		return n != 0, err
	}
	if p, err := populated(); err != nil || !p {
		return err
	}
	if err := writeCgroupFile(dir, "cgroup.kill", "1"); err != nil {
		return err
	}
	deadline := time.Now().Add(cgroupRemoveTimeout)
	for {
		p, err := populated()
		if err != nil || !p {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("processes still running after being killed")
		}
		time.Sleep(time.Millisecond)
	}
}
