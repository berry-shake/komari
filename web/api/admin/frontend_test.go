package admin

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/pkg/frontend"
	"github.com/komari-monitor/komari/web/api"
)

func TestFrontendAdminAPI(t *testing.T) {
	auto := false
	m := frontend.New(frontend.Options{
		Dir: t.TempDir(),
		Embedded: fstest.MapFS{
			frontend.ManifestFile: {Data: []byte(`{"name":"Komari","short":"default","version":"1.2.15","requires_api":1}`)},
			"dist/index.html":     {Data: []byte("embedded")},
		},
		API:        "http://127.0.0.1:1", // nothing listens: release checks fail
		Download:   "http://127.0.0.1:1",
		AutoUpdate: func() bool { return auto },
		SetAuto:    func(v bool) error { auto = v; return nil },
	})
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("role", c.GetHeader("X-Test-Role")); c.Next() })
	RegisterFrontendRoutes(router.Group("/api/admin", api.RequireRole(api.RoleAdmin)), m)
	call := func(role, method, path, body string, expected int) string {
		t.Helper()
		r := httptest.NewRequest(method, "/api/admin/frontend"+path, strings.NewReader(body))
		r.Header.Set("X-Test-Role", role)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("%s %s status=%d want=%d body=%s", method, path, w.Code, expected, w.Body.String())
		}
		return w.Body.String()
	}
	for _, role := range []string{api.RoleGuest, api.RoleClient, ""} {
		for _, route := range [][2]string{{"GET", ""}, {"POST", "/check"}, {"POST", "/update"}, {"POST", "/rollback"}, {"PUT", "/settings"}} {
			call(role, route[0], route[1], `{"auto_update":true}`, 401)
		}
	}
	var status struct {
		Data frontend.Status `json:"data"`
	}
	if err := json.Unmarshal([]byte(call(api.RoleAdmin, "GET", "", "", 200)), &status); err != nil {
		t.Fatal(err)
	}
	if status.Data.Source != frontend.SourceEmbedded || status.Data.Version != "1.2.15" || status.Data.APILevel != frontend.APILevel {
		t.Fatalf("unexpected status %+v", status.Data)
	}
	call(api.RoleAdmin, "PUT", "/settings", `{}`, 400)
	call(api.RoleAdmin, "PUT", "/settings", `{"auto_update":"yes"}`, 400)
	raw := call(api.RoleAdmin, "PUT", "/settings", `{"auto_update":true}`, 200)
	if !auto || !strings.Contains(raw, `"auto_update":true`) {
		t.Fatalf("auto update not saved: %s", raw)
	}
	// Unreachable release source: reported as an upstream failure, frontend unchanged.
	call(api.RoleAdmin, "POST", "/check", "", 502)
	call(api.RoleAdmin, "POST", "/update", "", 502)
	raw = call(api.RoleAdmin, "POST", "/rollback", "", 200)
	if !strings.Contains(raw, `"source":"embedded"`) {
		t.Fatalf("rollback response: %s", raw)
	}
}
