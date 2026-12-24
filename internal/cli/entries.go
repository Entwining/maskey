package cli

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/Entwining/maskey/internal/sshagent"
	"github.com/Entwining/maskey/internal/store"
	"github.com/Entwining/maskey/internal/stores"
)

func listCommand(env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:        "list [--store <name>] [--json] [<namespace>]",
		SuggestFor: []string{"ls"},
		Short:      "List entry references",
		Long: `List entries without values, sorted by namespace and name.

Print one <namespace>/<NAME> per line, with no heading. A namespace with
no entries is not found. An empty unfiltered text list succeeds with empty
stdout and mk: no entries on stderr.
Values and notes are never printed.

JSON adds kind, modified when known, program_access, and ask_before_use.
program_access means any program can get the raw value. ask_before_use
means a program's use waits until the owner allows it in a Maskey window.
Maskey requires owner approval for changes. Anyone with write access to
an underlying Bitwarden project can change both settings there.
If conflict is true, multiple Bitwarden secrets share the reference.
Give them distinct references and sync before relying on either setting.
The result is {"entries":[...]}; an empty result is {"entries":[]} with
no stderr message.`,
		Example: `  mk list
  mk list github
  mk list --json github`,
		DisableFlagsInUseLine: true,
		Args:                  countArgs("list takes at most one namespace", 0, 1),
		ValidArgsFunction: func(cmd *cobra.Command, args []string, _ string) ([]cobra.Completion, cobra.ShellCompDirective) {
			if len(args) > 0 {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			if useStore(cmd, env) != nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			namespaces, err := env.store.Namespaces(cmd.Context())
			if err != nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			names := make([]cobra.Completion, len(namespaces))
			for i, n := range namespaces {
				names[i] = n.Name
			}
			return names, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				if err := store.ValidateNamespace(args[0]); err != nil {
					return atArgument(err, 1)
				}
			}
			_, refs, attributes, err := env.store.Listing(cmd.Context())
			if err != nil {
				return err
			}
			if len(args) == 1 {
				refs = slices.DeleteFunc(refs, func(ref store.Ref) bool { return ref.Namespace != args[0] })
				if len(refs) == 0 {
					return &store.Error{Kind: store.KindNotFound, Argument: 1, Message: "the namespace has no entries"}
				}
			}
			if jsonOutput(cmd) {
				type entry struct {
					store.Ref
					Kind          store.ValueKind `json:"kind"`
					Modified      time.Time       `json:"modified,omitzero"`
					ProgramAccess bool            `json:"program_access"`
					AskBeforeUse  bool            `json:"ask_before_use"`
					Conflict      bool            `json:"conflict,omitempty"`
				}
				entries := make([]entry, len(refs))
				for i, ref := range refs {
					a := attributes[ref]
					entries[i] = entry{ref, store.ValueKindOf(ref.Name, a.Kind), a.Modified.UTC(), a.ProgramAccess, a.AskBeforeUse, a.Conflict != nil}
				}
				return writeJSON(env.Stdout, map[string]any{"entries": entries})
			}
			var text strings.Builder
			for _, ref := range refs {
				fmt.Fprintln(&text, ref)
			}
			if len(refs) == 0 {
				fmt.Fprintln(env.Stderr, "mk: no entries")
			}
			return writeText(env, text.String())
		},
	}
	addJSONFlag(cmd, "Write entries or errors as JSON")
	return cmd
}

