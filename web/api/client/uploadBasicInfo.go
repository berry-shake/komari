package client

import (
	"fmt"
	"github.com/komari-monitor/komari/web/api"
	"net"

	"github.com/komari-monitor/komari/database/clients"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/pkg/config"
	"github.com/komari-monitor/komari/utils/geoip"

	"github.com/gin-gonic/gin"
)

func getClientIPType(ip net.IP) int {
	// 0:ipv4 1:ipv6 -1:错误的输入
	if ip == nil {
		return -1
	}
	if ip.To4() == nil {
		return 1
	} else {
		return 0
	}
}

func saveClientBasicInfo(info map[string]interface{}, uuid string, fallbackIP string) error {
	// Never pass Agent-controlled management fields to GORM Updates.
	allowed := map[string]interface{}{"uuid": uuid}
	for _, key := range []string{"cpu_name", "virtualization", "arch", "cpu_cores", "cpu_physical_cores", "os", "kernel_version", "gpu_name", "ipv4", "ipv6", "region", "mem_total", "swap_total", "disk_total", "version"} {
		if value, ok := info[key]; ok {
			if text, ok := value.(string); ok && len(text) > 4096 {
				return fmt.Errorf("basic information field too long: %s", key)
			}
			allowed[key] = value
		}
	}
	info = allowed
	applyFallbackClientIP(info, fallbackIP)
	appendClientRegionFromGeoIP(info)
	before, beforeErr := clients.GetClientByUUID(uuid)
	if err := clients.SaveClientInfo(info); err != nil {
		return err
	}
	if beforeErr == nil && addressChanged(before, info) {
		AddressChanged(uuid)
	}
	return nil
}

// AddressChanged runs after an Agent upload changes a node's stored IPv4 or
// IPv6 address. The server wires it to DDNS; the default does nothing.
var AddressChanged = func(uuid string) {}

func addressChanged(before models.Client, info map[string]interface{}) bool {
	ipv4, hasIPv4 := info["ipv4"].(string)
	ipv6, hasIPv6 := info["ipv6"].(string)
	return (hasIPv4 && ipv4 != before.IPv4) || (hasIPv6 && ipv6 != before.IPv6)
}

func applyFallbackClientIP(info map[string]interface{}, fallbackIP string) {
	if hasClientIP(info) {
		return
	}
	ip := net.ParseIP(fallbackIP)

	switch getClientIPType(ip) {
	case 0:
		info["ipv4"] = fallbackIP
	case 1:
		info["ipv6"] = fallbackIP
	}
}

func hasClientIP(info map[string]interface{}) bool {
	if ipv4, ok := info["ipv4"].(string); ok && ipv4 != "" {
		return true
	}
	if ipv6, ok := info["ipv6"].(string); ok && ipv6 != "" {
		return true
	}
	return false
}

func appendClientRegionFromGeoIP(info map[string]interface{}) {
	cfg, err := config.GetAs[bool](config.GeoIpEnabledKey)
	if err != nil || !cfg {
		return
	}

	for _, key := range []string{"ipv4", "ipv6"} {
		ipStr, ok := info[key].(string)
		if !ok || ipStr == "" {
			continue
		}
		ip := net.ParseIP(ipStr)
		if ip == nil {
			continue
		}
		record, _ := geoip.GetGeoInfo(ip)
		if record == nil {
			continue
		}
		region := geoip.GetRegionUnicodeEmoji(record.ISOCode)
		if region == "" {
			continue
		}
		info["region"] = region
		return
	}
}

func UploadBasicInfo(c *gin.Context) {
	var cbi = map[string]interface{}{}
	if err := c.ShouldBindJSON(&cbi); err != nil {
		c.JSON(400, gin.H{"status": "error", "error": "Invalid or missing data"})
		return
	}

	token := api.ClientToken(c)
	uuid, err := clients.GetClientUUIDByToken(token)
	if uuid == "" || err != nil {
		c.JSON(400, gin.H{"status": "error", "error": "Invalid token"})
		return
	}

	if err := saveClientBasicInfo(cbi, uuid, c.ClientIP()); err != nil {
		c.JSON(500, gin.H{"status": "error", "error": err})
		return
	}

	c.JSON(200, gin.H{"status": "success"})
}
