package sandbox

import (
	"path/filepath"
	"strings"
	"time"

	"nextgen-ai-executor/executor/src/utils/env"
)

type ConfigConcurrency struct {
	Limit int
}

type ConfigPath struct {
	Isolate   string
	BoxesRoot string
	// ExtraDirs are extra isolate directory rules (passed as --dir=<rule>),
	// e.g. "/etc" or "/opt/data=/srv/data:maybe".
	ExtraDirs []string
	Temp      string
	Metadata  string
	Stdin     string
	Stdout    string
}

type ConfigTimeoutIsolate struct {
	Init    time.Duration
	Exec    time.Duration
	Cleanup time.Duration
}

type ConfigTimeout struct {
	WaitDelay   time.Duration
	BoxWait     time.Duration
	Isolate     ConfigTimeoutIsolate
	WallDefault time.Duration
}

type ConfigType struct {
	Concurrency ConfigConcurrency
	Path        ConfigPath
	Timeout     ConfigTimeout
	// Cgroup is ISOLATE_CGROUP: whether sandboxes are limited and measured
	// with control groups (see cgroup.go). Off is for development only.
	Cgroup bool
}

var Config = ConfigType{
	Concurrency: ConfigConcurrency{
		Limit: env.GetIntEnvWithDefault("CONCURRENT_EXEC_LIMIT", 16),
	},
	Path: ConfigPath{
		Isolate:   env.GetEnvWithDefault("ISOLATE_PATH", "/usr/local/bin/isolate"),
		BoxesRoot: env.GetEnvWithDefault("ISOLATE_BOXES_ROOT", "/var/local/lib/isolate/"),
		ExtraDirs: splitList(env.GetEnvWithDefault("ISOLATE_EXTRA_DIRS", "")),
		Temp:      env.GetEnvWithDefault("TEMP_PATH", "/tmp/nextgen-ai-executor"),
		Metadata:  filepath.Join(env.GetEnvWithDefault("TEMP_PATH", "/tmp/nextgen-ai-executor"), "__metadata__"),
		Stdin:     "__stdin__",
		Stdout:    "__stdout__",
	},
	Timeout: ConfigTimeout{
		WaitDelay: env.GetDurationEnvWithDefault("EXEC_WAIT_DELAY", 5*time.Second),
		BoxWait:   env.GetDurationEnvWithDefault("ISOLATE_BOX_WAIT_TIMEOUT", 60*time.Second),
		Isolate: ConfigTimeoutIsolate{
			Init:    env.GetDurationEnvWithDefault("ISOLATE_INIT_TIMEOUT", 5*time.Second),
			Exec:    env.GetDurationEnvWithDefault("ISOLATE_EXEC_TIMEOUT", 5*time.Second),
			Cleanup: env.GetDurationEnvWithDefault("ISOLATE_CLEANUP_TIMEOUT", 5*time.Second),
		},
		WallDefault: 300 * time.Second,
	},
	Cgroup: env.GetMappedEnvWithDefault("ISOLATE_CGROUP", true, map[string]bool{"on": true, "off": false}),
}

// splitList splits a comma-separated list, dropping empty entries.
func splitList(value string) []string {
	var items []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}
