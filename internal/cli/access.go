package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Entwining/maskey/internal/owner"
	"github.com/Entwining/maskey/internal/store"
)

func grantCommand(env *Env) *cobra.Command {
	return accessCommand(env, true, &cobra.Command{
		Use:   "grant [--store <name>] [--json] <namespace>/<NAME>...",
		Short: "Give entries program access for mk get",
		Long: `Grant entries program access, so that mk get writes their values for any
program that can run mk and reach the store.`,
		Example: "  mk grant anthropic/ANTHROPIC_API_KEY",
	})
}

func revokeCommand(env *Env) *cobra.Command {
	return accessCommand(env, false, &cobra.Command{
		Use:   "revoke [--store <name>] [--json] <namespace>/<NAME>...",
		Short: "Take program access away from entries",
		Long: `Revoke entries' program access, so that mk get refuses them again. mk run
is unaffected.`,
		Example: "  mk revoke anthropic/ANTHROPIC_API_KEY",
	})
}

func accessCommand(env *Env, granted bool, cmd *cobra.Command) *cobra.Command {
	verb, done := "revoke", "revoked"
	if granted {
		verb, done = "grant", "granted"
	}
	cmd.Long += `

A change syncs with the entry. For Bitwarden, mk needs a live connection
and changes the secret's key. Project writers can change access directly.
Another Mac sees the new setting when it refreshes the store.

Maskey asks the owner to approve with a login password, Touch ID or Apple
Watch. One approval covers further grants and revokes by mk for 5 minutes.
When mk reuses it, it reports that on stderr or in JSON. Entries already
in the requested state need no approval. Cancelling the dialog or
interrupting mk while it is open changes nothing. After approval, the
Maskey service installed by mk setup finishes the changes even if mk stops.

Each reference may appear once. mk changes entries in argument order and
stops at the first failure. Earlier changes remain.`
	cmd.DisableFlagsInUseLine = true
	cmd.Args = countArgs(verb+" needs at least one entry", 1, -1)
	cmd.ValidArgsFunction = completeEntries(env, -1)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		refs, err := parseEntries(args)
		if err == nil {
			err = distinct(refs)
		}
		if err != nil {
			return err
		}
		changes, auth, err := env.changeAccess(cmd.Context(), refs, granted)
		results := make([]result, len(changes))
		for i, change := range changes {
			results[i] = result{change.Ref, "unchanged"}
			if change.Changed {
				results[i].Action = done
			}
		}
		// The errors after a change list the completed ones and how the owner
		// approved them, so they stand if stdout fails.
		stop := func(err error, next int) error {
			failure := stopped(err, results, next, len(refs))
			failure.Auth = auth
			return failure
		}
		var e *store.Error
		switch {
		case errors.As(err, &e) && e.Ref != nil && len(changes) < len(refs) && *e.Ref == refs[len(changes)]:
			// A failure that names an entry is the change to it.
			if !jsonOutput(cmd) {
				_ = writeResults(env, results)
				reportReuse(env, auth)
			}
			return stop(atArgument(err, len(changes)+1), len(changes)+1)
		case store.IsKind(err, store.KindUnavailable):
			return withHint(err, "run mk setup; program access changes only through the Maskey service")
		case err != nil:
			return err
		}
		if jsonOutput(cmd) {
			document := map[string]any{"results": results}
			if auth != "" {
				document["auth"] = auth
			}
			if err := writeJSON(env.Stdout, document); err != nil {
				return stop(withHint(err, outputHint), len(refs))
			}
			return nil
		}
		err = writeResults(env, results)
		reportReuse(env, auth)
		if err != nil {
			return stop(err, len(refs))
		}
		return nil
	}
	addJSONFlag(cmd, "Write results or errors as JSON")
	return cmd
}

// reportReuse says when changes needed no dialog.
func reportReuse(env *Env, auth string) {
	if auth == owner.Reused {
		fmt.Fprintln(env.Stderr, "mk: no dialog: the owner approved a change to program access in the last 5 minutes")
	}
}

func writeResults(env *Env, results []result) error {
	for _, r := range results {
		if _, err := fmt.Fprintln(env.Stdout, r.Action, r.Ref); err != nil {
			return withHint(outputError(), outputHint)
		}
	}
	return nil
}
