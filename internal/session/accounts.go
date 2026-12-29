package session

import (
	"context"
	"database/sql"
	"errors"
	"github.com/mrahmadt/yana-whatsapp/internal/store"
	"go.mau.fi/whatsmeow/types/events"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var ErrRestricted = errors.New("device stopped; check account status")
var ErrOffline = errors.New("account unavailable")

type Manager struct {
	root   string
	mu     sync.Mutex
	slots  map[string]*Account
	closed bool
}

type Account struct {
	device                                            *Device
	dir                                               string
	db                                                *sql.DB
	ready                                             chan struct{}
	mu                                                sync.Mutex
	identity                                          string
	messages                                          *store.Store
	active, fresh, online, stopped, loggedOut, closed bool
	gap                                               bool
	lastSync                                          time.Time
}

func NewManager(root string) *Manager {
	return &Manager{root: root, slots: make(map[string]*Account)}
}

func (m *Manager) open(ctx context.Context, id string, restore bool) (*Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || !filepath.IsLocal(id) || filepath.Base(id) != id || id == "." || m.slots[id] != nil {
		return nil, ErrPairing
	}
	dir := filepath.Join(m.root, id)
	if _, err := os.Stat(filepath.Join(dir, "restricted")); !os.IsNotExist(err) {
		return nil, ErrRestricted
	}
	binding, err := os.ReadFile(filepath.Join(dir, "identity"))
	fresh := os.IsNotExist(err)
	if err != nil && !fresh {
		return nil, err
	}
	if restore && fresh || !fresh && len(binding) == 0 {
		return nil, ErrIdentity
	}
	d, err := Open(ctx, dir, string(binding))
	if err != nil {
		return nil, err
	}
	db, err := messageDB(dir)
	if err != nil {
		d.Close()
		return nil, err
	}
	a := &Account{dir: dir, device: d, db: db, identity: string(binding), active: restore, fresh: fresh, ready: make(chan struct{})}
	if !fresh {
		// Never create a replacement collection with a new boundary after data loss.
		if a.messages, err = store.Reopen(db, a.identity); err != nil {
			a.close()
			return nil, err
		}
		if err = a.messages.Purge(time.Now()); err != nil {
			a.close()
			return nil, err
		}
	}
	m.slots[id] = a
	return a, nil
}

func (a *Account) observe(event any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.stopped || a.loggedOut {
		return
	}
	now := time.Now().UTC()
	switch e := event.(type) {
	case *events.Connected:
		identity := a.device.Identity()
		if identity == "" || a.identity != "" && a.identity != identity {
			a.fail(false)
			return
		}
		if a.messages == nil {
			s, err := store.Bind(a.db, identity, now)
			if err != nil || os.WriteFile(filepath.Join(a.dir, "identity"), []byte(identity), 0600) != nil {
				a.fail(false)
				return
			}
			a.identity = identity
			a.messages = s
		}
		a.online = true
		a.signal()
	case *events.Disconnected:
		a.online = false
	case *events.LoggedOut:
		a.loggedOut = true
		if e.Reason != 0 && e.Reason != events.ConnectFailureLoggedOut {
			a.fail(restricted(e.Reason))
			return
		}
		a.online = false
		a.signal()
	case *events.TemporaryBan:
		a.fail(true)
	case *events.ConnectFailure:
		a.fail(restricted(e.Reason))
	case events.PermanentDisconnect:
		a.fail(false)
	case *events.OfflineSyncCompleted:
		a.lastSync = now
	case *events.Message, *events.HistorySync:
		if a.messages == nil || ingest(a.device.lifetime, a.device.client, a.messages, event, now) != nil {
			a.gap = true
		}
	}
}

func (a *Account) signal() {
	select {
	case <-a.ready:
	default:
		close(a.ready)
	}
}

func restricted(reason events.ConnectFailureReason) bool {
	return reason == events.ConnectFailureTempBanned || reason == events.ConnectFailureMainDeviceGone || reason == events.ConnectFailureUnknownLogout
}

func (a *Account) fail(persist bool) {
	a.online = false
	a.stopped = true
	a.device.stop()
	marker := "stop"
	if a.loggedOut {
		marker = "logged-out"
	}
	if persist && os.WriteFile(filepath.Join(a.dir, "restricted"), []byte(marker), 0600) != nil {
		a.gap = true
	}
	a.signal()
}

func (a *Account) close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	a.online = false
	a.active = false
	a.signal()
	a.mu.Unlock()
	a.device.Close()
	a.db.Close()
}

// Restore starts only slots with a saved authorization. Restart never starts a QR flow.
func (m *Manager) Restore(ctx context.Context, id string) error {
	a, err := m.open(ctx, id, true)
	if err != nil {
		return err
	}
	if !a.device.Linked() {
		a.mu.Lock()
		a.loggedOut = true
		a.mu.Unlock()
		return ErrOffline
	}
	c := a.device.client
	c.InitialAutoReconnect = true
	c.AddEventHandler(a.observe)
	go func() {
		if c.ConnectContext(a.device.lifetime) != nil {
			a.mu.Lock()
			a.gap = true
			a.mu.Unlock()
		}
	}()
	return nil
}

