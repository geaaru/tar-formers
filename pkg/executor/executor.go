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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	log "github.com/geaaru/tar-formers/pkg/logger"
	specs "github.com/geaaru/tar-formers/pkg/specs"
	"github.com/geaaru/tar-formers/pkg/tools"

	"golang.org/x/sync/semaphore"
)

// Mutex must be global to ensure mutual exclusion
// between different TarFormers running.
var mutex sync.Mutex

// Default Tarformers Robot instance
var optimusPrime *TarFormers = nil

type TarFileOperation struct {
	Rename      bool
	NewName     string
	NewLinkname string
	Skip        bool
}

// Function handler to
type TarFileHandlerFunc func(path, dst string,
	header *tar.Header, content io.Reader,
	opts *TarFileOperation, t *TarFormers) error

type TarFileWriterHandlerFunc func(path, newpath string,
	header *tar.Header, tw *tar.Writer,
	opts *TarFileOperation, t *TarFormers) error

type TarFormers struct {
	Config *specs.Config `yaml:"config" json:"config"`
	Logger *log.Logger   `yaml:"-" json:"-"`

	reader      io.Reader          `yaml:"-" json:"-"`
	fileHandler TarFileHandlerFunc `yaml:"-" json:"-"`

	writer            io.Writer                `yaml:"-" json:"-"`
	fileWriterHandler TarFileWriterHandlerFunc `yaml:"-" json:"-"`

	Task       *specs.SpecFile `yaml:"task,omitempty" json:"task,omitempty"`
	TaskWriter *specs.SpecFile `yaml:"task_writer,omitempty" json:"task_writer,omitempty"`

	//Using wait group to run f.Sync in parallel
	// Run f.Sync kills time processing.
	waitGroup *sync.WaitGroup
	Ctx       *context.Context
	semaphore *semaphore.Weighted

	// Source of the names of the users and of the groups.
	entities EntityResolver
	owners   *ownerMapper

	flushMutex sync.Mutex
	FlushErrs  []error

	// Task Metadata of the elaborated files
	summary *specs.TaskSummary `yaml:"task_summary,omitempty" json:"task_summary,omitempty"`
}

func SetDefaultTarFormers(t *TarFormers) {
	optimusPrime = t
}

func GetOptimusPrime() *TarFormers {
	return optimusPrime
}

func NewTarFormers(config *specs.Config) *TarFormers {
	return NewTarFormersWithLog(config, false)
}

func NewTarFormersWithLog(config *specs.Config, defLog bool) *TarFormers {
	ans := &TarFormers{
		Config:    config,
		Logger:    log.NewLogger(config),
		Task:      nil,
		waitGroup: &sync.WaitGroup{},
	}

	// Initialize logging
	if config.GetLogging().EnableLogFile && config.GetLogging().Path != "" {
		err := ans.Logger.InitLogger2File()
		if err != nil {
			ans.Logger.Fatal("Error on initialize logfile")
		}
	}

	if defLog {
		ans.Logger.SetAsDefault()
	}
	return ans
}

func (t *TarFormers) GetSummary() *specs.TaskSummary { return t.summary }

func (t *TarFormers) SetReader(reader io.Reader) {
	t.reader = reader
}

func (t *TarFormers) SetWriter(writer io.Writer) {
	t.writer = writer
}

func (t *TarFormers) HasFileHandler() bool {
	if t.fileHandler != nil {
		return true
	} else {
		return false
	}
}

func (t *TarFormers) HasFileWriterHandler() bool {
	if t.fileWriterHandler != nil {
		return true
	} else {
		return false
	}
}

func (t *TarFormers) SetFileHandler(f TarFileHandlerFunc) {
	t.fileHandler = f
}

func (t *TarFormers) SetFileWriterHandler(f TarFileWriterHandlerFunc) {
	t.fileWriterHandler = f
}

func (t *TarFormers) RunTaskWriter(task *specs.SpecFile) error {
	return t.RunTaskWriterWithContext(context.Background(), task)
}

