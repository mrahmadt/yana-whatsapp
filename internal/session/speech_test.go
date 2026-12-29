package session

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
	wa "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestVoiceNoteInput(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	s, err := store.Bind(db, "alice", now)
	if err != nil {
		t.Fatal(err)
	}
	c := &wa.Client{Store: &wastore.Device{}}
	a := &Account{active: true, online: true, messages: s, device: &Device{client: c}}
	peer := types.NewJID("2", types.DefaultUserServer)
	audio := &waE2E.AudioMessage{DirectPath: new("/v/test.enc"), FileLength: new(uint64(12)), MediaKey: bytes.Repeat([]byte{1}, 32), FileSHA256: bytes.Repeat([]byte{2}, 32), FileEncSHA256: bytes.Repeat([]byte{3}, 32), Seconds: new(uint32(5))}
	msg := &events.Message{Message: &waE2E.Message{AudioMessage: audio}, Info: types.MessageInfo{MessageSource: types.MessageSource{Sender: peer, Chat: peer}, Timestamp: now}}
	for _, id := range []string{"song", "note", "long"} {
		msg.Info.ID = id
		audio.PTT = new(id != "song")
		if id == "long" {
			audio.Seconds = new(uint32(301))
		}
		if err = ingest(t.Context(), c, s, msg, now); err != nil {
			t.Fatal(err)
		}
	}
	p := store.Policy{Mode: "all", Since: now.UnixMilli()}
	jobs, err := s.Pending(p, "")
	if err != nil || len(jobs.Jobs) != 1 || jobs.Jobs[0].DurationMS != 5000 {
		t.Fatal(jobs, err)
	}
	ref := jobs.Jobs[0].Ref
	fetch := func(context.Context, store.Download) ([]byte, error) { return nil, errAttachment }
	if _, err = a.speechInput(t.Context(), p, ref, fetch, PrepareAudio); err == nil {
		t.Fatal("missing audio")
	}
	for _, tc := range []struct{ failure, want error }{{wa.ErrMediaDownloadFailedWith404, store.ErrWithdrawn}, {wa.ErrMediaDownloadFailedWith410, store.ErrWithdrawn}, {wa.ErrInvalidMediaSHA256, store.ErrInvalidAudio}, {context.DeadlineExceeded, context.DeadlineExceeded}} {
		fetch = func(context.Context, store.Download) ([]byte, error) { return nil, tc.failure }
		if _, err = a.speechInput(t.Context(), p, ref, fetch, PrepareAudio); !errors.Is(err, tc.want) {
			t.Fatalf("%v: %v", tc.failure, err)
		}
	}
	fetch = func(context.Context, store.Download) ([]byte, error) { return []byte("0000ftypabcd"), nil }
	if _, err = a.speechInput(t.Context(), p, ref, fetch, PrepareAudio); !errors.Is(err, store.ErrInvalidAudio) {
		t.Fatal("truncated clip", err)
	}
	a.online = false
	page, err := a.SpeechChoices(t.Context(), "notes", "")
	if err != nil || len(page.Items) != 1 || page.Items[0].Label != peer.String() {
		t.Fatal("offline fallback", page, err)
	}
	a.online = true
	convert := func(context.Context, []byte) ([]byte, error) {
		if err := s.Revoke(peer.String(), "note", peer.String()); err != nil {
			t.Fatal(err)
		}
		return []byte("converted"), nil
	}
	if b, err := a.speechInput(t.Context(), p, ref, fetch, convert); !errors.Is(err, store.ErrWithdrawn) || len(b) != 0 {
		t.Fatal("withdrawn audio")
	}
	if _, err = s.Find(peer.String(), "note", now); err == nil {
		t.Fatal("conversion never reached")
	}
}
