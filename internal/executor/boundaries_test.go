package executor_test

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// internalPackages is the import path every package of this module starts
// with.
const internalPackages = "github.com/kensac/merge-queue/v2/internal/"

// executorMayImport are the packages of this module the executor is built
// on: the domain, which decides, and the commands a comment is parsed into.
// What it reads and writes it reaches through the ports in ports.go.
var executorMayImport = []string{"commands", "domain"}

// The executor knows its adapters only as ports (docs/design.md,
// Structure), so each can be replaced, as the tests replace the clock and
// the store. What a port promises (an error to tell apart, a type) belongs
// to the domain, which the executor and every adapter already share.
func TestTheExecutorReachesItsAdaptersOnlyThroughItsPorts(t *testing.T) {
	t.Parallel()
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	sources = slices.DeleteFunc(sources, func(name string) bool { return strings.HasSuffix(name, "_test.go") })
	if len(sources) == 0 {
		t.Fatal("no source file to check")
	}
	for _, name := range sources {
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			imported, internal := strings.CutPrefix(path, internalPackages)
			if internal && !slices.Contains(executorMayImport, imported) {
				t.Errorf("%s imports internal/%s: the executor reaches its adapters only through its ports", name, imported)
			}
		}
	}
}
