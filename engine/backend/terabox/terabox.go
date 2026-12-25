// Package terabox is an rclone backend for TeraBox (www.terabox.com).
//
// TeraBox has no public API for personal accounts. This backend uses the
// same web endpoints the TeraBox website uses, authenticated with the
// session cookie of the user's own account. The cookie is obtained by the
// AllCloud app after the user signs in on the official TeraBox login page
// (any CAPTCHA or verification step is completed by the user there). This
// backend never sees the password and never bypasses a security check.
//
// The protocol knowledge (endpoint names and parameters) was learned from
// observing the official web client and from public documentation of
// open-source projects; the implementation is original and MIT licensed.
package terabox

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/pacer"
)

const (
	appID         = "250528"
	userAgent     = "terabox;1.37.0.7;PC;PC-Windows;10.0.22631;WindowsTeraBox"
	chunkSize     = 4 << 20 // TeraBox requires 4 MiB parts (except the last)
	maxBuffered   = 64 << 20
	listPageSize  = 1000
	dirCacheTTL   = 30 * time.Second
	linkCacheTTL  = 20 * time.Minute
	minSleep      = pacer.MinSleep(20 * time.Millisecond)
	maxSleep      = pacer.MaxSleep(4 * time.Second)
	decayConstant = pacer.DecayConstant(2)
)

func init() {
	fs.Register(&fs.RegInfo{
		Name:        "terabox",
		Description: "TeraBox (session of the user's own account)",
		NewFs:       NewFs,
		Options: []fs.Option{{
			Name:      "cookie",
			Help:      "Cookie header of a signed-in TeraBox web session (must contain ndus).",
			Required:  true,
			Sensitive: true,
		}, {
			Name:     "base_url",
			Help:     "TeraBox web endpoint.",
			Default:  "https://www.terabox.com",
			Advanced: true,
		}},
	})
}

// Options are the configuration of the backend.
type Options struct {
	Cookie  string `config:"cookie"`
	BaseURL string `config:"base_url"`
}

// Fs is a TeraBox account.
type Fs struct {
	name     string
	root     string
	opt      Options
	features *fs.Features
	client   *http.Client
	noRedir  *http.Client
	pacer    *fs.Pacer

	mu          sync.Mutex
	baseURL     string
	jsToken     string
	uploadHosts []string  // upload servers, best first
	hostsAt     time.Time // when uploadHosts was looked up

	cmu      sync.Mutex
	dirCache map[string]dirEntry
	links    map[int64]linkEntry
}

type dirEntry struct {
	files []apiFile
	at    time.Time
}

type linkEntry struct {
	url string
	at  time.Time
}

// Object is a TeraBox file.
type Object struct {
	fs      *Fs
	remote  string
	size    int64
	modTime time.Time
	fsID    int64
}

type apiFile struct {
	FsID           int64  `json:"fs_id"`
	Path           string `json:"path"`
	ServerFilename string `json:"server_filename"`
	Size           int64  `json:"size"`
	Isdir          int    `json:"isdir"`
	ServerMtime    int64  `json:"server_mtime"`
	LocalMtime     int64  `json:"local_mtime"`
}

// apiError is an errno returned by the TeraBox API.
type apiError struct {
	Errno int
	Path  string
}

func (e *apiError) Error() string { return fmt.Sprintf("terabox %s: errno %d", e.Path, e.Errno) }

// httpError is an HTTP error answer. Endpoint is host and path only: query
// strings carry the session's jsToken and must not reach logs.
type httpError struct {
	Endpoint string
	Status   int
}

func (e *httpError) Error() string { return fmt.Sprintf("terabox %s: HTTP %d", e.Endpoint, e.Status) }

// endpointName returns host and path of a URL, without the query.
func endpointName(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "request"
	}
	return u.Host + u.Path
}

// redactErr removes the query string (jsToken, upload ids) from the URL in
// network errors.
func redactErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && strings.Contains(ue.URL, "?") {
		c := *ue
		c.URL = endpointName(ue.URL)
		return &c
	}
	return err
}

