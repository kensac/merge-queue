// Package modulefiles holds the test that the module can be fetched: go
// install, go run and the module proxy zip every file in the repository, and
// refuse the whole module if one file's path is not allowed (an apostrophe in
// a golden file's name broke go install for v2.0.0).
package modulefiles
