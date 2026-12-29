// Package auth implements Yana's private, loopback-only managed handoff.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

const callback = "http://127.0.0.1/callback"

type Accounts interface {
	SpeechBaseline(string, store.Policy) (int64, error)
	Pair(ctx context.Context, clientID string, show func([]byte) error) error
	Activate(clientID string) error
	// Abort discards only a pending device; it must preserve active devices.
	Abort(clientID string)
	Disconnect(ctx context.Context, clientID string) error
}

type Server struct {
	db       *sql.DB
	origin   string
	accounts Accounts
	clients  sync.Map // client ID -> *client
	lifetime time.Duration
}

type client struct {
	sync.Mutex
	id                 string
	secret             []byte
	registered, active bool
	flow               *flow
}

func New(db *sql.DB, origin string, accounts Accounts) (*Server, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || origin != "http://"+u.Host {
		return nil, errors.New("expected loopback origin")
	}
	_, err = db.Exec(`
	CREATE TABLE IF NOT EXISTS oauth_clients(id TEXT PRIMARY KEY, secret BLOB NOT NULL);
	CREATE TABLE IF NOT EXISTS oauth_tokens(
		hash BLOB PRIMARY KEY, client TEXT NOT NULL REFERENCES oauth_clients(id),
		stopping INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE IF NOT EXISTS oauth_monitors(hash BLOB PRIMARY KEY, source BLOB NOT NULL, expires INTEGER NOT NULL);` + serviceSchema)
	if err != nil {
		return nil, err
	}
	s := &Server{db: db, origin: origin, accounts: accounts, lifetime: 10 * time.Minute}
	rows, err := db.Query(`SELECT id,secret,EXISTS(SELECT 1 FROM oauth_tokens WHERE client=id AND stopping=0) FROM oauth_clients`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		c := &client{registered: true}
		if err := rows.Scan(&c.id, &c.secret, &c.active); err != nil {
			return nil, err
		}
		s.clients.Store(c.id, c)
	}
	return s, rows.Err()
}

func random() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
func digest(value string) []byte {
	h := sha256.Sum256([]byte(value))
	return h[:]
}

