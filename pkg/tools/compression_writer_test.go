package tools

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestPrepareTarWriterCreateFailure(t *testing.T) {
	opts := NewTarCompressionOpts(true)
	if err := PrepareTarWriter(filepath.Join(t.TempDir(), "missing", "data.tar"), opts); err == nil {
		t.Fatal("expected create failure")
	}
	if opts.FileWriter != nil || opts.CompressWriter != nil {
		t.Fatalf("writer references retained after failed create: %+v", opts)
	}
	opts.Close()
}

func TestPrepareTarWriterRejectsActiveReuse(t *testing.T) {
	opts := NewTarCompressionOpts(true)
	dir := t.TempDir()
	first := filepath.Join(dir, "first.tar")
	second := filepath.Join(dir, "second.tar")
	if err := os.WriteFile(second, []byte("do not truncate"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareTarWriter(first, opts); err != nil {
		t.Fatal(err)
	}
	original := opts.FileWriter
	closed := false
	t.Cleanup(func() {
		if !closed && opts.FileWriter != original {
			original.Close()
		}
		opts.Close()
	})
	if err := PrepareTarWriter(second, opts); err == nil {
		t.Fatal("expected preparation while active to fail")
	}
	if opts.FileWriter != original || opts.CompressWriter != nil {
		t.Fatal("active writer replaced")
	}
	data, err := os.ReadFile(second)
	if err != nil || string(data) != "do not truncate" {
		t.Fatalf("rejected destination changed: %q, %v", data, err)
	}
	if _, err := io.WriteString(opts.FileWriter, "original content"); err != nil {
		t.Fatal(err)
	}
	opts.Close()
	closed = true
	data, err = os.ReadFile(first)
	if err != nil || string(data) != "original content" {
		t.Fatalf("original data: %q, %v", data, err)
	}
}

// The wrapper buffers writes, so a failure from the underlying stream may be
// visible only during Close. It must not report a successful flush.
type failingTarOutput struct{}

func (failingTarOutput) Write(p []byte) (int, error) { return 0, io.ErrClosedPipe }

func TestNopCloseWriterPropagatesFlushError(t *testing.T) {
	writer := NewNopCloseWriter(bufio.NewWriter(failingTarOutput{}))
	if _, err := io.WriteString(writer, "pending output"); err != nil {
		t.Fatalf("unexpected buffered write error: %v", err)
	}
	if err := writer.Close(); err != io.ErrClosedPipe {
		t.Fatalf("expected flush error, got %v", err)
	}
}

type trackedTarWriter struct {
	io.Writer
	name   string
	closed *[]string
}

func (w *trackedTarWriter) Close() error {
	*w.closed = append(*w.closed, w.name)
	return nil
}

func TestTarCompressionOptsClose(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "compressed"}[compressed], func(t *testing.T) {
			var closed []string
			opts := NewTarCompressionOpts(true)
			opts.FileWriter = &trackedTarWriter{io.Discard, "file", &closed}
			expected := []string{"file"}
			if compressed {
				opts.CompressWriter = &trackedTarWriter{io.Discard, "compress", &closed}
				expected = []string{"compress", "file"}
			}
			opts.Close()
			opts.Close()
			if opts.FileWriter != nil || opts.CompressWriter != nil {
				t.Errorf("close should clear both writers: %+v", opts)
			}
			if !reflect.DeepEqual(closed, expected) {
				t.Fatalf("close sequence: got %v, want %v", closed, expected)
			}
		})
	}
}

func TestPrepareTarWriterRoundTripAndReuse(t *testing.T) {
	// Extension-driven modes are covered by the reader roundtrip. Exercise
	// explicit compression mode and reuse of the writer options after Close.
	opts := NewTarCompressionOpts(false)
	for _, mode := range []CompressionMode{None, Gzip, Zstd, Xz, Bzip2} {
		t.Run(string(mode), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "stream.tar")
			opts.Mode = mode
			if err := PrepareTarWriter(path, opts); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(opts.Close)
			if (opts.CompressWriter != nil) != (mode != None) {
				t.Fatalf("unexpected compressor state for %s", mode)
			}
			w := io.Writer(opts.FileWriter)
			if opts.CompressWriter != nil {
				w = opts.CompressWriter
			}
			if _, err := io.WriteString(w, "test tar content"); err != nil {
				t.Fatal(err)
			}
			opts.Close()
			if opts.FileWriter != nil || opts.CompressWriter != nil {
				t.Fatal("writer references retained after close")
			}
			readOpts := NewTarReaderCompressionOpts(false)
			readOpts.Mode = mode
			if err := PrepareTarReader(path, readOpts); err != nil {
				t.Fatal(err)
			}
			defer readOpts.Close()
			r := io.Reader(readOpts.FileReader)
			if readOpts.CompressReader != nil {
				r = readOpts.CompressReader
			}
			got, err := io.ReadAll(r)
			if err != nil || string(got) != "test tar content" {
				t.Fatalf("roundtrip got %q, %v", got, err)
			}
		})
	}
}
