// Package envwrite replaces env files, keeping each file's previous bytes in
// a backup directory outside the project so that a change can be undone.
//
// A checkout can be on another volume than the home directory, where rename
// from the backup directory fails, so the new bytes are staged beside the
// target as <name>.mk-<hex>.tmp, a name that keeps agent-guard's protection
// of a target named .env or .env.<suffix>.
package envwrite

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// kept is how many backups a file keeps, and maxAge how long.
	kept   = 5
	maxAge = 7 * 24 * time.Hour
)

var (
	ErrChanged    = errors.New("the file changed while mk wrote it")
	ErrModified   = errors.New("the file changed after mk wrote it")
	ErrNoBackup   = errors.New("mk env has no backup of the file")
	ErrNotRegular = errors.New("the target is not a regular file")
	ErrVerify     = errors.New("the file did not read back as written; mk restored it")
	ErrDamaged    = errors.New("the backup of the file is damaged")
)

// Record describes one write, beside the bytes it replaced.
type Record struct {
	Path    string      `json:"path"`
	Existed bool        `json:"existed"`
	Mode    fs.FileMode `json:"mode"`
	// Before and After are the SHA-256 of the bytes the write replaced and
	// left; Before is empty for a file the write created.
	Before string   `json:"before"`
	After  string   `json:"after"`
	Op     string   `json:"op"`
	Keys   []string `json:"keys"`

	name string
}

// Backups is the backup directory, one subdirectory per file.
type Backups struct {
	Root string
	Now  func() time.Time
}

// Resolve is the absolute real path of path, which need not exist: links
// in its directory, and the file itself if it is a link, are resolved, and
// .. after a link leads where the system takes it. It is absolute so that
// the Git checks start from the file's own directory and each file has one
// backup directory, whatever directory mk ran in.
func Resolve(path string) (string, error) {
	if !filepath.IsAbs(path) {
		// Joined as is: filepath.Join would drop a .. that follows a link,
		// in path or in the $PWD that os.Getwd can give.
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = wd + string(filepath.Separator) + path
	}
	real, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		i := strings.LastIndexByte(path, filepath.Separator)
		dir, err := filepath.EvalSymlinks(path[:i+1])
		if err != nil {
			return "", err
		}
		return filepath.Join(dir, path[i+1:]), nil
	}
	if err != nil {
		return "", err
	}
	return storedCase(real), nil
}

// storedCase is real with its name as the directory stores it: a volume
// that ignores case finds the file under any case, but Git looks its name
// up exactly.
func storedCase(real string) string {
	dir, name := filepath.Split(real)
	entries, err := os.ReadDir(dir)
	if err != nil || slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == name }) {
		return real
	}
	for _, e := range entries {
		if strings.EqualFold(e.Name(), name) {
			return dir + e.Name()
		}
	}
	return real
}

// Edit replaces the file at the real path with what edit makes of its
// bytes, after saving them. edit gets nil and false for a file that does
// not exist. It reports false when edit left the bytes as they were, and
// then leaves the backup directory alone.
//
// A write's record is pending until the file is replaced, so that undo
// can tell a write that stopped before it from one an editor reverted.
func (b *Backups) Edit(path, op string, edit func(old []byte, existed bool) (out []byte, keys []string, err error)) (bool, error) {
	if old, _, existed, err := read(path); err != nil {
		return false, err
	} else if out, _, err := edit(old, existed); err != nil || existed && bytes.Equal(out, old) {
		return false, err
	}
	unlock, dir, err := b.lock(path)
	if err != nil {
		return false, err
	}
	defer unlock()
	removeStaged(path)
	old, mode, existed, err := read(path)
	if err != nil {
		return false, err
	}
	out, keys, err := edit(old, existed)
	if err != nil || existed && bytes.Equal(out, old) {
		return false, err
	}
	if !existed {
		mode = 0o600
	}
	record := Record{Path: path, Existed: existed, Mode: mode, After: digest(out), Op: op, Keys: keys}
	if existed {
		record.Before = digest(old)
	}
	if err := b.save(dir, &record, old); err != nil {
		return false, err
	}
	if err := replace(path, out, mode, unchangedSince(path, old, existed)); err != nil {
		_ = remove(dir, record.name)
		return false, err
	}
	if written, _, _, err := read(path); err != nil || !bytes.Equal(written, out) {
		if err := b.restore(record, dir, written, err == nil); err != nil {
			return true, err
		}
		_ = remove(dir, record.name)
		return false, ErrVerify
	}
	// A record left pending still undoes the write, by its digest.
	_ = os.Rename(filepath.Join(dir, record.name+pending), filepath.Join(dir, record.name+done))
	b.prune(dir)
	return true, nil
}

