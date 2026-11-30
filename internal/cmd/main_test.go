package cmd

import (
	"os"
	"testing"

	"github.com/seznam/jailoc/internal/config"
)

// runCLIEnv makes the test binary run the real CLI instead of the tests, so a
// test can inspect a real invocation's stdout, stderr and exit status.
const runCLIEnv = "JAILOC_TEST_RUN_CLI"

// TestMain drops a developer's JAILOC_CONFIG so tests that isolate HOME
// never touch the real configuration file.
func TestMain(m *testing.M) {
	_ = os.Unsetenv(config.PathEnv) // cannot fail for a valid name
	if os.Getenv(runCLIEnv) != "" {
		if err := Execute("v9.9.9-test", "abc", "now"); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}
