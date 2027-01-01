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
	"strings"

	specs "github.com/geaaru/tar-formers/pkg/specs"

	"golang.org/x/sys/unix"
)

var (
	// ErrUnsafePath is an absolute path or a path with .. components.
	ErrUnsafePath = errors.New("unsafe path")
	// ErrSymlink is a write through a symlink.
	ErrSymlink = errors.New("path through a symlink")
	// ErrUnsafeLink is a link with a target outside of the directory.
	ErrUnsafeLink = errors.New("link outside of the target directory")
	// ErrDevice is a device refused by the rules.
	ErrDevice = errors.New("device not permitted")
	// ErrSetid is a setuid or setgid file refused by the rules.
	ErrSetid = errors.New("setuid, setgid or file capabilities not permitted")
	// ErrLimit is an archive over the limits.
	ErrLimit = errors.New("limit exceeded")
	// ErrEntryType is a type of entry not supported.
	ErrEntryType = errors.New("type of entry not supported")
	// ErrInvalidOwner is an owner that isn't an uid or a gid.
	ErrInvalidOwner = errors.New("invalid owner")
	// ErrUnmappedId is an id outside of the ranges of id_maps.
	ErrUnmappedId = errors.New("id not mapped")
	// ErrUnknownEntity is a name of user or group not resolved.
	ErrUnknownEntity = errors.New("unknown entity")
)

// EntryError is the refusal of an entry. The reason is available with
// errors.Is.
type EntryError struct {
	Path string
	Err  error
}

func (e *EntryError) Error() string { return fmt.Sprintf("entry %q: %s", e.Path, e.Err) }
func (e *EntryError) Unwrap() error { return e.Err }

const capabilityXattr = "security.capability"

// secureTarget extracts the entries inside a directory. Every operation is
// relative to the descriptor of the parent directory and never follows the
// last component, so also a process that modifies the directory in the
// meantime can't move a write outside of it.
type secureTarget struct {
	t       *TarFormers
	rules   *specs.SecurityRules
	root    *os.Root
	dir     *os.File
	entries int64
	size    int64
}

func (t *TarFormers) newSecureTarget(dir string) (*secureTarget, error) {
	if t.Task.Security == nil || !t.Task.Security.Enabled {
		return nil, nil
	}
	rules, err := t.Task.Security.WithDefaults()
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	d, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	return &secureTarget{t: t, rules: rules, root: root, dir: d}, nil
}

func (s *secureTarget) Close() {
	s.dir.Close()
	s.root.Close()
}

// cleanEntry validates a path of the archive. The .. components are always
// refused, also if the result is inside the directory.
func cleanEntry(p string) (string, error) {
	if p == "" || strings.HasPrefix(p, "/") {
		return "", ErrUnsafePath
	}
	for _, c := range strings.Split(p, "/") {
		if c == ".." {
			return "", ErrUnsafePath
		}
	}
	return filepath.Clean(p), nil
}

// check validates an entry before any other use, also if it will be skipped.
func (s *secureTarget) check(h *tar.Header) error {
	fail := func(err error) error { return &EntryError{Path: h.Name, Err: err} }
	s.entries++
	if s.rules.MaxEntries > 0 && s.entries > s.rules.MaxEntries {
		return fail(fmt.Errorf("%w: more than %d entries", ErrLimit, s.rules.MaxEntries))
	}
	if s.rules.MaxFileSize > 0 && h.Size > s.rules.MaxFileSize {
		return fail(fmt.Errorf("%w: file of %d bytes", ErrLimit, h.Size))
	}
	// Without overflow: the sum is always lower than the limit.
	if s.rules.MaxTotalSize > 0 {
		if h.Size > s.rules.MaxTotalSize-s.size {
			return fail(fmt.Errorf("%w: more than %d bytes", ErrLimit, s.rules.MaxTotalSize))
		}
		s.size += h.Size
	}
	switch h.Typeflag {
	case tar.TypeReg, tar.TypeRegA, tar.TypeGNUSparse, tar.TypeDir, tar.TypeSymlink, tar.TypeFifo:
	case tar.TypeChar, tar.TypeBlock:
		if s.rules.Devices == specs.PolicyRefuse {
			return fail(ErrDevice)
		}
	case tar.TypeLink:
		if _, err := cleanEntry(h.Linkname); err != nil {
			return fail(fmt.Errorf("%w: hardlink to %q", ErrUnsafeLink, h.Linkname))
		}
	case tar.TypeXGlobalHeader:
		return nil
	default:
		return fail(fmt.Errorf("%w: %q", ErrEntryType, h.Typeflag))
	}
	if _, err := cleanEntry(h.Name); err != nil {
		return fail(err)
	}
	return nil
}