// unchangedSince is a check that path still holds data, or still does not
// exist.
func unchangedSince(path string, data []byte, existed bool) func() error {
	return func() error {
		current, _, exists, err := read(path)
		if err == nil && (exists != existed || !bytes.Equal(current, data)) {
			err = ErrChanged
		}
		return err
	}
}

// Undo restores the bytes the last write of path replaced, if the file
// still holds what that write left, and returns its record. The backups of
// a write that an mk stopped before it replaced the file are dropped.
func (b *Backups) Undo(path string) (Record, error) {
	unlock, dir, err := b.lock(path)
	if err != nil {
		return Record{}, err
	}
	defer unlock()
	b.prune(dir)
	current, _, exists, err := read(path)
	if err != nil {
		return Record{}, err
	}
	names, err := records(dir)
	if err != nil {
		return Record{}, err
	}
	for _, name := range slices.Backward(names) {
		record, finished, err := load(dir, name)
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrDamaged) && !finished:
			// The bytes were saved and the record never was, in full.
			_ = remove(dir, name)
			continue
		case err != nil:
			return Record{}, err
		case record.Path != path || record.Existed != (record.Before != ""):
			return Record{}, ErrDamaged
		case exists && digest(current) == record.After:
			if err := b.restore(record, dir, current, exists); err != nil {
				return Record{}, err
			}
			_ = remove(dir, name)
			return record, nil
		case !finished && exists == record.Existed && (!exists || digest(current) == record.Before):
			// The write stopped before it replaced the file.
			_ = remove(dir, name)
			continue
		}
		return Record{}, ErrModified
	}
	return Record{}, ErrNoBackup
}

// Clean removes every backup of path and reports how many there were.
func (b *Backups) Clean(path string) (int, error) {
	unlock, dir, err := b.lock(path)
	if err != nil {
		return 0, err
	}
	defer unlock()
	b.prune(dir)
	names, err := records(dir)
	if err != nil {
		return 0, err
	}
	for _, name := range names {
		if err := remove(dir, name); err != nil {
			return 0, err
		}
	}
	return len(names), nil
}

