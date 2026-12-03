package env

import (
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

func init() {
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Fatalf("failed to load environment variables from .env file. error: %v\n", err)
	}
}

func GetIntEnvWithDefault(key string, df int) int {
	env := os.Getenv(key)
	if env == "" {
		return df
	}

	val, err := strconv.Atoi(env)
	if err != nil {
		log.Fatalf("failed to parse int from env. value: %v. error: %v\n", env, err)
	}

	return val
}

// GetSizeEnvWithDefault parses a size in bytes. The value is a whole number,
// optionally followed by a binary unit: K, M, G or T (also written KB/KiB,
// MB/MiB, ...; all mean powers of 1024). For example "512M" or "10G".
func GetSizeEnvWithDefault(key string, df int64) int64 {
	env := os.Getenv(key)
	if env == "" {
		return df
	}

	size, err := ParseSize(env)
	if err != nil {
		log.Fatalf("failed to parse size from env. key: %v. value: %v. error: %v\n", key, env, err)
	}

	return size
}

// ParseSize parses a size as described in GetSizeEnvWithDefault.
func ParseSize(value string) (int64, error) {
	s := strings.ToUpper(strings.TrimSpace(value))
	s = strings.TrimSuffix(strings.TrimSuffix(s, "B"), "I")

	shift := 0
	if s != "" {
		switch s[len(s)-1] {
		case 'K':
			shift = 10
		case 'M':
			shift = 20
		case 'G':
			shift = 30
		case 'T':
			shift = 40
		}
		if shift > 0 {
			s = s[:len(s)-1]
		}
	}

	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", value)
	}
	if n < 0 || n > math.MaxInt64>>shift {
		return 0, fmt.Errorf("size %q is out of range", value)
	}
	return n << shift, nil
}

func GetDurationEnvWithDefault(key string, df time.Duration) time.Duration {
	env := os.Getenv(key)
	if env == "" {
		return df
	}

	duration, err := time.ParseDuration(env)
	if err != nil {
		log.Fatalf("failed to parse time duration from env. value: %v. error: %v\n", env, err)
	}

	return duration
}

func GetMappedEnvWithDefault[V any](key string, df V, m map[string]V) V {
	env := os.Getenv(key)
	if env == "" {
		return df
	}

	val, ok := m[env]
	if !ok {
		log.Fatalf("failed to map variable from env. value: %v", env)
	}

	return val
}

func GetEnvWithDefault(key string, df string) string {
	if env, ok := os.LookupEnv(key); !ok {
		return df
	} else {
		return env
	}
}
