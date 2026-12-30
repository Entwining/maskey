package cli

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Entwining/maskey/internal/activity"
	"github.com/Entwining/maskey/internal/envfile"
	"github.com/Entwining/maskey/internal/envwrite"
	"github.com/Entwining/maskey/internal/store"
	"github.com/Entwining/maskey/internal/stores"
)

type envResult struct {
	File      string `json:"file"`
	Key       string `json:"key,omitempty"`
	Action    string `json:"action"`
	Line      int    `json:"line,omitempty"`
	SplitFrom string `json:"split_from,omitempty"`
	// Undone is the operation undo reverted, and Keys the keys it or
	// resolve concerned.
	Undone string            `json:"undone,omitempty"`
	Keys   any               `json:"keys,omitempty"`
	Stages map[string]string `json:"stages,omitempty"`
	// Backups is how many backups clean removed.
	Backups *int `json:"backups,omitempty"`
}

func writeEnvResults(cmd *cobra.Command, env *Env, results []envResult, text string) error {
	if err := writeResult(cmd, env, map[string]any{"results": results}, text); err != nil {
		return withHint(err, "the command took effect before its output failed; mk env list shows the file")
	}
	return nil
}

var envInput = secretInput{"value", "the file was not changed", "cancelled before the file was changed"}

const (
	minGenerated = 16
	maxGenerated = 512
)

