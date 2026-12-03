package types

import (
	"errors"
	"strings"
)

// DefaultBuildContext is the docker build context used when an application
// has none configured: the repository root.
const DefaultBuildContext = "."

// maxBuildContextLength mirrors the request-layer cap on path fields.
const maxBuildContextLength = 512

// ErrInvalidBuildContext is returned by NormalizeBuildContext for a value
// that is not a plain relative directory inside the repository.
var ErrInvalidBuildContext = errors.New(
	"build context must be a relative path inside the repository, using only letters, digits, '.', '_', '-' and '/'",
)

// NormalizeBuildContext validates a user-supplied build context and returns
// its canonical form. The repository root ("", ".", "./") normalises to the
// empty string, so "not set" and "root" are stored the same way. Any other
// value loses its leading "./" and trailing "/".
//
// The value is interpolated into a committed GitHub Actions workflow and
// into the on-server build script, so it is restricted to a conservative
// character set and may not escape the repository ("..", absolute paths).
func NormalizeBuildContext(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if len(value) > maxBuildContextLength {
		return "", ErrInvalidBuildContext
	}
	if strings.HasPrefix(value, "/") {
		return "", ErrInvalidBuildContext
	}
	value = strings.TrimRight(value, "/")
	for strings.HasPrefix(value, "./") {
		value = strings.TrimPrefix(value, "./")
	}
	if value == "" || value == "." {
		return "", nil
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", ErrInvalidBuildContext
		}
		for _, r := range segment {
			if !isBuildContextRune(r) {
				return "", ErrInvalidBuildContext
			}
		}
	}
	return value, nil
}

// BuildContextOrDefault returns the build context to hand to the builder for
// a stored value. Empty or invalid values fall back to the repository root,
// so a bad row can never inject into a rendered workflow or script.
func BuildContextOrDefault(stored string) string {
	value, err := NormalizeBuildContext(stored)
	if err != nil || value == "" {
		return DefaultBuildContext
	}
	return value
}

func isBuildContextRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == '.', r == '_', r == '-':
		return true
	default:
		return false
	}
}
