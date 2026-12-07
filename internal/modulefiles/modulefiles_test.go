package modulefiles_test

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/mod/module"
	modzip "golang.org/x/mod/zip"
)

// trackedFile is a file git tracks, as the module zip sees it.
type trackedFile struct{ root, path string }

func (f trackedFile) Path() string                 { return f.path }
func (f trackedFile) Lstat() (os.FileInfo, error)  { return os.Lstat(filepath.Join(f.root, f.path)) }
func (f trackedFile) Open() (io.ReadCloser, error) { return os.Open(filepath.Join(f.root, f.path)) }

func TestEveryTrackedFileCanBeInTheModuleZip(t *testing.T) {
	t.Parallel()
	root, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Skipf("not in a git checkout: %v", err)
	}
	dir := strings.TrimSpace(string(root))
	listed, err := exec.Command("git", "-C", dir, "ls-files", "-z").Output()
	if err != nil {
		t.Fatal(err)
	}
	var files []modzip.File
	for _, path := range strings.Split(strings.TrimRight(string(listed), "\x00"), "\x00") {
		if err := module.CheckFilePath(path); err != nil {
			t.Errorf("%v: go install would refuse the module; rename it", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, path)); err == nil {
			files = append(files, trackedFile{dir, path})
		}
	}
	checked, err := modzip.CheckFiles(files)
	if err != nil {
		t.Fatalf("the module zip would be refused: %v (invalid: %v)", err, checked.Invalid)
	}
}
