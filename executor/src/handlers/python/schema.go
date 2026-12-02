package python

import (
	"fmt"
	"strings"

	"github.com/Oudwins/zog"
)

// ---------------------------------------------------------------------------
// Request types
//
// The `zog` tags are the JSON keys of the request. The keys of the zog.Shape
// schemas below are the Go field names with a lower-case first letter.

type ExecLimitTime struct {
	CPU  float64 `zog:"cpu" json:"cpu"`   // CPU time (user + system), seconds
	Wall float64 `zog:"wall" json:"wall"` // wall-clock time, seconds; 0 = auto
}

type ExecLimit struct {
	Time       ExecLimitTime `zog:"time" json:"time"`
	Memory     int           `zog:"memory" json:"memory"`           // bytes
	Processes  int           `zog:"processes" json:"processes"`     // processes/threads
	OpenFiles  int           `zog:"open_files" json:"open_files"`   // file descriptors
	OutputSize int           `zog:"output_size" json:"output_size"` // bytes, per written file
}

type ExecStdioCase struct {
	Input string    `zog:"input"`
	Limit ExecLimit `zog:"limit"`
}

type ExecStdioSet struct {
	// "medium": cases run in batches inside one sandbox; "high": one sandbox per case.
	IsolationLevel string          `zog:"isolation_level"`
	Limit          ExecLimit       `zog:"limit"`
	Cases          []ExecStdioCase `zog:"cases"`
}

type ExecUnitCase struct {
	Script string    `zog:"script"`
	Limit  ExecLimit `zog:"limit"`
}

type ExecUnitSet struct {
	// "low": one pytest run for the whole set; "medium": batches inside one
	// sandbox; "high": one sandbox per case.
	IsolationLevel string         `zog:"isolation_level"`
	Limit          ExecLimit      `zog:"limit"`
	Cases          []ExecUnitCase `zog:"cases"`
}

type ExecData struct {
	Version            string         `zog:"version"`
	Submission         string         `zog:"submission"`
	ColoredDiagnostics bool           `zog:"colored_diagnostics"`
	StdioSets          []ExecStdioSet `zog:"stdio_sets"`
	UnitSets           []ExecUnitSet  `zog:"unit_sets"`
}

// ---------------------------------------------------------------------------
// Response types

type ExecResultOutput struct {
	Output     string  `json:"output"`
	Status     string  `json:"status"`
	ExitCode   int     `json:"exit_code"`
	ExitSignal int     `json:"exit_signal"`
	Time       float64 `json:"time"`
	Memory     int     `json:"memory"`
}

type ExecResultTest struct {
	Output     string  `json:"output"`
	Passed     bool    `json:"passed"`
	Status     string  `json:"status"`
	ExitCode   int     `json:"exit_code"`
	ExitSignal int     `json:"exit_signal"`
	Time       float64 `json:"time"`
	Memory     int     `json:"memory"`
}

type ExecResult struct {
	StdioSets [][]ExecResultOutput `json:"stdio_sets"`
	UnitSets  [][]ExecResultTest   `json:"unit_sets"`
}

// ---------------------------------------------------------------------------
// Batch runner (helpers/python/batch_runner.py) configuration

type batchCase struct {
	Input    string    `json:"input,omitempty"` // stdio mode
	Name     string    `json:"name,omitempty"`  // unit mode
	Output   string    `json:"output"`
	Metadata string    `json:"metadata"`
	Limit    ExecLimit `json:"limit"`
}

type batchConfig struct {
	Mode       string      `json:"mode"` // "stdio" or "unit"
	Submission string      `json:"submission"`
	Cases      []batchCase `json:"cases"`
}

// ---------------------------------------------------------------------------
// pytest-json-report output (only the fields we use)

type pytestReportStage struct {
	Duration float64 `json:"duration"`
	Outcome  string  `json:"outcome"`
	LongRepr string  `json:"longrepr"`
}

type pytestReportTest struct {
	NodeId   string            `json:"nodeid"`
	Outcome  string            `json:"outcome"`
	Setup    pytestReportStage `json:"setup"`
	Call     pytestReportStage `json:"call"`
	Teardown pytestReportStage `json:"teardown"`
}

