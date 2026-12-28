package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const base = "http://127.0.0.1:8080"
const redirect = "http://127.0.0.1/callback"
const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"

type accounts struct {
	scan                        chan error
	activated, stopped, aborted []string
	stopErr, activateErr        error
}

func (a *accounts) Pair(ctx context.Context, id string, show func([]byte) error) error {
	if a.scan == nil {
		return nil
	}
	if err := show([]byte("png")); err != nil {
		return err
	}
	select {
	case err := <-a.scan:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (a *accounts) Activate(id string) error {
	a.activated = append(a.activated, id)
	return a.activateErr
}
func (a *accounts) Abort(id string) { a.aborted = append(a.aborted, id) }
func (a *accounts) Disconnect(ctx context.Context, id string) error {
	a.stopped = append(a.stopped, id)
	return a.stopErr
}

type peer struct {
	*testing.T
	*accounts
	db         *sql.DB
	s          *Server
	id, secret string
}

func fixture(t *testing.T) *peer {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	p := &peer{T: t, accounts: &accounts{}, db: db}
	p.restart()
	p.register()
	return p
}
func (p *peer) restart() {
	var err error
	p.s, err = New(p.db, base, p.accounts)
	if err != nil {
		p.Fatal(err)
	}
}
func (p *peer) call(path, body string, status int) *httptest.ResponseRecorder {
	p.Helper()
	method := "GET"
	if body != "" {
		method = "POST"
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if path == "/register" {
		r.Header.Set("Content-Type", "application/json")
	} else if body != "" {
		r.SetBasicAuth(p.id, p.secret)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	}
	w := httptest.NewRecorder()
	p.s.ServeHTTP(w, r)
	if w.Code != status {
		p.Fatalf("%s: got %d want %d", path, w.Code, status)
	}
	return w
}
func data(w *httptest.ResponseRecorder) map[string]any {
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		panic(err)
	}
	return m
}
func (p *peer) register() {
	m := data(p.call("/register", `{"redirect_uris":["http://127.0.0.1/callback"],"client_name":"Yana","token_endpoint_auth_method":"client_secret_basic","grant_types":["authorization_code","refresh_token"],"response_types":["code"]}`, 201))
	p.id, p.secret = m["client_id"].(string), m["client_secret"].(string)
}
func (p *peer) params() url.Values {
	return url.Values{"client_id": {p.id}, "redirect_uri": {redirect}, "resource": {base + "/mcp"}, "response_type": {"code"}, "state": {"hello +&"}, "code_challenge_method": {"S256"}, "code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}}
}
func (p *peer) open() string {
	m := data(p.call("/par", p.params().Encode(), 201))
	path := "/authorize?client_id=" + p.id + "&request_uri=" + url.QueryEscape(m["request_uri"].(string))
	next := p.call(path, "", 303).Header().Get("Location")
	p.call(path, "", 400)
	first := p.call(next, "", 200)
	if !strings.HasPrefix(first.Header().Get("Content-Type"), "text/html") || first.Body.Len() == 0 {
		p.Fatal("missing display")
	}
	if p.scan != nil && !strings.Contains(first.Body.String(), "data:image/png;base64,cG5n") {
		p.Fatal("missing inline QR")
	}
	return next
}
func (p *peer) code(next string) url.Values {
	p.Helper()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		w := httptest.NewRecorder()
		p.s.ServeHTTP(w, httptest.NewRequest("GET", next, nil))
		if w.Code == 200 {
			time.Sleep(time.Millisecond)
			continue
		}
		u, err := url.Parse(w.Header().Get("Location"))
		if err != nil || w.Code != 303 || !strings.HasPrefix(u.String(), redirect+"?") || u.Query().Get("state") != "hello +&" || u.Query().Get("code") == "" {
			p.Fatal("bad callback", w.Code)
		}
		return url.Values{"code": {u.Query().Get("code")}, "grant_type": {"authorization_code"}, "redirect_uri": {redirect}, "resource": {base + "/mcp"}, "code_verifier": {verifier}}
	}
	p.Fatal("no code")
	return nil
}
func (p *peer) exchange(form url.Values) string {
	m := data(p.call("/token", form.Encode(), 200))
	if m["token_type"] != "Bearer" || m["refresh_token"] != nil || m["expires_in"] != nil {
		p.Fatal("unexpected token shape")
	}
	p.call("/token", form.Encode(), 400)
	return m["access_token"].(string)
}
func (p *peer) check(token, want string) {
	p.Helper()
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	if id, ok := p.s.Authenticate(r); id != want || ok != (want != "") {
		p.Fatal("wrong bearer binding")
	}
}
func TestManagedPairing(t *testing.T) {
	p := fixture(t)
	if data(p.call("/.well-known/oauth-protected-resource/mcp", "", 200))["resource"] != base+"/mcp" || data(p.call("/.well-known/oauth-authorization-server", "", 200))["issuer"] != base {
		t.Fatal("wrong discovery")
	}
	p.scan = make(chan error)
	next := p.open()
	p.call(next, "", 200)
	p.scan <- nil
	form := p.code(next)
	if len(p.activated) != 0 {
		t.Fatal("activated before exchange")
	}
	token := p.exchange(form)
	if len(p.activated) != 1 || p.activated[0] != p.id {
		t.Fatal("wrong activation")
	}
	p.restart()
	p.check(token, p.id)
	p.check(p.secret, "")
	active, err := p.s.Active()
	if err != nil || len(active) != 1 || active[0] != p.id {
		t.Fatal(active, err)
	}
	p.scan = nil
	replacement := p.exchange(p.code(p.open()))
	p.call("/revoke", "token="+token, 200)
	p.check(token, "")
	p.check(replacement, p.id)
	if len(p.stopped) != 0 || len(p.aborted) != 0 {
		t.Fatal("stopped on rotation")
	}
	p.stopErr = errors.New("offline")
	p.call("/revoke", "token="+replacement, 503)
	p.check(replacement, "")
	p.restart()
	if ids, err := p.s.Active(); err != nil || len(ids) != 0 {
		t.Fatal(ids, err)
	}
	p.stopErr = nil
	p.call("/revoke", "token="+replacement, 200)
	p.call("/revoke", "token="+replacement, 200)
	if len(p.stopped) != 2 || p.stopped[1] != p.id {
		t.Fatal("disconnect not retried or not idempotent")
	}
}
func TestBindingAndPKCE(t *testing.T) {
	p := fixture(t)
	q := p.params()
	q.Set("redirect_uri", "http://localhost/callback")
	p.call("/par", q.Encode(), 400)
	other := *p
	other.register()
	p.call("/par", other.params().Encode(), 400)
	form := p.code(p.open())
	other.call("/token", form.Encode(), 400)
	form.Set("code_verifier", strings.Repeat("a", 43))
	p.call("/token", form.Encode(), 400)
	if len(p.aborted) != 1 || len(p.activated) != 0 {
		t.Fatal("failed exchange left account pending")
	}
	token := p.exchange(p.code(p.open()))
	other.call("/revoke", "token="+token, 200)
	p.check(token, p.id)
	p.secret = "bad"
	p.call("/par", p.params().Encode(), 401)
}
func TestFailedActivationAndReconnect(t *testing.T) {
	p := fixture(t)
	p.activateErr = errors.New("failed")
	p.call("/token", p.code(p.open()).Encode(), 503)
	if len(p.aborted) != 1 {
		t.Fatal("did not abort")
	}
	p.activateErr = nil
	token := p.exchange(p.code(p.open()))
	p.activateErr = errors.New("failed")
	p.call("/token", p.code(p.open()).Encode(), 503)
	p.check(token, p.id)
	if len(p.aborted) != 1 || len(p.stopped) != 0 {
		t.Fatal("aborted previous grant")
	}
}
func TestExpiredFlowAbortsWithoutPoll(t *testing.T) {
	p := fixture(t)
	p.s.lifetime = 50 * time.Millisecond
	p.scan = make(chan error)
	next := p.open()
	p.call("/par", p.params().Encode(), 409)
	p.scan <- nil
	p.code(next)
	time.Sleep(100 * time.Millisecond)
	p.call(next, "", 400)
	p.call("/par", p.params().Encode(), 201)
	if len(p.aborted) != 1 || len(p.activated) != 0 {
		t.Fatal("abandoned pairing not aborted")
	}
}

func TestFailedReplacementScanDropsOnlyPendingDevice(t *testing.T) {
	p := fixture(t)
	token := p.exchange(p.code(p.open()))
	p.scan = make(chan error)
	next := p.open()
	p.scan <- nil
	form := p.code(next)
	form.Set("resource", base+"/other")
	p.call("/token", form.Encode(), 400)
	if len(p.aborted) != 1 || len(p.stopped) != 0 {
		t.Fatal("pending replacement was not discarded separately")
	}
	p.check(token, p.id)
}

func TestConcurrentExchangeCannotActivateTwice(t *testing.T) {
	p := fixture(t)
	body := p.code(p.open()).Encode()
	results := make(chan int, 2)
	for range 2 {
		go func() {
			r := httptest.NewRequest("POST", "/token", strings.NewReader(body))
			r.SetBasicAuth(p.id, p.secret)
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			p.s.ServeHTTP(w, r)
			results <- w.Code
		}()
	}
	a, b := <-results, <-results
	if !((a == 200 && b == 400) || (a == 400 && b == 200)) || len(p.activated) != 1 || len(p.aborted) != 0 {
		t.Fatal(a, b)
	}
}
