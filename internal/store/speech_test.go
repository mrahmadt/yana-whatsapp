package store

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func note(t *testing.T, s *Store, m Message, history bool) {
	t.Helper()
	m.Attachment = "audio"
	m.Text = ""
	if err := s.PutAttachment(m, Download{Kind: "audio", Length: 5, Key: []byte{1}, Hash: []byte{2}, EncryptedHash: []byte{3}, DurationMS: 3000, History: history}, connected); err != nil {
		t.Fatal(err)
	}
}

func TestSpeechLifetime(t *testing.T) {
	s := open(t, ":memory:", connected)
	note(t, s, message("old", 5), false)
	head, _ := s.Head()
	p := Policy{Mode: "selected", Rooms: []string{"group"}, Since: connected.Add(time.Second).UnixMilli(), After: head}
	note(t, s, message("history", 4), true)
	note(t, s, message("late", 0), false)
	other := message("other", 2)
	other.Chat = "other"
	note(t, s, other, false)
	exp := message("exp", 2)
	exp.Expires = connected.Add(time.Minute)
	note(t, s, exp, false)
	m := message("live", 2)
	note(t, s, m, false)
	before, _ := s.Head()
	batch, err := s.Pending(p, "")
	if err != nil || len(batch.Jobs) != 1 || batch.Jobs[0].DurationMS != 3000 {
		t.Fatal(batch, err)
	}
	j := batch.Jobs[0]
	ref := Ref{ID: j.ID, Revision: j.Revision}
	if _, _, err := s.Source(Policy{Mode: "manual", SourceID: j.SourceID, Revision: "wrong"}, ref); err == nil {
		t.Fatal("wrong revision")
	}
	for range 2 {
		if err := s.Finish(p, ref, "completed", "pear"); err != nil {
			t.Fatal(err)
		}
	}
	if s.Finish(p, ref, "completed", "apple") == nil || s.Finish(p, ref, "invalid", "") == nil {
		t.Fatal("conflict")
	}
	s, err = Reopen(s.db, "alice")
	if err != nil {
		t.Fatal(err)
	}
	search(t, s, "pear", connected, "live")
	rows, err := s.Page("group", "", "", 0, 20, connected)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range rows {
		if r.ID == "live" && r.Transcript == "pear" {
			found = true
		}
	}
	if !found {
		t.Fatal(rows)
	}
	if after, _ := s.Head(); before != after {
		t.Fatal("duplicate event")
	}
	events, err := s.After(0, connected, connected, "", 25)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events.Items {
		if e.Transcript != "" || e.Text != "" {
			t.Fatal("event leaked text")
		}
	}
	if _, _, err := s.Source(p, ref); err == nil {
		t.Fatal("completed audio")
	}
	m.Edited = connected.Add(time.Minute)
	if ok, err := s.Edit(m); !ok || err != nil {
		t.Fatal(err)
	}
	search(t, s, "pear", connected)
	if !errors.Is(s.Finish(p, ref, "completed", "pear"), ErrWithdrawn) {
		t.Fatal("edited")
	}
}

