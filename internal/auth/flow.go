package auth

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"time"
)

// All transitions, including expiry and the last revocation, hold the client
// lock. Pair publishes its result by closing done before taking that lock.
type flow struct {
	state, challenge       string
	request, session, code string
	until                  time.Time
	timer                  *time.Timer
	cancel                 context.CancelFunc
	done                   chan struct{}
	err                    error
	pending                bool
}

func (s *Server) end(c *client) {
	f := c.flow
	if f == nil {
		return
	}
	c.flow = nil
	f.timer.Stop()
	if f.cancel != nil {
		f.cancel()
		<-f.done
		if f.pending {
			s.accounts.Abort(c.id)
		}
	}
}

func (s *Server) deadline(c *client, d time.Duration) {
	f := c.flow
	if f.timer != nil {
		f.timer.Stop()
	}
	f.until = time.Now().Add(d)
	f.timer = time.AfterFunc(d, func() {
		c.Lock()
		defer c.Unlock()
		if c.flow == f && !time.Now().Before(f.until) {
			s.end(c)
		}
	})
}

func (s *Server) push(w http.ResponseWriter, c *client, q url.Values) {
	challenge := q.Get("code_challenge")
	raw, err := base64.RawURLEncoding.DecodeString(challenge)
	if err != nil || len(raw) != 32 || q.Get("code_challenge_method") != "S256" ||
		q.Get("client_id") != c.id || q.Get("redirect_uri") != callback || q.Get("response_type") != "code" ||
		q.Get("resource") != s.origin+"/mcp" || q.Get("state") == "" || (c.registered && !c.active) {
		invalid(w)
		return
	}
	if c.flow != nil {
		if time.Now().Before(c.flow.until) {
			reject(w, 409, "temporarily_unavailable")
			return
		}
		s.end(c)
	}
	c.flow = &flow{state: q.Get("state"), challenge: challenge, request: "urn:ietf:params:oauth:request_uri:" + random()}
	s.deadline(c, time.Minute)
	reply(w, 201, object{"request_uri": c.flow.request, "expires_in": 60})
}

func (s *Server) authorize(w http.ResponseWriter, c *client, q url.Values) {
	f := c.flow
	if f.request == "" || f.request != q.Get("request_uri") {
		invalid(w)
		return
	}
	f.request = ""
	f.session = random()
	s.deadline(c, s.lifetime)
	seeOther(w, s.origin+"/continue?client_id="+c.id+"&session="+f.session)
}

func (s *Server) display(w http.ResponseWriter, r *http.Request, c *client, q url.Values) {
	f := c.flow
	if f.session == "" || f.session != q.Get("session") {
		invalid(w)
		return
	}
	if f.done == nil {
		s.firstPage(w, r, c)
		return
	}
	select {
	case <-f.done:
		if f.err != nil {
			s.end(c)
			invalid(w)
			return
		}
		f.session = ""
		f.code = random()
		if time.Until(f.until) > time.Minute {
			s.deadline(c, time.Minute)
		}
		seeOther(w, callback+"?"+url.Values{"code": {f.code}, "state": {f.state}}.Encode())
	default:
		w.WriteHeader(200)
	}
}

func (s *Server) firstPage(w http.ResponseWriter, r *http.Request, c *client) {
	f := c.flow
	ctx, cancel := context.WithDeadline(context.Background(), f.until)
	f.cancel = cancel
	f.pending = !c.active
	f.done = make(chan struct{})
	image := make(chan string, 1)
	go func() {
		f.err = s.accounts.Pair(ctx, c.id, func(png []byte) error {
			// A QR on reconnect means Pair opened a replacement device.
			// Abort only that pending device, preserving the existing grant.
			f.pending = true
			image <- base64.StdEncoding.EncodeToString(png)
			return nil
		})
		close(f.done)
		if f.err != nil {
			c.Lock()
			defer c.Unlock()
			if c.flow == f {
				s.end(c)
			}
		}
	}()
	// Only the first response is rendered. Even an already linked account
	// needs a nonempty page before Yana starts polling.
	html := `<!doctype html><meta charset="utf-8"><p>WhatsApp</p>`
	timer := time.NewTimer(12 * time.Second)
	defer timer.Stop()
	select {
	case png := <-image:
		html = `<!doctype html><meta charset="utf-8"><style>body{margin:0;text-align:center}img{width:min(100vw,100vh);display:inline-block}</style><img alt="WhatsApp QR" src="data:image/png;base64,` + png + `">`
	case <-f.done:
		if f.err != nil {
			s.end(c)
			invalid(w)
			return
		}
	case <-r.Context().Done():
		s.end(c)
		return
	case <-ctx.Done():
		s.end(c)
		invalid(w)
		return
	case <-timer.C:
		s.end(c)
		unavailable(w)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src data:; style-src 'unsafe-inline'")
	if _, err := w.Write([]byte(html)); err != nil {
		s.end(c)
	}
}
