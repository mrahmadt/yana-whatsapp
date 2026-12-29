package auth

import (
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

func (*accounts) SpeechBaseline(id string, p store.Policy) (int64, error) { return 42, nil }
func TestServiceExchange(t *testing.T) {
	p := fixture(t)
	p.call("/register", `{"redirect_uris":["http://127.0.0.1/callback"],"token_endpoint_auth_method":"client_secret_basic","grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:token-exchange","urn:yana:service"],"response_types":["code"]}`, 201)
	token := p.exchange(p.code(p.open()))
	q := url.Values{"resource": {base + "/mcp"}, "scope": {"speech.transcribe.v1"}, "grant_type": {"urn:yana:service"}, "account_token": {token}, "action": {"pick"}}
	issue := func() (string, string) {
		r := data(p.call("/token", q.Encode(), 200))
		if r["scope"] != q.Get("scope") || r["token_type"] != "Bearer" {
			t.Fatal(r["scope"])
		}
		return r["access_token"].(string), r["generation"].(string)
	}
	check := func(key string, want bool) ServiceGrant {
		r := httptest.NewRequest("POST", "/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+key)
		g, ok := p.s.Service(r)
		if ok != want || ok && g.Client != p.id {
			t.Fatal("grant mismatch")
		}
		return g
	}
	pick, _ := issue()
	check(token, false)
	p.check(pick, "")
	q.Set("action", "activate")
	q.Set("previous", "none")
	q.Set("policy", `{"mode":"selected","since":1,"rooms":[]}`)
	p.call("/token", q.Encode(), 400)
	q.Set("policy", `{"mode":"selected","since":1,"rooms":["room"]}`)
	q.Set("account_token", pick)
	p.call("/token", q.Encode(), 400)
	q.Set("account_token", token)
	first, gen := issue()
	p.call("/token", q.Encode(), 400)
	p.restart()
	p.check(first, "")
	g := check(first, true)
	if g.Policy.After != 42 || g.Policy.Since <= 1 || !check(pick, true).Picker {
		t.Fatal("baseline or picker")
	}
	q.Set("previous", gen)
	next, _ := issue()
	check(first, false)
	if g.Guard(func() error { t.Fatal("replaced grant still authorized"); return nil }) == nil {
		t.Fatal("missing grant error")
	}
	check(next, true)
	p.call("/revoke", "token="+first, 200)
	check(next, true)
	id, secret := p.id, p.secret
	p.register()
	p.call("/token", q.Encode(), 400)
	p.call("/revoke", "token="+next, 200)
	second := p.exchange(p.code(p.open()))
	q.Set("account_token", second)
	q.Set("previous", "none")
	independent, _ := issue()
	check(independent, true)
	p.id, p.secret = id, secret
	q.Set("account_token", token)
	check(next, true)
	for range 2 {
		p.call("/revoke", "token="+next, 200)
	}
	check(next, false)
	p.check(token, id)
	q.Set("previous", "none")
	last, _ := issue()
	if _, err := p.db.Exec(`UPDATE oauth_services SET expires=1 WHERE picker=1`); err != nil {
		t.Fatal(err)
	}
	check(pick, false)
	p.call("/revoke", "token="+token, 200)
	check(last, false)
	r := httptest.NewRequest("POST", "/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+independent)
	if got, ok := p.s.Service(r); !ok || got.Client == id {
		t.Fatal("unrelated client grant lost")
	}
	if len(p.stopped) != 1 {
		t.Fatal("service held account open")
	}
}

func TestCurrentGenerationRecovery(t *testing.T) {
	p := fixture(t)
	token := p.exchange(p.code(p.open()))
	q := url.Values{"resource": {base + "/mcp"}, "scope": {"speech.transcribe.v1"}, "grant_type": {"urn:yana:service"}, "account_token": {token}, "action": {"current"}}
	current := func() string {
		t.Helper()
		r := data(p.call("/token", q.Encode(), 200))
		if len(r) != 1 || r["generation"] == nil {
			t.Fatal("current must return only generation")
		}
		return r["generation"].(string)
	}
	if current() != "none" {
		t.Fatal("new account")
	}
	activate := func(previous string) map[string]any {
		v := url.Values{}
		for k := range q {
			v.Set(k, q.Get(k))
		}
		v.Set("action", "activate")
		v.Set("previous", previous)
		v.Set("policy", `{"mode":"all","since":1}`)
		return data(p.call("/token", v.Encode(), 200))
	}
	first := activate("none")
	p.restart()
	gen := current()
	if gen != first["generation"] {
		t.Fatal("lost response recovery")
	}
	q.Set("account_token", first["access_token"].(string))
	p.call("/token", q.Encode(), 400)
	q.Set("account_token", token)
	second := activate(gen)
	if current() != second["generation"] || current() == gen {
		t.Fatal("replacement")
	}
	p.call("/revoke", "token="+second["access_token"].(string), 200)
	if current() != "none" {
		t.Fatal("revoked")
	}
	p.register()
	p.call("/token", q.Encode(), 400)
}

func TestCancelLostWorker(t *testing.T) {
	p := fixture(t)
	q := url.Values{"resource": {base + "/mcp"}, "scope": {"speech.transcribe.v1"}, "grant_type": {"urn:yana:service"}}
	call := func(action string) map[string]any {
		t.Helper()
		q.Set("action", action)
		return data(p.call("/token", q.Encode(), 200))
	}
	activate := func() string {
		t.Helper()
		q.Set("account_token", p.exchange(p.code(p.open())))
		q.Set("policy", `{"mode":"all","since":1}`)
		q.Set("previous", "none")
		r := call("activate")
		q.Del("policy")
		q.Del("previous")
		return r["access_token"].(string)
	}
	other := activate()
	p.register()
	worker := activate()
	picker := call("pick")["access_token"].(string)
	proof := q.Get("account_token")
	p.restart()
	q.Set("action", "cancel")
	for k, bad := range map[string]string{"account_token": worker, "scope": "yana.status.v1", "resource": base + "/other"} {
		old := q.Get(k)
		q.Set(k, bad)
		p.call("/token", q.Encode(), 400)
		q.Set(k, old)
	}
	if call("current")["generation"] == "none" {
		t.Fatal("invalid cancel succeeded")
	}
	for range 2 {
		if r := call("cancel"); len(r) != 1 || r["cancelled"] != true {
			t.Fatal("cancel response")
		}
	}
	if call("current")["generation"] != "none" {
		t.Fatal("worker still current")
	}
	p.check(proof, p.id)
	for key, want := range map[string]bool{worker: false, picker: true, other: true} {
		r := httptest.NewRequest("POST", "/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+key)
		if _, ok := p.s.Service(r); ok != want {
			t.Fatal("cancel scope")
		}
	}
}
