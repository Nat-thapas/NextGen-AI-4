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
}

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
	// BatchSize is the maximum number of cases run together in one sandbox
	// (medium isolation).
	BatchSize int
	// MaxSets is the maximum number of stdio and unit sets, combined, in one request.
	MaxSets int
	// MaxCasesPerSet is the maximum number of cases in a single set.
	MaxCasesPerSet int
	Limit          ConfigLimitTypes
}

const mib = 1024 * 1024

var Config = ConfigType{
	Path: ConfigPath{
		Python:            env.GetEnvWithDefault("PYTHON_PATH", "/usr/bin/python{version}"),
		BatchRunner:       env.GetEnvWithDefault("PYTHON_BATCH_RUNNER_SCRIPT", "./helpers/python/batch_runner.py"),
		UnitTestModule:    env.GetEnvWithDefault("PYTHON_UNIT_TEST_MODULE_SCRIPT", "./helpers/python/unit_test_module.py"),
		UnitColorConfTest: env.GetEnvWithDefault("PYTHON_UNIT_COLOR_CONFTEST_SCRIPT", "./helpers/python/unit_color_conftest.py"),
	},
	Versions:       strings.Split(env.GetEnvWithDefault("PYTHON_AVAILABLE_VERSIONS", "3.12"), ","),
	BatchSize:      64,
	MaxSets:        16,
	MaxCasesPerSet: 1024,
	Limit: ConfigLimitTypes{
		Stdio: ConfigLimitKinds{
			Default: ConfigLimitModes{
				Isolated: ExecLimit{
					Processes:  1,
					Time:       ExecLimitTime{Real: 1, Wall: 0}, // Wall 0 = auto
					Memory:     32 * mib,
					OutputSize: 1 * mib,
					OpenFiles:  4,
				},
				Batch: ExecLimit{
					Processes:  128,
					Time:       ExecLimitTime{Real: 5, Wall: 0},
					Memory:     128 * mib,
					OutputSize: 4 * mib,
					OpenFiles:  512,
				},
			},
			Max: ConfigLimitModes{
				Isolated: ExecLimit{
					Processes:  4,
					Time:       ExecLimitTime{Real: 15, Wall: 60},
					Memory:     256 * mib,
					OutputSize: 16 * mib,
					OpenFiles:  16,
				},
				Batch: ExecLimit{
					Processes:  256,
					Time:       ExecLimitTime{Real: 15, Wall: 60},
					Memory:     256 * mib,
					OutputSize: 16 * mib,
					OpenFiles:  1024,
				},
			},
		},
		Unit: ConfigLimitKinds{
			Default: ConfigLimitModes{
				Isolated: ExecLimit{
					Processes:  1,
					Time:       ExecLimitTime{Real: 1, Wall: 0},
					Memory:     128 * mib, // pytest alone needs ~40 MiB RSS and more address space
					OutputSize: 1 * mib,
					OpenFiles:  12,
				},
				Batch: ExecLimit{
					Processes:  128,
					Time:       ExecLimitTime{Real: 5, Wall: 0},
					Memory:     128 * mib,
					OutputSize: 4 * mib,
					OpenFiles:  512,
				},
			},
			Max: ConfigLimitModes{
				Isolated: ExecLimit{
					Processes:  4,
					Time:       ExecLimitTime{Real: 15, Wall: 60},
					Memory:     256 * mib,
					OutputSize: 16 * mib,
					OpenFiles:  16,
				},
				Batch: ExecLimit{
					Processes:  256,
					Time:       ExecLimitTime{Real: 15, Wall: 60},
					Memory:     256 * mib,
					OutputSize: 16 * mib,
					OpenFiles:  1024,
				},
			},
		},
	},
}