// RunTaskWriterWithContext is RunTaskWriter with a context. The cancellation
// is checked for every entry and during the copy of the files: the archive
// written until then is incomplete. A Write blocked on the output is not
// interrupted: the caller must close the writer.
func (t *TarFormers) RunTaskWriterWithContext(ctx context.Context,
	task *specs.SpecFile) error {
	if task == nil || task.Writer == nil {
		return errors.New("Invalid task")
	}

	if len(task.Writer.ArchiveDirs) == 0 && len(task.Writer.ArchiveFiles) == 0 {

		return errors.New("No archive dirs or files defined on task")
	}

	t.Ctx = &ctx
	t.TaskWriter = task
	t.TaskWriter.Prepare()

	if t.TaskWriter.Summary {
		t.summary = specs.NewTaskSummary()
	}

	owners, err := t.newOwnerMapper(task, "/")
	if err != nil {
		return err
	}
	t.owners = owners

	tarWriter := tar.NewWriter(t.writer)
	defer tarWriter.Close()

	err = t.HandleTarFlowWriter(tarWriter)
	if err != nil {
		return err
	}

	return nil
}

func (t *TarFormers) RunTaskBridge(in, out *specs.SpecFile) error {
	if in == nil {
		return errors.New("Invalid input task")
	}

	if out == nil || out.Writer == nil {
		return errors.New("Invalid out task")
	}

	if err := checkBridge(in, out); err != nil {
		return err
	}

	t.TaskWriter = out
	t.Task = in

	t.Task.Prepare()
	t.TaskWriter.Prepare()

	if t.Task.Summary {
		t.summary = specs.NewTaskSummary()
	}

	tarWriter := tar.NewWriter(t.writer)
	defer tarWriter.Close()

	tarReader := tar.NewReader(t.reader)

	err := t.HandlerTarBridgeFlow(tarReader, tarWriter)
	if err != nil {
		return err
	}

	return nil
}

func (t *TarFormers) HandlerTarBridgeFlow(
	tarReader *tar.Reader, tarWriter *tar.Writer) error {
	return t.handleTarBridgeFlow(tarReader, tarWriter, nil)
}

