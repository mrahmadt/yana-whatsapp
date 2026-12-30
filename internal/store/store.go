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

// Reopen refuses a missing database or a different account on restart.
func Reopen(db *sql.DB, identity string) (*Store, error) {
	db.SetMaxOpenConns(1)
	var since int64
	if err := db.QueryRow("SELECT connected FROM account WHERE singleton=1 AND identity=?", identity).Scan(&since); err != nil {
		return nil, err
	}
	if _, err := db.Exec(attachmentSchema); err != nil {
		return nil, err
	}
	return &Store{db: db, since: time.Unix(0, since).UTC()}, nil
}

// The session must canonicalize account, chat and sender IDs across devices
// and phone/LID aliases, and exclude view-once content before calling the store.
type Message struct {
	Chat, ID, Sender, Text string
	Sent, Edited, Expires  time.Time
	Own                    bool
	Transcript             string `json:"transcript,omitempty"`
	Attachment             string `json:"attachment,omitempty"`
	DurationMS             int64  `json:"duration_ms,omitempty"` // Of a voice note.
	// Names are looked up on each read and never stored.
	ChatName    string `json:"chat_name,omitempty"`
	ChatPhone   string `json:"chat_phone,omitempty"`
	SenderName  string `json:"sender_name,omitempty"`
	SenderPhone string `json:"sender_phone,omitempty"`
}

// Download stays separate from Message so pages never load keys or signed paths.
type Download struct {
	DurationMS               int64  `json:"-"`
	History                  bool   `json:"-"`
	Kind, Path               string `json:"-"`
	Length                   uint64 `json:"-"`
	Key, Hash, EncryptedHash []byte `json:"-"`
}

const attachmentSchema = `
CREATE TABLE IF NOT EXISTS attachments (
 seq INTEGER PRIMARY KEY, kind TEXT NOT NULL, path TEXT NOT NULL, size INTEGER NOT NULL,
 media_key BLOB NOT NULL, hash BLOB NOT NULL, encrypted_hash BLOB NOT NULL
);
CREATE TRIGGER IF NOT EXISTS forget_attachment AFTER DELETE ON messages BEGIN
 DELETE FROM attachments WHERE seq=old.seq;
END;` + speechSchema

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
END;` + attachmentSchema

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
	return s.put(m, nil, now)
}

func (s *Store) PutAttachment(m Message, d Download, now time.Time) error {
	return s.put(m, &d, now)
}

func (s *Store) put(m Message, d *Download, now time.Time) error {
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
	const insert = `
 INSERT INTO messages(chat,id,sender,sent,edited,expires,own,body)
 SELECT ?,?,?,?,0,?,?,? WHERE NOT EXISTS(SELECT 1 FROM removed WHERE chat=? AND id=? AND sender=?)`
	const shorten = `
 ON CONFLICT(chat,id) DO UPDATE SET expires=excluded.expires
 WHERE excluded.sender=messages.sender AND excluded.expires>0
 AND (messages.expires=0 OR excluded.expires<messages.expires)`
	args := []any{m.Chat, m.ID, m.Sender, timestamp(m.Sent), timestamp(m.Expires), m.Own, m.Text, m.Chat, m.ID, m.Sender}
	if d == nil {
		_, err := s.db.Exec(insert+shorten, args...)
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Only a first delivery may supply the download credentials.
	var seq int64
	err = tx.QueryRow(insert+" ON CONFLICT(chat,id) DO NOTHING RETURNING seq", args...).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.Exec(insert+shorten, args...)
	} else if err == nil {
		_, err = tx.Exec(`INSERT INTO attachments(seq,kind,path,size,media_key,hash,encrypted_hash)
 VALUES(?,?,?,?,?,?,?)`, seq, m.Attachment, d.Path, d.Length, d.Key, d.Hash, d.EncryptedHash)
		if err == nil && m.Attachment == "audio" && d.DurationMS > 0 && d.DurationMS <= 300000 && m.Expires.IsZero() {
			_, err = tx.Exec(`INSERT INTO voice_notes(seq,source,revision,job,duration,history) VALUES(?,hex(randomblob(16)),hex(randomblob(16)),hex(randomblob(16)),?,?)`, seq, d.DurationMS, d.History)
		}
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Download(chat, id string, now time.Time) (Download, error) {
	var d Download
	if now.IsZero() {
		return d, sql.ErrNoRows
	}
	err := s.db.QueryRow(`SELECT kind,path,size,media_key,hash,encrypted_hash
 FROM attachments JOIN messages USING(seq) WHERE chat=? AND id=? AND sent>=? AND (expires=0 OR expires>?)`,
		chat, id, timestamp(s.since), timestamp(now)).Scan(&d.Kind, &d.Path, &d.Length, &d.Key, &d.Hash, &d.EncryptedHash)
	return d, err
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
	return s.Page("", text, "", 0, limit, now)
}

func (s *Store) Since() time.Time { return s.since }

// Page returns newest first. A context anchor must still be visible in this chat.
func (s *Store) Page(chat, text, around string, offset, limit int, now time.Time) ([]Message, error) {
	text = strings.TrimSpace(text)
	if offset < 0 || limit > 100 || around != "" && (chat == "" || text != "" || offset != 0) {
		return nil, errors.New("invalid message page")
	}
	if around != "" {
		var newer int
		err := s.db.QueryRow(`SELECT (SELECT count(*) FROM messages b WHERE b.chat=a.chat
 AND (b.sent,b.seq)>(a.sent,a.seq) AND (b.expires=0 OR b.expires>?))
 FROM messages a WHERE chat=? AND id=? AND (expires=0 OR expires>?)`, timestamp(now), chat, around, timestamp(now)).Scan(&newer)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		offset = max(0, newer-limit/2)
	}
	filter := ""
	var args []any
	if chat != "" {
		filter += " AND chat=?"
		args = append(args, chat)
	}
	if text != "" {
		filter += " AND seq IN (SELECT docid FROM message_index WHERE message_index MATCH ?)"
		args = append(args, `"`+strings.ReplaceAll(text, `"`, `""`)+`"`)
	}
	return s.list(now, limit, offset, filter+" ORDER BY sent DESC,seq DESC", args...)
}

