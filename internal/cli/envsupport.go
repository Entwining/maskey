package cli

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/Entwining/maskey/internal/envfile"
	"github.com/Entwining/maskey/internal/envwrite"
	"github.com/Entwining/maskey/internal/store"
)

// kindNotIgnored is the failure of a write that would put a secret into a
// file Git does not ignore.
const kindNotIgnored store.Kind = "not_ignored"

// Every mk env error carries its own hint: the default recoveries name entry
// commands, and similarName lists a store mk env has not opened.
func envError(kind store.Kind, message, hint string) error {
	return withHint(&store.Error{Kind: kind, Message: message}, hint)
}

const fileHint = "check the path and its permissions; in a sandbox, let mk read and write the file, its directory, and ~/Library/Caches/" + store.Service

// fileError is the error of a failed read or write of an env file.
func fileError(err error) error {
	var e *store.Error
	var refused *envfile.Refused
	switch {
	case errors.As(err, &e):
		return err
	case errors.As(err, &refused):
		return envError(store.KindInvalid, refused.Message, refused.Hint)
	case errors.Is(err, fs.ErrNotExist):
		return envError(store.KindNotFound, "the file or its directory does not exist", "check the path; mk env set creates a file but not its directory")
	case errors.Is(err, envwrite.ErrNotRegular), errors.Is(err, syscall.EISDIR):
		return envError(store.KindInvalid, "not a regular file", "give the path of an env file")
	case errors.Is(err, envwrite.ErrChanged):
		return envError(store.KindConflict, "the file changed while mk wrote it; mk left it as it was", "check it with mk env list, then repeat the command")
	case errors.Is(err, envwrite.ErrVerify):
		return envError(kindInternal, "the file did not read back as written; mk restored its previous bytes", "tell the owner; the file is as it was before the command")
	case errors.Is(err, envfile.ErrNotEditable):
		return envError(store.KindInvalid, "the file has an unclosed or ambiguous quote, or Git conflict markers",
			"mk env list shows the line; for a conflict, mk env resolve settles it from Git's stages")
	case errors.Is(err, envwrite.ErrDamaged):
		return envError(kindIO, "a backup of the file is damaged; mk left the file as it was", "tell the owner; mk env clean <file> removes the backups")
	}
	return envError(kindIO, "cannot read or write the file or its backup", fileHint)
}

// source is an env file or a Git revision of one, read into memory.
type source struct {
	label string
	// revision is set for a source Git gave, and missing for a file that
	// does not exist.
	revision, missing bool
	data              []byte
}

func (s source) parse() *envfile.File { return envfile.ParseNamed(s.label, s.data) }

// readable is s parsed to take values from.
func (s source) readable() (*envfile.File, error) {
	f := s.parse()
	if err := f.Readable(); err != nil {
		return nil, fileError(err)
	}
	return f, nil
}

// readSource reads arg: a file, or <rev>:<path> from Git when no file has
// that name. A missing file is an error only with required.
func readSource(ctx context.Context, arg string, required bool) (source, error) {
	if _, err := os.Lstat(arg); strings.Contains(arg, ":") && errors.Is(err, fs.ErrNotExist) {
		data, err := gitBlob(ctx, "", arg)
		if errors.Is(err, errNoBlob) {
			return source{}, envError(store.KindNotFound, "Git has no such revision or path", "give <rev>:<path> with the path from the repository's top or starting with ./, such as HEAD:.env.dev or :2:./.env.dev")
		}
		return source{label: arg, revision: true, data: data}, err
	}
	data, err := os.ReadFile(arg)
	switch {
	case errors.Is(err, fs.ErrNotExist) && !required:
		return source{label: arg, missing: true}, nil
	case errors.Is(err, fs.ErrNotExist):
		return source{}, envError(store.KindNotFound, "the file does not exist", "check the path; mk env list shows the env files of the current directory")
	case err != nil:
		return source{}, fileError(err)
	}
	return source{label: arg, data: data}, nil
}

