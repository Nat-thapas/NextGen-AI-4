package filecache

import "nextgen-ai-executor/executor/src/utils/env"

type ConfigType struct {
	// Path is the cache directory. Files are stored as <Path>/<sha256>, and
	// uploads in progress under <Path>/.tmp. It survives restarts.
	Path string
	// MaxSize is the total size of all cached files. When an upload doesn't
	// fit, the least recently used files that no request is using are deleted.
	MaxSize int64
	// MaxFileSize is the maximum size of a single uploaded file.
	MaxFileSize int64
}

var Config = ConfigType{
	Path:        env.GetEnvWithDefault("FILE_CACHE_PATH", "/var/cache/nextgen-ai-executor/files"),
	MaxSize:     env.GetSizeEnvWithDefault("FILE_CACHE_MAX_SIZE", 10<<30),
	MaxFileSize: env.GetSizeEnvWithDefault("FILE_MAX_SIZE", 1<<30),
}
