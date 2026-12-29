package session

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	wa "go.mau.fi/whatsmeow"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

const maxAttachment = 4 << 20

var errAttachment = errors.New("attachment unavailable")

// One connector process serves every account in the container.
var attachmentSlots = make(chan struct{}, 2)

var attachmentTypes = map[string]wa.MediaType{
	"image": wa.MediaImage, "sticker": wa.MediaImage, "video": wa.MediaVideo,
	"audio": wa.MediaAudio, "document": wa.MediaDocument,
}

type attachmentMessage interface {
	wa.DownloadableMessage
	GetFileLength() uint64
}

func downloadInfo(kind string, media attachmentMessage) store.Download {
	return store.Download{
		Kind: kind, Path: media.GetDirectPath(), Length: media.GetFileLength(),
		Key: media.GetMediaKey(), Hash: media.GetFileSHA256(), EncryptedHash: media.GetFileEncSHA256(),
	}
}

// Only relative CDN media paths. Never use the sender's URL or filename.
var mediaPath = regexp.MustCompile(`^/(?:v|o1/v|mms)/(?:[a-zA-Z0-9_-][a-zA-Z0-9_.-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9_.-]*(?:\?[a-zA-Z0-9_.~%&=+-]+)?$`)

func validDownload(d store.Download) bool {
	return attachmentTypes[d.Kind] != "" && d.Length > 0 && d.Length <= maxAttachment &&
		len(d.Key) == 32 && len(d.Hash) == 32 && len(d.EncryptedHash) == 32 &&
		!bytes.Equal(d.Hash, d.EncryptedHash) && len(d.Path) <= 4096 && mediaPath.MatchString(d.Path)
}

type mediaLimit struct{}
type mediaTransport struct{ base http.RoundTripper }

// Install once before connecting. Only attachment reads carry the limit;
// WhatsMeow's own history and app-state transfers have different sizes.
func configureMedia(client *wa.Client) {
	client.SetMediaHTTPClient(mediaHTTPClient())
}

func mediaHTTPClient() *http.Client {
	return &http.Client{
		Transport: mediaTransport{http.DefaultTransport},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if via[0].Context().Value(mediaLimit{}) != nil || len(via) >= 10 {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
}

func (tr mediaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	limit, bounded := req.Context().Value(mediaLimit{}).(int64)
	if !bounded {
		return tr.base.RoundTrip(req)
	}
	u := req.URL
	if req.Method != http.MethodGet || u.Scheme != "https" || u.User != nil ||
		u.Host != u.Hostname() || !strings.HasSuffix(u.Host, ".whatsapp.net") {
		return nil, errAttachment
	}
	res, err := tr.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if res.ContentLength > limit {
		res.Body.Close()
		return nil, errAttachment
	}
	res.Body = http.MaxBytesReader(nil, res.Body, limit)
	return res, nil
}

func (a *Account) Attachment(ctx context.Context, chat, id string) (mime string, data []byte, err error) {
	return a.attachment(ctx, chat, id, a.fetch)
}

func (a *Account) fetch(ctx context.Context, d store.Download) ([]byte, error) {
	// WhatsApp's encrypted file adds block padding and a 10-byte MAC.
	wireSize := int64(d.Length/16+1)*16 + 10
	ctx = context.WithValue(ctx, mediaLimit{}, wireSize)
	return a.device.client.DownloadMediaWithPath(ctx, d.Path, d.EncryptedHash, d.Hash, d.Key, attachmentTypes[d.Kind], "", false)
}

func (a *Account) attachment(ctx context.Context, chat, id string, fetch func(context.Context, store.Download) ([]byte, error)) (string, []byte, error) {
	kind, data, err := a.loadAttachment(ctx, chat, id, fetch, false)
	if err != nil && !errors.Is(err, ErrOffline) {
		return "", nil, errAttachment
	}
	return kind, data, err
}

type mediaFetch func(context.Context, store.Download) ([]byte, error)

func (a *Account) loadAttachment(ctx context.Context, chat, id string, fetch mediaFetch, speech bool) (string, []byte, error) {
	select {
	case attachmentSlots <- struct{}{}:
		defer func() { <-attachmentSlots }()
	default:
		return "", nil, errAttachment
	}
	s, err := a.access(true)
	if err != nil {
		return "", nil, err
	}
	d, err := s.Download(chat, id, time.Now())
	if err != nil {
		return "", nil, downloadError(err)
	}
	if !validDownload(d) {
		return "", nil, store.ErrInvalidAudio
	}
	data, err := fetch(ctx, d)
	if err != nil {
		return "", nil, downloadError(err)
	}
	if uint64(len(data)) != d.Length {
		return "", nil, store.ErrInvalidAudio
	}
	mime := attachmentMIME(d.Kind, data)
	// The speech converter performs its own Ogg/MP4 checks. Never expose
	// this relaxed sniffing path to ordinary attachment calls.
	if speech && d.Kind == "audio" && len(data) >= 12 && string(data[4:8]) == "ftyp" {
		mime = "audio/mp4"
	}
	if ctx.Err() != nil {
		return "", nil, ctx.Err()
	}
	if mime == "" {
		return "", nil, store.ErrInvalidAudio
	}
	// An account can disconnect or a message disappear during the transfer.
	current, err := a.access(true)
	if err != nil || current != s {
		return "", nil, ErrOffline
	}
	if _, err := s.Download(chat, id, time.Now()); err != nil {
		return "", nil, downloadError(err)
	}
	return mime, data, nil
}

func attachmentMIME(kind string, data []byte) string {
	mime := http.DetectContentType(data)
	switch kind {
	case "image", "sticker":
		switch mime {
		case "image/jpeg", "image/png", "image/webp", "image/gif":
			return mime
		}
	case "audio":
		switch mime {
		case "audio/mpeg", "audio/wave":
			return mime
		case "application/ogg":
			return "audio/ogg"
		}
	case "video":
		if mime == "video/mp4" || mime == "video/webm" {
			return mime
		}
	case "document":
		if mime == "application/pdf" {
			return mime
		}
	}
	return ""
}

func downloadError(err error) error {
	switch {
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, wa.ErrMediaDownloadFailedWith404), errors.Is(err, wa.ErrMediaDownloadFailedWith410):
		return store.ErrWithdrawn
	case errors.Is(err, wa.ErrInvalidMediaHMAC), errors.Is(err, wa.ErrInvalidMediaEncSHA256), errors.Is(err, wa.ErrInvalidMediaSHA256), errors.Is(err, wa.ErrFileLengthMismatch):
		return store.ErrInvalidAudio
	default:
		return err
	}
}
