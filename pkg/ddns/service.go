package ddns

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/utils/messageSender"
	agentruntime "github.com/komari-monitor/komari/web/agent"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type Service struct {
	db      *gorm.DB
	cf      *cloudflare
	online  func() []string
	notify  func(models.EventMessage) error
	mu      sync.Mutex
	running atomic.Bool
	start   sync.Once
	reload  chan struct{}
	wake    chan struct{}
	settle  time.Duration
	nextRun atomic.Int64 // UnixNano of the scheduler's next check; 0 before it starts
	ctx     context.Context
	cancel  context.CancelFunc
}

type syncSource int

const (
	syncManual syncSource = iota
	syncScheduled
	syncAddress
)

func (s syncSource) label() string {
	switch s {
	case syncScheduled:
		return "定时同步"
	case syncAddress:
		return "节点 IP 变化触发同步"
	default:
		return "手动同步"
	}
}

const (
	detailUnchanged = "IP、代理状态和 TTL 均无变化"
	detailNoAddress = "无在线节点提供可用的公网 IP"
)

// addressSettleDelay is how long an address-triggered sync waits. An Agent
// uploads its basic information before it reconnects its WebSocket, so the node
// is briefly offline when a new address arrives. The same delay is used to
// retry when a manual sync or edit holds the lock, since those may have read
// the old address.
const addressSettleDelay = 10 * time.Second

var defaultOnce sync.Once
var defaultService *Service

func Default() *Service {
	defaultOnce.Do(func() {
		defaultService = New(dbcore.GetDBInstance(), agentruntime.GetAllOnlineUUIDs)
		defaultService.notify = messageSender.SendEvent
	})
	return defaultService
}
func New(db *gorm.DB, online func() []string) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	if online == nil {
		online = func() []string { return nil }
	}
	// GORM's SQL diagnostics can include bound credentials. DDNS errors are
	// translated by the API instead of printing SQL statements with tokens.
	return &Service{db: db.Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}), cf: newCloudflare(), online: online, reload: make(chan struct{}, 1), wake: make(chan struct{}, 1), settle: addressSettleDelay, ctx: ctx, cancel: cancel}
}
func (s *Service) Start() { s.start.Do(func() { go s.schedule() }) }
func (s *Service) Stop()  { s.cancel() }
func (s *Service) schedule() {
	var due time.Time // set while an address-triggered sync is pending
	for {
		wait := time.Until(due)
		if due.IsZero() {
			cfg, err := s.settings()
			interval := 5
			if err == nil && cfg.Interval >= 1 && cfg.Interval <= 1440 {
				interval = cfg.Interval
			}
			wait = time.Duration(interval) * time.Minute
		}
		s.nextRun.Store(time.Now().Add(wait).UnixNano())
		timer := time.NewTimer(wait)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-s.reload:
			timer.Stop()
			continue
		case <-s.wake:
			timer.Stop()
			// Later changes join the pending sync instead of postponing it.
			if due.IsZero() {
				due = time.Now().Add(s.settle)
			}
			continue
		case <-timer.C:
		}
		source := syncScheduled
		if !due.IsZero() {
			source = syncAddress
		}
		due = time.Time{}
		// Re-read before a write: disabling takes effect immediately.
		cfg, err := s.settings()
		if err != nil || !cfg.Enabled {
			continue
		}
		_, err = s.sync(s.ctx, source)
		switch {
		case err == ErrBusy && source == syncAddress:
			due = time.Now().Add(s.settle)
		case err != nil && err != ErrBusy:
			log.Println("DDNS scheduled sync failed")
		}
	}
}

// NodeAddressChanged schedules a sync shortly after an Agent reports a new
// address for a node that any DDNS record uses, instead of waiting for the next
// interval. The periodic sync remains the fallback, for example for changes
// reported while DDNS was disabled.
func (s *Service) NodeAddressChanged(uuid string) {
	rows := []models.DDNSRecord{}
	if err := s.db.Select("source_nodes").Find(&rows).Error; err != nil {
		return
	}
	for _, r := range rows {
		for _, id := range r.SourceNodes {
			if id == uuid {
				select {
				case s.wake <- struct{}{}:
				default:
				}
				return
			}
		}
	}
}

type SyncResult struct {
	ID         string `json:"id"`
	RecordName string `json:"record_name"`
	RecordType string `json:"record_type"`
	Action     string `json:"action"`
	IP         string `json:"ip,omitempty"`
	Error      string `json:"error,omitempty"`
	Detail     string `json:"detail"`
}
type SyncReport struct {
	OK      bool         `json:"ok"`
	Total   int          `json:"total"`
	Changed int          `json:"changed"`
	Skipped int          `json:"skipped"`
	Errors  int          `json:"errors"`
	Records []SyncResult `json:"records"`
}

