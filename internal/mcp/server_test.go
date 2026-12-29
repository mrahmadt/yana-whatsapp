package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

type fixture struct {
	head            atomic.Int32
	revoked         atomic.Bool
	revokeAfterPOST atomic.Bool
	previewCount    atomic.Int32
	writes          chan [3]string
}

func (*fixture) Identity() string { return "owner" }
func (*fixture) Attachment(_ context.Context, chat, id string) (string, []byte, error) {
	if chat != "chat1" {
		return "", nil, errors.New("wrong chat")
	}
	switch id {
	case "image":
		return "image/png", []byte{0, 255}, nil
	case "audio":
		return "audio/ogg; codecs=opus", []byte{1, 2}, nil
	case "file":
		return "application/pdf", []byte{3, 4}, nil
	case "max":
		return "application/octet-stream", make([]byte, 4<<20), nil
	case "large":
		return "application/octet-stream", make([]byte, (4<<20)+1), nil
	default:
		return "", nil, errors.New("private failure")
	}
}
func (*fixture) Status() map[string]any { return map[string]any{"connected": true} }
func (*fixture) Messages(chat, query, around string, offset, limit int) ([]store.Message, error) {
	return []store.Message{{Chat: chat, ID: around, Text: query}}, nil
}
func (*fixture) Directory(_ context.Context, groups bool, offset, limit int) (map[string]string, error) {
	return map[string]string{"id": "untrusted name"}, nil
}

const originalQuote = "original\n\"text\""

func (f *fixture) Preview(_ context.Context, chat, id string, mark bool) (string, string, error) {
	n := f.previewCount.Add(1)
	if chat != "chat1" || (mark && id != "m2") || (!mark && id == "m2") {
		return "", "", errors.New("private recipient error")
	}
	name := "Display  \"Name\""
	if mark || id == "" {
		return name, "", nil
	}
	if id == "edited" && n > 1 {
		return name, "changed", nil
	}
	return name, originalQuote, nil
}

