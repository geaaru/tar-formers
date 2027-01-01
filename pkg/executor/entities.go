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
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	specs "github.com/geaaru/tar-formers/pkg/specs"
)

// Limit of the files with the entities, that could be of an archive.
const maxEntitiesFile = 16 << 20

// EntityResolver resolves the names of the users and of the groups. The
// default implementation reads the passwd and group files. The callers can use
// another source (i.e. the specs of the entities project) with
// SetEntityResolver.
type EntityResolver interface {
	LookupUser(name string) (uid int64, ok bool)
	LookupGroup(name string) (gid int64, ok bool)
	UserName(uid int64) (name string, ok bool)
	GroupName(gid int64) (name string, ok bool)
}

// SetEntityResolver replaces the passwd and group files as source of the
// names.
func (t *TarFormers) SetEntityResolver(r EntityResolver) { t.entities = r }

type entitiesTable struct {
	ids   map[string]int64
	names map[int64]string
}

// parseEntities reads the lines name:password:id[:...] of passwd and group.
// The first definition is used, like for the libc. The lines not valid are
// ignored, as well as the NIS ones.
func parseEntities(r io.Reader) (*entitiesTable, error) {
	ans := &entitiesTable{ids: map[string]int64{}, names: map[int64]string{}}
	s := bufio.NewScanner(io.LimitReader(r, maxEntitiesFile))
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		f := strings.Split(s.Text(), ":")
		if len(f) < 4 || f[0] == "" || strings.ContainsAny(f[0][:1], "#+-") {
			continue
		}
		id, err := specs.ParseId(f[2])
		if err != nil {
			continue
		}
		if _, ok := ans.ids[f[0]]; !ok {
			ans.ids[f[0]] = id
		}
		if _, ok := ans.names[id]; !ok {
			ans.names[id] = f[0]
		}
	}
	return ans, s.Err()
}

// EntityFiles resolves the names with a passwd and a group file.
type EntityFiles struct{ users, groups *entitiesTable }

// NewEntityFiles parses the content of a passwd and of a group file.
func NewEntityFiles(passwd, group io.Reader) (*EntityFiles, error) {
	users, err := parseEntities(passwd)
	if err != nil {
		return nil, fmt.Errorf("error on read the users: %w", err)
	}
	groups, err := parseEntities(group)
	if err != nil {
		return nil, fmt.Errorf("error on read the groups: %w", err)
	}
	return &EntityFiles{users: users, groups: groups}, nil
}

func (e *EntityFiles) LookupUser(n string) (int64, bool)  { v, ok := e.users.ids[n]; return v, ok }
func (e *EntityFiles) LookupGroup(n string) (int64, bool) { v, ok := e.groups.ids[n]; return v, ok }
func (e *EntityFiles) UserName(id int64) (string, bool)   { v, ok := e.users.names[id]; return v, ok }
func (e *EntityFiles) GroupName(id int64) (string, bool)  { v, ok := e.groups.names[id]; return v, ok }

// loadEntityFiles opens the files of the rules or the default ones under
// rootDir. The latter could be missing, and their links can't point outside
// of the directory.
func loadEntityFiles(rules *specs.EntitiesRules, rootDir string) (*EntityFiles, error) {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	open := func(file, def string) (io.ReadCloser, error) {
		if file != "" {
			return os.Open(file)
		}
		info, err := root.Stat(def)
		if os.IsNotExist(err) {
			return io.NopCloser(strings.NewReader("")), nil
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s of %s is not a regular file", def, rootDir)
		}
		return root.Open(def)
	}
	passwd, err := open(rules.Passwd, "etc/passwd")
	if err != nil {
		return nil, err
	}
	defer passwd.Close()
	group, err := open(rules.Group, "etc/group")
	if err != nil {
		return nil, err
	}
	defer group.Close()
	return NewEntityFiles(passwd, group)
}
