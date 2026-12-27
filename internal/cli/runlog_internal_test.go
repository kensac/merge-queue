package cli

import (
	"errors"
	"strings"
	"testing"
)

type refusing struct{ err error }

func (r refusing) Write([]byte) (int, error) { return 0, r.err }

func TestAFailedWriteToTheRunLogIsReported(t *testing.T) {
	t.Parallel()
	closed := errors.New("closed")
	for _, text := range []string{"plain\n", "##[error]x\n"} {
		written, err := commandFree{refusing{closed}}.Write([]byte(text))
		if written != 0 || !errors.Is(err, closed) || !strings.Contains(err.Error(), "run log") {
			t.Errorf("%q: written = %d, err = %v", text, written, err)
		}
	}
}
