// Package auth implements optional API key authentication.
//
// Clients send one of the configured keys as "Authorization: Bearer <key>".
// Keys come from API_KEYS (comma-separated) and/or API_KEYS_FILE (one per
// line; blank lines and lines starting with # are ignored). AUTH=on|off turns
// authentication on or off; by default it is on when any key is configured.
package auth

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"

	"nextgen-ai-executor/executor/src/utils/env"
	"nextgen-ai-executor/executor/src/utils/response"
)

// minKeyLength is the minimum length of an API key, so that keys can't be
// guessed.
const minKeyLength = 32

type ConfigType struct {
	Enabled bool
	// keyHashes are the SHA-256 hashes of the keys. Comparing hashes takes
	// the same time whatever the length of the key sent.
	keyHashes [][sha256.Size]byte
}

var Config ConfigType

// Init reads the configuration. It must be called once before Middleware.
func Init() error {
	var keys []string
	for k := range strings.SplitSeq(os.Getenv("API_KEYS"), ",") {
		if k = strings.TrimSpace(k); k != "" {
			keys = append(keys, k)
		}
	}
	if path := os.Getenv("API_KEYS_FILE"); path != "" {
		fileKeys, err := readKeysFile(path)
		if err != nil {
			return err
		}
		keys = append(keys, fileKeys...)
	}

	enabled := env.GetMappedEnvWithDefault("AUTH", len(keys) > 0, map[string]bool{"on": true, "off": false})
	Config = ConfigType{Enabled: enabled}
	if !enabled {
		return nil
	}
	if len(keys) == 0 {
		return fmt.Errorf("AUTH is on but no API keys are configured (set API_KEYS or API_KEYS_FILE)")
	}
	for i, k := range keys {
		if len(k) < minKeyLength {
			return fmt.Errorf("API key #%d is shorter than %d characters", i+1, minKeyLength)
		}
		Config.keyHashes = append(Config.keyHashes, sha256.Sum256([]byte(k)))
	}
	return nil
}

func readKeysFile(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read API_KEYS_FILE: %w", err)
	}
	defer f.Close()
	var keys []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			keys = append(keys, line)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to read API_KEYS_FILE: %w", err)
	}
	return keys, nil
}

// Middleware rejects requests without a valid API key with 401, except for
// the paths in public (any method). It runs before the body is read, so
// rejected uploads aren't received. It does nothing when auth is off.
func Middleware(public ...string) fiber.Handler {
	return func(c fiber.Ctx) error {
		if !Config.Enabled || slices.Contains(public, c.Path()) {
			return c.Next()
		}
		if !valid(c.Get(fiber.HeaderAuthorization)) {
			c.Set(fiber.HeaderWWWAuthenticate, `Bearer realm="executor"`)
			return response.Error(c, fiber.StatusUnauthorized, "a valid API key is required: send it as \"Authorization: Bearer <key>\"")
		}
		return c.Next()
	}
}

func valid(header string) bool {
	scheme, key, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(key)))
	match := 0
	for _, h := range Config.keyHashes {
		match |= subtle.ConstantTimeCompare(sum[:], h[:])
	}
	return match == 1
}
