package cli

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
)

// The Actions runner reads workflow commands out of everything a step
// prints: a line that starts, after any space, with "::" (::add-mask::,
// ::error::, ::stop-commands::), and the older "##[command]" form wherever
// it is in a line (actions/runner, ActionCommand.TryParseV2 and TryParse).
// The queue issues none, but what it prints names things their authors
// chose: a conflicting path in git's output, a freezing issue's title, the
// user who commented.
//
// A line ends at a carriage return as well as a line feed, and the space is
// any Unicode space, as .NET reads and trims lines. Broken with a space, each
// form is the same to a reader and no command to the runner.
var (
	lineCommand   = regexp.MustCompile(`(^|[\r\n])([\s\v\x{85}\p{Z}]*)::`)
	inlineCommand = []byte("##[")
)

// commandFree writes to the run log so that the runner reads no workflow
// command in it. Every write is taken to start a line, as the logger's and
// the report's do.
type commandFree struct{ to io.Writer }

func (c commandFree) Write(text []byte) (int, error) {
	free := bytes.ReplaceAll(text, inlineCommand, []byte("## ["))
	free = lineCommand.ReplaceAll(free, []byte("${1}${2}: :"))
	if _, err := c.to.Write(free); err != nil {
		return 0, fmt.Errorf("writing to the run log: %w", err)
	}
	// What the caller gave was written, though not byte for byte.
	return len(text), nil
}
