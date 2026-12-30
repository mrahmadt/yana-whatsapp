package session

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/types/events"
)

func linked(t *testing.T, m *Manager) *Account {
	t.Helper()
	a := simulated(t, m, "one", "123")
	if err := m.Activate("one"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := a.messages.Put(store.Message{Chat: "chat", ID: "private", Sender: "123", Sent: now, Text: "marker"}, now); err != nil {
		t.Fatal(err)
	}
	return a
}

func saveLogin(t *testing.T, a *Account) {
	t.Helper()
	a.device.client.Store.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{1}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := a.device.client.Store.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func exists(path ...string) bool {
	_, err := os.Stat(filepath.Join(path...))
	return !os.IsNotExist(err)
}

// The simulated device has no saved keys, so a reopened one is unlinked.
func TestRemovalDeletesMessagesBeforeUnlinkAndEverythingAfter(t *testing.T) {
	root := t.TempDir()
	m := NewManager(root)
	defer m.Close()
	a := linked(t, m)
	a.observe(&events.Disconnected{})
	if err := m.Disconnect(t.Context(), "one"); !errors.Is(err, ErrOffline) {
		t.Fatal("claimed unlink while offline", err)
	}
	if exists(root, "one", "messages.db") || !exists(root, "one", "device.db") {
		t.Fatal("must delete messages and keep the keys for the unlink")
	}
	if err := m.Purge(time.Now()); err != nil {
		t.Fatal("expiry fails on a removed account", err)
	}
	for range 2 { // the caller repeats a removal whose answer was lost
		if err := m.Disconnect(t.Context(), "one"); err != nil {
			t.Fatal(err)
		}
		if exists(root, "one") {
			t.Fatal("removed account left data")
		}
	}
}

func TestRestrictedAccountCanBeRemoved(t *testing.T) {
	for _, restart := range []bool{false, true} {
		root := t.TempDir()
		m := NewManager(root)
		linked(t, m).observe(&events.TemporaryBan{Expire: time.Hour})
		if restart {
			m.Close()
			m = NewManager(root)
		}
		if err := m.Disconnect(t.Context(), "one"); err != nil {
			t.Fatal(restart, err)
		}
		if exists(root, "one") {
			t.Fatal(restart, "restricted account left data")
		}
		m.Close()
	}
}

func TestAbandonedRestrictedPairingLeavesNoData(t *testing.T) {
	root := t.TempDir()
	m := NewManager(root)
	defer m.Close()
	simulated(t, m, "one", "123").observe(&events.TemporaryBan{})
	m.Abort("one")
	if exists(root, "one") {
		t.Fatal("unreachable account data retained")
	}
}

func TestOwnerReconnectsOnlyAfterRestrictionEnds(t *testing.T) {
	root := t.TempDir()
	m := NewManager(root)
	defer func() { m.Close() }()
	dials := 0
	var event any = &events.Connected{}
	dial := func(a *Account) error {
		dials++
		a.observe(event)
		return nil
	}
	m.dial = dial
	a := linked(t, m)
	saveLogin(t, a)
	a.observe(&events.TemporaryBan{Expire: time.Hour})
	if m.ConnectionState("one") != "unknown" {
		t.Fatal("offered a reconnect during the restriction")
	}
	if err := m.Pair(t.Context(), "one", nil); !errors.Is(err, ErrRestricted) || dials != 0 {
		t.Fatal("connected during the restriction", err)
	}
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	if err := os.WriteFile(filepath.Join(root, "one", "restricted"), []byte(past), 0600); err != nil {
		t.Fatal(err)
	}
	m.Close()
	m = NewManager(root)
	m.dial = dial
	// A restart alone must not reconnect.
	if err := m.Restore(t.Context(), "one"); !errors.Is(err, ErrRestricted) || dials != 0 {
		t.Fatal("reconnected without the owner", err)
	}
	if m.ConnectionState("one") != "reconnect" {
		t.Fatal(m.ConnectionState("one"))
	}
	event = &events.TemporaryBan{Expire: time.Hour}
	if err := m.Pair(t.Context(), "one", nil); err == nil || m.Lookup("one") != nil {
		t.Fatal("ignored a renewed restriction")
	}
	if m.ConnectionState("one") != "unknown" {
		t.Fatal("lost the renewed restriction")
	}
	if err := os.WriteFile(filepath.Join(root, "one", "restricted"), []byte(past), 0600); err != nil {
		t.Fatal(err)
	}
	event = &events.Connected{}
	if err := m.Pair(t.Context(), "one", nil); err != nil {
		t.Fatal(err)
	}
	b := m.Lookup("one")
	if b == nil || m.ConnectionState("one") != "connected" || exists(root, "one", "restricted") {
		t.Fatal("not recovered")
	}
	if got, err := b.Messages(t.Context(), "", "marker", "", 0, 10); err != nil || len(got) != 1 {
		t.Fatal("lost collected messages", got, err)
	}
}

func TestReconnectShowsQRAfterWhatsAppDroppedTheDevice(t *testing.T) {
	m := NewManager(t.TempDir())
	defer m.Close()
	a := linked(t, m)
	saveLogin(t, a)
	a.observe(&events.TemporaryBan{})
	m.dial = func(a *Account) error {
		a.observe(&events.LoggedOut{})
		return nil
	}
	if err := m.Pair(t.Context(), "one", nil); err == nil {
		t.Fatal("claimed a dropped device is connected")
	}
	next, err := m.open(t.Context(), "one", false)
	if err != nil {
		t.Fatal(err)
	}
	if next.device.Linked() {
		t.Fatal("the next reconnect would not show a QR code")
	}
}
