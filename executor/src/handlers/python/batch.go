package python

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/google/uuid"

	"nextgen-ai-executor/executor/src/sandbox"
	"nextgen-ai-executor/executor/src/utils/logger"
)

// caseOutcome is the result of one case of a batch.
type caseOutcome struct {
	Output []byte
	Meta   sandbox.ExecResultMeta
	Status string
	// Marked reports whether the case created its marker file (batchCase.Marker).
	Marked bool
}

// runBatch runs several cases in a single sandbox using the batch runner
// (medium isolation). The runner forks one process per case and writes an
// output file and an isolate-style metadata file for each.
//
// cases must have Input/Name and Limit set, and may have a Marker; output and
// metadata names are filled in here. files and paths are extra files to put in the sandbox, and
// inputs the cases' input files and working directories. sources is the code
// the batch runs, which picks the fork server.
//
// The returned error is non-nil only for fatal errors (see isFatal); sandbox
// failures are reported as StatusIE outcomes.
func (e *execution) runBatch(
	ctx context.Context,
	mode string,
	setLimit ExecLimit,
	cases []batchCase,
	files map[string]sandbox.ExecFileContent,
	paths map[string]sandbox.ExecFilePath,
	inputs *boxFiles,
	sources ...string,
) ([]caseOutcome, error) {
	outcomes := make([]caseOutcome, len(cases))
	allIE := func() []caseOutcome {
		for i := range outcomes {
			outcomes[i] = caseOutcome{Status: StatusIE}
		}
		return outcomes
	}

	tempFolder := filepath.Join(sandbox.Config.Path.Temp, uuid.NewString())
	defer func() {
		if err := os.RemoveAll(tempFolder); err != nil {
			logger.Logger.Warn("handlers/python/batch: failed to delete temporary folder", "mode", mode, "error", err, "tempFolder", tempFolder)
		}
	}()

	outputFiles := make(map[string]sandbox.ExecFilePath, len(cases)*2)
	for i := range cases {
		cases[i].Output = "__" + strconv.Itoa(i) + "__output__"
		cases[i].Metadata = "__" + strconv.Itoa(i) + "__metadata__"
		cases[i].Limit = withAutoWall(cases[i].Limit)
		outputFiles[cases[i].Output] = sandbox.ExecFilePath{Path: filepath.Join(tempFolder, cases[i].Output), Perm: 0644}
		outputFiles[cases[i].Metadata] = sandbox.ExecFilePath{Path: filepath.Join(tempFolder, cases[i].Metadata), Perm: 0644}
		if cases[i].Marker != "" {
			outputFiles[cases[i].Marker] = sandbox.ExecFilePath{Path: filepath.Join(tempFolder, cases[i].Marker), Perm: 0644}
		}
	}

	// The runner's own limits: each case process inherits the runner's
	// selector file descriptor, so allow one more open file per case.
	runnerCases := make([]batchCase, len(cases))
	copy(runnerCases, cases)
	caseLimits := make([]sandbox.ExecLimit, len(cases))
	for i := range runnerCases {
		runnerCases[i].Limit.OpenFiles++
		runnerCases[i].AddressSpace = sandbox.AddressSpaceLimit(cases[i].Limit.Memory)
		caseLimits[i] = toSandboxLimit(cases[i].Limit)
	}

	config := batchConfig{Mode: mode, Submission: "submission.py", Cases: runnerCases, MaxProcesses: setLimit.Processes}
	env := e.env
	if mode == "unit" {
		config.PytestArgs = pytestOptions
		env = e.unitEnv
	}
	configJSON, err := json.Marshal(config)
	if err != nil {
		logger.Logger.Error("handlers/python/batch: failed to serialize runner config", "mode", mode, "error", err)
		return allIE(), nil
	}

	inputFiles := maps.Clone(files)
	if inputFiles == nil {
		inputFiles = map[string]sandbox.ExecFileContent{}
	}
	inputFiles["submission.py"] = sandbox.ExecFileContent{Content: []byte(e.data.Submission), Perm: 0644}
	inputFiles["config.json"] = sandbox.ExecFileContent{Content: configJSON, Perm: 0644}

	runnerPaths := inputPaths(paths)
	runnerPaths[batchRunnerName] = sandbox.ExecFilePath{Path: Config.Path.BatchRunner, Perm: 0644}

	options := sandbox.ExecOptions{
		Env:               env,
		InputFileContents: inputFiles,
		InputFilePaths:    runnerPaths,
		OutputFilePaths:   outputFiles,
		Limit:             toSandboxLimit(setLimit),
		CaseLimits:        caseLimits,
		MainCPUOnly:       true,
	}
	inputs.apply(&options)

	res, err := sandbox.Execute(ctx, e.pythonCommand(&options, []string{batchRunnerName}, mode == "unit", sources...), options)
	if err != nil {
		if isFatal(ctx, err) {
			return nil, err
		}
		logger.Logger.Error("handlers/python/batch: sandbox failed", "mode", mode, "error", err)
		return allIE(), nil
	}

	// If the runner itself was stopped before every case finished, the
	// unfinished cases have no metadata. When that was because the batch hit
	// its set-level limit, report that limit; otherwise (the runner crashed,
	// or was killed by a case) it's an internal error.
	unfinishedStatus := classify(res.Metadata, nil, setLimit)
	if unfinishedStatus == StatusOK || unfinishedStatus == StatusRE {
		unfinishedStatus = StatusIE
	}

	for i, c := range cases {
		output, _ := os.ReadFile(filepath.Join(tempFolder, c.Output))
		meta, err := sandbox.ParseMetadata(filepath.Join(tempFolder, c.Metadata))
		if err != nil {
			if unfinishedStatus == StatusIE {
				logger.Logger.Error("handlers/python/batch: case did not finish",
					"mode", mode, "case", i, "error", err, "runnerStatus", res.Metadata.Status, "runnerMessage", res.Metadata.Message, "isolateOutput", string(res.IsolateOutput))
			}
			outcomes[i] = caseOutcome{Output: output, Status: unfinishedStatus}
			continue
		}
		if res.Cases != nil {
			// The case's own cgroup: all its processes, without the pages it
			// shares with the runner.
			meta.Time.CPU = res.Cases[i].CPU
			meta.Memory = res.Cases[i].Memory
			meta.OOMKilled = res.Cases[i].OOMKilled
		}
		if res.Metadata.OOMKilled && meta.ExitSignal == int(syscall.SIGKILL) && !meta.Killed {
			// A case killed by the OOM killer for the whole batch's memory
			// limit (the set's).
			meta.OOMKilled = true
		}
		outcomes[i] = caseOutcome{Output: output, Meta: meta, Status: classify(meta, output, c.Limit)}
		if c.Marker != "" {
			_, err := os.Stat(filepath.Join(tempFolder, c.Marker))
			outcomes[i].Marked = err == nil
		}
	}

	return outcomes, nil
}
