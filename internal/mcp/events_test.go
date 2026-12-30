package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

func (f *fixture) EventHead() (time.Time, int64, error) {
	return time.Unix(1, 0), int64(min(2, f.head.Add(1))), nil
}

func TestStreamStopsOnRevocation(t *testing.T) {
	f, _, url := startVersion(t, nil, "2026-07-28")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	open := func(cursor any) *http.Response {
		t.Helper()
		params := object{"name": arrival, "arguments": object{"chat": "room"}, "cursor": cursor, "_meta": object{"io.modelcontextprotocol/protocolVersion": "2026-07-28"}}
		body, _ := json.Marshal(object{"jsonrpc": "2.0", "method": "events/stream", "params": params, "id": "request-1"})
		req, _ := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
		req.Header.Set("Mcp-Method", "events/stream")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		res, err := (&http.Client{Transport: bearer("A")}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	read := func(sc *bufio.Scanner, kind string) object {
		t.Helper()
		for sc.Scan() {
			line, ok := strings.CutPrefix(sc.Text(), "data: ")
			if !ok {
				continue
			}
			var msg struct {
				Method string
				Params object
			}
			if json.Unmarshal([]byte(line), &msg) != nil || msg.Method != "notifications/events/"+kind || msg.Params["_meta"].(object)["io.modelcontextprotocol/subscriptionId"] != "request-1" {
				t.Fatal("wrong frame")
			}
			return msg.Params
		}
		t.Fatal("missing frame", sc.Err())
		return nil
	}
	first := open(nil)
	start := read(bufio.NewScanner(first.Body), "active")["cursor"]
	first.Body.Close()
	live := open(start)
	defer live.Body.Close()
	sc := bufio.NewScanner(live.Body)
	if read(sc, "active")["cursor"] != start {
		t.Fatal("lost cursor")
	}
	got := read(sc, "event")
	if payload := got["data"].(object); got["cursor"] == start || payload["text"] != "event text" || payload["chat_name"] != "Family" || payload["sender_name"] != nil {
		t.Fatal(got)
	}
	f.revoked.Store(true)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data:") {
			t.Fatal("frame after revocation")
		}
	}
	if sc.Err() != nil || ctx.Err() != nil {
		t.Fatal("stream failed to close", sc.Err())
	}
	retry := open(start)
	retry.Body.Close()
	if retry.StatusCode != 401 {
		t.Fatal(retry.Status)
	}
}
func (f *fixture) After(_ context.Context, seq int64, start time.Time, chat string, limit int) (store.Batch, error) {
	if chat != "room" || start.IsZero() {
		return store.Batch{}, invalid
	}
	if seq == 0 {
		return store.Batch{End: 1}, nil
	}
	if seq == 1 {
		return store.Batch{End: 2, Items: []store.Delivery{{Seq: 2, Message: store.Message{ID: "m2", Text: "event text", Sent: time.Now(), Chat: chat, ChatName: "Family"}}}}, nil
	}
	return store.Batch{End: seq}, nil
}

func TestEventExcerpt(t *testing.T) {
	malformed := occurrence(store.Delivery{Message: store.Message{Text: strings.Repeat("\x80", 3001)}})
	if malformed["data"].(object)["truncated"] != true {
		t.Fatal("unbounded invalid text")
	}
	text := "a" + strings.Repeat("ع", 1600)
	event := occurrence(store.Delivery{Message: store.Message{Text: text}})
	data := event["data"].(object)
	if data["text"] != "a"+strings.Repeat("ع", 1499) || data["truncated"] != true {
		t.Fatal("invalid excerpt")
	}
}

func TestModernPoll(t *testing.T) {
	_, _, url := startVersion(t, nil, "2026-07-28")
	poll := func(cursor any) map[string]any {
		t.Helper()
		params := map[string]any{"name": "message.received", "cursor": cursor, "arguments": map[string]any{"chat": "room"}, "maxEvents": 25, "_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": map[string]any{"name": "test", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}}
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "events/poll", "params": params, "id": 1})
		req, _ := http.NewRequest("POST", url, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Method", "events/poll")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		res, err := (&http.Client{Transport: bearer("A")}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var body struct {
			Result map[string]any
			Error  any
		}
		if err = json.NewDecoder(res.Body).Decode(&body); err != nil || body.Result == nil {
			t.Fatal(res.Status, err, body.Error)
		}
		return body.Result
	}
	baseline := poll(nil)
	if baseline["cursor"] == nil || len(baseline["events"].([]any)) != 0 {
		t.Fatal(baseline)
	}
	next := poll(baseline["cursor"])
	parts := strings.Split(next["cursor"].(string), ":")
	parts[2] = "999"
	if poll(strings.Join(parts, ":"))["truncated"] != true {
		t.Fatal("ahead of storage without a gap")
	}
	if next["cursor"] == baseline["cursor"] || len(next["events"].([]any)) != 1 {
		t.Fatal(next)
	}
	if len(poll(next["cursor"])["events"].([]any)) != 0 || poll("unknown")["truncated"] != true {
		t.Fatal("replay")
	}
}