func envSetCommand(env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use: "set",
		Annotations: map[string]string{usageAnnotation: `mk env set [--json] <file> <KEY> --value <text>
mk env set [--json] <file> <KEY> (--stdin | --generate <bytes> | --from <source> [--key <KEY>])
mk env set [--store <name>] [--json] <file> <KEY> --entry <namespace>/<NAME>`},
		SuggestFor: []string{"write", "put", "add"},
		Short:      "Set one key of an env file",
		Long: `Set KEY in the file from exactly one source. mk rewrites the assignment
loaders apply, the last one, keeping its indentation, export, blanks, and
comment, or appends one, in the file's line endings. Earlier assignments
of KEY stay, and mk warns about them. Everything else in the file keeps
its bytes. A new file gets mode 0600; its directory must exist.

--value writes text that is not secret, into any file; it stays in the
command line. Every other source is a secret, which goes only into a
regular file named .env or .env.<suffix> that Git ignores or that no
repository holds; otherwise mk fails with not_ignored or invalid.

--stdin reads one value, dropping the final line ending of a one-line
value. --generate writes the hex of 16 to 512 random bytes, and leaves a
key that is already set alone; to rotate it, unset it first. --entry
writes an entry's value; an entry of kind ssh goes into no file, and one
that asks before use waits until the owner allows the command. --from
copies the value of KEY, or of --key, from another source.

In a YAML file, a new key goes after the last value of its mapping, as
text: true and 120 get quotes. A replaced value keeps its quotes, or stays
an unquoted boolean or short number. mk refuses to put text where a list or
a map is, and an edit that would change any other key, such as one that
shares the value through an anchor.

mk writes values that loaders read differently, such as one with $ or
both kinds of quote, and warns. The result is added, replaced, or
unchanged. mk env undo <file> restores the file as it was.`,
		Example: `  mk env set .env.local STRIPE_KEY --entry stripe/STRIPE_KEY
  mk env set .env.local SESSION_SECRET --generate 32
  mk env set .env.local API_DATABASE_URL --from ../api/.env --key DATABASE_URL
  mk env set .env.local API_ORIGIN --value https://api.example.test
  mk env set env.dev.yaml app.env.API_ORIGIN --value https://api.example.test
  op read op://dev/stripe/key | mk env set .env.local STRIPE_KEY --stdin`,
		Args: countArgs("set takes a file and a key", 2, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			file, key := args[0], args[1]
			if err := validKey(key, 2); err != nil {
				return err
			}
			isYAML := envfile.IsYAML(file)
			if !isYAML && strings.ContainsAny(key, ".-") {
				// Some loaders and every shell read no such name.
				return withHint(atArgument(&store.Error{Kind: store.KindInvalid, Message: "mk env set writes only keys of the form [A-Za-z_][A-Za-z0-9_]*"}, 2),
					"choose a name the program reads from its environment")
			}
			flags := cmd.Flags()
			stdin, _ := flags.GetBool("stdin")
			sources := 0
			for _, name := range []string{"value", "generate", "entry", "from"} {
				if flags.Changed(name) {
					sources++
				}
			}
			if stdin {
				sources++
			}
			switch {
			case sources != 1:
				return usageError("set needs exactly one of --value, --stdin, --generate, --entry, or --from")
			case flags.Changed("key") && !flags.Changed("from"):
				return usageError("--key names a key of the --from source")
			case flags.Changed(storeFlag) && !flags.Changed("entry"):
				return usageError("--store applies only to --entry")
			}
			generate, _ := flags.GetInt("generate")
			if flags.Changed("generate") && (generate < minGenerated || generate > maxGenerated) {
				return withHint(usageError("--generate takes 16 to 512 bytes"), "32 bytes, written as 64 hex digits, suits most secrets")
			}
			real, err := resolved(file)
			if err != nil {
				return err
			}
			if !flags.Changed("value") {
				if err := secretTarget(ctx, real); err != nil {
					return err
				}
			}
			var value []byte
			switch {
			case flags.Changed("value"):
				text, _ := flags.GetString("value")
				value = []byte(text)
			case stdin:
				if value, err = readInput(ctx, env, "", true, envInput); err != nil {
					return err
				}
			case flags.Changed("entry"):
				if value, err = entryValue(cmd, env); err != nil {
					return err
				}
			case flags.Changed("from"):
				from, _ := flags.GetString("from")
				sourceKey := key
				if flags.Changed("key") {
					sourceKey, _ = flags.GetString("key")
					if err := validKey(sourceKey, 0); err != nil {
						return err
					}
				}
				if value, err = sourceValue(cmd, from, sourceKey, "mk env list "+shellQuote(from)+" shows its keys"); err != nil {
					return err
				}
			}
			if !flags.Changed("value") && !flags.Changed("generate") && len(value) == 0 {
				return envError(store.KindInvalid, "the value is empty", "check the source; --value '' writes an empty value")
			}
			var change envfile.Change
			changed, err := editFile(ctx, env, real, "set", !flags.Changed("value"), func(old []byte, _ bool) ([]byte, []string, error) {
				f := envfile.ParseNamed(file, old)
				// Before --generate's check, which would report such a file unchanged.
				if err := f.Editable(); err != nil {
					return nil, nil, err
				}
				full, err := f.Resolve(key)
				if err != nil {
					return nil, nil, err
				}
				if a, ok := f.Lookup(full); ok && generate > 0 && len(a.Value) > 0 {
					change = envfile.Change{Key: full, Action: envfile.Unchanged, Line: a.Line}
					return old, nil, nil
				}
				if generate > 0 {
					value = make([]byte, generate)
					_, _ = rand.Read(value)
					value = []byte(hex.EncodeToString(value))
				}
				out, c, err := f.Set(full, value)
				if errors.Is(err, envfile.ErrNUL) {
					return nil, nil, envError(store.KindInvalid, "the value contains a NUL byte, which no env file can hold", "check the source; "+envInput.unchanged)
				}
				if err != nil {
					return nil, nil, err
				}
				if a, ok := envfile.ParseNamed(file, out).Lookup(full); !ok || !bytes.Equal(a.Value, value) {
					return nil, nil, envError(kindInternal, "mk could not write the value so that it reads back", "tell the owner; "+envInput.unchanged)
				}
				change = c
				return out, []string{full}, nil
			})
			if err != nil {
				return err
			}
			key = change.Key
			if len(change.Others) > 0 {
				warn(cmd, env, fmt.Sprintf("%s is also assigned on %s, which loaders override", key, lineList(change.Others)), "")
			}
			if _, portable, _ := envfile.Render(value); changed && !portable && !isYAML {
				message := "the value needs escaping, which some loaders read differently"
				if bytes.IndexByte(value, '$') >= 0 {
					message = "the value contains variable expansion syntax, which some loaders expand"
				}
				warn(cmd, env, message, "check that the program reads the value it needs")
			}
			preposition := " in "
			if change.Action == envfile.Added {
				preposition = " to "
			}
			text := fmt.Sprintf("%s %s%s%s (line %d)\n", change.Action, key, preposition, file, change.Line)
			if err := writeEnvResults(cmd, env, []envResult{{File: file, Key: key, Action: string(change.Action), Line: change.Line}}, text); err != nil {
				return err
			}
			if changed {
				undoHint(cmd, env, file)
			}
			return nil
		},
	}
	cmd.Flags().String("value", "", "Text that is not secret; it stays in the command line")
	cmd.Flags().Bool("stdin", false, "Read the value from standard input")
	cmd.Flags().Int("generate", 0, "Write a new secret of this many random `<bytes>` in hex, unless the key is set")
	cmd.Flags().String("entry", "", "Write the value of this `<namespace>/<NAME>`")
	cmd.Flags().String("from", "", "Copy the value from this env file or Git `<source>`")
	cmd.Flags().String("key", "", "The `<KEY>` to read from the --from source, if not the same")
	addStoreFlag(cmd, env)
	return cmd
}

