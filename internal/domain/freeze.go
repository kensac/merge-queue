package domain

import (
	"fmt"
	"strings"
)

// Freeze is an open issue or pull request carrying the freeze label
// ([queue] freeze_label): while there is one, the queue lands nothing. It
// keeps testing, so it lands at once when the last freeze ends, by removing
// the label (`/queue unfreeze`) or closing the issue.
type Freeze struct {
	Issue IssueNumber
	Title string
}

// FreezeNote is the line a status comment adds while the queue is frozen.
func FreezeNote(freezes []Freeze) string {
	names := make([]string, len(freezes))
	for i, freeze := range freezes {
		names[i] = fmt.Sprintf("%s (%s)", freeze.Issue, freeze.Title)
	}
	return "The queue is frozen by " + strings.Join(names, ", ") +
		": it lands nothing until each is unfrozen (`/queue unfreeze` there) or closed."
}
