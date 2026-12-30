package session

import (
	"context"
	"errors"
	"fmt"
	"time"

	wa "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
)

const addressBookRetry = 5 * time.Minute

// WhatsMeow syncs the address book only when WhatsApp shares its keys, and
// drops the attempt when that fails. Ask after each connection: a finished
// sync is not repeated.
func (a *Account) syncAddressBook(fetch func(context.Context) error) {
	a.mu.Lock()
	if a.syncing {
		a.mu.Unlock()
		return
	}
	a.syncing = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.syncing = false
		a.mu.Unlock()
	}()
	ctx := a.device.lifetime
	for attempt := range 2 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(addressBookRetry):
			}
		}
		err := fetch(ctx)
		if ctx.Err() != nil {
			return
		}
		a.mu.Lock()
		if err == nil {
			a.addressBook, a.addressBookProblem = "synced", ""
		} else if a.addressBook != "synced" {
			a.addressBook, a.addressBookProblem = "failed", syncProblem(err)
		}
		a.mu.Unlock()
		if err == nil {
			return
		}
	}
}

func (a *Account) fetchAddressBook(ctx context.Context) error {
	c := a.device.client
	if !c.IsLoggedIn() {
		return wa.ErrNotConnected
	}
	return c.FetchAppState(ctx, appstate.WAPatchCriticalUnblockLow, false, true)
}

// syncProblem names the kind of failure. Never show the error itself: it can
// hold data of the account.
func syncProblem(err error) string {
	is := func(targets ...error) bool {
		for _, target := range targets {
			if errors.Is(err, target) {
				return true
			}
		}
		return false
	}
	var refused *wa.IQError
	switch {
	case is(appstate.ErrKeyNotFound):
		return "keys_missing"
	case is(wa.ErrAppStateRateLimited, wa.ErrIQRateOverLimit):
		return "rate_limited"
	case is(wa.ErrNotConnected, wa.ErrIQDisconnected, wa.ErrIQTimedOut):
		return "connection"
	case is(appstate.ErrMissingPreviousSetValueOperation, appstate.ErrMismatchingLTHash, appstate.ErrMismatchingPatchMAC,
		appstate.ErrMismatchingContentMAC, appstate.ErrMismatchingIndexMAC):
		return "verification_failed"
	case errors.As(err, &refused):
		return fmt.Sprintf("refused_%d", refused.Code)
	}
	return "other"
}