func (t *TarFormers) handleTarBridgeFlow(
	tarReader *tar.Reader, tarWriter *tar.Writer, seen map[string]bool) error {
	var ans error = nil

	for {
		header, err := tarReader.Next()

		if err == io.EOF {
			err = nil
			break
		}

		if err != nil {
			ans = err
			break
		}

		name := header.Name
		linkName := ""
		if header.Typeflag == tar.TypeLink {
			linkName = header.Linkname
		}

		// Call file handler also for file that could be skipped and permit
		// to notify this to users.
		if t.HasFileHandler() && t.Task.IsFileTriggered(name) {
			opts := TarFileOperation{
				Rename:      false,
				NewName:     "",
				NewLinkname: "",
				Skip:        false,
			}

			err := t.fileHandler(name, "", header, tarReader, &opts, t)
			if err != nil {
				return err
			}

			if opts.Skip {
				t.Logger.Debug(fmt.Sprintf(
					"File %s skipped from reader callback.", header.Name))
				continue
			}

			if opts.Rename {
				name = opts.NewName
				t.Logger.Debug(fmt.Sprintf(
					"File %s renamed in %s from reader callback.",
					header.Name, name))

				if opts.NewLinkname != "" {
					linkName = opts.NewLinkname
				}
			}
		} else {

			// Drop initial / for header name
			name = strings.TrimPrefix(t.Task.GetRename(name), "/")
			if name == "" {
				continue
			}
			if linkName != "" {
				// Drop initial / for linkName
				linkName = strings.TrimPrefix(t.Task.GetRename(linkName), "/")
				if linkName == "" {
					return fmt.Errorf("empty hard link target after renaming %q", name)
				}
			}
		}

		if t.Task.IsPath2Skip(name) {
			t.Logger.Debug(fmt.Sprintf("File %s skipped by reader.", name))
			continue
		}

		fnewname := t.TaskWriter.GetRename(name)

		// Call file handler also for file that could be skipped
		// and permit to notify this to users
		if t.HasFileWriterHandler() && t.TaskWriter.IsFileTriggered(name) {
			opts := TarFileOperation{
				Rename:      false,
				NewName:     "",
				NewLinkname: "",
				Skip:        false,
			}

			err := t.fileWriterHandler(name, fnewname, header, tarWriter, &opts, t)
			if err != nil {
				return fmt.Errorf(
					"Error returned from user handler for file %s: %s",
					name, err.Error())
			}

			if opts.Skip {
				t.Logger.Debug(fmt.Sprintf(
					"File %s skipped from writer callback.", name))
				continue
			}

			if opts.Rename {
				name = opts.NewName

				if opts.NewLinkname != "" {
					linkName = opts.NewLinkname
				}

			} else {
				name = fnewname
			}
		} else if name != fnewname {
			name = fnewname
		}

		if t.TaskWriter.IsPath2Skip(name) {
			t.Logger.Debug(fmt.Sprintf("File %s skipped by writer.", name))
			continue
		}

		if seen != nil {
			key := path.Clean(name)
			if seen[key] {
				t.Logger.Debug(fmt.Sprintf("File %s already written by bridge.", name))
				continue
			}
			seen[key] = true
		}

		t.Logger.Debug(fmt.Sprintf("Processing file %s -> %s of type %d",
			header.Name, name, header.Typeflag))

		header.Name = name

		if linkName != "" && header.Typeflag == tar.TypeLink {

			t.Logger.Debug(fmt.Sprintf("On file %s change link %s -> %s",
				header.Name, header.Linkname, linkName))
			header.Linkname = linkName
		}

		// Write tar header
		err = tarWriter.WriteHeader(header)
		if err != nil {
			return fmt.Errorf(
				"Error on write header for file '%s': %s'",
				name, err.Error())
		}

		fIdentity := specs.NewFileIdentity(header.Typeflag, name)
		fIdentity.Size = header.Size

		switch header.Typeflag {
		case tar.TypeReg, tar.TypeRegA:

			var writer io.Writer = tarWriter
			hashes := tools.NewFileHashesWriter()
			if t.Task.Summary {
				writer = io.MultiWriter(
					tarWriter,
					hashes,
				)
			}

			nb, err := io.Copy(writer, tarReader)
			if err != nil {
				return fmt.Errorf(
					"Error on write file %s: %s", name, err.Error())
			}
			if nb != header.Size {
				return fmt.Errorf(
					"For file %s written %d instead of %d bytes.",
					name, nb, header.Size)
			}

			if t.Task.Summary {
				fIdentity.Checksum = &specs.FileChecksum{
					Sha512:  hashes.Sha512(),
					Md5:     hashes.MD5(),
					Blake2b: hashes.Blake2b(),
				}
			}
		}

		if t.Task.Summary && fIdentity.Name != "" {
			t.summary.AddFile(fIdentity)
		}
	}

	tarWriter.Flush()

	return ans
}

func (t *TarFormers) HandleTarFlowWriter(tarWriter *tar.Writer) error {
	imap := make(map[inodeResource]string, 0)

	// Write all directories selected
	if len(t.TaskWriter.Writer.ArchiveDirs) > 0 {
		for _, d := range t.TaskWriter.Writer.ArchiveDirs {
			err := t.InjectDir2Writer(tarWriter, d, &imap)
			if err != nil {
				return fmt.Errorf(
					"Error on inject directory %s: %w", d, err)
			}
		}

	}

	// Write all files selected
	if len(t.TaskWriter.Writer.ArchiveFiles) > 0 {
		for _, f := range t.TaskWriter.Writer.ArchiveFiles {
			info, err := os.Stat(f)
			if err != nil {
				return fmt.Errorf(
					"Error on stat file %s: %s", f, err.Error())
			}
			err = t.InjectFile2Writer(tarWriter,
				f, t.TaskWriter.GetRename(f), &info, &imap)
			if err != nil {
				return fmt.Errorf(
					"Error on inject file %s: %w", f, err)
			}
		}
	}

	return nil
}

func (t *TarFormers) RunTask(task *specs.SpecFile, dir string) error {
	return t.RunTaskWithContext(context.Background(), task, dir)
}

