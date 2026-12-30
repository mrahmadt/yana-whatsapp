package session

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
	"go.mau.fi/whatsmeow/types"
)

func TestPicturesAreCachedAndBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &Account{active: true, online: true, messages: &store.Store{}}
		var calls atomic.Int32
		fetch := func(ctx context.Context, jid types.JID) (string, error) {
			calls.Add(1)
			switch jid.User {
			case "1":
				return "data:1", nil
			case "2":
				return "", nil
			case "3":
				return "", errors.New("temporary")
			}
			<-ctx.Done()
			return "", ctx.Err()
		}
		ask := func(want int32, users ...string) {
			t.Helper()
			calls.Store(0)
			var chats []string
			for _, user := range users {
				chats = append(chats, user+"@s.whatsapp.net")
			}
			start := time.Now()
			got := a.lookupPictures(t.Context(), chats, fetch)
			if len(got) != 1 || got["1@s.whatsapp.net"] != "data:1" || calls.Load() != want || time.Since(start) > picturesTimeout {
				t.Fatal(got, calls.Load(), time.Since(start))
			}
		}
		ask(3, "1", "2", "3")
		ask(1, "1", "2", "3")
		many := []string{"1"}
		for i := range 20 {
			many = append(many, strconv.Itoa(10+i))
		}
		ask(picturesPerCall, many...)
		time.Sleep(pictureFresh)
		ask(2, "1", "2")
		a.online = false
		ask(0, "1", "3")
	})
}

type pictureHost struct {
	status int
	body   []byte
	asked  int
}

func (h *pictureHost) RoundTrip(*http.Request) (*http.Response, error) {
	h.asked++
	return &http.Response{StatusCode: h.status, ContentLength: -1, Header: http.Header{"Location": {"https://pps.whatsapp.net/v/other"}}, Body: io.NopCloser(bytes.NewReader(h.body))}, nil
}

func TestDownloadPicture(t *testing.T) {
	jpeg := []byte("\xff\xd8\xff\xe0small")
	for name, tc := range map[string]struct {
		url    string
		status int
		body   []byte
		want   string
		fails  bool
		asked  int
	}{
		"jpeg":     {"https://pps.whatsapp.net/v/a.jpg?x=1", 200, jpeg, "data:image/jpeg;base64,", false, 1},
		"html":     {"https://pps.whatsapp.net/v/a.jpg", 200, []byte("<html>"), "", false, 1},
		"svg":      {"https://pps.whatsapp.net/v/a.jpg", 200, []byte("<svg onload=x>"), "", false, 1},
		"large":    {"https://pps.whatsapp.net/v/a.jpg", 200, append(jpeg, make([]byte, maxPicture)...), "", false, 1},
		"redirect": {"https://pps.whatsapp.net/v/a.jpg", 302, nil, "", true, 1},
		"missing":  {"https://pps.whatsapp.net/v/a.jpg", 404, jpeg, "", true, 1},
		"host":     {"https://whatsapp.net.evil.test/v/a.jpg", 200, jpeg, "", false, 0},
		"scheme":   {"http://pps.whatsapp.net/v/a.jpg", 200, jpeg, "", false, 0},
	} {
		host := &pictureHost{status: tc.status, body: tc.body}
		client := mediaHTTPClient()
		client.Transport = mediaTransport{host}
		got, err := downloadPicture(t.Context(), client, tc.url)
		if !strings.HasPrefix(got, tc.want) || (got == "") != (tc.want == "") || (err != nil) != tc.fails || host.asked != tc.asked {
			t.Errorf("%s: %q %v, asked %d", name, got, err, host.asked)
		}
	}
}