func entryValue(cmd *cobra.Command, env *Env) ([]byte, error) {
	arg, _ := cmd.Flags().GetString("entry")
	ref, err := parseEntry(arg, 0)
	if err != nil {
		return nil, withHint(err, "give --entry an entry of the form <namespace>/<NAME>")
	}
	if err := useStore(cmd, env); err != nil {
		return nil, err
	}
	entries, err := env.store.Values(activity.WithVia(cmd.Context(), "env"), []store.Ref{ref})
	if store.IsKind(err, store.KindNotFound) {
		// Its position is that of --entry, not of an operand.
		return nil, withHint(atArgument(err, 0), "mk list shows the entries")
	}
	if store.IsKind(err, store.KindCancelled) {
		return nil, withHint(err, "leave the file unchanged unless the owner asks to try again")
	}
	var e *store.Error
	if errors.As(err, &e) && !errors.As(err, new(*hinted)) {
		if e.Kind == store.KindConflict && env.connection.Type == stores.Bitwarden {
			return nil, withHint(err, bitwardenConflict(env, e))
		}
		// The default recoveries send the agent to mk doctor, which reads
		// every store.
		if hint, ok := doctorRecoveries[e.Kind]; ok {
			if hint == "" {
				hint = "settle what the message names, then retry"
			}
			return nil, withHint(err, hint)
		}
	}
	if err != nil {
		return nil, err
	}
	if entries[0].Kind == store.ValueSSH {
		return nil, envError(store.KindInvalid, "an entry of kind ssh goes into no file",
			fmt.Sprintf("give the program the key with mk run %s -- <command>, which lends it through an SSH agent", ref))
	}
	return entries[0].Value, nil
}

func sourceValue(cmd *cobra.Command, arg, key, hint string) ([]byte, error) {
	src, err := readSource(cmd.Context(), arg, true)
	if err != nil {
		return nil, err
	}
	f, err := src.readable()
	if err != nil {
		return nil, err
	}
	a, err := sourceKey(f, arg, key, "the source assigns no such key", hint)
	return a.Value, err
}

func lineList(lines []int) string {
	text := make([]string, len(lines))
	for i, l := range lines {
		text[i] = fmt.Sprint(l)
	}
	if len(lines) == 1 {
		return "line " + text[0]
	}
	return "lines " + strings.Join(text, ", ")
}