func (m *Manager) Pair(ctx context.Context, id string, show func([]byte) error) (result error) {
	m.mu.Lock()
	prev := m.slots[id]
	if prev != nil {
		prev.mu.Lock()
		resume := prev.loggedOut && !prev.stopped
		live := prev.online && prev.active && !prev.closed
		prev.mu.Unlock()
		if !resume {
			m.mu.Unlock()
			if live {
				return nil
			}
			return ErrOffline
		}
		delete(m.slots, id)
		prev.close()
	}
	m.mu.Unlock()
	a, err := m.open(ctx, id, false)
	if err != nil {
		return err
	}
	defer func() {
		if result != nil {
			m.Abort(id)
		}
	}()
	if a.device.Linked() {
		return ErrPairing
	}
	if err = a.device.Pair(ctx, show, a.observe); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ErrPairing
	case <-a.ready:
		a.mu.Lock()
		defer a.mu.Unlock()
		if !a.online {
			return ErrOffline
		}
		return nil
	}
}

func (m *Manager) Activate(id string) error {
	m.mu.Lock()
	a := m.slots[id]
	m.mu.Unlock()
	if a == nil {
		return ErrOffline
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.online || a.closed || a.messages == nil {
		return ErrOffline
	}
	a.active = true
	a.fresh = false
	return nil
}

// Status can report a lost login even when Lookup denies tool access.
func (m *Manager) ConnectionState(id string) string {
	m.mu.Lock()
	a := m.slots[id]
	m.mu.Unlock()
	if a == nil {
		return "unknown"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.closed || a.stopped:
		return "unknown"
	case a.loggedOut:
		return "reconnect"
	case !a.active:
		return "unknown"
	case a.online:
		return "connected"
	default:
		return "disconnected"
	}
}

func (m *Manager) Lookup(id string) *Account {
	m.mu.Lock()
	a := m.slots[id]
	m.mu.Unlock()
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.active || a.stopped || a.loggedOut || a.closed {
		return nil
	}
	return a
}

func (m *Manager) Abort(id string) {
	m.mu.Lock()
	a := m.slots[id]
	if a == nil {
		m.mu.Unlock()
		return
	}
	a.mu.Lock()
	active, fresh, online, stopped := a.active, a.fresh, a.online, a.stopped
	a.mu.Unlock()
	if active {
		m.mu.Unlock()
		return
	}
	delete(m.slots, id)
	m.mu.Unlock()
	if online && a.device.client.IsLoggedIn() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = a.device.client.Logout(ctx)
	}
	a.close()
	if fresh && !stopped {
		_ = os.RemoveAll(a.dir)
	}
}

func (m *Manager) Disconnect(ctx context.Context, id string) error {
	m.mu.Lock()
	a := m.slots[id]
	if a == nil {
		m.mu.Unlock()
		return m.finishDisconnect(ctx, id)
	}
	delete(m.slots, id)
	m.mu.Unlock()
	defer a.close()
	a.mu.Lock()
	gone, online := a.loggedOut, a.online
	a.active = false
	a.stopped = true
	a.mu.Unlock()
	if !gone {
		if !online || a.device.client.Logout(ctx) != nil {
			return ErrOffline
		}
	}
	return nil
}

// The last grant was already disabled before a restart. Connect only to
// finish an explicit unlink, without installing collection handlers.
func (m *Manager) finishDisconnect(ctx context.Context, id string) error {
	a, err := m.open(ctx, id, true)
	if errors.Is(err, ErrRestricted) {
		// A provider logout confirms removal; a temporary restriction does not.
		marker, readErr := os.ReadFile(filepath.Join(m.root, id, "restricted"))
		if readErr == nil && string(marker) == "logged-out" {
			return nil
		}
	}
	if err != nil {
		return err
	}
	defer func() {
		m.mu.Lock()
		delete(m.slots, id)
		m.mu.Unlock()
		a.close()
	}()
	a.mu.Lock()
	a.active = false
	a.mu.Unlock()
	if !a.device.Linked() {
		return nil
	}
	c := a.device.client
	c.EnableAutoReconnect = false
	if err = c.ConnectContext(ctx); err != nil || !c.WaitForConnection(8*time.Second) {
		return ErrOffline
	}
	return c.Logout(ctx)
}

func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	for id, a := range m.slots {
		delete(m.slots, id)
		a.close()
	}
}

func messageDB(dir string) (*sql.DB, error) {
	file := url.URL{Scheme: "file", Path: filepath.Join(dir, "messages.db"), RawQuery: "_secure_delete=on&_busy_timeout=5000"}
	return sql.Open("sqlite3", file.String())
}

// Expiry applies even when a retained account is restricted or disconnected.
// Opening a message database must never reconnect a device.
func (m *Manager) Purge(now time.Time) error {
	dirs, err := os.ReadDir(m.root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	slots := make(map[string]*Account, len(m.slots))
	for id, a := range m.slots {
		slots[id] = a
	}
	m.mu.Unlock()
	var failed error
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		a := slots[dir.Name()]
		if a == nil {
			if err := purgeDetached(filepath.Join(m.root, dir.Name()), now); err != nil {
				failed = err
			}
			continue
		}
		a.mu.Lock()
		if !a.closed && a.messages != nil && a.messages.Purge(now) != nil {
			a.gap = true
			failed = errors.New("message expiry failed")
		}
		a.mu.Unlock()
	}
	return failed
}

func purgeDetached(dir string, now time.Time) error {
	identity, err := os.ReadFile(filepath.Join(dir, "identity"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	db, err := messageDB(dir)
	if err != nil {
		return err
	}
	defer db.Close()
	s, err := store.Reopen(db, string(identity))
	if err != nil {
		return err
	}
	return s.Purge(now)
}