func setCommand(env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use: "set",
		Annotations: map[string]string{usageAnnotation: `mk set [--store <name>] [--yes] [--json] <namespace>/<NAME>...
mk set --stdin [--store <name>] [--json] <namespace>/<NAME>
mk set --from <source> [--key <KEY>] [--store <name>] [--yes] [--json] <namespace>/<NAME>...`},
		SuggestFor: []string{"add", "put", "create"},
		Short:      "Create entries or replace their values",
		Long: `Create entries or replace their values. By default, type one value per
entry at a hidden prompt, in argument order. This requires terminal stdin.

With --stdin, pipe or redirect one value for one entry. A one-line value
loses its final line ending, so gh auth token | mk set --stdin
github/GITHUB_TOKEN stores the token alone. A value of several lines,
such as a PEM key, is stored byte for byte, unless mk removes a private
key's passphrase as below. Empty values and NUL bytes are rejected.

An entry of kind ssh, such as a new one named DEPLOY_SSH_KEY, holds only
a private key mk run can lend, without a passphrase, which mk run does not
ask for. For a key protected by one, mk asks on the terminal for the
passphrase and stores the key without it, in its format but without its
comment. Without a terminal, or for a PKCS#8 key (ENCRYPTED PRIVATE KEY),
which mk cannot decrypt, it writes no entry. An entry of another kind
keeps a protected key as it is, for a program that reads the passphrase
from another entry, and mk warns.

When stdin is a terminal, mk lists the entries that already exist and
asks once before replacing their values, which the Keychain does not
keep. Type y or yes and press Return to confirm, ignoring case; --yes
skips the question. With --stdin, mk replaces without asking, and the
result line says replaced.

With --from, mk stores the value an env file, or a Git revision of one,
assigns to NAME, or to --key for one entry. It compares an existing
entry's value: an equal one is unchanged, and another one is replaced
only with --yes or after the question on a terminal, else mk fails with
exists. An existing entry of kind ssh counts as another value, and one
that asks before use is compared once the owner allows the command.

Names are case-sensitive: github/github_token is a different entry
from github/GITHUB_TOKEN, and mk run sets both. mk warns before creating an
entry whose name differs only in case from an existing one; press
Ctrl-C at the value prompt to stop.

A namespace starts with an ASCII letter or digit, followed by ASCII
letters, digits, '.', '_' or '-'. NAME starts with an ASCII letter or
'_', followed by ASCII letters, digits or '_'. Each reference may appear
once.

mk checks all references and reads and validates all values before
writing. It writes in order and stops at the first failure. Earlier
writes remain. Replacing a value preserves its kind, notes, program
access, and whether the entry asks before use. New entries start without
program access and do not ask.`,
		Example: `  mk set aws/AWS_ACCESS_KEY_ID aws/AWS_SECRET_ACCESS_KEY
  gh auth token | mk set --stdin github/GITHUB_TOKEN
  mk set --from .env.local stripe/STRIPE_KEY`,
		Args:              countArgs("set needs at least one entry", 1, -1),
		ValidArgsFunction: completeEntries(env, -1),
		RunE: func(cmd *cobra.Command, args []string) error {
			refs, err := parseEntries(args)
			if store.IsKind(err, kindUsage) {
				// An operand that is no entry is likely the value itself.
				return withHint(err, "enter the value at the hidden prompt or pipe one value to mk set --stdin <namespace>/<NAME>")
			}
			if err == nil {
				err = distinct(refs)
			}
			if err != nil {
				return err
			}
			fromStdin, _ := cmd.Flags().GetBool("stdin")
			yes, _ := cmd.Flags().GetBool("yes")
			fromFile := cmd.Flags().Changed("from")
			terminal := term.IsTerminal(int(env.Stdin.Fd()))
			switch {
			case fromFile && fromStdin:
				return usageError("set takes --from or --stdin, not both")
			case cmd.Flags().Changed("key") && !fromFile:
				return usageError("--key names a key of the --from source")
			case cmd.Flags().Changed("key") && len(refs) > 1:
				return withHint(usageError("set --key takes exactly one entry"), "without --key, each entry takes the key of its NAME")
			case fromStdin && len(refs) > 1:
				return withHint(usageError("set --stdin takes exactly one entry"), "usage: mk set --stdin [--store <name>] [--json] <namespace>/<NAME>")
			case !fromStdin && !fromFile && !terminal:
				return withHint(usageError("standard input is not a terminal and set needs --stdin"),
					"pipe one value to mk set --stdin <namespace>/<NAME>, or have the owner run mk set <namespace>/<NAME> in their terminal")
			}
			values := make([][]byte, len(refs))
			if fromFile {
				if values, err = fileValues(cmd, refs); err != nil {
					return err
				}
			}
			_, existing, attributes, err := env.store.Listing(cmd.Context())
			if err != nil {
				return err
			}
			var replacing []store.Ref
			for _, ref := range refs {
				if a, exists := attributes[ref]; exists {
					if a.Conflict != nil {
						return a.Conflict
					}
					replacing = append(replacing, ref)
					continue
				}
				var twins []string
				for _, twin := range store.CaseTwins(ref, existing) {
					twins = append(twins, twin.String())
				}
				if len(twins) > 0 {
					warn(cmd, env, fmt.Sprintf("%s differs only in case from %s", ref, strings.Join(twins, " and ")),
						"names are case-sensitive, so this creates a second entry; mk delete removes the one you do not need")
				}
			}
			unchanged := map[store.Ref]bool{}
			if fromFile {
				if replacing, err = differing(cmd, env, refs, values, attributes, unchanged); err != nil {
					return err
				}
				if len(replacing) > 0 && !yes && !terminal {
					position := slices.Index(refs, replacing[0]) + 1
					return withHint(atArgument(&store.Error{Kind: store.KindExists, Message: "the entry holds another value"}, position),
						"add --yes to replace it, which the store does not keep")
				}
			}
			// Asked before the first value is typed, so a declined answer
			// leaves nothing to discard.
			ask := !fromStdin && !yes
			if ask && len(replacing) > 0 {
				noun, consequence := "value", "The current value is not kept."
				if len(replacing) > 1 {
					noun, consequence = "values", "Their current values are not kept."
				}
				var prompt strings.Builder
				place := ""
				if env.connection.Type != stores.ICloud {
					place = " in " + remotePlace(env.connection)
				}
				fmt.Fprintf(&prompt, "Replace the %s of %s%s:\n", noun, count(len(replacing), "entry", "entries"), place)
				for _, ref := range replacing {
					fmt.Fprintf(&prompt, "  %s\n", ref)
				}
				prompt.WriteString(consequence + " Continue? [y/N] ")
				if err := confirm(cmd.Context(), env, prompt.String(), "no entries were written"); err != nil {
					return err
				}
			}
			for i, ref := range refs {
				value := values[i]
				if !fromFile {
					if value, err = readValue(cmd.Context(), env, ref, i, len(refs), fromStdin); err != nil {
						return err
					}
				}
				if err := store.ValidateValue(value); err != nil {
					return atArgument(err, i+1)
				}
				if store.ValueKindOf(ref.Name, attributes[ref].Kind) == store.ValueSSH {
					// What mk run lends decides, so a key after a certificate
					// is refused before its passphrase is asked for.
					_, _, err := sshagent.Key(value)
					if errors.Is(err, sshagent.ErrPassphrase) {
						if value, err = removePassphrase(cmd, env, ref, value); err != nil {
							return err
						}
						// A key that decrypts can still be one the agent
						// cannot lend, such as a P-224 key.
						_, _, err = sshagent.Key(value)
					}
					switch {
					case err != nil && (fromStdin || fromFile):
						return sshKeyError(ref, err, "store the private key itself, not its .pub file or a certificate before the key")
					case err != nil:
						return sshKeyError(ref, err, fmt.Sprintf("an SSH key has several lines, which the hidden prompt does not read; pipe it with mk set --stdin %s < <file>", ref))
					}
				} else if protected(value) {
					// Offer an SSH Key entry only for a key it would take.
					hint := "keep it when the program reads the passphrase from another entry"
					switch _, _, err := sshagent.Key(value); {
					case errors.Is(err, sshagent.ErrPassphrase):
						hint += fmt.Sprintf("; for ssh or git, mk set --stdin %s/<NAME>_SSH_KEY < <file> stores the key without it", ref.Namespace)
					case errors.Is(err, sshagent.ErrPKCS8):
						hint += fmt.Sprintf("; for ssh or git, openssl pkey -in <file> | mk set --stdin %s/<NAME>_SSH_KEY stores the key without it", ref.Namespace)
					}
					warn(cmd, env, "the private key is protected by a passphrase, which mk stores with it", hint)
				}
				values[i] = value
			}
			return writeEach(cmd, env, refs, func(i int, ref store.Ref) (string, error) {
				if unchanged[ref] {
					return "unchanged", nil
				}
				if _, existed := attributes[ref]; (ask || fromFile) && !existed {
					// Unconfirmed, so an entry created since the listing
					// fails rather than being replaced.
					err := env.store.Create(cmd.Context(), ref, values[i], store.Details{Kind: store.InferValueKind(ref.Name)})
					if fromFile && store.IsKind(err, store.KindExists) {
						err = withHint(err, "it was created after mk checked; run the command again to compare it")
					}
					return "created", err
				}
				created, err := env.store.Set(cmd.Context(), ref, values[i])
				if created {
					return "created", err
				}
				return "replaced", err
			})
		},
	}
	cmd.Flags().Bool("stdin", false, "Read one value from standard input")
	cmd.Flags().String("from", "", "Read each value from this env file or Git `<source>`")
	cmd.Flags().String("key", "", "The `<KEY>` to read from the --from source, if not NAME")
	cmd.Flags().BoolP("yes", "y", false, "Replace existing entries without asking")
	addJSONFlag(cmd, "Write results or errors as JSON")
	return cmd
}