// RunTaskWithContext is RunTask with a context. The cancellation is checked
// for every entry and during the copy of the files: the entries extracted
// until then are left on the target directory. A Read blocked on the input
// is not interrupted: the caller must close the reader.
func (t *TarFormers) RunTaskWithContext(ctx context.Context,
	task *specs.SpecFile, dir string) error {
	if task == nil {
		return errors.New("Invalid task")
	}

	if dir == "" {
		return errors.New("Invalid export dir")
	}

	t.Task = task

	if t.Task.Summary {
		t.summary = specs.NewTaskSummary()
	}

	_, err := t.CreateDir(dir, 0755)
	if err != nil {
		return err
	}

	// Setup parallel context and semaphore
	t.Ctx = &ctx
	if task.MaxOpenFiles <= 0 {
		task.MaxOpenFiles = 10
	}
	if task.BufferSize <= 0 {
		task.BufferSize = 16
	}
	t.FlushErrs = []error{}
	t.semaphore = semaphore.NewWeighted(task.MaxOpenFiles)

	tarReader := tar.NewReader(t.reader)

	defer t.waitGroup.Wait()

	err = t.HandleTarFlow(tarReader, dir)
	if err != nil {
		return err
	}

	if len(t.FlushErrs) > 0 {
		for _, e := range t.FlushErrs {
			t.Logger.Error(e)
		}
		return errors.New("Received errors on flush files")
	}

	return nil
}

