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
	"build context must be a relative path inside the repository, using only letters, digits, '.', '_', '-' and '/', and must not start with '-'",
)

// defaultDockerfileName is the Dockerfile the builders look for when an
// application has no dockerfile_path configured.
const defaultDockerfileName = "Dockerfile"

// NormalizeBuildContext validates a user-supplied build context and returns
// its canonical form. The repository root ("", ".", "./") normalises to the
// empty string, so "not set" and "root" are stored the same way. Any other
// value loses its leading "./" and trailing "/".
//
// The value is interpolated into a committed GitHub Actions workflow and
// into the on-server build script, so it is restricted to a conservative
// character set and may not escape the repository ("..", absolute paths).
// A leading "-" is rejected because the value is passed to `docker build`
// and `nixpacks build` as a positional argument, where it would be read as
// an option ("-" alone means "read the context from stdin").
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
	if strings.HasPrefix(value, "-") {
		return "", ErrInvalidBuildContext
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

// ResolveBuildContext returns the build context to hand to the builder for a
// stored value. An unset value is the repository root. An invalid value is an
// error rather than a silent fallback: building from the root instead of the
// configured folder could succeed with the wrong contents, and the value must
// never reach a rendered workflow or script.
func ResolveBuildContext(stored string) (string, error) {
	value, err := NormalizeBuildContext(stored)
	if err != nil {
		return "", err
	}
	if value == "" {
		return DefaultBuildContext, nil
	}
	return value, nil
}

// DefaultDockerfilePath returns the Dockerfile path, relative to the
// repository root, used when an application has no dockerfile_path
// configured. It is the Dockerfile inside the build context, which is what
// `docker build <context>` picks on its own. Without a build context this is
// the repository-root Dockerfile, as before.
//
// buildContext is a value returned by ResolveBuildContext. An explicit
// dockerfile_path is not passed through here; it stays relative to the
// repository root.
func DefaultDockerfilePath(buildContext string) string {
	if buildContext == "" || buildContext == DefaultBuildContext {
		return defaultDockerfileName
	}
	return buildContext + "/" + defaultDockerfileName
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
