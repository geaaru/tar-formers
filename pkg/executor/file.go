/*
Copyright © 2021-2026 Daniele Rondina <geaaru@macaronios.org>

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU General Public License for more details.

You should have received a copy of the GNU General Public License
along with this program. If not, see <http://www.gnu.org/licenses/>.
*/
package executor

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	specs "github.com/geaaru/tar-formers/pkg/specs"
	"github.com/geaaru/tar-formers/pkg/tools"

	"golang.org/x/sys/unix"
)

func (t *TarFormers) CreateFile(dir, name string, mode os.FileMode, reader io.Reader, header *tar.Header) (*specs.FileChecksum, error) {
	file := filepath.Join(dir, name)

	_, err := t.CreateDir(filepath.Dir(file), mode|os.ModeDir|100)
	if err != nil {
		return nil, err
	}

	// To avoid the Text file busy error.
	// It's needed unlink the file if exists.
	exists, err := t.ExistFile(file)
	if err != nil {
		return nil, err
	}

	if exists {
		err = os.Remove(file)
		if err != nil {
			t.Logger.Warning(
				fmt.Sprintf("Error on removing file %s", file))
		}
	}

	err = t.semaphore.Acquire(*t.Ctx, 1)
	if err != nil {
		return nil, fmt.Errorf("Error on acquire sem on processing file %s: %w", file, err)
	}

	f, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		t.semaphore.Release(1)
		return nil, errors.New(
			fmt.Sprintf("Error on open file %s: %s", file, err.Error()))
	}

	return t.writeFile(f, file, reader, header, nil)
}

// writeFile writes the content of the entry and closes the file. The caller
// must own a slot of the semaphore, released here. The function finish (if
// defined) is called on the file completed, before the close.
func (t *TarFormers) writeFile(f *os.File, file string, reader io.Reader,
	header *tar.Header, finish func(*os.File) error) (*specs.FileChecksum, error) {

	fail := func(err error) (*specs.FileChecksum, error) {
		f.Close()
		t.semaphore.Release(1)
		return nil, err
	}

	// Copy file content
	copyBuffer := make([]byte, t.Task.BufferSize*1024)

	var writer io.Writer = f
	hashes := tools.NewFileHashesWriter()
	if t.Task.Summary {
		writer = io.MultiWriter(
			f,
			hashes,
		)
	}

	nb, err := io.CopyBuffer(writer, t.ctxReader(reader), copyBuffer)
	if err != nil {
		return fail(fmt.Errorf("Error on write file %s: %w",
			file, err))
	}
	if nb != header.Size {
		return fail(fmt.Errorf(
			"For file %s written file are different %d - %d",
			file, nb, header.Size))
	}
	if finish != nil {
		if err := finish(f); err != nil {
			return fail(err)
		}
	}

	if t.Config.GetLogging().Level == "debug" {
		t.Logger.Debug(fmt.Sprintf(
			"Created file %s (size %d).", file, nb))
	}

	// Ensure flushing of the file to disk. It seems that
	// some file is missing else.
	t.waitGroup.Add(1)
	go func() {

		defer t.waitGroup.Done()
		defer t.semaphore.Release(1)

		if !t.Task.SkipSync {
			if err := f.Sync(); err != nil {
				f.Close()
				t.addFlushError(err)
				return
			}
		}

		f.Close()
		if t.Task.Validate {
			exists, err := t.ExistFile(file)
			if err != nil {
				t.addFlushError(fmt.Errorf(
					"For file %s validation failed: %s", file, err.Error()))
			} else if !exists {
				t.addFlushError(fmt.Errorf(
					"For file %s validation failed: file not found.", file))
			}
		}

	}()

	if t.Task.Summary {
		checksum := &specs.FileChecksum{
			Sha512:  hashes.Sha512(),
			Md5:     hashes.MD5(),
			Blake2b: hashes.Blake2b(),
		}

		return checksum, nil
	}

	return nil, nil
}

// addFlushError stores the error of a file. It's called by the
// goroutines of the files in parallel.
func (t *TarFormers) addFlushError(err error) {
	t.flushMutex.Lock()
	defer t.flushMutex.Unlock()
	t.FlushErrs = append(t.FlushErrs, err)
}

func (t *TarFormers) ExistFile(path string) (bool, error) {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		} else {
			return false, err
		}
	}
	return true, nil
}