// restore puts back the bytes record replaced, or removes a file the write
// created, if the file still holds current.
func (b *Backups) restore(record Record, dir string, current []byte, exists bool) error {
	check := unchangedSince(record.Path, current, exists)
	if !record.Existed {
		if err := check(); err != nil {
			return err
		}
		if err := os.Remove(record.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	old, err := os.ReadFile(filepath.Join(dir, record.name+".bak"))
	if err != nil {
		return err
	}
	if digest(old) != record.Before {
		return ErrDamaged
	}
	return replace(record.Path, old, record.Mode, check)
}

// lock takes the lock of path's backup directory, which it creates.
func (b *Backups) lock(path string) (unlock func(), dir string, err error) {
	sum := sha256.Sum256([]byte(path))
	dir = filepath.Join(b.Root, hex.EncodeToString(sum[:])[:16])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", err
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, "", err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, "", err
	}
	return func() { f.Close() }, dir, nil
}

// The suffixes of a write's files: the bytes it replaced, its record while
// the write runs, and its record once the file is replaced.
const (
	saved   = ".bak"
	pending = ".pending"
	done    = ".json"
)

// save writes the bytes a write replaces and its pending record, naming
// them after the time, and sets record's name.
func (b *Backups) save(dir string, record *Record, old []byte) error {
	names, err := records(dir)
	if err != nil {
		return err
	}
	name := strconv.FormatInt(b.Now().UnixNano(), 10)
	for _, existing := range names {
		if existing >= name {
			// A clock that went back still orders the records.
			n, _ := strconv.ParseInt(existing, 10, 64)
			name = strconv.FormatInt(n+1, 10)
		}
	}
	record.name = name
	if record.Existed {
		if err := writeSynced(filepath.Join(dir, name+saved), old); err != nil {
			_ = remove(dir, name)
			return err
		}
	}
	data, err := json.Marshal(record)
	if err == nil {
		err = writeSynced(filepath.Join(dir, name+pending), data)
	}
	if err != nil {
		_ = remove(dir, name)
	}
	return err
}

// prune drops the backups of every file older than maxAge, skipping a
// directory another mk holds, and those of dir beyond the newest kept.
func (b *Backups) prune(dir string) {
	cutoff := strconv.FormatInt(b.Now().Add(-maxAge).UnixNano(), 10)
	entries, _ := os.ReadDir(b.Root)
	for _, entry := range entries {
		if other := filepath.Join(b.Root, entry.Name()); other != dir {
			pruneUnheld(other, cutoff)
		}
	}
	names, _ := records(dir)
	for i, name := range names {
		if i < len(names)-kept || compareNames(name, cutoff) < 0 {
			_ = remove(dir, name)
		}
	}
}

// pruneUnheld drops dir's backups older than cutoff unless another mk
// holds dir.
func pruneUnheld(dir, cutoff string) {
	f, err := os.Open(filepath.Join(dir, "lock"))
	if err != nil {
		return
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return
	}
	names, _ := records(dir)
	for _, name := range names {
		if compareNames(name, cutoff) < 0 {
			_ = remove(dir, name)
		}
	}
}

// compareNames orders record names, times in decimal nanoseconds.
func compareNames(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	return strings.Compare(a, b)
}

// records are the names of dir's records, oldest first, including saved
// bytes whose record a stopped mk never wrote.
func records(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		for _, suffix := range []string{saved, pending, done} {
			if name, ok := strings.CutSuffix(entry.Name(), suffix); ok && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	slices.SortFunc(names, compareNames)
	return names, nil
}

// load reads the record name, and whether the write finished replacing
// the file.
func load(dir, name string) (record Record, finished bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, name+done))
	finished = !errors.Is(err, fs.ErrNotExist)
	if !finished {
		data, err = os.ReadFile(filepath.Join(dir, name+pending))
	}
	if err != nil {
		return Record{}, finished, err
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return Record{}, finished, ErrDamaged
	}
	record.name = name
	return record, finished, nil
}

func remove(dir, name string) error {
	for _, suffix := range []string{saved, pending, done} {
		if err := os.Remove(filepath.Join(dir, name+suffix)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// read returns the bytes and permissions of the regular file at path, or
// false for one that does not exist.
func read(path string) ([]byte, fs.FileMode, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, false, ErrNotRegular
	}
	data, err := os.ReadFile(path)
	return data, info.Mode().Perm(), true, err
}

var stagedName = regexp.MustCompile(`^\.mk-[0-9a-f]{16}\.tmp$`)

// Staged reports whether name is one an mk gives the bytes it stages.
func Staged(name string) bool {
	suffix := len(".mk-0123456789abcdef.tmp")
	return len(name) > suffix && stagedName.MatchString(name[len(name)-suffix:])
}

// removeStaged removes what an mk that was killed while writing path left
// beside it.
func removeStaged(path string) {
	entries, _ := os.ReadDir(filepath.Dir(path))
	prefix := filepath.Base(path)
	for _, entry := range entries {
		if rest, ok := strings.CutPrefix(entry.Name(), prefix); ok && stagedName.MatchString(rest) {
			os.Remove(filepath.Join(filepath.Dir(path), entry.Name()))
		}
	}
}

// replace stages data beside path with mode and renames it over path once
// check passes.
func replace(path string, data []byte, mode fs.FileMode, check func() error) error {
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	staged := path + ".mk-" + hex.EncodeToString(suffix) + ".tmp"
	f, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = writeAll(f, data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = check()
	}
	if err == nil {
		err = os.Rename(staged, path)
	}
	if err != nil {
		os.Remove(staged)
	}
	return err
}

func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = writeAll(f, data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

func writeAll(f *os.File, data []byte) error {
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
