package mcp

import (
	"context"
	"encoding/json"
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

func (speechFixture) SpeechPending(store.Policy) (store.Jobs, error) {
	return store.Jobs{Jobs: []store.Job{}}, nil
}

func (speechFixture) SpeechInput(context.Context, store.Policy, store.Ref) ([]byte, error) {
	return []byte("audio"), nil
}

func (speechFixture) SpeechFinish(store.Policy, store.Ref, string, string) error { return nil }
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
