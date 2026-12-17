package python

import (
	"bytes"
	"time"

	"nextgen-ai-executor/executor/src/sandbox"
)

const (
	StatusOK  = "OK"  // ran to completion with exit code 0
	StatusRE  = "RE"  // runtime error: non-zero exit code or killed by a signal
	StatusTLE = "TLE" // time limit exceeded
	StatusMLE = "MLE" // memory limit exceeded
	StatusOLE = "OLE" // output limit exceeded
	StatusIE  = "IE"  // internal error: the sandbox failed, not the program
)

// classify decides the status of a finished execution from its isolate-style
// metadata, the length of its output and the limits it ran with.
//
// Memory:
//
//   - With control groups, a program over its memory limit is killed by the
//     OOM killer, which the metadata reports. A failed run whose output shows
//     an allocation failure (see outputShowsMemoryError) is MLE too: e.g. a
//     single allocation larger than the machine can provide.
//   - Without (development only), the memory limit isn't enforced as such
//     (see sandbox.AddressSpaceLimit): a run whose peak RSS exceeded it is MLE,
//     as is a failed run that shows an allocation failure or came close to
//     the limit.
//
// The output limit is a per-file rlimit, so a program that hits it usually
// just fails: OLE is a failed run whose output reached its output limit.
//
// output is the program's output, used for the OLE and MLE checks; pass nil
// when it can't be attributed to a single case.
func classify(meta sandbox.ExecResultMeta, output []byte, limit ExecLimit) string {
	memoryThreshold := min(limit.Memory*8/10, limit.Memory-2*mib)
	failed := meta.ExitCode != 0

	switch {
	case meta.Status == "XX":
		return StatusIE
	case meta.Status == "TO" ||
		(limit.Time.CPU > 0 && meta.Time.CPU.Seconds() > limit.Time.CPU) ||
		(limit.Time.Wall > 0 && meta.Time.Wall.Seconds() > limit.Time.Wall):
		return StatusTLE
	case limit.Memory > 0 && (meta.OOMKilled || meta.Memory > limit.Memory ||
		failed && (outputShowsMemoryError(output) || !sandbox.Config.Cgroup && meta.Memory > memoryThreshold)):
		return StatusMLE
	case limit.OutputSize > 0 && failed && len(output) >= limit.OutputSize:
		return StatusOLE
	case meta.ExitSignal != 0 || failed:
		return StatusRE
	default:
		return StatusOK
	}
}

// memoryErrorMarkers are messages printed when an allocation fails.
var memoryErrorMarkers = [][]byte{
	[]byte("MemoryError"),               // Python, and numpy's _ArrayMemoryError
	[]byte("can't allocate memory"),     // torch: "DefaultCPUAllocator: can't allocate memory"
	[]byte("Cannot allocate memory"),    // ENOMEM from the OS
	[]byte("Insufficient memory"),       // OpenCV: "Failed to allocate ... Insufficient memory"
	[]byte("std::bad_alloc"),            // C++ extensions
	[]byte("failed to allocate memory"), // misc native libraries
}

// outputShowsMemoryError reports whether the end of output mentions an
// allocation failure. Only the tail is checked, since that's where the
// fatal error of a crashed program is printed.
func outputShowsMemoryError(output []byte) bool {
	const tailSize = 4096
	if len(output) > tailSize {
		output = output[len(output)-tailSize:]
	}
	for _, marker := range memoryErrorMarkers {
		if bytes.Contains(output, marker) {
			return true
		}
	}
	return false
}

// withAutoWall fills in the automatic wall-clock limit when none was given:
// max(4 × CPU limit, CPU limit + 4 s).
func withAutoWall(limit ExecLimit) ExecLimit {
	if limit.Time.Wall == 0 {
		limit.Time.Wall = max(limit.Time.CPU*4, limit.Time.CPU+4)
	}
	return limit
}

func toSandboxLimit(limit ExecLimit) sandbox.ExecLimit {
	return sandbox.ExecLimit{
		Time: sandbox.ExecLimitTime{
			CPU:  time.Duration(limit.Time.CPU * float64(time.Second)),
			Wall: time.Duration(limit.Time.Wall * float64(time.Second)),
		},
		Memory:     limit.Memory,
		Processes:  limit.Processes,
		CPUs:       limit.CPUs,
		OpenFiles:  limit.OpenFiles,
		OutputSize: limit.OutputSize,
	}
}
