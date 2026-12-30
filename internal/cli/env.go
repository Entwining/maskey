package cli

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/Entwining/maskey/internal/envfile"
	"github.com/Entwining/maskey/internal/envwrite"
	"github.com/Entwining/maskey/internal/store"
)

func envCommand(env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:        "env <command>",
		SuggestFor: []string{"dotenv", "envfile"},
		Short:      "Read and edit env files without showing their values",
		Long: `Read and edit env files, such as .env.local or a deployment's
env.dev.yaml, in mk's own process.

  1. Values stay out of stdout, stderr, JSON, errors, and the activity
     record, and out of command lines except with --value.
  2. A secret from --stdin, --generate, --entry, or --from goes only into a
     regular file named .env or .env.<suffix> that Git ignores or that no
     repository holds.
  3. Each set writes one key; nothing exports a namespace or a whole file.
  4. An entry of kind ssh goes into no file.

Every write saves the file's previous bytes in
~/Library/Caches/io.github.entwining.maskey/env, at most 5 per file for 7
days.
mk env undo <file> restores them; run mk env clean <file> once the change
is verified.

A file named .yaml or .yml is YAML. Its key is the dotted path mk env list
prints, such as app.env.API_ORIGIN; API_ORIGIN alone is enough while all of
the file's values lie in one mapping.

A <source> is a file, or <rev>:<path> from Git when no file has that name:
HEAD:.env.dev, :.env.dev for the index, :2:.env.dev for a stage of a
conflict. A Git path starts at the repository's top unless it starts with ./.

To run a program that loads env files itself with their values masked in its
output, use mk run --mask-env <file> -- <command>.`,
		Example: `  mk env list
  mk env set .env.local STRIPE_KEY --entry stripe/STRIPE_KEY
  mk env diff .env.dev
  mk run --mask-env .env.local -- npm test`,
	}
	groupOfCommands(cmd)
	for _, sub := range []*cobra.Command{envListCommand(env), envDiffCommand(env), envSetCommand(env), envUnsetCommand(env), envSplitCommand(env), envResolveCommand(env), envUndoCommand(env), envCleanCommand(env)} {
		addJSONFlag(sub, "Write results or errors as JSON")
		cmd.AddCommand(sub)
	}
	return cmd
}

type keyFact struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Lines  []int  `json:"lines"`
	Origin string `json:"origin,omitempty"`
}

type problemFact struct {
	Line int    `json:"line"`
	Kind string `json:"kind"`
}

type fileFacts struct {
	File     string        `json:"file"`
	Status   string        `json:"status"`
	Keys     []keyFact     `json:"keys"`
	Problems []problemFact `json:"problems"`
}

var problemText = map[envfile.ProblemKind]string{
	envfile.NotAssignment:  "not an assignment",
	envfile.Unterminated:   "quote that never closes or that loaders close on different lines; nothing after it is read",
	envfile.ConflictMarker: "Git conflict marker",
	envfile.ByteOrderMark:  "byte order mark",

	envfile.InvalidYAML:     "not valid YAML, or a key again in one mapping",
	envfile.UnsupportedYAML: "YAML of several documents or without a mapping at the top, which mk does not read",
	envfile.EncryptedYAML:   "encrypted with SOPS, so mk only lists the keys",
}

func envListCommand(env *Env) *cobra.Command {
	return &cobra.Command{
		Use:        "list [--json] [<source>...]",
		SuggestFor: []string{"keys", "ls", "show", "host"},
		Short:      "List the keys env files set and where URLs point",
		Long: `List each file's keys, whether each is set or empty, the lines that
assign it (the last applies), and for a URL value its scheme, host, and
port. The status says whether Git tracks or ignores the file, whether it
is outside any repository, a Git revision, or missing. Lines that are not
assignments are listed by number. Without a source, mk lists the files
named .env or .env.* in the current directory.

In YAML, a key can also hold a list or an empty map. Of a file SOPS
encrypted, mk lists the keys and does nothing else.

The origin is left out when the value could put part of a password in the
host, or when loaders would read different hosts.`,
		Example: `  mk env list .env .env.local
  mk env list --json HEAD:.env.dev
  mk env list deploy/env/env.dev.yaml`,
		DisableFlagsInUseLine: true,
		Args:                  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				var err error
				if args, err = envFilesHere(); err != nil {
					return err
				}
			}
			files := []fileFacts{}
			var sources []source
			var reals []string
			resolver := new(envwrite.Resolver)
			for _, arg := range args {
				src, err := readSource(cmd.Context(), arg, false)
				if err != nil {
					return err
				}
				sources = append(sources, src)
				if !src.revision && !src.missing {
					real, err := resolvedBy(resolver, src.label)
					if err != nil {
						return err
					}
					reals = append(reals, real)
				}
			}
			statuses, err := gitStatuses(cmd.Context(), reals)
			if err != nil {
				return err
			}
			for _, src := range sources {
				status := "missing"
				switch {
				case src.revision:
					status = "revision"
				case !src.missing:
					status, statuses = statuses[0], statuses[1:]
				}
				files = append(files, facts(src, status))
			}
			if jsonOutput(cmd) {
				return writeResult(cmd, env, map[string]any{"files": files}, "")
			}
			var text strings.Builder
			for _, f := range files {
				fmt.Fprintf(&text, "%s  %s\n", f.File, f.Status)
				w := tabwriter.NewWriter(&text, 0, 0, 2, ' ', 0)
				type row struct {
					line int
					text string
				}
				var rows []row
				for _, k := range f.Keys {
					lines := make([]string, len(k.Lines))
					for i, l := range k.Lines {
						lines[i] = fmt.Sprint(l)
					}
					rows = append(rows, row{k.Lines[0], fmt.Sprintf("  %s\t%s\t%s\t%s", strings.Join(lines, ","), k.Name, k.State, k.Origin)})
				}
				for _, p := range f.Problems {
					rows = append(rows, row{p.Line, fmt.Sprintf("  %d\t-\t%s\t", p.Line, problemText[envfile.ProblemKind(p.Kind)])})
				}
				slices.SortStableFunc(rows, func(a, b row) int { return a.line - b.line })
				for _, r := range rows {
					fmt.Fprintln(w, strings.TrimRight(r.text, "\t"))
				}
				_ = w.Flush()
			}
			return writeResult(cmd, env, map[string]any{"files": files}, text.String())
		},
	}
}