// headVersion is HEAD's version of file, empty when HEAD has none.
func headVersion(ctx context.Context, file string) (source, error) {
	real, err := resolved(file)
	if err != nil {
		return source{}, err
	}
	if repo, err := repository(real); err != nil {
		return source{}, err
	} else if repo == "" {
		return source{}, envError(kindUsage, "the file is in no Git repository, so it has no HEAD version", "give two sources, such as mk env diff .env .env.local")
	}
	data, err := gitBlob(ctx, filepath.Dir(real), "HEAD:./"+filepath.Base(real))
	if errors.Is(err, errNoBlob) {
		err = nil
	}
	return source{label: "HEAD:" + file, revision: true, data: data}, err
}

var errNoBlob = errors.New("no such blob")

// gitBlob reads the blob object names from Git in dir. It fails with
// errNoBlob when the revision or the path does not exist, and otherwise
// with an error to report.
func gitBlob(ctx context.Context, dir, object string) ([]byte, error) {
	data, err := git(ctx, dir, "cat-file", "blob", object)
	if err == nil {
		return data, nil
	}
	if ctx.Err() != nil {
		return nil, &store.Error{Kind: store.KindCancelled, Message: "cancelled before Git answered"}
	}
	// rev-parse looks the path up in its tree without reading the blob.
	if _, err := git(ctx, dir, "rev-parse", "--verify", "--quiet", object); exitStatus(err) == 1 {
		return nil, errNoBlob
	}
	return nil, envError(store.KindPrerequisite, "Git cannot read "+object, "check that git status works in the repository, then retry")
}

// git runs git in dir, or the current directory for "", and returns its
// output. Its stderr, which can quote a file, is dropped.
func git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return gitWithInput(ctx, dir, "", args...)
}

func gitWithInput(ctx context.Context, dir, input string, args ...string) ([]byte, error) {
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Stdin = strings.NewReader(input)
	cmd.Stderr = io.Discard
	return cmd.Output()
}

// exitStatus is the status git ended with, or -1 if it did not run.
func exitStatus(err error) int {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	if err == nil {
		return 0
	}
	return -1
}

// repository is the directory above real that holds .git, or "" when
// none does.
func repository(real string) (string, error) {
	for dir := filepath.Dir(real); ; dir = filepath.Dir(dir) {
		_, err := os.Lstat(filepath.Join(dir, ".git"))
		switch {
		case err == nil:
			return dir, nil
		case !errors.Is(err, fs.ErrNotExist):
			return "", envError(store.KindPrerequisite, "mk cannot tell whether a Git repository holds the file",
				"run mk where it can read the file's parent directories, then retry")
		case dir == filepath.Dir(dir):
			return "", nil
		}
	}
}

// gitStatus is how Git sees the file at real: tracked, ignored, untracked,
// or outside any repository, which mk establishes itself, so that a
// repository git cannot read is not taken for none.
func gitStatus(ctx context.Context, real string) (string, error) {
	statuses, err := gitStatuses(ctx, []string{real})
	if err != nil {
		return "", err
	}
	return statuses[0], nil
}

