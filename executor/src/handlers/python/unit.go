package python

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"nextgen-ai-executor/executor/src/sandbox"
	"nextgen-ai-executor/executor/src/utils/logger"
)

// Unit sets put these things in the sandbox:
//
//   - submission.py: the submission, imported by the tests as `submission`;
//   - tests.json: a JSON list of the tests (unitTest);
//   - in medium and high isolation, each test's marker file, created by the
//     test once its script has run (see finishedStatus);
//   - submission_test.py: helpers/python/unit_test_module.py, which turns
//     test i into the pytest test function test_i.

// unitTest is one entry of tests.json.
type unitTest struct {
	Script string `json:"script"`
	// Cwd is the test's working directory, relative to the box ("" = the box
	// itself). The test changes into it before importing the submission, and
	// back afterwards.
	Cwd string `json:"cwd,omitempty"`
	// Marker is a file, relative to the box, that the test creates once its
	// script has run without raising (medium and high isolation; see
	// finishedStatus).
	Marker string `json:"marker,omitempty"`
}

// markerName is the marker file of test i of a medium batch.
func markerName(i int) string { return fmt.Sprintf("__%d__passed__", i) }

// finishedStatus adjusts the status of a medium or high unit test, which is
// judged by its process's exit code: a test that exited with 0 without
// creating its marker file stopped before its script finished (e.g. the code
// called os._exit(0)), so it didn't pass.
func finishedStatus(status string, marked bool) string {
	if status == StatusOK && !marked {
		return StatusRE
	}
	return status
}

// unitTestFiles returns the files needed to run the given tests.
func (e *execution) unitTestFiles(tests []unitTest) (map[string]sandbox.ExecFileContent, map[string]sandbox.ExecFilePath, error) {
	testsJSON, err := json.Marshal(tests)
	if err != nil {
		return nil, nil, err
	}
	files := map[string]sandbox.ExecFileContent{
		"submission.py": {Content: []byte(e.data.Submission), Perm: 0644},
		"tests.json":    {Content: testsJSON, Perm: 0644},
	}
	paths := inputPaths(map[string]sandbox.ExecFilePath{
		"submission_test.py": {Path: Config.Path.UnitTestModule, Perm: 0644},
	})
	return files, paths, nil
}

func testName(i int) string { return fmt.Sprintf("test_%d", i) }

// batchRunnerName is the batch runner's file name in the box (in medium
// batches, and in low sets, where it pre-imports and runs pytest).
const batchRunnerName = "runner.py"

// pytestOptions are the options every unit test's pytest run gets, before its
// arguments. Besides the cache (nothing to reuse between runs), they disable
// built-in plugins that unit tests can't use: test functions take no
// arguments, so no test can request a fixture (monkeypatch, tmpdir, recwarn
// and subtests only provide fixtures), and nothing uses the rest. (legacypath
// stays: pytest-json-report uses its Session.fspath.) Each plugin costs time in every pytest run, to register its hooks
// and look for fixtures: these took ~3 ms. pytest.MonkeyPatch, pytest.warns
// and the like still work, as they don't need their plugin. Unknown names are
// ignored, so older pytest versions are fine.
var pytestOptions = []string{
	"-p", "no:cacheprovider",
	"-p", "no:pastebin", "-p", "no:junitxml", "-p", "no:doctest",
	"-p", "no:setuponly", "-p", "no:setupplan", "-p", "no:stepwise",
	"-p", "no:unittest", "-p", "no:debugging",
	"-p", "no:monkeypatch", "-p", "no:tmpdir", "-p", "no:recwarn", "-p", "no:subtests",
}

// unitEnvVars are added to the sandbox environment of unit sets. Without
// plugin auto-loading, pytest doesn't scan every installed distribution for
// plugins (entry points) and doesn't load the installed ones, which took
// ~11 ms per pytest run. low sets load pytest-json-report explicitly. (The
// variable works with every pytest version, unlike --disable-plugin-autoload.)
var unitEnvVars = map[string]string{"PYTEST_DISABLE_PLUGIN_AUTOLOAD": "1"}

// unitSources returns the code of a unit set's cases: the submission and the
// test scripts.
func unitSources(submission string, cases []ExecUnitCase) []string {
	sources := make([]string, 0, len(cases)+1)
	sources = append(sources, submission)
	for _, c := range cases {
		sources = append(sources, c.Script)
	}
	return sources
}

