package executor

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	specs "github.com/geaaru/tar-formers/pkg/specs"
)

func fifoArchive(t *testing.T, mode int64) []byte {
	t.Helper()
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	err := tw.WriteHeader(&tar.Header{
		Name:     "run/fifo",
		Typeflag: tar.TypeFifo,
		Mode:     mode,
		Uid:      os.Getuid(),
		Gid:      os.Getgid(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func extractBytes(t *testing.T, data []byte, spec *specs.SpecFile, dir string) error {
	t.Helper()
	cfg := specs.NewConfig(nil)
	cfg.GetLogging().Level = "error"
	tarformers := NewTarFormers(cfg)
	tarformers.SetReader(bytes.NewReader(data))
	return tarformers.RunTask(spec, dir)
}

func fifoInfo(t *testing.T, file string, perm os.FileMode) uint64 {
	t.Helper()
	info, err := os.Lstat(file)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("expected a FIFO, got %s", info.Mode())
	}
	if info.Mode().Perm() != perm {
		t.Errorf("expected mode %o, got %o", perm, info.Mode().Perm())
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

// A FIFO entry must be created on extraction. A FIFO already available on the
// target is kept, because a running process could have it open: only the
// owner and the permissions are updated.
func TestExtractFifo(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "run", "fifo")

	if err := extractBytes(t, fifoArchive(t, 0620), specs.NewSpecFile(), dir); err != nil {
		t.Fatal(err)
	}
	inode := fifoInfo(t, file, 0620)

	if err := extractBytes(t, fifoArchive(t, 0600), specs.NewSpecFile(), dir); err != nil {
		t.Fatal(err)
	}
	if fifoInfo(t, file, 0600) != inode {
		t.Error("the existing FIFO was replaced")
	}
}

// Another type of file is replaced by the FIFO. A link is replaced and not
// followed.
func TestExtractFifoOverOtherFiles(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "run", "fifo")
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "run"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, create := range map[string]func() error{
		"regular": func() error { return os.WriteFile(file, []byte("x"), 0644) },
		"symlink": func() error { return os.Symlink(outside, file) },
	} {
		if err := os.RemoveAll(file); err != nil {
			t.Fatal(err)
		}
		if err := create(); err != nil {
			t.Fatal(err)
		}
		if err := extractBytes(t, fifoArchive(t, 0620), specs.NewSpecFile(), dir); err != nil {
			t.Fatalf("%s: %s", name, err)
		}
		fifoInfo(t, file, 0620)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "data" {
		t.Errorf("the target of the link was modified: %q %v", data, err)
	}
}

// A tree with a FIFO must be archived without blocking on it and extracted
// with the FIFO, twice over the same target.
func TestFifoRoundTrip(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "regular"), []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(src, "spool"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(src, "spool", "trigger"), 0622); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(src, "spool", "trigger"), 0622); err != nil {
		t.Fatal(err)
	}

	cfg := specs.NewConfig(nil)
	cfg.GetLogging().Level = "error"
	writer := NewTarFormers(cfg)
	var archive bytes.Buffer
	writer.SetWriter(&archive)
	spec := specs.NewSpecFile()
	spec.Writer = specs.NewWriter()
	spec.Writer.AddDir(src)
	spec.RenamePath = []specs.RenameRule{{Source: src, Dest: "."}}
	if err := writer.RunTaskWriter(spec); err != nil {
		t.Fatal(err)
	}

	dst := t.TempDir()
	for i := 0; i < 2; i++ {
		if err := extractBytes(t, archive.Bytes(), specs.NewSpecFile(), dst); err != nil {
			t.Fatalf("extraction %d: %s", i+1, err)
		}
	}
	fifoInfo(t, filepath.Join(dst, "spool", "trigger"), 0622)
	f, err := os.Open(filepath.Join(dst, "regular"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if data, err := io.ReadAll(f); err != nil || string(data) != "hello" {
		t.Errorf("unexpected content %q %v", data, err)
	}
}
