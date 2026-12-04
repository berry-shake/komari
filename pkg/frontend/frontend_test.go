package frontend

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

func manifestJSON(version string, requires int) string {
	b, _ := json.Marshal(map[string]any{"name": "Komari", "short": "default", "version": version, "requires_api": requires})
	return string(b)
}

func embeddedFS(version string) fstest.MapFS {
	return fstest.MapFS{
		ManifestFile:              {Data: []byte(manifestJSON(version, 1))},
		"dist/index.html":         {Data: []byte("embedded index")},
		"dist/assets/embedded.js": {Data: []byte("embedded only")},
	}
}

type entry struct {
	name, body string
	mode       fs.FileMode
}

func zipOf(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			h.SetMode(e.mode)
		}
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// packageOf is a well-formed web release archive.
func packageOf(t *testing.T, version string, requires int) []byte {
	return zipOf(t,
		entry{name: ManifestFile, body: manifestJSON(version, requires)},
		entry{name: "dist/index.html", body: "index " + version},
		entry{name: "dist/assets/app.js", body: "app " + version},
	)
}

type fakeRelease struct {
	tag        string
	draft      bool
	prerelease bool
	manifest   string // served as the separate komari-theme.json asset; "" omits it
	archive    []byte
	checksum   string // defaults to the archive's real SHA-256
}

// githubStub serves a releases list and its assets like the GitHub API does.
type githubStub struct {
	mu       sync.Mutex
	releases []fakeRelease
	hits     map[string]int
	srv      *httptest.Server
}

