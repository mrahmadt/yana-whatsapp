package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

const arrival = "message.received"

type object = map[string]any
type eventParams struct {
	sdk.ParamsBase
	Name      string            `json:"name"`
	Arguments map[string]string `json:"arguments"`
	Cursor    *string           `json:"cursor"`
	MaxEvents int               `json:"maxEvents"`
	MaxAge    *int64            `json:"maxAgeMs"`
}
type eventResult struct {
	sdk.ResultBase
	Type      string   `json:"resultType"`
	Events    []object `json:"events"`
	Cursor    string   `json:"cursor,omitempty"`
	More      bool     `json:"hasMore,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
}

func registerEvents(s *sdk.Server) {
	if err := sdk.AddReceivingCustomMethod(s, "events/list", func(context.Context, *sdk.ServerSession, *sdk.ParamsBase) (*eventResult, error) {
		return &eventResult{Type: "complete", Events: []object{{
			"name": arrival, "delivery": []string{"poll", "push"},
			"inputSchema":   object{"type": "object", "additionalProperties": false, "properties": object{"chat": object{"type": "string", "minLength": 1, "maxLength": 256}}},
			"payloadSchema": object{"type": "object"},
		}}}, nil
	}); err != nil {
		panic(err)
	}
	if err := sdk.AddReceivingCustomMethod(s, "events/poll", poll); err != nil {
		panic(err)
	}
}

type position struct {
	scope string
	start time.Time
	seq   int64
}

func (p position) cursor() string { return fmt.Sprintf("%s:%d:%d", p.scope, p.start.UnixNano(), p.seq) }
func resume(g grant, params *eventParams) (position, bool, error) {
	chat := params.Arguments["chat"]
	if params.Name != arrival || len(params.Arguments) > 0 && (len(params.Arguments) != 1 || !identifier(chat)) || params.MaxEvents < 0 || params.MaxAge != nil && *params.MaxAge < 0 {
		return position{}, false, invalid
	}
	identity := g.account.Identity()
	if identity == "" || !g.valid() {
		return position{}, false, auth.ErrInvalidToken
	}
	since, head, err := g.account.EventHead()
	if err != nil {
		return position{}, false, err
	}
	scope := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", identity, since.UnixNano(), chat)))
	p := position{scope: fmt.Sprintf("%x", scope[:16]), start: time.Now(), seq: head}
	if params.Cursor != nil {
		fields := strings.Split(*params.Cursor, ":")
		if len(fields) == 3 && fields[0] == p.scope {
			at, e := strconv.ParseInt(fields[1], 10, 64)
			seq, f := strconv.ParseInt(fields[2], 10, 64)
			if e == nil && f == nil && at >= since.UnixNano() && at <= p.start.UnixNano() && seq >= 0 && seq <= head {
				p.start = time.Unix(0, at)
				p.seq = seq
				if params.MaxAge != nil && *params.MaxAge < time.Since(p.start).Milliseconds() {
					p.start = time.Now().Add(-time.Duration(*params.MaxAge) * time.Millisecond)
				}
				return p, false, nil
			}
		}
	}
	return p, params.Cursor != nil, nil
}

func occurrence(item store.Delivery) object {
	data := object{"chat": item.Chat, "id": item.ID, "sender": item.Sender, "text": item.Text, "untrusted_data": true}
	if item.Attachment != "" {
		data["attachment"] = item.Attachment
	}
	for key, value := range map[string]string{"chat_name": item.ChatName, "chat_phone": item.ChatPhone, "sender_name": item.SenderName, "sender_phone": item.SenderPhone} {
		if value != "" {
			data[key] = value
		}
	}
	if len(item.Text) > 3000 {
		end := 3000
		for end > 3000-utf8.UTFMax+1 && !utf8.RuneStart(item.Text[end]) {
			end--
		}
		data["text"] = item.Text[:end]
		data["truncated"] = true
	}
	return object{"eventId": fmt.Sprintf("%x", sha256.Sum256([]byte(item.Chat+"\x00"+item.ID))), "name": arrival, "timestamp": item.Sent.UTC().Format(time.RFC3339Nano), "data": data}
}
func poll(ctx context.Context, _ *sdk.ServerSession, params *eventParams) (*eventResult, error) {
	g := auth.TokenInfoFromContext(ctx).Extra["grant"].(grant)
	p, gap, err := resume(g, params)
	if err != nil {
		return nil, err
	}
	result := &eventResult{Type: "complete", Events: []object{}, Cursor: p.cursor(), Truncated: gap}
	if params.Cursor == nil || gap {
		return result, nil
	}
	limit := params.MaxEvents
	if limit == 0 || limit > 25 {
		limit = 25
	}
	batch, err := g.account.After(ctx, p.seq, p.start, params.Arguments["chat"], limit)
	if err != nil {
		return nil, err
	}
	used := 0
	for _, item := range batch.Items {
		event := occurrence(item)
		raw, _ := json.Marshal(event)
		used += len(raw)
		if used > 180000 {
			result.More = true
			return result, nil
		}
		result.Events = append(result.Events, event)
		p.seq = item.Seq
		result.Cursor = p.cursor()
	}
	p.seq = batch.End
	result.Cursor = p.cursor()
	result.More = batch.More
	return result, nil
}

// The SDK handles ordinary RPCs. The beta stream uses request-scoped SSE
// notifications with the JSON-RPC request ID as the subscription ID.
func serveEvents(w http.ResponseWriter, r *http.Request) {
	var msg struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  eventParams     `json:"params"`
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil || r.Method != "POST" || json.Unmarshal(raw, &msg) != nil || msg.JSONRPC != "2.0" || msg.Method != "events/stream" || len(msg.ID) == 0 || string(msg.ID) == "null" || msg.Params.Meta["io.modelcontextprotocol/protocolVersion"] != "2026-07-28" {
		w.WriteHeader(400)
		return
	}
	g := auth.TokenInfoFromContext(r.Context()).Extra["grant"].(grant)
	p, gap, err := resume(g, &msg.Params)
	if err != nil {
		w.WriteHeader(400)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	writer := http.NewResponseController(w)
	frame := func(kind string, fields object) bool {
		fields["_meta"] = object{"io.modelcontextprotocol/subscriptionId": msg.ID}
		fields["cursor"] = p.cursor()
		data, _ := json.Marshal(object{"jsonrpc": "2.0", "method": "notifications/events/" + kind, "params": fields})
		writer.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
		return err == nil && writer.Flush() == nil
	}
	if !frame("active", object{"heartbeatMs": 15000, "truncated": gap}) {
		return
	}
	last := time.Now()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for g.valid() {
		batch, err := g.account.After(r.Context(), p.seq, p.start, msg.Params.Arguments["chat"], 25)
		if err != nil {
			return
		}
		for _, item := range batch.Items {
			p.seq = item.Seq
			if !g.valid() || !frame("event", occurrence(item)) {
				return
			}
			last = time.Now()
		}
		p.seq = batch.End
		if batch.More {
			continue
		}
		if time.Since(last) >= 14*time.Second {
			if !frame("heartbeat", object{}) {
				return
			}
			last = time.Now()
		}
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		}
	}
}
