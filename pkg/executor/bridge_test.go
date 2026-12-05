package executor

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/geaaru/tar-formers/pkg/specs"
)

type bridgeTestReader struct {
	*bytes.Reader
	close func() error
}

func (r bridgeTestReader) Close() error { return r.close() }

func bridgeTestArchive(t *testing.T, name, content string) []byte {
	t.Helper()
	var data bytes.Buffer
	w := tar.NewWriter(&data)
	if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, content); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func TestRunTaskBridgeMulti(t *testing.T) {
	bridge := NewTarFormers(specs.NewConfig(nil))
	var output bytes.Buffer
	bridge.SetWriter(&output)
	out := specs.NewSpecFile()
	out.Writer = specs.NewWriter()

	firstSpec := specs.NewSpecFile()
	firstSpec.Rename = []specs.RenameRule{{Source: "original", Dest: "renamed"}}
	filteredSpec := specs.NewSpecFile()
	filteredSpec.IgnoreFiles = []string{"renamed"}
	first := append(bridgeTestArchive(t, "original", "first"), []byte("trailing bytes")...)
	second := bridgeTestArchive(t, "original", "second")
	closed := false
	inputs := []BridgeInput{
		{Spec: filteredSpec, Open: func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(bridgeTestArchive(t, "renamed", "filtered"))), nil
		}},
		{Spec: firstSpec, Open: func() (io.ReadCloser, error) {
			reader := bytes.NewReader(first)
			return bridgeTestReader{reader, func() error {
				closed = true
				if reader.Len() != 0 {
					t.Error("first stream was not read through EOF")
				}
				return nil
			}}, nil
		}},
		{Spec: specs.NewSpecFile(), Open: func() (io.ReadCloser, error) {
			if !closed {
				t.Error("second stream opened before first stream closed")
			}
			return io.NopCloser(bytes.NewReader(second)), nil
		}},
		{Spec: specs.NewSpecFile(), Open: func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(bridgeTestArchive(t, "./renamed", "duplicate"))), nil
		}},
	}
	if err := bridge.RunTaskBridgeMulti(inputs, out); err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(&output)
	for _, want := range []struct{ name, content string }{{"renamed", "first"}, {"original", "second"}} {
		header, err := reader.Next()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(reader)
		if err != nil || header.Name != want.name || string(content) != want.content {
			t.Fatalf("got %q with content %q and error %v, want %q with content %q",
				header.Name, content, err, want.name, want.content)
		}
	}
	if _, err := reader.Next(); err != io.EOF {
		t.Fatalf("expected end of tar, got %v", err)
	}
}

func TestRunTaskBridgeMultiClosesFailedInput(t *testing.T) {
	bridge := NewTarFormers(specs.NewConfig(nil))
	bridge.SetWriter(io.Discard)
	out := specs.NewSpecFile()
	out.Writer = specs.NewWriter()

	closeErr := errors.New("producer failed")
	input := BridgeInput{Spec: specs.NewSpecFile(), Open: func() (io.ReadCloser, error) {
		return bridgeTestReader{bytes.NewReader([]byte(strings.Repeat("x", 30))), func() error {
			return closeErr
		}}, nil
	}}
	if err := bridge.RunTaskBridgeMulti([]BridgeInput{input}, out); !errors.Is(err, io.ErrUnexpectedEOF) ||
		!errors.Is(err, closeErr) {
		t.Fatalf("expected read and close errors, got %v", err)
	}
}