func getCommand(env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:        "get [--store <name>] [--json] <namespace>/<NAME>",
		SuggestFor: []string{"read", "print"},
		Short:      "Write a granted entry's raw value to non-terminal stdout",
		Long: `Use mk run <namespace>/<NAME> -- <command> when the command accepts an
environment variable. Use mk get for a helper that must capture stdout.

A grant applies to the entry, across consumers. Any program that can
run mk with access to that store can request the value. A Bitwarden
store can answer from its saved copy until the next successful refresh.

get refuses terminal stdout and entries without program access. On
success it writes the unmasked bytes exactly as stored, with no added
newline, label, or JSON wrapper.

For an entry that asks before use, get waits as mk run does until the
owner allows it.`,
		Annotations:           map[string]string{examplesHeadingAnnotation: "Helper command to configure:"},
		Example:               "  mk get anthropic/ANTHROPIC_API_KEY",
		DisableFlagsInUseLine: true,
		Args:                  countArgs("get takes exactly one entry", 1, 1),
		ValidArgsFunction:     completeEntries(env, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := parseEntry(args[0], 1)
			if err != nil {
				return err
			}
			// Checked before the lookup, so a refused value is never read.
			if f, ok := env.Stdout.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
				return withHint(usageError("get cannot write a raw value to terminal stdout"),
					"use mk run <namespace>/<NAME> -- <command>, or have the helper capture mk get itself; to see the value yourself, choose Show Value in Maskey")
			}
			value, err := env.store.GrantedValue(cmd.Context(), ref)
			if err != nil {
				return atArgument(err, 1)
			}
			if _, err := env.Stdout.Write(value); err != nil {
				return outputError()
			}
			return nil
		},
	}
	addJSONFlag(cmd, "Write errors as JSON; the value on stdout stays raw")
	return cmd
}

