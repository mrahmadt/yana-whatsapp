package session

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	wa "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

func TestAttachmentEligibility(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	s, err := store.Bind(db, "alice", now)
	if err != nil {
		t.Fatal(err)
	}
	client := &wa.Client{Store: &wastore.Device{}}
	a := &Account{active: true, messages: s, device: &Device{client: client}}
	peer := types.NewJID("2", types.DefaultUserServer)
	jpeg := []byte("\xff\xd8\xfftest")
	img := &waE2E.ImageMessage{
		DirectPath: new("/v/t62.7118-24/test.enc?oh=abc&oe=123"),
		FileLength: new(uint64(len(jpeg))), MediaKey: bytes.Repeat([]byte{1}, 32),
		FileSHA256: bytes.Repeat([]byte{2}, 32), FileEncSHA256: bytes.Repeat([]byte{3}, 32),
		URL: new("https://evil.example/private"), JPEGThumbnail: []byte("secret"),
	}
	msg := &events.Message{Message: &waE2E.Message{ImageMessage: img}, Info: types.MessageInfo{
		MessageSource: types.MessageSource{Sender: peer, Chat: peer},
		ID:            "id", Timestamp: now,
	}}
	apply := func(want bool) {
		t.Helper()
		if err := ingest(t.Context(), client, s, msg, now); err != nil {
			t.Fatal(err)
		}
		d, err := s.Download(peer.String(), "id", now)
		if want && (err != nil || d.Path != img.GetDirectPath() || d.Kind != "image") || !want && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("download eligible=%t: %v", want, err)
		}
	}
	msg.IsViewOnce = true
	apply(false)
	msg.IsViewOnce = false
	img.FileLength = new(uint64(4<<20 + 1))
	apply(false)
	img.FileLength = new(uint64(len(jpeg)))
	path := img.DirectPath
	for _, bad := range []string{"//evil.test/path", "https://evil.test", "/v/../secret", "/v/%2f%2fevil", "/v/a\\b", "/v/a#fragment", "/admin/action"} {
		img.DirectPath = &bad
		apply(false)
	}
	img.DirectPath = path
	img.FileLength = new(uint64(4 << 20))
	if !validDownload(downloadInfo("image", img)) {
		t.Fatal("rejected the exact size limit")
	}
	img.FileLength = new(uint64(len(jpeg)))
	apply(true)
	if _, _, err := a.Attachment(t.Context(), peer.String(), "id"); !errors.Is(err, ErrOffline) {
		t.Fatalf("offline: %v", err)
	}
	a.online = true
	fetch := func(context.Context, store.Download) ([]byte, error) { return jpeg, nil }
	other := &Account{active: true, online: true, messages: s}
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	done := make(chan error, 2)
	for range 2 {
		go func() {
			_, _, err := a.attachment(t.Context(), peer.String(), "id", func(context.Context, store.Download) ([]byte, error) {
				started <- struct{}{}
				<-release
				return jpeg, nil
			})
			done <- err
		}()
	}
	<-started
	<-started
	_, _, busy := other.attachment(t.Context(), peer.String(), "id", fetch)
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if busy == nil {
		t.Fatal("third download accepted on another account")
	}
	mime, data, err := a.attachment(t.Context(), peer.String(), "id", fetch)
	if err != nil || mime != "image/jpeg" || !bytes.Equal(data, jpeg) {
		t.Fatalf("download: %q %v", mime, err)
	}
	for _, bad := range [][]byte{jpeg[:3], []byte("<html/>"), make([]byte, 4<<20+1)} {
		_, data, err := a.attachment(t.Context(), peer.String(), "id", func(context.Context, store.Download) ([]byte, error) { return bad, nil })
		if err == nil || data != nil {
			t.Fatal("accepted mismatched bytes")
		}
	}
	_, data, err = a.attachment(t.Context(), peer.String(), "id", func(context.Context, store.Download) ([]byte, error) {
		return jpeg, s.Revoke(peer.String(), "id", peer.String())
	})
	if err == nil || data != nil {
		t.Fatal("returned attachment revoked during download")
	}
}

type fakeMediaTransport struct{ calls int }

func (f *fakeMediaTransport) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls++
	return &http.Response{StatusCode: 200, ContentLength: -1, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", 128)))}, nil
}

func TestBoundedMediaTransport(t *testing.T) {
	base := &fakeMediaTransport{}
	tr := mediaTransport{base}
	ctx := context.WithValue(t.Context(), mediaLimit{}, int64(26))
	for _, url := range []string{"https://attacker.test/v/file", "http://mmg.whatsapp.net/v/file", "https://mmg.whatsapp.net.evil.test/v/file", "https://mmg.whatsapp.net:999/v/file"} {
		req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
		if _, err := tr.RoundTrip(req); err == nil || base.calls != 0 {
			t.Fatalf("unsafe request: %s", url)
		}
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://mmg.whatsapp.net/v/file", nil)
	if err := mediaHTTPClient().CheckRedirect(req, []*http.Request{req}); err != http.ErrUseLastResponse {
		t.Fatal("attachment redirects allowed")
	}
	res, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err == nil || len(data) > 26 {
		t.Fatal("oversized chunked response was not bounded")
	}
}

func TestAttachmentMIME(t *testing.T) {
	for _, tc := range []struct{ kind, header, want string }{
		{"image", "\x89PNG\r\n\x1a\n", "image/png"},
		{"sticker", "RIFF....WEBPVP", "image/webp"},
		{"image", "GIF89a", "image/gif"},
		{"audio", "OggS\x00", "audio/ogg"},
		{"audio", "ID3", "audio/mpeg"},
		{"audio", "RIFF....WAVE", "audio/wave"},
		{"video", "\x00\x00\x00\x10ftypmp42....", "video/mp4"},
		{"video", "\x1a\x45\xdf\xa3", "video/webm"},
		{"document", "%PDF-1.5", "application/pdf"},
		{"document", "<html>", ""},
		{"image", "%PDF-1.5", ""},
	} {
		if got := attachmentMIME(tc.kind, []byte(tc.header)); got != tc.want {
			t.Errorf("%s: got %q; want %q", tc.kind, got, tc.want)
		}
	}
}
