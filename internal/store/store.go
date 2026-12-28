// Package store keeps one linked account's collected messages in a private SQLite database.
package store

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

var ErrIdentity = errors.New("database belongs to another account")

type Store struct {
	db    *sql.DB
	since time.Time
}

// The session must canonicalize account, chat and sender IDs across devices
// and phone/LID aliases, and exclude view-once content before calling the store.
type Message struct {
	Chat, ID, Sender, Text string
	Sent, Edited, Expires  time.Time
	Own                    bool
}

const schema = `
CREATE TABLE IF NOT EXISTS account (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 identity TEXT NOT NULL, connected INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS messages (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 chat TEXT NOT NULL, id TEXT NOT NULL, sender TEXT NOT NULL,
 sent INTEGER NOT NULL, edited INTEGER NOT NULL, expires INTEGER NOT NULL,
 own INTEGER NOT NULL, body TEXT NOT NULL,
 UNIQUE(chat,id)
);
CREATE INDEX IF NOT EXISTS by_time ON messages(sent,seq);
CREATE INDEX IF NOT EXISTS by_expiry ON messages(expires) WHERE expires>0;
CREATE TABLE IF NOT EXISTS removed (
 chat TEXT NOT NULL, id TEXT NOT NULL, sender TEXT NOT NULL, PRIMARY KEY(chat,id,sender)
) WITHOUT ROWID;
CREATE VIRTUAL TABLE IF NOT EXISTS message_index USING fts4(body,tokenize=unicode61);
CREATE TRIGGER IF NOT EXISTS add_text AFTER INSERT ON messages BEGIN
 INSERT INTO message_index(docid,body) VALUES(new.seq,new.body);
END;
CREATE TRIGGER IF NOT EXISTS change_text AFTER UPDATE OF body ON messages BEGIN
 UPDATE message_index SET body=new.body WHERE docid=old.seq;
END;
CREATE TRIGGER IF NOT EXISTS forget_text AFTER DELETE ON messages BEGIN
 DELETE FROM message_index WHERE docid=old.seq;
 INSERT OR IGNORE INTO removed(chat,id,sender) VALUES(old.chat,old.id,old.sender);
END;`

// Bind is called only after a successful connection with a verified identity.
// The caller owns db and must dedicate it to this account.
func Bind(db *sql.DB, identity string, connected time.Time) (*Store, error) {
	if identity == "" || connected.IsZero() {
		return nil, errors.New("missing account identity or connection time")
	}
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(schema); err != nil {
		return nil, err
	}
	if _, err = tx.Exec("INSERT OR IGNORE INTO account VALUES(1,?,?)", identity, connected.UnixNano()); err != nil {
		return nil, err
	}
	var saved string
	var since int64
	if err = tx.QueryRow("SELECT identity,connected FROM account WHERE singleton=1").Scan(&saved, &since); err != nil {
		return nil, err
	}
	if saved != identity {
		return nil, ErrIdentity
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &Store{db: db, since: time.Unix(0, since).UTC()}, nil
}

func timestamp(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// Put applies the same boundary to live, offline and automatically delivered history.
// Sequence numbers belong to first deliveries. Edits never create a second arrival.
func (s *Store) Put(m Message, now time.Time) error {
	if !m.Edited.IsZero() {
		return errors.New("apply edits with Edit")
	}
	if m.Sent.Before(s.since) || m.Sent.IsZero() {
		return nil
	}
	if m.Chat == "" || m.ID == "" || m.Sender == "" || now.IsZero() {
		return errors.New("missing message identity or observation time")
	}
	if !m.Expires.IsZero() && !m.Expires.After(now) {
		return s.Revoke(m.Chat, m.ID, m.Sender)
	}
	_, err := s.db.Exec(`
 INSERT INTO messages(chat,id,sender,sent,edited,expires,own,body)
 SELECT ?,?,?,?,0,?,?,? WHERE NOT EXISTS(SELECT 1 FROM removed WHERE chat=? AND id=? AND sender=?)
 ON CONFLICT(chat,id) DO UPDATE SET expires=excluded.expires
 WHERE excluded.sender=messages.sender AND excluded.expires>0
 AND (messages.expires=0 OR excluded.expires<messages.expires)`,
		m.Chat, m.ID, m.Sender, timestamp(m.Sent), timestamp(m.Expires), m.Own, m.Text, m.Chat, m.ID, m.Sender)
	return err
}

// Edit events lack the original send time. Only an already collected message
// can establish eligibility. A false result means no change was applied.
func (s *Store) Edit(m Message) (bool, error) {
	if m.Chat == "" || m.ID == "" || m.Sender == "" || m.Edited.IsZero() {
		return false, errors.New("missing edit identity or timestamp")
	}
	result, err := s.db.Exec(`UPDATE messages SET body=?,edited=?
 WHERE chat=? AND id=? AND sender=? AND edited<?`, m.Text, timestamp(m.Edited), m.Chat, m.ID, m.Sender, timestamp(m.Edited))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// Revoke also covers a deletion delivered before its original message. The
// session must authenticate the sender or verify admin authority to act for them.
func (s *Store) Revoke(chat, id, sender string) error {
	if chat == "" || id == "" || sender == "" {
		return errors.New("missing revoked message identity")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT OR IGNORE INTO removed(chat,id,sender) VALUES(?,?,?)", chat, id, sender); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM messages WHERE chat=? AND id=? AND sender=?", chat, id, sender); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Purge(now time.Time) error {
	_, err := s.db.Exec("DELETE FROM messages WHERE expires>0 AND expires<=?", timestamp(now))
	return err
}

// Search treats the input as a literal phrase, never as an FTS expression.
func (s *Store) Search(text string, now time.Time, limit int) ([]Message, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	phrase := `"` + strings.ReplaceAll(text, `"`, `""`) + `"`
	return s.list(now, limit, `AND seq IN (SELECT docid FROM message_index WHERE message_index MATCH ?)
 ORDER BY sent DESC,seq DESC`, phrase)
}

// Incoming returns a bounded list in delivery order, excluding sends and messages
// that predate the check. It is not a resumable event subscription.
func (s *Store) Incoming(start, now time.Time, limit int) ([]Message, error) {
	return s.list(now, limit, `AND own=0 AND sent>=? ORDER BY seq`, timestamp(start))
}

func (s *Store) list(now time.Time, limit int, filter string, arg any) ([]Message, error) {
	if limit <= 0 || now.IsZero() {
		return nil, errors.New("invalid result limit or observation time")
	}
	rows, err := s.db.Query(`SELECT chat,id,sender,sent,edited,expires,own,body
 FROM messages WHERE (expires=0 OR expires>?) `+filter+` LIMIT ?`, timestamp(now), arg, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Message
	for rows.Next() {
		var m Message
		var sent, edited, expires int64
		if err = rows.Scan(&m.Chat, &m.ID, &m.Sender, &sent, &edited, &expires, &m.Own, &m.Text); err != nil {
			return nil, err
		}
		m.Sent = time.Unix(0, sent).UTC()
		if edited != 0 {
			m.Edited = time.Unix(0, edited).UTC()
		}
		if expires != 0 {
			m.Expires = time.Unix(0, expires).UTC()
		}
		result = append(result, m)
	}
	return result, rows.Err()
}