func renameCommand(env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:        "rename [--store <name>] [--json] <namespace>/<NAME> <new-namespace>/<NEW_NAME>",
		SuggestFor: []string{"mv", "move"},
		Short:      "Rename an entry or move it to another namespace",
		Long: `Rename an entry or move it to another namespace.

Change the reference in one write. The value, kind, notes, program
access, and whether the entry asks before use stay. The destination
must differ and must not already exist.

A namespace starts with an ASCII letter or digit, followed by ASCII
letters, digits, '.', '_' or '-'. NAME starts with an ASCII letter or
'_', followed by ASCII letters, digits or '_'.`,
		Example: `  mk rename github/TOKEN github/GITHUB_TOKEN
  mk rename work/NPM_TOKEN npm/NPM_TOKEN`,
		DisableFlagsInUseLine: true,
		Args:                  countArgs("rename takes the entry and its new reference", 2, 2),
		ValidArgsFunction:     completeEntries(env, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			refs, err := parseEntries(args)
			if err != nil {
				return err
			}
			from, to := refs[0], refs[1]
			if from == to {
				// Edit takes an unchanged entry as done without looking for it.
				return withHint(usageError("the new reference is the entry's own"), "choose a different namespace or name")
			}
			if err := env.store.Edit(cmd.Context(), from, to, nil, nil); err != nil {
				if store.IsKind(err, store.KindExists) {
					return atArgument(err, 2)
				}
				return atArgument(err, 1)
			}
			if err := writeResult(cmd, env, map[string]any{"from": from, "to": to}, fmt.Sprintf("renamed %s to %s\n", from, to)); err != nil {
				return withHint(err, "the entry was renamed; mk list shows it under the new reference")
			}
			return nil
		},
	}
	addJSONFlag(cmd, "Write the result or errors as JSON")
	return cmd
}

