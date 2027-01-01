package executor

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	specs "github.com/geaaru/tar-formers/pkg/specs"
)

func ownerOf(t *testing.T, file string) (uint32, uint32) {
	t.Helper()
	info, err := os.Lstat(file)
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)
	return st.Uid, st.Gid
}

// rootfs has its own users, different from those of the host.
func rootfs(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "etc"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"passwd": "# comment\nroot:x:0:0::/root:/bin/sh\napp:x:501:502::/:/bin/sh\napp:x:999:999::/:/bin/sh\nbroken\n+nis:x:7:7::/:/bin/sh\n",
		"group":  "root:x:0:\napp:x:502:\nweb:x:503:app\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, "etc", name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestOwnerExtraction(t *testing.T) {
	needRoot(t)
	ranges := func(unmapped string) *specs.IdMaps {
		r := []specs.IdMap{{From: 0, To: 100000, Size: 1000}, {From: 5000, To: 300000, Size: 10}}
		return &specs.IdMaps{Uids: r, Gids: r, Unmapped: unmapped}
	}
	for name, c := range map[string]struct {
		set          func(*specs.SpecFile)
		uid, gid     int
		uname, gname string
		wantU, wantG uint32
		err          error
	}{
		"nothing":           {uid: 10, gid: 20, uname: "app", gname: "app", wantU: 10, wantG: 20},
		"names":             {set: func(s *specs.SpecFile) { s.MapEntities = true }, uid: 10, gid: 20, uname: "app", gname: "web", wantU: 501, wantG: 503},
		"unknown names":     {set: func(s *specs.SpecFile) { s.MapEntities = true }, uid: 10, gid: 20, uname: "nobody2", wantU: 10, wantG: 20},
		"unknown, strict":   {set: func(s *specs.SpecFile) { s.MapEntities = true; s.Entities = &specs.EntitiesRules{Unresolved: "error"} }, uname: "nobody2", err: ErrUnknownEntity},
		"nis line ignored":  {set: func(s *specs.SpecFile) { s.MapEntities = true }, uid: 10, uname: "+nis", wantU: 10},
		"exact ids":         {set: func(s *specs.SpecFile) { s.RemapUids["10"] = "11"; s.RemapGids["20"] = "21" }, uid: 10, gid: 20, wantU: 11, wantG: 21},
		"names before ids":  {set: func(s *specs.SpecFile) { s.MapEntities = true; s.RemapUids["10"] = "11" }, uid: 10, uname: "app", wantU: 501},
		"remap before all":  {set: func(s *specs.SpecFile) { s.MapEntities = true; s.RemapUsers["app"] = "77"; s.RemapUids["10"] = "11" }, uid: 10, uname: "app", wantU: 77},
		"remap to a name":   {set: func(s *specs.SpecFile) { s.RemapUsers["www"] = "app"; s.RemapGroups["www"] = "web" }, uname: "www", gname: "www", wantU: 501, wantG: 503},
		"remap to unknown":  {set: func(s *specs.SpecFile) { s.RemapUsers["www"] = "none" }, uname: "www", err: ErrUnknownEntity},
		"ranges":            {set: func(s *specs.SpecFile) { s.IdMaps = ranges("") }, uid: 999, gid: 5009, wantU: 100999, wantG: 300009},
		"ranges after name": {set: func(s *specs.SpecFile) { s.IdMaps = ranges(""); s.MapEntities = true }, uid: 10, uname: "app", wantU: 100501, wantG: 100000},
		"unmapped":          {set: func(s *specs.SpecFile) { s.IdMaps = ranges("") }, uid: 1000, err: ErrUnmappedId},
		"unmapped, keep":    {set: func(s *specs.SpecFile) { s.IdMaps = ranges("keep") }, uid: 1000, wantU: 1000, wantG: 100000},
		"unmapped, id":      {set: func(s *specs.SpecFile) { s.IdMaps = ranges("65534") }, uid: 1000, wantU: 65534, wantG: 100000},
	} {
		for mode, security := range map[string]*specs.SecurityRules{"": nil, ", secure": {Enabled: true}} {
			t.Run(name+mode, func(t *testing.T) {
				dir := rootfs(t)
				spec := specs.NewSpecFile()
				spec.Security = security
				if c.set != nil {
					c.set(spec)
				}
				entry := func(n string, typ byte, link string) tar.Header {
					return tar.Header{Name: n, Typeflag: typ, Linkname: link, Mode: 0755, Uid: c.uid, Gid: c.gid, Uname: c.uname, Gname: c.gname}
				}
				err := extractBytes(t, buildTar(t, entry("f", tar.TypeReg, ""), entry("d", tar.TypeDir, ""),
					entry("p", tar.TypeFifo, ""), entry("s", tar.TypeSymlink, "f"), entry("h", tar.TypeLink, "f")), spec, dir)
				if c.err != nil {
					if !errors.Is(err, c.err) {
						t.Fatalf("expected %v, got %v", c.err, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, n := range []string{"f", "d", "p", "s", "h"} {
					if u, g := ownerOf(t, filepath.Join(dir, n)); u != c.wantU || g != c.wantG {
						t.Errorf("%s: expected %d:%d, got %d:%d", n, c.wantU, c.wantG, u, g)
					}
				}
			})
		}
	}
}

// The archive can't define the ids of its own names.
func TestEntitiesOfTheArchiveAreIgnored(t *testing.T) {
	needRoot(t)
	dir := t.TempDir()
	body := []byte("evil:x:0:0::/:/bin/sh\n")
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, h := range []tar.Header{{Name: "etc/passwd", Size: int64(len(body)), Mode: 0644},
		{Name: "f", Size: 1, Mode: 04755, Uid: 1000, Gid: 1000, Uname: "evil"}} {
		h.Typeflag = tar.TypeReg
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		tw.Write(append(body, 'x')[:h.Size])
	}
	tw.Close()
	spec := specs.NewSpecFile()
	spec.MapEntities = true
	if err := extractBytes(t, b.Bytes(), spec, dir); err != nil {
		t.Fatal(err)
	}
	if u, _ := ownerOf(t, filepath.Join(dir, "f")); u != 1000 {
		t.Errorf("unexpected owner %d", u)
	}
}

// A passwd that is a link outside of the target must not be used.
func TestEntitiesLinkOutside(t *testing.T) {
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "etc"), 0755)
	os.Symlink("/etc/passwd", filepath.Join(dir, "etc", "passwd"))
	spec := specs.NewSpecFile()
	spec.MapEntities = true
	if err := extractBytes(t, buildTar(t), spec, dir); err == nil {
		t.Fatal("external file accepted")
	}
}

func archiveDir(t *testing.T, spec *specs.SpecFile, dir string) ([]byte, map[string]*tar.Header, error) {
	t.Helper()
	cfg := specs.NewConfig(nil)
	cfg.GetLogging().Level = "error"
	tf := NewTarFormers(cfg)
	var b bytes.Buffer
	tf.SetWriter(&b)
	spec.Writer = specs.NewWriter()
	spec.Writer.AddDir(dir)
	spec.RenamePath = []specs.RenameRule{{Source: dir, Dest: "."}}
	if err := tf.RunTaskWriter(spec); err != nil {
		return nil, nil, err
	}
	ans := map[string]*tar.Header{}
	r := tar.NewReader(bytes.NewReader(b.Bytes()))
	for {
		h, err := r.Next()
		if err == io.EOF {
			return b.Bytes(), ans, nil
		}
		if err != nil {
			t.Fatal(err)
		}
		ans[filepath.Clean(h.Name)] = h
	}
}

// The same id_maps restore the original ids on creation.
func TestOwnerRoundTrip(t *testing.T) {
	needRoot(t)
	maps := &specs.IdMaps{Uids: []specs.IdMap{{From: 0, To: 100000, Size: 65536}},
		Gids: []specs.IdMap{{From: 0, To: 200000, Size: 65536}}}
	dir := t.TempDir()
	os.Chown(dir, 100000, 200000)
	spec := specs.NewSpecFile()
	spec.IdMaps = maps
	if err := extractBytes(t, buildTar(t, tar.Header{Name: "f", Typeflag: tar.TypeReg, Mode: 0644, Uid: 501, Gid: 502}), spec, dir); err != nil {
		t.Fatal(err)
	}
	root := rootfs(t)
	out := specs.NewSpecFile()
	out.IdMaps, out.MapEntities = maps, true
	out.Entities = &specs.EntitiesRules{Passwd: root + "/etc/passwd", Group: root + "/etc/group"}
	_, h, err := archiveDir(t, out, dir)
	if err != nil {
		t.Fatal(err)
	}
	if f := h["f"]; f.Uid != 501 || f.Gid != 502 || f.Uname != "app" || f.Gname != "app" {
		t.Errorf("unexpected owner %d:%d %s:%s", f.Uid, f.Gid, f.Uname, f.Gname)
	}

	// Without the names of the container those of the host are not valid.
	out = specs.NewSpecFile()
	out.IdMaps = maps
	out.RemapUids["501"] = "0"
	if _, h, err = archiveDir(t, out, dir); err != nil {
		t.Fatal(err)
	}
	if f := h["f"]; f.Uid != 0 || f.Gid != 502 || f.Uname != "" {
		t.Errorf("unexpected owner %d:%d %q", f.Uid, f.Gid, f.Uname)
	}

	os.Chown(filepath.Join(dir, "f"), 5, 200000)
	if _, _, err = archiveDir(t, out, dir); !errors.Is(err, ErrUnmappedId) {
		t.Errorf("unexpected error %v", err)
	}
}

type fakeEntities struct{ EntityResolver }

func (fakeEntities) LookupUser(string) (int64, bool)  { return 4242, true }
func (fakeEntities) LookupGroup(string) (int64, bool) { return 0, false }

func TestEntityResolver(t *testing.T) {
	needRoot(t)
	cfg := specs.NewConfig(nil)
	cfg.GetLogging().Level = "error"
	tf := NewTarFormers(cfg)
	tf.SetEntityResolver(fakeEntities{})
	tf.SetReader(bytes.NewReader(buildTar(t, tar.Header{Name: "f", Typeflag: tar.TypeReg, Mode: 0644, Uname: "any"})))
	spec := specs.NewSpecFile()
	spec.MapEntities = true
	dir := t.TempDir()
	if err := tf.RunTask(spec, dir); err != nil {
		t.Fatal(err)
	}
	if u, _ := ownerOf(t, filepath.Join(dir, "f")); u != 4242 {
		t.Errorf("unexpected owner %d", u)
	}
}

func TestInvalidMaps(t *testing.T) {
	for name, set := range map[string]func(*specs.SpecFile){
		"overlap": func(s *specs.SpecFile) {
			s.IdMaps = &specs.IdMaps{Uids: []specs.IdMap{{From: 0, To: 0, Size: 10}, {From: 5, To: 100, Size: 10}}}
		},
		"overlap of the targets": func(s *specs.SpecFile) {
			s.IdMaps = &specs.IdMaps{Uids: []specs.IdMap{{From: 0, To: 0, Size: 10}, {From: 50, To: 5, Size: 10}}}
		},
		"overflow": func(s *specs.SpecFile) {
			s.IdMaps = &specs.IdMaps{Uids: []specs.IdMap{{From: 0, To: specs.MaxId, Size: 2}}}
		},
		"unmapped": func(s *specs.SpecFile) {
			s.IdMaps = &specs.IdMaps{Uids: []specs.IdMap{{Size: 1}}, Unmapped: "x"}
		},
		"empty": func(s *specs.SpecFile) { s.IdMaps = &specs.IdMaps{} },
		"without owner": func(s *specs.SpecFile) {
			s.SameOwner = false
			s.IdMaps = &specs.IdMaps{Uids: []specs.IdMap{{Size: 1}}}
		},
		"remap": func(s *specs.SpecFile) { s.RemapUids["a"] = "1" },
	} {
		s := specs.NewSpecFile()
		set(s)
		if err := extractBytes(t, buildTar(t), s, t.TempDir()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSpecYaml(t *testing.T) {
	s, err := specs.NewSpecFileFromYaml([]byte(`
same_owner: true
map_entities: true
entities: {unresolved: error}
id_maps:
  uids: [{from: 0, to: 100000, size: 65536}]
  unmapped: 65534
security: {enabled: true, max_entries: 10}
`), "")
	if err != nil {
		t.Fatal(err)
	}
	if !s.Security.Enabled || s.Security.MaxEntries != 10 || s.IdMaps.Unmapped != "65534" || s.IdMaps.Uids[0].To != 100000 {
		t.Errorf("unexpected spec %+v", s)
	}
}

func TestBridgeRefusesFilesystemRules(t *testing.T) {
	in, out := specs.NewSpecFile(), specs.NewSpecFile()
	out.Writer = specs.NewWriter()
	in.Security = &specs.SecurityRules{Enabled: true}
	cfg := specs.NewConfig(nil)
	tf := NewTarFormers(cfg)
	tf.SetWriter(io.Discard)
	tf.SetReader(bytes.NewReader(buildTar(t)))
	if err := tf.RunTaskBridge(in, out); err == nil {
		t.Error("security rules accepted")
	}
}
