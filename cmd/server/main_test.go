package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPrivateListener(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 2; i++ {
		app, err := open(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			host, path, origin string
			status             int
		}{
			{address, "/.well-known/oauth-protected-resource/mcp", "", 200},
			{address, "/mcp", "", 401},
			{"example.com", "/.well-known/oauth-protected-resource/mcp", "", 403},
			{address, "/register", "https://example.com", 403},
			{address, "/accounts.db", "", 404},
		} {
			req := httptest.NewRequest("GET", "http://"+tc.host+tc.path, nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			app.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("%s %s: %d", tc.host, tc.path, w.Code)
			}
			if tc.status == 200 && !strings.Contains(w.Body.String(), "http://127.0.0.1:8080/mcp") {
				t.Fatal("incorrect resource")
			}
		}
		app.close()
	}
}
