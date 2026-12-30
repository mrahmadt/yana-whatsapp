package session

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	wa "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types/events"
)

func TestAddressBookSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		a := &Account{device: &Device{lifetime: ctx}, addressBook: "pending"}
		keys := fmt.Errorf("private: %w", appstate.ErrKeyNotFound)
		var calls atomic.Int32
		var results []error
		fetch := func(context.Context) error { return results[calls.Add(1)-1] }
		expect := func(state, problem string, count int32) {
			t.Helper()
			synctest.Wait()
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.addressBook != state || a.addressBookProblem != problem || calls.Load() != count {
				t.Fatal(a.addressBook, a.addressBookProblem, calls.Load())
			}
		}
		expect("pending", "", 0)
		results = []error{keys, nil}
		go a.syncAddressBook(fetch)
		expect("failed", "keys_missing", 1)
		go a.syncAddressBook(fetch) // a reconnect during the wait
		expect("failed", "keys_missing", 1)
		time.Sleep(addressBookRetry)
		expect("synced", "", 2)

		calls.Store(0)
		a.addressBook, results = "pending", []error{keys, wa.ErrNotConnected}
		go a.syncAddressBook(fetch)
		time.Sleep(time.Hour)
		expect("failed", "connection", 2)
		a.observe(&events.AppStateSyncComplete{Name: appstate.WAPatchCriticalUnblockLow})
		expect("synced", "", 2)

		calls.Store(0)
		a.addressBook, results = "pending", []error{keys}
		go a.syncAddressBook(fetch)
		synctest.Wait()
		stop()
		time.Sleep(time.Hour)
		expect("failed", "keys_missing", 1)
	})
}

func TestSyncProblemHidesDetails(t *testing.T) {
	for want, err := range map[string]error{
		"rate_limited": wa.ErrIQRateOverLimit, "refused_403": wa.ErrIQForbidden,
		"verification_failed": appstate.ErrMismatchingLTHash, "other": errors.New("Sara +966500000102"),
	} {
		if got := syncProblem(fmt.Errorf("private: %w", err)); got != want {
			t.Error(got, want)
		}
	}
}
