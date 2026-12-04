// Package frontend serves the admin interface and the default theme from
// either the copy embedded in the server binary or a newer, compatible release
// of berry-shake/komari-web installed under ./data/frontend. A change that only
// touches the web interface can then ship as a web release without a server
// release or restart.
package frontend

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// APILevel is the level of server API this build provides to the web
// interface. A web release declares the level it needs as requires_api in
// komari-theme.json and is only used by servers that provide at least that
// level. Bump it when the web interface starts to depend on a server API that
// older servers lack; such a web release then also needs a server release.
const APILevel = 1

const (
	DefaultRepo = "berry-shake/komari-web"
	// AutoUpdateKey is the configuration key enabling scheduled updates.
	AutoUpdateKey = "frontend_auto_update"
	ManifestFile  = "komari-theme.json"
	indexFile     = "dist/index.html"
	pointerFile   = "current"
	checkInterval = 6 * time.Hour

	SourceEmbedded  = "embedded"
	SourceInstalled = "installed"
)

var (
	ErrBusy     = errors.New("前端正在更新，请稍后重试")
	ErrNoUpdate = errors.New("没有可用的兼容前端更新")
)

// Manifest is the part of komari-theme.json the update logic relies on.
type Manifest struct {
	Name        string `json:"name"`
	Short       string `json:"short"`
	Version     string `json:"version"`
	RequiresAPI int    `json:"requires_api"`
}

// Required is the API level the release needs; releases from before the
// field existed run on level 1.
func (m Manifest) Required() int {
	if m.RequiresAPI < 1 {
		return 1
	}
	return m.RequiresAPI
}

type active struct {
	source   string
	manifest Manifest
	dir      string // installed copy; empty when the embedded copy is used
}

type Options struct {
	Dir        string // where releases are installed, normally ./data/frontend
	Embedded   fs.FS  // the default theme embedded in the binary: komari-theme.json, dist/
	Repo       string
	API        string // GitHub API base URL
	Download   string // GitHub web base URL, for release download links
	Client     *http.Client
	Level      int
	AutoUpdate func() bool
	SetAuto    func(bool) error
	// Log records automatic updates; manual actions are logged by the caller.
	Log func(message string)
	// StartDelay is how long after Start the first scheduled check runs.
	StartDelay time.Duration
}

type Manager struct {
	opts     Options
	mu       sync.Mutex
	updating atomic.Bool
	state    atomic.Pointer[active]
	check    atomic.Pointer[CheckResult]
	start    sync.Once
}

func New(opts Options) *Manager {
	if opts.Repo == "" {
		opts.Repo = DefaultRepo
	}
	if opts.API == "" {
		opts.API = "https://api.github.com"
	}
	if opts.Download == "" {
		opts.Download = "https://github.com"
	}
	if opts.Client == nil {
		opts.Client = http.DefaultClient
	}
	if opts.Level == 0 {
		opts.Level = APILevel
	}
	if opts.AutoUpdate == nil {
		opts.AutoUpdate = func() bool { return false }
	}
	if opts.Log == nil {
		opts.Log = func(string) {}
	}
	if opts.StartDelay == 0 {
		opts.StartDelay = 2 * time.Minute
	}
	_ = os.MkdirAll(opts.Dir, 0o755)
	m := &Manager{opts: opts}
	m.reload()
	return m
}

func (m *Manager) embeddedManifest() Manifest {
	if m.opts.Embedded == nil {
		return Manifest{}
	}
	man, _ := readManifest(m.opts.Embedded)
	return man
}

// installed returns the version the pointer names, if its directory exists.
func (m *Manager) installed() string {
	b, err := os.ReadFile(filepath.Join(m.opts.Dir, pointerFile))
	if err != nil {
		return ""
	}
	v := strings.TrimSpace(string(b))
	if parseVersion(v) == nil {
		return ""
	}
	if _, err := os.Stat(filepath.Join(m.opts.Dir, v, indexFile)); err != nil {
		return ""
	}
	return v
}

// reload picks the frontend to serve: the installed copy when it is valid,
// compatible and newer than the embedded one, otherwise the embedded copy. A
// server upgrade that embeds a newer frontend therefore takes over from an
// older download.
func (m *Manager) reload() {
	embedded := m.embeddedManifest()
	next := &active{source: SourceEmbedded, manifest: embedded}
	if v := m.installed(); v != "" {
		dir := filepath.Join(m.opts.Dir, v)
		man, err := readManifest(os.DirFS(dir))
		if err == nil && man.Version == v && man.Required() <= m.opts.Level && compareVersions(v, embedded.Version) > 0 {
			next = &active{source: SourceInstalled, manifest: man, dir: dir}
		}
	}
	m.state.Store(next)
}

