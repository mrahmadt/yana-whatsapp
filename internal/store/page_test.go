package store

import (
	"testing"
	"time"
)

func TestConversationPages(t *testing.T) {
	s := open(t, ":memory:", connected)
	now := connected.Add(time.Hour)
	for i, id := range []string{"a", "b", "c", "d", "e"} {
		m := message(id, 1)
		if i == 1 {
			m.Text = "tea"
		}
		if i == 3 {
			m.Chat = "different"
		}
		put(t, s, m, now)
	}
	for _, tc := range []struct {
		chat, q, around string
		offset, limit   int
		want            string
	}{
		{"group", "", "", 1, 2, "cb"},
		{"group", "coffee", "", 1, 2, "ca"},
		{"", "tea", "", 0, 10, "b"},
		{"group", "", "c", 0, 3, "ecb"},
		{"group", "", "d", 0, 3, ""},
	} {
		got, err := s.Page(tc.chat, tc.q, tc.around, tc.offset, tc.limit, now)
		if err != nil {
			t.Fatal(err)
		}
		ids := ""
		for _, m := range got {
			ids += m.ID
		}
		if ids != tc.want {
			t.Fatalf("%+v: got %q", tc, ids)
		}
	}
	if m, err := s.Find("group", "b", now); err != nil || m.Text != "tea" {
		t.Fatal(m, err)
	}
	if _, err := s.Find("different", "b", now); err == nil {
		t.Fatal("wrong chat")
	}
}
