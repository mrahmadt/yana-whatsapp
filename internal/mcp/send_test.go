package mcp

import (
	"strings"
	"testing"
)

func TestSendNamesTheRecipient(t *testing.T) {
	f, cs, _ := start(t, nil)
	for _, to := range []string{"", "Display \"Name\"", "~Other"} {
		if got := call(t, cs, "send_text", map[string]any{"to": to, "chat": "chat1", "text": "hello"}, true); !strings.Contains(got, "nothing sent") {
			t.Error(got)
		}
	}
	call(t, cs, "send_text", map[string]any{"chat": "chat1", "text": "hello"}, true)
	if len(f.writes) != 0 {
		t.Fatal("sent under a wrong name")
	}
}