// NewFs creates the backend.
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	opt := new(Options)
	if err := configstruct.Set(m, opt); err != nil {
		return nil, err
	}
	if !strings.Contains(opt.Cookie, "ndus=") {
		return nil, errors.New("terabox: cookie does not contain an ndus session, please sign in again")
	}
	if opt.BaseURL == "" {
		opt.BaseURL = "https://www.terabox.com"
	}
	client := fshttp.NewClient(ctx)
	noRedir := *client
	noRedir.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	f := &Fs{
		name:     name,
		root:     strings.Trim(root, "/"),
		opt:      *opt,
		client:   client,
		noRedir:  &noRedir,
		pacer:    fs.NewPacer(ctx, pacer.NewDefault(minSleep, maxSleep, decayConstant)),
		baseURL:  strings.TrimRight(opt.BaseURL, "/"),
		dirCache: map[string]dirEntry{},
		links:    map[int64]linkEntry{},
	}
	f.features = (&fs.Features{CanHaveEmptyDirectories: true}).Fill(ctx, f)
	var resp struct {
		Errno int `json:"errno"`
	}
	if err := f.apiGet(ctx, "/api/check/login", nil, &resp); err != nil {
		return nil, fmt.Errorf("terabox: checking login: %w", err)
	}
	if resp.Errno != 0 {
		if resp.Errno == 9000 {
			return nil, errors.New("terabox: service not available in this region")
		}
		return nil, errors.New("terabox: session expired, please sign in again")
	}
	// If root points at a file, rclone expects ErrorIsFile with the parent.
	if f.root != "" {
		if _, err := f.findFile(ctx, f.root); err == nil {
			f.root = path.Dir(f.root)
			if f.root == "." {
				f.root = ""
			}
			return f, fs.ErrorIsFile
		}
	}
	return f, nil
}

// ---------------------------------------------------------------------------
// fs.Info

// Name of the remote.
func (f *Fs) Name() string { return f.name }

// Root of the remote.
func (f *Fs) Root() string { return f.root }

// String describes the remote.
func (f *Fs) String() string { return "TeraBox root '" + f.root + "'" }

// Precision of modification times.
func (f *Fs) Precision() time.Duration { return fs.ModTimeNotSupported }

// Hashes supported (none: TeraBox md5 values are not whole-file hashes).
func (f *Fs) Hashes() hash.Set { return hash.Set(hash.None) }

// Features of the backend.
func (f *Fs) Features() *fs.Features { return f.features }

func (f *Fs) abs(remote string) string {
	return "/" + strings.Trim(path.Join(f.root, remote), "/")
}

// ---------------------------------------------------------------------------
// HTTP plumbing

func (f *Fs) commonParams() url.Values {
	f.mu.Lock()
	tok := f.jsToken
	f.mu.Unlock()
	v := url.Values{}
	v.Set("app_id", appID)
	v.Set("web", "1")
	v.Set("channel", "dubox")
	v.Set("clienttype", "0")
	if tok != "" {
		v.Set("jsToken", tok)
	}
	return v
}

func (f *Fs) setHeaders(req *http.Request) {
	f.mu.Lock()
	base := f.baseURL
	f.mu.Unlock()
	req.Header.Set("Cookie", f.opt.Cookie)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Referer", base+"/")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
}

var jsTokenRes = []*regexp.Regexp{
	regexp.MustCompile(`fn%28%22([0-9A-Za-z]+)%22%29`),
	regexp.MustCompile(`fn\("([0-9A-Za-z]+)"\)`),
	regexp.MustCompile(`"jsToken"\s*:\s*"([0-9A-Za-z]+)"`),
}

