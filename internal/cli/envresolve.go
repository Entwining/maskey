package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Entwining/maskey/internal/envfile"
	"github.com/Entwining/maskey/internal/store"
)

// unresolved is the failure of a resolve that needs a side for keys, with
// what each stage is.
type unresolved struct {
	error
	keys   []string
	stages map[string]string
}

func (e *unresolved) Unwrap() error { return e.error }

type mergedKey struct {
	Name  string `json:"name"`
	From  int    `json:"from"`
	Taken bool   `json:"taken,omitempty"`
}

func envResolveCommand(env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:        "resolve [--json] <file> [--take <KEY>=2|3]...",
		SuggestFor: []string{"merge"},
		Short:      "Settle a Git conflict in an env file key by key",
		Long: `Rebuild a conflicted env file from Git's stages without showing a value.
mk starts from stage 2 and applies, key by key, what stage 3 changed since
their common ancestor, stage 1: added, changed, and removed keys, copying
stage 3's assignments as written. A key stage 3 adds follows the key
before it there, or ends the file. Comments and other lines follow stage
2; mk warns when stage 3 changed them.

During a rebase, stage 2 is the branch being rebased onto and stage 3 the
commit being replayed; otherwise stage 2 is HEAD and stage 3 the side
being merged in. When both sides changed a key differently, mk writes
nothing, fails with conflict, and names the keys; repeat with
--take <KEY>=2 or --take <KEY>=3 for each.

mk replaces the file, conflict markers included, after saving it, and
stages nothing: git add <file> marks it resolved. mk env undo <file>
restores the file with its markers.`,
		Example: `  mk env resolve .env.dev
  mk env resolve .env.dev --take API_ORIGIN=3 --take CLIENT_ID=2`,
		DisableFlagsInUseLine: true,
		Args:                  countArgs("resolve takes one file", 1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			file := args[0]
			takes, _ := cmd.Flags().GetStringArray("take")
			take := map[string]envfile.Side{}
			for _, t := range takes {
				key, side, _ := strings.Cut(t, "=")
				if validKey(key, 0) != nil || side != "2" && side != "3" {
					return withHint(usageError("--take takes <KEY>=2 or <KEY>=3"), "name the key and the stage to keep, such as --take API_ORIGIN=3")
				}
				take[key] = envfile.Side(side[0] - '0')
			}
			real, err := resolved(file)
			if err != nil {
				return err
			}
			if err := dotenvOnly(file, "resolve", "mk env diff :2:./<file> :3:./<file> shows the keys that differ between the two sides; settle the conflict by hand with the owner"); err != nil {
				return err
			}
			stages, err := conflictStages(ctx, real)
			if err != nil {
				return err
			}
			described := describeStages(ctx, real)
			var report envfile.MergeReport
			changed, err := editFile(ctx, env, real, "resolve", false, func([]byte, bool) ([]byte, []string, error) {
				out, r, err := envfile.Merge(envfile.Parse(stages[0]), envfile.Parse(stages[1]), envfile.Parse(stages[2]), take)
				report = r
				switch {
				case errors.Is(err, envfile.ErrNotEditable):
					return nil, nil, envError(store.KindInvalid, "a stage of the file, or the result of merging them, has an unclosed or ambiguous quote, or conflict markers", "settle the conflict by hand with the owner")
				case errors.Is(err, envfile.ErrUnresolved):
					return nil, nil, &unresolved{
						withHint(&store.Error{Kind: store.KindConflict, Message: "both sides changed " + strings.Join(r.Unresolved, ", ")},
							fmt.Sprintf("stage 2 is %s, stage 3 %s; repeat with --take <KEY>=2 or --take <KEY>=3 for each key", described["2"], described["3"])),
						r.Unresolved, described,
					}
				}
				var keys []string
				for _, k := range r.Keys {
					keys = append(keys, k.Key)
				}
				return out, keys, err
			})
			if err != nil {
				return err
			}
			for key := range take {
				if !slices.ContainsFunc(report.Keys, func(k envfile.MergedKey) bool { return k.Key == key && k.Taken }) {
					// The file is written: the answer was not needed.
					warn(cmd, env, "--take names "+key+", which only one side changed", "")
				}
			}
			if report.CommentsIgnored {
				// git diff would show the values.
				warn(cmd, env, "stage 3 changed comments or the way it writes a value, which the result takes from stage 2", "if they matter, ask the owner to compare stage 3 with the file")
			}
			keys := []mergedKey{}
			var parts []string
			for _, k := range report.Keys {
				keys = append(keys, mergedKey{k.Key, int(k.From), k.Taken})
				part := fmt.Sprintf("%s from stage %d", k.Key, k.From)
				if k.Taken {
					part += " (taken)"
				}
				parts = append(parts, part)
			}
			text := fmt.Sprintf("resolved %s: stage 2 is %s, stage 3 %s\n", file, described["2"], described["3"])
			if len(parts) > 0 {
				text += "  " + strings.Join(parts, "\n  ") + "\n"
			}
			if err := writeEnvResults(cmd, env, []envResult{{File: file, Action: "resolved", Keys: keys, Stages: described}}, text); err != nil {
				return err
			}
			if !jsonOutput(cmd) {
				hint := "git add -- " + shellQuote(file) + " marks it resolved"
				if changed {
					hint += "; mk env undo " + shellQuote(file) + " restores the conflict"
				}
				_, _ = fmt.Fprintln(env.Stderr, "mk: hint: "+hint)
			}
			return nil
		},
	}
	cmd.Flags().StringArray("take", nil, "Keep stage 2 or 3 for a key both sides changed, as `<KEY>=2|3`")
	return cmd
}

