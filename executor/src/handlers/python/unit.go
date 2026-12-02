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

// Unit sets put three things in the sandbox:
//
//   - submission.py: the submission, imported by the tests as `submission`;
//   - tests.json: a JSON list of the test scripts;
//   - submission_test.py: helpers/python/unit_test_module.py, which turns
//     script i into the pytest test function test_i.

// unitTestFiles returns the files needed to run the given test scripts.
func (e *execution) unitTestFiles(scripts []string) (map[string]sandbox.ExecFileContent, map[string]sandbox.ExecFilePath, error) {
	testsJSON, err := json.Marshal(scripts)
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

// runUnitSet runs all tests of a unit set in a single pytest process
// (low isolation). Only the set-level limit applies.
func (e *execution) runUnitSet(ctx context.Context, setIdx int, set ExecUnitSet) error {
	results := e.result.UnitSets[setIdx]
	setAll := func(r ExecResultTest) {
		for i := range results {
			results[i] = r
		}
	}

	scripts := make([]string, len(set.Cases))
	for i, c := range set.Cases {
		scripts[i] = c.Script
	}
	files, paths, err := e.unitTestFiles(scripts)
	if err != nil {
		logger.Logger.Error("handlers/python/unit: failed to serialize test scripts", "isolationLevel", "low", "error", err)
		setAll(ExecResultTest{Status: StatusIE})
		return nil
	}
	if e.data.ColoredDiagnostics {
		paths["conftest.py"] = sandbox.ExecFilePath{Path: Config.Path.UnitColorConfTest, Perm: 0644}
	}

	reportPath := filepath.Join(sandbox.Config.Path.Temp, uuid.NewString()+".json")
	defer func() {
		if err := os.Remove(reportPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			logger.Logger.Warn("handlers/python/unit: failed to delete temporary file", "isolationLevel", "low", "error", err, "reportPath", reportPath)
		}
	}()

	res, err := sandbox.Execute(ctx,
		[]string{
			e.pythonPath, "-IBu", "-m", "pytest",
			"-p", "no:cacheprovider",
			"--json-report", "--json-report-file=report.json",
			"--json-report-omit", "collectors", "log", "traceback", "streams", "warnings", "keywords",
			"submission_test.py",
		},
		sandbox.ExecOptions{
			StdioMode:         "file", // captured so the output limit can be detected
			Env:               e.env,
			InputFileContents: files,
			InputFilePaths:    paths,
			OutputFilePaths: map[string]sandbox.ExecFilePath{
				"report.json": {Path: reportPath, Perm: 0640},
			},
			Limit: toSandboxLimit(set.Limit),
		},
	)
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
	scripts := make([]string, 0, end-start)
	cases := make([]batchCase, 0, end-start)
	for i, c := range set.Cases[start:end] {
		scripts = append(scripts, c.Script)
		cases = append(cases, batchCase{Name: testName(i), Limit: c.Limit})
	}

	files, paths, err := e.unitTestFiles(scripts)
	if err != nil {
		logger.Logger.Error("handlers/python/unit: failed to serialize test scripts", "isolationLevel", "medium", "error", err)
		for i := start; i < end; i++ {
			e.result.UnitSets[setIdx][i] = ExecResultTest{Status: StatusIE}
		}
		return nil
	}

	outcomes, err := e.runBatch(ctx, "unit", set.Limit, cases, files, paths)
	if err != nil {
		return err
	}

	for i, o := range outcomes {
		e.result.UnitSets[setIdx][start+i] = ExecResultTest{
			Output:     string(o.Output),
			Passed:     o.Status == StatusOK,
			Status:     o.Status,
			ExitCode:   o.Meta.ExitCode,
			ExitSignal: o.Meta.ExitSignal,
			Time:       o.Meta.Time.CPU.Seconds(),
			Memory:     o.Meta.Memory,
		}
	}
	return nil
}

// runUnitCase runs one unit test in its own sandbox (high isolation).
func (e *execution) runUnitCase(ctx context.Context, setIdx int, caseIdx int, c ExecUnitCase) error {
	limit := withAutoWall(c.Limit)

	files, paths, err := e.unitTestFiles([]string{c.Script})
	if err != nil {
		logger.Logger.Error("handlers/python/unit: failed to serialize test script", "isolationLevel", "high", "error", err)
		e.result.UnitSets[setIdx][caseIdx] = ExecResultTest{Status: StatusIE}
		return nil
	}

	res, err := sandbox.Execute(ctx,
		[]string{e.pythonPath, "-IBu", "-m", "pytest", "-p", "no:cacheprovider", "submission_test.py"},
		sandbox.ExecOptions{
			StdioMode:         "file",
			Env:               e.env,
			InputFileContents: files,
			InputFilePaths:    paths,
			Limit:             toSandboxLimit(limit),
		},
	)
	if err != nil {
		if isFatal(ctx, err) {
			return err
		}
		logger.Logger.Error("handlers/python/unit: sandbox failed", "isolationLevel", "high", "error", err)
		e.result.UnitSets[setIdx][caseIdx] = ExecResultTest{Status: StatusIE}
		return nil
	}

	status := classify(res.Metadata, res.Output, limit)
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
