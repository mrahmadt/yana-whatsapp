package session

import (
	"context"
	"database/sql"
	"errors"
	"github.com/mrahmadt/yana-whatsapp/internal/store"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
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
	dial   func(*Account) error // Opens a saved login. Replaced in tests.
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
	listGroups                                        func(context.Context) ([]*types.GroupInfo, error) // Replaced in tests.
	groups                                            map[string]string
	groupsAt                                          time.Time
	pictures                                          map[string]picture
	syncing                                           bool
	addressBook, addressBookProblem                   string
}

func NewManager(root string) *Manager {
	return &Manager{root: root, slots: make(map[string]*Account), dial: func(a *Account) error {
		return a.device.client.ConnectContext(a.device.lifetime)
	}}
}

func (m *Manager) open(ctx context.Context, id string, restore bool) (*Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || !filepath.IsLocal(id) || filepath.Base(id) != id || id == "." || m.slots[id] != nil {
		return nil, ErrPairing
	}
	dir := filepath.Join(m.root, id)
	if marked, until := restriction(dir); marked && (restore || time.Now().Before(until)) {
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
	a := &Account{dir: dir, device: d, db: db, identity: string(binding), active: restore, fresh: fresh, ready: make(chan struct{}),
		listGroups: d.client.GetJoinedGroups, addressBook: "pending"}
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

// A saved restriction blocks every automatic connection. The owner may
// reconnect after its end; the end is zero when WhatsApp gave none.
func restriction(dir string) (marked bool, until time.Time) {
	text, err := os.ReadFile(filepath.Join(dir, "restricted"))
	if err != nil {
		return !os.IsNotExist(err), time.Time{}
	}
	until, _ = time.Parse(time.RFC3339, string(text))
	return true, until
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
			a.fail("")
			return
		}
		if a.messages == nil {
			s, err := store.Bind(a.db, identity, now)
			if err != nil || os.WriteFile(filepath.Join(a.dir, "identity"), []byte(identity), 0600) != nil {
				a.fail("")
				return
			}
			a.identity = identity
			a.messages = s
		}
		if err := os.Remove(filepath.Join(a.dir, "restricted")); err != nil && !os.IsNotExist(err) {
			a.gap = true
		}
		a.online = true
		a.signal()
		go a.syncAddressBook(a.fetchAddressBook)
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
		a.fail(now.Add(e.Expire).Format(time.RFC3339))
	case *events.ConnectFailure:
		a.fail(restricted(e.Reason))
	case events.PermanentDisconnect:
		a.fail("")
	case *events.AppStateSyncComplete:
		if e.Name == appstate.WAPatchCriticalUnblockLow {
			a.addressBook, a.addressBookProblem = "synced", ""
		}
	case *events.GroupInfo:
		if e.Name != nil && a.groups != nil {
			a.groups[e.JID.String()] = oneLine(e.Name.Name)
		}
	case *events.JoinedGroup:
		if a.groups != nil {
			a.groups[e.JID.String()] = oneLine(e.GroupName.Name)
		}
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

func restricted(reason events.ConnectFailureReason) string {
	if reason == events.ConnectFailureTempBanned || reason == events.ConnectFailureMainDeviceGone || reason == events.ConnectFailureUnknownLogout {
		return "stop"
	}
	return ""
}

// A marker survives a restart. Without one, the next start may connect again.
func (a *Account) fail(marker string) {
	a.online = false
	a.stopped = true
	a.device.stop()
	if marker != "" && os.WriteFile(filepath.Join(a.dir, "restricted"), []byte(marker), 0600) != nil {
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
		if m.dial(a) != nil {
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
		resume := prev.loggedOut || prev.stopped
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
	if a.device.Linked() {
		return m.resume(ctx, id, a)
	}
	defer func() {
		if result != nil {
			m.Abort(id)
		}
	}()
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

// WhatsApp still knows this login, so the owner's reconnect needs no QR code.
// A failure closes the slot without unlinking the device.
func (m *Manager) resume(ctx context.Context, id string, a *Account) error {
	c := a.device.client
	c.AddEventHandler(a.observe)
	detach := context.AfterFunc(ctx, a.device.stop)
	err := m.dial(a)
	if err == nil {
		select {
		case <-ctx.Done():
		case <-a.ready:
		}
	}
	a.mu.Lock()
	ok := detach() && err == nil && a.online
	// Its grant was approved before; no exchange is needed to restore access.
	a.active = ok
	gone := a.loggedOut
	a.mu.Unlock()
	if ok {
		return nil
	}
	if gone {
		// WhatsApp dropped this login. Closing below may stop the client's own
		// deletion; without it the next reconnect would never show a QR code.
		_ = c.Store.Delete(context.WithoutCancel(ctx))
	}
	m.mu.Lock()
	if m.slots[id] == a {
		delete(m.slots, id)
	}
	m.mu.Unlock()
	a.close()
	return ErrOffline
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
	if a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
	}
	switch {
	case a == nil || a.closed || a.stopped:
		// Only the owner can bring it back, and not during a restriction.
		if _, until := restriction(filepath.Join(m.root, id)); time.Now().Before(until) {
			return "unknown"
		}
		return "reconnect"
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
	active, fresh, online := a.active, a.fresh, a.online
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
	if fresh {
		_ = os.RemoveAll(a.dir)
	}
}

// Disconnect finishes the removal of an account whose last grant is gone.
// Nothing can reach its messages again, so they are deleted at once. The device
// keys stay until WhatsApp confirms the unlink. A restricted account cannot
// unlink; its owner can still remove it here and on the phone.
func (m *Manager) Disconnect(ctx context.Context, id string) error {
	if !filepath.IsLocal(id) || filepath.Base(id) != id || id == "." {
		return ErrPairing
	}
	dir := filepath.Join(m.root, id)
	m.mu.Lock()
	a := m.slots[id]
	delete(m.slots, id)
	m.mu.Unlock()
	gone, online := false, false
	if a != nil {
		defer a.close()
		a.mu.Lock()
		gone, online = a.loggedOut, a.online
		a.active, a.stopped, a.messages = false, true, nil
		a.mu.Unlock()
		a.db.Close()
	}
	if err := deleteMessages(dir); err != nil {
		return err
	}
	if marked, _ := restriction(dir); !gone && !marked {
		var err error
		if a == nil {
			err = unlink(ctx, dir)
		} else if !online || a.device.client.Logout(ctx) != nil {
			err = ErrOffline
		}
		if err != nil {
			return err
		}
	}
	if a != nil {
		a.close()
	}
	return os.RemoveAll(dir)
}

func deleteMessages(dir string) error {
	files, err := filepath.Glob(filepath.Join(dir, "messages.db*"))
	if err != nil {
		return err
	}
	for _, file := range files {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Connects only to finish an explicit unlink, without collection handlers.
func unlink(ctx context.Context, dir string) error {
	binding, err := os.ReadFile(filepath.Join(dir, "identity"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	d, err := Open(ctx, dir, string(binding))
	if err != nil {
		return err
	}
	defer d.Close()
	if !d.Linked() {
		return nil
	}
	c := d.client
	c.EnableAutoReconnect = false
	if c.ConnectContext(ctx) != nil || !c.WaitForConnection(8*time.Second) {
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
	if _, err := os.Stat(filepath.Join(dir, "messages.db")); os.IsNotExist(err) {
		return nil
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
