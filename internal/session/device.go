// Package session owns the linked device for a single account.
package session

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/skip2/go-qrcode"
	wa "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
)

var ErrIdentity = errors.New("device does not match account")
var ErrPairing = errors.New("pairing ended")

type Device struct {
	db       *sqlstore.Container
	client   *wa.Client
	expected string
	mu       sync.Mutex
	active   context.Context
	until    time.Time
	used     bool
	lifetime context.Context
	stop     context.CancelFunc
}

// Open takes a private directory chosen by the account manager. The expected
// identity must come from the durable account binding, never from a tool argument.
func Open(ctx context.Context, dir, expected string) (*Device, error) {
	path, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	file := url.URL{Scheme: "file", Path: filepath.Join(path, "device.db"), RawQuery: "_foreign_keys=on&_busy_timeout=5000"}
	db, err := sqlstore.New(ctx, "sqlite3", file.String(), nil)
	if err != nil {
		return nil, err
	}
	devices, err := db.GetAllDevices(ctx)
	if err != nil {
		db.Close()
		return nil, err
	}
	if len(devices) > 1 || len(devices) == 1 && (expected == "" || devices[0].GetJID().ToNonAD().String() != expected) {
		db.Close()
		return nil, ErrIdentity
	}
	if len(devices) == 0 {
		devices = append(devices, db.NewDevice())
	}
	d := &Device{db: db, client: wa.NewClient(devices[0], nil), expected: expected}
	configureMedia(d.client)
	d.lifetime, d.stop = context.WithCancel(context.Background())
	d.client.PrePairCallback = func(jid types.JID, _, _ string) bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.active == nil || d.active.Err() != nil || !time.Now().Before(d.until) || jid.User == "" || jid.Server != types.DefaultUserServer {
			return false
		}
		if d.expected != "" && jid.ToNonAD().String() != d.expected {
			return false
		}
		d.active = nil
		return true
	}
	return d, nil
}

func (d *Device) Linked() bool { return !d.client.Store.GetJID().IsEmpty() }

// Identity returns the account without its linked-device suffix after login.
func (d *Device) Identity() string {
	jid := d.client.Store.GetJID()
	if jid.IsEmpty() {
		return ""
	}
	return jid.ToNonAD().String()
}

func (d *Device) Close() error {
	d.stop()
	d.window(nil, time.Time{})
	d.client.Disconnect()
	return d.db.Close()
}

func (d *Device) window(ctx context.Context, until time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.active = ctx
	d.until = until
}

// Pair is single-use. Close and reopen on failure. Success means a device
// was paired; the account manager must still wait for Connected before collecting.
func (d *Device) Pair(ctx context.Context, show func([]byte) error, observe wa.EventHandler) error {
	d.mu.Lock()
	if d.used || d.Linked() || observe == nil || show == nil || d.lifetime.Err() != nil || ctx.Err() != nil {
		d.mu.Unlock()
		return ErrPairing
	}
	d.used = true
	d.mu.Unlock()
	d.client.AddEventHandler(observe)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(d.lifetime, cancel)()
	ch, err := d.client.GetQRChannel(ctx)
	if err != nil {
		return ErrPairing
	}
	return d.pair(ctx, ch, show, d.client.ConnectContext)
}

func (d *Device) pair(ctx context.Context, ch <-chan wa.QRChannelItem, show func([]byte) error, connect func(context.Context) error) error {
	// Cancellation aborts a pending dial. After success the login and its
	// automatic reconnect belong to the device, independent of the QR request.
	detach := context.AfterFunc(ctx, d.stop)
	err := connect(d.lifetime)
	if err == nil {
		err = d.display(ctx, ch, show)
	}
	if !detach() || err != nil || ctx.Err() != nil || d.lifetime.Err() != nil {
		d.stop()
		d.client.Disconnect()
		return ErrPairing
	}
	return nil
}

// A static handoff can show only one code. End it on rotation so the owner
// can request a fresh display. Never return raw pairing data in an error.
func (d *Device) display(ctx context.Context, ch <-chan wa.QRChannelItem, show func([]byte) error) error {
	defer d.window(nil, time.Time{})
	var deadline <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return ErrPairing
		case <-deadline:
			return ErrPairing
		case item, ok := <-ch:
			if !ok || ctx.Err() != nil {
				return ErrPairing
			}
			if item.Event == wa.QRChannelSuccess.Event && deadline != nil {
				return nil
			}
			if item.Event != wa.QRChannelEventCode || deadline != nil || item.Code == "" || item.Timeout <= 0 {
				return ErrPairing
			}
			until := time.Now().Add(item.Timeout)
			deadline = time.After(item.Timeout)
			png, err := qrcode.Encode(item.Code, qrcode.Medium, 512)
			if err != nil {
				return ErrPairing
			}
			d.window(ctx, until)
			if show(png) != nil {
				return ErrPairing
			}
		}
	}
}