// refreshJSToken reads the anti-CSRF token the web page embeds.
func (f *Fs) refreshJSToken(ctx context.Context) error {
	f.mu.Lock()
	base := f.baseURL
	f.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/main", nil)
	if err != nil {
		return err
	}
	f.setHeaders(req)
	req.Header.Set("Accept", "text/html")
	resp, err := f.client.Do(req)
	if err != nil {
		return redactErr(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	for _, re := range jsTokenRes {
		if m := re.FindSubmatch(body); m != nil {
			f.mu.Lock()
			f.jsToken = string(m[1])
			f.mu.Unlock()
			return nil
		}
	}
	return errors.New("terabox: page token not found (session may have expired)")
}

// call performs an API request and decodes the JSON answer. It handles
// token refresh, regional redirects and rate limiting.
func (f *Fs) call(ctx context.Context, method, endpoint string, params url.Values, body io.Reader, contentType string, out any) error {
	var bodyBytes []byte
	if body != nil {
		var err error
		if bodyBytes, err = io.ReadAll(body); err != nil {
			return err
		}
	}
	tokenRefreshed := false
	for attempt := 0; attempt < 4; attempt++ {
		var raw []byte
		var hdr http.Header
		err := f.pacer.Call(func() (bool, error) {
			f.mu.Lock()
			base := f.baseURL
			f.mu.Unlock()
			u := endpoint
			if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
				u = base + endpoint
			}
			q := f.commonParams()
			for k, vs := range params {
				q[k] = vs
			}
			var rb io.Reader
			if bodyBytes != nil {
				rb = bytes.NewReader(bodyBytes)
			}
			req, err := http.NewRequestWithContext(ctx, method, u+"?"+q.Encode(), rb)
			if err != nil {
				return false, err
			}
			f.setHeaders(req)
			if contentType != "" {
				req.Header.Set("Content-Type", contentType)
			}
			resp, err := f.client.Do(req)
			if err != nil {
				err = redactErr(err)
				return fserrors.ShouldRetry(err), err
			}
			defer resp.Body.Close()
			raw, err = io.ReadAll(resp.Body)
			if err != nil {
				return true, redactErr(err)
			}
			hdr = resp.Header
			if resp.StatusCode == 429 || resp.StatusCode >= 500 {
				return true, &httpError{Endpoint: endpointName(u), Status: resp.StatusCode}
			}
			if resp.StatusCode >= 400 {
				return false, &httpError{Endpoint: endpointName(u), Status: resp.StatusCode}
			}
			var e struct {
				Errno int `json:"errno"`
			}
			if json.Unmarshal(raw, &e) == nil && (e.Errno == 31034 || e.Errno == 9013) {
				return true, &apiError{Errno: e.Errno, Path: endpoint} // too frequent
			}
			return false, nil
		})
		if err != nil {
			return err
		}
		var e struct {
			Errno int `json:"errno"`
		}
		_ = json.Unmarshal(raw, &e)
		switch {
		case (e.Errno == 4000023 || e.Errno == 450016) && !tokenRefreshed:
			if err := f.refreshJSToken(ctx); err != nil {
				return err
			}
			tokenRefreshed = true
			continue
		case e.Errno == -6 && hdr.Get("Url-Domain-Prefix") != "":
			prefix := hdr.Get("Url-Domain-Prefix")
			f.mu.Lock()
			f.baseURL = "https://" + prefix + ".terabox.com"
			f.mu.Unlock()
			continue
		}
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				return fmt.Errorf("terabox %s: decoding answer: %w", endpoint, err)
			}
		}
		return nil
	}
	return fmt.Errorf("terabox %s: giving up after retries", endpoint)
}

func (f *Fs) apiGet(ctx context.Context, endpoint string, params url.Values, out any) error {
	return f.call(ctx, "GET", endpoint, params, nil, "", out)
}