func (t *TarFormers) HandleTarFlow(tarReader *tar.Reader, dir string) error {
	var ans error = nil
	links := []specs.Link{}
	secureLinks := []*secureLink{}

	if !strings.HasSuffix(dir, "/") {
		dir = dir + "/"
	}

	t.Task.Prepare()

	secure, err := t.newSecureTarget(dir)
	if err != nil {
		return err
	}
	if secure != nil {
		defer secure.Close()
	}
	var owners *ownerMapper
	if t.Task.SameOwner {
		if owners, err = t.newOwnerMapper(t.Task, dir); err != nil {
			return err
		}
	} else if t.Task.IdMaps != nil {
		return errors.New("id_maps requires same_owner")
	}

	for {
		if err := t.ctxErr(); err != nil {
			return err
		}

		header, err := tarReader.Next()
		newDir := false

		if err == io.EOF {
			err = nil
			break
		}

		if err != nil {
			ans = err
			break
		}

		if secure != nil {
			if err := secure.check(header); err != nil {
				return err
			}
			if secure.skip(header) {
				t.Logger.Debug(fmt.Sprintf("File %s skipped.", header.Name))
				continue
			}
		}

		absPath := "/" + header.Name
		targetPath := filepath.Join(dir, header.Name)
		var name, linkName string

		if header.Typeflag == tar.TypeLink {
			linkName = header.Linkname
		}

		// Call file handler also for file that could be skipped and permit
		// to notify this to users.
		if t.HasFileHandler() && t.Task.IsFileTriggered(absPath) {
			opts := TarFileOperation{
				Rename:      false,
				NewName:     "",
				NewLinkname: "",
				Skip:        false,
			}

			err := t.fileHandler(absPath, dir, header, tarReader, &opts, t)
			if err != nil {
				return err
			}

			if opts.Skip {
				t.Logger.Debug(fmt.Sprintf("File %s skipped.", header.Name))
				continue
			}

			if opts.Rename {
				name = opts.NewName
				if strings.HasPrefix(name, "/") {
					absPath = name
				} else {
					absPath = "/" + name
				}

				targetPath = filepath.Join(dir, name)
				if opts.NewLinkname != "" {
					linkName = opts.NewLinkname
				}
			} else {
				name = header.Name
			}
		} else {
			rename := t.Task.GetRename(absPath)
			if rename != absPath {
				absPath = rename
				targetPath = filepath.Join(dir, rename)
			}
			// Drop initial / for header name
			if rename[0:1] == "/" {
				name = rename[1:]
			} else {
				name = rename
			}
			if linkName != "" {
				rename = t.Task.GetRename(linkName)
				// Drop initial /
				if rename[0:1] == "/" {
					linkName = rename[1:]
				} else {
					linkName = rename
				}
			}

		}

		if t.Task.IsPath2Skip(absPath) {
			t.Logger.Debug(fmt.Sprintf("File %s skipped.", name))
			continue
		}

		info := header.FileInfo()

		if t.Config.GetLogging().Level == "debug" {
			t.Logger.Debug(fmt.Sprintf(
				"Parsing file %s [%s (%s) - %d, %s - %d] %s (%s).",
				header.Name, name, header.Uname, header.Uid, header.Gname,
				header.Gid, info.Mode(), header.Linkname))
		}

		fIdentity := specs.NewFileIdentity(header.Typeflag, name)
		fIdentity.Size = header.Size

		if secure != nil {
			switch header.Typeflag {
			case tar.TypeLink:
				secureLinks = append(secureLinks, &secureLink{name: name, target: linkName, header: header})
			case tar.TypeSymlink:
				secureLinks = append(secureLinks, &secureLink{name: name, target: header.Linkname, header: header})
			default:
				if fIdentity.Checksum, err = secure.extract(name, header, tarReader, owners); err != nil {
					return err
				}
			}
			if t.Task.Summary && fIdentity.Name != "" {
				t.summary.AddFile(fIdentity)
			}
			continue
		}

		switch header.Typeflag {
		case tar.TypeDir:
			newDir, err = t.CreateDir(targetPath, info.Mode())
			if err != nil {
				return fmt.Errorf("Error on create directory %s: %s",
					targetPath, err.Error())
			}
		case tar.TypeReg, tar.TypeRegA:
			fIdentity.Checksum, err = t.CreateFile(
				dir, name, info.Mode(), tarReader, header)
			if err != nil {
				return err
			}
		case tar.TypeLink:
			t.Logger.Debug(fmt.Sprintf("Path %s is a hardlink to %s.",
				name, header.Linkname))
			links = append(links,
				specs.Link{
					Path:     targetPath,
					Linkname: filepath.Join(dir, linkName),
					Name:     name,
					Mode:     info.Mode(),
					TypeFlag: header.Typeflag,
					Meta:     specs.NewFileMeta(header),
				})
		case tar.TypeSymlink:
			t.Logger.Debug(fmt.Sprintf("Path %s is a symlink to %s.",
				name, header.Linkname))
			links = append(links,
				specs.Link{
					Path:     targetPath,
					Linkname: header.Linkname,
					Name:     name,
					Mode:     info.Mode(),
					TypeFlag: header.Typeflag,
					Meta:     specs.NewFileMeta(header),
				})
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			err := t.CreateBlockCharFifo(targetPath, info.Mode(), header)
			if err != nil {
				return err
			}

		}

		// Set this an option
		switch header.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeRegA, tar.TypeBlock, tar.TypeChar, tar.TypeFifo:
			meta := specs.NewFileMeta(header)
			if header.Typeflag != tar.TypeDir || newDir || (!newDir && t.Task.OverwritePerms2Dir()) {
				if err := owners.extract(name, &meta); err != nil {
					return err
				}
				err := t.SetFileProps(targetPath, &meta, false)
				if err != nil {
					return err
				}
			}
		}

		if t.Task.Summary && fIdentity.Name != "" {
			t.summary.AddFile(fIdentity)
		}

	}

	for _, l := range secureLinks {
		if err := t.ctxErr(); err != nil {
			return err
		}
		if err := secure.link(l, owners); err != nil {
			return err
		}
	}

	// Create all links
	if len(links) > 0 {
		//links = t.GetOrderedLinks(links)
		for i := range links {
			if err := t.ctxErr(); err != nil {
				return err
			}
			if err := owners.extract(links[i].Name, &links[i].Meta); err != nil {
				return err
			}
			err := t.CreateLink(links[i])
			if err != nil {
				return err
			}

			// TODO: check if call setProps to links files too.
			err = t.SetFileProps(links[i].Path, &links[i].Meta, true)
			if err != nil {
				return err
			}
		}
	}

	return ans
}
