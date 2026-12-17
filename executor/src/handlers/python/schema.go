package python

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/Oudwins/zog"

	"nextgen-ai-executor/executor/src/filecache"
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
	Memory     int           `zog:"memory" json:"memory"`           // bytes, all processes together
	Processes  int           `zog:"processes" json:"processes"`     // processes/threads
	CPUs       float64       `zog:"cpus" json:"cpus"`               // CPUs' worth of time at once
	OpenFiles  int           `zog:"open_files" json:"open_files"`   // file descriptors
	OutputSize int           `zog:"output_size" json:"output_size"` // bytes, per written file
}

// ExecFile is an input file from the file cache, placed in the case's working
// directory as Path. If it isn't cached, it is added from Base64 or URI (at
// most one is set; see package filesource).
type ExecFile struct {
	Path   string `zog:"path"`
	Sha256 string `zog:"sha256"`
	Base64 string `zog:"base64"`
	URI    string `zog:"uri"`
}

type ExecStdioCase struct {
	Input string     `zog:"input"`
	Files []ExecFile `zog:"files"`
	Limit ExecLimit  `zog:"limit"`
}

type ExecStdioSet struct {
	// "medium": cases run in batches inside one sandbox; "high": one sandbox per
	// case; "extra_high": one sandbox and a new interpreter per case.
	IsolationLevel string          `zog:"isolation_level"`
	Limit          ExecLimit       `zog:"limit"`
	Files          []ExecFile      `zog:"files"` // given to every case
	Cases          []ExecStdioCase `zog:"cases"`
}

type ExecUnitCase struct {
	Script string     `zog:"script"`
	Files  []ExecFile `zog:"files"`
	Limit  ExecLimit  `zog:"limit"`
}

type ExecUnitSet struct {
	// "low": one pytest run for the whole set; "medium": batches inside one
	// sandbox; "high": one sandbox per case; "extra_high": one sandbox and a
	// new interpreter per case.
	IsolationLevel string         `zog:"isolation_level"`
	Limit          ExecLimit      `zog:"limit"`
	Files          []ExecFile     `zog:"files"` // given to every case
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
	Cwd      string    `json:"cwd,omitempty"`   // stdio mode: working directory
	Name     string    `json:"name,omitempty"`  // unit mode
	Output   string    `json:"output"`
	Metadata string    `json:"metadata"`
	Limit    ExecLimit `json:"limit"`
	// AddressSpace is the case's RLIMIT_AS when it has no cgroup (bytes, -1 =
	// none; see sandbox.AddressSpaceLimit).
	AddressSpace int `json:"address_space"`
	// Marker is a file the case creates in the box (not by the runner, so not
	// sent to it); its existence is reported as caseOutcome.Marked.
	Marker string `json:"-"`
}

type batchConfig struct {
	Mode       string      `json:"mode"` // "stdio" or "unit"
	Submission string      `json:"submission"`
	PytestArgs []string    `json:"pytest_args,omitempty"` // unit mode: pytest's options, before the test
	Cases      []batchCase `json:"cases"`
	// MaxProcesses is the set's processes limit (for the number of helper
	// processes the runner may start).
	MaxProcesses int `json:"max_processes"`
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

// limitSchema validates a limit object. Missing fields get their default from
// df, except that with defaultRlimits false, the memory, processes, CPUs, open
// files and output size are left at 0 for finishLimits to fill in.
func limitSchema(what string, df ExecLimit, mx ExecLimit, defaultRlimits bool) *zog.StructSchema {
	intField := func(name string, df int, mx int) *zog.NumberSchema[int] {
		schema := zog.Int()
		if defaultRlimits {
			schema = schema.Default(df)
		}
		return schema.
			GT(0, zog.Message(fmt.Sprintf("%s %s limit must be positive", what, name))).
			LTE(mx, zog.Message(fmt.Sprintf("%s %s limit must be at most %d", what, name, mx)))
	}

	cpusField := zog.Float64()
	if defaultRlimits {
		cpusField = cpusField.Default(df.CPUs)
	}
	cpusField = cpusField.
		GT(0, zog.Message(fmt.Sprintf("%s CPUs limit must be positive", what))).
		LTE(mx.CPUs, zog.Message(fmt.Sprintf("%s CPUs limit must be at most %g", what, mx.CPUs)))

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
		"CPUs":       cpusField,
		"processes":  intField("processes", df.Processes, mx.Processes),
		"openFiles":  intField("open files", df.OpenFiles, mx.OpenFiles),
		"outputSize": intField("output size", df.OutputSize, mx.OutputSize),
	})
}

