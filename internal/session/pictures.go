package session

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"maps"
	"net/http"
	"sync"
	"time"

	wa "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

const (
	maxPicture      = 60 << 10
	picturesPerCall = 10
	picturesTimeout = 3 * time.Second
	pictureFresh    = 24 * time.Hour
)

// An empty URL means that the chat shows no picture to this account.
type picture struct {
	url string
	at  time.Time
}

// Pictures returns the small profile pictures of chats as data URLs. Missing
// ones are looked up within a short time; a late one is looked up again next time.
// Pictures stay in memory only.
func (a *Account) Pictures(ctx context.Context, chats []string) map[string]string {
	return a.lookupPictures(ctx, chats, a.fetchPicture)
}

func (a *Account) lookupPictures(ctx context.Context, chats []string, fetch func(context.Context, types.JID) (string, error)) map[string]string {
	ctx, cancel := context.WithTimeout(ctx, picturesTimeout)
	defer cancel()
	_, offline := a.access(true)
	var missing []types.JID
	a.mu.Lock()
	maps.DeleteFunc(a.pictures, func(_ string, p picture) bool { return time.Since(p.at) >= pictureFresh })
	for _, chat := range chats {
		jid, err := recipient(chat)
		if _, ok := a.pictures[chat]; !ok && err == nil && offline == nil && len(missing) < picturesPerCall {
			missing = append(missing, jid)
		}
	}
	a.mu.Unlock()
	var lookups sync.WaitGroup
	for _, jid := range missing {
		lookups.Go(func() {
			url, err := fetch(ctx, jid)
			if err != nil {
				return
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.pictures == nil {
				a.pictures = make(map[string]picture)
			}
			a.pictures[jid.String()] = picture{url, time.Now()}
		})
	}
	done := make(chan struct{})
	go func() { lookups.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	found := make(map[string]string)
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, chat := range chats {
		if p := a.pictures[chat]; p.url != "" {
			found[chat] = p.url
		}
	}
	return found
}

func (a *Account) fetchPicture(ctx context.Context, jid types.JID) (string, error) {
	info, err := a.device.client.GetProfilePictureInfo(ctx, jid, &wa.GetProfilePictureParams{Preview: true})
	if errors.Is(err, wa.ErrProfilePictureNotSet) || errors.Is(err, wa.ErrProfilePictureUnauthorized) || err == nil && info == nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return downloadPicture(ctx, mediaHTTPClient(), info.URL)
}

// The address comes from WhatsApp, but only its own hosts are contacted.
func downloadPicture(ctx context.Context, client *http.Client, url string) (string, error) {
	req, err := http.NewRequestWithContext(context.WithValue(ctx, mediaLimit{}, int64(maxPicture)), http.MethodGet, url, nil)
	if err != nil {
		return "", errAttachment
	}
	res, err := client.Do(req)
	if errors.Is(err, errAttachment) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", errAttachment
	}
	data, err := io.ReadAll(res.Body)
	var large *http.MaxBytesError
	if errors.As(err, &large) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	mime := http.DetectContentType(data)
	if mime != "image/jpeg" && mime != "image/png" {
		return "", nil
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}
