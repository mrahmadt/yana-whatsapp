package session

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	_ "github.com/mattn/go-sqlite3"
	wa "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

type ingestAliases struct{ wastore.LIDStore }

func (ingestAliases) GetPNForLID(_ context.Context, jid types.JID) (types.JID, error) {
	if jid.User == "200" {
		return types.NewJID("2", types.DefaultUserServer), nil
	}
	return types.EmptyJID, nil
}

func TestIngest(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Unix(1700000100, 0)
	start := now.Add(-time.Minute)
	me := types.NewJID("1", types.DefaultUserServer)
	peer := types.NewJID("2", types.DefaultUserServer)
	lid := types.NewJID("200", types.HiddenUserServer)
	lid.Device = 4
	client := &wa.Client{Store: &wastore.Device{ID: &me, LIDs: ingestAliases{}}}
	s, err := store.Bind(db, me.String(), start)
	if err != nil {
		t.Fatal(err)
	}
	apply := func(event any) {
		t.Helper()
		if err := ingest(t.Context(), client, s, event, now); err != nil {
			t.Fatal(err)
		}
	}
	incoming := func(count int) []store.Message {
		t.Helper()
		rows, err := s.Incoming(start.Add(-time.Hour), now, 20)
		if err != nil || len(rows) != count {
			t.Fatalf("want %d incoming, got %+v, %v", count, rows, err)
		}
		return rows
	}
	text := func(body string) *waE2E.Message { return &waE2E.Message{Conversation: &body} }
	bot := types.MetaAIJID
	bot.Device = 7
	for _, chat := range []types.JID{types.StatusBroadcastJID, types.NewJID("21", types.BroadcastServer),
		types.NewJID("22", types.NewsletterServer), types.NewMetaAIJID, bot, types.NewJID("23", types.HostedServer)} {
		apply(&events.Message{Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: peer},
			ID:            "excluded", Timestamp: now,
		}, Message: text("excluded")})
	}
	incoming(0)
	history := func(id string, sent time.Time, msg *waE2E.Message) *waWeb.WebMessageInfo {
		return &waWeb.WebMessageInfo{
			Key: &waCommon.MessageKey{ID: &id}, MessageTimestamp: new(uint64(sent.Unix())), Message: msg,
		}
	}
	sync := func(items ...*waWeb.WebMessageInfo) {
		conv := &waHistorySync.Conversation{ID: new(peer.String())}
		for _, item := range items {
			conv.Messages = append(conv.Messages, &waHistorySync.HistorySyncMsg{Message: item})
		}
		apply(&events.HistorySync{Data: &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{conv}}})
	}
	for _, chat := range []types.JID{types.StatusBroadcastJID, types.NewJID("22", types.NewsletterServer), types.MetaAIJID} {
		item := history("excluded-history", now, text("excluded"))
		item.Participant = new(peer.String())
		apply(&events.HistorySync{Data: &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{
			{ID: new(chat.String()), Messages: []*waHistorySync.HistorySyncMsg{{Message: item}}},
		}}})
	}
	incoming(0)
	live := func(id string, sender types.JID, msg *waE2E.Message) {
		apply((&events.Message{Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: lid, Sender: sender, IsFromMe: sender == me},
			ID:            id, Timestamp: now,
		}, RawMessage: msg}).UnwrapRaw())
	}
	expired := history("expired", start, text("secret"))
	expired.EphemeralDuration = new(uint32(60))
	sync(history("old", start.Add(-time.Second), text("secret")), expired,
		history("update", now, client.BuildEdit(peer, "old", text("secret"))),
		history("plain", now, client.BuildEdit(peer, "missing", text("secret")).GetEditedMessage().GetMessage()))
	live("once", lid, &waE2E.Message{ViewOnceMessageV2: &waE2E.FutureProofMessage{Message: text("secret")}})
	live("image", lid, &waE2E.Message{ImageMessage: &waE2E.ImageMessage{ViewOnce: new(true), Caption: new("secret")}})
	var count int
	if err := db.QueryRow("SELECT count(*) FROM messages").Scan(&count); err != nil || count != 0 {
		t.Fatalf("excluded content persisted: %d, %v", count, err)
	}
	live("own", me, text("outbound"))
	incoming(0)
	rows, err := s.Search("outbound", now, 5)
	if err != nil || len(rows) != 1 || !rows[0].Own || rows[0].Sender != me.String() || rows[0].Chat != peer.String() {
		t.Fatalf("own message: %+v, %v", rows, err)
	}
	sync(history("original", start, text("first")))
	live("edit", lid, client.BuildEdit(peer, "original", text("changed")))
	if got := incoming(1)[0]; got.Text != "changed" || got.Edited.IsZero() || !got.Sent.Equal(start) {
		t.Fatalf("edit: %+v", got)
	}
	revoke := client.BuildRevoke(peer, types.EmptyJID, "original")
	live("wrong", me, revoke)
	incoming(1)
	live("right", lid, revoke)
	sync(history("original", start, text("first")))
	incoming(0)
	live("temporary", lid, &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: new("temporary"), ContextInfo: &waE2E.ContextInfo{Expiration: new(uint32(30))},
	}})
	if got := incoming(1)[0]; !got.Expires.Equal(now.Add(30 * time.Second)) {
		t.Fatalf("expiry: %+v", got)
	}
	sync(history("edit-first", now, client.BuildEdit(peer, "second", text("corrected"))),
		history("second", start, text("draft")))
	if got := incoming(2)[1]; got.Text != "corrected" || got.Edited.IsZero() {
		t.Fatalf("out-of-order history edit: %+v", got)
	}
	group := types.NewJID("123", types.GroupServer)
	groupEvent := func(id string, actor types.JID, body *waE2E.Message) {
		apply(&events.Message{Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: group, Sender: actor, IsGroup: true},
			ID:            id, Timestamp: now,
		}, Message: body})
	}
	groupEvent("group", peer, text("keep"))
	groupEvent("bot", bot, text("excluded"))
	groupEvent("forged", me, client.BuildRevoke(group, peer, "group"))
	groupEvent("forged-edit", me, client.BuildEdit(group, "group", text("wrong")))
	if got := incoming(3)[2]; got.Text != "keep" {
		t.Fatalf("another participant modified the message: %+v", got)
	}
	groupEvent("valid-edit", lid, client.BuildEdit(group, "group", text("replacement")))
	if got := incoming(3)[2]; got.Text != "replacement" {
		t.Fatalf("group edit: %+v", got)
	}
	groupEvent("remove", peer, client.BuildRevoke(group, types.EmptyJID, "group"))
	incoming(2)
	groupEvent("mine", me, text("outgoing"))
	groupEvent("remove-own", me, client.BuildRevoke(group, types.EmptyJID, "mine"))
	if _, err := s.Find(group.String(), "mine", now); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("own group revoke: %v", err)
	}
}

