package tools

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type trackedTarReader struct {
	io.Reader
	name   string
	closed *[]string
}

func (r *trackedTarReader) Close() error {
	*r.closed = append(*r.closed, r.name)
	return nil
}

func TestTarReaderCompressionOptsClose(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "compressed"}[compressed], func(t *testing.T) {
			var closed []string
			opts := NewTarReaderCompressionOpts(true)
			opts.FileReader = &trackedTarReader{strings.NewReader(""), "file", &closed}
			expected := []string{"file"}
			if compressed {
				opts.CompressReader = &trackedTarReader{strings.NewReader(""), "compress", &closed}
				expected = []string{"compress", "file"}
			}
			opts.Close()
			opts.Close()
			if opts.FileReader != nil || opts.CompressReader != nil {
				t.Errorf("close should clear both readers: %+v", opts)
			}
			if !reflect.DeepEqual(closed, expected) {
				t.Fatalf("close sequence: got %v, want %v", closed, expected)
			}
		})
	}
}

func TestPrepareTarReaderMalformedCompressedFileReleasesReaders(t *testing.T) {
	for _, ext := range []string{".gz", ".xz"} {
		t.Run(ext, func(t *testing.T) {
			malformed := filepath.Join(t.TempDir(), "bad"+ext)
			if err := os.WriteFile(malformed, []byte("not a compressed stream"), 0600); err != nil {
				t.Fatal(err)
			}
			opts := NewTarReaderCompressionOpts(true)
			if err := PrepareTarReader(malformed, opts); err == nil {
				t.Fatal("expected malformed stream to fail")
			}
			if opts.FileReader != nil || opts.CompressReader != nil {
				t.Fatalf("failed preparation retained readers: %+v", opts)
			}
			opts.Close()
			plain := filepath.Join(t.TempDir(), "valid.tar")
			if err := os.WriteFile(plain, []byte("content"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := PrepareTarReader(plain, opts); err != nil {
				t.Fatal(err)
			}
			if opts.CompressReader != nil {
				t.Fatal("stale compression reader")
			}
			got, err := io.ReadAll(opts.FileReader)
			if err != nil || string(got) != "content" {
				t.Fatalf("read after failed prepare: %q, %v", got, err)
			}
			opts.Close()
		})
	}
}

func TestPrepareTarReaderRoundTripAndReuse(t *testing.T) {
	opts := NewTarReaderCompressionOpts(true)
	for _, ext := range []string{".tar", ".gz", ".zst", ".xz", ".bz2"} {
		t.Run(ext, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "data"+ext)
			writerOpts := NewTarCompressionOpts(true)
			if err := PrepareTarWriter(path, writerOpts); err != nil {
				t.Fatal(err)
			}
			writer := io.Writer(writerOpts.FileWriter)
			if writerOpts.CompressWriter != nil {
				writer = writerOpts.CompressWriter
			}
			if _, err := io.WriteString(writer, "some useful tar stream data"); err != nil {
				t.Fatal(err)
			}
			writerOpts.Close()
			if err := PrepareTarReader(path, opts); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(opts.Close)
			if (opts.CompressReader != nil) != (ext != ".tar") {
				t.Fatalf("unexpected compression reader state for %s", ext)
			}
			// Preparing the same options again without closing must not replace
			// the live readers (and cause the original descriptors to leak).
			if err := PrepareTarReader(path, opts); err == nil {
				t.Fatal("expected preparation while active to fail")
			}
			reader := io.Reader(opts.FileReader)
			if opts.CompressReader != nil {
				reader = opts.CompressReader
			}
			got, err := io.ReadAll(reader)
			if err != nil || string(got) != "some useful tar stream data" {
				t.Fatalf("read got %q, %v", got, err)
			}
			opts.Close()
			if opts.FileReader != nil || opts.CompressReader != nil {
				t.Fatal("readers retained after close")
			}
		})
	}
}

func TestPrepareTarReaderMissingFile(t *testing.T) {
	opts := NewTarReaderCompressionOpts(true)
	if err := PrepareTarReader(filepath.Join(t.TempDir(), "missing.tar"), opts); err == nil {
		t.Fatal("expected missing file error")
	}
	if opts.FileReader != nil || opts.CompressReader != nil {
		t.Fatalf("reader references retained after missing file: %+v", opts)
	}
	opts.Close()
}
