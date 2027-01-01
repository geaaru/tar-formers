package executor

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	specs "github.com/geaaru/tar-formers/pkg/specs"
)

func newTestTarFormers() *TarFormers {
	cfg := specs.NewConfig(nil)
	cfg.GetLogging().Level = "error"
	return NewTarFormers(cfg)
}

// cancelReader cancels the context after the read of limit bytes.
type cancelReader struct {
	io.Reader
	cancel context.CancelFunc
	limit  int
	total  int
}

func (r *cancelReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if r.total += n; r.total >= r.limit {
		r.cancel()
	}
	return n, err
}

type cancelWriter struct {
	cancel context.CancelFunc
	limit  int
	total  int
}

func (w *cancelWriter) Write(p []byte) (int, error) {
	if w.total += len(p); w.total >= w.limit {
		w.cancel()
	}
	return len(p), nil
}

// The cancellation must stop the extraction in the middle of a file.
func TestRunTaskWithContextCancel(t *testing.T) {
	const size = 8 << 20
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	err := tw.WriteHeader(&tar.Header{Name: "big", Typeflag: tar.TypeReg,
		Mode: 0644, Size: size, Uid: os.Getuid(), Gid: os.Getgid()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(make([]byte, size)); err != nil {
		t.Fatal(err)
	}
	tw.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	in := &cancelReader{Reader: &archive, cancel: cancel, limit: size / 4}
	tf := newTestTarFormers()
	tf.SetReader(in)
	err = tf.RunTaskWithContext(ctx, specs.NewSpecFile(), t.TempDir())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if in.total > size/2 {
		t.Errorf("read %d bytes after the cancellation", in.total)
	}
}

func TestRunTaskWriterWithContextCancel(t *testing.T) {
	const size = 8 << 20
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "big"), make([]byte, size), 0644); err != nil {
		t.Fatal(err)
	}
	spec := specs.NewSpecFile()
	spec.Writer = specs.NewWriter()
	spec.Writer.AddDir(src)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &cancelWriter{cancel: cancel, limit: size / 4}
	tf := newTestTarFormers()
	tf.SetWriter(out)
	err := tf.RunTaskWriterWithContext(ctx, spec)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if out.total > size/2 {
		t.Errorf("written %d bytes after the cancellation", out.total)
	}

	// The same instance is reusable without a context.
	var full bytes.Buffer
	tf.SetWriter(&full)
	if err := tf.RunTaskWriter(spec); err != nil {
		t.Fatal(err)
	}
	if full.Len() < size {
		t.Errorf("incomplete archive: %d bytes", full.Len())
	}
}
