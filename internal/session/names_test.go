package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

var (
	sara      = types.NewJID("966500000102", types.DefaultUserServer)
	saraLID   = types.NewJID("777", types.HiddenUserServer)
	nora      = types.NewJID("966500000103", types.DefaultUserServer)
	stranger  = types.NewJID("888", types.HiddenUserServer)
	nameless  = types.NewJID("966500000104", types.DefaultUserServer)
	family    = types.NewJID("120363", types.GroupServer)
	leftGroup = types.NewJID("120364", types.GroupServer)
)

// directory is a linked account with invented people and one joined group.
func directory(t *testing.T) (a *Account, asked *int) {
	t.Helper()
	m := NewManager(t.TempDir())
	t.Cleanup(m.Close)
	a = linked(t, m)
	saveLogin(t, a)
	s := a.device.client.Store
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.LIDs.PutLIDMapping(t.Context(), saraLID, sara))
	must(s.Contacts.PutContactName(t.Context(), saraLID, "Sara", "Sara Saleh"))
	_, _, err := s.Contacts.PutPushName(t.Context(), sara, "Queen")
	must(err)
	_, _, err = s.Contacts.PutPushName(t.Context(), nora, "\u200fNora\u202e")
	must(err)
	_, _, err = s.Contacts.PutPushName(t.Context(), stranger, "Sara  Saleh")
	must(err)
	asked = new(int)
	a.listGroups = func(context.Context) ([]*types.GroupInfo, error) {
		*asked++
		return []*types.GroupInfo{{JID: family, GroupName: types.GroupName{Name: "Family"}}}, nil
	}
	return a, asked
}

func TestOneNameEverywhere(t *testing.T) {
	a, _ := directory(t)
	for jid, want := range map[types.JID]string{
		sara: "Sara Saleh (+966500000102)", saraLID: "Sara Saleh (+966500000102)", nora: "~Nora (+966500000103)", stranger: "~Sara Saleh", nameless: "+966500000104", family: "Family",
	} {
		if got, _, err := a.Preview(t.Context(), jid.String(), "", false); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", jid, got, err, want)
		}
	}
	if _, _, err := a.Preview(t.Context(), leftGroup.String(), "", false); err == nil {
		t.Error("previewed a group that is not joined")
	}
	contacts, err := a.Directory(t.Context(), false, 0, 100)
	if err != nil || len(contacts) != 3 || contacts[sara.String()] != "Sara Saleh" || contacts[nora.String()] != "~Nora" {
		t.Error(contacts, err)
	}
}

func TestMessagesCarryNames(t *testing.T) {
	a, _ := directory(t)
	now := time.Now()
	for id, m := range map[string]store.Message{
		"direct":  {Chat: sara.String(), Sender: sara.String()},
		"own":     {Chat: nora.String(), Sender: "123@s.whatsapp.net", Own: true},
		"group":   {Chat: family.String(), Sender: stranger.String()},
		"unknown": {Chat: leftGroup.String(), Sender: nameless.String()},
	} {
		m.ID, m.Text, m.Sent = id, "names", now
		if err := a.messages.Put(m, now); err != nil {
			t.Fatal(err)
		}
	}
	check := func(got []store.Message, err error, count int) {
		t.Helper()
		if err != nil || len(got) != count {
			t.Fatal(len(got), err)
		}
		for _, m := range got {
			want := map[string][4]string{
				"direct":  {"Sara Saleh", "+966500000102", "Sara Saleh", "+966500000102"},
				"own":     {"~Nora", "+966500000103", "You", "+123"},
				"group":   {"Family", "", "~Sara Saleh", ""},
				"unknown": {"", "", "", "+966500000104"},
			}[m.ID]
			if got := [4]string{m.ChatName, m.ChatPhone, m.SenderName, m.SenderPhone}; got != want {
				t.Errorf("%s: %q, want %q", m.ID, got, want)
			}
		}
	}
	got, err := a.Messages(t.Context(), "", "names", "", 0, 10)
	check(got, err, 4)
	batch, err := a.After(t.Context(), 1, now.Add(-time.Minute), "", 10)
	var incoming []store.Message
	for _, item := range batch.Items {
		incoming = append(incoming, item.Message)
	}
	check(incoming, err, 3)
	a.observe(&events.Disconnected{})
	got, err = a.Messages(t.Context(), "", "names", "", 0, 10)
	check(got, err, 4)
}

