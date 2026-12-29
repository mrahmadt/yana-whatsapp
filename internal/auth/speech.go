package auth

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mrahmadt/yana-whatsapp/internal/store"
)

const serviceExchange = "urn:yana:service"
const serviceSchema = `CREATE TABLE IF NOT EXISTS oauth_services(
 hash BLOB PRIMARY KEY, client TEXT NOT NULL REFERENCES oauth_clients(id),
 generation TEXT NOT NULL, picker INTEGER NOT NULL, expires INTEGER NOT NULL,
 policy TEXT NOT NULL, baseline INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS service_worker ON oauth_services(client) WHERE picker=0;`

func registeredGrants(grants []string) bool {
	allowed := map[string]bool{"authorization_code": true, "refresh_token": true, statusExchange: true, serviceExchange: true}
	for _, g := range grants {
		if !allowed[g] {
			return false
		}
		delete(allowed, g)
	}
	return !allowed["authorization_code"] && !allowed["refresh_token"]
}

func policy(raw string) (store.Policy, bool) {
	var p store.Policy
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&p) != nil || d.Decode(new(any)) != io.EOF {
		return p, false
	}
	valid := func(id string) bool { return len(id) > 0 && len(id) <= 512 }
	if p.Mode == "manual" {
		return p, valid(p.SourceID) && valid(p.Revision) && p.Since == 0 && p.Rooms == nil
	}
	if p.Since <= 0 || p.SourceID != "" || p.Revision != "" {
		return p, false
	}
	if p.Mode == "all" {
		return p, len(p.Rooms) == 0
	}
	for _, room := range p.Rooms {
		if !valid(room) {
			return p, false
		}
	}
	return p, p.Mode == "selected" && len(p.Rooms) > 0
}

// Like account revocation, replacement is serialized by the client's lock.
func (s *Server) issueService(w http.ResponseWriter, c *client, q url.Values) {
	if q.Get("scope") != store.Speech || q.Get("resource") != s.origin+"/mcp" {
		invalid(w)
		return
	}
	var linked bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM oauth_tokens WHERE client=? AND hash=? AND stopping=0)`, c.id, digest(q.Get("account_token"))).Scan(&linked); err != nil {
		unavailable(w)
		return
	}
	if !linked {
		reject(w, 400, "invalid_grant")
		return
	}
	var p store.Policy
	var expires int64
	picker := q.Get("action") == "pick"
	if q.Get("action") != "activate" && (q.Has("policy") || q.Has("previous")) {
		invalid(w)
		return
	}
	switch q.Get("action") {
	case "cancel":
		// Recovery when the host never received the activation response.
		// The host serializes cancellation with new activations.
		if _, err := s.db.Exec(`DELETE FROM oauth_services WHERE client=? AND picker=0`, c.id); err != nil {
			unavailable(w)
			return
		}
		reply(w, 200, object{"cancelled": true})
		return
	case "pick":
		expires = time.Now().Unix() + 120
	case "activate", "current":
		var current string
		err := s.db.QueryRow(`SELECT generation FROM oauth_services WHERE client=? AND picker=0`, c.id).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			current = "none"
		} else if err != nil {
			unavailable(w)
			return
		}
		if q.Get("action") == "current" {
			reply(w, 200, object{"generation": current})
			return
		}
		var ok bool
		p, ok = policy(q.Get("policy"))
		if !ok {
			invalid(w)
			return
		}
		if current != q.Get("previous") {
			reject(w, 400, "invalid_grant")
			return
		}
		p.After, err = s.accounts.SpeechBaseline(c.id, p)
		if err != nil {
			reject(w, 400, "invalid_grant")
			return
		}
		if p.Mode != "manual" {
			p.Since = max(p.Since, time.Now().UnixMilli())
		}
	default:
		invalid(w)
		return
	}
	token, generation := random(), random()
	raw, _ := json.Marshal(p)
	tx, err := s.db.Begin()
	if err != nil {
		unavailable(w)
		return
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`DELETE FROM oauth_services WHERE (picker=1 AND expires<=?) OR (client=? AND picker=0 AND ?=0)`, time.Now().Unix(), c.id, picker); err != nil {
		unavailable(w)
		return
	}
	if _, err = tx.Exec(`INSERT INTO oauth_services(hash,client,generation,picker,expires,policy,baseline) VALUES(?,?,?,?,?,?,?)`, digest(token), c.id, generation, picker, expires, string(raw), p.After); err != nil || tx.Commit() != nil {
		unavailable(w)
		return
	}
	reply(w, 200, object{"access_token": token, "token_type": "Bearer", "scope": store.Speech, "generation": generation})
}

type ServiceGrant struct {
	Client string
	Picker bool
	Policy store.Policy
	// Guard only short local operations; never block revocation on a download.
	Guard func(func() error) error
}

func (s *Server) Service(r *http.Request) (ServiceGrant, bool) {
	var g ServiceGrant
	scheme, key, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(key) != 64 || len(r.Header.Values("Authorization")) != 1 {
		return g, false
	}
	hash := digest(key)
	const active = ` FROM oauth_services s WHERE s.hash=? AND (s.picker=0 OR s.expires>?) AND EXISTS(SELECT 1 FROM oauth_tokens t WHERE t.client=s.client AND t.stopping=0)`
	var raw string
	if err := s.db.QueryRowContext(r.Context(), `SELECT client,picker,policy,baseline`+active, hash, time.Now().Unix()).Scan(&g.Client, &g.Picker, &raw, &g.Policy.After); err != nil || json.Unmarshal([]byte(raw), &g.Policy) != nil {
		return g, false
	}
	v, ok := s.clients.Load(g.Client)
	if !ok {
		return g, false
	}
	c := v.(*client)
	g.Guard = func(run func() error) error {
		c.Lock()
		defer c.Unlock()
		var valid bool
		if err := s.db.QueryRowContext(r.Context(), `SELECT 1`+active, hash, time.Now().Unix()).Scan(&valid); err != nil {
			return err
		}
		return run()
	}
	return g, true
}
