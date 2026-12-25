// Package core ties accounts (rclone remotes), Cloud SSD drives (blockfs)
// and WinFsp mounts together and exposes them through the local rc API.
package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BxiiDN/AllClouds/engine/internal/blockfs"
	"github.com/BxiiDN/AllClouds/engine/internal/cloudfiles"
	"github.com/BxiiDN/AllClouds/engine/internal/fusefs"
	"github.com/BxiiDN/AllClouds/engine/internal/rstore"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/operations"
)

// RootFolder is the folder AllCloud uses inside every cloud account.
const RootFolder = "AllCloud"

// Options configure the manager.
type Options struct {
	DataDir string
	// TestStores maps account ids to local folders. Only used by the
	// automated tests, where a local folder stands in for a cloud account.
	TestStores map[string]string
	// TestCloudFiles maps account ids to local folders standing in for the
	// account root shown under \Cloud Files (automated tests only).
	TestCloudFiles map[string]string
}

type accountRT struct {
	cfg       AccountConfig
	store     *rstore.Store
	root      fs.Fs // the whole account, for \Cloud Files (nil until connected)
	status    string
	err       string
	usage     blockfs.Usage
	latencyMs float64
	checked   time.Time
}

type driveRT struct {
	cfg    DriveConfig
	fs     *blockfs.FS
	mount  *fusefs.Mount
	status string
	err    string
}

// Manager owns all accounts and drives.
type Manager struct {
	opt     Options
	cfg     *Config
	storage *secureStorage

	mu       sync.Mutex
	accounts map[string]*accountRT
	drives   map[string]*driveRT

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func logf(format string, args ...any) { fs.Logf("allcloud", format, args...) }

// New loads configuration and encrypted credentials.
func New(opt Options) (*Manager, error) {
	for _, d := range []string{opt.DataDir, filepath.Join(opt.DataDir, "meta"), filepath.Join(opt.DataDir, "secrets")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	cfg, err := loadConfig(opt.DataDir)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	st := newSecureStorage(filepath.Join(opt.DataDir, "secrets"))
	// rclone only accepts a custom storage when a config path is set; the
	// file itself is never written because our storage handles Save.
	if err := config.SetConfigPath(filepath.Join(opt.DataDir, "secrets", "rclone.conf")); err != nil {
		return nil, err
	}
	config.SetData(st)
	if err := st.Load(); err != nil {
		return nil, err
	}
	_ = config.LoadedData()
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{opt: opt, cfg: cfg, storage: st, accounts: map[string]*accountRT{}, drives: map[string]*driveRT{},
		ctx: ctx, cancel: cancel}
	for _, a := range cfg.Accounts {
		m.accounts[a.ID] = &accountRT{cfg: a, status: "connecting"}
	}
	for _, d := range cfg.Drives {
		m.drives[d.ID] = &driveRT{cfg: d, status: "unmounted"}
	}
	applyLimits(cfg.Settings)
	return m, nil
}

func applyLimits(s Settings) { rstore.SetLimits(s.DownloadLimitK*1024, s.UploadLimitK*1024) }

func newID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func section(id string) string { return "acct_" + id }

// Start connects accounts and mounts auto-mount drives in the background.
func (m *Manager) Start() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.accounts))
	for id := range m.accounts {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			if m.connect(id) == nil {
				m.probe(id) // capacity and latency right away for the dashboard
			}
		}(id)
	}
	wg.Wait()
	m.autoMount()
	m.wg.Add(1)
	go m.supervise()
}

