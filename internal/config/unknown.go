package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// unknownNames refuses every table and key the parser does not know, all at
// once, saying of each what was most likely meant: the known name it nearly
// spells, or the table that does have a key of that name. Tables are visited
// in the order of the reference, so one file is refused with the same words
// on every run.
func unknownNames(data map[string]any) error {
	var errs []error
	var sections []string
	for _, name := range slices.Sorted(maps.Keys(data)) {
		if slices.Contains(tableNames, name) {
			continue
		}
		if _, isTable := data[name].(map[string]any); isTable {
			sections = append(sections, fmt.Sprintf("%q", name)+didYouMean(name, tableNames))
			continue
		}
		// A key above the first [table] line belongs to no table.
		if owners := tablesWith(name); len(owners) > 0 {
			lines := "[" + strings.Join(owners, "] or [") + "]"
			errs = append(errs, errorf("%s is set outside any table: it is a %s key, so put it under a %s line",
				name, lines, lines))
		} else {
			errs = append(errs, errorf("%s is set outside any table: every key goes under its table's line, such as [checks]", name))
		}
	}
	if len(sections) > 0 {
		errs = append(errs, errorf("unknown sections: %s", strings.Join(sections, ", ")))
	}
	for _, name := range tableNames {
		raw, present := data[name]
		values, isTable := raw.(map[string]any)
		if present && !isTable {
			errs = append(errs, errorf("[%s] must be a table", name))
			continue
		}
		var unknown []string
		for _, key := range slices.Sorted(maps.Keys(values)) {
			if slices.Contains(known[name], key) {
				continue
			}
			described := fmt.Sprintf("%q", key)
			if owners := tablesWith(key); len(owners) > 0 {
				described += fmt.Sprintf(" (a [%s] key)", strings.Join(owners, "] and ["))
			} else {
				described += didYouMean(key, known[name])
			}
			unknown = append(unknown, described)
		}
		if len(unknown) > 0 {
			errs = append(errs, errorf("unknown keys in [%s]: %s", name, strings.Join(unknown, ", ")))
		}
	}
	return errors.Join(errs...)
}

// tablesWith is the tables that know a key of this name, in order.
func tablesWith(key string) []string {
	var owners []string
	for _, name := range slices.Sorted(maps.Keys(known)) {
		if slices.Contains(known[name], key) {
			owners = append(owners, name)
		}
	}
	return owners
}

// didYouMean is a parenthesis naming the candidate a name nearly spells, or
// "" when none is near.
func didYouMean(name string, candidates []string) string {
	if meant := nearest(name, candidates); meant != "" {
		return fmt.Sprintf(" (did you mean %q?)", meant)
	}
	return ""
}

// nearest is the candidate fewest edits from name, if fewer than half the
// longer one's letters differ: past that, more of the name is wrong than
// right, and a suggestion would be a guess. A tie goes to the first candidate.
func nearest(name string, candidates []string) string {
	best, bestDistance := "", 0
	for _, candidate := range candidates {
		distance := editDistance(strings.ToLower(name), candidate)
		if 2*distance >= max(len(name), len(candidate)) {
			continue
		}
		if best == "" || distance < bestDistance {
			best, bestDistance = candidate, distance
		}
	}
	return best
}

// editDistance is the Levenshtein distance between two names: the fewest
// letters inserted, deleted or replaced to turn one into the other.
func editDistance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := 1; i <= len(a); i++ {
		diagonal := row[0]
		row[0] = i
		for j := 1; j <= len(b); j++ {
			replaced := diagonal
			if a[i-1] != b[j-1] {
				replaced++
			}
			diagonal = row[j]
			row[j] = min(replaced, row[j]+1, row[j-1]+1)
		}
	}
	return row[len(b)]
}
