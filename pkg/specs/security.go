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
package specs

import (
	"errors"
	"fmt"
	"math"
	"strconv"
)

const (
	PolicyAllow  = "allow"
	PolicyRefuse = "refuse"
	PolicySkip   = "skip"
	PolicyStrip  = "strip"
	PolicyInside = "inside"
	PolicyKeep   = "keep"
	PolicyError  = "error"

	// MaxId is the last valid uid/gid: 2^32-1 means "don't change" for chown.
	MaxId = math.MaxUint32 - 1
)

// SecurityRules defines the extraction of the archives not trusted. Without
// it (or with Enabled false) the extraction doesn't validate the entries.
type SecurityRules struct {
	Enabled bool `yaml:"enabled" json:"enabled"`

	// Symlinks already present on the parent directories of an entry:
	// refuse (default) or inside (followed, but only inside the target).
	SymlinkParents string `yaml:"symlink_parents,omitempty" json:"symlink_parents,omitempty"`
	// Symlinks with an absolute target or with a target outside of the
	// extraction directory: refuse (default) or allow. In any case they are
	// never followed outside of the directory by the extraction.
	EscapingSymlinks string `yaml:"escaping_symlinks,omitempty" json:"escaping_symlinks,omitempty"`
	// Char and block devices: refuse (default), skip or allow.
	Devices string `yaml:"devices,omitempty" json:"devices,omitempty"`
	// Setuid and setgid bits and capabilities of the files: strip
	// (default), refuse or allow.
	Setid string `yaml:"setid,omitempty" json:"setid,omitempty"`

	// Limits, 0 for unlimited. The entries skipped are counted too.
	MaxEntries   int64 `yaml:"max_entries,omitempty" json:"max_entries,omitempty"`
	MaxFileSize  int64 `yaml:"max_file_size,omitempty" json:"max_file_size,omitempty"`
	MaxTotalSize int64 `yaml:"max_total_size,omitempty" json:"max_total_size,omitempty"`
}

// IdMap maps the ids From..From+Size-1 of the archive to To..To+Size-1 of the
// filesystem, like the idmap of the containers.
type IdMap struct {
	From int64 `yaml:"from" json:"from"`
	To   int64 `yaml:"to" json:"to"`
	Size int64 `yaml:"size" json:"size"`
}

// IdMaps are the ranges of the ids. The extraction uses them from the archive
// to the filesystem, the creation of an archive in the opposite direction:
// the same rules restore the original ids.
type IdMaps struct {
	Uids []IdMap `yaml:"uids,omitempty" json:"uids,omitempty"`
	Gids []IdMap `yaml:"gids,omitempty" json:"gids,omitempty"`
	// Ids outside of the ranges: error (default), keep or the id to use.
	Unmapped string `yaml:"unmapped,omitempty" json:"unmapped,omitempty"`
}

// EntitiesRules defines the files used to resolve the names.
type EntitiesRules struct {
	// Files in the format of /etc/passwd and /etc/group. By default the
	// extraction uses those already present on the target directory and the
	// creation those of the host.
	Passwd string `yaml:"passwd,omitempty" json:"passwd,omitempty"`
	Group  string `yaml:"group,omitempty" json:"group,omitempty"`
	// Names not found by map_entities: keep (default, use the id) or error.
	Unresolved string `yaml:"unresolved,omitempty" json:"unresolved,omitempty"`
}

func policy(key string, value *string, values ...string) error {
	if *value == "" {
		*value = values[0]
	}
	for _, v := range values {
		if v == *value {
			return nil
		}
	}
	return fmt.Errorf("invalid %s %q: use one of %v", key, *value, values)
}

// WithDefaults validates the rules and returns a copy with the defaults.
func (r SecurityRules) WithDefaults() (*SecurityRules, error) {
	err := errors.Join(
		policy("security.symlink_parents", &r.SymlinkParents, PolicyRefuse, PolicyInside),
		policy("security.escaping_symlinks", &r.EscapingSymlinks, PolicyRefuse, PolicyAllow),
		policy("security.devices", &r.Devices, PolicyRefuse, PolicySkip, PolicyAllow),
		policy("security.setid", &r.Setid, PolicyStrip, PolicyRefuse, PolicyAllow),
	)
	if r.MaxEntries < 0 || r.MaxFileSize < 0 || r.MaxTotalSize < 0 {
		err = errors.Join(err, errors.New("the limits of security can't be negative"))
	}
	return &r, err
}

// WithDefaults validates the rules and returns a copy with the defaults.
func (r EntitiesRules) WithDefaults() (*EntitiesRules, error) {
	return &r, policy("entities.unresolved", &r.Unresolved, PolicyKeep, PolicyError)
}

// ParseId reads an uid or a gid.
func ParseId(s string) (int64, error) {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil || n > MaxId {
		return 0, fmt.Errorf("invalid id %q", s)
	}
	return int64(n), nil
}

// UnmappedId returns the id for the ids not mapped. With keep is true the id
// isn't modified; without an id and keep they are an error.
func (m *IdMaps) UnmappedId() (id int64, defined, keep bool, err error) {
	switch m.Unmapped {
	case "", PolicyError:
		return 0, false, false, nil
	case PolicyKeep:
		return 0, false, true, nil
	}
	if id, err = ParseId(m.Unmapped); err != nil {
		return 0, false, false, fmt.Errorf(
			"invalid id_maps.unmapped %q: use error, keep or an id", m.Unmapped)
	}
	return id, true, false, nil
}

// Validate checks the ranges. They can't overlap, otherwise the result
// depends on their order and it isn't reversible.
func (m *IdMaps) Validate() error {
	if len(m.Uids) == 0 && len(m.Gids) == 0 {
		return errors.New("id_maps without uids and gids")
	}
	_, _, _, err := m.UnmappedId()
	for key, ranges := range map[string][]IdMap{"uids": m.Uids, "gids": m.Gids} {
		for i, r := range ranges {
			if r.Size <= 0 || r.Size > MaxId+1 || r.From < 0 || r.To < 0 ||
				r.From > MaxId+1-r.Size || r.To > MaxId+1-r.Size {
				err = errors.Join(err, fmt.Errorf("invalid range %+v on id_maps.%s", r, key))
				continue
			}
			for _, o := range ranges[:i] {
				if (r.From < o.From+o.Size && o.From < r.From+r.Size) ||
					(r.To < o.To+o.Size && o.To < r.To+r.Size) {
					err = errors.Join(err, fmt.Errorf("the ranges %+v and %+v of id_maps.%s overlap", o, r, key))
				}
			}
		}
	}
	return err
}
