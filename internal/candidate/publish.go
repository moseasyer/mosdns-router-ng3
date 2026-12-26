package candidate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// publishedFileMode is the mode every published range artifact carries: both
// files are reference data read by an unprivileged process in another service,
// not router state.
const publishedFileMode = 0o644

// fileOps are the file operations range publication is built from. They are a
// field set rather than direct calls so a test can make one of them fail and
// observe what the caller is left with.
type fileOps struct {
	syncFile func(*os.File) error
	syncDir  func(string) error
	rename   func(string, string) error
	remove   func(string) error
}

func defaultFileOps() fileOps {
	return fileOps{
		syncFile: func(file *os.File) error { return file.Sync() },
		syncDir:  syncDirectory,
		rename:   os.Rename,
		remove:   os.Remove,
	}
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	syncErr := directory.Sync()
	closeErr := directory.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

// resolvedFileOps returns the source's injected file operations with the real
// ones filled in for any field a caller left unset, so a zero-value source or a
// test overriding one step cannot panic on the rest.
func (s *HTTPCloudflareSource) resolvedFileOps() fileOps {
	ops := s.ops
	defaults := defaultFileOps()
	if ops.syncFile == nil {
		ops.syncFile = defaults.syncFile
	}
	if ops.syncDir == nil {
		ops.syncDir = defaults.syncDir
	}
	if ops.rename == nil {
		ops.rename = defaults.rename
	}
	if ops.remove == nil {
		ops.remove = defaults.remove
	}
	return ops
}

// publishDocument is one file in a publication: its path, its contents, and
// the name a failure uses when it has to say which file could not be published.
type publishDocument struct {
	name     string
	path     string
	contents []byte
}

// publishDocuments writes the documents as one publication.
//
// The two range artifacts cannot be renamed into place as one operation, so
// every document is staged, flushed and closed before any of them is published,
// and every existing target is backed up before the first rename. A failure at
// any step restores every file that step had already replaced, in the reverse of
// the order it was replaced, so a failed publication leaves the previous pair
// byte for byte and the operator is never left with a half-published update. A
// restore that fails itself keeps its backup, which is then the only copy of
// what was published before, and names it in the error rather than cleaning it
// up. A first publication with no previous files removes what its failed attempt
// created.
//
// A process killed between the two renames is the one failure this cannot roll
// back; each file is still whole, and ReadPublished reports the surviving
// disagreement through Consistent until the next publication replaces both.
func publishDocuments(documents []publishDocument, ops fileOps) (err error) {
	if len(documents) == 0 {
		return errors.New("there is nothing to publish")
	}
	seen := make(map[string]bool, len(documents))
	for _, document := range documents {
		if document.path == "" {
			return fmt.Errorf("%s: a publication path is required", document.name)
		}
		if seen[document.path] {
			return fmt.Errorf("%s: published twice in one publication", document.path)
		}
		seen[document.path] = true
		directory := filepath.Dir(document.path)
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return fmt.Errorf("%s: create %s: %w", document.path, directory, err)
		}
	}

	// Every document is staged and flushed before any of them is published, so a
	// failure to write one happens before the pair starts to change.
	staged := make([]stagedFile, len(documents))
	for index, document := range documents {
		published, err := stageFile(document.path, document.contents, ops)
		if err != nil {
			return err
		}
		staged[index] = published
		defer staged[index].discard(&err, ops)
	}

	backups := make([]backupFile, len(documents))
	for index, document := range documents {
		taken, err := takeBackup(document.path, ops)
		if err != nil {
			return err
		}
		backups[index] = taken
		defer backups[index].discard(&err, ops)
	}

	// What each step below owes a rollback, step by step, so no branch can return
	// without one:
	//
	//   a rename fails      -> nothing was replaced: no restore is owed
	//   a directory flush fails -> every document replaced so far is owed a restore
	//   no failure          -> nothing is owed
	//
	// Every replaced document is restored, in the reverse of the order it was
	// replaced, and each on its own, so one that cannot be restored does not stop
	// the others from being attempted.
	var replaced []int
	defer func() {
		if err == nil {
			return
		}
		var failures []error
		for index := len(replaced) - 1; index >= 0; index-- {
			document := documents[replaced[index]]
			if rollbackErr := rollbackOne(document.name, document.path, &backups[replaced[index]], ops); rollbackErr != nil {
				failures = append(failures, rollbackErr)
			}
		}
		if len(failures) > 0 {
			err = errors.Join(err, errors.Join(failures...))
		}
	}()

	for index, document := range documents {
		if err = ops.rename(staged[index].path, document.path); err != nil {
			return fmt.Errorf("%s: publish %s: %w", document.path, document.name, err)
		}
		staged[index].path = ""
		replaced = append(replaced, index)
		if err = ops.syncDir(filepath.Dir(document.path)); err != nil {
			return fmt.Errorf("%s: sync %s directory: %w", document.path, document.name, err)
		}
	}
	return nil
}