func (s *Service) Sync(parent context.Context) (SyncReport, error) {
	return s.sync(parent, syncManual)
}

// SyncRecord syncs one record now, even while scheduled sync is disabled. As
// with a full manual sync, the administrator's action is always logged.
func (s *Service) SyncRecord(parent context.Context, id string) (RecordView, SyncResult, error) {
	ctx, end, err := s.begin(parent)
	if err != nil {
		return RecordView{}, SyncResult{}, err
	}
	defer end()
	cfg, err := s.settings()
	if err != nil {
		return RecordView{}, SyncResult{}, err
	}
	var row models.DDNSRecord
	if err = s.db.First(&row, "id = ?", id).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		return RecordView{}, SyncResult{}, ErrNotFound
	} else if err != nil {
		return RecordView{}, SyncResult{}, err
	}
	byID, err := s.nodesByID()
	if err != nil {
		return RecordView{}, SyncResult{}, err
	}
	result := s.syncRecord(ctx, cfg, row, byID, map[string][]zone{})
	if err = appendLog(s.db, models.DDNSLog{RecordID: row.ID, RecordName: row.RecordName, RecordType: row.RecordType, Action: "sync", Success: result.Error == "", Detail: "手动同步：" + result.Detail, IP: result.IP}); err != nil {
		return RecordView{}, result, err
	}
	if err = s.db.First(&row, "id = ?", id).Error; err != nil {
		return RecordView{}, result, err
	}
	return recordView(row), result, nil
}

func (s *Service) nodesByID() (map[string]Node, error) {
	nodes, err := s.Nodes()
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Node, len(nodes))
	for _, n := range nodes {
		byID[n.UUID] = n
	}
	return byID, nil
}

// begin takes the lock shared with edits and returns a context that ends after
// two minutes or when the service stops. end releases both.
func (s *Service) begin(parent context.Context) (ctx context.Context, end func(), err error) {
	if !s.mu.TryLock() {
		return nil, nil, ErrBusy
	}
	s.running.Store(true)
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	stop := context.AfterFunc(s.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
		s.running.Store(false)
		s.mu.Unlock()
	}, nil
}

func (s *Service) sync(parent context.Context, source syncSource) (SyncReport, error) {
	result := SyncReport{OK: true, Records: []SyncResult{}}
	ctx, end, err := s.begin(parent)
	if err != nil {
		return result, err
	}
	defer end()
	cfg, err := s.settings()
	if err != nil {
		return result, err
	}
	if source != syncManual && !cfg.Enabled {
		return result, nil
	}
	records := []models.DDNSRecord{}
	if err = s.db.Order("created_at,id").Find(&records).Error; err != nil {
		return result, err
	}
	byID, err := s.nodesByID()
	if err != nil {
		return result, err
	}
	cache := map[string][]zone{}
	for _, r := range records {
		recordResult := s.syncRecord(ctx, cfg, r, byID, cache)
		result.Records = append(result.Records, recordResult)
		switch recordResult.Action {
		case "create", "update":
			result.Changed++
		case "skip":
			result.Skipped++
		default:
			result.Errors++
		}
	}
	result.Total = len(records)
	result.OK = result.Errors == 0
	// An automatic round with nothing written or failed leaves no summary, so the
	// bounded log keeps real changes instead of hours of unchanged rounds.
	if source != syncManual && result.Changed == 0 && result.Errors == 0 {
		return result, nil
	}
	detail := fmt.Sprintf("%s完成：共 %d 条，创建/更新 %d 条，跳过 %d 条，失败 %d 条", source.label(), result.Total, result.Changed, result.Skipped, result.Errors)
	if err = appendLog(s.db, models.DDNSLog{Action: "sync", Success: result.OK, Detail: detail}); err != nil {
		return result, err
	}
	return result, nil
}

