package python

import (
	"strings"

	"nextgen-ai-executor/executor/src/utils/env"
)

type ConfigPath struct {
	Python            string
	BatchRunner       string
	UnitTestModule    string
	UnitColorConfTest string
	// MatplotlibCache is an optional directory with a pre-built matplotlib
	// font cache (fontlist-*.json). Its files are copied into every sandbox's
	// MPLCONFIGDIR. Without it, matplotlib rebuilds the cache on every run,
	// which is slow and starts a thread (failing under a 1-process limit).
	MatplotlibCache string
}

// Input file modes (INPUT_FILE_MODE), see files.go.
const (
	InputFileModeMount = "mount"
	InputFileModeCopy  = "copy"
)

// Memory limits are limits on actual memory use, of all of a program's
// processes together (with control groups; see sandbox.ExecLimit). Pages a
// program inherits from a fork server or a batch runner don't count, only
// what it allocates or modifies itself. The CPUs limit is how many CPUs' worth
// of time a program's processes and threads get at once.
//
// Default CPU limits are high enough for typical code using the scientific
// packages (sets of up to ~10 cases): importing torchvision takes ~2.2 s of CPU
// time on its own, more when many cases compete for the CPU. Heavier code has
// to raise the limits. In a medium batch the set-level CPU limit only counts
// the batch runner itself (including the packages it pre-imports for the
// cases: 5-7 s for all of them), not the cases; its wall limit (auto: 4 × CPU)
// is what bounds the whole batch. The set-level memory, processes and CPUs
// limits apply to the whole batch: the runner and its cases together.

type ConfigLimitModes struct {
	Isolated ExecLimit // a single case (high isolation, or one case of a medium batch)
	Batch    ExecLimit // a whole set (low isolation) or one batch of cases (medium isolation)
}

type ConfigLimitKinds struct {
	Default ConfigLimitModes
	Max     ConfigLimitModes
}

type ConfigLimitTypes struct {
	Stdio ConfigLimitKinds
	Unit  ConfigLimitKinds
}

type ConfigType struct {
	Path     ConfigPath
	Versions []string
	// InputFileMode is how input files get into the sandbox: InputFileModeMount
	// or InputFileModeCopy.
	InputFileMode string
	// BatchSize is the maximum number of cases run together in one sandbox
	// (medium isolation).
	BatchSize int
	// MaxSets is the maximum number of stdio and unit sets, combined, in one request.
	MaxSets int
	// MaxCasesPerSet is the maximum number of cases in a single set.
	MaxCasesPerSet int
	// MaxFilesPerList is the maximum number of input files of a single set
	// or case.
	MaxFilesPerList int
	Limit           ConfigLimitTypes
}

const mib = 1024 * 1024

// matplotlibConfigDir is matplotlib's config directory, relative to the box.
const matplotlibConfigDir = ".config/matplotlib"

// sandboxEnv is set for every program run in the sandbox.
var sandboxEnv = map[string]string{
	// Math libraries start one thread per CPU by default. Threads count
	// towards the process limit, and idle worker threads spin and burn CPU
	// time, so keep them single-threaded.
	"OMP_NUM_THREADS":        "1",
	"OPENBLAS_NUM_THREADS":   "1",
	"MKL_NUM_THREADS":        "1",
	"NUMEXPR_NUM_THREADS":    "1",
	"VECLIB_MAXIMUM_THREADS": "1",
	"BLIS_NUM_THREADS":       "1",
	"OPENCV_FOR_THREADS_NUM": "1", // OpenCV's own thread pool (pip wheels; TBB builds ignore it)
	// The sandbox has no home directory by default; /box is the writable
	// working directory. matplotlib needs a writable config/cache directory
	// (pre-populated from ConfigPath.MatplotlibCache) and a non-interactive
	// backend.
	"HOME":         "/box",
	"MPLBACKEND":   "Agg",
	"MPLCONFIGDIR": "/box/" + matplotlibConfigDir,
}

