package mcp

import (
	"context"
	"errors"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const findHelp = `Find a chat by the name of a person or group, or by phone number. Use it before you send to someone the person named.
- One exact match that is in the address book, or one exact group: use its chat.
- Several exact matches, only similar ones, or only a name with "~" (the name someone chose for themselves; anyone can choose any name): ask the person which one, and show each name and number.
- Nothing: say that it was not found and send nothing.`

func registerFind(s *sdk.Server) {
	type find struct {
		Query string `json:"query" jsonschema:"A name or a phone number"`
	}
	tool(s, readTool("find_chat", findHelp+"\n-"+phones), func(ctx context.Context, _ *sdk.CallToolRequest, g grant, in find) (any, error) {
		if strings.TrimSpace(in.Query) == "" || len(in.Query) > 256 {
			return nil, invalid
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		exact, similar, err := g.account.Find(ctx, in.Query)
		if err != nil {
			return nil, errors.New("WhatsApp data unavailable")
		}
		return data(map[string]any{"exact": exact, "similar": similar}, nil)
	})
}
