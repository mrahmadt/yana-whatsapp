package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCard(t *testing.T) {
	for _, version := range []string{"2025-11-25", "2026-07-28"} {
		t.Run(version, func(t *testing.T) {
			_, cs, _ := startVersion(t, nil, version)
			list, err := cs.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, tool := range list.Tools {
				if len(tool.Description) > 1024 {
					t.Error("the host cuts the description of", tool.Name)
				}
				view, _ := tool.Meta["ui"].(map[string]any)
				if tool.Name != "show_messages" {
					if view != nil {
						t.Error(tool.Name, "has a view")
					}
				} else if view["resourceUri"] != cardURI || tool.Meta["ui/resourceUri"] != cardURI {
					t.Error("no view", tool.Meta)
				}
			}
			page, err := cs.ReadResource(t.Context(), &sdk.ReadResourceParams{URI: cardURI})
			if err != nil || len(page.Contents) != 1 || page.Contents[0].MIMEType != "text/html;profile=mcp-app" || !strings.Contains(page.Contents[0].Text, "ui/initialize") {
				t.Fatal("no page", err)
			}
			for chat, want := range map[string]string{"chat1": "data:image/png;base64,picture", "large": "", "none": ""} {
				res, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: "show_messages", Arguments: map[string]any{"chat": chat, "query": "lunch"}})
				if err != nil || res.IsError {
					t.Fatal(res, err)
				}
				pictures, ok := res.Meta["pictures"].(map[string]any)
				if got, _ := pictures[chat].(string); !ok || got != want || pictures["other"] != nil {
					t.Error("pictures", pictures)
				}
				text := res.Content[0].(*sdk.TextContent).Text
				raw, _ := json.Marshal(res.StructuredContent)
				for _, part := range []string{text, string(raw)} {
					if strings.Contains(part, "picture") || !strings.Contains(part, `"chat_name":"Sara"`) || !strings.Contains(part, `"duration_ms":20`) || !strings.Contains(part, "lunch") {
						t.Error(part)
					}
				}
			}
			call(t, cs, "show_messages", map[string]any{"limit": 51}, true)
			call(t, cs, "show_messages", map[string]any{"since": "today"}, true)
			for since, want := range map[string]bool{"2026-12-30T08:32:00+03:00": true, "2026-12-30T08:33:00+03:00": false} {
				res, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: "show_messages", Arguments: map[string]any{"query": "lunch", "since": since}})
				if err != nil || res.IsError || strings.Contains(res.Content[0].(*sdk.TextContent).Text, "lunch") != want {
					t.Error(since, res, err)
				}
			}
		})
	}
}