// reservedFileNames can't be used as input file names: in high isolation,
// input files sit in /box next to these (names starting with "__" are
// reserved too). /box is also pytest's rootdir there, so pytest's config
// files are reserved: pytest would read them as its configuration.
var reservedFileNames = []string{
	"submission.py", "submission_test.py", "conftest.py", "tests.json",
	"runner.py", "config.json", "report.json", ".config",
	"pytest.ini", ".pytest.ini", "pytest.toml", ".pytest.toml",
	"pyproject.toml", "tox.ini", "setup.cfg",
}

func validFileName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		len(name) <= 255 &&
		// ':' and '=' would break isolate's --dir=<in>=<out>:<options> syntax.
		!strings.ContainsAny(name, "/\\:=\x00") &&
		!strings.HasPrefix(name, "__") &&
		!slices.Contains(reservedFileNames, name)
}

// validURI reports whether s is empty or a URI with a scheme filesource
// supports. The rest is checked when the file is fetched.
func validURI(s string) bool {
	if s == "" {
		return true
	}
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "file" || u.Scheme == "http" || u.Scheme == "https")
}

// filesSchema validates a list of input files: valid, unique names and
// SHA-256 hashes.
func filesSchema() *zog.SliceSchema {
	return zog.Slice(zog.Struct(zog.Shape{
		"path": zog.String().
			Required(zog.Message("file path is required")).
			TestFunc(func(v *string, _ zog.Ctx) bool { return validFileName(*v) },
				zog.Message("file path must be a plain file name (no directories, no ':' or '='), not \"..\", not starting with \"__\" and not one of "+strings.Join(reservedFileNames, ", "))),
		"sha256": zog.String().
			Required(zog.Message("file sha256 is required")).
			TestFunc(func(v *string, _ zog.Ctx) bool { return filecache.ValidHash(*v) },
				zog.Message("file sha256 must be a SHA-256 hash in lower-case hex")),
		"base64": zog.String(),
		"URI": zog.String().
			TestFunc(func(v *string, _ zog.Ctx) bool { return validURI(*v) },
				zog.Message("file uri must be a file://, http:// or https:// URI")),
	}).TestFunc(
		func(val any, _ zog.Ctx) bool {
			f, ok := val.(*ExecFile)
			return !ok || f.Base64 == "" || f.URI == ""
		},
		zog.Message("a file can have base64 or uri, not both"),
	)).Max(
		Config.MaxFilesPerList,
		zog.Message(fmt.Sprintf("a set or case can have at most %d files", Config.MaxFilesPerList)),
	).TestFunc(
		func(val any, _ zog.Ctx) bool {
			files, ok := val.(*[]ExecFile)
			if !ok {
				return true
			}
			seen := make(map[string]bool, len(*files))
			for _, f := range *files {
				if seen[f.Path] {
					return false
				}
				seen[f.Path] = true
			}
			return true
		},
		zog.Message("file paths must be unique"),
	)
}

func casesSchema(caseSchema *zog.StructSchema) *zog.SliceSchema {
	return zog.Slice(caseSchema).Max(
		Config.MaxCasesPerSet,
		zog.Message(fmt.Sprintf("a set can have at most %d cases", Config.MaxCasesPerSet)),
	)
}

var execStdioSetSchema = zog.Struct(zog.Shape{
	"isolationLevel": zog.String().Default("medium").OneOf([]string{"medium", "high", "extra_high"}, zog.Message("invalid isolation level")),
	"limit":          limitSchema("stdio set", Config.Limit.Stdio.Default.Batch, Config.Limit.Stdio.Max.Batch, true),
	"files":          filesSchema(),
	"cases": casesSchema(zog.Struct(zog.Shape{
		"input": zog.String().Default(""),
		"files": filesSchema(),
		"limit": limitSchema("stdio case", Config.Limit.Stdio.Default.Isolated, Config.Limit.Stdio.Max.Isolated, false),
	})),
})

var execUnitSetSchema = zog.Struct(zog.Shape{
	"isolationLevel": zog.String().Default("low").OneOf([]string{"low", "medium", "high", "extra_high"}, zog.Message("invalid isolation level")),
	"limit":          limitSchema("unit set", Config.Limit.Unit.Default.Batch, Config.Limit.Unit.Max.Batch, true),
	"files":          filesSchema(),
	"cases": casesSchema(zog.Struct(zog.Shape{
		"files": filesSchema(),
		"script": zog.String().
			Required(zog.Message("test script is required")).
			TestFunc(func(v *string, _ zog.Ctx) bool { return strings.TrimSpace(*v) != "" }, zog.Message("test script must not be empty")),
		"limit": limitSchema("unit case", Config.Limit.Unit.Default.Isolated, Config.Limit.Unit.Max.Isolated, false),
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
