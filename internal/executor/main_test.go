package executor_test

import (
	"flag"
	"io"
	"log/slog"
	"os"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/testutil"
)

// TestMain keeps the executor's log out of the test output unless -v asks for
// everything, and keeps git from reading the developer's configuration.
func TestMain(m *testing.M) {
	flag.Parse()
	if !testing.Verbose() {
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	}
	cleanup, err := testutil.IsolateProcess()
	if err != nil {
		panic(err)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}
