package service_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSubmodulesAreTidy verifies that api/ and sdk/ have no pending `go mod tidy`
// changes. The CI tidy job only checks the root module, so drift in either
// submodule would otherwise go unnoticed.
func TestSubmodulesAreTidy(t *testing.T) {
	t.Parallel()

	for _, modDir := range []string{"api", "sdk"} {
		t.Run(modDir, func(t *testing.T) {
			t.Parallel()

			cmd := exec.CommandContext(t.Context(), "go", "mod", "tidy", "-diff")
			cmd.Dir = modDir

			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s/go.mod or %s/go.sum needs `go mod tidy`:\n%s", modDir, modDir, string(out))
		})
	}
}

// TestSDKBuildsWithoutLocalReplace guards against the MVS trap where sdk/go.mod
// requires an older api module version than the symbols sdk/ actually calls.
// Inside this repository `replace github.com/easyp-tech/service/api => ../api`
// masks the mismatch, but external consumers ignore replace directives and fail
// to compile on `go get github.com/easyp-tech/service/sdk@latest`.
func TestSDKBuildsWithoutLocalReplace(t *testing.T) {
	t.Parallel()

	if os.Getenv("GOPROXY") == "off" {
		t.Skip("GOPROXY=off; skipping standalone sdk build check")
	}

	tmpDir := t.TempDir()

	entries, err := os.ReadDir("sdk")
	require.NoError(t, err)

	for _, entry := range entries {
		if !shouldCopySDKFile(entry) {
			continue
		}

		name := entry.Name()
		data, readErr := os.ReadFile(filepath.Join("sdk", name))
		require.NoError(t, readErr)

		if name == "go.mod" {
			data = stripLocalAPIReplace(data)
		}

		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, name), data, 0o600))
	}

	cmd := exec.CommandContext(t.Context(), "go", "build", "-mod=mod", "./...")
	cmd.Dir = tmpDir

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "sdk failed to build without local replace directive (bump require in sdk/go.mod):\n%s", string(out))
}

func shouldCopySDKFile(entry os.DirEntry) bool {
	if entry.IsDir() {
		return false
	}

	name := entry.Name()
	if name == "go.mod" || name == "go.sum" {
		return true
	}

	return strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
}

func stripLocalAPIReplace(data []byte) []byte {
	lines := strings.Split(string(data), "\n")
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "replace github.com/easyp-tech/service/api") {
			continue
		}
		filtered = append(filtered, line)
	}

	return []byte(strings.Join(filtered, "\n"))
}