func TestAdminRevoke(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, err := sql.Open("sqlite3", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		now := time.Now()
		s, err := store.Bind(db, "me", now)
		if err != nil {
			t.Fatal(err)
		}
		group := types.NewJID("321", types.GroupServer)
		actor := types.NewJID("3", types.DefaultUserServer)
		actor.Device = 4
		target := types.NewJID("200", types.HiddenUserServer)
		client := &wa.Client{Store: &wastore.Device{LIDs: ingestAliases{}}}
		put := func(id, sender string) {
			t.Helper()
			if err := s.Put(store.Message{Chat: group.String(), Sender: sender, ID: id, Sent: now, Text: "original"}, now); err != nil {
				t.Fatal(err)
			}
		}
		check := func(id string, visible bool) {
			t.Helper()
			_, err := s.Find(group.String(), id, now)
			if visible && err != nil || !visible && !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("%s: expected visible=%t, err=%v", id, visible, err)
			}
		}
		revoke := func(id string, admin bool) {
			t.Helper()
			event := &events.Message{Info: types.MessageInfo{
				MessageSource: types.MessageSource{Chat: group, Sender: actor, IsGroup: true},
				ID:            "revoke", Timestamp: now, Edit: types.EditAttributeAdminRevoke,
			}, Message: client.BuildRevoke(group, target, id)}
			release := make(chan struct{})
			lookup := func(ctx context.Context, chat types.JID) (*types.GroupInfo, error) {
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return &types.GroupInfo{JID: chat, Participants: []types.GroupParticipant{
					{JID: types.NewJID("300", types.HiddenUserServer), PhoneNumber: actor.ToNonAD(), IsAdmin: admin},
					{JID: types.NewJID("99", types.DefaultUserServer), IsAdmin: true},
				}}, nil
			}
			if err := collect(t.Context(), client, s, event, now, lookup); err != nil {
				t.Fatal(err)
			}
			close(release) // Dispatch must return without waiting for the group query.
			synctest.Wait()
		}
		put("existing", "2@s.whatsapp.net")
		revoke("existing", false)
		check("existing", true)
		revoke("existing", true)
		check("existing", false)
		put("wrong", "4@s.whatsapp.net")
		revoke("wrong", true)
		check("wrong", true)
		revoke("early", true)
		put("early", "2@s.whatsapp.net")
		check("early", false)
	})
}
