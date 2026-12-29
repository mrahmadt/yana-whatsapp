package mcp

import (
	"context"
	"encoding/json"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"net/http"
	"strings"
)

// A distinct stateless MCP server prevents a status key from reaching any
// assistant tool or event method, including when requested directly by name.
func Monitor(tools http.Handler, authenticate func(*http.Request) (string, bool), state func(string) string) http.Handler {
	type accountKey struct{}
	server := sdk.NewServer(&sdk.Implementation{Name: "yana-whatsapp", Version: "1"}, &sdk.ServerOptions{
		SupportedProtocolVersions: []string{"2026-07-28"},
		SetCacheable:              func(_ context.Context, _ sdk.Request, c *sdk.Cacheable) { c.TTLMs = 0; c.CacheScope = "private" },
	})
	// The default resource error echoes the supplied URI in error.data.
	server.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			result, err := next(ctx, method, req)
			if method == "resources/read" && err != nil {
				return nil, &jsonrpc.Error{Code: sdk.CodeResourceNotFound, Message: "Resource not found"}
			}
			return result, err
		}
	})
	for _, uri := range []string{"yana://status", "yana://account/status", "yana://services", "yana://processing"} {
		server.AddResource(&sdk.Resource{URI: uri, Name: strings.TrimPrefix(uri, "yana://"), MIMEType: "application/json"}, func(ctx context.Context, r *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			id, _ := ctx.Value(accountKey{}).(string)
			if id == "" || r.Params.URI != uri {
				return nil, invalid
			}
			var payload map[string]any
			switch uri {
			case "yana://status":
				payload = map[string]any{"ready": true}
			case "yana://account/status":
				payload = map[string]any{"state": state(id)}
			case "yana://services":
				payload = map[string]any{"supported": []string{}, "granted": []string{}}
			case "yana://processing":
				payload = map[string]any{"pending": 0}
			}
			text, err := json.Marshal(payload)
			if err != nil {
				return nil, err
			}
			return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: uri, MIMEType: "application/json", Text: string(text)}}}, nil
		})
	}
	handler := http.MaxBytesHandler(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true}), 64<<10)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := authenticate(r); ok {
			handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), accountKey{}, id)))
			return
		}
		tools.ServeHTTP(w, r)
	})
}
