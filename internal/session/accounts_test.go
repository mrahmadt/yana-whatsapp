package session

import (
	"database/sql"
	"errors"
	"github.com/mrahmadt/yana-whatsapp/internal/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func simulated(t *testing.T, m *Manager, id, phone string) *Account {
	t.Helper()
	a, err := m.open(t.Context(), id, false)
	if err != nil {
		t.Fatal(err)
	}
	a.device.client.Store.ID = &types.JID{User: phone, Server: types.DefaultUserServer, Device: 4}
	a.observe(&events.Connected{})
	return a
}

func TestMonitorConnectionState(t *testing.T) {
	m := NewManager(t.TempDir())
	defer m.Close()
	a := simulated(t, m, "first", "123")
	simulated(t, m, "second", "456")
	for _, id := range []string{"first", "second"} {
		if err := m.Activate(id); err != nil {
			t.Fatal(err)
		}
	}
	a.observe(&events.Disconnected{})
	if m.ConnectionState("first") != "disconnected" || m.ConnectionState("second") != "connected" {
		t.Fatal("temporary offline state")
	}
	a.observe(&events.LoggedOut{})
	if m.ConnectionState("first") != "reconnect" || m.Lookup("first") != nil || m.ConnectionState("second") != "connected" {
		t.Fatal("sign-in state")
	}
}

func TestAccountsStayPrivateUntilGranted(t *testing.T) {
	root := t.TempDir()
	m := NewManager(root)
	defer m.Close()
	if _, err := m.open(t.Context(), "../other", false); err == nil {
		t.Fatal("path traversal")
	}
	a := simulated(t, m, "first", "123")
	b := simulated(t, m, "second", "456")
	if m.Lookup("first") != nil {
		t.Fatal("provisional access")
	}
	if err := m.Activate("first"); err != nil {
		t.Fatal(err)
	}
	if m.Lookup("first") != a || m.Lookup("second") != nil {
		t.Fatal("wrong grant")
	}
	now := time.Now()
	if err := a.messages.Put(store.Message{Chat: "chat", ID: "one", Sender: "alice", Sent: now, Text: "marker"}, now); err != nil {
		t.Fatal(err)
	}
	if got, err := a.Messages(t.Context(), "", "marker", "", 0, 10); err != nil || len(got) != 1 {
		t.Fatalf("%v %v", got, err)
	}
	if err := m.Activate("second"); err != nil {
		t.Fatal(err)
	}
	if got, err := b.Messages(t.Context(), "", "marker", "", 0, 10); err != nil || len(got) != 0 {
		t.Fatal("cross-account data")
	}
	m.Abort("first")
	if m.Lookup("first") != a {
		t.Fatal("aborted active grant")
	}
	a.observe(&events.Disconnected{})
	if a.Status()["connected"] != false {
		t.Fatal("offline")
	}
	a.observe(&events.TemporaryBan{})
	if m.Lookup("first") != nil {
		t.Fatal("restriction ignored")
	}
	m.Close()
	if _, err := NewManager(root).open(t.Context(), "first", true); !errors.Is(err, ErrRestricted) {
		t.Fatalf("restriction lost %v", err)
	}
}

func TestAbandonedPairing(t *testing.T) {
	root := t.TempDir()
	m := NewManager(root)
	defer m.Close()
	a := simulated(t, m, "pending", "123")
	a.device.client.Store.ID = nil
	m.Abort("pending")
	if _, err := os.Stat(filepath.Join(root, "pending")); !os.IsNotExist(err) {
		t.Fatal("provisional data retained")
	}
	if m.Activate("pending") == nil {
		t.Fatal("activated cancelled pairing")
	}
}

func TestExactRecipient(t *testing.T) {
	for _, s := range []string{"", "Alex", "123", "123:2@s.whatsapp.net", "123@broadcast", "a@g.us", "12\n3@s.whatsapp.net"} {
		if _, err := recipient(s); err == nil {
			t.Fatalf("accepted %q", s)
		}
	}
	for _, s := range []string{"123@s.whatsapp.net", "123-456@g.us", "123@lid"} {
		if _, err := recipient(s); err != nil {
			t.Fatal(s, err)
		}
	}
}