// recordLogWanted reports whether a record's sync outcome belongs in the
// bounded log. Writes and failures always do. A skip only does when it changes
// the record's state: losing every usable source address, or recovering from
// that or from an error.
func recordLogWanted(prevAction, prevDetail, action, detail string) bool {
	switch {
	case action != "skip":
		return true
	case detail == detailNoAddress:
		return prevDetail != detailNoAddress
	default:
		return prevAction == "error" || prevDetail == detailNoAddress
	}
}
func targetNode(r models.DDNSRecord, nodes map[string]Node) (Node, string) {
	for _, id := range r.SourceNodes {
		n, ok := nodes[id]
		if !ok || !n.Online {
			continue
		}
		value := n.IPv4
		if r.RecordType == "AAAA" {
			value = n.IPv6
		}
		if ip := publicIP(value, r.RecordType); ip != "" {
			return n, ip
		}
	}
	return Node{}, ""
}
func (s *Service) syncRecord(ctx context.Context, cfg models.DDNSSettings, row models.DDNSRecord, nodes map[string]Node, cache map[string][]zone) SyncResult {
	result := SyncResult{ID: row.ID, RecordName: row.RecordName, RecordType: row.RecordType, Action: "error"}
	prevAction, prevDetail := row.LastAction, row.LastDetail
	token := row.APIToken
	if token == "" {
		token = cfg.APIToken
	}
	detail := ""
	node := Node{}
	perform := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if token == "" {
			return fmt.Errorf("未配置 Cloudflare API Token")
		}
		var ip string
		node, ip = targetNode(row, nodes)
		if ip == "" {
			result.Action = "skip"
			detail = detailNoAddress
			return nil
		}
		zoneID := row.ZoneID
		if zoneID == "" {
			zones, ok := cache[token]
			if !ok {
				var err error
				zones, err = s.cf.zones(ctx, token)
				if err != nil {
					return err
				}
				cache[token] = zones
			}
			zoneID = resolveZone(zones, row.RecordName)
			if zoneID == "" {
				return fmt.Errorf("未找到匹配域名，请检查 Token 的 Zone:Read 权限或手动填写 Zone ID")
			}
		}
		if !validID(zoneID) {
			return fmt.Errorf("Cloudflare Zone ID 无效")
		}
		existing, err := s.cf.lookup(ctx, token, zoneID, row.RecordName, row.RecordType)
		if err != nil {
			return err
		}
		ttl := row.TTL
		if row.Proxied {
			ttl = 1
		}
		payload := dnsRecord{Type: row.RecordType, Name: row.RecordName, Content: ip, TTL: ttl, Proxied: row.Proxied}
		id := ""
		action := "create"
		if existing != nil {
			id = existing.ID
			action = "update"
			if sameIP(existing.Content, ip) && existing.Proxied == row.Proxied && (row.Proxied || existing.TTL == ttl) {
				result.Action = "skip"
				result.IP = ip
				detail = detailUnchanged
				return nil
			}
		}
		if err = s.cf.write(ctx, token, zoneID, id, payload); err != nil {
			return err
		}
		result.Action = action
		result.IP = ip
		detail = "DNS 记录已同步到 " + ip
		return nil
	}
	if err := perform(); err != nil {
		result.Error = describeError(err, token)
		detail = result.Error
	}
	result.Detail = detail
	now := time.Now().UTC()
	row.LastCheckedAt = &now
	row.LastAction = result.Action
	row.LastError = result.Error
	row.LastDetail = detail
	if result.IP != "" {
		row.LastIP = result.IP
		row.LastNode = node.Name
	}
	if result.Action == "create" || result.Action == "update" {
		row.LastUpdateAt = &now
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(&row).Error; err != nil {
			return err
		}
		if !recordLogWanted(prevAction, prevDetail, result.Action, detail) {
			return nil
		}
		return appendLog(tx, models.DDNSLog{RecordID: row.ID, RecordName: row.RecordName, RecordType: row.RecordType, Action: result.Action, Success: result.Error == "", Detail: detail, IP: result.IP})
	})
	if err != nil {
		result.Action = "error"
		result.Error = "保存 DDNS 同步状态失败"
		result.Detail = result.Error
		return result
	}
	if (result.Action == "create" || result.Action == "update") && cfg.Notify && s.notify != nil {
		event := models.EventMessage{Event: "DDNS", Emoji: "🌐", Time: now, Clients: []models.Client{{UUID: node.UUID, Name: node.Name}}, Message: fmt.Sprintf("DDNS %s：%s → %s（节点 %s）", result.Action, row.RecordName, result.IP, node.Name)}
		if err := s.notify(event); err != nil {
			_ = appendLog(s.db, models.DDNSLog{RecordID: row.ID, RecordName: row.RecordName, RecordType: row.RecordType, Action: "notify", Success: false, Detail: "DNS 同步成功，发送通知失败"})
		}
	}
	return result
}
