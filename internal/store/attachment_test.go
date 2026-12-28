package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPrivateAttachmentLifetime(t *testing.T) {
	s := open(t, ":memory:", connected)
	m := message("file", 1)
	m.Attachment = "image"
	m.Expires = connected.Add(time.Minute)
	d := Download{Path: "/secret", Length: 11, Key: []byte("private"), Hash: []byte("plain"), EncryptedHash: []byte("encrypted")}
	for _, age := range []int{-1, 1} {
		m.Sent = connected.Add(time.Duration(age) * time.Second)
		if err := s.PutAttachment(m, d, connected); err != nil {
			t.Fatal(err)
		}
		if age < 0 {
			if _, err := s.Download(m.Chat, m.ID, connected); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("pre-boundary download: %v", err)
			}
		}
	}
	s, err := Reopen(s.db, "alice")
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Find(m.Chat, m.ID, connected)
	if err != nil || got.Attachment != "image" {
		t.Fatalf("attachment missing: %+v %v", got, err)
	}
	b, err := json.Marshal(got)
	if err != nil || !strings.Contains(string(b), `"attachment":"image"`) || strings.Contains(string(b), "secret") {
		t.Fatalf("unexpected message JSON: %s %v", b, err)
	}
	d.Path = "/forged"
	if err := s.PutAttachment(m, d, connected); err != nil {
		t.Fatal(err)
	}
	saved, err := s.Download(m.Chat, m.ID, connected)
	if err != nil || saved.Path != "/secret" || string(saved.Key) != "private" {
		t.Fatalf("original metadata lost: %v", err)
	}
	if b, err := json.Marshal(saved); err != nil || string(b) != "{}" {
		t.Fatalf("metadata exposed: %s %v", b, err)
	}
	if _, err := s.Download(m.Chat, m.ID, m.Expires); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired download: %v", err)
	}
	if err := s.Revoke(m.Chat, m.ID, m.Sender); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Download(m.Chat, m.ID, connected); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("revoked download: %v", err)
	}
	var count int
	if err := s.db.QueryRow("SELECT count(*) FROM attachments").Scan(&count); err != nil || count != 0 {
		t.Fatalf("orphan metadata: %d %v", count, err)
	}
}