// gitStatuses are the gitStatus of each file at reals, asking Git once
// for the files of one directory.
func gitStatuses(ctx context.Context, reals []string) ([]string, error) {
	statuses := make([]string, len(reals))
	byDir := map[string][]int{}
	var dirs []string
	for i, real := range reals {
		dir := filepath.Dir(real)
		if _, ok := byDir[dir]; !ok {
			dirs = append(dirs, dir)
		}
		byDir[dir] = append(byDir[dir], i)
	}
	unanswered := envError(store.KindPrerequisite, "Git cannot say whether it tracks or ignores the file", "check that git status works in the repository, then retry")
	for _, dir := range dirs {
		files := byDir[dir]
		if repo, err := repository(reals[files[0]]); err != nil {
			return nil, err
		} else if repo == "" {
			for _, i := range files {
				statuses[i] = "outside"
			}
			continue
		}
		args := []string{"ls-files", "-z", "--"}
		for _, i := range files {
			args = append(args, ":(literal)"+filepath.Base(reals[i]))
		}
		tracked, err := git(ctx, dir, args...)
		if err != nil {
			return nil, unanswered
		}
		var untracked strings.Builder
		for _, i := range files {
			if name := filepath.Base(reals[i]); !printed(tracked, name) {
				untracked.WriteString(name + "\x00")
			}
		}
		var ignored []byte
		if untracked.Len() > 0 {
			if ignored, err = gitWithInput(ctx, dir, untracked.String(), "check-ignore", "-z", "--stdin"); exitStatus(err) > 1 || exitStatus(err) < 0 {
				return nil, unanswered
			}
		}
		for _, i := range files {
			switch name := filepath.Base(reals[i]); {
			case printed(tracked, name):
				statuses[i] = "tracked"
			case printed(ignored, name):
				statuses[i] = "ignored"
			default:
				statuses[i] = "untracked"
			}
		}
	}
	return statuses, nil
}

// printed reports whether Git's NUL-separated output names name.
func printed(output []byte, name string) bool {
	return slices.Contains(strings.Split(string(output), "\x00"), name)
}

// secretTarget checks that a secret may go into the file at real: a name
// agent-guard refuses to read, which Git ignores or no repository holds.
func secretTarget(ctx context.Context, real string) error {
	if !secretName(filepath.Base(real)) {
		return envError(store.KindInvalid, "a secret goes only into a file named .env or .env.<suffix>, other than .env.age and .env.*.example",
			"write it into such a file, resolving links; --value writes text that is not secret anywhere")
	}
	status, err := gitStatus(ctx, real)
	if err != nil {
		return err
	}
	return refuseSecret(real, status)
}

// refuseSecret refuses a secret for a file of Git status status.
func refuseSecret(real, status string) error {
	switch status {
	case "tracked":
		return envError(kindNotIgnored, "Git tracks the file, so the secret would be published with it",
			"stop and tell the owner; do not write the secret into a tracked file")
	case "untracked":
		return envError(kindNotIgnored, "Git does not ignore the file",
			"add the line "+excludeLine(real)+" to the file git -C "+shellQuote(filepath.Dir(real))+" rev-parse --path-format=absolute --git-path info/exclude prints, which stays on this Mac, then retry")
	}
	return nil
}

func dotenvOnly(file, command, hint string) error {
	if envfile.IsYAML(file) {
		return envError(store.KindInvalid, "mk env "+command+" works on dotenv files, not on YAML", hint)
	}
	return nil
}

func sourceKey(f *envfile.File, label, key, message, hint string) (envfile.Assignment, error) {
	key, err := f.Resolve(key)
	if err != nil {
		return envfile.Assignment{}, fileError(err)
	}
	a, ok := f.Lookup(key)
	if !ok {
		return a, envError(store.KindNotFound, message, hint)
	}
	return a, wholeValue(a, label)
}

func wholeValue(a envfile.Assignment, from string) error {
	if a.Holds != "" {
		return envError(store.KindInvalid, "the source's key holds no text of its own but a "+a.Holds, "mk env list "+shellQuote(from)+" shows the keys that are set")
	}
	if a.Pasted() {
		return envError(store.KindInvalid, "the source holds the key's value on several lines without quotes, so loaders read only the first",
			"ask the owner to put the value in double quotes; mk env list "+shellQuote(from)+" shows its lines")
	}
	return nil
}

// excludeLine is the pattern that ignores only the file at real, which
// Git anchors at the top of its working tree.
func excludeLine(real string) string {
	repo, _ := repository(real)
	rel, err := filepath.Rel(repo, real)
	if err != nil {
		rel = filepath.Base(real)
	}
	var line strings.Builder
	line.WriteByte('/')
	for _, r := range filepath.ToSlash(rel) {
		if strings.ContainsRune(`\*?[`, r) {
			line.WriteByte('\\')
		}
		line.WriteRune(r)
	}
	text := line.String()
	if strings.HasSuffix(text, " ") {
		text = text[:len(text)-1] + `\ `
	}
	return text
}

