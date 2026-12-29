package session

import (
	"context"
	"errors"
	"time"

	wa "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

// Prefer the account's phone JID when the linked device knows the mapping.
// Group members without a disclosed number retain their LID.
func canonical(ctx context.Context, client *wa.Client, jid types.JID) (string, error) {
	jid = jid.ToNonAD()
	switch jid.Server {
	case types.LegacyUserServer:
		jid.Server = types.DefaultUserServer
	case types.HiddenUserServer:
		if jid == client.Store.GetLID().ToNonAD() {
			jid = client.Store.GetJID().ToNonAD()
		} else {
			pn, err := client.Store.LIDs.GetPNForLID(ctx, jid)
			if err != nil {
				return "", err
			}
			if !pn.IsEmpty() {
				jid = pn.ToNonAD()
			}
		}
	}
	return jid.String(), nil
}

func ingest(ctx context.Context, client *wa.Client, s *store.Store, event any, now time.Time) error {
	switch e := event.(type) {
	case *events.Message:
		return collect(ctx, client, s, normalized(e), now, client.GetGroupInfo)
	case *events.HistorySync:
		for _, conv := range e.Data.GetConversations() {
			chat, err := types.ParseJID(conv.GetID())
			if err != nil || !allowedChat(chat) {
				continue
			}
			// An edit may precede its original within a history batch.
			var edits []*events.Message
			for _, item := range conv.GetMessages() {
				msg, err := client.ParseWebMessage(chat, item.GetMessage())
				if err != nil {
					continue // History includes system records with no sender.
				}
				msg = normalized(msg)
				if isEdit(msg) {
					edits = append(edits, msg)
				} else if err := collect(ctx, client, s, msg, now, client.GetGroupInfo); err != nil {
					return err
				}
			}
			for _, msg := range edits {
				if err := collect(ctx, client, s, msg, now, client.GetGroupInfo); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ParseWebMessage replaces protocol edits with the new body. Recover the
// original operation even for edits without an outer EditedMessage wrapper.
func normalized(e *events.Message) *events.Message {
	msg := *e
	if msg.RawMessage == nil {
		msg.RawMessage = msg.Message
	}
	return msg.UnwrapRaw()
}

func isEdit(e *events.Message) bool {
	return e.IsEdit || e.Info.Edit == types.EditAttributeMessageEdit ||
		e.Info.Edit == types.EditAttributeAdminEdit || e.Message.GetProtocolMessage().GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT
}

type groupLookup func(context.Context, types.JID) (*types.GroupInfo, error)

func allowedChat(jid types.JID) bool {
	jid = jid.ToNonAD()
	if jid.IsBot() {
		return false
	}
	_, err := recipient(jid.String())
	return err == nil
}

func collect(ctx context.Context, client *wa.Client, s *store.Store, e *events.Message, now time.Time, lookup groupLookup) error {
	info := e.Info
	if e.IsViewOnce || info.ID == "" || !allowedChat(info.Chat) || !allowedChat(info.Sender) || info.Sender.Server == types.GroupServer {
		return nil
	}
	chat, err := canonical(ctx, client, info.Chat)
	if err != nil {
		return err
	}
	sender, err := canonical(ctx, client, info.Sender)
	if err != nil {
		return err
	}
	// A hidden address may resolve to a phone-number bot.
	for _, address := range []string{sender, chat} {
		if jid, _ := types.ParseJID(address); jid.IsBot() {
			return nil
		}
	}
	m := store.Message{Chat: chat, ID: info.ID, Sender: sender, Sent: info.Timestamp,
		Own: info.IsFromMe || sender == client.Store.GetJID().ToNonAD().String()}
	body := e.Message
	p := body.GetProtocolMessage()
	if p != nil {
		m.ID = p.GetKey().GetID()
		if p.Type == nil || m.ID == "" {
			return nil
		}
		// Only the envelope authenticates the actor and chat. Never grant
		// authority over another participant from a payload's message key.
		switch p.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			key := p.GetKey()
			if info.Chat.Server == types.GroupServer && (info.Edit == types.EditAttributeAdminRevoke ||
				e.SourceWebMsg != nil && key.GetParticipant() != "" && !key.GetFromMe()) {
				target, err := types.ParseJID(key.GetParticipant())
				if err != nil || info.Timestamp.Before(s.Since()) || !allowedChat(target) || target.Server == types.GroupServer ||
					key.GetRemoteJID() != "" && key.GetRemoteJID() != chat {
					return nil
				}
				return verifyAdminRevoke(ctx, client, s, info.Chat, info.Sender, target, m.ID, lookup)
			}
			return s.Revoke(chat, m.ID, sender)
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			content := (&events.Message{RawMessage: p.GetEditedMessage()}).UnwrapRaw()
			if content.IsViewOnce {
				return nil
			}
			body = content.Message
			m.Edited = info.Timestamp
			if p.GetTimestampMS() > 0 {
				m.Edited = time.UnixMilli(p.GetTimestampMS())
			}
		default:
			return nil
		}
	} else if e.SourceWebMsg.GetMessageStubType() == waWeb.WebMessageInfo_REVOKE {
		return s.Revoke(chat, m.ID, sender)
	} else if isEdit(e) {
		m.Edited = info.Timestamp
	}
	if body == nil || body.GetImageMessage().GetViewOnce() || body.GetVideoMessage().GetViewOnce() ||
		body.GetExtendedTextMessage().GetViewOnce() || body.GetAudioMessage().GetViewOnce() || body.GetPtvMessage().GetViewOnce() {
		return nil
	}
	var metadata *waE2E.ContextInfo
	var download store.Download
	switch {
	case body.ExtendedTextMessage != nil:
		m.Text, metadata = body.ExtendedTextMessage.GetText(), body.ExtendedTextMessage.GetContextInfo()
	case body.ImageMessage != nil:
		m.Text, metadata = body.ImageMessage.GetCaption(), body.ImageMessage.GetContextInfo()
		download = downloadInfo("image", body.ImageMessage)
	case body.VideoMessage != nil:
		m.Text, metadata = body.VideoMessage.GetCaption(), body.VideoMessage.GetContextInfo()
		download = downloadInfo("video", body.VideoMessage)
	case body.DocumentMessage != nil:
		m.Text, metadata = body.DocumentMessage.GetCaption(), body.DocumentMessage.GetContextInfo()
		download = downloadInfo("document", body.DocumentMessage)
	case body.AudioMessage != nil:
		metadata = body.AudioMessage.GetContextInfo()
		download = downloadInfo("audio", body.AudioMessage)
		if body.AudioMessage.GetPTT() {
			download.DurationMS = int64(body.AudioMessage.GetSeconds()) * 1000
			// ParseWebMessage marks synced messages with the original web envelope.
			download.History = e.SourceWebMsg != nil
		}
	case body.StickerMessage != nil:
		metadata = body.StickerMessage.GetContextInfo()
		download = downloadInfo("sticker", body.StickerMessage)
	case body.PtvMessage != nil:
		metadata = body.PtvMessage.GetContextInfo()
		download = downloadInfo("video", body.PtvMessage)
	case body.Conversation != nil:
		m.Text = body.GetConversation()
	default:
		return nil
	}
	if isEdit(e) {
		_, err := s.Edit(m)
		return err
	}
	m.Expires = expiry(m.Sent, metadata.GetExpiration(), e.SourceWebMsg)
	if e.IsEphemeral && m.Expires.IsZero() {
		return nil
	}
	if validDownload(download) {
		m.Attachment = download.Kind
		return s.PutAttachment(m, download, now)
	}
	if m.Text == "" {
		return nil
	}
	return s.Put(m, now)
}

var adminChecks = make(chan struct{}, 8)

// Group queries must run outside the event handler: the response needs the
// same dispatch loop. Capture only identities, never the full message.
func verifyAdminRevoke(ctx context.Context, client *wa.Client, s *store.Store, group, actor, target types.JID, id string, lookup groupLookup) error {
	select {
	case adminChecks <- struct{}{}:
	default:
		return errors.New("too many group verification requests")
	}
	go func() {
		defer func() { <-adminChecks }()
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		info, err := lookup(ctx, group)
		if err != nil || info == nil || info.JID != group || ctx.Err() != nil {
			return
		}
		actor = actor.ToNonAD()
		for _, p := range info.Participants {
			if !(p.IsAdmin || p.IsSuperAdmin) || p.Error != 0 {
				continue
			}
			if actor == p.JID.ToNonAD() || actor == p.PhoneNumber.ToNonAD() || actor == p.LID.ToNonAD() {
				sender, err := canonical(ctx, client, target)
				if err == nil && ctx.Err() == nil {
					// Revoke also records a sender-specific tombstone for late delivery.
					_ = s.Revoke(group.String(), id, sender)
				}
				return
			}
		}
	}()
	return nil
}

func expiry(sent time.Time, seconds uint32, web *waWeb.WebMessageInfo) time.Time {
	var deadline time.Time
	if seconds > 0 {
		deadline = sent.Add(time.Duration(seconds) * time.Second)
	}
	if duration := web.GetEphemeralDuration(); duration > 0 {
		start := sent
		if ts := web.GetEphemeralStartTimestamp(); ts > 0 {
			start = time.Unix(int64(ts), 0)
		}
		end := start.Add(time.Duration(duration) * time.Second)
		if deadline.IsZero() || end.Before(deadline) {
			deadline = end
		}
	}
	if ts := web.GetEphemeralExpirationTimestamp(); ts > 0 {
		end := time.Unix(int64(ts), 0)
		if deadline.IsZero() || end.Before(deadline) {
			deadline = end
		}
	}
	return deadline
}