// connect creates the rclone Fs of an account and checks it.
func (m *Manager) connect(id string) error {
	m.mu.Lock()
	a := m.accounts[id]
	m.mu.Unlock()
	if a == nil {
		return errors.New("unknown account")
	}
	remote := section(id) + ":" + RootFolder
	if dir, ok := m.opt.TestStores[id]; ok {
		remote = filepath.ToSlash(dir)
	}
	// Backends keep the context given to NewFs for later work such as OAuth
	// token refreshes, so it must live as long as the engine, not just as
	// long as this call. The time limit is applied by waiting instead.
	type result struct {
		f   fs.Fs
		err error
	}
	open := func() (fs.Fs, error) {
		ch := make(chan result, 1)
		go func() {
			f, err := fs.NewFs(m.ctx, remote)
			ch <- result{f, err}
		}()
		select {
		case r := <-ch:
			return r.f, r.err
		case <-time.After(2 * time.Minute):
			return nil, errors.New("connecting timed out")
		case <-m.ctx.Done():
			return nil, m.ctx.Err()
		}
	}
	f, err := open()
	if err != nil && a.cfg.Provider == ProviderDrive && strings.Contains(err.Error(), "unauthorized_client") {
		f, err = m.repairDriveClient(id, open, f, err)
	}
	if errors.Is(err, fs.ErrorIsFile) {
		err = fmt.Errorf("%s is a file in this account, not a folder", RootFolder)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	a.checked = time.Now()
	if err != nil {
		a.status, a.err = "error", redact(err.Error())
		logf("account %s (%s): %v", id, a.cfg.Provider, a.err)
		return err
	}
	if a.store == nil {
		a.store = rstore.New(id, f)
	} else {
		a.store.SetFs(f) // mounted drives keep the same store and get the new connection
	}
	a.status, a.err = "online", ""
	go m.connectRoot(id)
	return nil
}

// connectRoot opens the account root used by \Cloud Files. Failures only
// affect Cloud Files; the drive itself keeps working.
func (m *Manager) connectRoot(id string) {
	remote := section(id) + ":"
	if dir, ok := m.opt.TestCloudFiles[id]; ok {
		remote = filepath.ToSlash(dir)
	} else if _, test := m.opt.TestStores[id]; test {
		return
	}
	f, err := fs.NewFs(m.ctx, remote) // long-lived context: see connect
	if errors.Is(err, fs.ErrorIsFile) {
		err = nil
	}
	if err != nil {
		logf("account %s: Cloud Files unavailable: %v", id, redact(err.Error()))
		return
	}
	m.mu.Lock()
	if a := m.accounts[id]; a != nil {
		a.root = f
	}
	m.mu.Unlock()
}

func (m *Manager) rootOf(id string) fs.Fs {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a := m.accounts[id]; a != nil {
		return a.root
	}
	return nil
}

// redact removes anything that looks like a credential from error text.
func redact(s string) string {
	for _, k := range []string{"access_token", "refresh_token", "ndus=", "cookie", "Bearer "} {
		if i := strings.Index(strings.ToLower(s), strings.ToLower(k)); i >= 0 {
			return s[:i] + "[redacted]"
		}
	}
	return s
}

// supervise reconnects failed accounts, measures latency and remounts.
func (m *Manager) supervise() {
	defer m.wg.Done()
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-tick.C:
		}
		m.mu.Lock()
		var ids []string
		for id, a := range m.accounts {
			if a.status != "online" || time.Since(a.checked) > time.Minute {
				ids = append(ids, id)
			}
		}
		m.mu.Unlock()
		for _, id := range ids {
			m.probe(id)
		}
		m.autoMount()
	}
}