// skip returns true for the entries without a file.
func (s *secureTarget) skip(h *tar.Header) bool {
	return h.Typeflag == tar.TypeXGlobalHeader || (s.rules.Devices == specs.PolicySkip &&
		(h.Typeflag == tar.TypeChar || h.Typeflag == tar.TypeBlock))
}

func openat(dir *os.File, name string, flags int, mode uint32) (*os.File, error) {
	for {
		fd, err := unix.Openat(int(dir.Fd()), name, flags|unix.O_CLOEXEC, mode)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(fd), name), nil
	}
}

func isSymlink(dir *os.File, name string) bool {
	var st unix.Stat_t
	err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	return err == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK
}

// openInside opens a directory following the links inside the target.
func (s *secureTarget) openInside(rel string) (*os.File, error) {
	f, err := s.root.OpenFile(rel, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
	if err != nil && !os.IsNotExist(err) && strings.Contains(err.Error(), "escapes") {
		return nil, fmt.Errorf("%w: %s", ErrSymlink, err)
	}
	return f, err
}

// parent opens the directory of an entry.
func (s *secureTarget) parent(rel string, create bool) (*os.File, error) {
	rel = filepath.Dir(rel)
	if s.rules.SymlinkParents == specs.PolicyInside {
		f, err := s.openInside(rel)
		if create && os.IsNotExist(err) {
			if err = s.root.MkdirAll(rel, 0755); err != nil {
				return nil, err
			}
			f, err = s.openInside(rel)
		}
		return f, err
	}
	const flags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW
	cur, err := openat(s.dir, ".", flags, 0)
	if err != nil || rel == "." {
		return cur, err
	}
	for _, name := range strings.Split(rel, "/") {
		next, err := openat(cur, name, flags, 0)
		if err == unix.ENOENT && create {
			if err = unix.Mkdirat(int(cur.Fd()), name, 0755); err == nil || err == unix.EEXIST {
				next, err = openat(cur, name, flags, 0)
			}
		}
		if err != nil {
			if isSymlink(cur, name) {
				err = ErrSymlink
			}
			cur.Close()
			return nil, fmt.Errorf("directory %s: %w", name, err)
		}
		cur.Close()
		cur = next
	}
	return cur, nil
}

// remove removes what is already present at the path of an entry.
func remove(dir *os.File, name string) error {
	var st unix.Stat_t
	err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		flags := 0
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			flags = unix.AT_REMOVEDIR
		}
		err = unix.Unlinkat(int(dir.Fd()), name, flags)
	}
	if err == unix.ENOENT {
		return nil
	}
	return err
}

// mode returns the permissions of the entry permitted by the rules.
func (s *secureTarget) mode(h *tar.Header) (uint32, error) {
	mode := uint32(h.Mode & 07777)
	if h.Typeflag == tar.TypeDir || s.rules.Setid == specs.PolicyAllow {
		return mode, nil
	}
	_, capability := h.Xattrs[capabilityXattr]
	if mode&(unix.S_ISUID|unix.S_ISGID) == 0 && !capability {
		return mode, nil
	}
	if s.rules.Setid == specs.PolicyRefuse {
		return 0, ErrSetid
	}
	s.t.Logger.Debug(fmt.Sprintf("Removed setuid, setgid and capabilities from %s", h.Name))
	return mode &^ (unix.S_ISUID | unix.S_ISGID), nil
}

