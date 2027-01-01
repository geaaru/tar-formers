package executor

import (
	"archive/tar"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	specs "github.com/geaaru/tar-formers/pkg/specs"

	"golang.org/x/sys/unix"
)

func secureSpec(rules specs.SecurityRules) *specs.SpecFile {
	s := specs.NewSpecFile()
	rules.Enabled = true
	s.Security = &rules
	s.BrokenLinksFatal = true
	return s
}

// own sets the owner of the user of the tests, that could be not root.
func own(headers ...tar.Header) []tar.Header {
	for i := range headers {
		headers[i].Uid, headers[i].Gid = os.Getuid(), os.Getgid()
		if headers[i].Mode == 0 {
			headers[i].Mode = 0644
			if headers[i].Typeflag == tar.TypeDir {
				headers[i].Mode = 0755
			}
		}
	}
	return headers
}

func reg(name string) tar.Header  { return tar.Header{Name: name, Typeflag: tar.TypeReg} }
func tdir(name string) tar.Header { return tar.Header{Name: name, Typeflag: tar.TypeDir} }
func hard(name, target string) tar.Header {
	return tar.Header{Name: name, Typeflag: tar.TypeLink, Linkname: target}
}
func sym(name, target string) tar.Header {
	return tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target}
}

// Every archive tries to read or to modify the directory outside of the
// target. OUT is replaced with its path.
func TestSecureMaliciousArchives(t *testing.T) {
	allow := specs.SecurityRules{EscapingSymlinks: specs.PolicyAllow}
	inside := specs.SecurityRules{EscapingSymlinks: specs.PolicyAllow, SymlinkParents: specs.PolicyInside}
	limits := specs.SecurityRules{MaxEntries: 2, MaxFileSize: 100, MaxTotalSize: 150}
	big := func(n string, size int64) tar.Header {
		return tar.Header{Name: n, Typeflag: tar.TypeReg, Size: size}
	}
	owner := own(reg("x"))[0]
	owner.Uid = -1 // It means "no change" for chown.

	for name, c := range map[string]struct {
		rules   specs.SecurityRules
		prepare func(dir, out string) error
		entries []tar.Header
		want    error
	}{
		"parent path":        {entries: own(reg("../out/evil")), want: ErrUnsafePath},
		"hidden parent path": {entries: own(reg("a/../../out/evil")), want: ErrUnsafePath},
		"inner parent path":  {entries: own(reg("a/../b")), want: ErrUnsafePath},
		"absolute path":      {entries: own(reg("/etc/evil")), want: ErrUnsafePath},
		"directory outside":  {entries: own(tdir("../out")), want: ErrUnsafePath},
		"hardlink parent":    {entries: own(hard("leak", "../out/secret")), want: ErrUnsafeLink},
		"hardlink absolute":  {entries: own(hard("leak", "/etc/passwd")), want: ErrUnsafeLink},
		"symlink absolute":   {entries: own(sym("l", "/etc")), want: ErrUnsafeLink},
		"symlink parent":     {entries: own(sym("a/l", "../../out")), want: ErrUnsafeLink},
		"write through symlink": {rules: allow, prepare: func(dir, out string) error { return os.Symlink(out, dir+"/l") },
			entries: own(reg("l/evil")), want: ErrSymlink},
		"write through symlink, inside": {rules: inside, prepare: func(dir, out string) error { return os.Symlink(out, dir+"/l") },
			entries: own(reg("l/evil")), want: ErrSymlink},
		"directory over symlink": {rules: allow, prepare: func(dir, out string) error { return os.Symlink(out, dir+"/l") },
			entries: own(tar.Header{Name: "l", Typeflag: tar.TypeDir, Mode: 0777}), want: ErrSymlink},
		"directory over symlink, inside": {rules: inside, prepare: func(dir, out string) error { return os.Symlink(out, dir+"/l") },
			entries: own(tar.Header{Name: "l", Typeflag: tar.TypeDir, Mode: 0777}), want: ErrSymlink},
		"link through link of the archive":     {rules: allow, entries: own(sym("l", "OUT"), sym("l/evil", "x")), want: ErrSymlink},
		"link through link, inside":            {rules: inside, entries: own(sym("l", "OUT"), sym("l/evil", "x")), want: ErrSymlink},
		"hardlink through link of the archive": {rules: allow, entries: own(sym("l", "OUT"), hard("leak", "l/secret")), want: ErrSymlink},
		"hardlink through link, inside":        {rules: inside, entries: own(sym("l", "OUT"), hard("leak", "l/secret")), want: ErrSymlink},
		"device":                               {entries: own(tar.Header{Name: "d", Typeflag: tar.TypeChar}), want: ErrDevice},
		"setuid":                               {rules: specs.SecurityRules{Setid: specs.PolicyRefuse}, entries: own(tar.Header{Name: "su", Typeflag: tar.TypeReg, Mode: 04755}), want: ErrSetid},
		"entries":                              {rules: limits, entries: own(reg("a"), reg("b"), reg("c")), want: ErrLimit},
		"file size":                            {rules: limits, entries: own(big("a", 101)), want: ErrLimit},
		"total size":                           {rules: limits, entries: own(big("a", 90), big("b", 90)), want: ErrLimit},
		"invalid owner":                        {entries: []tar.Header{owner}, want: ErrInvalidOwner},
		"contiguous file":                      {entries: own(tar.Header{Name: "c", Typeflag: tar.TypeCont}), want: ErrEntryType},
		"root as a file":                       {entries: own(reg(".")), want: ErrUnsafePath},
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			dir, out := filepath.Join(base, "dst"), filepath.Join(base, "out")
			for _, d := range []string{dir, out} {
				if err := os.Mkdir(d, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(out, "secret"), []byte("secret"), 0600); err != nil {
				t.Fatal(err)
			}
			if c.prepare != nil {
				if err := c.prepare(dir, out); err != nil {
					t.Fatal(err)
				}
			}
			for i := range c.entries {
				if c.entries[i].Linkname == "OUT" {
					c.entries[i].Linkname = out
				}
			}
			spec := secureSpec(c.rules)
			spec.OverwritePerms = true
			err := extractBytes(t, buildTar(t, c.entries...), spec, dir)
			var e *EntryError
			if !errors.Is(err, c.want) || !errors.As(err, &e) {
				t.Fatalf("expected %v, got %v", c.want, err)
			}
			items, _ := os.ReadDir(out)
			info, _ := os.Stat(out)
			if len(items) != 1 || info.Mode().Perm() != 0700 {
				t.Errorf("the external directory was modified: %v %s", items, info.Mode())
			}
			st, _ := os.Stat(filepath.Join(out, "secret"))
			if st.Sys().(*syscall.Stat_t).Nlink != 1 {
				t.Error("the external file was linked")
			}
		})
	}
}

