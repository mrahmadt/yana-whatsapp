package session

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
	wa "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// Invisible direction marks are common in Arabic names, and could also make a
// name look like another one.
var directionMarks = strings.NewReplacer("\u200e", "", "\u200f", "", "\u061c", "", "\u202a", "", "\u202b", "", "\u202c", "", "\u202d", "", "\u202e", "",
	"\u2066", "", "\u2067", "", "\u2068", "", "\u2069", "")

func oneLine(name string) string {
	return strings.Join(strings.Fields(directionMarks.Replace(name)), " ")
}

// Anyone can choose any name for themselves. The "~" tells such a name from
// one in the owner's address book.
func personName(p types.ContactInfo) (name string, saved bool) {
	if name = oneLine(cmp.Or(p.FullName, p.FirstName)); name != "" {
		return name, true
	}
	if name = oneLine(cmp.Or(p.BusinessName, p.PushName)); name != "" {
		return "~" + name, false
	}
	return "", false
}

// WhatsApp can keep one person under the phone address and the hidden one.
func merged(phone, hidden types.ContactInfo) types.ContactInfo {
	return types.ContactInfo{
		FullName:     cmp.Or(phone.FullName, hidden.FullName),
		FirstName:    cmp.Or(phone.FirstName, hidden.FirstName),
		BusinessName: cmp.Or(phone.BusinessName, hidden.BusinessName),
		PushName:     cmp.Or(phone.PushName, hidden.PushName),
	}
}

func phoneOf(id string) string {
	if number, ok := strings.CutSuffix(id, "@"+types.DefaultUserServer); ok {
		return "+" + number
	}
	return ""
}

// person returns what the tools show for one person.
func person(ctx context.Context, c *wa.Client, id string) (name, phone string, err error) {
	jid, err := recipient(id)
	if err != nil {
		return "", "", err
	}
	if id, err = canonical(ctx, c, jid); err != nil {
		return "", "", err
	}
	if jid, err = recipient(id); err != nil {
		return "", "", err
	}
	info, err := c.Store.Contacts.GetContact(ctx, jid)
	if err != nil {
		return "", "", err
	}
	if jid.Server == types.DefaultUserServer {
		lid, err := c.Store.LIDs.GetLIDForPN(ctx, jid)
		if err != nil {
			return "", "", err
		}
		if !lid.IsEmpty() {
			hidden, err := c.Store.Contacts.GetContact(ctx, lid)
			if err != nil {
				return "", "", err
			}
			info = merged(info, hidden)
		}
	}
	name, _ = personName(info)
	return name, phoneOf(id), nil
}

// people returns every known person once, by chat ID.
func people(ctx context.Context, c *wa.Client) (map[string]types.ContactInfo, error) {
	stored, err := c.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		return nil, err
	}
	all := make(map[string]types.ContactInfo, len(stored))
	for jid, info := range stored {
		id, err := canonical(ctx, c, jid)
		if err != nil {
			return nil, err
		}
		if _, err := recipient(id); err != nil || jid.Server == types.GroupServer {
			continue
		}
		if jid.Server == types.HiddenUserServer {
			all[id] = merged(all[id], info)
		} else {
			all[id] = merged(info, all[id])
		}
	}
	return all, nil
}

const groupsFresh = 10 * time.Minute

// groupNames returns the subjects of the joined groups, by chat ID. It asks
// WhatsApp only when its list lacks a wanted group, or when all are wanted and
// the list is old: events keep the known subjects current. A wanted group
// that is not joined gets an empty subject, so that it is not asked for again.
// With an error, the last known subjects are returned as well.
func (a *Account) groupNames(ctx context.Context, want ...string) (map[string]string, error) {
	a.mu.Lock()
	known, fresh := maps.Clone(a.groups), time.Since(a.groupsAt) < groupsFresh
	a.mu.Unlock()
	complete := fresh || len(want) > 0
	for _, id := range want {
		if _, ok := known[id]; !ok {
			complete = false
		}
	}
	if complete {
		return known, nil
	}
	if _, err := a.access(true); err != nil {
		return known, err
	}
	joined, err := a.listGroups(ctx)
	if err != nil {
		return known, ErrOffline
	}
	names := make(map[string]string, len(joined))
	for _, id := range want {
		names[id] = ""
	}
	for id, name := range known {
		if fresh && name == "" {
			names[id] = ""
		}
	}
	for _, g := range joined {
		names[g.JID.String()] = oneLine(g.Name)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.groups, a.groupsAt = names, time.Now()
	return maps.Clone(names), nil
}

// name adds the names of chats and senders. A name that cannot be had is left
// out: it must never cost the person the message.
func (a *Account) name(ctx context.Context, items []*store.Message) {
	var groups []string
	for _, m := range items {
		if strings.HasSuffix(m.Chat, "@"+types.GroupServer) {
			groups = append(groups, m.Chat)
		}
	}
	var subjects map[string]string
	if len(groups) > 0 {
		lookup, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		subjects, _ = a.groupNames(lookup, groups...)
	}
	c := a.device.client
	for _, m := range items {
		if strings.HasSuffix(m.Chat, "@"+types.GroupServer) {
			m.ChatName = subjects[m.Chat]
		} else {
			m.ChatName, m.ChatPhone, _ = person(ctx, c, m.Chat)
		}
		m.SenderName, m.SenderPhone, _ = person(ctx, c, m.Sender)
		if m.Own {
			m.SenderName = "You"
		}
	}
}

// labelOf shows one person apart from others with the same name.
func labelOf(name, phone string) string {
	if name != "" && phone != "" {
		return name + " (" + phone + ")"
	}
	return cmp.Or(name, phone)
}

// chatLabel is the subject of a group, or the name and phone number of a person.
func (a *Account) chatLabel(ctx context.Context, to types.JID) (string, error) {
	if to.Server != types.GroupServer {
		name, phone, err := person(ctx, a.device.client, to.String())
		if err != nil {
			return "", ErrOffline
		}
		return labelOf(name, phone), nil
	}
	groups, err := a.groupNames(ctx, to.String())
	if err != nil {
		return "", err
	}
	if groups[to.String()] == "" {
		return "", errors.New("group not joined")
	}
	return groups[to.String()], nil
}
