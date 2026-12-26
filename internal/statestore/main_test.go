package statestore_test

import (
	"os"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/testutil"
)

// TestMain keeps git from reading the developer's configuration, once for
// the process, so the tests can run in parallel.
func TestMain(m *testing.M) {
	cleanup, err := testutil.IsolateProcess()
	if err != nil {
		panic(err)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}
