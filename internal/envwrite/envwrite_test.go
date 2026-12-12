package envwrite

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func setup(t *testing.T) (*Backups, string, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	b := &Backups{Root: t.TempDir(), Now: func() time.Time { return now }}
	path, err := Resolve(filepath.Join(t.TempDir(), ".env.local"))
	if err != nil {
		t.Fatal(err)
	}
	return b, path, &now
}

func write(t *testing.T, b *Backups, path string, data string) {
	t.Helper()
	if _, err := b.Edit(path, "set", func([]byte, bool) ([]byte, []string, error) { return []byte(data), []string{"K"}, nil }); err != nil {
		t.Fatal(err)
	}
}

// count is how many writes dir holds backups of.
func count(t *testing.T, dir string) int {
	t.Helper()
	names, err := records(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(names)
}

func contents(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestEditAndUndo(t *testing.T) {
	b, path, _ := setup(t)
	refused := errors.New("refused")
	if _, err := b.Edit(path, "unset", func([]byte, bool) ([]byte, []string, error) { return nil, nil, refused }); !errors.Is(err, refused) {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(b.Root); err != nil || len(entries) != 0 {
		t.Fatalf("a refused edit of a missing file made %d backup directories: %v", len(entries), err)
	}
	write(t, b, path, "K=1\n")
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("a new file has mode %v", info.Mode().Perm())
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	write(t, b, path, "K=2\n")
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o640 {
		t.Fatal("the write changed the file's mode")
	}

	changed, err := b.Edit(path, "set", func(old []byte, existed bool) ([]byte, []string, error) { return old, nil, nil })
	if changed || err != nil {
		t.Fatalf("an edit that changed nothing wrote: %v", err)
	}
	if n := count(t, b.dirOf(t, path)); n != 2 {
		t.Fatalf("an edit that changed nothing left %d backups", n)
	}

	record, err := b.Undo(path)
	if err != nil || record.Op != "set" || contents(t, path) != "K=1\n" {
		t.Fatalf("%+v %v", record, err)
	}
	if _, err := b.Undo(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("undoing the write that created the file left it")
	}
	if _, err := b.Undo(path); !errors.Is(err, ErrNoBackup) {
		t.Fatalf("undo without a backup: %v", err)
	}
}

func TestUndoRefusesAChangedFile(t *testing.T) {
	b, path, _ := setup(t)
	write(t, b, path, "K=1\n")
	if err := os.WriteFile(path, []byte("K=other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Undo(path); !errors.Is(err, ErrModified) || contents(t, path) != "K=other\n" {
		t.Fatalf("undo over a later change: %v", err)
	}
}

// A file an editor put back as it was before the last write is not taken
// for one that write never reached.
func TestUndoRefusesARevertedWrite(t *testing.T) {
	b, path, now := setup(t)
	write(t, b, path, "K=1\n")
	*now = now.Add(time.Minute)
	write(t, b, path, "K=2\n")
	if err := os.WriteFile(path, []byte("K=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Undo(path); !errors.Is(err, ErrModified) || contents(t, path) != "K=1\n" {
		t.Fatalf("undo of a reverted write: %v", err)
	}
}

func TestUndoChecksTheFileAndTheBackup(t *testing.T) {
	b, path, now := setup(t)
	write(t, b, path, "K=1\n")
	*now = now.Add(time.Minute)
	write(t, b, path, "K=2\n")
	dir := b.dirOf(t, path)
	names, _ := records(dir)
	record, _, err := load(dir, names[1])
	if err != nil {
		t.Fatal(err)
	}
	// The file changed after undo read it.
	if err := b.restore(record, dir, []byte("K=0\n"), true); !errors.Is(err, ErrChanged) || contents(t, path) != "K=2\n" {
		t.Fatalf("restore over a change: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, names[1]+saved), []byte("K="), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Undo(path); !errors.Is(err, ErrDamaged) || contents(t, path) != "K=2\n" {
		t.Fatalf("undo from a damaged backup: %v", err)
	}
	// A record that says the write created the file, yet saved its bytes.
	record.Existed = false
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, names[1]+done), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Undo(path); !errors.Is(err, ErrDamaged) || contents(t, path) != "K=2\n" {
		t.Fatalf("undo from a contradictory record: %v", err)
	}
}

func TestBackupsThatCannotBeListed(t *testing.T) {
	b, path, _ := setup(t)
	write(t, b, path, "K=1\n")
	dir := b.dirOf(t, path)
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	if _, err := b.Clean(path); err == nil {
		t.Fatal("clean of backups it cannot list succeeded")
	}
	if _, err := b.Undo(path); err == nil || errors.Is(err, ErrNoBackup) {
		t.Fatalf("undo of backups it cannot list: %v", err)
	}
}

// A write that an mk stopped before it replaced the file, after saving the
// bytes or part of its record, neither blocks the undo of the last real
// write nor stays behind.
func TestUndoPassesAStoppedWrite(t *testing.T) {
	b, path, now := setup(t)
	write(t, b, path, "K=1\n")
	*now = now.Add(time.Minute)
	write(t, b, path, "K=2\n")
	dir := b.dirOf(t, path)
	stopped := Record{Path: path, Existed: true, Mode: 0o600, Before: digest([]byte("K=2\n")), After: digest([]byte("K=3\n"))}
	*now = now.Add(time.Minute)
	if err := b.save(dir, &stopped, []byte("K=2\n")); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	cut := Record{Path: path, Existed: true}
	if err := b.save(dir, &cut, []byte("K=2\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, cut.name+pending), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(dir, "9"+stopped.name+".bak")
	if err := os.WriteFile(orphan, []byte("K=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Undo(path); err != nil || contents(t, path) != "K=1\n" {
		t.Fatalf("undo past a stopped write: %v", err)
	}
	if n := count(t, dir); n != 1 {
		t.Fatalf("%d backups left", n)
	}
	if err := os.WriteFile(orphan, []byte("K=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := b.Clean(path); n != 2 || err != nil {
		t.Fatalf("clean removed %d: %v", n, err)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("clean left saved bytes without a record")
	}
}

// The new bytes are staged beside the target, whatever volume the backups
// are on, and what a killed mk left there goes on the next write.
func TestStagesBesideTheTarget(t *testing.T) {
	b, path, _ := setup(t)
	stale := path + ".mk-0123456789abcdef.tmp"
	other := path + ".mk-notours.tmp"
	for _, p := range []string{stale, other} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	names := func() []string {
		var names []string
		entries, _ := os.ReadDir(filepath.Dir(path))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	write(t, b, path, "K=1\n")
	if staged := names(); len(staged) != 2 || staged[0] != ".env.local" || staged[1] != filepath.Base(other) {
		t.Fatalf("the directory holds %v", staged)
	}
	err := replace(path, []byte("K=2\n"), 0o600, func() error {
		if n := len(names()); n != 3 {
			t.Errorf("%d files beside the target while it is replaced", n)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestEditRefusesAConcurrentChange(t *testing.T) {
	b, path, _ := setup(t)
	write(t, b, path, "K=1\n")
	calls := 0
	_, err := b.Edit(path, "set", func([]byte, bool) ([]byte, []string, error) {
		// The second call is the one under the lock.
		if calls++; calls == 2 {
			if err := os.WriteFile(path, []byte("K=other\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return []byte("K=2\n"), nil, nil
	})
	if !errors.Is(err, ErrChanged) || contents(t, path) != "K=other\n" {
		t.Fatalf("%v", err)
	}
	if n := count(t, b.dirOf(t, path)); n != 1 {
		t.Fatalf("the refused write left %d backups", n-1)
	}
}

func TestPruneAndClean(t *testing.T) {
	b, path, now := setup(t)
	for i := range 7 {
		*now = now.Add(time.Minute)
		write(t, b, path, string(rune('a'+i)))
	}
	dir := b.dirOf(t, path)
	if n := count(t, dir); n != kept {
		t.Fatalf("%d backups kept", n)
	}
	*now = now.Add(maxAge + time.Hour)
	_, otherPath, _ := setup(t)
	write(t, b, otherPath, "x")
	if n := count(t, dir); n != 0 {
		t.Fatalf("%d expired backups kept", n)
	}

	write(t, b, path, "y")
	if n, err := b.Clean(path); n != 1 || err != nil || count(t, dir) != 0 {
		t.Fatalf("clean removed %d: %v", n, err)
	}
	if contents(t, path) != "y" {
		t.Fatal("clean changed the file")
	}
}

func TestRejectsAnythingButARegularFile(t *testing.T) {
	b, path, _ := setup(t)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Edit(path, "set", func([]byte, bool) ([]byte, []string, error) { return []byte("x"), nil, nil }); !errors.Is(err, ErrNotRegular) {
		t.Fatal(err)
	}
}

func TestResolveFollowsLinks(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "real.env")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, ".env")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	real, err := Resolve(link)
	if err != nil || real != target {
		t.Fatalf("%s %v", real, err)
	}
	// .. after a linked directory leaves the directory linked to, as the
	// system reads the path.
	for _, d := range []string{"app", "other/sub"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(dir, "app")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "other", "sub"), filepath.Join(dir, "app")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".env.local", ".env.new"} {
		if name == ".env.local" {
			if err := os.WriteFile(filepath.Join(dir, "other", name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		real, err := Resolve(filepath.Join(dir, "app") + "/../" + name)
		if want := filepath.Join(dir, "other", name); err != nil || real != want {
			t.Fatalf("%s resolved to %s: %v", name, real, err)
		}
	}
}

// A relative path starts from the working directory the system holds, not
// from the link $PWD may name it by.
func TestResolveFromALinkedDirectory(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "real", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "real", "sub"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(dir, "link"))
	if real, err := Resolve("../.env"); err != nil || real != filepath.Join(dir, "real", ".env") {
		t.Fatalf("%s %v", real, err)
	}
}

// Git looks a name up exactly, so the name is the one the directory holds.
func TestResolveKeepsTheStoredCase(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".env.local")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, ".ENV.Local")
	if _, err := os.Lstat(other); err != nil {
		t.Skip("the volume tells case apart")
	}
	if real, err := Resolve(other); err != nil || real != path {
		t.Fatalf("%s %v", real, err)
	}
}

func (b *Backups) dirOf(t *testing.T, path string) string {
	t.Helper()
	unlock, dir, err := b.lock(path)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	return dir
}
