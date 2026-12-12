package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

// The client-key meter counts each client key's use of each credential group,
// per model and UTC day, and keeps it on disk so a restart loses nothing. It
// is fed by the usage records every upstream call already publishes, and it
// is what monthly caps are checked against. The file names a key only by the
// SHA-256 of the key (ClientKeyID): no key in clear, no prompt, no token. It is
// written with encoding/json: the hub's faster encoder refuses an array of
// 10,000 rows, which a busy month passes.
const (
	clientKeyMeterFileVersion = 1
	// clientKeyMeterSaveInterval bounds what a crash loses; a clean stop saves at once.
	clientKeyMeterSaveInterval = time.Second
	// clientKeyMeterWarnShare is the share of a cap at which a key is warned about.
	clientKeyMeterWarnShare = 0.8
)

// ClientKeyID names a client key without revealing it: the hex SHA-256 of the key.
func ClientKeyID(key string) string {
	if key == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(key))
	return hex.EncodeToString(digest[:])
}

// ClientKeyUsage holds the counts for one key, group, model and period.
type ClientKeyUsage struct {
	Requests         int64   `json:"requests"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CostUSD          float64 `json:"cost_usd"`
	// CostReports counts the calls whose upstream reported a cost.
	CostReports int64 `json:"cost_reports"`
}

// Tokens is the token total a token cap counts.
func (u ClientKeyUsage) Tokens() int64 {
	return u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

func (u *ClientKeyUsage) add(other ClientKeyUsage) {
	u.Requests += other.Requests
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.CacheReadTokens += other.CacheReadTokens
	u.CacheWriteTokens += other.CacheWriteTokens
	u.CostUSD += other.CostUSD
	u.CostReports += other.CostReports
}

type clientKeyDayKey struct {
	key, group, model, day string
}

type clientKeyMonthKey struct {
	month, key, group, model string
}

type clientKeyMeterRow struct {
	Key   string `json:"key"`
	Label string `json:"label,omitempty"`
	Group string `json:"group"`
	Model string `json:"model"`
	Day   string `json:"day"`
	ClientKeyUsage
}

type clientKeyMeterFile struct {
	Version int                 `json:"version"`
	Rows    []clientKeyMeterRow `json:"rows"`
}

type clientKeyMeter struct {
	mu   sync.Mutex
	days map[clientKeyDayKey]*ClientKeyUsage
	// months sums the days per month for cap checks; model "" holds the group's total.
	months map[clientKeyMonthKey]*ClientKeyUsage
	labels map[string]string
	warned map[string]bool
	now    func() time.Time
	dirty  bool

	// saveMu serializes file writes so an older snapshot never replaces a newer one.
	saveMu  sync.Mutex
	path    string
	cancel  context.CancelFunc
	done    chan struct{}
	failing bool
}

func (c *clientKeyMeter) clock() time.Time {
	if c.now != nil {
		return c.now().UTC()
	}
	return time.Now().UTC()
}

func (c *clientKeyMeter) ensure() {
	if c.days == nil {
		c.days = make(map[clientKeyDayKey]*ClientKeyUsage)
		c.months = make(map[clientKeyMonthKey]*ClientKeyUsage)
		c.labels = make(map[string]string)
		c.warned = make(map[string]bool)
	}
}

func meterMonth(day string) string {
	if len(day) >= 7 {
		return day[:7]
	}
	return day
}

// addLocked adds counts to a day row and to its month sums. Caller holds mu.
func (c *clientKeyMeter) addLocked(key, group, model, day string, counts ClientKeyUsage) {
	c.ensure()
	dayKey := clientKeyDayKey{key: key, group: group, model: model, day: day}
	row := c.days[dayKey]
	if row == nil {
		row = &ClientKeyUsage{}
		c.days[dayKey] = row
	}
	row.add(counts)
	month := meterMonth(day)
	for _, monthModel := range []string{model, ""} {
		monthKey := clientKeyMonthKey{month: month, key: key, group: group, model: monthModel}
		sum := c.months[monthKey]
		if sum == nil {
			sum = &ClientKeyUsage{}
			c.months[monthKey] = sum
		}
		sum.add(counts)
	}
}

// monthToDate returns a key's use of a group in the month of now: for one
// model, or for every model when model is "".
func (c *clientKeyMeter) monthToDate(keyID, group, model string, now time.Time) ClientKeyUsage {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.months == nil {
		return ClientKeyUsage{}
	}
	sum := c.months[clientKeyMonthKey{month: now.UTC().Format("2006-01"), key: keyID, group: group, model: model}]
	if sum == nil {
		return ClientKeyUsage{}
	}
	return *sum
}

// record counts one usage record. It returns the month-to-date sums the
// 80 percent check needs.
func (c *clientKeyMeter) record(keyID, label, group, model string, counts ClientKeyUsage, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensure()
	if label != "" {
		c.labels[keyID] = label
	}
	c.addLocked(keyID, group, model, at.UTC().Format("2006-01-02"), counts)
	c.dirty = true
}

func usageCountsFromRecord(record coreusage.Record) ClientKeyUsage {
	detail := record.Detail
	counts := ClientKeyUsage{
		InputTokens:      detail.InputTokens,
		OutputTokens:     detail.OutputTokens,
		CacheReadTokens:  detail.CacheReadTokens,
		CacheWriteTokens: detail.CacheCreationTokens,
	}
	if !record.Failed {
		counts.Requests = 1
	}
	if detail.CostDetails != nil && detail.CostDetails.Cost != nil && *detail.CostDetails.Cost > 0 {
		counts.CostUSD = *detail.CostDetails.Cost
		counts.CostReports = 1
	}
	return counts
}

// clientKeyMeterPlugin feeds the manager's meter from the usage records.
type clientKeyMeterPlugin struct{ manager *Manager }

// ClientKeyMeterPlugin returns the usage plugin that feeds this manager's
// client-key meter. Register it once on the usage manager.
func (m *Manager) ClientKeyMeterPlugin() coreusage.Plugin {
	return clientKeyMeterPlugin{manager: m}
}

func (p clientKeyMeterPlugin) HandleUsage(ctx context.Context, record coreusage.Record) {
	if p.manager != nil {
		p.manager.recordClientKeyUsage(ctx, record)
	}
}

// recordClientKeyUsage charges a usage record to its key, group and model.
// The model is the accounting model the request was admitted for, so a cap
// is charged on the same model it is checked on; a record from a request
// that was never admitted falls back to its requested name.
func (m *Manager) recordClientKeyUsage(ctx context.Context, record coreusage.Record) {
	key := strings.TrimSpace(record.APIKey)
	if m == nil || key == "" {
		return
	}
	counts := usageCountsFromRecord(record)
	if counts.Requests == 0 && counts.Tokens() == 0 && counts.CostUSD == 0 {
		return
	}
	group := "unknown"
	if auth, ok := m.GetByID(record.AuthID); ok {
		group = CredentialGroup(auth)
	}
	model, admitted := clientKeyAccountingModelFromContext(ctx)
	if !admitted {
		model = record.Alias
		if strings.TrimSpace(model) == "" {
			model = record.Model
		}
		model = clientKeyAccountingModel(model)
	}
	at := record.RequestedAt
	if at.IsZero() {
		at = m.clientKeys.clock()
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	var policy internalconfig.APIKeyPolicy
	if cfg != nil {
		policy, _ = cfg.APIKeyPolicyFor(key)
	}
	keyID := ClientKeyID(key)
	m.clientKeys.record(keyID, policy.Label, group, model, counts, at)
	if limit, capped := policy.CapFor(group); capped {
		m.clientKeys.warnNearCap(keyID, policy.Label, group, model, limit, m.clientKeys.clock())
	}
}

// warnNearCap logs once per month and limit when a key passes 80 percent of a cap.
func (c *clientKeyMeter) warnNearCap(keyID, label, group, model string, limit internalconfig.MonthlyCap, now time.Time) {
	month := now.Format("2006-01")
	check := func(kind string, used, capValue float64) {
		if capValue <= 0 || used < capValue*clientKeyMeterWarnShare {
			return
		}
		mark := strings.Join([]string{month, keyID, group, kind}, "|")
		c.mu.Lock()
		c.ensure()
		seen := c.warned[mark]
		c.warned[mark] = true
		c.mu.Unlock()
		if seen {
			return
		}
		log.WithFields(log.Fields{"client_key": clientKeyLogName(keyID, label), "group": group, "limit": kind,
			"used": used, "cap": capValue, "share": used / capValue, "month": month}).Warn("client key passed 80 percent of its monthly cap")
	}
	if limit.USD > 0 {
		check("usd", c.monthToDate(keyID, group, "", now).CostUSD, limit.USD)
	}
	if tokens := limit.TokenCapFor(model); tokens > 0 {
		check("tokens:"+model, float64(c.monthToDate(keyID, group, model, now).Tokens()), float64(tokens))
	}
}

// clientKeyLogName names a key in logs by its label, or by the first eight
// characters of its ID when it has none.
func clientKeyLogName(keyID, label string) string {
	if label != "" {
		return label
	}
	if len(keyID) > 8 {
		return keyID[:8]
	}
	return keyID
}

// StartClientKeyMeter reads the meter saved at path once, then saves it every
// second while it changes, until StopClientKeyMeter. An empty path keeps the
// meter in memory only.
func (m *Manager) StartClientKeyMeter(ctx context.Context, path string) {
	ticker := time.NewTicker(clientKeyMeterSaveInterval)
	m.startClientKeyMeter(ctx, path, ticker.C, ticker.Stop)
}

func (m *Manager) startClientKeyMeter(ctx context.Context, path string, ticks <-chan time.Time, stopTicks func()) {
	if m == nil || path == "" {
		stopTicks()
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	meter := &m.clientKeys
	meter.saveMu.Lock()
	if meter.cancel != nil {
		meter.saveMu.Unlock()
		stopTicks()
		return
	}
	meter.path = path
	if errLoad := meter.load(); errLoad != nil {
		meter.setAsideUnreadable(errLoad)
	}
	runCtx, cancel := context.WithCancel(ctx)
	meter.cancel = cancel
	meter.done = make(chan struct{})
	done := meter.done
	meter.saveMu.Unlock()
	go func() {
		defer close(done)
		defer stopTicks()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticks:
				meter.save()
			}
		}
	}()
}

// StopClientKeyMeter ends the periodic save and saves once more.
func (m *Manager) StopClientKeyMeter() {
	if m == nil {
		return
	}
	meter := &m.clientKeys
	meter.saveMu.Lock()
	cancel, done := meter.cancel, meter.done
	meter.cancel, meter.done = nil, nil
	meter.saveMu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
	meter.save()
}

func (c *clientKeyMeter) load() error {
	data, errRead := os.ReadFile(c.path)
	if errors.Is(errRead, os.ErrNotExist) {
		return nil
	}
	if errRead != nil {
		return errRead
	}
	var file clientKeyMeterFile
	if errDecode := json.Unmarshal(data, &file); errDecode != nil {
		return errDecode
	}
	if file.Version != clientKeyMeterFileVersion {
		return fmt.Errorf("meter file version %d, want %d", file.Version, clientKeyMeterFileVersion)
	}
	keep := c.keptMonths()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensure()
	for _, row := range file.Rows {
		if row.Key == "" || !keep[meterMonth(row.Day)] {
			continue
		}
		if row.Label != "" {
			c.labels[row.Key] = row.Label
		}
		c.addLocked(row.Key, row.Group, row.Model, row.Day, row.ClientKeyUsage)
	}
	return nil
}

// setAsideUnreadable moves a ledger the meter could not read to a new name
// beside it, so the next save never writes over it, and says where it went.
// When it cannot be moved, the meter keeps counting in memory only. Caller
// holds saveMu.
func (c *clientKeyMeter) setAsideUnreadable(errLoad error) {
	aside := fmt.Sprintf("%s.unreadable-%s", c.path, c.clock().Format("20060102T150405.000000000Z"))
	errMove := os.ErrExist
	if _, errStat := os.Lstat(aside); errors.Is(errStat, os.ErrNotExist) {
		errMove = os.Rename(c.path, aside)
	}
	if errMove != nil {
		log.WithError(errLoad).WithField("move_error", errMove.Error()).
			Error("client key meter: saved usage not read and not moved aside; counting from zero in memory only, nothing will be saved over it")
		c.path = ""
		return
	}
	log.WithError(errLoad).WithField("moved_to", aside).
		Warn("client key meter: saved usage not read; moved aside to " + filepath.Base(aside) + "; counting from zero")
}

// keptMonths are the months the file keeps: this one and the one before.
func (c *clientKeyMeter) keptMonths() map[string]bool {
	now := c.clock()
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	return map[string]bool{first.Format("2006-01"): true, first.AddDate(0, -1, 0).Format("2006-01"): true}
}

func (c *clientKeyMeter) save() {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	if c.path == "" {
		return
	}
	keep := c.keptMonths()
	c.mu.Lock()
	if !c.dirty {
		c.mu.Unlock()
		return
	}
	file := clientKeyMeterFile{Version: clientKeyMeterFileVersion, Rows: make([]clientKeyMeterRow, 0, len(c.days))}
	for key, counts := range c.days {
		if !keep[meterMonth(key.day)] {
			continue
		}
		file.Rows = append(file.Rows, clientKeyMeterRow{Key: key.key, Label: c.labels[key.key], Group: key.group,
			Model: key.model, Day: key.day, ClientKeyUsage: *counts})
	}
	c.dirty = false
	c.mu.Unlock()
	sort.Slice(file.Rows, func(i, j int) bool {
		a, b := file.Rows[i], file.Rows[j]
		return a.Day+a.Key+a.Group+a.Model < b.Day+b.Key+b.Group+b.Model
	})
	if errWrite := writeClientKeyMeterFile(c.path, file); errWrite != nil {
		c.mu.Lock()
		c.dirty = true
		c.mu.Unlock()
		if !c.failing {
			log.WithError(errWrite).Warn("client key meter: usage not saved; retrying")
		}
		c.failing = true
		return
	}
	c.failing = false
}

func writeClientKeyMeterFile(path string, file clientKeyMeterFile) error {
	data, errEncode := json.Marshal(file)
	if errEncode != nil {
		return errEncode
	}
	temp, errCreate := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if errCreate != nil {
		return errCreate
	}
	tempPath := temp.Name()
	_, errWrite := temp.Write(data)
	errSync := temp.Sync()
	errClose := temp.Close()
	if errWrite == nil {
		errWrite = errSync
	}
	if errWrite == nil {
		errWrite = errClose
	}
	if errWrite == nil {
		errWrite = os.Chmod(tempPath, 0o600)
	}
	if errWrite == nil {
		errWrite = os.Rename(tempPath, path)
	}
	if errWrite != nil {
		if errRemove := os.Remove(tempPath); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			log.WithError(errRemove).Debug("client key meter: temporary file not removed")
		}
	}
	return errWrite
}

// ClientKeyUsageReport is the month-to-date table of every client key's use of
// every credential group, with the caps that apply.
type ClientKeyUsageReport struct {
	Month    string    `json:"month"`
	ResetsAt time.Time `json:"resets_at"`
	// WarnShare is the share of a cap that sets a row's warn mark.
	WarnShare float64             `json:"warn_share"`
	Rows      []ClientKeyUsageRow `json:"rows"`
}

// ClientKeyUsageRow is one key's use of one group and model this month.
type ClientKeyUsageRow struct {
	// Label is the key's label from its policy; KeyID is the start of its SHA-256.
	Label string `json:"label,omitempty"`
	KeyID string `json:"key_id"`
	Group string `json:"group"`
	Model string `json:"model"`
	ClientKeyUsage
	// GroupCostUSD is the key's reported cost on the group this month, all models.
	GroupCostUSD float64 `json:"group_cost_usd"`
	CapUSD       float64 `json:"cap_usd,omitempty"`
	CapTokens    int64   `json:"cap_tokens,omitempty"`
	// ShareUsed is the larger of the cost and token shares of their caps.
	ShareUsed  float64 `json:"share_used"`
	Warn       bool    `json:"warn"`
	CapReached bool    `json:"cap_reached"`
}

// ClientKeyUsageReport reads the meter for the month of now.
func (m *Manager) ClientKeyUsageReport(now time.Time) ClientKeyUsageReport {
	now = now.UTC()
	month := now.Format("2006-01")
	report := ClientKeyUsageReport{Month: month, WarnShare: clientKeyMeterWarnShare,
		ResetsAt: time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC), Rows: []ClientKeyUsageRow{}}
	if m == nil {
		return report
	}
	policies := make(map[string]internalconfig.APIKeyPolicy)
	if cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config); cfg != nil {
		for key, policy := range cfg.APIKeyPolicies {
			policies[ClientKeyID(key)] = policy
		}
	}
	meter := &m.clientKeys
	meter.mu.Lock()
	type usageRow struct {
		key   clientKeyMonthKey
		usage ClientKeyUsage
		group ClientKeyUsage
	}
	var rows []usageRow
	labels := make(map[string]string, len(meter.labels))
	for key, usage := range meter.months {
		if key.month != month || key.model == "" {
			continue
		}
		var groupTotal ClientKeyUsage
		if total := meter.months[clientKeyMonthKey{month: month, key: key.key, group: key.group}]; total != nil {
			groupTotal = *total
		}
		rows = append(rows, usageRow{key: key, usage: *usage, group: groupTotal})
	}
	for keyID, label := range meter.labels {
		labels[keyID] = label
	}
	meter.mu.Unlock()
	for _, row := range rows {
		policy, hasPolicy := policies[row.key.key]
		label := labels[row.key.key]
		if hasPolicy && policy.Label != "" {
			label = policy.Label
		}
		out := ClientKeyUsageRow{Label: label, KeyID: shortClientKeyID(row.key.key), Group: row.key.group,
			Model: row.key.model, ClientKeyUsage: row.usage, GroupCostUSD: row.group.CostUSD}
		if limit, capped := policy.CapFor(row.key.group); hasPolicy && capped {
			out.CapUSD = limit.USD
			out.CapTokens = limit.TokenCapFor(row.key.model)
			if out.CapUSD > 0 {
				out.ShareUsed = row.group.CostUSD / out.CapUSD
			}
			if out.CapTokens > 0 {
				if share := float64(row.usage.Tokens()) / float64(out.CapTokens); share > out.ShareUsed {
					out.ShareUsed = share
				}
			}
			out.Warn = out.ShareUsed >= clientKeyMeterWarnShare
			out.CapReached = out.ShareUsed >= 1
		}
		report.Rows = append(report.Rows, out)
	}
	sort.Slice(report.Rows, func(i, j int) bool {
		a, b := report.Rows[i], report.Rows[j]
		return a.Label+"|"+a.KeyID+"|"+a.Group+"|"+a.Model < b.Label+"|"+b.KeyID+"|"+b.Group+"|"+b.Model
	})
	return report
}

func shortClientKeyID(keyID string) string {
	if len(keyID) > 12 {
		return keyID[:12]
	}
	return keyID
}