func (s *Server) Active() ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT client FROM oauth_tokens WHERE stopping=0 ORDER BY client`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Server) Authenticate(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(token) != 64 || len(r.Header.Values("Authorization")) != 1 {
		return "", false
	}
	var id string
	if s.db.QueryRowContext(r.Context(), `SELECT client FROM oauth_tokens WHERE hash=? AND stopping=0`, digest(token)).Scan(&id) != nil {
		return "", false
	}
	return id, true
}

type object = map[string]any

func reply(w http.ResponseWriter, status int, v object) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
func reject(w http.ResponseWriter, status int, reason string) {
	reply(w, status, object{"error": reason})
}
func invalid(w http.ResponseWriter)     { reject(w, 400, "invalid_request") }
func unavailable(w http.ResponseWriter) { reject(w, 503, "temporarily_unavailable") }
func seeOther(w http.ResponseWriter, location string) {
	w.Header().Set("Location", location)
	w.WriteHeader(303)
}
func unique(q url.Values) bool {
	for _, v := range q {
		if len(v) != 1 {
			return false
		}
	}
	return true
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	switch r.Method + " " + r.URL.Path {
	case "GET /.well-known/oauth-protected-resource/mcp":
		reply(w, 200, object{"resource": s.origin + "/mcp", "authorization_servers": []string{s.origin}})
	case "GET /.well-known/oauth-authorization-server":
		reply(w, 200, object{
			"issuer": s.origin, "registration_endpoint": s.origin + "/register",
			"authorization_endpoint": s.origin + "/authorize", "token_endpoint": s.origin + "/token",
			"pushed_authorization_request_endpoint": s.origin + "/par", "revocation_endpoint": s.origin + "/revoke",
			"response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"client_secret_basic"},
			"grant_types_supported":                 []string{"authorization_code", statusExchange, serviceExchange}, "scopes_supported": []string{statusScope, store.Speech},
		})
	case "POST /register":
		s.register(w, r)
	case "GET /authorize", "GET /continue":
		q, err := url.ParseQuery(r.URL.RawQuery)
		v, ok := s.clients.Load(q.Get("client_id"))
		if err != nil || !ok || !unique(q) {
			invalid(w)
			return
		}
		c := v.(*client)
		c.Lock()
		defer c.Unlock()
		if c.flow == nil || !time.Now().Before(c.flow.until) {
			invalid(w)
			return
		}
		if r.URL.Path == "/authorize" {
			s.authorize(w, c, q)
		} else {
			s.display(w, r, c, q)
		}
	case "POST /par", "POST /token", "POST /revoke":
		id, secret, ok := r.BasicAuth()
		v, found := s.clients.Load(id)
		if !ok || !found || subtle.ConstantTimeCompare(digest(secret), v.(*client).secret) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
			reject(w, 401, "invalid_client")
			return
		}
		if r.ParseForm() != nil || !unique(r.PostForm) || r.URL.RawQuery != "" || (r.PostForm.Has("client_id") && r.PostForm.Get("client_id") != id) {
			invalid(w)
			return
		}
		c := v.(*client)
		c.Lock()
		defer c.Unlock()
		if _, ok := s.clients.Load(id); !ok {
			invalid(w)
			return
		}
		switch r.URL.Path {
		case "/par":
			s.push(w, c, r.PostForm)
		case "/token":
			if r.PostForm.Get("grant_type") == serviceExchange {
				s.issueService(w, c, r.PostForm)
				return
			}
			if r.PostForm.Get("grant_type") == statusExchange {
				s.issueMonitor(w, c, r.PostForm)
				return
			}
			s.exchange(w, c, r.PostForm)
		case "/revoke":
			s.revoke(w, r, c)
		}
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var m struct {
		Redirect []string `json:"redirect_uris"`
		Name     string   `json:"client_name"`
		Auth     string   `json:"token_endpoint_auth_method"`
		Grants   []string `json:"grant_types"`
		Response []string `json:"response_types"`
	}
	if json.NewDecoder(r.Body).Decode(&m) != nil || !slices.Equal(m.Redirect, []string{callback}) ||
		m.Auth != "client_secret_basic" || !slices.Equal(m.Response, []string{"code"}) ||
		!registeredGrants(m.Grants) {
		reject(w, 400, "invalid_client_metadata")
		return
	}
	secret := random()
	c := &client{id: random()[:32], secret: digest(secret)}
	s.clients.Store(c.id, c)
	// Unused registrations never reach disk. The timer also bounds abandoned PARs.
	time.AfterFunc(15*time.Minute, func() {
		c.Lock()
		defer c.Unlock()
		if !c.registered {
			s.end(c)
			s.clients.Delete(c.id)
		}
	})
	reply(w, 201, object{"client_id": c.id, "client_secret": secret, "client_secret_expires_at": 0,
		"redirect_uris": m.Redirect, "client_name": m.Name, "token_endpoint_auth_method": m.Auth,
		"grant_types": m.Grants, "response_types": m.Response})
}

var verifierPattern = regexp.MustCompile(`^[a-zA-Z0-9._~-]{43,128}$`)

func (s *Server) exchange(w http.ResponseWriter, c *client, q url.Values) {
	f := c.flow
	if f == nil || f.code == "" || q.Get("code") != f.code || !time.Now().Before(f.until) {
		reject(w, 400, "invalid_grant")
		return
	}
	defer s.end(c)
	verifier := q.Get("code_verifier")
	if q.Get("grant_type") != "authorization_code" || q.Get("resource") != s.origin+"/mcp" ||
		q.Get("redirect_uri") != callback || !verifierPattern.MatchString(verifier) ||
		base64.RawURLEncoding.EncodeToString(digest(verifier)) != f.challenge {
		reject(w, 400, "invalid_grant")
		return
	}
	token := random()
	tx, err := s.db.Begin()
	if err != nil {
		unavailable(w)
		return
	}
	defer tx.Rollback()
	if !c.registered {
		_, err = tx.Exec(`INSERT INTO oauth_clients(id,secret) VALUES(?,?)`, c.id, c.secret)
	}
	if err == nil {
		_, err = tx.Exec(`INSERT INTO oauth_tokens(hash,client) VALUES(?,?)`, digest(token), c.id)
	}
	if err != nil || s.accounts.Activate(c.id) != nil || tx.Commit() != nil {
		unavailable(w)
		return
	}
	c.registered, c.active = true, true
	f.pending = false
	reply(w, 200, object{"access_token": token, "token_type": "Bearer"})
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request, c *client) {
	token := r.PostForm.Get("token")
	if token == "" {
		invalid(w)
		return
	}
	hash := digest(token)
	if _, err := s.db.Exec(`DELETE FROM oauth_services WHERE client=? AND hash=?`, c.id, hash); err != nil {
		unavailable(w)
		return
	}
	if _, err := s.db.Exec(`DELETE FROM oauth_monitors WHERE (hash=? OR source=?) AND source IN (SELECT hash FROM oauth_tokens WHERE client=?)`, hash, hash, c.id); err != nil {
		unavailable(w)
		return
	}
	var others int
	err := s.db.QueryRow(`SELECT (SELECT count(*) FROM oauth_tokens WHERE client=? AND hash<>?)
		FROM oauth_tokens WHERE client=? AND hash=?`, c.id, hash, c.id, hash).Scan(&others)
	if errors.Is(err, sql.ErrNoRows) {
		w.WriteHeader(200)
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	if others == 0 {
		// Deny access immediately, retaining the hash for retry until confirmed.
		if _, err = s.db.Exec(`UPDATE oauth_tokens SET stopping=1 WHERE hash=?`, hash); err != nil {
			unavailable(w)
			return
		}
		if _, err = s.db.Exec(`DELETE FROM oauth_services WHERE client=?`, c.id); err != nil {
			unavailable(w)
			return
		}
		s.end(c)
		c.active = false
		if s.accounts.Disconnect(r.Context(), c.id) != nil {
			unavailable(w)
			return
		}
	}
	if _, err = s.db.Exec(`DELETE FROM oauth_tokens WHERE hash=?`, hash); err != nil {
		unavailable(w)
		return
	}
	w.WriteHeader(200)
}