// The refusal of an entry can't be avoided with the ignore rules.
func TestSecureChecksIgnoredEntries(t *testing.T) {
	spec := secureSpec(specs.SecurityRules{})
	spec.IgnoreRegexes = []string{".*"}
	if err := extractBytes(t, buildTar(t, own(reg("../x"))...), spec, t.TempDir()); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("unexpected error %v", err)
	}
}

// The final path of an entry is replaced, also if it's a link to an external
// file.
func TestSecureReplacesLinks(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, link := range map[string]func(string, string) error{"symlink": os.Symlink, "hardlink": os.Link} {
		dir := t.TempDir()
		if err := link(outside, filepath.Join(dir, "f")); err != nil {
			t.Fatal(err)
		}
		if err := extractBytes(t, buildTar(t, own(reg("f"))...), secureSpec(specs.SecurityRules{}), dir); err != nil {
			t.Fatalf("%s: %s", name, err)
		}
		if data, _ := os.ReadFile(outside); string(data) != "data" {
			t.Errorf("%s: external file modified", name)
		}
		if info, err := os.Lstat(filepath.Join(dir, "f")); err != nil || !info.Mode().IsRegular() {
			t.Errorf("%s: unexpected file %v %v", name, info, err)
		}
	}
}

func TestSecureValidArchive(t *testing.T) {
	old := time.Unix(1000000000, 0)
	entries := own(
		tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "x"}},
		tdir("./"), tdir("bin/"),
		tar.Header{Name: "./bin/su", Typeflag: tar.TypeReg, Mode: 04755, ModTime: old},
		reg("missing/parent/file"),
		tar.Header{Name: "fifo", Typeflag: tar.TypeFifo, Mode: 0622},
		tar.Header{Name: "dev", Typeflag: tar.TypeChar},
		hard("bin/su2", "./bin/su"), sym("bin/sh", "../bin/su"), sym("sbin", "bin"))
	entries[0].Mode, entries[0].Uid, entries[0].Gid = 0, 0, 0

	dir := t.TempDir()
	spec := secureSpec(specs.SecurityRules{Devices: specs.PolicySkip, Setid: specs.PolicyAllow})
	spec.SameChtimes, spec.Summary, spec.Validate = true, true, true
	for i := 0; i < 2; i++ { // Also over the existing files.
		if err := extractBytes(t, buildTar(t, entries...), spec, dir); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(filepath.Join(dir, "bin", "sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != 0755|os.ModeSetuid || !info.ModTime().Equal(old) {
		t.Errorf("unexpected mode %s or time %s", info.Mode(), info.ModTime())
	}
	if info.Sys().(*syscall.Stat_t).Nlink != 2 {
		t.Error("the hardlink is missing")
	}
	if p, _ := os.Stat(filepath.Join(dir, "missing", "parent")); p == nil || p.Mode().Perm() != 0755 {
		t.Errorf("unexpected parent %v", p)
	}
	if _, err := os.Lstat(filepath.Join(dir, "dev")); !os.IsNotExist(err) {
		t.Error("the device was not skipped")
	}
	fifoInfo(t, filepath.Join(dir, "fifo"), 0622)

	// The default removes the setuid bit.
	dir = t.TempDir()
	if err := extractBytes(t, buildTar(t, own(tar.Header{Name: "su", Typeflag: tar.TypeReg, Mode: 06755})...),
		secureSpec(specs.SecurityRules{}), dir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(dir, "su")); err != nil || info.Mode() != 0755 {
		t.Errorf("unexpected mode %v %v", info, err)
	}
}

func TestSecureDevices(t *testing.T) {
	needRoot(t)
	dir := t.TempDir()
	err := extractBytes(t, buildTar(t, tar.Header{Name: "c", Typeflag: tar.TypeChar, Mode: 0666, Uid: 12, Gid: 13}),
		secureSpec(specs.SecurityRules{Devices: specs.PolicyAllow}), dir)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(dir, "c"))
	if err != nil {
		t.Fatal(err)
	}
	if st := info.Sys().(*syscall.Stat_t); st.Uid != 12 || st.Gid != 13 || info.Mode().Perm() != 0666 ||
		info.Mode()&os.ModeCharDevice == 0 {
		t.Errorf("unexpected device %s %d:%d", info.Mode(), st.Uid, st.Gid)
	}
}

