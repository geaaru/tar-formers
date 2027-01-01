# tar-formers

[![Build on push](https://github.com/geaaru/tar-formers/actions/workflows/push.yml/badge.svg)](https://github.com/geaaru/tar-formers/actions/workflows/push.yml)

A library and tool to modify tar flows/streams at runtime.

The tool `tar-formers` was born to be a helpful tool for testing the
library tar-formers that is mainly used by the [anise](https://github.com/macaroni-os/anise) the
[Macaroni OS](https://github.com/macaroni-os/) PMS.
But could be used as static binary for archiving the directories, and files in different
compressions as an alternative to `tar` binary and apply renames, and filters at runtime.

```bash
Copyright © 2021-2026 Daniele Rondina <geaaru@macaronios.org>

Tar-formers - A golang tool to control tar flows/streams

Usage:
   [command]

Available Commands:
  archive       Archive one or more directories to a tarball.
  bridge        Extract a stdin flow or an input tarball and bridge it to tar output stream or file.
  completion    Generate the autocompletion script for the specified shell
  docker-cp     Copy files from a docker container path to a specified directory or to a file.
  docker-export Export the files a docker container to a specified directory or to a file.
  docker-flat   Create a flatten docker image from a source image.
  docker-import Create a docker image from a directory or a tarball.
  help          Help about any command
  portal        Extract a stdin flow or a tar file to a specified directory.

Flags:
  -c, --config string   Tarformers configuration file
  -d, --debug           Enable debug output.
  -h, --help            help for this command
  -v, --version         version for this command

Use " [command] --help" for more information about a command.
```

## Export docker container to a directory and apply filter

```bash
$> tar-formers docker-export <container-id> --todir ./tmp
```

***
The `docker export` command at the moment doesn't set the
Uname and Gname attribute of the tarball flow so, you
can't use it with map_entities feature.
***

## Export docker container to a tarball and apply filter

The type of the compression is automatically detected by the
extension of the filename.

```bash
$> tar-formers docker-export <container-id> --to /mycontaincer.tar.gz --specs specs.yml
```

The option `--to` accepts the `-` for write flow to stdout.

## Copy files from a docker container to a directory and apply filter

```bash
$> tar-formers docker-cp <container-id> <container-src-path> --todir ./tmp --specs specs.yml
```

## Copy files from a docker container to a tarball and apply filter

```bash
$> tar-formers docker-cp <container-id> <container-src-path> --to /myfiles.tar.gz ./tmp --specs specs.yml
```


## Create a docker image from with the content of a directory filtered

```bash
$> tar-formers docker-import geaaru/tar-formers:latest --dir ./tmp --platform amd64 \
    -m "My image" --change 'ENTRYPOINT ["/bin/sh"]' --specs specs.yml
```

## Create a docker image from a tarball filtered

```bash
$> tar-formers di geaaru/tar-formers:latest --file container.tar --platform amd64 \
    -m "My image" --change 'ENTRYPOINT ["/bin/sh"]' --specs specs.yml
```

NOTE: The supported files for the option `--file` are: gzip|gz,zstd,xz,bzip2|bz2,tar

## Extract tar flow related to a specific rules from stdin

```bash
$> tar -cpf - ./pkg | tar-formers portal --stdin --specs rules.yaml --to ./tmp
```

## Extract tar flow related to a specific rules from tar file compressed in gzip

```bash
$> tar-formers portal --file test.tar.gz --to ./tmp -d --specs rules.yaml
```

### Rules YAML file

`tar-formers` takes a rules YAML file in this format:

```yaml
# Author: geaaru@sabayonlinux.org
# tar-formers example specs file.

# Define the list of path prefix that are accepted
# If the tar entity doesn't match with the defined
# prefix will be ignored.
# An empty list means accept all.
match_prefix:
#- "/etc/"
# NOTE: for tarball with relative path you need
# consider to add an additional slash at begin.
# - "/./pkg/"

# Define the list of regex used to match the paths
# to ignore. This check is done after the match prefix
# rules.
ignore_regexes:
# - "^/var/pkg"
#  - "^/./pkg/specs"


# Define the list of files to ignore.
ignore_files:
  - "/.dockerenv"

# Define the list of files to rename
rename:
  - source: "/etc/resolv.conf"
    dest: "/etc/resolv.conf.example"

# Remap the uids and the gids of the archive.
remap_uids:
  "100": "101"
remap_gids:
  "1000": "1001"

# Remap the names of the users and of the groups of the archive
# to an id or to another name.
remap_users:
  portage: "250"
remap_groups:
  www-data: apache

# Set the same owner present on tarfile. It's
# required by the options that map the owners. Default true for
# the API, false for this file.
same_owner: false

# Set the access and modification time present on tar header. Default false.
same_chtimes: true

# Using the user/group names present on tar header and resolve it.
# Default false.
# map_entities: true

# Warning on create hardlink and sym
broken_links_fatal: false
```

### Owners of the files

The owner of an entry is mapped in two steps:

1. the identity. The first rule that matches is used, for the user and for the
   group separately:
   1. `remap_users`, `remap_groups`: the name of the archive is replaced by an
      id or by the id of another name. A name that doesn't exist is an error;
   2. `map_entities: true`: the id of the same name;
   3. `remap_uids`, `remap_gids`: the id of the archive is replaced;
   4. otherwise the id of the archive;
2. `id_maps`: the id of the first step is moved according to the ranges, like
   with the idmap of the containers.

```yaml
same_owner: true

map_entities: true
entities:
  # Files with the format of /etc/passwd and /etc/group. By default the
  # extraction reads those already present on the target directory and the
  # creation of an archive those of the host.
  # passwd: /etc/passwd
  # group: /etc/group
  # Names not found by map_entities: keep (use the id) or error.
  unresolved: keep

id_maps:
  uids:
    - {from: 0, to: 100000, size: 65536}
  gids:
    - {from: 0, to: 100000, size: 65536}
  # Ids outside of the ranges: error, keep or the id to use.
  unmapped: error
```

With this example an entry of the user `mysql` is assigned to the uid of
`mysql` of the target rootfs, i.e. 60, that on the filesystem is 100060.

The names are read before the extraction: an archive can't define the ids of
its own names. To use another source, for example the specs of
[entities](https://github.com/geaaru/entities), implement `EntityResolver` and
use `SetEntityResolver`.

On creation of an archive the steps are in the opposite order: `id_maps` is
used from `to` to `from`, so the same ranges restore the original ids, then the
`remap_*` rules are applied to the result.

The `bridge` commands don't apply these rules and refuse `id_maps`.

### Archives not trusted

By default the archives are trusted: their paths and their links can write
outside of the target directory. The section `security` (or the option
`--secure` of `portal`) enables a different extraction:

```yaml
security:
  enabled: true
  # Existing links on the parents of an entry: refuse, or inside (followed
  # only inside the target directory, i.e. for a merged /usr).
  symlink_parents: refuse
  # Symlinks to an absolute path or outside of the target: refuse or allow.
  # A rootfs normally needs allow.
  escaping_symlinks: refuse
  # Char and block devices: refuse, skip or allow.
  devices: refuse
  # Setuid, setgid and capabilities of the files: strip, refuse or allow.
  setid: strip
  # 0 for unlimited. The entries skipped are counted too.
  max_entries: 100000
  max_file_size: 1073741824
  max_total_size: 10737418240
```

* The entries with an absolute path or with `..`, and the hardlinks to these
  paths, are always refused.
* Every operation, also on owner, permissions, times and attributes, is
  relative to the parent directory already opened and doesn't follow the links.
* Only the attributes `user.*`, the ACLs and, with `setid: allow`, the
  capabilities are extracted.
* The first entry refused stops the extraction: the previous files remain on
  the target. The error is an `EntryError`, to compare with `ErrUnsafePath`,
  `ErrSymlink`, `ErrUnsafeLink`, `ErrDevice`, `ErrSetid`, `ErrLimit`, etc.
* `escaping_symlinks` protects who reads the files after the extraction only from
  the direct links: a chain of links must be verified by the reader.
* There aren't limits by default.

## Golang API

Hereinafter, an example about using `tar-formers` API:

```go

  // Initialize default tarformers instance
  // to use the config object used by the library.
  cfg := tarf_specs.NewConfig(c.Viper)
  cfg.GetLogging().Level = "warning"

  t := tarf.NewTarFormersWithLog(cfg, true)
  tarf.SetDefaultTarFormers(t)

  // Untar file
  in, err := os.Open(srcTarfile)
  if err != nil {
    return err
  }
  defer in.Close()

  spec := tarf_specs.NewSpecFile()
  spec.SameOwner = true
  spec.EnableMutex = true
  spec.OverwritePerms = true
  spec.IgnoreFiles = []string{
    "/dev",
    "/.dockerenv",
  }

  tarformers := tarf.NewTarFormers(tarf.GetOptimusPrime().Config)
  tarformers.SetReader(in)

  if modifier != nil && len(protectedFiles) > 0 {
    tarformers.SetFileHandler(modifier)

      spec.TriggeredFiles = protectedFiles
  }

  return tarformers.RunTask(spec, dst)
```