// runUnitSet runs all tests of a unit set in a single pytest process
// (low isolation), after pre-importing the heavy packages the code imports.
// Only the set-level limit applies.
func (e *execution) runUnitSet(ctx context.Context, setIdx int, set ExecUnitSet) error {
	results := e.result.UnitSets[setIdx]
	setAll := func(r ExecResultTest) {
		for i := range results {
			results[i] = r
		}
	}

	tests := make([]unitTest, len(set.Cases))
	inputs := newBoxFiles()
	for i, c := range set.Cases {
		tests[i] = unitTest{Script: c.Script, Cwd: caseDir(i)}
		inputs.add(caseDir(i), mergeFiles(set.Files, c.Files))
	}
	files, paths, err := e.unitTestFiles(tests)
	if err != nil {
		logger.Logger.Error("handlers/python/unit: failed to serialize test scripts", "isolationLevel", "low", "error", err)
		setAll(ExecResultTest{Status: StatusIE})
		return nil
	}
	// The batch runner pre-imports the heavy packages the code imports, then
	// runs pytest in its own process (see helpers/python/batch_runner.py).
	paths[batchRunnerName] = sandbox.ExecFilePath{Path: Config.Path.BatchRunner, Perm: 0644}
	if e.data.ColoredDiagnostics {
		paths["conftest.py"] = sandbox.ExecFilePath{Path: Config.Path.UnitColorConfTest, Perm: 0644}
	}

	reportPath := filepath.Join(sandbox.Config.Path.Temp, uuid.NewString()+".json")
	defer func() {
		if err := os.Remove(reportPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			logger.Logger.Warn("handlers/python/unit: failed to delete temporary file", "isolationLevel", "low", "error", err, "reportPath", reportPath)
		}
	}()

	options := sandbox.ExecOptions{
		StdioMode:         "file", // captured so the output limit can be detected
		Env:               e.unitEnv,
		InputFileContents: files,
		InputFilePaths:    paths,
		OutputFilePaths: map[string]sandbox.ExecFilePath{
			"report.json": {Path: reportPath, Perm: 0640},
		},
		Limit: toSandboxLimit(set.Limit),
	}
	inputs.apply(&options)

	argv := []string{batchRunnerName, "pytest"}
	argv = append(argv, pytestOptions...)
	argv = append(argv,
		"-p", "pytest_jsonreport.plugin", // not auto-loaded (see unitEnvVars)
		"--json-report", "--json-report-file=report.json",
		"--json-report-omit", "collectors", "log", "traceback", "streams", "warnings", "keywords",
		"submission_test.py",
	)
	res, err := sandbox.Execute(ctx, e.pythonCommand(&options, argv, true, unitSources(e.data.Submission, set.Cases)...), options)
	if err != nil {
		if isFatal(ctx, err) {
			return err
		}
		logger.Logger.Error("handlers/python/unit: sandbox failed", "isolationLevel", "low", "error", err)
		setAll(ExecResultTest{Status: StatusIE})
		return nil
	}

	// pytest exits with 1 when any test fails, so RE is expected here; only
	// limits and internal errors apply to the whole set. The output covers
	// every test, so it's only used for the output limit here; memory errors
	// are attributed to individual tests below.
	status := classify(res.Metadata, nil, set.Limit)
	if status == StatusRE && len(res.Output) >= set.Limit.OutputSize {
		status = StatusOLE
	}
	if status != StatusOK && status != StatusRE {
		setAll(ExecResultTest{Status: status, Memory: res.Metadata.Memory})
		return nil
	}

	content, err := os.ReadFile(reportPath)
	report := pytestReport{}
	if err == nil {
		err = json.Unmarshal(content, &report)
	}
	if err != nil {
		logger.Logger.Error("handlers/python/unit: failed to read pytest report", "isolationLevel", "low", "error", err, "pytestOutput", string(res.Output))
		setAll(ExecResultTest{Status: StatusIE})
		return nil
	}

	byName := make(map[string]pytestReportTest, len(report.Tests))
	for _, t := range report.Tests {
		byName[strings.TrimPrefix(t.NodeId, "submission_test.py::")] = t
	}

	for i := range set.Cases {
		t, ok := byName[testName(i)]
		if !ok {
			logger.Logger.Error("handlers/python/unit: test missing from pytest report", "isolationLevel", "low", "test", testName(i), "pytestOutput", string(res.Output))
			results[i] = ExecResultTest{Status: StatusIE}
			continue
		}

		r := ExecResultTest{
			Passed: t.Outcome == "passed",
			Status: StatusOK,
			Time:   t.Setup.Duration + t.Call.Duration + t.Teardown.Duration,
			// All tests share one process, so this is the whole set's peak memory.
			Memory: res.Metadata.Memory,
		}
		if !r.Passed {
			var outputs []string
			for _, stage := range []pytestReportStage{t.Setup, t.Call, t.Teardown} {
				if stage.LongRepr != "" {
					outputs = append(outputs, stage.LongRepr)
				}
			}
			r.Output = strings.TrimLeft(strings.Join(outputs, "\n\n"), "\n")
			r.Status = StatusRE
			if outputShowsMemoryError([]byte(r.Output)) {
				r.Status = StatusMLE
			}
			r.ExitCode = 1
		}
		results[i] = r
	}
	return nil
}