func (f *Fs) apiPostForm(ctx context.Context, endpoint string, params, form url.Values, out any) error {
	return f.call(ctx, "POST", endpoint, params, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", out)
}

// ---------------------------------------------------------------------------
// listing

func (f *Fs) listDir(ctx context.Context, dir string) ([]apiFile, error) {
	f.cmu.Lock()
	if e, ok := f.dirCache[dir]; ok && time.Since(e.at) < dirCacheTTL {
		f.cmu.Unlock()
		return e.files, nil
	}
	f.cmu.Unlock()
	var all []apiFile
	for page := 1; ; page++ {
		var resp struct {
			Errno int       `json:"errno"`
			List  []apiFile `json:"list"`
		}
		p := url.Values{}
		p.Set("dir", dir)
		p.Set("page", strconv.Itoa(page))
		p.Set("num", strconv.Itoa(listPageSize))
		p.Set("order", "name")
		if err := f.apiGet(ctx, "/api/list", p, &resp); err != nil {
			return nil, err
		}
		if resp.Errno == -9 {
			return nil, fs.ErrorDirNotFound
		}
		if resp.Errno != 0 {
			return nil, &apiError{Errno: resp.Errno, Path: dir}
		}
		all = append(all, resp.List...)
		if len(resp.List) < listPageSize {
			break
		}
	}
	f.cmu.Lock()
	f.dirCache[dir] = dirEntry{files: all, at: time.Now()}
	f.cmu.Unlock()
	return all, nil
}

func (f *Fs) invalidate(dir string) {
	f.cmu.Lock()
	delete(f.dirCache, dir)
	f.cmu.Unlock()
}

func (f *Fs) findFile(ctx context.Context, abs string) (*apiFile, error) {
	abs = "/" + strings.Trim(abs, "/")
	files, err := f.listDir(ctx, path.Dir(abs))
	if err != nil {
		if errors.Is(err, fs.ErrorDirNotFound) {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	name := path.Base(abs)
	for i := range files {
		if files[i].ServerFilename == name {
			if files[i].Isdir == 1 {
				return nil, fs.ErrorIsDir
			}
			return &files[i], nil
		}
	}
	return nil, fs.ErrorObjectNotFound
}

func (f *Fs) newObject(remote string, a *apiFile) *Object {
	mt := a.ServerMtime
	if a.LocalMtime > 0 {
		mt = a.LocalMtime
	}
	return &Object{fs: f, remote: remote, size: a.Size, modTime: time.Unix(mt, 0), fsID: a.FsID}
}

// List the objects and directories in dir.
func (f *Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	files, err := f.listDir(ctx, f.abs(dir))
	if err != nil {
		return nil, err
	}
	entries := make(fs.DirEntries, 0, len(files))
	for i := range files {
		a := &files[i]
		remote := path.Join(dir, a.ServerFilename)
		if a.Isdir == 1 {
			entries = append(entries, fs.NewDir(remote, time.Unix(a.ServerMtime, 0)).SetID(strconv.FormatInt(a.FsID, 10)))
		} else {
			entries = append(entries, f.newObject(remote, a))
		}
	}
	return entries, nil
}

// NewObject finds an object.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	a, err := f.findFile(ctx, f.abs(remote))
	if err != nil {
		return nil, err
	}
	return f.newObject(remote, a), nil
}

// ---------------------------------------------------------------------------
// directories

// Mkdir creates a directory (and its parents).
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	abs := f.abs(dir)
	if abs == "/" {
		return nil
	}
	form := url.Values{}
	form.Set("path", abs)
	form.Set("isdir", "1")
	form.Set("block_list", "[]")
	p := url.Values{}
	p.Set("a", "commit")
	var resp struct {
		Errno int `json:"errno"`
	}
	if err := f.apiPostForm(ctx, "/api/create", p, form, &resp); err != nil {
		return err
	}
	f.invalidate(path.Dir(abs))
	if resp.Errno != 0 && resp.Errno != -8 { // -8: already exists
		return &apiError{Errno: resp.Errno, Path: abs}
	}
	return nil
}

// Rmdir removes an empty directory.
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	abs := f.abs(dir)
	files, err := f.listDir(ctx, abs)
	if err != nil {
		return err
	}
	if len(files) > 0 {
		return fs.ErrorDirectoryNotEmpty
	}
	return f.manage(ctx, "delete", []string{abs}, path.Dir(abs))
}

func (f *Fs) manage(ctx context.Context, opera string, list any, dirs ...string) error {
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	p := url.Values{}
	p.Set("opera", opera)
	p.Set("async", "0")
	p.Set("onnest", "fail")
	form := url.Values{}
	form.Set("filelist", string(b))
	form.Set("ondup", "overwrite")
	var resp struct {
		Errno int `json:"errno"`
	}
	if err := f.apiPostForm(ctx, "/api/filemanager", p, form, &resp); err != nil {
		return err
	}
	for _, d := range dirs {
		f.invalidate(d)
	}
	if resp.Errno != 0 && !(opera == "delete" && resp.Errno == 12) {
		return &apiError{Errno: resp.Errno, Path: opera}
	}
	return nil
}

// Move moves an object server side.
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	so, ok := src.(*Object)
	if !ok || so.fs != f {
		return nil, fs.ErrorCantMove
	}
	from, to := so.fs.abs(so.remote), f.abs(remote)
	if err := f.Mkdir(ctx, path.Dir(remote)); err != nil {
		return nil, err
	}
	err := f.manage(ctx, "move", []map[string]string{{"path": from, "dest": path.Dir(to), "newname": path.Base(to)}},
		path.Dir(from), path.Dir(to))
	if err != nil {
		return nil, err
	}
	return f.NewObject(ctx, remote)
}

