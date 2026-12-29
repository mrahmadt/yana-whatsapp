package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/mrahmadt/yana-whatsapp/internal/auth"
	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

type speechFixture struct{}

func (speechFixture) SpeechChoices(context.Context, string, string) (store.ChoicePage, error) {
	return store.ChoicePage{Items: []store.Choice{{ID: "src", Label: "chat", Chat: "hidden", SentAt: 1, DurationMS: 2, Revision: "r"}}}, nil
}

func (speechFixture) SpeechPending(_ store.Policy, cursor string) (store.Jobs, error) {
	return store.Jobs{Jobs: []store.Job{}, HasMore: cursor == "last-job"}, nil
}

func (speechFixture) SpeechInput(_ context.Context, _ store.Policy, ref store.Ref) ([]byte, error) {
	switch ref.ID {
	case "gone":
		return nil, store.ErrWithdrawn
	case "invalid":
		return nil, store.ErrInvalidAudio
	case "temporary":
		return nil, errors.New("network")
	}
	return []byte("audio"), nil
}

func (speechFixture) SpeechFinish(_ store.Policy, r store.Ref, _ string, _ string) error {
	switch r.ID {
	case "gone":
		return store.ErrWithdrawn
	case "temporary":
		return errors.New("storage")
	}
	return nil
}

func TestSeparateServiceTools(t *testing.T) {
	ctx := t.Context()
	normal := New(func(r *http.Request) (string, bool) { return "id", r.Header.Get("Authorization") == "Bearer ordinary" }, func(string) Account { return &fixture{} })
	server := httptest.NewServer(Services(normal, func(r *http.Request) (auth.ServiceGrant, bool) {
		key := r.Header.Get("Authorization")
		return auth.ServiceGrant{Client: "id", Picker: key == "Bearer picker", Guard: func(f func() error) error { return f() }}, key == "Bearer picker" || key == "Bearer worker"
	}, func(id string) SpeechAccount {
		if id != "id" {
			return nil
		}
		return speechFixture{}
	}))
	defer server.Close()
	for _, key := range []string{"ordinary", "picker", "worker"} {
		c, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, &sdk.StreamableClientTransport{Endpoint: server.URL, HTTPClient: &http.Client{Transport: bearer(key)}}, &sdk.ClientSessionOptions{ProtocolVersion: "2026-07-28"})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		list, err := c.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if key == "worker" {
			checkSpeechOutcomes(t, c)
		}
		seen := map[string]bool{}
		for _, tool := range list.Tools {
			seen[tool.Name] = true
		}
		for name, args := range map[string]map[string]any{"service_choices": {"kind": "notes"}, "service_pending": {}, "service_input": {"id": "j", "revision": "r"}, "service_finish": {"id": "j", "revision": "r", "status": "invalid"}, "status": {}, "service_activate": {}} {
			allowed := key == "ordinary" && name == "status" || key == "picker" && name == "service_choices" || key == "worker" && (name == "service_pending" || name == "service_input" || name == "service_finish")
			r, err := c.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
			if seen[name] != allowed || (err == nil && !r.IsError) != allowed {
				t.Fatal(key, name, r, err)
			}
			if !allowed || key == "ordinary" {
				continue
			}
			if name == "service_input" {
				if len(r.Content) != 1 || r.Content[0].(*sdk.AudioContent).MIMEType != "audio/mp4" {
					t.Fatal(r)
				}
				continue
			}
			b, _ := json.Marshal(r.StructuredContent)
			if r.StructuredContent == nil || strings.Contains(string(b), "hidden") {
				t.Fatal(name, string(b))
			}
		}
	}
}

func checkSpeechOutcomes(t *testing.T, c *sdk.ClientSession) {
	t.Helper()
	page, err := c.CallTool(t.Context(), &sdk.CallToolParams{Name: "service_pending", Arguments: map[string]any{"cursor": "last-job"}})
	if err != nil || page.IsError {
		t.Fatal("cursor request", err)
	}
	encoded, _ := json.Marshal(page.StructuredContent)
	if string(encoded) != `{"hasMore":true,"jobs":[]}` {
		t.Fatal(string(encoded))
	}
	escaped := strings.Repeat("\x01", 65536)
	for _, tc := range []struct{ name, id, text, want string }{
		{"service_input", "gone", "", `{"status":"unavailable"}`},
		{"service_input", "invalid", "", `{"status":"invalid"}`},
		{"service_input", "temporary", "", ""},
		{"service_finish", "gone", "text", `{"accepted":false}`},
		{"service_finish", "temporary", "text", ""},
		{"service_finish", "ok", escaped, `{"accepted":true}`},
		{"service_finish", "ok", escaped + "x", ""},
	} {
		args := map[string]any{"id": tc.id, "revision": "r"}
		if tc.text != "" {
			args["status"] = "completed"
			args["text"] = tc.text
		}
		r, err := c.CallTool(t.Context(), &sdk.CallToolParams{Name: tc.name, Arguments: args})
		if err != nil {
			t.Fatal(tc.name, tc.id, err)
		}
		b, _ := json.Marshal(r.StructuredContent)
		if tc.want == "" {
			if !r.IsError || r.StructuredContent != nil {
				t.Fatal("expected tool error", tc.id, string(b))
			}
		} else if r.IsError || string(b) != tc.want || len(r.Content) != 0 {
			t.Fatal(tc.name, tc.id, string(b), r.IsError)
		}
	}
}
