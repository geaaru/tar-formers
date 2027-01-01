package executor

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	specs "github.com/geaaru/tar-formers/pkg/specs"

	"golang.org/x/sync/semaphore"
)

func buildTar(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for _, h := range headers {
		if h.Typeflag == tar.TypeReg && h.Size == 0 {
			h.Size = 4
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := io.CopyN(tw, zeros{}, h.Size); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func needRoot(t *testing.T) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("root is required")
	}
}

// The slot of the semaphore must be released also if the write fails.
func TestSemaphoreReleasedOnFailure(t *testing.T) {
	cfg := specs.NewConfig(nil)
	cfg.GetLogging().Level = "error"
	tf := NewTarFormers(cfg)
	tf.Task = specs.NewSpecFile()
	tf.Task.BufferSize = 16
	ctx := context.Background()
	tf.Ctx = &ctx
	tf.semaphore = semaphore.NewWeighted(1)
	dir := t.TempDir()

	if _, err := tf.CreateFile(dir, "short", 0644, bytes.NewReader(nil), &tar.Header{Size: 10}); err == nil {
		t.Fatal("expected an error for a truncated file")
	}
	if err := os.Mkdir(filepath.Join(dir, "busy"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "busy", "x"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := tf.CreateFile(dir, "busy", 0644, bytes.NewReader(nil), &tar.Header{}); err == nil {
		t.Fatal("expected an error on open a directory")
	}
	if !tf.semaphore.TryAcquire(1) {
		t.Fatal("the semaphore was not released")
	}
}

func TestCharDeviceProps(t *testing.T) {
	needRoot(t)
	dir := t.TempDir()
	// The device 0:0 can be created also inside a container.
	err := extractBytes(t, buildTar(t, tar.Header{Name: "null", Typeflag: tar.TypeChar,
		Mode: 0666, Uid: 1234, Gid: 4321, Devmajor: 0, Devminor: 0}), specs.NewSpecFile(), dir)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(dir, "null"))
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)
	if st.Uid != 1234 || st.Gid != 4321 || info.Mode().Perm() != 0666 {
		t.Errorf("unexpected owner %d:%d or mode %s", st.Uid, st.Gid, info.Mode())
	}
}

// The times of a symlink must not be applied to its target.
func TestChtimesOfSymlink(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, nil, 0644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Unix(1000000000, 0)
	spec := specs.NewSpecFile()
	spec.SameChtimes = true
	dir := t.TempDir()
	err = extractBytes(t, buildTar(t, tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Mode: 0777,
		Linkname: outside, ModTime: old, Uid: os.Getuid(), Gid: os.Getgid()}), spec, dir)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Error("the time of the target was modified")
	}
	link, err := os.Lstat(filepath.Join(dir, "link"))
	if err != nil {
		t.Fatal(err)
	}
	if !link.ModTime().Equal(old) {
		t.Errorf("unexpected time of the link %s", link.ModTime())
	}
}

// The hardlinks share the inode of the file: they must not remove its setuid
// and setgid bits and its capabilities.
func TestHardlinkKeepsSetuid(t *testing.T) {
	needRoot(t)
	// cap_net_raw+ep (struct vfs_cap_data, version 2).
	capability := "\x01\x00\x00\x02\x00\x20\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"
	for name, owner := range map[string]int{"same owner": 0, "different owner": 1000} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			spec := specs.NewSpecFile()
			err := extractBytes(t, buildTar(t,
				tar.Header{Name: "su", Typeflag: tar.TypeReg, Mode: 06755},
				tar.Header{Name: "su2", Typeflag: tar.TypeLink, Linkname: "su", Mode: 06755, Uid: owner},
				tar.Header{Name: "ping", Typeflag: tar.TypeReg, Mode: 0755, Format: tar.FormatPAX,
					PAXRecords: map[string]string{"SCHILY.xattr.security.capability": capability}},
				tar.Header{Name: "ping2", Typeflag: tar.TypeLink, Linkname: "ping", Mode: 0755}), spec, dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range []string{"su", "su2"} {
				info, err := os.Stat(filepath.Join(dir, f))
				if err != nil {
					t.Fatal(err)
				}
				if want := os.ModeSetuid | os.ModeSetgid | 0755; info.Mode() != want {
					t.Errorf("%s: expected %s, got %s", f, want, info.Mode())
				}
				if uid := int(info.Sys().(*syscall.Stat_t).Uid); uid != owner {
					t.Errorf("%s: unexpected owner %d", f, uid)
				}
			}
			value := make([]byte, 64)
			n, err := syscall.Getxattr(filepath.Join(dir, "ping2"), "security.capability", value)
			if err != nil || string(value[:n]) != capability {
				t.Errorf("unexpected capabilities %q: %v", value[:max(n, 0)], err)
			}
		})
	}
}