func (f *fixture) Send(_ context.Context, chat, text, reply, quote string) (string, error) {
	f.writes <- [3]string{chat, text, reply}
	if reply != "" && quote != originalQuote {
		return "", errors.New("missing approved quote")
	}
	if text == "ambiguous" {
		return "", errors.New("private failure")
	}
	return "sent", nil
}
func (f *fixture) MarkRead(_ context.Context, chat, id string) error {
	f.writes <- [3]string{chat, "", id}
	return nil
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func start(t *testing.T, opts *sdk.ClientOptions) (*fixture, *sdk.ClientSession, string) {
	return startVersion(t, opts, "2025-11-25")
}

func startVersion(t *testing.T, opts *sdk.ClientOptions, version string) (*fixture, *sdk.ClientSession, string) {
	t.Helper()
	f := &fixture{writes: make(chan [3]string, 16)}
	s := httptest.NewServer(New(func(r *http.Request) (string, bool) {
		h := r.Header.Get("Authorization")
		ok := h == "Bearer B" || (h == "Bearer A" && !f.revoked.Load())
		if r.Method == http.MethodPost && f.revokeAfterPOST.Swap(false) {
			f.revoked.Store(true)
		}
		return "same-account", ok
	}, func(id string) Account {
		if id == "same-account" {
			return f
		}
		return nil
	}))
	t.Cleanup(s.Close)
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, opts)
	cs, err := client.Connect(t.Context(), &sdk.StreamableClientTransport{Endpoint: s.URL, HTTPClient: &http.Client{Transport: bearer("A")}}, &sdk.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return f, cs, s.URL
}

func TestModernConfirmation(t *testing.T) {
	opts := &sdk.ClientOptions{MultiRoundTrip: &sdk.MultiRoundTripOptions{Disabled: true}}
	f, cs, url := startVersion(t, opts, "2026-07-28")
	if cs.ID() != "" {
		t.Fatal("expected stateless modern MCP")
	}
	send := func(client *sdk.ClientSession, text, state string) *sdk.CallToolResult {
		t.Helper()
		p := &sdk.CallToolParams{Name: "send_text", Arguments: map[string]any{"chat": "chat1", "text": text}, RequestState: state}
		if state != "" {
			p.InputResponses = sdk.InputResponseMap{"approval": &sdk.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}}
		}
		result, err := client.CallTool(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	ask := func() string {
		r := send(cs, "hello", "")
		form, ok := r.InputRequests["approval"].(*sdk.ElicitParams)
		if !ok || !r.NeedsInput() || r.RequestState == "" || !strings.Contains(form.Message, "hello") || !strings.Contains(form.Message, "chat1") {
			t.Fatal("missing exact approval")
		}
		return r.RequestState
	}
	b, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, opts).Connect(t.Context(), &sdk.StreamableClientTransport{Endpoint: url, HTTPClient: &http.Client{Transport: bearer("B")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if !send(b, "hello", ask()).IsError || !send(cs, "different", ask()).IsError || !send(cs, "hello", "unknown").IsError || len(f.writes) != 0 {
		t.Fatal("invalid approval used")
	}
	declined := ask()
	res, err := cs.CallTool(t.Context(), &sdk.CallToolParams{
		Name: "send_text", Arguments: map[string]any{"chat": "chat1", "text": "hello"}, RequestState: declined,
		InputResponses: sdk.InputResponseMap{"approval": &sdk.ElicitResult{Action: "decline"}},
	})
	if err != nil || !res.IsError || !send(cs, "hello", declined).IsError || len(f.writes) != 0 {
		t.Fatal("declined approval reused")
	}
	state := ask()
	if send(cs, "hello", state).IsError || !send(cs, "hello", state).IsError || len(f.writes) != 1 {
		t.Fatal("one-use approval failed")
	}
}

func call(t *testing.T, cs *sdk.ClientSession, name string, args map[string]any, wantErr bool) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if res.IsError != wantErr || (!wantErr && res.StructuredContent == nil) {
		t.Fatalf("%s: %s", name, raw)
	}
	return string(raw)
}

func TestRevokedBeforeApprovedWrite(t *testing.T) {
	var f *fixture
	ready := make(chan struct{})
	opts := &sdk.ClientOptions{ElicitationHandler: func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
		<-ready
		// Admit the form response over HTTP, then revoke before the tool resumes.
		f.revokeAfterPOST.Store(true)
		return &sdk.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}}
	f, cs, _ := start(t, opts)
	close(ready)
	call(t, cs, "mark_read", map[string]any{"chat": "chat1", "id": "m2"}, true)
	if !f.revoked.Load() || len(f.writes) != 0 {
		t.Fatal("grant not checked after confirmation")
	}
	f.revoked.Store(false)
}

func TestGrantIsolation(t *testing.T) {
	f, cs, url := start(t, nil)
	if cs.ID() == "" {
		t.Fatal("missing stateful session")
	}
	call(t, cs, "status", map[string]any{}, false)
	for _, tc := range []struct {
		token string
		code  int
	}{{"B", 403}, {"A", 401}} {
		if tc.token == "A" {
			f.revoked.Store(true)
		}
		req, _ := http.NewRequest("DELETE", url, nil)
		req.Header.Set("Mcp-Session-Id", cs.ID())
		res, err := (&http.Client{Transport: bearer(tc.token)}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.code {
			t.Fatalf("token %s: %d", tc.token, res.StatusCode)
		}
	}
	f.revoked.Store(false)
	call(t, cs, "status", map[string]any{}, false)
}

func TestReadsAndMissingApproval(t *testing.T) {
	f, cs, _ := start(t, nil)
	for name, args := range map[string]map[string]any{
		"recent_messages": {}, "chat_history": {"chat": "chat1"}, "search_messages": {"query": "needle"},
		"message_context": {"chat": "chat1", "id": "m1"}, "contacts": {}, "groups": {},
	} {
		if !strings.Contains(call(t, cs, name, args, false), "untrusted") {
			t.Fatal(name)
		}
	}
	for _, args := range []map[string]any{{"account": "other"}, {"limit": 101}, {"offset": -1}} {
		call(t, cs, "recent_messages", args, true)
	}
	call(t, cs, "send_text", map[string]any{"chat": "chat1", "text": "test"}, true)
	if len(f.writes) != 0 {
		t.Fatal("sent without elicitation")
	}
}

func TestDiscoveryHints(t *testing.T) {
	_, cs, _ := start(t, nil)
	list, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 10 {
		t.Errorf("got %d tools", len(list.Tools))
	}
	for _, tool := range list.Tools {
		read := tool.Name != "mark_read" && tool.Name != "send_text"
		if (tool.Annotations != nil && tool.Annotations.ReadOnlyHint) != read {
			t.Errorf("%s: expected readOnlyHint=%t", tool.Name, read)
		}
	}
}

func TestAttachmentContent(t *testing.T) {
	_, cs, _ := start(t, nil)
	for _, id := range []string{"image", "audio", "file", "max", "large", "missing"} {
		t.Run(id, func(t *testing.T) {
			res, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: "attachment", Arguments: map[string]any{"chat": "chat1", "id": id}})
			if err != nil {
				t.Fatal(err)
			}
			if id == "large" || id == "missing" {
				raw, _ := json.Marshal(res)
				if !res.IsError || len(raw) > 512 || bytes.Contains(raw, []byte("private failure")) {
					t.Fatal("expected a safe error")
				}
				return
			}
			if res.IsError || len(res.Content) != 1 || res.StructuredContent != nil {
				t.Fatal("expected a single binary content block")
			}
			switch id {
			case "image":
				c, ok := res.Content[0].(*sdk.ImageContent)
				if !ok || c.MIMEType != "image/png" || !bytes.Equal(c.Data, []byte{0, 255}) {
					t.Fatal("wrong image")
				}
			case "audio":
				c, ok := res.Content[0].(*sdk.AudioContent)
				if !ok || c.MIMEType != "audio/ogg" || !bytes.Equal(c.Data, []byte{1, 2}) {
					t.Fatal("wrong audio")
				}
			default:
				c, ok := res.Content[0].(*sdk.EmbeddedResource)
				if !ok || c.Resource == nil || c.Resource.URI == "" || c.Resource.Text != "" {
					t.Fatal("wrong resource")
				}
				if id == "file" && (c.Resource.MIMEType != "application/pdf" || !bytes.Equal(c.Resource.Blob, []byte{3, 4})) {
					t.Fatal("wrong file")
				}
				if id == "max" && len(c.Resource.Blob) != 4<<20 {
					t.Fatal("wrong size")
				}
			}
		})
	}
}

func TestEveryWriteRequiresFreshApproval(t *testing.T) {
	prompts := make(chan string, 10)
	answers := make(chan *sdk.ElicitResult, 10)
	f, cs, _ := start(t, &sdk.ClientOptions{ElicitationHandler: func(ctx context.Context, r *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
		if r.Params.Mode != "form" || r.Params.RequestedSchema == nil {
			return nil, errors.New("expected form")
		}
		prompts <- r.Params.Message
		return <-answers, nil
	}})
	accept := &sdk.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}
	args := map[string]any{"chat": "chat1", "text": "exact text", "reply_id": "m1"}
	for _, answer := range []*sdk.ElicitResult{accept, {Action: "decline"}, {Action: "accept", Content: map[string]any{"confirm": false}}, {Action: "accept"}} {
		answers <- answer
		call(t, cs, "send_text", args, answer != accept)
		if len(prompts) != 1 {
			t.Fatal("expected fresh prompt")
		}
		msg := <-prompts
		for _, part := range []string{"owner", "chat1", "exact text", "m1", `Display\u0020\u0020\"Name\"`, `original\n\"text\"`} {
			if !strings.Contains(msg, part) {
				t.Fatal(msg)
			}
		}
	}
	if len(f.writes) != 1 || <-f.writes != [3]string{"chat1", "exact text", "m1"} {
		t.Fatal("unexpected send")
	}
	answers <- accept
	call(t, cs, "mark_read", map[string]any{"chat": "chat1", "id": "m2"}, false)
	if len(prompts) != 1 || !strings.Contains(<-prompts, "m2") || len(f.writes) != 1 || <-f.writes != [3]string{"chat1", "", "m2"} {
		t.Fatal("unexpected mark read")
	}
	answers <- accept
	result := call(t, cs, "send_text", map[string]any{"chat": "chat1", "text": "ambiguous"}, true)
	if len(f.writes) != 1 || strings.Contains(result, "private failure") {
		t.Fatal(result)
	}
}

