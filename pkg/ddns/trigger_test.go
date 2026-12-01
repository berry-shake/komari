package ddns

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/komari-monitor/komari/database/models"
)

func lastLogID(t *testing.T, s *Service) uint64 {
	t.Helper()
	var row models.DDNSLog
	if err := s.db.Order("id desc").Limit(1).Find(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.ID
}

func TestAutomaticRoundsLogOnlyStateChanges(t *testing.T) {
	s := setup(t, true)
	configure(t, s)
	if err := s.SaveSettings(SettingsInput{Enabled: true, Interval: 5}); err != nil {
		t.Fatal(err)
	}
	online, fail := true, false
	s.online = func() []string {
		if online {
			return []string{testNode}
		}
		return nil
	}
	var current *dnsRecord
	mockCloudflare(t, s, func(w http.ResponseWriter, q *http.Request) {
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"success":false,"errors":[{"code":1,"message":"down"}]}`)
			return
		}
		if q.URL.Path == "/zones" {
			respond(w, []zone{{ID: testZone, Name: "example.com"}})
			return
		}
		if q.Method == http.MethodGet {
			if current == nil {
				respond(w, []dnsRecord{})
			} else {
				respond(w, []dnsRecord{*current})
			}
			return
		}
		var payload dnsRecord
		_ = json.NewDecoder(q.Body).Decode(&payload)
		payload.ID = testRecord
		current = &payload
		respond(w, current)
	})
	round := func(name string, source syncSource, want ...string) {
		t.Helper()
		after := lastLogID(t, s)
		if _, err := s.sync(context.Background(), source); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		rows := []models.DDNSLog{}
		if err := s.db.Where("id > ?", after).Order("id").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, row := range rows {
			got = append(got, row.Action)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%s: logged %v, want %v", name, got, want)
		}
	}

	round("first write", syncScheduled, "create", "sync")
	round("unchanged", syncScheduled)
	round("unchanged again", syncScheduled)
	records, _ := s.Records()
	if records[0].LastCheckedAt == nil || records[0].LastDetail != detailUnchanged || records[0].LastUpdateAt == nil {
		t.Fatalf("quiet round did not keep record state: %+v", records[0])
	}
	online = false
	round("source lost", syncScheduled, "skip")
	round("still lost", syncScheduled)
	online = true
	round("source back", syncScheduled, "skip")
	round("steady", syncScheduled)
	fail = true
	round("provider error", syncScheduled, "error", "sync")
	round("error repeats", syncScheduled, "error", "sync")
	fail = false
	round("recovered", syncScheduled, "skip")
	round("manual keeps summary", syncManual, "sync")
}

func TestAddressChangeSyncsAfterNodeReconnects(t *testing.T) {
	s := setup(t, true)
	configure(t, s)
	// A long interval proves the sync comes from the address change, not the timer.
	if err := s.SaveSettings(SettingsInput{Enabled: true, Interval: 1440}); err != nil {
		t.Fatal(err)
	}
	s.settle = 200 * time.Millisecond
	// The Agent reports its new address before its WebSocket reconnects.
	var online atomic.Bool
	s.online = func() []string {
		if online.Load() {
			return []string{testNode}
		}
		return nil
	}
	writes := make(chan string, 16)
	mockCloudflare(t, s, func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/zones" {
			respond(w, []zone{{ID: testZone, Name: "example.com"}})
			return
		}
		if q.Method == http.MethodGet {
			respond(w, []dnsRecord{{ID: testRecord, Type: "A", Name: "home.example.com", Content: "1.1.1.1", TTL: 60}})
			return
		}
		writes <- q.Method
		var payload dnsRecord
		_ = json.NewDecoder(q.Body).Decode(&payload)
		respond(w, payload)
	})
	s.NodeAddressChanged("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	if len(s.wake) != 0 {
		t.Fatal("a node no record uses requested a sync")
	}
	s.NodeAddressChanged(testNode)
	s.NodeAddressChanged(testNode)
	if len(s.wake) != 1 {
		t.Fatal("source node address change did not request one sync")
	}
	s.Start()
	time.Sleep(30 * time.Millisecond)
	online.Store(true)
	select {
	case method := <-writes:
		if method != http.MethodPatch {
			t.Fatalf("unexpected write %s", method)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("address change did not update DNS")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		logs, err := s.Logs("", "sync", 1, 10)
		if err == nil && logs.Total == 1 && strings.Contains(logs.Logs[0].Detail, "IP 变化") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("address sync summary missing: %+v %v", logs, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(writes) != 0 {
		t.Fatal("one address change wrote DNS more than once")
	}
}

func TestAddressChangeRetriesWhileBusy(t *testing.T) {
	s := setup(t, true)
	configure(t, s)
	if err := s.SaveSettings(SettingsInput{Enabled: true, Interval: 1440}); err != nil {
		t.Fatal(err)
	}
	s.settle = 20 * time.Millisecond
	calls := make(chan struct{}, 16)
	mockCloudflare(t, s, func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/zones" {
			calls <- struct{}{}
			respond(w, []zone{{ID: testZone, Name: "example.com"}})
			return
		}
		respond(w, []dnsRecord{{ID: testRecord, Type: "A", Name: "home.example.com", Content: "8.8.8.8", TTL: 60}})
	})
	// Holding the lock stands in for a manual sync that read the old address.
	s.mu.Lock()
	s.Start()
	s.NodeAddressChanged(testNode)
	time.Sleep(150 * time.Millisecond)
	s.mu.Unlock()
	select {
	case <-calls:
	case <-time.After(5 * time.Second):
		t.Fatal("address sync rejected as busy was not retried")
	}
}
