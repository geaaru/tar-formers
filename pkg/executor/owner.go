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

	specs "github.com/geaaru/tar-formers/pkg/specs"
)

// idMapper maps the users or the groups.
type idMapper struct {
	kind        string
	remapIds    map[int64]int64
	remapNames  map[string]string
	ranges      []specs.IdMap
	unmapped    int64
	hasUnmapped bool
	keep        bool

	entities bool // Use the names of the archive.
	strict   bool // A name not resolved is an error.
	lookup   func(string) (int64, bool)
	name     func(int64) (string, bool)
}

// ownerMapper maps the owners of the entries. The mapping has two steps:
//
//  1. the identity: remap_users/remap_groups, then the names if map_entities
//     is enabled, then remap_uids/remap_gids. The first that matches wins,
//     otherwise the id remains the same;
//  2. id_maps, applied to the id of the first step.
//
// So with a rootfs of an unprivileged container the names are resolved with
// the ids of the container and then shifted. On creation of an archive the
// steps are in the opposite order.
type ownerMapper struct{ user, group *idMapper }

// newOwnerMapper returns nil if the spec doesn't define a mapping.
func (t *TarFormers) newOwnerMapper(s *specs.SpecFile, rootDir string) (*ownerMapper, error) {
	if !s.MapEntities && s.IdMaps == nil && len(s.RemapUids) == 0 && len(s.RemapGids) == 0 &&
		len(s.RemapUsers) == 0 && len(s.RemapGroups) == 0 {
		return nil, nil
	}
	rules := &specs.EntitiesRules{}
	if s.Entities != nil {
		rules = s.Entities
	}
	rules, err := rules.WithDefaults()
	if err != nil {
		return nil, err
	}

	build := func(kind string, ids, names map[string]string) (*idMapper, bool) {
		m := &idMapper{kind: kind, remapIds: map[int64]int64{}, remapNames: names,
			entities: s.MapEntities, strict: rules.Unresolved == specs.PolicyError,
			lookup: func(string) (int64, bool) { return 0, false },
			name:   func(int64) (string, bool) { return "", false }}
		for k, v := range ids {
			from, ferr := specs.ParseId(k)
			to, terr := specs.ParseId(v)
			if ferr != nil || terr != nil {
				err = errors.Join(err, fmt.Errorf("invalid remap of the %s %q to %q", kind, k, v))
			}
			m.remapIds[from] = to
		}
		resolve := s.MapEntities
		for _, v := range names {
			if v == "" {
				err = errors.Join(err, fmt.Errorf("empty value on the remap of the %s names", kind))
			}
			if _, perr := specs.ParseId(v); perr != nil {
				resolve = true
			}
		}
		return m, resolve
	}
	user, resolveUsers := build("user", s.RemapUids, s.RemapUsers)
	group, resolveGroups := build("group", s.RemapGids, s.RemapGroups)
	if s.IdMaps != nil {
		err = errors.Join(err, s.IdMaps.Validate())
		id, defined, keep, _ := s.IdMaps.UnmappedId() // Already validated.
		user.ranges, group.ranges = s.IdMaps.Uids, s.IdMaps.Gids
		for _, m := range []*idMapper{user, group} {
			m.unmapped, m.hasUnmapped, m.keep = id, defined, keep
		}
	}
	if err != nil {
		return nil, err
	}

	if resolveUsers || resolveGroups {
		// The names are resolved before the extraction: the archive can't
		// define the ids of its own names.
		e := t.entities
		if e == nil {
			if e, err = loadEntityFiles(rules, rootDir); err != nil {
				return nil, fmt.Errorf("error on load the entities: %w", err)
			}
		}
		user.lookup, user.name = e.LookupUser, e.UserName
		group.lookup, group.name = e.LookupGroup, e.GroupName
	}
	return &ownerMapper{user: user, group: group}, nil
}