// existingFile is the error of an edit of a file that does not exist.
func existingFile(existed bool) error {
	if existed {
		return nil
	}
	return envError(store.KindNotFound, "the file does not exist", "check the path; mk env list shows the env files of the current directory")
}

func envUnsetCommand(env *Env) *cobra.Command {
	return &cobra.Command{
		Use:        "unset [--json] <file> <KEY>...",
		SuggestFor: []string{"rm", "delete", "remove"},
		Short:      "Remove keys from an env file",
		Long: `Remove every assignment of each KEY, whole lines included. A key the
file does not assign is unchanged. mk env undo <file> restores the file.`,
		Example:               "  mk env unset .env.local LEGACY_TOKEN",
		DisableFlagsInUseLine: true,
		Args:                  countArgs("unset takes a file and at least one key", 2, -1),
		RunE: func(cmd *cobra.Command, args []string) error {
			file, keys := args[0], args[1:]
			for i, key := range keys {
				if err := validKey(key, i+2); err != nil {
					return err
				}
			}
			real, err := resolved(file)
			if err != nil {
				return err
			}
			var changes []envfile.Change
			changed, err := editFile(cmd.Context(), env, real, "unset", false, func(old []byte, existed bool) ([]byte, []string, error) {
				if err := existingFile(existed); err != nil {
					return nil, nil, err
				}
				out, c, err := envfile.ParseNamed(file, old).Unset(keys...)
				changes = c
				var full []string
				for _, change := range c {
					full = append(full, change.Key)
				}
				return out, full, err
			})
			if err != nil {
				return err
			}
			results := []envResult{}
			var text strings.Builder
			for _, c := range changes {
				results = append(results, envResult{File: file, Key: c.Key, Action: string(c.Action), Line: c.Line})
				if c.Action == envfile.Removed {
					fmt.Fprintf(&text, "removed %s from %s (line %d)\n", c.Key, file, c.Line)
				} else {
					fmt.Fprintf(&text, "unchanged %s, which %s does not assign\n", c.Key, file)
				}
			}
			if err := writeEnvResults(cmd, env, results, text.String()); err != nil {
				return err
			}
			if changed {
				undoHint(cmd, env, file)
			}
			return nil
		},
	}
}

func envSplitCommand(env *Env) *cobra.Command {
	return &cobra.Command{
		Use:   "split [--json] <file> <KEY>",
		Short: "Move an assignment glued onto another line onto its own",
		Long: `Repair a line such as A=fooB=bar, left by appending B=bar to a file
without a final newline. mk looks for KEY= after another assignment's =,
outside its quotes, and needs exactly one; it starts a line there. The
result names the key whose line it split. mk env undo <file> restores the
file.`,
		Example:               "  mk env split .env.local SESSION_SECRET",
		DisableFlagsInUseLine: true,
		Args:                  countArgs("split takes a file and a key", 2, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			file, key := args[0], args[1]
			if err := validKey(key, 2); err != nil {
				return err
			}
			real, err := resolved(file)
			if err != nil {
				return err
			}
			if err := dotenvOnly(file, "split", "mk env list "+shellQuote(file)+" shows where the file stops being valid; mk env undo "+shellQuote(file)+" reverts a change mk env made"); err != nil {
				return err
			}
			var change envfile.Change
			_, err = editFile(cmd.Context(), env, real, "split", false, func(old []byte, existed bool) ([]byte, []string, error) {
				if err := existingFile(existed); err != nil {
					return nil, nil, err
				}
				out, c, err := envfile.Parse(old).Split(key)
				switch {
				case errors.Is(err, envfile.ErrNoKey):
					return nil, nil, envError(store.KindNotFound, "no assignment of the key is glued onto another line", "mk env list "+shellQuote(file)+" shows the keys the file assigns")
				case errors.Is(err, envfile.ErrAmbiguous):
					return nil, nil, envError(store.KindConflict, "the key is glued onto more than one line", "tell the owner the lines mk env list "+shellQuote(file)+" shows; mk env cannot tell where each value ends")
				}
				change = c
				return out, []string{key}, err
			})
			if err != nil {
				return err
			}
			text := fmt.Sprintf("split %s from the line of %s in %s (line %d)\n", key, change.From, file, change.Line)
			if err := writeEnvResults(cmd, env, []envResult{{File: file, Key: key, Action: "split", Line: change.Line, SplitFrom: change.From}}, text); err != nil {
				return err
			}
			undoHint(cmd, env, file)
			return nil
		},
	}
}