// setXattrs uses only the attributes without effects on the system.
func (s *secureTarget) setXattrs(h *tar.Header, set func(key string, value []byte) error) error {
	for k, v := range h.Xattrs {
		switch {
		case strings.HasPrefix(k, "user."), strings.HasPrefix(k, "system.posix_acl_"):
		case k == capabilityXattr && s.rules.Setid == specs.PolicyAllow:
		default:
			s.t.Logger.Debug(fmt.Sprintf("Ignored xattr %s of %s", k, h.Name))
			continue
		}
		err := set(k, []byte(v))
		if err == unix.ENOTSUP || err == unix.EPERM {
			s.t.Logger.Warning(fmt.Sprintf("[%s] Ignoring xattr %s: %s", h.Name, k, err))
			continue
		}
		if err != nil {
			return fmt.Errorf("error on set xattr %s: %w", k, err)
		}
	}
	return nil
}

func (s *secureTarget) times(dir *os.File, name string, meta *specs.FileMeta) {
	if !s.t.Task.SameChtimes {
		return
	}
	ts := []unix.Timespec{timespec(meta.AccessTime), timespec(meta.ModTime)}
	if err := unix.UtimesNanoAt(int(dir.Fd()), name, ts, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		s.t.Logger.Warning(fmt.Sprintf("[%s] Error on chtimes: %s", name, err))
	}
}

// openProps sets the owner, the permissions and the attributes of an open
// file or directory.
func (s *secureTarget) openProps(f *os.File, h *tar.Header, mode uint32, meta *specs.FileMeta) error {
	if s.t.Task.SameOwner {
		if err := unix.Fchown(int(f.Fd()), meta.Uid, meta.Gid); err != nil {
			return fmt.Errorf("error on chown: %w", err)
		}
		// After the chown, that removes the setuid bit.
		if err := unix.Fchmod(int(f.Fd()), mode); err != nil {
			return fmt.Errorf("error on chmod: %w", err)
		}
	}
	return s.setXattrs(h, func(k string, v []byte) error { return unix.Fsetxattr(int(f.Fd()), k, v, 0) })
}

// chmodNode is chmod without following the links, for the files that can't
// be opened.
func chmodNode(dir *os.File, name string, mode uint32) error {
	err := unix.Fchmodat(int(dir.Fd()), name, mode, unix.AT_SYMLINK_NOFOLLOW)
	if err != unix.ENOSYS && err != unix.EOPNOTSUPP {
		return err
	}
	// Kernel before 6.6.
	f, err := openat(dir, name, unix.O_PATH|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return ErrSymlink
	}
	return unix.Chmod(fmt.Sprintf("/proc/self/fd/%d", f.Fd()), mode)
}

// checkOwner refuses the values that chown would interpret as "no change".
func checkOwner(meta *specs.FileMeta) error {
	for _, id := range []int{meta.Uid, meta.Gid} {
		if int64(id) < 0 || int64(id) > specs.MaxId {
			return fmt.Errorf("%w: %d", ErrInvalidOwner, id)
		}
	}
	return nil
}

