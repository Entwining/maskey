package envwrite

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Resolver resolves paths, reading each directory once.
type Resolver struct {
	names map[string][]string
}

// Resolve is the absolute real path of path, which need not exist: links
// in its directory, and the file itself if it is a link, are resolved, and
// .. after a link leads where the system takes it. Each name is as its
// directory stores it. It is absolute so that the Git checks start from the
// file's own directory and each file has one backup directory, whatever
// directory mk ran in and however it wrote the path.
func Resolve(path string) (string, error) { return new(Resolver).Resolve(path) }

func (r *Resolver) Resolve(path string) (string, error) {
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
		real = filepath.Join(dir, path[i+1:])
	} else if err != nil {
		return "", err
	}
	return r.storedCase(real), nil
}

// storedCase is real with each name as its directory stores it: a volume
// that ignores case finds a file under any case, but Git, and the backups,
// look a path up exactly.
func (r *Resolver) storedCase(real string) string {
	out := string(filepath.Separator)
	for _, name := range strings.Split(real, string(filepath.Separator)) {
		if name != "" {
			out = filepath.Join(out, r.stored(out, name))
		}
	}
	return out
}

// stored is name as dir stores it.
func (r *Resolver) stored(dir, name string) string {
	names, ok := r.names[dir]
	if !ok {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			names = append(names, e.Name())
		}
		if r.names == nil {
			r.names = map[string][]string{}
		}
		r.names[dir] = names
	}
	// On a volume that heeds case, another case is another file.
	if slices.Contains(names, name) || !exists(filepath.Join(dir, name)) {
		return name
	}
	for _, n := range names {
		if strings.EqualFold(n, name) {
			return n
		}
	}
	return name
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
