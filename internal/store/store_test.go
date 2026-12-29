package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

var connected = time.Unix(1800000000, 600000000).UTC()

func database(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func open(t *testing.T, path string, at time.Time) *Store {
	t.Helper()
	s, err := Bind(database(t, path), "alice", at)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func message(id string, seconds int) Message {
	return Message{Chat: "group", ID: id, Sender: "bob", Text: "coffee موعد", Sent: connected.Add(time.Duration(seconds) * time.Second)}
}

func TestEmptyPageIsAList(t *testing.T) {
	s := open(t, ":memory:", connected)
	rows, err := s.Page("", "", "", 0, 20, connected)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(rows)
	if err != nil || string(raw) != "[]" {
		t.Fatalf("empty message page: %s, %v", raw, err)
	}
}

func TestEventsSkipDisappearingMessagesBeforeExpiry(t *testing.T) {
	s := open(t, ":memory:", connected)
	now := connected.Add(time.Minute)
	temporary := message("temporary", 2)
	temporary.Expires = now.Add(time.Hour)
	put(t, s, temporary, now)
	search(t, s, "coffee", now, "temporary")
	for _, chat := range []string{"", "group"} {
		batch, err := s.After(0, connected, now, chat, 1)
		if err != nil || len(batch.Items) != 0 || batch.More || batch.End == 0 {
			t.Fatalf("expected an empty checkpoint for %q: %+v, %v", chat, batch, err)
		}
	}
	put(t, s, message("permanent", 3), now)
	batch, err := s.After(0, connected, now, "", 1)
	if err != nil || len(batch.Items) != 1 || batch.Items[0].ID != "permanent" || batch.More {
		t.Fatalf("unexpected replay: %+v, %v", batch, err)
	}
	search(t, s, "coffee", temporary.Expires, "permanent")
}

func TestReplayInCollectionOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.db")
	s := open(t, path, connected)
	start := connected.Add(10 * time.Second)
	now := start.Add(time.Minute)
	put(t, s, message("before", 1), start)
	first, err := s.After(0, start, start, "", 2)
	if err != nil || len(first.Items) != 0 || first.End == 0 {
		t.Fatal(first, err)
	}
	own := message("mine", 12)
	own.Own = true
	expired := message("expired", 11)
	expired.Expires = start.Add(4 * time.Second)
	for _, m := range []Message{message("past", 3), own, expired, message("first", 20), message("first", 20), message("other", 21)} {
		if m.ID == "other" {
			m.Chat = "other"
		}
		put(t, s, m, start.Add(2*time.Second))
	}
	s.db.Close()
	s = open(t, path, now)
	put(t, s, message("offline", 13), now)
	p, err := s.After(first.End, start, now, "group", 1)
	if err != nil || len(p.Items) != 1 || !p.More || p.Items[0].ID != "first" {
		t.Fatal(p, err)
	}
	q, err := s.After(p.End, start, now, "group", 1)
	if err != nil || len(q.Items) != 1 || q.More || q.Items[0].ID != "offline" {
		t.Fatal(q, err)
	}
	last, err := s.After(q.End, start, now, "group", 1)
	if err != nil || len(last.Items) != 0 || last.End != q.End {
		t.Fatal(last, err)
	}
}

func put(t *testing.T, s *Store, m Message, now time.Time) {
	t.Helper()
	if err := s.Put(m, now); err != nil {
		t.Fatal(err)
	}
}

func search(t *testing.T, s *Store, q string, now time.Time, want ...string) {
	t.Helper()
	rows, err := s.Search(q, now, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(want) {
		t.Fatalf("search %q: got %d results; want %d", q, len(rows), len(want))
	}
	for i, id := range want {
		if rows[i].ID != id {
			t.Fatalf("result %d: got %s, want %s", i, rows[i].ID, id)
		}
	}
}

func TestBoundarySurvivesReopenAndLateDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.db")
	s := open(t, path, connected)
	now := connected.Add(time.Hour)
	for _, m := range []Message{message("old", -1), message("before-routine", 1), message("after-routine", 3)} {
		put(t, s, m, now)
	}
	ambiguous := message("same-second", 0)
	ambiguous.Sent = ambiguous.Sent.Truncate(time.Second)
	put(t, s, ambiguous, now)
	search(t, s, "coffee", now, "after-routine", "before-routine")
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(t, path, now)
	put(t, s, message("after-routine", 3), now)
	put(t, s, message("offline", 4), now)
	put(t, s, message("old-again", -4), now)
	search(t, s, "موعد", now, "offline", "after-routine", "before-routine")
	items, err := s.Incoming(connected.Add(2*time.Second), now, 20)
	if err != nil || len(items) != 2 || items[0].ID != "after-routine" || items[1].ID != "offline" {
		t.Fatalf("incoming: %v %v", items, err)
	}
	var count int
	if err := s.db.QueryRow("SELECT count(*) FROM messages").Scan(&count); err != nil || count != 3 {
		t.Fatalf("stored %d: %v", count, err)
	}
}

func TestIdentityAndConversationIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.db")
	s := open(t, path, connected)
	now := connected.Add(time.Hour)
	m := message("same", 1)
	put(t, s, m, now)
	m.Chat = "second"
	m.Text = "other chat"
	put(t, s, m, now)
	search(t, s, "coffee", now, "same")
	search(t, s, "other", now, "same")
	if _, err := Bind(database(t, path), "bob", now); !errors.Is(err, ErrIdentity) {
		t.Fatalf("identity change: %v", err)
	}
	other, err := Bind(database(t, filepath.Join(t.TempDir(), "second.db")), "bob", now)
	if err != nil {
		t.Fatal(err)
	}
	search(t, other, "coffee", now)
}