type pytestReport struct {
	ExitCode int                `json:"exitcode"`
	Tests    []pytestReportTest `json:"tests"`
}

// ---------------------------------------------------------------------------
// Validation schemas

func limitSchema(what string, df ExecLimit, mx ExecLimit) *zog.StructSchema {
	intField := func(name string, df int, mx int) *zog.NumberSchema[int] {
		return zog.Int().
			Default(df).
			GT(0, zog.Message(fmt.Sprintf("%s %s limit must be positive", what, name))).
			LTE(mx, zog.Message(fmt.Sprintf("%s %s limit must be at most %d", what, name, mx)))
	}

	return zog.Struct(zog.Shape{
		"time": zog.Struct(zog.Shape{
			"CPU": zog.Float64().
				Default(df.Time.CPU).
				GT(0, zog.Message(fmt.Sprintf("%s CPU time limit must be positive", what))).
				LTE(mx.Time.CPU, zog.Message(fmt.Sprintf("%s CPU time limit must be at most %g", what, mx.Time.CPU))),
			"wall": zog.Float64().
				Default(df.Time.Wall).
				GTE(0, zog.Message(fmt.Sprintf("%s wall-clock time limit must be positive, or zero for automatic", what))).
				LTE(mx.Time.Wall, zog.Message(fmt.Sprintf("%s wall-clock time limit must be at most %g", what, mx.Time.Wall))),
		}),
		"memory":     intField("memory", df.Memory, mx.Memory),
		"processes":  intField("processes", df.Processes, mx.Processes),
		"openFiles":  intField("open files", df.OpenFiles, mx.OpenFiles),
		"outputSize": intField("output size", df.OutputSize, mx.OutputSize),
	})
}

func casesSchema(caseSchema *zog.StructSchema) *zog.SliceSchema {
	return zog.Slice(caseSchema).Max(
		Config.MaxCasesPerSet,
		zog.Message(fmt.Sprintf("a set can have at most %d cases", Config.MaxCasesPerSet)),
	)
}

var execStdioSetSchema = zog.Struct(zog.Shape{
	"isolationLevel": zog.String().Default("medium").OneOf([]string{"medium", "high"}, zog.Message("invalid isolation level")),
	"limit":          limitSchema("stdio set", Config.Limit.Stdio.Default.Batch, Config.Limit.Stdio.Max.Batch),
	"cases": casesSchema(zog.Struct(zog.Shape{
		"input": zog.String().Default(""),
		"limit": limitSchema("stdio case", Config.Limit.Stdio.Default.Isolated, Config.Limit.Stdio.Max.Isolated),
	})),
})

var execUnitSetSchema = zog.Struct(zog.Shape{
	"isolationLevel": zog.String().Default("low").OneOf([]string{"low", "medium", "high"}, zog.Message("invalid isolation level")),
	"limit":          limitSchema("unit set", Config.Limit.Unit.Default.Batch, Config.Limit.Unit.Max.Batch),
	"cases": casesSchema(zog.Struct(zog.Shape{
		"script": zog.String().
			Required(zog.Message("test script is required")).
			TestFunc(func(v *string, _ zog.Ctx) bool { return strings.TrimSpace(*v) != "" }, zog.Message("test script must not be empty")),
		"limit": limitSchema("unit case", Config.Limit.Unit.Default.Isolated, Config.Limit.Unit.Max.Isolated),
	})),
})

var ExecDataSchema = zog.Struct(zog.Shape{
	"version":            zog.String().Required(zog.Message("version is required")).OneOf(Config.Versions, zog.Message("unsupported version")),
	"submission":         zog.String().Required(zog.Message("submission is required")),
	"coloredDiagnostics": zog.Bool().Default(false),
	"stdioSets":          zog.Slice(execStdioSetSchema),
	"unitSets":           zog.Slice(execUnitSetSchema),
}).TestFunc(
	func(val any, _ zog.Ctx) bool {
		data, ok := val.(*ExecData)
		return !ok || len(data.StdioSets)+len(data.UnitSets) <= Config.MaxSets
	},
	zog.Message(fmt.Sprintf("a request can have at most %d sets (stdio_sets and unit_sets combined)", Config.MaxSets)),
)