func deleteCommand(env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:        "delete [--store <name>] [--yes] [--json] <namespace>/<NAME>...",
		SuggestFor: []string{"rm", "remove"},
		Short:      "Delete entries from their store, wherever it is used",
		Long: `Delete entries from their store. In iCloud Keychain, deletion removes them
from this Mac and other Macs syncing this Keychain and cannot be undone. In
a Bitwarden store, it moves them to Bitwarden's trash and removes them from
the project for everyone who uses it; Maskey cannot restore them.

mk checks that every entry exists, lists the entries, and asks once.
Type y or yes and press Return to confirm, ignoring case. Without terminal
stdin, --yes is required. Use it only for entries the owner asked to delete.

Each reference may appear once. mk deletes in argument order and stops
at the first failure. Earlier deletions remain. An entry can change after
the initial check.`,
		Example: `  mk delete github/OLD_TOKEN npm/OLD_TOKEN
  mk delete --yes --json github/OLD_TOKEN`,
		DisableFlagsInUseLine: true,
		Args:                  countArgs("delete needs at least one entry", 1, -1),
		ValidArgsFunction:     completeEntries(env, -1),
		RunE: func(cmd *cobra.Command, args []string) error {
			refs, err := parseEntries(args)
			if err == nil {
				err = distinct(refs)
			}
			if err != nil {
				return err
			}
			yes, _ := cmd.Flags().GetBool("yes")
			if !yes && !term.IsTerminal(int(env.Stdin.Fd())) {
				return withHint(usageError("standard input is not a terminal and delete needs --yes"),
					"use --yes only for the entries the owner asked to delete")
			}
			_, _, attributes, err := env.store.Listing(cmd.Context())
			if err != nil {
				return err
			}
			for i, ref := range refs {
				a, exists := attributes[ref]
				if !exists {
					return &store.Error{Kind: store.KindNotFound, Argument: i + 1, Message: "the entry does not exist"}
				}
				if a.Conflict != nil {
					return a.Conflict
				}
			}
			if !yes {
				var prompt strings.Builder
				place, outcome := "this Mac and Macs syncing this Keychain", "This cannot be undone."
				if env.connection.Type != stores.ICloud {
					place = remotePlace(env.connection) + ", for everyone who uses it"
					outcome = "Bitwarden moves deleted entries to its trash, and Maskey cannot restore them."
				}
				fmt.Fprintf(&prompt, "Delete %s from %s:\n", count(len(refs), "entry", "entries"), place)
				for _, ref := range refs {
					fmt.Fprintf(&prompt, "  %s\n", ref)
				}
				prompt.WriteString(outcome + " Continue? [y/N] ")
				if err := confirm(cmd.Context(), env, prompt.String(), "no entries were deleted"); err != nil {
					return err
				}
			}
			return writeEach(cmd, env, refs, func(_ int, ref store.Ref) (string, error) {
				return "deleted", env.store.Delete(cmd.Context(), ref)
			})
		},
	}
	cmd.Flags().BoolP("yes", "y", false, "Delete without asking")
	addJSONFlag(cmd, "Write results or errors as JSON")
	return cmd
}

type result struct {
	store.Ref
	Action string `json:"action"`
}

const outputHint = "check the output destination before continuing; do not repeat confirmed writes"

// writeEach writes refs in order, each with write, which returns the action
// it performs, and stops at the first failure. In text, each confirmed
// write is printed as it happens; with --json, all of them once every write
// is done. A failure after the first write was attempted reports the
// confirmed writes and the positions not attempted.
func writeEach(cmd *cobra.Command, env *Env, refs []store.Ref, write func(i int, ref store.Ref) (string, error)) error {
	completed := []result{}
	stop := func(err error, next int) error { return stopped(err, completed, next, len(refs)) }
	for i, ref := range refs {
		if cmd.Context().Err() != nil {
			cancelled := &store.Error{Kind: store.KindCancelled, Message: "cancelled before any entry was written"}
			if i == 0 {
				return cancelled
			}
			cancelled.Message = "cancelled before the next write"
			return stop(cancelled, i)
		}
		action, err := write(i, ref)
		if err != nil {
			return stop(atArgument(err, i+1), i+1)
		}
		completed = append(completed, result{ref, action})
		if !jsonOutput(cmd) {
			if err := writeResults(env, completed[i:]); err != nil {
				return stop(err, i+1)
			}
		}
	}
	if jsonOutput(cmd) {
		if err := writeJSON(env.Stdout, map[string]any{"results": completed}); err != nil {
			return stop(withHint(err, outputHint), len(refs))
		}
	}
	return nil
}