func envUndoCommand(env *Env) *cobra.Command {
	return &cobra.Command{
		Use:   "undo [--json] <file>",
		Short: "Restore an env file as it was before mk env last changed it",
		Long: `Restore the bytes and mode the last change by mk env replaced, or remove
a file it created, and drop that backup; repeat to go further back. mk
restores only a file that still holds what mk env wrote, and only while Git
holds the file no more openly than when mk env wrote it: a file it ignored
then, or that no repository held, must still be one, and a file untracked
then must not be tracked now; otherwise it fails with not_ignored. Backups
last 7 days, at most 5 per file, until mk env clean removes them.`,
		Example:               "  mk env undo .env.local",
		DisableFlagsInUseLine: true,
		Args:                  countArgs("undo takes one file", 1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			file := args[0]
			b, err := backups(env)
			if err != nil {
				return err
			}
			real, err := resolved(file)
			if err != nil {
				return err
			}
			record, err := b.Undo(real, undoCheck(cmd.Context(), real))
			switch {
			case errors.Is(err, envwrite.ErrNoBackup):
				return envError(store.KindNotFound, "mk env has no backup of the file", "mk env undo reverts only changes mk env made in the last 7 days and not yet cleaned")
			case errors.Is(err, envwrite.ErrModified):
				return envError(store.KindConflict, "the file changed after mk env last wrote it", "check it with mk env list or mk env diff; mk env undo restores only a file as mk env left it")
			case err != nil:
				return fileError(err)
			}
			if record.Kept {
				warn(cmd, env, "mk could not remove the backup it restored", "the next mk env undo skips it; "+fileHint)
			}
			text := fmt.Sprintf("restored %s as it was before mk env %s %s\n", file, record.Op, strings.Join(record.Keys, " "))
			return writeEnvResults(cmd, env, []envResult{{File: file, Action: "restored", Undone: record.Op, Keys: record.Keys}}, text)
		},
	}
}

func envCleanCommand(env *Env) *cobra.Command {
	return &cobra.Command{
		Use:                   "clean [--json] <file>...",
		Short:                 "Remove the backups mk env keeps of env files",
		Long:                  `Remove every backup mk env keeps of each file, which mk env undo can then no longer restore. Run it once a change is verified.`,
		Example:               "  mk env clean .env.local",
		DisableFlagsInUseLine: true,
		Args:                  countArgs("clean takes at least one file", 1, -1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := backups(env)
			if err != nil {
				return err
			}
			results := []envResult{}
			var text strings.Builder
			for i, file := range args {
				real, err := resolved(file)
				var n int
				if err == nil {
					n, err = b.Clean(real)
				}
				if err != nil && i > 0 {
					// An earlier file's backups are gone already.
					return withHint(fileError(err), "mk env cleaned the backups of "+strings.Join(args[:i], " ")+" before it failed; repeat for the rest")
				}
				if err != nil {
					return fileError(err)
				}
				results = append(results, envResult{File: file, Action: "cleaned", Backups: &n})
				fmt.Fprintf(&text, "cleaned %s of %s\n", count(n, "backup", "backups"), file)
			}
			return writeEnvResults(cmd, env, results, text.String())
		},
	}
}