// runUnitBatch runs cases [start, end) of a unit set in one sandbox, one
// pytest process per case (medium isolation).
func (e *execution) runUnitBatch(ctx context.Context, setIdx int, set ExecUnitSet, start int, end int) error {
	tests := make([]unitTest, 0, end-start)
	cases := make([]batchCase, 0, end-start)
	inputs := newBoxFiles()
	for i, c := range set.Cases[start:end] {
		tests = append(tests, unitTest{Script: c.Script, Cwd: caseDir(i), Marker: markerName(i)})
		inputs.add(caseDir(i), mergeFiles(set.Files, c.Files))
		cases = append(cases, batchCase{Name: testName(i), Limit: c.Limit, Marker: markerName(i)})
	}

	files, paths, err := e.unitTestFiles(tests)
	if err != nil {
		logger.Logger.Error("handlers/python/unit: failed to serialize test scripts", "isolationLevel", "medium", "error", err)
		for i := start; i < end; i++ {
			e.result.UnitSets[setIdx][i] = ExecResultTest{Status: StatusIE}
		}
		return nil
	}

	outcomes, err := e.runBatch(ctx, "unit", set.Limit, cases, files, paths, inputs, unitSources(e.data.Submission, set.Cases[start:end])...)
	if err != nil {
		return err
	}

	for i, o := range outcomes {
		status := finishedStatus(o.Status, o.Marked)
		e.result.UnitSets[setIdx][start+i] = ExecResultTest{
			Output:     string(o.Output),
			Passed:     status == StatusOK,
			Status:     status,
			ExitCode:   o.Meta.ExitCode,
			ExitSignal: o.Meta.ExitSignal,
			Time:       o.Meta.Time.CPU.Seconds(),
			Memory:     o.Meta.Memory,
		}
	}
	return nil
}

// runUnitCase runs one unit test in its own sandbox (high and extra_high
// isolation), with a fork server if forkServer is set and one is ready.
func (e *execution) runUnitCase(ctx context.Context, setIdx int, caseIdx int, set ExecUnitSet, c ExecUnitCase, forkServer bool) error {
	limit := withAutoWall(c.Limit)

	const marker = "__passed__"
	files, paths, err := e.unitTestFiles([]unitTest{{Script: c.Script, Marker: marker}})
	if err != nil {
		logger.Logger.Error("handlers/python/unit: failed to serialize test script", "isolationLevel", "high", "error", err)
		e.result.UnitSets[setIdx][caseIdx] = ExecResultTest{Status: StatusIE}
		return nil
	}

	markerPath := filepath.Join(sandbox.Config.Path.Temp, uuid.NewString()+".passed")
	defer func() {
		if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			logger.Logger.Warn("handlers/python/unit: failed to delete temporary file", "isolationLevel", "high", "error", err, "markerPath", markerPath)
		}
	}()

	options := sandbox.ExecOptions{
		StdioMode:         "file",
		Env:               e.unitEnv,
		InputFileContents: files,
		InputFilePaths:    paths,
		OutputFilePaths: map[string]sandbox.ExecFilePath{
			marker: {Path: markerPath, Perm: 0640},
		},
		Limit: toSandboxLimit(limit),
	}
	inputs := newBoxFiles()
	inputs.add("", mergeFiles(set.Files, c.Files))
	inputs.apply(&options)

	argv := append(append([]string{"-m", "pytest"}, pytestOptions...), "submission_test.py")
	command := append([]string{e.pythonPath, "-IBu"}, argv...)
	if forkServer {
		command = e.pythonCommand(&options, argv, true, e.data.Submission, c.Script)
	}
	res, err := sandbox.Execute(ctx, command, options)
	if err != nil {
		if isFatal(ctx, err) {
			return err
		}
		logger.Logger.Error("handlers/python/unit: sandbox failed", "isolationLevel", set.IsolationLevel, "error", err)
		e.result.UnitSets[setIdx][caseIdx] = ExecResultTest{Status: StatusIE}
		return nil
	}

	_, statErr := os.Stat(markerPath)
	status := finishedStatus(classify(res.Metadata, res.Output, limit), statErr == nil)
	e.result.UnitSets[setIdx][caseIdx] = ExecResultTest{
		Output:     string(res.Output),
		Passed:     status == StatusOK,
		Status:     status,
		ExitCode:   res.Metadata.ExitCode,
		ExitSignal: res.Metadata.ExitSignal,
		Time:       res.Metadata.Time.CPU.Seconds(),
		Memory:     res.Metadata.Memory,
	}
	return nil
}
