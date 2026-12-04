package public

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/cmd/flags"
	"github.com/komari-monitor/komari/database/dbcore"
)

// An installed newer frontend serves the admin interface and the default
// theme, and files it lacks still come from the embedded copy.
func TestInstalledFrontendServesAdminAndDefaultTheme(t *testing.T) {
	t.Chdir(t.TempDir())
	flags.DatabaseType = "sqlite"
	flags.DatabaseFile = "file:public_frontend?mode=memory&cache=shared"
	dbcore.GetDBInstance()

	release := filepath.Join("data", "frontend", "9.0.0")
	for name, body := range map[string]string{
		"komari-theme.json":    `{"name":"Komari","short":"default","version":"9.0.0","requires_api":1}`,
		"dist/index.html":      `<html><head><title>Komari Monitor</title></head><body>installed</body></html>`,
		"dist/assets/fresh.js": "fresh asset",
	} {
		path := filepath.Join(release, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join("data", "frontend", "current"), []byte("9.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Static(r.Group("/"), func(h ...gin.HandlerFunc) { r.NoRoute(h...) })
	get := func(path string) (int, string) {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code, w.Body.String()
	}
	for path, want := range map[string]string{
		"/admin":                               "installed",
		"/admin/ddns":                          "installed",
		"/":                                    "installed",
		"/assets/fresh.js":                     "fresh asset",
		"/themes/default/komari-theme.json":    `"version":"9.0.0"`,
		"/themes/default/dist/assets/fresh.js": "fresh asset",
	} {
		if code, body := get(path); code != http.StatusOK || !strings.Contains(body, want) {
			t.Fatalf("GET %s = %d %q, want %q", path, code, body, want)
		}
	}
	// The release has no preview image; the embedded one is used.
	embedded, err := PublicFS.ReadFile("defaultTheme/preview.png")
	if err != nil {
		t.Skip("embedded frontend not built")
	}
	if code, body := get("/themes/default/preview.png"); code != http.StatusOK || body != string(embedded) {
		t.Fatalf("embedded fallback: %d (%d bytes)", code, len(body))
	}
}
