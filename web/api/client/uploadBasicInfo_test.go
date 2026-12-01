package client

import (
	"net"
	"testing"
	"time"

	"github.com/komari-monitor/komari/cmd/flags"
	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/pkg/config"
	v2 "github.com/komari-monitor/komari/protocol/v2"
	"github.com/komari-monitor/komari/utils/geoip"
)

type staticGeoIPProvider struct {
	name string
	iso  string
}

func (p staticGeoIPProvider) Name() string {
	return p.name
}

func (p staticGeoIPProvider) GetGeoInfo(ip net.IP) (*geoip.GeoInfo, error) {
	return &geoip.GeoInfo{ISOCode: p.iso, Name: p.iso}, nil
}

func (p staticGeoIPProvider) UpdateDatabase() error {
	return nil
}

func (p staticGeoIPProvider) Close() error {
	return nil
}

func TestV2BasicInfoFillsRegionFromGeoIP(t *testing.T) {
	flags.DatabaseType = "sqlite"
	flags.DatabaseFile = "file:v2_basic_info_geoip?mode=memory&cache=shared"

	db := dbcore.GetDBInstance()
	if err := config.Set(config.GeoIpEnabledKey, true); err != nil {
		t.Fatalf("enable geoip: %v", err)
	}

	oldProvider := geoip.CurrentProvider
	geoip.CurrentProvider = staticGeoIPProvider{name: t.Name(), iso: "SG"}
	t.Cleanup(func() {
		geoip.CurrentProvider = oldProvider
	})

	clientUUID := "client-v2-geoip"
	now := models.FromTime(time.Now())
	if err := db.Create(&models.Client{
		UUID:      clientUUID,
		Token:     "token-v2-geoip",
		Name:      "client_v2_geoip",
		CreatedAt: now,
		UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}

	resp := handleV2RPC(clientUUID, v2.Request{
		JSONRPC: v2.Version,
		Method:  v2.MethodAgentBasicInfo,
		Params: map[string]interface{}{
			"info": map[string]interface{}{
				"ipv4": "8.8.8.8",
			},
		},
		ID: "basic-info",
	}, false)
	if resp.Error != nil {
		t.Fatalf("v2 basic info failed: %+v", resp.Error)
	}

	var got models.Client
	if err := db.First(&got, "uuid = ?", clientUUID).Error; err != nil {
		t.Fatalf("load client: %v", err)
	}
	want := geoip.GetRegionUnicodeEmoji("SG")
	if got.Region != want {
		t.Fatalf("expected GeoIP region to be saved, got %q", got.Region)
	}
}

func TestBasicInfoReportsAddressChanges(t *testing.T) {
	flags.DatabaseType = "sqlite"
	flags.DatabaseFile = "file:v2_basic_info_geoip?mode=memory&cache=shared"
	db := dbcore.GetDBInstance()

	clientUUID := "client-address-change"
	if err := db.Where("uuid = ?", clientUUID).Delete(&models.Client{}).Error; err != nil {
		t.Fatalf("reset client: %v", err)
	}
	now := models.FromTime(time.Now())
	if err := db.Create(&models.Client{
		UUID:      clientUUID,
		Token:     "token-address-change",
		Name:      "client_address_change",
		IPv4:      "8.8.8.8",
		IPv6:      "2001:4860:4860::8888",
		CreatedAt: now,
		UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}

	changed := []string{}
	old := AddressChanged
	AddressChanged = func(uuid string) { changed = append(changed, uuid) }
	t.Cleanup(func() { AddressChanged = old })

	upload := func(info map[string]interface{}) {
		t.Helper()
		if err := saveClientBasicInfo(info, clientUUID, ""); err != nil {
			t.Fatalf("save basic info: %v", err)
		}
	}
	upload(map[string]interface{}{"ipv4": "8.8.8.8", "ipv6": "2001:4860:4860::8888", "os": "Debian"})
	upload(map[string]interface{}{"os": "Debian 13"})
	if len(changed) != 0 {
		t.Fatalf("unchanged addresses reported a change: %v", changed)
	}
	upload(map[string]interface{}{"ipv4": "1.1.1.1", "ipv6": "2001:4860:4860::8888"})
	upload(map[string]interface{}{"ipv4": "1.1.1.1", "ipv6": "2606:4700:4700::1111"})
	if len(changed) != 2 || changed[0] != clientUUID || changed[1] != clientUUID {
		t.Fatalf("address changes not reported once each: %v", changed)
	}
}
