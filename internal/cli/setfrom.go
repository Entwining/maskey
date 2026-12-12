package cli

import (
	"bytes"
	"errors"
	"slices"

	"github.com/spf13/cobra"

	"github.com/Entwining/maskey/internal/activity"
	"github.com/Entwining/maskey/internal/envfile"
	"github.com/Entwining/maskey/internal/store"
)

// fileValues are the values the --from source assigns to each entry's
// NAME, or to --key.
func fileValues(cmd *cobra.Command, refs []store.Ref) ([][]byte, error) {
	from, _ := cmd.Flags().GetString("from")
	src, err := readSource(cmd.Context(), from, true)
	if err != nil {
		return nil, err
	}
	key, _ := cmd.Flags().GetString("key")
	if cmd.Flags().Changed("key") {
		if err := validKey(key, 0); err != nil {
			return nil, err
		}
	}
	f := envfile.Parse(src.data)
	values := make([][]byte, len(refs))
	for i, ref := range refs {
		if !cmd.Flags().Changed("key") {
			key = ref.Name
		}
		a, ok := f.Lookup(key)
		if !ok {
			return nil, envError(store.KindNotFound, "the source assigns no key "+key,
				"mk env list "+shellQuote(from)+" shows its keys; to store a whole file as one value, use mk set --stdin <namespace>/<NAME> < <file>")
		}
		if err := wholeValue(a, from); err != nil {
			return nil, err
		}
		if err := store.ValidateValue(a.Value); err != nil {
			return nil, withHint(atArgument(err, i+1), "mk env list "+shellQuote(from)+" shows whether the key is set")
		}
		values[i] = a.Value
	}
	return values, nil
}

// differing are the existing entries among refs whose value is not the
// one for them in values; it marks the equal ones in unchanged. An entry
// of kind ssh differs unread, since mk set may store a key otherwise than
// it was given.
func differing(cmd *cobra.Command, env *Env, refs []store.Ref, values [][]byte, attributes map[store.Ref]store.Attributes, unchanged map[store.Ref]bool) ([]store.Ref, error) {
	// One read per batch of names: Values refuses two entries of one name,
	// which mk run could not tell apart.
	var batches [][]int
	for i, ref := range refs {
		a, exists := attributes[ref]
		if !exists || store.ValueKindOf(ref.Name, a.Kind) == store.ValueSSH {
			continue
		}
		b := slices.IndexFunc(batches, func(batch []int) bool {
			return !slices.ContainsFunc(batch, func(j int) bool { return refs[j].Name == ref.Name })
		})
		if b < 0 {
			b, batches = len(batches), append(batches, nil)
		}
		batches[b] = append(batches[b], i)
	}
	for _, batch := range batches {
		selections := make([]store.Ref, len(batch))
		for k, i := range batch {
			selections[k] = refs[i]
		}
		entries, err := env.store.Values(activity.WithVia(cmd.Context(), "env"), selections)
		if err != nil {
			var e *store.Error
			if errors.As(err, &e) && e.Argument > 0 {
				err = atArgument(err, batch[e.Argument-1]+1)
			}
			return nil, err
		}
		for k, i := range batch {
			if bytes.Equal(entries[k].Value, values[i]) {
				unchanged[refs[i]] = true
			}
		}
	}
	var refsDiffering []store.Ref
	for _, ref := range refs {
		if _, exists := attributes[ref]; exists && !unchanged[ref] {
			refsDiffering = append(refsDiffering, ref)
		}
	}
	return refsDiffering, nil
}
