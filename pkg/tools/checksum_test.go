package tools

import (
	"crypto/md5"
	"crypto/sha256"
	"crypto/sha512"
	"fmt"
	"io"
	"strings"
	"testing"

	"golang.org/x/crypto/blake2b"
)

const checksumTestContent = "tar-formers hashes content"

func TestFileHashesWriterDefault(t *testing.T) {
	w := NewFileHashesWriter()
	if _, err := io.Copy(w, strings.NewReader(checksumTestContent)); err != nil {
		t.Fatal(err)
	}

	data := []byte(checksumTestContent)
	if w.Size() != int64(len(data)) {
		t.Errorf("expected size %d, got %d", len(data), w.Size())
	}
	if w.MD5() != fmt.Sprintf("%x", md5.Sum(data)) {
		t.Errorf("wrong md5 %s", w.MD5())
	}
	if w.Sha512() != fmt.Sprintf("%x", sha512.Sum512(data)) {
		t.Errorf("wrong sha512 %s", w.Sha512())
	}
	if w.Blake2b() != fmt.Sprintf("%x", blake2b.Sum512(data)) {
		t.Errorf("wrong blake2b %s", w.Blake2b())
	}
	if w.Sha256() != "" || w.HasHash(HashSha256) {
		t.Errorf("unexpected sha256 %s", w.Sha256())
	}
	if len(w.Checksums()) != 3 {
		t.Errorf("unexpected checksums %v", w.Checksums())
	}
}

func TestFileHashesWriterWithHashes(t *testing.T) {
	w, err := NewFileHashesWriterWithHashes(
		[]string{HashSha256, HashSha512, HashSha256})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(w, strings.NewReader(checksumTestContent)); err != nil {
		t.Fatal(err)
	}

	data := []byte(checksumTestContent)
	expected := map[string]string{
		HashSha256: fmt.Sprintf("%x", sha256.Sum256(data)),
		HashSha512: fmt.Sprintf("%x", sha512.Sum512(data)),
	}
	got := w.Checksums()
	if len(got) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, got)
	}
	for k, v := range expected {
		if got[k] != v {
			t.Errorf("for %s expected %s, got %s", k, v, got[k])
		}
	}
	if w.MD5() != "" || w.Blake2b() != "" {
		t.Errorf("unexpected md5 or blake2b")
	}
}

func TestFileHashesWriterInvalidHash(t *testing.T) {
	w, err := NewFileHashesWriterWithHashes([]string{HashSha256, "sha1"})
	if err == nil || w != nil {
		t.Error("expected error for unsupported algorithm")
	}
}
