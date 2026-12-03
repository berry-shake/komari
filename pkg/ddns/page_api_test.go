package ddns

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/komari-monitor/komari/database/models"
)

func TestRecordStatusCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  models.DDNSRecord
		want string
	}{
		{"saved, not synced", models.DDNSRecord{LastAction: "pending"}, "pending"},
		{"created before status existed", models.DDNSRecord{}, "pending"},
		{"unchanged", models.DDNSRecord{LastAction: "skip", LastDetail: detailUnchanged}, "ok"},
		{"no source address", models.DDNSRecord{LastAction: "skip", LastDetail: detailNoAddress}, "no_source"},
		{"written", models.DDNSRecord{LastAction: "update", LastDetail: "DNS 记录已同步到 8.8.8.8"}, "updated"},
		{"created", models.DDNSRecord{LastAction: "create"}, "updated"},
		{"failed", models.DDNSRecord{LastAction: "error", LastError: "down"}, "error"},
	} {
		if got := recordStatus(tc.row); got != tc.want {
			t.Errorf("%s: status %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSettingsReportNextRunOnlyWhileScheduled(t *testing.T) {
	s := setup(t, true)
	if err := s.SaveSettings(SettingsInput{Enabled: true, Interval: 7}); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Settings(); v.NextRunAt != nil {
		t.Fatal("next run reported before the scheduler started")
	}
	start := time.Now()
	s.Start()
	deadline := time.Now().Add(2 * time.Second)
	var view SettingsView
	for {
		view, _ = s.Settings()
		if view.NextRunAt != nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if view.NextRunAt == nil {
		t.Fatal("next run missing while scheduled sync is enabled")
	}
	if d := view.NextRunAt.Sub(start); d < 7*time.Minute-time.Second || d > 7*time.Minute+2*time.Second {
		t.Fatalf("next run in %s, want about the 7 minute interval", d)
	}
	if err := s.SaveSettings(SettingsInput{Enabled: false, Interval: 7}); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Settings(); v.NextRunAt != nil {
		t.Fatal("next run reported while scheduled sync is disabled")
	}
}

func TestSyncRecordSyncsOnlyThatRecordAndLogsIt(t *testing.T) {
	s := setup(t, true)
	first := configure(t, s)
	second, err := s.SaveRecord("", RecordInput{RecordName: "other.example.com", RecordType: "A", SourceNodes: []string{testNode}, TTL: 60})
	if err != nil {
		t.Fatal(err)
	}
	// Scheduled sync stays disabled: a manual record sync must still run.
	writes := []string{}
	mockCloudflare(t, s, func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/zones" {
			respond(w, []zone{{ID: testZone, Name: "example.com"}})
			return
		}
		if q.Method == http.MethodGet {
			respond(w, []dnsRecord{})
			return
		}
		var payload dnsRecord
		_ = json.NewDecoder(q.Body).Decode(&payload)
		writes = append(writes, payload.Name)
		payload.ID = testRecord
		respond(w, payload)
	})

	view, result, err := s.SyncRecord(context.Background(), first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != "create" || result.IP != "8.8.8.8" || !strings.Contains(result.Detail, "8.8.8.8") {
		t.Fatalf("unexpected result %+v", result)
	}
	if view.Status != "updated" || view.LastIP != "8.8.8.8" || view.LastCheckedAt == nil {
		t.Fatalf("returned record not refreshed: %+v", view)
	}
	if len(writes) != 1 || writes[0] != "home.example.com" {
		t.Fatalf("Cloudflare writes %v, want only home.example.com", writes)
	}
	records, _ := s.Records()
	for _, r := range records {
		if r.ID == second.ID && r.Status != "pending" {
			t.Fatalf("other record was synced: %+v", r)
		}
	}
	logs, err := s.Logs("home.example.com", "sync", 1, 10)
	if err != nil || logs.Total != 1 || !strings.HasPrefix(logs.Logs[0].Detail, "手动同步：") {
		t.Fatalf("manual record sync not logged: %+v %v", logs, err)
	}

	if _, _, err = s.SyncRecord(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing record: %v, want ErrNotFound", err)
	}
	s.mu.Lock()
	_, _, err = s.SyncRecord(context.Background(), first.ID)
	s.mu.Unlock()
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("locked sync: %v, want ErrBusy", err)
	}
}
