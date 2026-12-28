package tools

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPrepareTarWriterConstructorFailureClosesFile(t *testing.T) {
	// Linux /dev/full is a dedicated character device that returns ENOSPC on
	// every write. XZ writes its stream header during construction, so this
	// exercises real compressor setup failure, after os.Create.
	info, err := os.Lstat("/dev/full")
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		t.Skip("/dev/full is unavailable")
	}
	// Explicitly verify this is the Linux ENOSPC test device (major 1, minor 7),
	// not an arbitrary character device or symlink on an unusual system.
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || unix.Major(uint64(stat.Rdev)) != 1 || unix.Minor(uint64(stat.Rdev)) != 7 {
		t.Skip("/dev/full is not the expected Linux device")
	}
	probe, err := os.OpenFile("/dev/full", os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Skipf("/dev/full cannot be opened: %v", err)
	}
	probe.Close()
	countOpen := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Skipf("cannot inspect open file descriptors: %v", err)
		}
		count := 0
		for _, entry := range entries {
			if target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name())); err == nil && target == "/dev/full" {
				count++
			}
		}
		return count
	}
	before := countOpen()
	opts := NewTarCompressionOpts(false)
	opts.Mode = Xz
	err = PrepareTarWriter("/dev/full", opts)
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("expected XZ constructor ENOSPC, got %v", err)
	}
	if after := countOpen(); after != before {
		t.Errorf("descriptor leak: before %d, after %d", before, after)
		// Clean up the old implementation's leaked file without invoking its
		// typed-nil compression writer, which would panic in Close.
		if opts.FileWriter != nil {
			opts.FileWriter.Close()
		}
	}
	if opts.FileWriter != nil || opts.CompressWriter != nil {
		t.Fatalf("writer references retained after failed setup: %+v", opts)
	}
	opts.Close()
	valid := filepath.Join(t.TempDir(), "valid.xz")
	if err := PrepareTarWriter(valid, opts); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(opts.CompressWriter, "content"); err != nil {
		t.Fatal(err)
	}
	opts.Close()
}