// stagedFile is a file written next to its target and waiting to be renamed over
// it. A staged file that is never published is removed; one that cannot be
// removed is reported, because a leftover copy of a published artifact is state
// nothing manages.
type stagedFile struct {
	path string
}

func stageFile(target string, contents []byte, ops fileOps) (stagedFile, error) {
	staged, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".*.tmp")
	if err != nil {
		return stagedFile{}, fmt.Errorf("%s: create temporary file: %w", target, err)
	}
	path := staged.Name()
	cleanup := true
	defer func() {
		if !cleanup {
			return
		}
		_ = staged.Close()
		_ = os.Remove(path)
	}()
	if err := staged.Chmod(publishedFileMode); err != nil {
		return stagedFile{}, fmt.Errorf("%s: set temporary file mode: %w", target, err)
	}
	if _, err := staged.Write(contents); err != nil {
		return stagedFile{}, fmt.Errorf("%s: write temporary file: %w", target, err)
	}
	if err := ops.syncFile(staged); err != nil {
		return stagedFile{}, fmt.Errorf("%s: sync temporary file: %w", target, err)
	}
	if err := staged.Close(); err != nil {
		return stagedFile{}, fmt.Errorf("%s: close temporary file: %w", target, err)
	}
	cleanup = false
	return stagedFile{path: path}, nil
}

// discard removes a staged file that was never published. A leftover is joined
// onto the caller's error rather than dropped.
func (s *stagedFile) discard(err *error, ops fileOps) {
	if s.path == "" {
		return
	}
	if removeErr := ops.remove(s.path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		*err = errors.Join(*err, fmt.Errorf("remove %s: %w", s.path, removeErr))
	}
}

// backupFile is a copy of a published file, taken before publication so a failed
// publication can put it back. A target that did not exist has nothing to copy,
// and a rollback for it removes the file the failed publication created.
type backupFile struct {
	path    string
	existed bool
	keep    bool
}

func takeBackup(target string, ops fileOps) (backupFile, error) {
	backup := backupFile{}
	contents, err := os.ReadFile(target)
	if errors.Is(err, os.ErrNotExist) {
		return backup, nil
	}
	if err != nil {
		return backup, fmt.Errorf("%s: read the published file: %w", target, err)
	}
	copied, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".*.bak")
	if err != nil {
		return backup, fmt.Errorf("%s: create backup: %w", target, err)
	}
	backup.path = copied.Name()
	cleanup := true
	defer func() {
		if !cleanup {
			return
		}
		_ = copied.Close()
		_ = os.Remove(backup.path)
	}()
	if err := copied.Chmod(publishedFileMode); err != nil {
		return backup, fmt.Errorf("%s: set backup mode: %w", target, err)
	}
	if _, err := copied.Write(contents); err != nil {
		return backup, fmt.Errorf("%s: write backup: %w", target, err)
	}
	if err := ops.syncFile(copied); err != nil {
		return backup, fmt.Errorf("%s: sync backup: %w", target, err)
	}
	if err := copied.Close(); err != nil {
		return backup, fmt.Errorf("%s: close backup: %w", target, err)
	}
	cleanup = false
	backup.existed = true
	return backup, nil
}

// restore puts the previous contents of a target back after a failed
// publication: by renaming the backup over a file that existed before, and by
// removing a file the failed publication created when there was none. The
// receiver is a pointer because a rollback that succeeds has to be visible to
// the deferred cleanup that runs after it.
func (b *backupFile) restore(target string, ops fileOps) error {
	if !b.existed {
		if err := ops.remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := ops.rename(b.path, target); err != nil {
		return err
	}
	return ops.syncDir(filepath.Dir(target))
}

// discard removes a backup that is no longer needed: either because the
// publication succeeded, or because a rollback already renamed it back, in which
// case the path is simply gone. A backup that is still the only copy of the
// previous contents is kept and named in the failure instead.
func (b *backupFile) discard(err *error, ops fileOps) {
	if b.path == "" || b.keep {
		return
	}
	if removeErr := ops.remove(b.path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		*err = errors.Join(*err, fmt.Errorf("remove backup %s: %w", b.path, removeErr))
	}
}

// rollbackOne puts one published file back, and reports where the previous
// contents survive when it could not.
func rollbackOne(name, target string, backup *backupFile, ops fileOps) error {
	err := backup.restore(target, ops)
	if err == nil {
		return nil
	}
	// Nothing may delete a backup that is now the only copy of what was published
	// before, so it is kept and the failure names it.
	backup.keep = true
	if backup.existed {
		return fmt.Errorf("restore the previous %s: %w (the previous %s is kept at %s)", name, err, name, backup.path)
	}
	return fmt.Errorf("remove the %s this publication created: %w", name, err)
}