func TestGroupListIsKept(t *testing.T) {
	a, asked := directory(t)
	names := func(want ...string) map[string]string {
		t.Helper()
		got, err := a.groupNames(t.Context(), want...)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	other := types.NewJID("120365", types.GroupServer).String()
	for range 3 {
		if got := names(family.String()); got[family.String()] != "Family" {
			t.Fatal(got)
		}
	}
	if *asked != 1 {
		t.Fatal("asked for the list on every read", *asked)
	}
	for range 2 {
		names(leftGroup.String())
		names(other)
	}
	if *asked != 3 {
		t.Fatal("asked more than once for a group that is not joined", *asked)
	}
	a.observe(&events.GroupInfo{JID: family, Name: &types.GroupName{Name: "Relatives"}})
	joined := &events.JoinedGroup{}
	joined.JID, joined.GroupName.Name = leftGroup, "Trip"
	a.observe(joined)
	if got := names(); got[family.String()] != "Relatives" || got[leftGroup.String()] != "Trip" || *asked != 3 {
		t.Fatal(got, *asked)
	}
	a.groupsAt = time.Now().Add(-groupsFresh)
	if names(family.String()); *asked != 3 {
		t.Fatal("asked again only to name a message")
	}
	names()
	if *asked != 4 {
		t.Fatal("old list kept")
	}
	a.groupsAt = time.Time{}
	a.listGroups = func(context.Context) ([]*types.GroupInfo, error) { return nil, errors.New("private") }
	if got, err := a.groupNames(t.Context()); err == nil || got[family.String()] != "Family" {
		t.Fatal("lost the last known names", got, err)
	}
}

func TestFind(t *testing.T) {
	a, _ := directory(t)
	exact, similar, err := a.Find(t.Context(), " sara   SALEH ")
	if err != nil || len(similar) != 0 || len(exact) != 2 {
		t.Fatal(exact, similar, err)
	}
	if exact[0] != (Match{sara.String(), "Sara Saleh", "+966500000102", "contact", true, "Sara Saleh (+966500000102)"}) || exact[1] != (Match{stranger.String(), "~Sara Saleh", "", "contact", false, "~Sara Saleh"}) {
		t.Fatal(exact)
	}
	if exact, _, err = a.Find(t.Context(), "family"); err != nil || len(exact) != 1 || exact[0].Kind != "group" {
		t.Fatal(exact, err)
	}
	a.groups, a.listGroups = nil, func(context.Context) ([]*types.GroupInfo, error) { return nil, errors.New("slow") }
	if exact, _, err = a.Find(t.Context(), "nora"); err != nil || len(exact) != 1 {
		t.Fatal("a missing group list hides people", exact, err)
	}
	if _, _, err = a.Find(t.Context(), " ~ "); err == nil {
		t.Fatal("accepted an empty name")
	}
}

func TestMatch(t *testing.T) {
	all := []Match{
		{Chat: "1", Name: "أحمد", Phone: "+966500000101", Saved: true},
		{Chat: "2", Name: "Ahmad Work", Phone: "+966500000105", Saved: true},
		{Chat: "3", Name: "~Mohammad", Phone: "+447700900001"},
		{Chat: "4", Name: "فاطِمة", Phone: "+966500000106", Saved: true},
		{Chat: "5", Name: "ليلـى ❤️", Phone: "+966500000107", Saved: true},
		{Chat: "6", Name: "Work", Kind: "group"},
		{Chat: "7", Phone: "+966500000108"},
	}
	for query, want := range map[string][2]string{
		"احمد": {"1", ""}, "ahmad work": {"2", ""}, "ahmad": {"", "2"}, "Ahmed Work": {"", "2"},
		"mohammad": {"3", ""}, "Mohamed": {"", "3"}, "فاطمه": {"4", ""}, "ليلي ❤": {"5", ""}, "ليلى": {"", "5"},
		"work": {"6", "2"}, "0500000108": {"", "7"}, "+966 50 000 0108": {"7", ""}, "00447700900001": {"3", ""},
		"zz": {"", ""}, "hammad": {"", "32"},
	} {
		exact, similar := match(all, query)
		ids := func(list []Match) (s string) {
			for _, m := range list {
				s += m.Chat
			}
			return s
		}
		if got := [2]string{ids(exact), ids(similar)}; got != want {
			t.Errorf("%s: %q, want %q", query, got, want)
		}
	}
	var many []Match
	for i := range 30 {
		many = append(many, Match{Chat: string(rune('a' + i)), Name: "Ali"})
	}
	if exact, _ := match(many, "ali"); len(exact) != maxMatches {
		t.Error(len(exact))
	}
}