// With the rule inside a merged /usr works.
func TestSecureSymlinkParentsInside(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "usr", "lib"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("usr/lib", filepath.Join(dir, "lib")); err != nil {
		t.Fatal(err)
	}
	data := buildTar(t, own(tdir("lib"), reg("lib/new/f"), hard("lib/g", "lib/new/f"))...)
	if err := extractBytes(t, data, secureSpec(specs.SecurityRules{}), dir); !errors.Is(err, ErrSymlink) {
		t.Fatalf("unexpected error %v", err)
	}
	if err := extractBytes(t, data, secureSpec(specs.SecurityRules{SymlinkParents: specs.PolicyInside}), dir); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"new/f", "g"} {
		if _, err := os.Lstat(filepath.Join(dir, "usr", "lib", f)); err != nil {
			t.Error(err)
		}
	}
}

// Only the attributes of the user are extracted.
func TestSecureXattrs(t *testing.T) {
	needRoot(t)
	entry := own(reg("f"))[0]
	entry.PAXRecords = map[string]string{"SCHILY.xattr.user.a": "1", "SCHILY.xattr.trusted.b": "2",
		"SCHILY.xattr.security.capability": "\x01\x00\x00\x02\x00\x04\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"}
	dir := t.TempDir()
	if err := extractBytes(t, buildTar(t, entry), secureSpec(specs.SecurityRules{}), dir); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"trusted.b", "security.capability"} {
		if n, err := unix.Lgetxattr(filepath.Join(dir, "f"), k, make([]byte, 64)); err == nil {
			t.Errorf("unexpected attribute %s of %d bytes", k, n)
		}
	}
}

func TestSecurityRulesValidation(t *testing.T) {
	if err := extractBytes(t, buildTar(t), secureSpec(specs.SecurityRules{Devices: "maybe"}), t.TempDir()); err == nil {
		t.Error("invalid rule accepted")
	}
}