func TestWritePreflight(t *testing.T) {
	var prompts atomic.Int32
	f, cs, _ := start(t, &sdk.ClientOptions{ElicitationHandler: func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
		prompts.Add(1)
		return &sdk.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	call(t, cs, "send_text", map[string]any{"chat": "chat1", "reply_id": "edited", "text": "reply"}, true)
	if prompts.Load() != 1 || f.previewCount.Load() != 2 || len(f.writes) != 0 {
		t.Fatal("changed quote must stop an approved reply")
	}
	for name, args := range map[string]map[string]any{
		"send_text": {"chat": "unknown", "text": "hello"},
		"mark_read": {"chat": "unknown", "id": "m2"},
	} {
		result := call(t, cs, name, args, true)
		if prompts.Load() != 1 || len(f.writes) != 0 || strings.Contains(result, "private recipient error") {
			t.Fatalf("%s: invalid recipient prompted, wrote or leaked private error", name)
		}
	}
}

func TestNoTruncatedApproval(t *testing.T) {
	f, cs, _ := start(t, &sdk.ClientOptions{ElicitationHandler: func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
		return &sdk.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	call(t, cs, "send_text", map[string]any{"chat": "chat1", "text": strings.Repeat("x", 1990)}, true)
	if len(f.writes) > 0 {
		t.Fatal("sent without showing all text")
	}
}