var Config = ConfigType{
	Path: ConfigPath{
		Python:            env.GetEnvWithDefault("PYTHON_PATH", "/usr/bin/python{version}"),
		BatchRunner:       env.GetEnvWithDefault("PYTHON_BATCH_RUNNER_SCRIPT", "./helpers/python/batch_runner.py"),
		UnitTestModule:    env.GetEnvWithDefault("PYTHON_UNIT_TEST_MODULE_SCRIPT", "./helpers/python/unit_test_module.py"),
		UnitColorConfTest: env.GetEnvWithDefault("PYTHON_UNIT_COLOR_CONFTEST_SCRIPT", "./helpers/python/unit_color_conftest.py"),
		MatplotlibCache:   env.GetEnvWithDefault("PYTHON_MATPLOTLIB_CACHE_DIR", ""),
	},
	Versions: strings.Split(env.GetEnvWithDefault("PYTHON_AVAILABLE_VERSIONS", "3.13"), ","),
	InputFileMode: env.GetMappedEnvWithDefault("INPUT_FILE_MODE", InputFileModeMount, map[string]string{
		InputFileModeMount: InputFileModeMount,
		InputFileModeCopy:  InputFileModeCopy,
	}),
	BatchSize:       64,
	MaxSets:         16,
	MaxCasesPerSet:  1024,
	MaxFilesPerList: 64,
	Limit: ConfigLimitTypes{
		Stdio: ConfigLimitKinds{
			Default: ConfigLimitModes{
				Isolated: ExecLimit{
					Processes:  1,
					CPUs:       1,
					Time:       ExecLimitTime{CPU: 5, Wall: 0}, // Wall 0 = auto
					Memory:     512 * mib,
					OutputSize: 1 * mib,
					OpenFiles:  16,
				},
				Batch: ExecLimit{
					Processes:  128,
					CPUs:       8,
					Time:       ExecLimitTime{CPU: 10, Wall: 0},
					Memory:     4096 * mib,
					OutputSize: 4 * mib,
					OpenFiles:  512,
				},
			},
			Max: ConfigLimitModes{
				Isolated: ExecLimit{
					Processes:  4,
					CPUs:       4,
					Time:       ExecLimitTime{CPU: 15, Wall: 60},
					Memory:     8192 * mib,
					OutputSize: 16 * mib,
					OpenFiles:  64,
				},
				Batch: ExecLimit{
					Processes:  256,
					CPUs:       16,
					Time:       ExecLimitTime{CPU: 15, Wall: 60},
					Memory:     16384 * mib,
					OutputSize: 16 * mib,
					OpenFiles:  1024,
				},
			},
		},
		Unit: ConfigLimitKinds{
			Default: ConfigLimitModes{
				Isolated: ExecLimit{
					Processes:  1,
					CPUs:       1,
					Time:       ExecLimitTime{CPU: 5, Wall: 0},
					Memory:     512 * mib,
					OutputSize: 1 * mib,
					OpenFiles:  32,
				},
				Batch: ExecLimit{
					Processes:  128,
					CPUs:       8,
					Time:       ExecLimitTime{CPU: 10, Wall: 0},
					Memory:     4096 * mib,
					OutputSize: 4 * mib,
					OpenFiles:  512,
				},
			},
			Max: ConfigLimitModes{
				Isolated: ExecLimit{
					Processes:  4,
					CPUs:       4,
					Time:       ExecLimitTime{CPU: 15, Wall: 60},
					Memory:     8192 * mib,
					OutputSize: 16 * mib,
					OpenFiles:  64,
				},
				Batch: ExecLimit{
					Processes:  256,
					CPUs:       16,
					Time:       ExecLimitTime{CPU: 15, Wall: 60},
					Memory:     16384 * mib,
					OutputSize: 16 * mib,
					OpenFiles:  1024,
				},
			},
		},
	},
}