// conflictStages are the bytes of stages 1, 2, and 3 of the conflicted file
// at real, stage 1 nil when the sides share no ancestor.
func conflictStages(ctx context.Context, real string) ([3][]byte, error) {
	var stages [3][]byte
	notConflicted := envError(store.KindInvalid, "Git reports no conflict in the file", "mk env resolve settles a file git status lists as unmerged; mk env diff <file> shows what changed since HEAD")
	if repo, err := repository(real); err != nil {
		return stages, err
	} else if repo == "" {
		return stages, notConflicted
	}
	dir, name := filepath.Dir(real), filepath.Base(real)
	listed, err := git(ctx, dir, "ls-files", "--unmerged", "--", ":(literal)"+name)
	if err != nil {
		return stages, envError(store.KindPrerequisite, "Git cannot list the file's stages", "check that git status works in the repository, then retry")
	}
	if len(listed) == 0 {
		return stages, notConflicted
	}
	// Each line is "<mode> <object> <stage>\t<path>".
	listedStages := map[string]bool{}
	for line := range strings.Lines(string(listed)) {
		if fields := strings.Fields(line); len(fields) >= 3 {
			listedStages[fields[2]] = true
		}
	}
	if !listedStages["2"] || !listedStages["3"] {
		return stages, envError(store.KindInvalid, "one side of the conflict deleted the file", "keep or delete the whole file with git, as the task requires")
	}
	for i := range stages {
		stage := strconv.Itoa(i + 1)
		if !listedStages[stage] {
			continue
		}
		data, err := git(ctx, dir, "cat-file", "blob", ":"+stage+":./"+name)
		if err != nil {
			return stages, envError(store.KindPrerequisite, "Git cannot read stage "+stage+" of the file", "check that git status works in the repository, then retry")
		}
		stages[i] = data
	}
	return stages, nil
}

// describeStages says what stages 2 and 3 of real are, which a rebase
// swaps from what ours and theirs suggest.
func describeStages(ctx context.Context, real string) map[string]string {
	dir := filepath.Dir(real)
	for _, state := range []string{"rebase-merge", "rebase-apply"} {
		path, err := git(ctx, dir, "rev-parse", "--git-path", state)
		if err != nil {
			continue
		}
		p := strings.TrimSpace(string(path))
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if _, err := os.Stat(p); err == nil {
			return map[string]string{"2": "the branch being rebased onto", "3": "the commit being replayed"}
		}
	}
	return map[string]string{"2": "HEAD", "3": "the side being merged in"}
}