func (s *Store) Find(chat, id string, now time.Time) (Message, error) {
	rows, err := s.list(now, 1, 0, "AND chat=? AND id=?", chat, id)
	if err != nil {
		return Message{}, err
	}
	if len(rows) == 0 {
		return Message{}, sql.ErrNoRows
	}
	return rows[0], nil
}

// Incoming returns a bounded list in delivery order, excluding sends and messages
// that predate the check. It is not a resumable event subscription.
func (s *Store) Incoming(start, now time.Time, limit int) ([]Message, error) {
	return s.list(now, limit, 0, `AND own=0 AND sent>=? ORDER BY seq`, timestamp(start))
}

func (s *Store) list(now time.Time, limit, offset int, filter string, args ...any) ([]Message, error) {
	items, err := s.deliveries(true, now, limit, offset, filter, args...)
	result := make([]Message, len(items))
	for i, item := range items {
		result[i] = item.Message
	}
	return result, err
}

type Delivery struct {
	Message
	Seq int64
}
type Batch struct {
	Items []Delivery
	End   int64
	More  bool
}

// Use the allocation counter even after the most recent message has expired.
func (s *Store) Head() (int64, error) {
	var seq int64
	err := s.db.QueryRow(`SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name='messages'),0)`).Scan(&seq)
	return seq, err
}

// A concurrent insert above the captured boundary belongs to the next batch.
func (s *Store) After(seq int64, start, now time.Time, chat string, limit int) (Batch, error) {
	var batch Batch
	if start.IsZero() || limit < 1 || limit > 100 || seq < 0 {
		return batch, errors.New("invalid event position")
	}
	var err error
	if batch.End, err = s.Head(); err != nil {
		return batch, err
	}
	if seq > batch.End {
		return batch, errors.New("event position beyond history")
	}
	if seq == batch.End {
		return batch, nil
	}
	// Automatic delivery can outlive a disappearing message. Exclude it even
	// while it is still readable, before applying the page limit.
	items, err := s.deliveries(false, now, limit+1, 0, `AND seq>? AND seq<=? AND sent>=? AND own=0 AND expires=0 AND (?='' OR chat=?) ORDER BY seq`, seq, batch.End, timestamp(start), chat, chat)
	if err != nil {
		return Batch{}, err
	}
	if len(items) > limit {
		items = items[:limit]
		batch.More = true
		batch.End = items[limit-1].Seq
	}
	batch.Items = items
	return batch, nil
}

func (s *Store) deliveries(read bool, now time.Time, limit, offset int, filter string, args ...any) ([]Delivery, error) {
	if limit <= 0 || now.IsZero() {
		return nil, errors.New("invalid result limit or observation time")
	}
	params := append([]any{timestamp(now)}, args...)
	transcript := "''"
	if read {
		transcript = `COALESCE((SELECT transcript FROM voice_notes WHERE seq=messages.seq),'')`
	}
	rows, err := s.db.Query(`SELECT `+transcript+`,seq,chat,id,sender,sent,edited,expires,own,body,
 COALESCE((SELECT kind FROM attachments WHERE seq=messages.seq),''),
 COALESCE((SELECT duration FROM voice_notes WHERE seq=messages.seq),0)
 FROM messages WHERE (expires=0 OR expires>?) `+filter+` LIMIT ? OFFSET ?`, append(params, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Delivery{}
	for rows.Next() {
		var m Delivery
		var sent, edited, expires int64
		if err = rows.Scan(&m.Transcript, &m.Seq, &m.Chat, &m.ID, &m.Sender, &sent, &edited, &expires, &m.Own, &m.Text, &m.Attachment, &m.DurationMS); err != nil {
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
