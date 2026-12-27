package domain_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// impure are the standard packages the domain may not import: files, the
// environment and processes, the network, logging, randomness, and what
// only waiting or running at once needs. Deciding needs none of them; a
// reconcile's reads and writes are the executor's, through its ports.
var impure = []string{
	"bufio", "context", "crypto/rand", "embed", "flag", "io", "io/fs", "log", "log/slog", "math/rand",
	"math/rand/v2", "net", "net/http", "os", "os/exec", "os/signal", "runtime", "sync", "sync/atomic", "syscall",
}

// clockReads are the functions of package time that read the clock or wait
// on it. The domain is told the time (Snapshot.Now, or a time passed in).
var clockReads = []string{"After", "AfterFunc", "NewTicker", "NewTimer", "Now", "Since", "Sleep", "Tick", "Until"}

// The domain decides and does no I/O (docs/design.md, Structure): the same
// State and Snapshot always make the same Plan, which is what lets a golden
// plan stand for a decision.
func TestTheDomainIsPure(t *testing.T) {
	t.Parallel()
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	sources = slices.DeleteFunc(sources, func(name string) bool { return strings.HasSuffix(name, "_test.go") })
	if len(sources) == 0 {
		t.Fatal("no source file to check")
	}
	files := token.NewFileSet()
	for _, name := range sources {
		file, err := parser.ParseFile(files, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			// A standard package's first element has no dot.
			if first, _, _ := strings.Cut(path, "/"); strings.Contains(first, ".") {
				t.Errorf("%s imports %s: the domain imports only the standard library", name, path)
			}
			if slices.Contains(impure, path) {
				t.Errorf("%s imports %s: the domain does no I/O", name, path)
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if of, ok := selector.X.(*ast.Ident); ok && of.Name == "time" && slices.Contains(clockReads, selector.Sel.Name) {
				t.Errorf("%s: time.%s reads the clock: the domain is told the time",
					files.Position(selector.Pos()), selector.Sel.Name)
			}
			return true
		})
	}
}
