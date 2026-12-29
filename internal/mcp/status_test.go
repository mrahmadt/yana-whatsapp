package mcp

import (
	"encoding/json"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMonitorResources(t *testing.T) {
	server := httptest.NewServer(Monitor(http.NotFoundHandler(), func(r *http.Request) (string, bool) { return "work", r.Header.Get("Authorization") == "Bearer A" }, func(id string) string {
		if id != "work" {
			t.Fatal("account")
		}
		return "disconnected"
	}))
	defer server.Close()
	ctx := t.Context()
	c, err := sdk.NewClient(&sdk.Implementation{Name: "monitor", Version: "1"}, nil).Connect(ctx, &sdk.StreamableClientTransport{Endpoint: server.URL, HTTPClient: &http.Client{Transport: bearer("A")}}, &sdk.ClientSessionOptions{ProtocolVersion: "2026-07-28"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	list, err := c.ListResources(ctx, nil)
	if err != nil || len(list.Resources) != 4 || list.CacheScope != "private" || list.TTLMs != 0 {
		t.Fatal("list", list, err)
	}
	for uri, want := range map[string]string{"yana://account/status": `{"state":"disconnected"}`, "yana://status": `{"ready":true}`, "yana://services": `{"granted":[],"supported":[]}`, "yana://processing": `{"pending":0}`} {
		result, err := c.ReadResource(ctx, &sdk.ReadResourceParams{URI: uri})
		if err != nil || result.CacheScope != "private" || len(result.Contents) != 1 || result.Contents[0].Text != want {
			t.Fatal(uri, result, err)
		}
	}
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}},"uri":"yana://account/status?account=b"}}`))
	req.Header.Set("Authorization", "Bearer A")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "resources/read")
	req.Header.Set("Mcp-Name", "yana://account/status?account=b")
	w := httptest.NewRecorder()
	server.Config.Handler.ServeHTTP(w, req)
	var reply struct {
		Error struct {
			Code    int64
			Message string
			Data    json.RawMessage
		}
	}
	if json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Error.Message != "Resource not found" || len(reply.Error.Data) != 0 || reply.Error.Code != sdk.CodeResourceNotFound {
		t.Fatal("expected resource error without data", w.Body.String())
	}
	if _, err = c.CallTool(ctx, &sdk.CallToolParams{Name: "recent_messages"}); err == nil {
		t.Fatal("tool access")
	}
}
