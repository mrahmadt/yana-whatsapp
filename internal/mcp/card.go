package mcp

import (
	"context"
	_ "embed"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	cardURI  = "ui://whatsapp/messages"
	cardMIME = "text/html;profile=mcp-app"
	// A host shows a card only up to a total size. Messages come first.
	maxPictures = 500_000
)

//go:embed card.html
var cardPage string

type cardInput struct {
	Chat   string `json:"chat,omitempty" jsonschema:"Exact chat ID; leave out for all chats"`
	Query  string `json:"query,omitempty" jsonschema:"Words to search for"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Default 20; maximum 50"`
	Offset int    `json:"offset,omitempty" jsonschema:"Zero-based offset up to 10000"`
}

func registerCard(s *sdk.Server) {
	// The page loads nothing, so it names no domains.
	ui := map[string]any{"csp": map[string]any{}}
	s.AddResource(&sdk.Resource{URI: cardURI, Name: "messages", MIMEType: cardMIME, Meta: sdk.Meta{"ui": ui}}, func(context.Context, *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: cardURI, MIMEType: cardMIME, Text: cardPage, Meta: sdk.Meta{"ui": ui}}}}, nil
	})
	spec := readTool("show_messages", "Show messages to the person as a card, in their original words, with names and pictures. Use it when the person asks to see, list or read messages. Give a chat ID, words to search for, both, or neither for the most recent messages. The card already shows the messages: do not repeat or translate them unless asked. To look something up for yourself, use the other tools.")
	spec.Meta = sdk.Meta{"ui": map[string]any{"resourceUri": cardURI}, "ui/resourceUri": cardURI}
	sdk.AddTool(s, spec, showMessages)
}

func showMessages(ctx context.Context, r *sdk.CallToolRequest, in cardInput) (*sdk.CallToolResult, any, error) {
	g, ok := r.Extra.TokenInfo.Extra["grant"].(grant)
	if !ok {
		return nil, nil, auth.ErrInvalidToken
	}
	p := page{Offset: in.Offset, Limit: in.Limit}
	if !p.valid() || p.Limit > 50 || (in.Chat != "" && !identifier(in.Chat)) || len(in.Query) > 512 {
		return nil, nil, invalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	messages, err := g.account.Messages(ctx, in.Chat, in.Query, "", p.Offset, p.Limit)
	out, err := data(messages, err)
	if err != nil {
		return nil, nil, err
	}
	var chats []string
	seen := make(map[string]bool)
	for _, m := range messages {
		if !seen[m.Chat] {
			seen[m.Chat] = true
			chats = append(chats, m.Chat)
		}
	}
	found, size := g.account.Pictures(ctx, chats), 0
	pictures := make(map[string]string)
	for _, chat := range chats {
		if url := found[chat]; url != "" && size+len(url) <= maxPictures {
			size += len(url)
			pictures[chat] = url
		}
	}
	// Only the card gets _meta. The model never sees the pictures.
	return &sdk.CallToolResult{Meta: sdk.Meta{"pictures": pictures}}, out, nil
}