// shellQuote is path as a shell reads it back.
func shellQuote(path string) string {
	if strings.Trim(path, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-") == "" {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// secretName reports whether name is one that agent-guard refuses to read:
// .env or .env.<suffix>, other than .env.age and .env.*.example.
func secretName(name string) bool {
	name = strings.ToLower(name)
	return name == ".env" || strings.HasPrefix(name, ".env.") && name != ".env.age" && !strings.HasSuffix(name, ".example")
}

// backups is this Mac's backup directory of env files.
func backups(env *Env) (*envwrite.Backups, error) {
	if env.Home == "" {
		return nil, envError(store.KindPrerequisite, "mk cannot find the home directory, which holds the backups", "set HOME, then retry")
	}
	return &envwrite.Backups{Root: filepath.Join(env.Home, "Library", "Caches", store.Service, "env"), Now: time.Now}, nil
}

// editFile replaces the file at real, which envwrite.Resolve gave, with
// what edit makes of it, after saving its bytes. A secret write checks
// again, while the file is locked, that secretTarget accepts it.
func editFile(ctx context.Context, env *Env, real, op string, secret bool, edit func(old []byte, existed bool) ([]byte, []string, error)) (bool, error) {
	b, err := backups(env)
	if err != nil {
		return false, err
	}
	changed, err := b.Edit(real, op, writeGuard(ctx, real, secret), edit)
	if err != nil {
		return changed, fileError(err)
	}
	return changed, nil
}

// writeGuard gives the file's Git status for undoCheck, none when Git
// cannot give it. For a secret, whose file name secretTarget accepted, it
// checks again that Git still ignores the file.
func writeGuard(ctx context.Context, real string, secret bool) envwrite.Guard {
	return func() (string, error) {
		status, err := gitStatus(ctx, real)
		switch {
		case !secret && err != nil:
			return "", nil
		case err == nil && secret:
			err = refuseSecret(real, status)
		}
		return status, err
	}
}

// undoCheck refuses to put back bytes that could hold secrets into a file
// Git now holds more openly than when mk wrote it: tracked over untracked,
// untracked over ignored or in no repository. A write of unknown status
// counts as one to an ignored file.
func undoCheck(ctx context.Context, real string) func(string) error {
	exposure := func(status string) int {
		return map[string]int{"untracked": 1, "tracked": 2}[status]
	}
	return func(was string) error {
		status, err := gitStatus(ctx, real)
		switch {
		case err != nil:
			return err
		case exposure(status) > exposure(was):
			return refuseSecret(real, status)
		}
		return nil
	}
}

// resolved is the real path of the file argument.
func resolved(file string) (string, error) { return resolvedBy(new(envwrite.Resolver), file) }

func resolvedBy(r *envwrite.Resolver, file string) (string, error) {
	real, err := r.Resolve(file)
	if err != nil {
		return "", fileError(err)
	}
	return real, nil
}

// validKey checks a key at position, 0 for a flag's, as envfile reads
// keys.
func validKey(key string, position int) error {
	if !envfile.ValidKey(key) {
		return withHint(atArgument(&store.Error{Kind: store.KindInvalid, Message: "not a key of the form [A-Za-z_][A-Za-z0-9_.-]*"}, position),
			"give the variable's name; values are never arguments")
	}
	return nil
}

func undoHint(cmd *cobra.Command, env *Env, file string) {
	if !jsonOutput(cmd) {
		_, _ = io.WriteString(env.Stderr, "mk: hint: mk env undo "+shellQuote(file)+" reverts it; run mk env clean "+shellQuote(file)+" once verified\n")
	}
}
