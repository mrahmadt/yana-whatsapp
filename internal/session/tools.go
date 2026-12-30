package session

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

func (a *Account) Identity() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.identity
}

func (a *Account) Status() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	status := map[string]any{"connected": a.online, "coverage": "collected messages only; completeness unknown", "recovery_gap": a.gap, "address_book": a.addressBook}
	if a.messages != nil {
		status["since"] = a.messages.Since()
	}
	if !a.lastSync.IsZero() {
		status["last_offline_sync"] = a.lastSync
	}
	if a.addressBookProblem != "" {
		status["address_book_problem"] = a.addressBookProblem
	}
	return status
}

func (a *Account) access(live bool) (*store.Store, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || !a.active || a.stopped || a.loggedOut || a.messages == nil || live && !a.online {
		return nil, ErrOffline
	}
	return a.messages, nil
}

func (a *Account) Messages(ctx context.Context, chat, query, around string, offset, limit int) ([]store.Message, error) {
	s, err := a.access(false)
	if err != nil {
		return nil, err
	}
	items, err := s.Page(chat, query, around, offset, limit, time.Now())
	named := make([]*store.Message, len(items))
	for i := range items {
		named[i] = &items[i]
	}
	a.name(ctx, named)
	return items, err
}

func (a *Account) EventHead() (time.Time, int64, error) {
	s, err := a.access(false)
	if err != nil {
		return time.Time{}, 0, err
	}
	head, err := s.Head()
	return s.Since(), head, err
}

func (a *Account) After(ctx context.Context, seq int64, start time.Time, chat string, limit int) (store.Batch, error) {
	s, err := a.access(false)
	if err != nil {
		return store.Batch{}, err
	}
	batch, err := s.After(seq, start, time.Now(), chat, limit)
	named := make([]*store.Message, len(batch.Items))
	for i := range batch.Items {
		named[i] = &batch.Items[i].Message
	}
	a.name(ctx, named)
	return batch, err
}

func (a *Account) Directory(ctx context.Context, groups bool, offset, limit int) (map[string]string, error) {
	if _, err := a.access(true); err != nil {
		return nil, err
	}
	if offset < 0 || limit < 1 || limit > 100 {
		return nil, errors.New("invalid page")
	}
	names := make(map[string]string)
	if groups {
		var err error
		if names, err = a.groupNames(ctx); err != nil {
			return nil, err
		}
	} else {
		contacts, err := people(ctx, a.device.client)
		if err != nil {
			return nil, ErrOffline
		}
		for id, info := range contacts {
			names[id], _ = personName(info)
		}
	}
	keys := make([]string, 0, len(names))
	for id, name := range names {
		if name != "" {
			keys = append(keys, id)
		}
	}
	sort.Strings(keys)
	out := make(map[string]string)
	if offset < len(keys) {
		for _, id := range keys[offset:min(len(keys), offset+limit)] {
			out[id] = names[id]
		}
	}
	return out, nil
}

func recipient(chat string) (types.JID, error) {
	jid, err := types.ParseJID(chat)
	if err == nil && jid.String() == chat && jid.Device == 0 && jid.User != "" && len(jid.User) <= 64 {
		switch jid.Server {
		case types.GroupServer, types.DefaultUserServer, types.HiddenUserServer:
			valid := true
			for i, c := range jid.User {
				if c == '-' && jid.Server == types.GroupServer && i > 0 && i < len(jid.User)-1 {
					continue
				}
				if c < '0' || c > '9' {
					valid = false
					break
				}
			}
			if valid {
				return jid, nil
			}
		}
	}
	return types.EmptyJID, errors.New("exact chat ID required")
}

var ErrChanged = errors.New("message unavailable or changed")

// Preview checks a recipient and returns how the tools show it: the subject of
// a group, or the name and phone number of a person.
func (a *Account) Preview(ctx context.Context, chat, id string, mark bool) (string, string, error) {
	s, err := a.access(true)
	if err != nil {
		return "", "", err
	}
	to, err := recipient(chat)
	if err != nil {
		return "", "", err
	}
	var quote string
	if id != "" {
		original, err := s.Find(chat, id, time.Now())
		if err != nil || mark && original.Own || !mark && original.Text == "" {
			return "", "", ErrChanged
		}
		quote = original.Text
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	label, err := a.chatLabel(ctx, to)
	if err != nil {
		return "", "", err
	}
	return label, quote, nil
}

func (a *Account) Send(ctx context.Context, chat, text, replyID, quote string) (string, error) {
	s, err := a.access(true)
	if err != nil {
		return "", err
	}
	to, err := recipient(chat)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" || len(text) > 16000 {
		return "", errors.New("invalid text")
	}
	msg := &waE2E.Message{Conversation: &text}
	if replyID != "" {
		original, err := s.Find(chat, replyID, time.Now())
		if err != nil || original.Text == "" || original.Text != quote {
			return "", ErrChanged
		}
		msg = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: &text, ContextInfo: &waE2E.ContextInfo{
			StanzaID: &replyID, Participant: &original.Sender, QuotedMessage: &waE2E.Message{Conversation: &original.Text},
		}}}
	}
	result, err := a.device.client.SendMessage(ctx, to, msg)
	if err != nil {
		return "", errors.New("delivery unknown; verify before sending again")
	}
	// An acknowledged send must never be retried because indexing failed.
	if err = s.Put(store.Message{Chat: chat, ID: result.ID, Sender: a.Identity(), Text: text, Sent: result.Timestamp, Own: true}, time.Now()); err != nil {
		a.mu.Lock()
		a.gap = true
		a.mu.Unlock()
	}
	return result.ID, nil
}

func (a *Account) MarkRead(ctx context.Context, chat, id string) error {
	s, err := a.access(true)
	if err != nil {
		return err
	}
	to, err := recipient(chat)
	if err != nil {
		return err
	}
	msg, err := s.Find(chat, id, time.Now())
	if err != nil || msg.Own {
		return errors.New("incoming message unavailable")
	}
	var sender types.JID
	if to.Server == types.GroupServer {
		sender, err = recipient(msg.Sender)
		if err != nil {
			return err
		}
	}
	return a.device.client.MarkRead(ctx, []types.MessageID{id}, time.Now(), to, sender)
}