// extract creates the file of an entry, except for the links.
func (s *secureTarget) extract(name string, h *tar.Header, reader io.Reader,
	owners *ownerMapper) (*specs.FileChecksum, error) {
	fail := func(err error) (*specs.FileChecksum, error) {
		var e *EntryError
		if errors.As(err, &e) {
			return nil, err
		}
		return nil, &EntryError{Path: name, Err: err}
	}
	meta := specs.NewFileMeta(h)
	if s.t.Task.SameOwner {
		if err := checkOwner(&meta); err != nil {
			return fail(err)
		}
		if err := owners.extract(name, &meta); err != nil {
			return fail(err)
		}
	}
	// The name could be modified by the rename rules and by the handler.
	rel, err := cleanEntry(strings.TrimPrefix(name, "/"))
	if err != nil {
		return fail(err)
	}
	mode, err := s.mode(h)
	if err != nil {
		return fail(err)
	}
	if rel == "." {
		if h.Typeflag != tar.TypeDir {
			return fail(ErrUnsafePath)
		}
		if err := s.dirProps(s.dir, h, mode, &meta, false); err != nil {
			return fail(err)
		}
		return nil, nil
	}
	dir, err := s.parent(rel, true)
	if err != nil {
		return fail(err)
	}
	defer dir.Close()
	base := filepath.Base(rel)

	switch h.Typeflag {
	case tar.TypeDir:
		err = s.mkdir(dir, base, rel, h, mode, &meta)
	case tar.TypeReg, tar.TypeRegA, tar.TypeGNUSparse:
		sum, err := s.file(dir, base, rel, h, reader, mode, &meta)
		if err != nil {
			return fail(err)
		}
		return sum, nil
	default:
		err = s.node(dir, base, h, mode, &meta)
	}
	if err != nil {
		return fail(err)
	}
	return nil, nil
}

func (s *secureTarget) dirProps(f *os.File, h *tar.Header, mode uint32, meta *specs.FileMeta, created bool) error {
	if !created && !s.t.Task.OverwritePerms2Dir() {
		return nil
	}
	if err := s.openProps(f, h, mode, meta); err != nil {
		return err
	}
	s.times(f, ".", meta)
	return nil
}

func (s *secureTarget) mkdir(dir *os.File, base, rel string, h *tar.Header, mode uint32, meta *specs.FileMeta) error {
	err := unix.Mkdirat(int(dir.Fd()), base, mode&0777)
	if err != nil && err != unix.EEXIST {
		return err
	}
	created := err == nil
	f, err := openat(dir, base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil && isSymlink(dir, base) {
		if s.rules.SymlinkParents != specs.PolicyInside {
			return ErrSymlink
		}
		f, err = s.openInside(rel)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	return s.dirProps(f, h, mode, meta, created)
}

func (s *secureTarget) file(dir *os.File, base, rel string, h *tar.Header, reader io.Reader,
	mode uint32, meta *specs.FileMeta) (*specs.FileChecksum, error) {
	// The file is always new: a hardlink or a symlink is never overwritten.
	if err := remove(dir, base); err != nil {
		return nil, err
	}
	if err := s.t.semaphore.Acquire(*s.t.Ctx, 1); err != nil {
		return nil, err
	}
	f, err := openat(dir, base, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_NOFOLLOW, mode&0777)
	if err != nil {
		s.t.semaphore.Release(1)
		return nil, err
	}
	return s.t.writeFile(f, filepath.Join(s.dir.Name(), rel), reader, h, func(f *os.File) error {
		if err := s.openProps(f, h, mode, meta); err != nil {
			return err
		}
		s.times(dir, base, meta)
		return nil
	})
}

// node creates a FIFO or a device.
func (s *secureTarget) node(dir *os.File, base string, h *tar.Header, mode uint32, meta *specs.FileMeta) error {
	kind := uint32(unix.S_IFIFO)
	switch h.Typeflag {
	case tar.TypeChar:
		kind = unix.S_IFCHR
	case tar.TypeBlock:
		kind = unix.S_IFBLK
	}
	var st unix.Stat_t
	err := unix.Fstatat(int(dir.Fd()), base, &st, unix.AT_SYMLINK_NOFOLLOW)
	// A FIFO already present could be in use.
	if err != nil || kind != unix.S_IFIFO || st.Mode&unix.S_IFMT != unix.S_IFIFO {
		if err := remove(dir, base); err != nil {
			return err
		}
		dev := 0
		if kind != unix.S_IFIFO {
			dev = int(unix.Mkdev(uint32(h.Devmajor), uint32(h.Devminor)))
		}
		if err := unix.Mknodat(int(dir.Fd()), base, kind|mode&0777, dev); err != nil {
			return err
		}
	}
	if s.t.Task.SameOwner {
		if err := unix.Fchownat(int(dir.Fd()), base, meta.Uid, meta.Gid, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("error on chown: %w", err)
		}
		if err := chmodNode(dir, base, mode); err != nil {
			return fmt.Errorf("error on chmod: %w", err)
		}
	}
	if err := s.pathXattrs(dir, base, h); err != nil {
		return err
	}
	s.times(dir, base, meta)
	return nil
}

func (s *secureTarget) pathXattrs(dir *os.File, base string, h *tar.Header) error {
	p := fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), base)
	return s.setXattrs(h, func(k string, v []byte) error { return unix.Lsetxattr(p, k, v, 0) })
}

