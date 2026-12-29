package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/mrahmadt/yana-whatsapp/internal/auth"
	"github.com/mrahmadt/yana-whatsapp/internal/mcp"
	"github.com/mrahmadt/yana-whatsapp/internal/session"
)

const address = "127.0.0.1:8080"

type app struct {
	oauth    *auth.Server
	tools    http.Handler
	db       *sql.DB
	accounts *session.Manager
}

func open(ctx context.Context, root string) (*app, error) {
	file := url.URL{Scheme: "file", Path: filepath.Join(root, "accounts.db"), RawQuery: "_foreign_keys=on&_secure_delete=on&_busy_timeout=5000"}
	db, err := sql.Open("sqlite3", file.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	accounts := session.NewManager(filepath.Join(root, "accounts"))
	grants, err := auth.New(db, "http://"+address, accounts)
	if err != nil {
		db.Close()
		return nil, err
	}
	ids, err := grants.Active()
	if err != nil {
		db.Close()
		return nil, err
	}
	for _, id := range ids {
		// A failed slot stays unavailable without taking other accounts offline.
		if err := accounts.Restore(ctx, id); err != nil {
			log.Print("one linked device needs attention")
		}
	}
	tools := mcp.New(grants.Authenticate, func(id string) mcp.Account {
		if a := accounts.Lookup(id); a != nil {
			return a
		}
		return nil
	})
	tools = mcp.Services(tools, grants.Service, func(id string) mcp.SpeechAccount {
		if a := accounts.Lookup(id); a != nil {
			return a
		}
		return nil
	})
	return &app{grants, mcp.Monitor(tools, grants.Monitor, accounts.ConnectionState), db, accounts}, nil
}

func (a *app) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != address || r.Header.Get("Origin") != "" {
		w.WriteHeader(403)
		return
	}
	if r.URL.Path == "/mcp" {
		a.tools.ServeHTTP(w, r)
		return
	}
	a.oauth.ServeHTTP(w, r)
}

func (a *app) close() {
	a.accounts.Close()
	a.db.Close()
}

func main() {
	syscall.Umask(0077)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	a, err := open(ctx, "/data")
	if err != nil {
		log.Fatal("cannot open connector data")
	}
	defer a.close()
	srv := &http.Server{Addr: address, Handler: a, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16384, ErrorLog: log.New(io.Discard, "", 0)}
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				srv.Close()
				return
			case <-ticker.C:
				if a.accounts.Purge(time.Now()) != nil {
					log.Print("message expiry needs attention")
				}
			}
		}
	}()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal("private listener failed")
	}
}