// envFilesHere are the files of the current directory named .env or
// .env.*, other than what mk env stages while writing.
func envFilesHere() ([]string, error) {
	entries, err := os.ReadDir(".")
	if err != nil {
		return nil, fileError(err)
	}
	var names []string
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if (name == ".env" || strings.HasPrefix(name, ".env.")) && !envwrite.Staged(name) && !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return nil, envError(store.KindNotFound, "the current directory has no file named .env or .env.*", "name the files to list, such as mk env list config/.env")
	}
	return names, nil
}

func facts(src source, status string) fileFacts {
	facts := fileFacts{File: src.label, Status: status, Keys: []keyFact{}, Problems: []problemFact{}}
	if src.missing {
		return facts
	}
	f := src.parse()
	index := map[string]int{}
	for _, a := range f.Assignments() {
		i, ok := index[a.Key]
		if !ok {
			i = len(facts.Keys)
			index[a.Key] = i
			facts.Keys = append(facts.Keys, keyFact{Name: a.Key})
		}
		// The last assignment is the one loaders apply.
		k := &facts.Keys[i]
		k.Lines = append(k.Lines, a.Line)
		switch {
		case a.Holds != "":
			k.State = a.Holds
		case len(a.Value) == 0:
			k.State = "empty"
		default:
			k.State = "set"
		}
		k.Origin, _ = envfile.Origin(a)
	}
	for _, p := range f.Problems() {
		facts.Problems = append(facts.Problems, problemFact{p.Line, string(p.Kind)})
	}
	return facts
}

type keyDiff struct {
	Name      string `json:"name"`
	Change    string `json:"change"`
	FromLines []int  `json:"from_lines"`
	ToLines   []int  `json:"to_lines"`
}

func envDiffCommand(env *Env) *cobra.Command {
	return &cobra.Command{
		Use: "diff",
		Annotations: map[string]string{usageAnnotation: `mk env diff [--json] <file>
mk env diff [--json] <source> <source>`},
		SuggestFor: []string{"compare"},
		Short:      "Show which keys differ between env files or Git revisions",
		Long: `Compare the values loaders apply, key by key, without showing them. With
one file, compare HEAD's version of it with the file; with two sources,
compare the first with the second. A key is added, removed, or changed.
other lines differ means comments, blank lines, the way a value is written,
or assignments a later one overrides changed too. In YAML, true and 'true'
differ, since templates tell them apart. Differences do not change the exit
status.`,
		Example: `  mk env diff .env.dev
  mk env diff .env ../api/.env
  mk env diff HEAD~1:.env.dev .env.dev
  mk env diff env.dev.yaml env.stg.yaml`,
		Args: countArgs("diff takes one file or two sources", 1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			var from, to source
			var err error
			if len(args) == 1 {
				if to, err = readSource(ctx, args[0], true); err != nil {
					return err
				}
				if from, err = headVersion(ctx, args[0]); err != nil {
					return err
				}
			} else {
				if from, err = readSource(ctx, args[0], true); err != nil {
					return err
				}
				if to, err = readSource(ctx, args[1], true); err != nil {
					return err
				}
			}
			var files [2]*envfile.File
			for i, src := range []source{from, to} {
				if files[i], err = src.readable(); err != nil {
					return err
				}
				if files[i].Editable() != nil {
					return envError(store.KindInvalid, "a source has an unclosed or ambiguous quote, or Git conflict markers, so mk cannot tell its keys apart",
						"mk env list "+shellQuote(src.label)+" shows the line; for a conflict, mk env resolve settles it from Git's stages")
				}
			}
			changes := envfile.Diff(files[0], files[1])
			keys := []keyDiff{}
			var text strings.Builder
			w := tabwriter.NewWriter(&text, 0, 0, 2, ' ', 0)
			for _, k := range changes.Keys {
				keys = append(keys, keyDiff{k.Key, k.Change, orEmpty(k.FromLines), orEmpty(k.ToLines)})
				where := ""
				if k.Change == "removed" {
					where = fmt.Sprintf("was line %d", k.FromLines[len(k.FromLines)-1])
				} else {
					where = fmt.Sprintf("line %d", k.ToLines[len(k.ToLines)-1])
				}
				fmt.Fprintf(w, "%s\t%s\t%s\n", k.Key, k.Change, where)
			}
			_ = w.Flush()
			if len(keys) == 0 {
				text.WriteString("no keys differ\n")
			}
			if changes.OtherLinesDiffer {
				text.WriteString("other lines differ\n")
			}
			return writeResult(cmd, env, map[string]any{"from": from.label, "to": to.label, "keys": keys, "other_lines_differ": changes.OtherLinesDiffer}, text.String())
		},
	}
}

func orEmpty(lines []int) []int {
	if lines == nil {
		return []int{}
	}
	return lines
}