// link creates a link, when all the other entries are already extracted.
func (s *secureTarget) link(l *secureLink, owners *ownerMapper) error {
	fail := func(err error) error {
		var e *EntryError
		if errors.As(err, &e) {
			return err
		}
		return &EntryError{Path: l.name, Err: err}
	}
	rel, err := cleanEntry(strings.TrimPrefix(l.name, "/"))
	if err != nil || rel == "." {
		return fail(ErrUnsafePath)
	}
	dir, err := s.parent(rel, true)
	if err != nil {
		return fail(err)
	}
	defer dir.Close()
	base := filepath.Base(rel)
	// The links not valid for the filesystem follow the rule broken_links_fatal.
	broken := func(err error) error {
		if s.t.Task.BrokenLinksFatal {
			return fail(err)
		}
		s.t.Logger.Warning(fmt.Sprintf("WARNING: error on create link %s -> %s: %s", l.name, l.target, err))
		return nil
	}

	if l.header.Typeflag == tar.TypeLink {
		source, err := cleanEntry(strings.TrimPrefix(l.target, "/"))
		if err != nil || source == "." {
			return fail(fmt.Errorf("%w: hardlink to %q", ErrUnsafeLink, l.target))
		}
		if source == rel {
			return nil
		}
		from, err := s.parent(source, false)
		if errors.Is(err, unix.ENOENT) {
			return broken(err)
		}
		if err != nil {
			return fail(err)
		}
		defer from.Close()
		var st unix.Stat_t
		if err := unix.Fstatat(int(from.Fd()), filepath.Base(source), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return broken(err)
		}
		if err := remove(dir, base); err != nil {
			return broken(err)
		}
		// The owner, the permissions and the times are of the inode: they are
		// already defined by the file.
		if err := unix.Linkat(int(from.Fd()), filepath.Base(source), int(dir.Fd()), base, 0); err != nil {
			return broken(err)
		}
		return nil
	}

	if s.rules.EscapingSymlinks == specs.PolicyRefuse && (filepath.IsAbs(l.target) ||
		!filepath.IsLocal(filepath.Join(filepath.Dir(rel), l.target))) {
		return fail(fmt.Errorf("%w: symlink to %q", ErrUnsafeLink, l.target))
	}
	meta := specs.NewFileMeta(l.header)
	if s.t.Task.SameOwner {
		if err := checkOwner(&meta); err != nil {
			return fail(err)
		}
		if err := owners.extract(l.name, &meta); err != nil {
			return fail(err)
		}
	}
	if err := remove(dir, base); err != nil {
		return broken(err)
	}
	if err := unix.Symlinkat(l.target, int(dir.Fd()), base); err != nil {
		return broken(err)
	}
	if s.t.Task.SameOwner {
		if err := unix.Fchownat(int(dir.Fd()), base, meta.Uid, meta.Gid, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fail(fmt.Errorf("error on chown: %w", err))
		}
	}
	s.times(dir, base, &meta)
	return nil
}

// secureLink is a link to create at the end of the extraction.
type secureLink struct {
	name, target string
	header       *tar.Header
}