// probe measures the round trip of a capacity request (connection status
// and latency shown in the dashboard).
func (m *Manager) probe(id string) {
	m.mu.Lock()
	a := m.accounts[id]
	m.mu.Unlock()
	if a == nil {
		return
	}
	if a.store == nil {
		_ = m.connect(id)
		return
	}
	ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
	defer cancel()
	start := time.Now()
	u, err := a.store.Usage(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	a.checked = time.Now()
	if err != nil {
		a.status, a.err = "offline", redact(err.Error())
		m.mu.Unlock()
		// rebuild the connection (fresh token source, new HTTP client); if
		// the network is still down the old connection is kept
		if m.connect(id) == nil {
			cctx, ccancel := context.WithTimeout(m.ctx, 30*time.Second)
			u2, err2 := a.store.Usage(cctx)
			ccancel()
			m.mu.Lock()
			if err2 == nil {
				a.status, a.err, a.usage = "online", "", u2
			} else {
				a.status, a.err = "offline", redact(err2.Error())
			}
			return
		}
		m.mu.Lock()
		if a.status == "error" {
			a.status = "offline"
		}
		return
	}
	a.status, a.err, a.usage = "online", "", u
	a.latencyMs = float64(time.Since(start).Microseconds()) / 1000
}

func (m *Manager) autoMount() {
	m.mu.Lock()
	var ids []string
	for id, d := range m.drives {
		if d.cfg.AutoMount && (d.status == "unmounted" || d.status == "error") {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		if err := m.Mount(id); err != nil {
			logf("auto-mount %s: %v", id, err)
		}
	}
}

// ---------------------------------------------------------------------------
// accounts

// AddAccount stores credentials (encrypted), verifies them and registers
// the account. params: drive -> token, client_id, client_secret;
// terabox -> cookie.
func (m *Manager) AddAccount(provider, label string, params map[string]string) (AccountConfig, error) {
	id := newID()
	sec := section(id)
	switch provider {
	case ProviderDrive:
		if params["token"] == "" {
			return AccountConfig{}, errors.New("missing OAuth token")
		}
		m.storage.SetValue(sec, "type", "drive")
		// full Drive access, so \Cloud Files can show the files already in the account
		m.storage.SetValue(sec, "scope", "drive")
		m.storage.SetValue(sec, "token", params["token"])
		if params["client_id"] != "" {
			m.storage.SetValue(sec, "client_id", params["client_id"])
			m.storage.SetValue(sec, "client_secret", params["client_secret"])
		}
	case ProviderTeraBox:
		if !strings.Contains(params["cookie"], "ndus=") {
			return AccountConfig{}, errors.New("TeraBox session cookie missing; please sign in again")
		}
		m.storage.SetValue(sec, "type", "terabox")
		m.storage.SetValue(sec, "cookie", params["cookie"])
	default:
		return AccountConfig{}, fmt.Errorf("unknown provider %q", provider)
	}
	if err := m.storage.Save(); err != nil {
		m.storage.DeleteSection(sec)
		return AccountConfig{}, fmt.Errorf("saving credentials: %w", err)
	}
	if label == "" {
		label = map[string]string{ProviderDrive: "Google Drive", ProviderTeraBox: "TeraBox"}[provider]
	}
	ac := AccountConfig{ID: id, Provider: provider, Label: label, Added: time.Now().Unix()}
	m.mu.Lock()
	m.accounts[id] = &accountRT{cfg: ac, status: "connecting"}
	m.mu.Unlock()
	if err := m.connect(id); err != nil {
		m.mu.Lock()
		delete(m.accounts, id)
		m.mu.Unlock()
		m.storage.DeleteSection(sec)
		return AccountConfig{}, err
	}
	m.probe(id)
	m.cfg.mu.Lock()
	m.cfg.Accounts = append(m.cfg.Accounts, ac)
	err := m.cfg.save()
	m.cfg.mu.Unlock()
	return ac, err
}

// ReauthAccount replaces the sign-in of an existing account (for example to
// grant access to its existing files). Drives using it keep working.
func (m *Manager) ReauthAccount(id string, params map[string]string) error {
	m.mu.Lock()
	a := m.accounts[id]
	m.mu.Unlock()
	if a == nil {
		return errors.New("unknown account")
	}
	sec := section(id)
	// keep the old sign-in so it can be restored if the new one does not work
	old := map[string]string{}
	for _, k := range m.storage.GetKeyList(sec) {
		old[k], _ = m.storage.GetValue(sec, k)
	}
	restore := func() {
		for _, k := range m.storage.GetKeyList(sec) {
			if _, ok := old[k]; !ok {
				m.storage.DeleteKey(sec, k)
			}
		}
		for k, v := range old {
			m.storage.SetValue(sec, k, v)
		}
		_ = m.storage.Save()
	}
	switch a.cfg.Provider {
	case ProviderDrive:
		if params["token"] == "" {
			return errors.New("missing OAuth token")
		}
		m.storage.SetValue(sec, "token", params["token"])
		m.storage.SetValue(sec, "scope", "drive")
		// The token only works with the OAuth client that issued it: store
		// exactly that client, and drop a previous custom client when the
		// sign-in used the built-in one (otherwise token refresh fails with
		// "unauthorized_client").
		if params["client_id"] != "" {
			m.storage.SetValue(sec, "client_id", params["client_id"])
			m.storage.SetValue(sec, "client_secret", params["client_secret"])
		} else {
			m.storage.DeleteKey(sec, "client_id")
			m.storage.DeleteKey(sec, "client_secret")
		}
	case ProviderTeraBox:
		if !strings.Contains(params["cookie"], "ndus=") {
			return errors.New("TeraBox session cookie missing; please sign in again")
		}
		m.storage.SetValue(sec, "cookie", params["cookie"])
	default:
		return errors.New("this account cannot be signed in again")
	}
	if err := m.storage.Save(); err != nil {
		restore()
		return fmt.Errorf("saving credentials: %w", err)
	}
	if err := m.connect(id); err != nil {
		restore()
		_ = m.connect(id)
		return err
	}
	m.probe(id)
	return nil
}

// repairDriveClient handles a Google token that was issued to a different
// OAuth client than the one stored with the account ("unauthorized_client",
// e.g. after signing in again with the built-in client while a custom one
// was stored). It retries without the stored custom client and keeps that
// only if it works; otherwise the stored values are left as they were.
func (m *Manager) repairDriveClient(id string, open func() (fs.Fs, error), f fs.Fs, err error) (fs.Fs, error) {
	sec := section(id)
	cid, ok := m.storage.GetValue(sec, "client_id")
	if !ok || cid == "" {
		return f, err
	}
	csec, _ := m.storage.GetValue(sec, "client_secret")
	m.storage.DeleteKey(sec, "client_id")
	m.storage.DeleteKey(sec, "client_secret")
	f2, err2 := open()
	if err2 != nil {
		m.storage.SetValue(sec, "client_id", cid)
		m.storage.SetValue(sec, "client_secret", csec)
		return f, err
	}
	if serr := m.storage.Save(); serr != nil {
		logf("account %s: saving repaired sign-in: %v", id, serr)
	}
	logf("account %s: the stored OAuth client did not issue this sign-in; using the client that did", id)
	return f2, nil
}

// RenameAccount changes the display label.
func (m *Manager) RenameAccount(id, label string) error {
	m.cfg.mu.Lock()
	defer m.cfg.mu.Unlock()
	for i := range m.cfg.Accounts {
		if m.cfg.Accounts[i].ID == id {
			m.cfg.Accounts[i].Label = label
			m.mu.Lock()
			if a := m.accounts[id]; a != nil {
				a.cfg.Label = label
			}
			m.mu.Unlock()
			return m.cfg.save()
		}
	}
	return errors.New("unknown account")
}

// RemoveAccount forgets an account (its cloud data is left untouched).
func (m *Manager) RemoveAccount(id string) error {
	m.cfg.mu.Lock()
	defer m.cfg.mu.Unlock()
	for _, d := range m.cfg.Drives {
		for _, a := range d.Accounts {
			if a == id {
				return fmt.Errorf("account is used by drive %s (%s:), remove the drive first", d.Name, d.Letter)
			}
		}
	}
	out := m.cfg.Accounts[:0]
	for _, a := range m.cfg.Accounts {
		if a.ID != id {
			out = append(out, a)
		}
	}
	m.cfg.Accounts = out
	m.mu.Lock()
	delete(m.accounts, id)
	m.mu.Unlock()
	m.storage.DeleteSection(section(id))
	return m.cfg.save()
}

// ---------------------------------------------------------------------------
// drives

// CreateDrive registers a new Cloud SSD drive.
func (m *Manager) CreateDrive(name, letter string, accounts []string, blockSize int64, autoMount bool) (DriveConfig, error) {
	letter = strings.ToUpper(strings.TrimSuffix(strings.TrimSpace(letter), ":"))
	if len(letter) != 1 || letter[0] < 'D' || letter[0] > 'Z' {
		return DriveConfig{}, errors.New("drive letter must be D-Z")
	}
	if len(accounts) == 0 {
		return DriveConfig{}, errors.New("select at least one cloud account")
	}
	if blockSize == 0 {
		blockSize = 4 << 20
	}
	if err := (blockfs.Layout{DriveID: "x", BlockSize: blockSize}).Validate(); err != nil {
		return DriveConfig{}, err
	}
	m.mu.Lock()
	for _, a := range accounts {
		if m.accounts[a] == nil {
			m.mu.Unlock()
			return DriveConfig{}, fmt.Errorf("unknown account %s", a)
		}
	}
	for _, d := range m.drives {
		if d.cfg.Letter == letter {
			m.mu.Unlock()
			return DriveConfig{}, fmt.Errorf("letter %s: is already used by drive %s", letter, d.cfg.Name)
		}
	}
	m.mu.Unlock()
	if name == "" {
		name = "AllCloud"
	}
	d := DriveConfig{ID: newID(), Name: name, Letter: letter, Accounts: accounts, BlockSize: blockSize,
		AutoMount: autoMount, Created: time.Now().Unix()}
	m.cfg.mu.Lock()
	m.cfg.Drives = append(m.cfg.Drives, d)
	err := m.cfg.save()
	m.cfg.mu.Unlock()
	if err != nil {
		return d, err
	}
	m.mu.Lock()
	m.drives[d.ID] = &driveRT{cfg: d, status: "unmounted"}
	m.mu.Unlock()
	return d, nil
}

// FoundDrive is a drive found in the cloud that is not configured here.
type FoundDrive struct {
	ID        string   `json:"id"`
	Accounts  []string `json:"accounts"`
	BlockSize int64    `json:"blockSize"`
	Error     string   `json:"error,omitempty"`
}

// Discover lists drives whose data exists in the connected accounts but
// which are not configured on this PC.
func (m *Manager) Discover(ctx context.Context) []FoundDrive {
	m.mu.Lock()
	known := map[string]bool{}
	for id := range m.drives {
		known[id] = true
	}
	stores := map[string]*rstore.Store{}
	for id, a := range m.accounts {
		if a.store != nil {
			stores[id] = a.store
		}
	}
	m.mu.Unlock()
	found := map[string][]string{}
	for aid, s := range stores {
		ids, err := s.DriveIDs(ctx)
		if err != nil {
			continue
		}
		for _, id := range ids {
			if !known[id] {
				found[id] = append(found[id], aid)
			}
		}
	}
	out := []FoundDrive{}
	for id, accts := range found {
		sort.Strings(accts)
		fd := FoundDrive{ID: id, Accounts: accts}
		var ss []blockfs.Store
		for _, a := range accts {
			ss = append(ss, stores[a])
		}
		l, err := blockfs.ProbeLayout(ctx, blockfs.NewPool(ss...), id)
		if err != nil {
			fd.Error = redact(err.Error())
		} else {
			fd.BlockSize = l.BlockSize
		}
		out = append(out, fd)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// AttachDrive registers an existing cloud drive found by Discover.
func (m *Manager) AttachDrive(id, name, letter string, accounts []string) (DriveConfig, error) {
	for _, f := range m.Discover(m.ctx) {
		if f.ID != id {
			continue
		}
		if f.BlockSize == 0 {
			return DriveConfig{}, fmt.Errorf("drive %s cannot be read: %s", id, f.Error)
		}
		if len(accounts) == 0 {
			accounts = f.Accounts
		}
		d, err := m.CreateDrive(name, letter, accounts, f.BlockSize, true)
		if err != nil {
			return d, err
		}
		// re-key the new config entry to the existing drive id
		m.cfg.mu.Lock()
		for i := range m.cfg.Drives {
			if m.cfg.Drives[i].ID == d.ID {
				m.cfg.Drives[i].ID = id
			}
		}
		err = m.cfg.save()
		m.cfg.mu.Unlock()
		m.mu.Lock()
		rt := m.drives[d.ID]
		delete(m.drives, d.ID)
		d.ID = id
		rt.cfg.ID = id
		m.drives[id] = rt
		m.mu.Unlock()
		return d, err
	}
	return DriveConfig{}, fmt.Errorf("drive %s was not found in the connected accounts", id)
}

// UpdateDrive changes name, letter or auto-mount of an unmounted drive.
func (m *Manager) UpdateDrive(id, name, letter string, autoMount bool) error {
	m.mu.Lock()
	d := m.drives[id]
	if d == nil {
		m.mu.Unlock()
		return errors.New("unknown drive")
	}
	letter = strings.ToUpper(strings.TrimSuffix(letter, ":"))
	if letter != "" && letter != d.cfg.Letter && d.status == "mounted" {
		m.mu.Unlock()
		return errors.New("unmount the drive before changing its letter")
	}
	if name != "" {
		d.cfg.Name = name
	}
	if letter != "" {
		d.cfg.Letter = letter
	}
	d.cfg.AutoMount = autoMount
	nd := d.cfg
	m.mu.Unlock()
	m.cfg.mu.Lock()
	defer m.cfg.mu.Unlock()
	for i := range m.cfg.Drives {
		if m.cfg.Drives[i].ID == id {
			m.cfg.Drives[i] = nd
		}
	}
	return m.cfg.save()
}

// Mount opens a drive and attaches it to its drive letter.
func (m *Manager) Mount(id string) error {
	m.mu.Lock()
	d := m.drives[id]
	if d == nil {
		m.mu.Unlock()
		return errors.New("unknown drive")
	}
	if d.status == "mounted" || d.status == "mounting" || d.status == "flushing" {
		m.mu.Unlock()
		return nil
	}
	var stores []blockfs.Store
	for _, aid := range d.cfg.Accounts {
		a := m.accounts[aid]
		if a == nil || a.store == nil {
			m.mu.Unlock()
			return fmt.Errorf("account %s is not connected", aid)
		}
		stores = append(stores, a.store)
	}
	d.status, d.err = "mounting", ""
	cfg := d.cfg
	m.mu.Unlock()

	fail := func(err error) error {
		m.mu.Lock()
		d.status, d.err = "error", redact(err.Error())
		m.mu.Unlock()
		return err
	}
	if inUse(cfg.Letter) {
		return fail(fmt.Errorf("drive letter %s: is in use by another device", cfg.Letter))
	}
	for _, s := range stores {
		go func(s *rstore.Store) { _, _ = s.Warm(m.ctx, cfg.ID) }(s.(*rstore.Store))
	}
	b, err := blockfs.Open(blockfs.Config{
		Layout:  blockfs.Layout{DriveID: cfg.ID, BlockSize: cfg.BlockSize},
		Tuning:  m.Settings().EffectiveTuning(),
		MetaDir: filepath.Join(m.opt.DataDir, "meta", cfg.ID),
		Pool:    blockfs.NewPool(stores...),
		Logf:    func(f string, a ...any) { logf("[%s] "+f, append([]any{cfg.Letter}, a...)...) },
	})
	if err != nil {
		return fail(err)
	}
	fsys := fusefs.New(b, func(f string, a ...any) { logf("[%s] "+f, append([]any{cfg.Letter}, a...)...) })
	fsys.SetCloudFiles(m.cloudFilesFor(cfg))
	mnt, err := fusefs.Start(fsys, cfg.Letter+":", fusefs.MountOptions(cfg.Name, cfg.ID))
	if err != nil {
		_ = b.Close(context.Background())
		return fail(err)
	}
	m.mu.Lock()
	d.fs, d.mount, d.status = b, mnt, "mounted"
	m.mu.Unlock()
	logf("drive %s mounted on %s:", cfg.Name, cfg.Letter)
	go func() {
		<-mnt.Done()
		m.mu.Lock()
		if d.mount == mnt && d.status == "mounted" {
			d.status, d.err = "error", "the mount ended unexpectedly"
			d.mount = nil
		}
		m.mu.Unlock()
	}()
	return nil
}

// cloudFilesFor builds the \Cloud Files tree of a drive: one folder per
// account of the drive, showing the files already stored in that account.
func (m *Manager) cloudFilesFor(cfg DriveConfig) *cloudfiles.FS {
	m.mu.Lock()
	var labels []string
	for _, aid := range cfg.Accounts {
		label := aid
		if a := m.accounts[aid]; a != nil {
			label = a.cfg.Label
		}
		labels = append(labels, label)
	}
	m.mu.Unlock()
	names := cloudfiles.MakeNames(labels)
	accts := make([]cloudfiles.Account, len(cfg.Accounts))
	for i, aid := range cfg.Accounts {
		aid := aid
		accts[i] = cloudfiles.Account{Name: names[i], Root: func() fs.Fs { return m.rootOf(aid) }}
	}
	return cloudfiles.New(m.ctx, accts, func(f string, a ...any) { logf("[%s] "+f, append([]any{cfg.Letter}, a...)...) })
}

// Unmount detaches a drive and uploads every pending write. If the upload
// cannot finish (offline) the data stays in RAM and is retried; it is never
// discarded.
func (m *Manager) Unmount(id string) error {
	m.mu.Lock()
	d := m.drives[id]
	if d == nil {
		m.mu.Unlock()
		return errors.New("unknown drive")
	}
	if d.fs == nil {
		d.status = "unmounted"
		m.mu.Unlock()
		return nil
	}
	mnt, b := d.mount, d.fs
	d.status = "flushing"
	m.mu.Unlock()
	if mnt != nil {
		mnt.Unmount()
	}
	ctx, cancel := context.WithTimeout(m.ctx, 15*time.Minute)
	defer cancel()
	err := b.Close(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		d.status, d.err = "flushing", "pending uploads: "+redact(err.Error())
		d.mount = nil
		go m.retryClose(d, b)
		return fmt.Errorf("drive detached, but %s of data is still being uploaded: %w", humanBytes(b.DirtyBytes()), err)
	}
	d.fs, d.mount, d.status, d.err = nil, nil, "unmounted", ""
	return nil
}

func (m *Manager) retryClose(d *driveRT, b *blockfs.FS) {
	for {
		select {
		case <-time.After(30 * time.Second):
		case <-m.ctx.Done():
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		err := b.Close(ctx)
		cancel()
		if err == nil {
			m.mu.Lock()
			if d.fs == b {
				d.fs, d.status, d.err = nil, "unmounted", ""
			}
			m.mu.Unlock()
			return
		}
	}
}

// DeleteDrive removes a drive from AllCloud. With purge, its data is also
// deleted from every account (irreversible; the app asks the user first).
func (m *Manager) DeleteDrive(id string, purge bool) error {
	m.mu.Lock()
	d := m.drives[id]
	if d == nil {
		m.mu.Unlock()
		return errors.New("unknown drive")
	}
	if d.fs != nil {
		m.mu.Unlock()
		return errors.New("unmount the drive first")
	}
	var stores []*rstore.Store
	for _, aid := range d.cfg.Accounts {
		if a := m.accounts[aid]; a != nil && a.store != nil {
			stores = append(stores, a.store)
		}
	}
	m.mu.Unlock()
	if purge {
		for _, s := range stores {
			ctx, cancel := context.WithTimeout(m.ctx, 30*time.Minute)
			err := operations.Purge(ctx, s.Fs(), "allcloud/"+id)
			cancel()
			if err != nil && !errors.Is(err, fs.ErrorDirNotFound) {
				return fmt.Errorf("deleting data on %s: %w", s.ID(), err)
			}
		}
	}
	m.mu.Lock()
	delete(m.drives, id)
	m.mu.Unlock()
	_ = os.RemoveAll(filepath.Join(m.opt.DataDir, "meta", id))
	m.cfg.mu.Lock()
	defer m.cfg.mu.Unlock()
	out := m.cfg.Drives[:0]
	for _, x := range m.cfg.Drives {
		if x.ID != id {
			out = append(out, x)
		}
	}
	m.cfg.Drives = out
	return m.cfg.save()
}

// Drive returns a mounted drive's file system.
func (m *Manager) Drive(id string) (*blockfs.FS, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.drives[id]
	if d == nil || d.fs == nil {
		return nil, errors.New("drive is not mounted")
	}
	return d.fs, nil
}

// ---------------------------------------------------------------------------
// settings and status

// Settings returns a copy of the settings.
func (m *Manager) Settings() Settings {
	m.cfg.mu.Lock()
	defer m.cfg.mu.Unlock()
	return m.cfg.Settings
}

// SetSettings stores settings and applies them to mounted drives.
func (m *Manager) SetSettings(s Settings) error {
	if s.Mode == "" {
		s.Mode = blockfs.ModeBalanced
	}
	m.cfg.mu.Lock()
	m.cfg.Settings = s
	err := m.cfg.save()
	m.cfg.mu.Unlock()
	t := s.EffectiveTuning()
	m.mu.Lock()
	for _, d := range m.drives {
		if d.fs != nil {
			d.fs.SetTuning(t)
		}
	}
	m.mu.Unlock()
	applyLimits(s)
	return err
}

// AccountStatus is reported to the UI.
type AccountStatus struct {
	AccountConfig
	Status    string  `json:"status"`
	Error     string  `json:"error,omitempty"`
	Total     int64   `json:"total"`
	Used      int64   `json:"used"`
	Free      int64   `json:"free"`
	LatencyMs float64 `json:"latencyMs"`
	// ExistingFiles is false for Google accounts signed in with the older
	// drive.file permission, which cannot see files AllCloud did not create.
	ExistingFiles bool `json:"existingFiles"`
}

// DriveStatus is reported to the UI.
type DriveStatus struct {
	DriveConfig
	Status string                 `json:"status"`
	Error  string                 `json:"error,omitempty"`
	Total  int64                  `json:"total"`
	Used   int64                  `json:"used"`
	Free   int64                  `json:"free"`
	Stats  *blockfs.StatsSnapshot `json:"stats,omitempty"`
}

// Status describes everything.
type Status struct {
	Accounts []AccountStatus `json:"accounts"`
	Drives   []DriveStatus   `json:"drives"`
	Settings Settings        `json:"settings"`
	Tuning   blockfs.Tuning  `json:"tuning"`
	Version  string          `json:"version"`
	Time     int64           `json:"time"`
}

// Version is set by the main package.
var Version = "dev"

// Status returns the current state.
func (m *Manager) Status() Status {
	s := m.Settings()
	out := Status{Settings: s, Tuning: s.EffectiveTuning(), Version: Version, Time: time.Now().UnixMilli(),
		Accounts: []AccountStatus{}, Drives: []DriveStatus{}}
	m.mu.Lock()
	usage := map[string]blockfs.Usage{}
	for _, a := range m.accounts {
		scope, _ := m.storage.GetValue(section(a.cfg.ID), "scope")
		out.Accounts = append(out.Accounts, AccountStatus{AccountConfig: a.cfg, Status: a.status, Error: a.err,
			Total: a.usage.Total, Used: a.usage.Used, Free: a.usage.Free, LatencyMs: a.latencyMs,
			ExistingFiles: a.cfg.Provider != ProviderDrive || scope != "drive.file"})
		usage[a.cfg.ID] = a.usage
	}
	type pending struct {
		i int
		b *blockfs.FS
	}
	var withFS []pending
	for _, d := range m.drives {
		ds := DriveStatus{DriveConfig: d.cfg, Status: d.status, Error: d.err}
		for _, aid := range d.cfg.Accounts {
			u := usage[aid]
			ds.Total += max(u.Total, 0)
			ds.Used += max(u.Used, 0)
			ds.Free += max(u.Free, 0)
		}
		out.Drives = append(out.Drives, ds)
		if d.fs != nil {
			withFS = append(withFS, pending{len(out.Drives) - 1, d.fs})
		}
	}
	m.mu.Unlock()
	for _, p := range withFS {
		st := p.b.Stats()
		out.Drives[p.i].Stats = &st
	}
	sort.Slice(out.Accounts, func(i, j int) bool { return out.Accounts[i].Added < out.Accounts[j].Added })
	sort.Slice(out.Drives, func(i, j int) bool { return out.Drives[i].Letter < out.Drives[j].Letter })
	return out
}

// Shutdown unmounts all drives safely.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	var ids []string
	for id, d := range m.drives {
		if d.fs != nil {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			if err := m.Unmount(id); err != nil {
				logf("shutdown: %v", err)
			}
		}(id)
	}
	wg.Wait()
	m.cancel()
	m.wg.Wait()
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%d KiB", n>>10)
	}
}
