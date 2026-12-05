package executor

import (
	"archive/tar"
	"os"
	"path/filepath"
	"testing"

	specs "github.com/geaaru/tar-formers/pkg/specs"
)

// An existing dangling symlink (for example a file of a previous
// installation) must be replaced and not fail with "file exists".
func TestCreateLinkOverDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "README")
	if err := os.Symlink("README.md", path); err != nil {
		t.Fatal(err)
	}

	cfg := specs.NewConfig(nil)
	cfg.GetLogging().Level = "error"
	tarformers := NewTarFormers(cfg)
	tarformers.Task = specs.NewSpecFile()
	tarformers.Task.BrokenLinksFatal = true

	for _, target := range []string{"README.md", "README.txt"} {
		err := tarformers.CreateLink(specs.Link{
			Path:     path,
			Linkname: target,
			Name:     "README",
			TypeFlag: tar.TypeSymlink,
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.Readlink(path)
		if err != nil {
			t.Fatal(err)
		}
		if got != target {
			t.Errorf("expected link to %s, got %s", target, got)
		}
	}
}