// About reports the account quota.
func (f *Fs) About(ctx context.Context) (*fs.Usage, error) {
	// The "free" field of this endpoint is not the remaining space (it can
	// be far smaller than total-used), so free space is derived from total
	// and used, which match what the TeraBox website shows.
	var resp struct {
		Errno int   `json:"errno"`
		Total int64 `json:"total"`
		Used  int64 `json:"used"`
	}
	p := url.Values{}
	p.Set("checkexpire", "1")
	p.Set("checkfree", "1")
	if err := f.apiGet(ctx, "/api/quota", p, &resp); err != nil {
		return nil, err
	}
	if resp.Errno != 0 {
		return nil, &apiError{Errno: resp.Errno, Path: "quota"}
	}
	free := max(resp.Total-resp.Used, 0)
	return &fs.Usage{Total: fs.NewUsageValue(resp.Total), Used: fs.NewUsageValue(resp.Used), Free: fs.NewUsageValue(free)}, nil
}

// ---------------------------------------------------------------------------
// upload

// Put uploads a new object.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	o := &Object{fs: f, remote: src.Remote()}
	if err := o.Update(ctx, in, src, options...); err != nil {
		return nil, err
	}
	return o, nil
}

// locateEndpoints lists where the upload servers are looked up, like the
// official clients do (a variable so tests can use a local server).
var locateEndpoints = func(prefix string) []string {
	eps := []string{"https://" + prefix + "-data.terabox.com/rest/2.0/pcs/file?method=locateupload"}
	if prefix != "jp" {
		eps = append(eps, "https://jp-data.terabox.com/rest/2.0/pcs/file?method=locateupload")
	}
	return append(eps, "https://d.terabox.com/rest/2.0/pcs/file?method=locateupload&app_id="+appID)
}

// fallbackUploadHosts are tried last when no lookup answered.
var fallbackUploadHosts = []string{"c-jp.terabox.com"}

// domainPrefix is the regional prefix of the account's web domain
// ("dm" for dm.terabox.com); "jp" is TeraBox's default.
func (f *Fs) domainPrefix() string {
	f.mu.Lock()
	base := f.baseURL
	f.mu.Unlock()
	if u, err := url.Parse(base); err == nil {
		h := u.Hostname()
		if p, ok := strings.CutSuffix(h, ".terabox.com"); ok && p != "" && p != "www" && !strings.Contains(p, ".") {
			return p
		}
	}
	return "jp"
}

// parseUploadHosts reads the answer of a locateupload lookup: "host" plus
// optional "server" / "servers" lists.
func parseUploadHosts(raw []byte) []string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	var out []string
	add := func(v any) {
		if h, ok := v.(string); ok {
			h = strings.TrimRight(strings.TrimSpace(h), "/")
			h = strings.TrimPrefix(h, "https://")
			if h != "" {
				out = append(out, h)
			}
		}
	}
	add(m["host"])
	if l, ok := m["server"].([]any); ok {
		for _, v := range l {
			add(v)
		}
	}
	if l, ok := m["servers"].([]any); ok {
		for _, v := range l {
			if e, ok := v.(map[string]any); ok {
				add(e["server"])
			} else {
				add(v)
			}
		}
	}
	return out
}