func TestSpeechPagesAndWithdrawal(t *testing.T) {
	s := open(t, ":memory:", connected)
	for i := range 26 {
		note(t, s, message(fmt.Sprint(i), 1), false)
	}
	choices, err := s.Choices("notes", "")
	if err != nil || len(choices.Items) != 25 || choices.Cursor == "" {
		t.Fatal(choices, err)
	}
	tail, err := s.Choices("notes", choices.Cursor)
	if err != nil || len(tail.Items) != 1 {
		t.Fatal(tail, err)
	}
	b, err := s.Pending(Policy{Mode: "all", Since: connected.UnixMilli()}, "")
	if err != nil || !b.HasMore || len(b.Jobs) != 25 {
		t.Fatal(b, err)
	}
	j := b.Jobs[0]
	p := Policy{Mode: "manual", SourceID: j.SourceID, Revision: j.Revision}
	r := Ref{ID: j.ID, Revision: j.Revision}
	chat, id, err := s.Source(p, r)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Revoke(chat, id, "bob"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Source(p, r); !errors.Is(err, ErrWithdrawn) || !errors.Is(s.Finish(p, r, "completed", "pear"), ErrWithdrawn) {
		t.Fatal("withdrawn")
	}
}

func TestTranscriptFollowsSourceExpiry(t *testing.T) {
	s := open(t, ":memory:", connected)
	m := message("note", 1)
	note(t, s, m, false)
	p := Policy{Mode: "all", Since: connected.UnixMilli()}
	b, err := s.Pending(p, "")
	if err != nil || len(b.Jobs) != 1 {
		t.Fatal(b, err)
	}
	j := b.Jobs[0]
	if err = s.Finish(p, j.Ref, "completed", "mango"); err != nil {
		t.Fatal(err)
	}
	m.Expires = connected.Add(time.Minute)
	note(t, s, m, false)
	search(t, s, "mango", connected, "note")
	search(t, s, "mango", m.Expires)
	if err = s.Purge(m.Expires); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = s.db.QueryRow("SELECT count(*) FROM voice_notes").Scan(&count); err != nil || count != 0 {
		t.Fatal("orphan transcript", err)
	}
}

func TestManualSpeechOnlySelectedNote(t *testing.T) {
	s := open(t, ":memory:", connected)
	note(t, s, message("first", 1), true)
	note(t, s, message("second", 2), true)
	rooms, err := s.Choices("rooms", "")
	if err != nil || len(rooms.Items) != 1 || rooms.Items[0].ID != "group" || rooms.Items[0].Revision != "" {
		t.Fatal(rooms, err)
	}
	page, err := s.Choices("notes", "")
	if err != nil || len(page.Items) != 2 {
		t.Fatal(page, err)
	}
	selected := page.Items[0]
	p := Policy{Mode: "manual", SourceID: selected.ID, Revision: selected.Revision}
	b, err := s.Pending(p, "")
	if err != nil || len(b.Jobs) != 1 || b.Jobs[0].SourceID != selected.ID {
		t.Fatal(b, err)
	}
	j := b.Jobs[0]
	other := Policy{Mode: "manual", SourceID: page.Items[1].ID, Revision: page.Items[1].Revision}
	if _, _, err = s.Source(other, j.Ref); err == nil || s.Finish(other, j.Ref, "completed", "wrong") == nil {
		t.Fatal("manual scope bypass")
	}
	for range 2 {
		if err = s.Finish(p, j.Ref, "unavailable", ""); err != nil {
			t.Fatal(err)
		}
	}
	if s.Finish(p, j.Ref, "completed", "wrong") == nil {
		t.Fatal("changed terminal status")
	}
	if b, err = s.Pending(p, ""); err != nil || len(b.Jobs) != 0 {
		t.Fatal(b, err)
	}
}

func TestPendingCursorSkipsBlockedJobs(t *testing.T) {
	s := open(t, ":memory:", connected)
	p := Policy{Mode: "selected", Rooms: []string{"group"}, Since: connected.UnixMilli()}
	for i := range 51 {
		note(t, s, message(fmt.Sprint(i), 1), false)
	}
	page := func(cursor string, n int, more bool) Jobs {
		t.Helper()
		b, err := s.Pending(p, cursor)
		if err != nil || len(b.Jobs) != n || b.HasMore != more {
			t.Fatal(len(b.Jobs), b.HasMore, err)
		}
		return b
	}
	first := page("", 25, true)
	anchor := first.Jobs[24]
	second := page(anchor.ID, 25, true)
	last := page(second.Jobs[24].ID, 1, false)
	if second.Jobs[0].ID == first.Jobs[0].ID || last.Jobs[0].ID == second.Jobs[24].ID {
		t.Fatal("did not advance")
	}
	if err := s.Finish(p, anchor.Ref, "unavailable", ""); err != nil {
		t.Fatal(err)
	}
	if page(anchor.ID, 25, true).Jobs[0].ID != second.Jobs[0].ID {
		t.Fatal("finished cursor lost")
	}
	if err := s.Revoke("group", "24", "bob"); err != nil {
		t.Fatal(err)
	}
	if page(anchor.ID, 25, true).Jobs[0].ID != first.Jobs[0].ID {
		t.Fatal("lost cursor did not restart")
	}
}
