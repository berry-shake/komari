package frontend

import (
	"io/fs"
	"sync"

	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/pkg/config"
	"github.com/komari-monitor/komari/web/security"
)

var (
	embedded    fs.FS
	defaultOnce sync.Once
	defaultMgr  *Manager
)

// SetEmbedded registers the default theme embedded in the binary. The web
// public package calls it from init, before any request is served.
func SetEmbedded(fsys fs.FS) { embedded = fsys }

// Default is the manager for ./data/frontend, used by the server.
func Default() *Manager {
	defaultOnce.Do(func() {
		defaultMgr = New(Options{
			Dir:        "./data/frontend",
			Embedded:   embedded,
			Repo:       DefaultRepo,
			Client:     security.PublicHTTPClient(),
			Level:      APILevel,
			AutoUpdate: func() bool { v, _ := config.GetAs[bool](AutoUpdateKey, false); return v },
			SetAuto:    func(enabled bool) error { return config.Set(AutoUpdateKey, enabled) },
			Log:        func(message string) { auditlog.Log("", "", message, "info") },
		})
	})
	return defaultMgr
}