func (m *idMapper) shift(id int64, reverse bool) (int64, error) {
	if len(m.ranges) == 0 {
		return id, nil
	}
	for _, r := range m.ranges {
		from, to := r.From, r.To
		if reverse {
			from, to = to, from
		}
		if id >= from && id < from+r.Size {
			return to + id - from, nil
		}
	}
	switch {
	case m.hasUnmapped:
		return m.unmapped, nil
	case m.keep:
		return id, nil
	}
	return 0, fmt.Errorf("%w: %s %d", ErrUnmappedId, m.kind, id)
}

// identity is the first step of the extraction.
func (m *idMapper) identity(id int64, name string) (int64, error) {
	if name != "" {
		if v, ok := m.remapNames[name]; ok {
			if n, err := specs.ParseId(v); err == nil {
				return n, nil
			}
			if n, ok := m.lookup(v); ok {
				return n, nil
			}
			return 0, fmt.Errorf("%w: %s %s (remap of %s)", ErrUnknownEntity, m.kind, v, name)
		}
		if m.entities {
			if n, ok := m.lookup(name); ok {
				return n, nil
			}
			if m.strict {
				return 0, fmt.Errorf("%w: %s %s", ErrUnknownEntity, m.kind, name)
			}
		}
	}
	if n, ok := m.remapIds[id]; ok {
		return n, nil
	}
	return id, nil
}

func (m *idMapper) extract(id int, name string) (int, error) {
	// A value out of range would be truncated by chown, i.e. to 0.
	if int64(id) < 0 || int64(id) > specs.MaxId {
		return 0, fmt.Errorf("%w: %s %d", ErrInvalidOwner, m.kind, id)
	}
	n, err := m.identity(int64(id), name)
	if err != nil {
		return 0, err
	}
	n, err = m.shift(n, false)
	return int(n), err
}

func (m *idMapper) archive(id int, name string) (int, string, error) {
	disk := int64(uint32(id))
	n, err := m.shift(disk, true)
	if err != nil {
		return 0, "", err
	}
	nameOf := func(id int64) string {
		s, _ := m.name(id)
		return s
	}
	switch {
	case m.entities:
		name = nameOf(n)
	case n != disk:
		name = "" // It's the name of the id not mapped.
	}
	if v, ok := m.remapNames[name]; ok && name != "" {
		if id, err := specs.ParseId(v); err == nil {
			return int(id), nameOf(id), nil
		}
		// The archive contains the name: the id is used only as fallback.
		if id, ok := m.lookup(v); ok {
			n = id
		}
		return int(n), v, nil
	}
	if v, ok := m.remapIds[n]; ok {
		return int(v), nameOf(v), nil
	}
	return int(n), name, nil
}

// extract maps the owner of an entry of the archive.
func (o *ownerMapper) extract(path string, meta *specs.FileMeta) error {
	if o == nil {
		return nil
	}
	uid, uerr := o.user.extract(meta.Uid, meta.Uname)
	gid, gerr := o.group.extract(meta.Gid, meta.Gname)
	if err := errors.Join(uerr, gerr); err != nil {
		return &EntryError{Path: path, Err: err}
	}
	meta.Uid, meta.Gid = uid, gid
	return nil
}

// archive maps the owner of a file to write on the archive.
func (o *ownerMapper) archive(path string, h *tar.Header) error {
	if o == nil {
		return nil
	}
	uid, uname, uerr := o.user.archive(h.Uid, h.Uname)
	gid, gname, gerr := o.group.archive(h.Gid, h.Gname)
	if err := errors.Join(uerr, gerr); err != nil {
		return &EntryError{Path: path, Err: err}
	}
	h.Uid, h.Gid, h.Uname, h.Gname = uid, gid, uname, gname
	return nil
}

// checkBridge refuses the rules that a bridge can't apply, because it doesn't
// use the filesystem.
func checkBridge(tasks ...*specs.SpecFile) error {
	for _, s := range tasks {
		if s != nil && s.Security != nil && s.Security.Enabled {
			return errors.New("the security rules aren't supported by the bridge")
		}
		if s != nil && s.IdMaps != nil {
			return errors.New("the id_maps rules aren't supported by the bridge")
		}
	}
	return nil
}