func TestEditCannotIntroduceUncollectedText(t *testing.T) {
	s := open(t, ":memory:", connected)
	now := connected.Add(time.Minute)
	edit := message("unknown", 60)
	edit.Edited = now
	if changed, err := s.Edit(edit); err != nil || changed {
		t.Fatalf("unknown edit: %v %v", changed, err)
	}
	search(t, s, "coffee", now)
}

func TestDuplicateCanOnlyShortenExpiry(t *testing.T) {
	s := open(t, ":memory:", connected)
	now := connected.Add(time.Minute)
	m := message("temporary", 1)
	put(t, s, m, now)
	m.Expires = now.Add(time.Second)
	put(t, s, m, now)
	m.Expires = now.Add(time.Hour)
	put(t, s, m, now)
	search(t, s, "coffee", now, "temporary")
	search(t, s, "coffee", now.Add(time.Second))
}

func TestOutgoingEditsRevocationAndExpiry(t *testing.T) {
	s := open(t, ":memory:", connected)
	now := connected.Add(time.Minute)
	mine := message("mine", 1)
	mine.Own = true
	put(t, s, mine, now)
	original := message("edited", 2)
	put(t, s, original, now)
	edit := original
	edit.Sent = time.Time{}
	edit.Edited = now
	edit.Text = "later"
	if changed, err := s.Edit(edit); err != nil || !changed {
		t.Fatalf("edit: %v %v", changed, err)
	}
	edit.Edited = now.Add(-time.Second)
	edit.Text = "stale"
	if changed, err := s.Edit(edit); err != nil || changed {
		t.Fatalf("stale edit: %v %v", changed, err)
	}
	put(t, s, original, now)
	search(t, s, "stale", now)
	search(t, s, "coffee", now, "mine")
	search(t, s, "later", now, "edited")
	incoming, err := s.Incoming(connected, now, 20)
	if err != nil || len(incoming) != 1 || incoming[0].Text != "later" {
		t.Fatalf("incoming: %v %v", incoming, err)
	}
	if err := s.Revoke("group", "edited", "eve"); err != nil {
		t.Fatal(err)
	}
	search(t, s, "later", now, "edited")
	if err := s.Revoke("group", "edited", "bob"); err != nil {
		t.Fatal(err)
	}
	put(t, s, original, now)
	search(t, s, "later", now)
	if err := s.Revoke("group", "offline", "bob"); err != nil {
		t.Fatal(err)
	}
	put(t, s, message("offline", 3), now)
	disappearing := message("temporary", 4)
	disappearing.Expires = now.Add(time.Second)
	put(t, s, disappearing, now)
	search(t, s, "coffee", now, "temporary", "mine")
	later := now.Add(time.Hour)
	search(t, s, "coffee", later, "mine")
	if err := s.Purge(later); err != nil {
		t.Fatal(err)
	}
	put(t, s, disappearing, later)
	search(t, s, "coffee", later, "mine")
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM message_index").Scan(&n); err != nil || n != 1 {
		t.Fatalf("index size %d: %v", n, err)
	}
}
