package store

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

const Speech = "speech.transcribe.v1"

// Eligibility is recorded only at first delivery. Derive the queue from the
// current grant so disabling it leaves no queued copies of messages or media.
const speechSchema = `
CREATE TABLE IF NOT EXISTS voice_notes (
 seq INTEGER PRIMARY KEY, source TEXT UNIQUE NOT NULL, revision TEXT NOT NULL,
 job TEXT UNIQUE NOT NULL, duration INTEGER NOT NULL, history INTEGER NOT NULL,
 status TEXT NOT NULL DEFAULT '', transcript TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS unfinished_notes ON voice_notes(seq) WHERE status='';
CREATE TRIGGER IF NOT EXISTS forget_note AFTER DELETE ON messages BEGIN
 DELETE FROM voice_notes WHERE seq=old.seq;
END;
CREATE TRIGGER IF NOT EXISTS invalidate_note AFTER UPDATE OF edited ON messages BEGIN
 DELETE FROM voice_notes WHERE seq=old.seq;
END;
CREATE TRIGGER IF NOT EXISTS index_note AFTER UPDATE OF transcript ON voice_notes WHEN new.status='completed' BEGIN
 UPDATE message_index SET body=(SELECT body FROM messages WHERE seq=new.seq)||char(10)||new.transcript WHERE docid=new.seq;
END;`

type Policy struct {
	Mode     string   `json:"mode"`
	SourceID string   `json:"sourceId,omitempty"`
	Revision string   `json:"revision,omitempty"`
	Since    int64    `json:"since,omitempty"`
	Rooms    []string `json:"rooms,omitempty"`
	After    int64    `json:"-"` // local sequence at activation, never supplied by the host
}

type Choice struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	Revision   string `json:"revision,omitempty"`
	SentAt     int64  `json:"sentAt,omitempty"`
	DurationMS int64  `json:"durationMs,omitempty"`
	Chat       string `json:"-"`
}

type ChoicePage struct {
	Items  []Choice `json:"items"`
	Cursor string   `json:"cursor,omitempty"`
}

type Ref struct {
	ID       string `json:"id"`
	Revision string `json:"revision"`
}

type Job struct {
	Ref
	Service        string `json:"service"`
	SourceID       string `json:"sourceId"`
	ConversationID string `json:"conversationId"`
	SentAt         int64  `json:"sentAt"`
	DurationMS     int64  `json:"durationMs"`
}

type Jobs struct {
	Jobs    []Job `json:"jobs"`
	HasMore bool  `json:"hasMore"`
}

// Terminal outcomes are distinct from a storage or network failure.
var ErrWithdrawn = errors.New("voice note no longer eligible")
var ErrInvalidAudio = errors.New("invalid voice note audio")
var errNote = errors.New("voice note unavailable")

const notes = ` FROM voice_notes JOIN messages USING(seq) JOIN attachments USING(seq) WHERE expires=0 AND edited=0 AND kind='audio' `

func (s *Store) Choices(kind, cursor string) (ChoicePage, error) {
	out := ChoicePage{Items: []Choice{}}
	var before int64 = 1<<63 - 1
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil {
			return out, errNote
		}
		before, err = strconv.ParseInt(string(raw), 10, 64)
		if err != nil || before < 1 {
			return out, errNote
		}
	}
	var query string
	switch kind {
	case "notes":
		query = `SELECT seq,chat,source,revision,sent/1000000,duration` + notes + ` AND status='' AND seq<? ORDER BY seq DESC LIMIT 26`
	case "rooms":
		query = `SELECT max(seq),chat,chat,'',0,0 FROM messages WHERE expires=0 GROUP BY chat HAVING max(seq)<? ORDER BY max(seq) DESC LIMIT 26`
	default:
		return out, errNote
	}
	rows, err := s.db.Query(query, before)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	var seq int64
	for rows.Next() {
		if len(out.Items) == 25 {
			out.Cursor = base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(seq, 10)))
			break
		}
		var item Choice
		if err = rows.Scan(&seq, &item.Chat, &item.ID, &item.Revision, &item.SentAt, &item.DurationMS); err != nil {
			return out, err
		}
		out.Items = append(out.Items, item)
	}
	return out, rows.Err()
}

func (p Policy) filter() (string, []any) {
	if p.Mode == "manual" {
		return ` AND source=? AND revision=?`, []any{p.SourceID, p.Revision}
	}
	if p.Mode != "all" && (p.Mode != "selected" || len(p.Rooms) == 0) {
		return ` AND 0`, nil
	}
	clause := ` AND history=0 AND seq>? AND sent/1000000>=?`
	args := []any{p.After, p.Since}
	if p.Mode == "selected" {
		rooms, _ := json.Marshal(p.Rooms)
		clause += ` AND chat IN (SELECT value FROM json_each(?))`
		args = append(args, string(rooms))
	}
	return clause, args
}

func (s *Store) Pending(p Policy, cursor string) (Jobs, error) {
	out := Jobs{Jobs: []Job{}}
	filter, args := p.filter()
	// Resolve the cursor in the same snapshot and policy as the page. A
	// finished job retains its position; a withdrawn one restarts the scan.
	if cursor != "" {
		filter += ` AND seq>COALESCE((SELECT seq` + notes + filter + ` AND job=?),0)`
		args = append(args, args...)
		args = append(args, cursor)
	}
	rows, err := s.db.Query(`SELECT job,revision,source,chat,sent/1000000,duration`+notes+` AND status=''`+filter+` ORDER BY seq LIMIT 26`, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(out.Jobs) == 25 {
			out.HasMore = true
			break
		}
		j := Job{Service: Speech}
		if err = rows.Scan(&j.ID, &j.Revision, &j.SourceID, &j.ConversationID, &j.SentAt, &j.DurationMS); err != nil {
			return out, err
		}
		out.Jobs = append(out.Jobs, j)
	}
	return out, rows.Err()
}

func (s *Store) Source(p Policy, r Ref) (string, string, error) {
	filter, args := p.filter()
	var chat, id string
	err := s.db.QueryRow(`SELECT chat,id`+notes+filter+` AND job=? AND revision=? AND status=''`, append(args, r.ID, r.Revision)...).Scan(&chat, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrWithdrawn
	}
	return chat, id, err
}

func (s *Store) Finish(p Policy, r Ref, status, text string) error {
	switch status {
	case "completed":
		if strings.TrimSpace(text) == "" || len(text) > 65536 {
			return errNote
		}
	case "invalid", "unavailable", "uncertain", "cancelled":
		if text != "" {
			return errNote
		}
	default:
		return errNote
	}
	filter, args := p.filter()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var seq int64
	var prior, body string
	if err = tx.QueryRow(`SELECT seq,status,transcript`+notes+filter+` AND job=? AND revision=?`, append(args, r.ID, r.Revision)...).Scan(&seq, &prior, &body); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrWithdrawn
		}
		return err
	}
	if prior != "" {
		if prior == status && body == text {
			return nil
		}
		return errNote
	}
	if _, err = tx.Exec(`UPDATE voice_notes SET status=?,transcript=? WHERE seq=?`, status, text, seq); err != nil {
		return err
	}
	return tx.Commit()
}