// uploadHostList returns the upload servers, best first.
func (f *Fs) uploadHostList(ctx context.Context) []string {
	f.mu.Lock()
	if len(f.uploadHosts) > 0 && time.Since(f.hostsAt) < time.Hour {
		h := append([]string(nil), f.uploadHosts...)
		f.mu.Unlock()
		return h
	}
	f.mu.Unlock()
	var hosts []string
	seen := map[string]bool{}
	add := func(h string) {
		if !seen[h] {
			seen[h] = true
			hosts = append(hosts, h)
		}
	}
	for _, ep := range locateEndpoints(f.domainPrefix()) {
		lctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		req, err := http.NewRequestWithContext(lctx, "GET", ep, nil)
		if err != nil {
			cancel()
			continue
		}
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Cookie", f.opt.Cookie)
		r, err := f.client.Do(req)
		if err != nil {
			cancel()
			fs.Debugf(f, "upload server lookup %s: %v", endpointName(ep), redactErr(err))
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		r.Body.Close()
		cancel()
		if r.StatusCode != http.StatusOK {
			fs.Debugf(f, "upload server lookup %s: HTTP %d", endpointName(ep), r.StatusCode)
			continue
		}
		for _, h := range parseUploadHosts(raw) {
			add(h)
		}
	}
	for _, h := range fallbackUploadHosts {
		add(h)
	}
	f.mu.Lock()
	f.uploadHosts, f.hostsAt = hosts, time.Now()
	f.mu.Unlock()
	return append([]string(nil), hosts...)
}

// demoteUploadHost moves a server that refused an upload to the end.
func (f *Fs) demoteUploadHost(h string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, x := range f.uploadHosts {
		if x == h {
			f.uploadHosts = append(append(f.uploadHosts[:i:i], f.uploadHosts[i+1:]...), h)
			return
		}
	}
}

func (f *Fs) forgetUploadHosts() {
	f.mu.Lock()
	f.uploadHosts = nil
	f.mu.Unlock()
}

func uploadURL(h string) string {
	if strings.HasPrefix(h, "http://") || strings.HasPrefix(h, "https://") {
		return h + "/rest/2.0/pcs/superfile2"
	}
	return "https://" + h + "/rest/2.0/pcs/superfile2"
}

// hostFailure reports whether an upload error is specific to the server
// (wrong region, unreachable), so another server should be tried.
func hostFailure(err error) bool {
	var he *httpError
	if errors.As(err, &he) {
		return he.Status == 403 || he.Status == 404 || he.Status == 405 || he.Status >= 500
	}
	var ue *url.Error
	return errors.As(err, &ue)
}

// Update replaces the content of an object. Data is read in 4 MiB parts;
// objects up to 64 MiB are hashed before the upload so TeraBox can
// deduplicate them server side ("rapid upload").
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	f := o.fs
	abs := f.abs(o.remote)
	size := src.Size()
	var parts [][]byte
	var md5s []string
	buffered := size >= 0 && size <= maxBuffered
	if buffered {
		for {
			buf := make([]byte, chunkSize)
			n, err := io.ReadFull(in, buf)
			if n > 0 {
				buf = buf[:n]
				parts = append(parts, buf)
				s := md5.Sum(buf)
				md5s = append(md5s, hex.EncodeToString(s[:]))
			}
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			if err != nil {
				return err
			}
		}
		total := int64(0)
		for _, p := range parts {
			total += int64(len(p))
		}
		size = total
	}
	precreateList := md5s
	if !buffered || len(precreateList) == 0 {
		// streaming: the real list is sent with the final create call
		precreateList = []string{"5910a591dd8fc18c32a8f3df4fdc1761"}
	}
	listJSON, _ := json.Marshal(precreateList)
	mtime := strconv.FormatInt(src.ModTime(ctx).Unix(), 10)
	form := url.Values{}
	form.Set("path", abs)
	form.Set("autoinit", "1")
	form.Set("target_path", path.Dir(abs))
	form.Set("block_list", string(listJSON))
	form.Set("local_mtime", mtime)
	form.Set("rtype", "3")
	form.Set("file_limit_switch_v34", "true")
	var pre struct {
		Errno      int    `json:"errno"`
		UploadID   string `json:"uploadid"`
		ReturnType int    `json:"return_type"`
		Info       struct {
			FsID int64 `json:"fs_id"`
		} `json:"info"`
	}
	if err := f.apiPostForm(ctx, "/api/precreate", nil, form, &pre); err != nil {
		return err
	}
	if pre.Errno != 0 {
		return &apiError{Errno: pre.Errno, Path: "precreate " + abs}
	}
	if pre.ReturnType == 2 { // content already on the server
		f.invalidate(path.Dir(abs))
		o.size, o.modTime, o.fsID = size, src.ModTime(ctx), pre.Info.FsID
		if o.fsID == 0 {
			if a, err := f.findFile(ctx, abs); err == nil {
				o.fsID = a.FsID
			}
		}
		return nil
	}
	upload := func(seq int, data []byte) (string, error) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", path.Base(abs))
		_, _ = fw.Write(data)
		_ = mw.Close()
		p := url.Values{}
		p.Set("method", "upload")
		p.Set("path", abs)
		p.Set("uploadid", pre.UploadID)
		p.Set("partseq", strconv.Itoa(seq))
		sum := md5.Sum(data)
		want := hex.EncodeToString(sum[:])
		var lastErr error
		for _, h := range f.uploadHostList(ctx) { // refused servers are moved last
			var res struct {
				MD5   string `json:"md5"`
				Errno int    `json:"error_code"`
			}
			err := f.call(ctx, "POST", uploadURL(h), p, bytes.NewReader(body.Bytes()), mw.FormDataContentType(), &res)
			if err != nil {
				lastErr = err
				if hostFailure(err) {
					fs.Debugf(f, "upload server %s refused part %d: %v; trying the next one", h, seq, err)
					f.demoteUploadHost(h)
					continue
				}
				return "", err
			}
			if res.MD5 != want {
				return "", fmt.Errorf("terabox: part %d checksum mismatch (server %s, error_code %d)", seq, h, res.Errno)
			}
			return want, nil
		}
		f.forgetUploadHosts() // look them up again next time
		if lastErr == nil {
			lastErr = errors.New("terabox: no upload server found")
		}
		return "", lastErr
	}
	var finalList []string
	if buffered {
		for i, p := range parts {
			if _, err := upload(i, p); err != nil {
				return err
			}
		}
		finalList = md5s
	} else {
		size = 0
		for seq := 0; ; seq++ {
			buf := make([]byte, chunkSize)
			n, rerr := io.ReadFull(in, buf)
			if n > 0 {
				sum, err := upload(seq, buf[:n])
				if err != nil {
					return err
				}
				finalList = append(finalList, sum)
				size += int64(n)
			}
			if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				break
			}
			if rerr != nil {
				return rerr
			}
		}
	}
	finalJSON, _ := json.Marshal(finalList)
	cform := url.Values{}
	cform.Set("path", abs)
	cform.Set("size", strconv.FormatInt(size, 10))
	cform.Set("uploadid", pre.UploadID)
	cform.Set("target_path", path.Dir(abs))
	cform.Set("block_list", string(finalJSON))
	cform.Set("local_mtime", mtime)
	cp := url.Values{}
	cp.Set("isdir", "0")
	cp.Set("rtype", "3")
	var cr struct {
		Errno int   `json:"errno"`
		FsID  int64 `json:"fs_id"`
		Size  int64 `json:"size"`
	}
	if err := f.apiPostForm(ctx, "/api/create", cp, cform, &cr); err != nil {
		return err
	}
	if cr.Errno != 0 {
		return &apiError{Errno: cr.Errno, Path: "create " + abs}
	}
	f.invalidate(path.Dir(abs))
	o.size, o.modTime, o.fsID = size, src.ModTime(ctx), cr.FsID
	if o.fsID == 0 {
		if a, err := f.findFile(ctx, abs); err == nil {
			o.fsID = a.FsID
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// download

// sign reproduces the signature the web client sends with download requests.
func sign(key, data string) string {
	var s [256]int
	var k [256]int
	for i := 0; i < 256; i++ {
		k[i] = int(key[i%len(key)])
		s[i] = i
	}
	for i, j := 0, 0; i < 256; i++ {
		j = (j + s[i] + k[i]) % 256
		s[i], s[j] = s[j], s[i]
	}
	out := make([]byte, len(data))
	for i, j, q := 0, 0, 0; q < len(data); q++ {
		i = (i + 1) % 256
		j = (j + s[i]) % 256
		s[i], s[j] = s[j], s[i]
		out[q] = data[q] ^ byte(s[(s[i]+s[j])%256])
	}
	return base64.StdEncoding.EncodeToString(out)
}

// downloadURL resolves a direct download URL for a file id.
func (f *Fs) downloadURL(ctx context.Context, fsID int64) (string, error) {
	f.cmu.Lock()
	if l, ok := f.links[fsID]; ok && time.Since(l.at) < linkCacheTTL {
		f.cmu.Unlock()
		return l.url, nil
	}
	f.cmu.Unlock()
	var info struct {
		Errno int `json:"errno"`
		Data  struct {
			Sign1 string `json:"sign1"`
			Sign3 string `json:"sign3"`
		} `json:"data"`
	}
	if err := f.apiGet(ctx, "/api/home/info", nil, &info); err != nil {
		return "", err
	}
	if info.Errno != 0 || info.Data.Sign3 == "" {
		return "", &apiError{Errno: info.Errno, Path: "home/info"}
	}
	p := url.Values{}
	p.Set("type", "dlink")
	p.Set("fidlist", fmt.Sprintf("[%d]", fsID))
	p.Set("sign", sign(info.Data.Sign3, info.Data.Sign1))
	p.Set("vip", "2")
	p.Set("timestamp", strconv.FormatInt(time.Now().Unix(), 10))
	var dl struct {
		Errno int `json:"errno"`
		Dlink []struct {
			Dlink string `json:"dlink"`
		} `json:"dlink"`
	}
	if err := f.apiGet(ctx, "/api/download", p, &dl); err != nil {
		return "", err
	}
	if dl.Errno != 0 || len(dl.Dlink) == 0 {
		return "", &apiError{Errno: dl.Errno, Path: "download"}
	}
	link := dl.Dlink[0].Dlink
	// resolve the redirect once; the final URL accepts ranged GETs
	req, err := http.NewRequestWithContext(ctx, "GET", link, nil)
	if err != nil {
		return "", err
	}
	f.setHeaders(req)
	resp, err := f.noRedir.Do(req)
	if err != nil {
		return "", redactErr(err)
	}
	resp.Body.Close()
	final := link
	if loc := resp.Header.Get("Location"); loc != "" {
		final = loc
	}
	f.cmu.Lock()
	f.links[fsID] = linkEntry{url: final, at: time.Now()}
	f.cmu.Unlock()
	return final, nil
}

// Open opens the object for (ranged) reading.
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	f := o.fs
	if o.fsID == 0 {
		a, err := f.findFile(ctx, f.abs(o.remote))
		if err != nil {
			return nil, err
		}
		o.fsID = a.FsID
	}
	fs.FixRangeOption(options, o.size)
	var resp *http.Response
	err := f.pacer.Call(func() (bool, error) {
		u, err := f.downloadURL(ctx, o.fsID)
		if err != nil {
			return fserrors.ShouldRetry(err), err
		}
		req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
		if err != nil {
			return false, err
		}
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Cookie", f.opt.Cookie)
		fs.OpenOptionAddHTTPHeaders(req.Header, options)
		resp, err = f.client.Do(req)
		if err != nil {
			err = redactErr(err)
			return fserrors.ShouldRetry(err), err
		}
		if resp.StatusCode == 403 || resp.StatusCode == 410 {
			// expired link: forget it and retry
			resp.Body.Close()
			f.cmu.Lock()
			delete(f.links, o.fsID)
			f.cmu.Unlock()
			return true, fmt.Errorf("terabox: download link expired (HTTP %d)", resp.StatusCode)
		}
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			resp.Body.Close()
			return true, &httpError{Endpoint: "download " + endpointName(u), Status: resp.StatusCode}
		}
		if resp.StatusCode >= 400 {
			resp.Body.Close()
			return false, &httpError{Endpoint: "download " + endpointName(u), Status: resp.StatusCode}
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// Remove deletes the object.
func (o *Object) Remove(ctx context.Context) error {
	abs := o.fs.abs(o.remote)
	return o.fs.manage(ctx, "delete", []string{abs}, path.Dir(abs))
}

// ---------------------------------------------------------------------------
// fs.Object boilerplate

// Fs returns the parent.
func (o *Object) Fs() fs.Info { return o.fs }

// String returns the remote path.
func (o *Object) String() string { return o.remote }

// Remote returns the remote path.
func (o *Object) Remote() string { return o.remote }

// ModTime returns the modification time.
func (o *Object) ModTime(context.Context) time.Time { return o.modTime }

// Size returns the size.
func (o *Object) Size() int64 { return o.size }

// Hash is not supported.
func (o *Object) Hash(context.Context, hash.Type) (string, error) { return "", hash.ErrUnsupported }

// Storable is always true.
func (o *Object) Storable() bool { return true }

// SetModTime is not supported.
func (o *Object) SetModTime(context.Context, time.Time) error { return fs.ErrorCantSetModTime }

// ID returns the TeraBox file id.
func (o *Object) ID() string { return strconv.FormatInt(o.fsID, 10) }

var (
	_ fs.Fs      = (*Fs)(nil)
	_ fs.Mover   = (*Fs)(nil)
	_ fs.Abouter = (*Fs)(nil)
	_ fs.Object  = (*Object)(nil)
	_ fs.IDer    = (*Object)(nil)
)
