package auth

import (
	"net/http"
	"net/url"
	"strings"
	"time"
)

const statusExchange = "urn:ietf:params:oauth:grant-type:token-exchange"
const statusScope = "yana.status.v1"
const accessToken = "urn:ietf:params:oauth:token-type:access_token"

// The caller holds the registered client's lock. Derived credentials never
// participate in device retention, pairing or tool authorization.
func (s *Server) issueMonitor(w http.ResponseWriter, c *client, q url.Values) {
	if q.Get("scope") != statusScope {
		reject(w, 400, "invalid_scope")
		return
	}
	if q.Get("resource") != s.origin+"/mcp" {
		reject(w, 400, "invalid_target")
		return
	}
	if q.Get("subject_token_type") != accessToken || len(q.Get("subject_token")) != 64 {
		reject(w, 400, "invalid_grant")
		return
	}
	key := random()
	now := time.Now().Unix()
	if _, err := s.db.Exec("DELETE FROM oauth_monitors WHERE expires<=?", now); err != nil {
		unavailable(w)
		return
	}
	result, err := s.db.Exec(`INSERT INTO oauth_monitors(hash,source,expires)
 SELECT ?,hash,? FROM oauth_tokens WHERE client=? AND hash=? AND stopping=0`, digest(key), now+120, c.id, digest(q.Get("subject_token")))
	if err != nil {
		unavailable(w)
		return
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		reject(w, 400, "invalid_grant")
		return
	}
	reply(w, 200, object{"access_token": key, "token_type": "Bearer", "issued_token_type": accessToken, "expires_in": 120, "scope": statusScope})
}

func (s *Server) Monitor(r *http.Request) (string, bool) {
	scheme, key, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(key) != 64 || len(r.Header.Values("Authorization")) != 1 {
		return "", false
	}
	var id string
	err := s.db.QueryRowContext(r.Context(), `SELECT client FROM oauth_monitors m JOIN oauth_tokens t ON t.hash=m.source
 WHERE m.hash=? AND m.expires>? AND t.stopping=0`, digest(key), time.Now().Unix()).Scan(&id)
	return id, err == nil
}
