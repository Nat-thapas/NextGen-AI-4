package python

import (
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
// Limits are enforced by the OS (rlimits), so a program that hits one usually
// just fails (e.g. Python raises MemoryError). The memory and output checks
// are therefore heuristics: a failed run that came close to its memory limit
// is MLE, and a failed run whose output reached its output limit is OLE.
func classify(meta sandbox.ExecResultMeta, outputLen int, limit ExecLimit) string {
	memoryThreshold := min(limit.Memory*8/10, limit.Memory-2*mib)
	failed := meta.ExitCode != 0

	switch {
	case meta.Status == "XX":
		return StatusIE
	case meta.Status == "TO" ||
		(limit.Time.Real > 0 && meta.Time.Real.Seconds() > limit.Time.Real) ||
		(limit.Time.Wall > 0 && meta.Time.Wall.Seconds() > limit.Time.Wall):
		return StatusTLE
	case limit.Memory > 0 && (meta.Memory > limit.Memory || failed && meta.Memory > memoryThreshold):
		return StatusMLE
	case limit.OutputSize > 0 && failed && outputLen >= limit.OutputSize:
		return StatusOLE
	case meta.ExitSignal != 0 || failed:
		return StatusRE
	default:
		return StatusOK
	}
}

// withAutoWall fills in the automatic wall-clock limit when none was given:
// max(4 × CPU limit, CPU limit + 4 s).
func withAutoWall(limit ExecLimit) ExecLimit {
	if limit.Time.Wall == 0 {
		limit.Time.Wall = max(limit.Time.Real*4, limit.Time.Real+4)
	}
	return limit
}

func toSandboxLimit(limit ExecLimit) sandbox.ExecLimit {
	return sandbox.ExecLimit{
		Time: sandbox.ExecLimitTime{
			Real: time.Duration(limit.Time.Real * float64(time.Second)),
			Wall: time.Duration(limit.Time.Wall * float64(time.Second)),
		},
		Memory:     limit.Memory,
		Processes:  limit.Processes,
		OpenFiles:  limit.OpenFiles,
		OutputSize: limit.OutputSize,
	}
}