func TestDisconnectRetryAfterRestart(t *testing.T) {
	root := t.TempDir()
	m := NewManager(root)
	a := simulated(t, m, "saved", "123")
	if err := m.Activate("saved"); err != nil {
		t.Fatal(err)
	}
	a.device.client.Store.ID = nil // upstream already unlinked before the retry
	m.Close()
	m = NewManager(root)
	defer m.Close()
	if err := m.Disconnect(t.Context(), "saved"); err != nil {
		t.Fatal(err)
	}
	if m.Lookup("saved") != nil {
		t.Fatal("restored access during revocation")
	}
}

func TestNoWriteOnMissingOrChangedReply(t *testing.T) {
	m := NewManager(t.TempDir())
	defer m.Close()
	a := simulated(t, m, "first", "123")
	if err := m.Activate("first"); err != nil {
		t.Fatal(err)
	}
	chat := "456@s.whatsapp.net"
	if _, _, err := a.Preview(t.Context(), chat, "missing", false); err == nil {
		t.Fatal("missing original")
	}
	now := time.Now()
	if err := a.messages.Put(store.Message{Chat: chat, ID: "reply", Sender: chat, Text: "updated", Sent: now}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Send(t.Context(), chat, "answer", "reply", "old"); !errors.Is(err, ErrChanged) {
		t.Fatal(err)
	}
}

func TestFailedDisconnectStopsCollectionImmediately(t *testing.T) {
	m := NewManager(t.TempDir())
	defer m.Close()
	a := simulated(t, m, "one", "123")
	if err := m.Activate("one"); err != nil {
		t.Fatal(err)
	}
	a.observe(&events.Disconnected{})
	if !errors.Is(m.Disconnect(t.Context(), "one"), ErrOffline) {
		t.Fatal("claimed unlink while offline")
	}
	a.observe(&events.Connected{})
	if m.Lookup("one") != nil || a.device.lifetime.Err() == nil {
		t.Fatal("collection resumed after revocation")
	}
}

func TestOutdatedClientCanRecoverAfterUpdate(t *testing.T) {
	root := t.TempDir()
	m := NewManager(root)
	a := simulated(t, m, "one", "123")
	a.observe(&events.ClientOutdated{})
	m.Close()
	if _, err := os.Stat(filepath.Join(root, "one", "restricted")); !os.IsNotExist(err) {
		t.Fatal("outdated client blocked future version")
	}
}

func TestFailedReconnectCanRetryBeforeQR(t *testing.T) {
	m := NewManager(t.TempDir())
	defer m.Close()
	a := simulated(t, m, "one", "123")
	a.observe(&events.LoggedOut{})
	if err := m.Pair(t.Context(), "one", nil); err == nil {
		t.Fatal("missing display accepted")
	}
	if m.slots["one"] != nil {
		t.Fatal("failed pairing held the slot")
	}
}

func TestExpiryWhileDetached(t *testing.T) {
	root := t.TempDir()
	m := NewManager(root)
	a := simulated(t, m, "one", "123")
	now := time.Now()
	if err := a.messages.Put(store.Message{Chat: "chat", ID: "private", Sender: "123", Sent: now, Text: "expiring", Expires: now.Add(time.Minute)}, now); err != nil {
		t.Fatal(err)
	}
	m.Close()
	NewManager(root).Purge(now.Add(time.Hour))
	db, err := sql.Open("sqlite3", filepath.Join(root, "one", "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow("SELECT count(*) FROM message_index").Scan(&count); err != nil || count != 0 {
		t.Fatalf("remaining: %d %v", count, err)
	}
}

func TestConfirmedLogoutSurvivesRestrictionAndRestart(t *testing.T) {
	root := t.TempDir()
	m := NewManager(root)
	a := simulated(t, m, "one", "123")
	if err := m.Activate("one"); err != nil {
		t.Fatal(err)
	}
	a.observe(&events.LoggedOut{Reason: events.ConnectFailureMainDeviceGone})
	m.Close()
	retry := NewManager(root)
	defer retry.Close()
	if err := retry.Restore(t.Context(), "one"); !errors.Is(err, ErrRestricted) {
		t.Fatal(err)
	}
	if err := retry.Disconnect(t.Context(), "one"); err != nil {
		t.Fatal(err)
	}
}
