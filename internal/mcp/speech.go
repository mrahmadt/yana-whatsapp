package mcp

import (
	"context"
	"errors"
	"net/http"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/mrahmadt/yana-whatsapp/internal/auth"
	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

type SpeechAccount interface {
	SpeechChoices(context.Context, string, string) (store.ChoicePage, error)
	SpeechPending(store.Policy, string) (store.Jobs, error)
	SpeechInput(context.Context, store.Policy, store.Ref) ([]byte, error)
	SpeechFinish(store.Policy, store.Ref, string, string) error
}

type serviceKey struct{}
type serviceAccess struct {
	auth.ServiceGrant
	account SpeechAccount
}

var serviceError = errors.New("speech service unavailable")

// Two independent stateless servers keep even direct calls to unlisted tools
// outside the credential's authority. No service server accepts a normal key.
func Services(next http.Handler, authenticate func(*http.Request) (auth.ServiceGrant, bool), lookup func(string) SpeechAccount) http.Handler {
	server := func() *sdk.Server {
		return sdk.NewServer(&sdk.Implementation{Name: "yana-whatsapp", Version: "1"}, &sdk.ServerOptions{
			SupportedProtocolVersions: []string{"2026-07-28"}, SetCacheable: func(_ context.Context, _ sdk.Request, c *sdk.Cacheable) { c.TTLMs = 0; c.CacheScope = "private" },
		})
	}
	picker, worker := server(), server()
	type choices struct {
		Kind   string `json:"kind"`
		Cursor string `json:"cursor,omitempty"`
	}
	serviceTool(picker, "service_choices", func(ctx context.Context, g serviceAccess, in choices) (any, error) {
		if in.Kind != "rooms" && in.Kind != "notes" || len(in.Cursor) > 512 {
			return nil, invalid
		}
		return g.account.SpeechChoices(ctx, in.Kind, in.Cursor)
	})
	type pending struct {
		Cursor *string `json:"cursor,omitempty"`
	}
	serviceTool(worker, "service_pending", func(_ context.Context, g serviceAccess, in pending) (any, error) {
		var cursor string
		if in.Cursor != nil {
			cursor = *in.Cursor
			if len(cursor) == 0 || len(cursor) > 512 {
				return nil, invalid
			}
		}
		return g.account.SpeechPending(g.Policy, cursor)
	})
	serviceTool(worker, "service_input", func(ctx context.Context, g serviceAccess, in store.Ref) (any, error) {
		if !validRef(in) {
			return nil, invalid
		}
		b, err := g.account.SpeechInput(ctx, g.Policy, in)
		if errors.Is(err, store.ErrWithdrawn) {
			return map[string]string{"status": "unavailable"}, nil
		}
		if errors.Is(err, store.ErrInvalidAudio) {
			return map[string]string{"status": "invalid"}, nil
		}
		if err != nil || len(b) == 0 || len(b) > 4<<20 {
			return nil, serviceError
		}
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.AudioContent{MIMEType: "audio/mp4", Data: b}}}, nil
	})
	type finish struct {
		store.Ref
		Status string `json:"status"`
		Text   string `json:"text,omitempty"`
	}
	serviceTool(worker, "service_finish", func(_ context.Context, g serviceAccess, in finish) (any, error) {
		if !validRef(in.Ref) || len(in.Text) > 65536 {
			return nil, invalid
		}
		err := g.Guard(func() error { return g.account.SpeechFinish(g.Policy, in.Ref, in.Status, in.Text) })
		if errors.Is(err, store.ErrWithdrawn) {
			return map[string]bool{"accepted": false}, nil
		}
		return map[string]bool{"accepted": true}, err
	})
	handler := http.MaxBytesHandler(sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		if r.Context().Value(serviceKey{}).(serviceAccess).Picker {
			return picker
		}
		return worker
	}, &sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true}), 512<<10)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g, ok := authenticate(r)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		a := lookup(g.Client)
		if a == nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), serviceKey{}, serviceAccess{g, a})))
	})
}

func validRef(r store.Ref) bool {
	return len(r.ID) > 0 && len(r.ID) <= 512 && len(r.Revision) > 0 && len(r.Revision) <= 512
}

func serviceTool[T any](s *sdk.Server, name string, run func(context.Context, serviceAccess, T) (any, error)) {
	sdk.AddTool(s, &sdk.Tool{Name: name}, func(ctx context.Context, _ *sdk.CallToolRequest, in T) (*sdk.CallToolResult, any, error) {
		g, ok := ctx.Value(serviceKey{}).(serviceAccess)
		if !ok || g.Guard(ctx.Err) != nil {
			return nil, nil, serviceError
		}
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		out, err := run(ctx, g, in)
		// A long media transfer or name lookup may outlive the grant.
		if err != nil || g.Guard(ctx.Err) != nil {
			return nil, nil, serviceError
		}
		if result, ok := out.(*sdk.CallToolResult); ok {
			return result, nil, nil
		}
		return &sdk.CallToolResult{StructuredContent: out, Content: []sdk.Content{}}, nil, nil
	})
}
