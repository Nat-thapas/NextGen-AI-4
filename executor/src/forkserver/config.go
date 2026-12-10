package forkserver

import (
	"time"

	"nextgen-ai-executor/executor/src/utils/env"
)

type ConfigType struct {
	// Enabled is PYTHON_FORK_SERVER: whether to start fork servers at all.
	Enabled bool
	// Script is the fork server (helpers/python/fork_server.py).
	Script string
	// Anchor is the anchor binary (helpers/anchor/anchor.c), which isolate
	// runs in the box in place of the program. It must be in a directory
	// visible inside the sandbox, such as /usr.
	Anchor string
	// StartTimeout is how long a fork server may take to import its
	// packages and report that it's ready.
	StartTimeout time.Duration
	// HugePages is PYTHON_FORK_SERVER_HUGE_PAGES: whether the zygotes collapse
	// their memory into transparent huge pages, which makes forking cheaper.
	HugePages bool
}

var Config = ConfigType{
	Enabled:      env.GetMappedEnvWithDefault("PYTHON_FORK_SERVER", true, map[string]bool{"on": true, "off": false}),
	Script:       env.GetEnvWithDefault("PYTHON_FORK_SERVER_SCRIPT", "./helpers/python/fork_server.py"),
	Anchor:       env.GetEnvWithDefault("PYTHON_FORK_SERVER_ANCHOR", "/usr/local/libexec/nextgen-ai-executor/anchor"),
	StartTimeout: env.GetDurationEnvWithDefault("PYTHON_FORK_SERVER_START_TIMEOUT", 120*time.Second),
	HugePages:    env.GetMappedEnvWithDefault("PYTHON_FORK_SERVER_HUGE_PAGES", true, map[string]bool{"on": true, "off": false}),
}

const (
	// maxFailures is how many times in a row a fork server may fail to start
	// or crash (or be found unhealthy) before it's disabled until restart.
	maxFailures = 5
	// stableAfter is how long a fork server must have been ready for its
	// failure count to be reset when it stops.
	stableAfter = 10 * time.Minute
	// maxNotStarted is how many jobs in a row a ready fork server may fail to
	// start before it's restarted (and probed again).
	maxNotStarted = 3
	// responseMargin is how long after its wall-clock limit a job may take
	// to report back before it's given up on.
	responseMargin = 30 * time.Second
	maxBackoff     = 30 * time.Second
)
