package session

import (
	"context"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

func (m *Manager) SpeechBaseline(id string, p store.Policy) (int64, error) {
	a := m.Lookup(id)
	if a == nil {
		return 0, ErrOffline
	}
	s, err := a.access(false)
	if err != nil {
		return 0, err
	}
	if p.Mode == "manual" {
		jobs, err := s.Pending(p, "")
		if err != nil || len(jobs.Jobs) != 1 {
			return 0, ErrChanged
		}
		return 0, nil
	}
	for _, room := range p.Rooms {
		if _, err := recipient(room); err != nil {
			return 0, err
		}
	}
	return s.Head()
}

func (a *Account) SpeechChoices(ctx context.Context, kind, cursor string) (store.ChoicePage, error) {
	s, err := a.access(false)
	if err != nil {
		return store.ChoicePage{}, err
	}
	page, err := s.Choices(kind, cursor)
	if err != nil {
		return store.ChoicePage{}, err
	}
	// A missing group or slow directory must not hide the rest of the page.
	lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	names := map[string]string{}
	for i, item := range page.Items {
		if _, ok := names[item.Chat]; !ok {
			name := ""
			if lookup.Err() == nil {
				one, stop := context.WithTimeout(lookup, 500*time.Millisecond)
				label, _, err := a.Preview(one, item.Chat, "", false)
				if err == nil && one.Err() == nil {
					name = label
				}
				stop()
			}
			if strings.TrimSpace(name) == "" || len(utf16.Encode([]rune(name))) > 512 {
				name = item.Chat
			}
			names[item.Chat] = name
		}
		page.Items[i].Label = names[item.Chat]
	}
	return page, nil
}

func (a *Account) SpeechPending(p store.Policy, cursor string) (store.Jobs, error) {
	s, err := a.access(false)
	if err != nil {
		return store.Jobs{}, err
	}
	return s.Pending(p, cursor)
}

func (a *Account) SpeechFinish(p store.Policy, r store.Ref, status, text string) error {
	s, err := a.access(false)
	if err != nil {
		return err
	}
	return s.Finish(p, r, status, text)
}

func (a *Account) SpeechInput(ctx context.Context, p store.Policy, r store.Ref) ([]byte, error) {
	return a.speechInput(ctx, p, r, a.fetch, PrepareAudio)
}

func (a *Account) speechInput(ctx context.Context, p store.Policy, r store.Ref, fetch mediaFetch, convert func(context.Context, []byte) ([]byte, error)) ([]byte, error) {
	s, err := a.access(false)
	if err != nil {
		return nil, err
	}
	chat, id, err := s.Source(p, r)
	if err != nil {
		return nil, err
	}
	kind, b, err := a.loadAttachment(ctx, chat, id, fetch, true)
	if err != nil {
		return nil, err
	}
	if kind != "audio/ogg" && kind != "audio/mp4" {
		return nil, store.ErrInvalidAudio
	}
	out, err := convert(ctx, b)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// PrepareAudio combines malformed clips and local execution failures in
	// one error. Only reject permanently when the bytes prove the failure.
	if err != nil {
		if kind == "audio/ogg" && !completeOgg(b) || kind == "audio/mp4" && !completeMP4(b) {
			return nil, store.ErrInvalidAudio
		}
		return nil, err
	}
	if len(out) == 0 || len(out) > maxAttachment {
		return nil, store.ErrInvalidAudio
	}
	current, err := a.access(true)
	if err != nil || current != s {
		return nil, ErrOffline
	}
	if _, _, err = s.Source(p, r); err != nil {
		return nil, err
	}
	return out, nil
}
