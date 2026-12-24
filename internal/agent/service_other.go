//go:build !darwin || !arm64

package agent

import (
	"context"
	"errors"

	"github.com/Entwining/maskey/internal/activity"
	"github.com/Entwining/maskey/internal/owner"
	"github.com/Entwining/maskey/internal/store"
)

func Serve(context.Context, Stores, activity.Recorder, func(context.Context) error, store.Approve, owner.Confirm) error {
	return errors.New("the Maskey service requires macOS on Apple Silicon")
}

func Install(context.Context, string) error {
	return errors.New("the Maskey service requires macOS on Apple Silicon")
}

func ServiceItems(context.Context, string) []ServiceItem { return nil }

func RemoveService(context.Context, string) []ServiceItem { return nil }