func (t *TarFormers) SetFileProps(path string, meta *specs.FileMeta, link bool) error {
	if t.Task.SameOwner {
		if link {
			if err := chownLink(path, meta.Uid, meta.Gid); err != nil {
				return errors.New(
					fmt.Sprintf("For path %s error on chown: %s",
						path, err.Error()))
			}
		} else {
			if err := os.Chown(path, meta.Uid, meta.Gid); err != nil {
				return errors.New(
					fmt.Sprintf("For path %s error on chown: %s",
						path, err.Error()))
			}

			// NOTE: it seems that pass mode to OpenFile doesn't
			// set suid bits. I call chmod after chown.
			if err := os.Chmod(path, meta.GetFileMode()); err != nil {
				return errors.New(
					fmt.Sprintf("For path %s error on chmod: %s",
						path, err.Error()))
			}
		}
	}

	// maintaining access and modification time in best effort fashion
	if t.Task.SameChtimes {
		var err error
		if link {
			err = lchtimes(path, meta.AccessTime, meta.ModTime)
		} else {
			err = os.Chtimes(path, meta.AccessTime, meta.ModTime)
		}
		if err != nil {
			t.Logger.Warning(
				fmt.Sprintf("[%s] Error on chtimes: %s", path, err.Error()))
		}
	}

	// archive/tar has already decoded PAX xattrs into meta.Xattrs.
	if len(meta.Xattrs) > 0 {
		for key, value := range meta.Xattrs {
			err := t.SetXattrAttr(path, key, value, 0)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// chownLink changes the owner of a symlink or of a hardlink. The inode of a
// hardlink is that of its file, already completed: the kernel removes the setuid
// and setgid bits and the capabilities on every chown, also without changes.
func chownLink(path string, uid, gid int) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() {
		return os.Lchown(path, uid, gid)
	}
	if (uid == -1 || int(st.Uid) == uid) && (gid == -1 || int(st.Gid) == gid) {
		return nil
	}
	if err := os.Lchown(path, uid, gid); err != nil {
		return err
	}
	if info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return os.Chmod(path, info.Mode())
	}
	return nil
}

// timespec converts a time. A zero value leaves the time of the file as is,
// like os.Chtimes.
func timespec(v time.Time) unix.Timespec {
	if v.IsZero() {
		return unix.Timespec{Nsec: unix.UTIME_OMIT}
	}
	ts, err := unix.TimeToTimespec(v)
	if err != nil {
		return unix.Timespec{Nsec: unix.UTIME_OMIT}
	}
	return ts
}

// lchtimes is os.Chtimes on the link and not on its target, that could be
// also outside of the extraction directory.
func lchtimes(path string, atime, mtime time.Time) error {
	ts := []unix.Timespec{timespec(atime), timespec(mtime)}
	return unix.UtimesNanoAt(unix.AT_FDCWD, path, ts, unix.AT_SYMLINK_NOFOLLOW)
}

func (t *TarFormers) GetXattr(path string) (map[string]string, error) {
	attr := "security.capability"
	ans := make(map[string]string, 0)

	// Start with a 128 length byte array
	dest := make([]byte, 128)
	sz, errno := unix.Lgetxattr(path, attr, dest)

	for errno == unix.ERANGE {
		// Buffer too small, use zero-sized buffer to get the actual size
		sz, errno = unix.Lgetxattr(path, attr, []byte{})
		if errno != nil {
			return ans, errno
		}
		dest = make([]byte, sz)
		sz, errno = unix.Lgetxattr(path, attr, dest)
	}

	switch {
	case errno == unix.ENODATA:
		return ans, nil
	case errno != nil:
		return ans, errno
	}

	ans[attr] = string(dest[:sz])

	return ans, nil

}

func (t *TarFormers) SetXattrAttr(path, k, v string, flag int) error {
	t.Logger.Debug(
		fmt.Sprintf("[%s] Setting xattr %s with value %s.",
			path, k, string(v)))

	if err := unix.Lsetxattr(path, k, []byte(v), 0); err != nil {
		if err == syscall.ENOTSUP || err == syscall.EPERM {
			// We ignore errors here because not all graphdrivers support
			// xattrs *cough* old versions of AUFS *cough*. However only
			// ENOTSUP should be emitted in that case, otherwise we still
			// bail.
			// EPERM occurs if modifying xattrs is not allowed. This can
			// happen when running in userns with restrictions (ChromeOS).
			t.Logger.Warning(
				fmt.Sprintf("[%s] Ignoring xattr %s not supported by the underlying filesystem: %s",
					path, k, err.Error()))
		} else {
			return err
		}
	}

	return nil
}

func (t *TarFormers) CreateBlockCharFifo(file string, mode os.FileMode, header *tar.Header) error {
	_, err := t.CreateDir(filepath.Dir(file), mode|os.ModeDir|100)
	if err != nil {
		return err
	}

	modeDev := uint32(header.Mode & 07777)
	switch header.Typeflag {
	case tar.TypeBlock:
		modeDev |= unix.S_IFBLK
	case tar.TypeChar:
		modeDev |= unix.S_IFCHR
	case tar.TypeFifo:
		modeDev |= unix.S_IFIFO
		// mknod fails if the path already exists. An existing FIFO is kept,
		// because it could be in use by a running process: its owner and
		// permissions are updated by the caller. The other files are
		// replaced like for the regular files.
		info, err := os.Lstat(file)
		if err == nil {
			if info.Mode()&os.ModeNamedPipe != 0 {
				return nil
			}
			err = os.Remove(file)
		}
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}

	dev := int(uint32(unix.Mkdev(uint32(header.Devmajor), uint32(header.Devminor))))
	return unix.Mknod(file, modeDev, dev)
}

func (t *TarFormers) CreateLink(link specs.Link) error {

	// Existing links could be wrong. Drop the existing link
	// if there is already the link. Using Lstat to check the
	// path itself and not the target: a dangling symlink must
	// be removed too.
	if _, err := os.Lstat(link.Path); err == nil {
		if err := os.Remove(link.Path); err != nil {
			t.Logger.Warning(
				fmt.Sprintf("Error on removing link %s: %s",
					link.Path, err.Error()))
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	if link.TypeFlag == tar.TypeSymlink {
		t.Logger.Debug("Creating symlink ", link.Name, link.Path)
		if err := syscall.Symlink(link.Linkname, link.Path); err != nil {
			errmsg := fmt.Sprintf(
				"Error on create symlink %s -> %s (%s): %s",
				link.Path, link.Linkname, link.Name, err.Error())

			if t.Task.BrokenLinksFatal {
				return errors.New(errmsg)
			} else {
				t.Logger.Warning("WARNING: " + errmsg)
			}
		}
	} else {
		if err := syscall.Link(link.Linkname, link.Path); err != nil {
			errmsg := fmt.Sprintf(
				"Error on create hardlink %s -> %s (%s): %s",
				link.Path, link.Linkname, link.Name, err.Error())

			if t.Task.BrokenLinksFatal {
				return errors.New(errmsg)
			} else {
				t.Logger.Warning("WARNING: " + errmsg)
			}
		}
	}

	return nil
}