// ReadFile reads a file of the default frontend relative to its root (for
// example dist/index.html or komari-theme.json): from the installed copy when
// it is active, otherwise, or when it lacks the file, from the embedded copy.
func (m *Manager) ReadFile(name string) ([]byte, bool) {
	name = path.Clean(strings.TrimPrefix(filepath.ToSlash(name), "/"))
	if !fs.ValidPath(name) || name == "." {
		return nil, false
	}
	if st := m.state.Load(); st != nil && st.dir != "" {
		if b, err := fs.ReadFile(os.DirFS(st.dir), name); err == nil {
			return b, true
		}
	}
	if m.opts.Embedded != nil {
		if b, err := fs.ReadFile(m.opts.Embedded, name); err == nil {
			return b, true
		}
	}
	return nil, false
}

// Status describes the frontend in use and the last update check.
type Status struct {
	Source           string       `json:"source"`
	Version          string       `json:"version"`
	EmbeddedVersion  string       `json:"embedded_version"`
	InstalledVersion string       `json:"installed_version"`
	APILevel         int          `json:"api_level"`
	AutoUpdate       bool         `json:"auto_update"`
	Updating         bool         `json:"updating"`
	Check            *CheckResult `json:"check"`
}

func (m *Manager) Status() Status {
	st := m.state.Load()
	return Status{
		Source:           st.source,
		Version:          st.manifest.Version,
		EmbeddedVersion:  m.embeddedManifest().Version,
		InstalledVersion: m.installed(),
		APILevel:         m.opts.Level,
		AutoUpdate:       m.opts.AutoUpdate(),
		Updating:         m.updating.Load(),
		Check:            m.check.Load(),
	}
}

// Check looks for a newer compatible release without installing it.
func (m *Manager) Check(ctx context.Context) (*CheckResult, error) {
	if !m.mu.TryLock() {
		return nil, ErrBusy
	}
	defer m.mu.Unlock()
	return m.checkLocked(ctx)
}

func (m *Manager) checkLocked(ctx context.Context) (*CheckResult, error) {
	res, err := m.findRelease(ctx, m.state.Load().manifest.Version)
	if err != nil {
		res = &CheckResult{CheckedAt: time.Now().UTC(), Error: err.Error()}
	}
	m.check.Store(res)
	return res, err
}

// Install downloads, verifies and switches to the newest compatible release
// that is newer than the frontend in use.
func (m *Manager) Install(ctx context.Context) (Status, error) {
	if !m.mu.TryLock() {
		return Status{}, ErrBusy
	}
	defer m.mu.Unlock()
	m.updating.Store(true)
	defer m.updating.Store(false)
	res, err := m.checkLocked(ctx)
	if err != nil {
		return m.Status(), err
	}
	if res.Available == nil {
		return m.Status(), ErrNoUpdate
	}
	if err := m.install(ctx, *res.Available); err != nil {
		return m.Status(), err
	}
	return m.Status(), nil
}

// Rollback returns to the embedded frontend and removes downloaded releases.
func (m *Manager) Rollback() (Status, error) {
	if !m.mu.TryLock() {
		return Status{}, ErrBusy
	}
	defer m.mu.Unlock()
	if err := os.Remove(filepath.Join(m.opts.Dir, pointerFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return m.Status(), err
	}
	m.reload()
	m.prune("")
	return m.Status(), nil
}

func (m *Manager) SetAutoUpdate(enabled bool) (Status, error) {
	if m.opts.SetAuto == nil {
		return m.Status(), errors.New("auto update setting unavailable")
	}
	if err := m.opts.SetAuto(enabled); err != nil {
		return m.Status(), err
	}
	return m.Status(), nil
}

// prune removes installed releases other than keep and failed installs.
func (m *Manager) prune(keep string) {
	entries, err := os.ReadDir(m.opts.Dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || name == keep {
			continue
		}
		if parseVersion(name) != nil || strings.HasPrefix(name, ".install-") {
			_ = os.RemoveAll(filepath.Join(m.opts.Dir, name))
		}
	}
}

// Start runs the scheduled update check: shortly after startup and then every
// six hours, installing a compatible update when automatic updates are on.
func (m *Manager) Start(ctx context.Context) {
	m.start.Do(func() {
		// A server upgrade may embed a newer frontend than the download.
		if st := m.state.Load(); st.source == SourceEmbedded && m.installed() != "" {
			m.mu.Lock()
			_ = os.Remove(filepath.Join(m.opts.Dir, pointerFile))
			m.prune("")
			m.mu.Unlock()
		}
		go func() {
			timer := time.NewTimer(m.opts.StartDelay)
			defer timer.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-timer.C:
				}
				if m.opts.AutoUpdate() {
					run, cancel := context.WithTimeout(ctx, 5*time.Minute)
					st, err := m.Install(run)
					switch {
					case err == nil:
						m.opts.Log(fmt.Sprintf("frontend auto-updated to %s", st.Version))
					case !errors.Is(err, ErrNoUpdate) && !errors.Is(err, ErrBusy):
						m.opts.Log("frontend auto update failed: " + err.Error())
					}
					cancel()
				}
				timer.Reset(checkInterval)
			}
		}()
	})
}
