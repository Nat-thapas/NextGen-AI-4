package python

import (
	"context"
	"strconv"

	"nextgen-ai-executor/executor/src/sandbox"
	"nextgen-ai-executor/executor/src/utils/logger"
)

// runStdioCase runs one stdio case in its own sandbox (high isolation).
func (e *execution) runStdioCase(ctx context.Context, setIdx int, caseIdx int, c ExecStdioCase) error {
	limit := withAutoWall(c.Limit)

	res, err := sandbox.Execute(ctx, []string{e.pythonPath, "-IBu", "submission.py"}, sandbox.ExecOptions{
		Stdin:     []byte(c.Input),
		StdioMode: "file",
		Env:       e.env,
		InputFileContents: map[string]sandbox.ExecFileContent{
			"submission.py": {Content: []byte(e.data.Submission), Perm: 0644},
		},
		InputFilePaths: inputPaths(nil),
		Limit:          toSandboxLimit(limit),
	})
	if err != nil {
		if isFatal(ctx, err) {
			return err
		}
		logger.Logger.Error("handlers/python/stdio: sandbox failed", "isolationLevel", "high", "error", err)
		e.result.StdioSets[setIdx][caseIdx] = ExecResultOutput{Status: StatusIE}
		return nil
	}

	e.result.StdioSets[setIdx][caseIdx] = ExecResultOutput{
		Output:     string(res.Output),
		Status:     classify(res.Metadata, res.Output, limit),
		ExitCode:   res.Metadata.ExitCode,
		ExitSignal: res.Metadata.ExitSignal,
		Time:       res.Metadata.Time.CPU.Seconds(),
		Memory:     res.Metadata.Memory,
	}
	return nil
}

// runStdioBatch runs cases [start, end) of a stdio set in one sandbox
// (medium isolation).
func (e *execution) runStdioBatch(ctx context.Context, setIdx int, set ExecStdioSet, start int, end int) error {
	cases := make([]batchCase, 0, end-start)
	files := make(map[string]sandbox.ExecFileContent, end-start)
	for i, c := range set.Cases[start:end] {
		inputName := "__" + strconv.Itoa(i) + "__input__"
		files[inputName] = sandbox.ExecFileContent{Content: []byte(c.Input), Perm: 0644}
		cases = append(cases, batchCase{Input: inputName, Limit: c.Limit})
	}

	outcomes, err := e.runBatch(ctx, "stdio", set.Limit, cases, files, nil)
	if err != nil {
		return err
	}

	for i, o := range outcomes {
		e.result.StdioSets[setIdx][start+i] = ExecResultOutput{
			Output:     string(o.Output),
			Status:     o.Status,
			ExitCode:   o.Meta.ExitCode,
			ExitSignal: o.Meta.ExitSignal,
			Time:       o.Meta.Time.CPU.Seconds(),
			Memory:     o.Meta.Memory,
		}
	}
	return nil
}
