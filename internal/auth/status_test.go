package auth

import (
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestStatusExchange(t *testing.T) {
	p := fixture(t)
	token := p.exchange(p.code(p.open()))
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "scope": {"yana.status.v1"}, "resource": {base + "/mcp"}, "subject_token": {token}, "subject_token_type": {"urn:ietf:params:oauth:token-type:access_token"}}
	issue := func() string {
		reply := data(p.call("/token", form.Encode(), 200))
		if reply["expires_in"] != float64(120) || reply["refresh_token"] != nil || reply["scope"] != "yana.status.v1" {
			t.Fatal("status grant")
		}
		return reply["access_token"].(string)
	}
	check := func(key string, want bool) {
		r := httptest.NewRequest("POST", "/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+key)
		if id, ok := p.s.Monitor(r); ok != want || ok && id != p.id {
			t.Fatal("monitor binding")
		}
	}
	key := issue()
	p.restart()
	p.check(key, "")
	check(token, false)
	check(key, true)
	form.Set("subject_token", key)
	p.call("/token", form.Encode(), 400)
	form.Set("subject_token", token)
	p.call("/revoke", "token="+key, 200)
	check(key, false)
	p.check(token, p.id)
	expired := issue()
	if _, err := p.db.Exec("UPDATE oauth_monitors SET expires=0"); err != nil {
		t.Fatal(err)
	}
	check(expired, false)
	key = issue()
	id, secret := p.id, p.secret
	p.register()
	p.call("/token", form.Encode(), 400)
	p.id, p.secret = id, secret
	p.call("/revoke", "token="+token, 200)
	check(key, false)
	if len(p.stopped) != 1 {
		t.Fatal("monitor held account open")
	}
}