func newGitHub(t *testing.T, releases ...fakeRelease) *githubStub {
	g := &githubStub{releases: releases, hits: map[string]int{}}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.hits[r.URL.Path]++
		if r.URL.Path == "/repos/"+DefaultRepo+"/releases" {
			out := []map[string]any{}
			for _, rel := range g.releases {
				assets := []map[string]string{
					{"name": archiveAsset, "browser_download_url": g.srv.URL + "/dl/" + rel.tag + "/" + archiveAsset},
					{"name": archiveAsset + ".sha256", "browser_download_url": g.srv.URL + "/dl/" + rel.tag + "/" + archiveAsset + ".sha256"},
				}
				if rel.manifest != "" {
					assets = append(assets, map[string]string{"name": ManifestFile, "browser_download_url": g.srv.URL + "/dl/" + rel.tag + "/" + ManifestFile})
				}
				out = append(out, map[string]any{"tag_name": rel.tag, "draft": rel.draft, "prerelease": rel.prerelease, "assets": assets})
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		for _, rel := range g.releases {
			prefix := "/dl/" + rel.tag + "/"
			if !strings.HasPrefix(r.URL.Path, prefix) {
				continue
			}
			switch strings.TrimPrefix(r.URL.Path, prefix) {
			case ManifestFile:
				fmt.Fprint(w, rel.manifest)
			case archiveAsset:
				_, _ = w.Write(rel.archive)
			case archiveAsset + ".sha256":
				sum := rel.checksum
				if sum == "" {
					s := sha256.Sum256(rel.archive)
					sum = hex.EncodeToString(s[:])
				}
				fmt.Fprintf(w, "%s  %s\n", sum, archiveAsset)
			}
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *githubStub) hitsFor(path string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hits[path]
}

func newManager(t *testing.T, dir, embedded string, g *githubStub) *Manager {
	t.Helper()
	return New(Options{Dir: dir, Embedded: embeddedFS(embedded), API: g.srv.URL, Client: g.srv.Client(), Level: 1})
}

func release(t *testing.T, tag string, requires int) fakeRelease {
	return fakeRelease{tag: tag, manifest: manifestJSON(tag, requires), archive: packageOf(t, tag, requires)}
}

func TestCheckPicksNewestCompatibleRelease(t *testing.T) {
	g := newGitHub(t,
		release(t, "1.2.18", 2), // needs a newer server
		fakeRelease{tag: "1.2.19", archive: packageOf(t, "1.2.19", 1)}, // no separate manifest: ignored
		func() fakeRelease { r := release(t, "1.2.17", 1); r.draft = true; return r }(),
		func() fakeRelease { r := release(t, "1.2.20", 1); r.prerelease = true; return r }(),
		release(t, "1.2.16", 1),
		release(t, "v1.2.30", 1),
		release(t, "1.2.14", 1),
	)
	m := newManager(t, t.TempDir(), "1.2.15", g)
	res, err := m.Check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Latest == nil || res.Latest.Version != "1.2.18" || res.Latest.Compatible || res.Latest.RequiresAPI != 2 {
		t.Fatalf("latest = %+v, want incompatible 1.2.18", res.Latest)
	}
	if res.Available == nil || res.Available.Version != "1.2.16" || !res.Available.Compatible {
		t.Fatalf("available = %+v, want 1.2.16", res.Available)
	}
	if m.Status().Check != res {
		t.Fatal("check result not kept for the status")
	}

	up := newGitHub(t, release(t, "1.2.15", 1), release(t, "1.2.14", 1))
	res, err = newManager(t, t.TempDir(), "1.2.15", up).Check(context.Background())
	if err != nil || res.Available != nil || res.Latest == nil || res.Latest.Version != "1.2.15" {
		t.Fatalf("up to date: %+v %v", res, err)
	}
	if up.hitsFor("/dl/1.2.15/"+ManifestFile) != 0 {
		t.Fatal("manifest fetched for a release that is not newer")
	}
}

func TestInstallServesAndPersistsThenRollsBack(t *testing.T) {
	dir := t.TempDir()
	g := newGitHub(t, release(t, "1.2.16", 1))
	m := newManager(t, dir, "1.2.15", g)
	if b, _ := m.ReadFile("dist/index.html"); string(b) != "embedded index" {
		t.Fatalf("before install served %q", b)
	}
	st, err := m.Install(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.Source != SourceInstalled || st.Version != "1.2.16" || st.EmbeddedVersion != "1.2.15" || st.InstalledVersion != "1.2.16" {
		t.Fatalf("status after install: %+v", st)
	}
	for name, want := range map[string]string{
		"dist/index.html":         "index 1.2.16",
		"/dist/assets/app.js":     "app 1.2.16",
		"dist/assets/embedded.js": "embedded only", // missing from the release
	} {
		if b, ok := m.ReadFile(name); !ok || string(b) != want {
			t.Fatalf("%s = %q, want %q", name, b, want)
		}
	}
	for _, bad := range []string{"../frontend_test.go", "dist/../../x", "."} {
		if _, ok := m.ReadFile(bad); ok {
			t.Fatalf("%s was served", bad)
		}
	}
	// A restart keeps the installed release.
	again := newManager(t, dir, "1.2.15", g)
	if st := again.Status(); st.Source != SourceInstalled || st.Version != "1.2.16" {
		t.Fatalf("after restart: %+v", st)
	}
	if _, err := again.Install(context.Background()); !errors.Is(err, ErrNoUpdate) {
		t.Fatalf("second install: %v, want ErrNoUpdate", err)
	}
	st, err = again.Rollback()
	if err != nil || st.Source != SourceEmbedded || st.Version != "1.2.15" || st.InstalledVersion != "" {
		t.Fatalf("after rollback: %+v %v", st, err)
	}
	if b, _ := again.ReadFile("dist/index.html"); string(b) != "embedded index" {
		t.Fatalf("after rollback served %q", b)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("rollback left %d entries", len(entries))
	}
}

func TestInstallRejectsBadReleasesAndKeepsCurrentFrontend(t *testing.T) {
	good := packageOf(t, "1.2.16", 1)
	cases := map[string]fakeRelease{
		"checksum mismatch": {archive: good, checksum: strings.Repeat("0", 64)},
		"escaping path": {archive: zipOf(t, entry{name: ManifestFile, body: manifestJSON("1.2.16", 1)},
			entry{name: "dist/index.html", body: "x"}, entry{name: "../escape.txt", body: "x"})},
		"symlink": {archive: zipOf(t, entry{name: ManifestFile, body: manifestJSON("1.2.16", 1)},
			entry{name: "dist/index.html", body: "x"}, entry{name: "dist/link", body: "/etc/passwd", mode: fs.ModeSymlink | 0o777})},
		"version mismatch":   {archive: packageOf(t, "1.2.99", 1)},
		"missing index":      {archive: zipOf(t, entry{name: ManifestFile, body: manifestJSON("1.2.16", 1)})},
		"needs newer server": {archive: packageOf(t, "1.2.16", 2)},
		"duplicate entry": {archive: zipOf(t, entry{name: ManifestFile, body: manifestJSON("1.2.16", 1)},
			entry{name: "dist/index.html", body: "a"}, entry{name: "dist/index.html", body: "b"})},
	}
	for name, rel := range cases {
		t.Run(name, func(t *testing.T) {
			rel.tag = "1.2.16"
			rel.manifest = manifestJSON("1.2.16", 1) // the separate manifest claims compatibility
			dir := t.TempDir()
			m := newManager(t, dir, "1.2.15", newGitHub(t, rel))
			if _, err := m.Install(context.Background()); err == nil {
				t.Fatal("bad release was installed")
			}
			if st := m.Status(); st.Source != SourceEmbedded || st.Version != "1.2.15" {
				t.Fatalf("frontend changed: %+v", st)
			}
			if b, _ := m.ReadFile("dist/index.html"); string(b) != "embedded index" {
				t.Fatalf("served %q", b)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Fatalf("failed install left %v", entries)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape.txt")); err == nil {
				t.Fatal("archive wrote outside the install directory")
			}
		})
	}
}

func TestNewerEmbeddedFrontendTakesOver(t *testing.T) {
	dir := t.TempDir()
	g := newGitHub(t, release(t, "1.2.16", 1))
	if _, err := newManager(t, dir, "1.2.15", g).Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The server was upgraded and now embeds 1.2.17.
	m := newManager(t, dir, "1.2.17", g)
	if st := m.Status(); st.Source != SourceEmbedded || st.Version != "1.2.17" {
		t.Fatalf("older download used over newer embedded frontend: %+v", st)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)
	if st := m.Status(); st.InstalledVersion != "" {
		t.Fatalf("stale download kept: %+v", st)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("stale download left %v", entries)
	}
}

func TestConcurrentUpdateIsRejected(t *testing.T) {
	m := newManager(t, t.TempDir(), "1.2.15", newGitHub(t, release(t, "1.2.16", 1)))
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.Install(context.Background()); !errors.Is(err, ErrBusy) {
		t.Fatalf("install while busy: %v", err)
	}
	if _, err := m.Rollback(); !errors.Is(err, ErrBusy) {
		t.Fatalf("rollback while busy: %v", err)
	}
	if _, err := m.Check(context.Background()); !errors.Is(err, ErrBusy) {
		t.Fatalf("check while busy: %v", err)
	}
}

func TestScheduledUpdateRunsOnlyWhenEnabled(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			g := newGitHub(t, release(t, "1.2.16", 1))
			logs := make(chan string, 4)
			m := New(Options{Dir: t.TempDir(), Embedded: embeddedFS("1.2.15"), API: g.srv.URL, Client: g.srv.Client(), Level: 1,
				AutoUpdate: func() bool { return enabled }, Log: func(s string) { logs <- s }, StartDelay: 10 * time.Millisecond})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m.Start(ctx)
			select {
			case msg := <-logs:
				if !enabled || msg != "frontend auto-updated to 1.2.16" {
					t.Fatalf("unexpected log %q (enabled=%v)", msg, enabled)
				}
				if st := m.Status(); st.Source != SourceInstalled {
					t.Fatalf("not installed: %+v", st)
				}
			case <-time.After(500 * time.Millisecond):
				if enabled {
					t.Fatal("scheduled update did not run")
				}
				if g.hitsFor("/repos/"+DefaultRepo+"/releases") != 0 {
					t.Fatal("checked for updates while disabled")
				}
			}
		})
	}
}

func TestVersionOrder(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"1.2.10", "1.2.9", 1}, {"1.3.0", "1.2.99", 1}, {"1.2.15", "1.2.15", 0}, {"dev", "1.2.1", -1}, {"1.2.1", "", 1}} {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
