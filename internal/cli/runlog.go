package cli

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"unicode"
)

// The Actions runner reads workflow commands out of everything a step
// prints: a line that starts, after any space, with "::" (::add-mask::,
// ::error::, ::stop-commands::), and the older "##[command]" form wherever
// it is in a line (actions/runner, ActionCommand.TryParseV2 and TryParse).
// The queue issues none, but what it prints names things their authors
// chose: a conflicting path in git's output, a freezing issue's title, the
// user who commented.
var (
	commandKey    = []byte("::")
	commandPrefix = []byte("##[")
	// Each with a space in it is the same to a reader and no command to the
	// runner.
	brokenCommandKey    = []byte(": :")
	brokenCommandPrefix = []byte("## [")
)

// commandFree writes to the run log so that the runner reads no workflow
// command in it. Every write is taken to start a line, as the logger's and
// the report's do.
type commandFree struct{ to io.Writer }

func (c commandFree) Write(text []byte) (int, error) {
	if !bytes.Contains(text, commandKey) && !bytes.Contains(text, commandPrefix) {
		return c.write(text)
	}
	lines := bytes.SplitAfter(bytes.ReplaceAll(text, commandPrefix, brokenCommandPrefix), []byte("\n"))
	for i, line := range lines {
		// The runner trims as .NET does, which is every Unicode space.
		rest := bytes.TrimLeftFunc(line, unicode.IsSpace)
		if bytes.HasPrefix(rest, commandKey) {
			indent := line[:len(line)-len(rest)]
			lines[i] = slices.Concat(indent, brokenCommandKey, rest[len(commandKey):])
		}
	}
	if _, err := c.write(bytes.Join(lines, nil)); err != nil {
		return 0, err
	}
	// What the caller gave was written, though not byte for byte.
	return len(text), nil
}

func (c commandFree) write(text []byte) (int, error) {
	written, err := c.to.Write(text)
	if err != nil {
		return written, fmt.Errorf("writing to the run log: %w", err)
	}
	return written, nil
}
