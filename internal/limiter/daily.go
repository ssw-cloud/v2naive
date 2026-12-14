package limiter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
	_ "time/tzdata"

	log "github.com/sirupsen/logrus"
)

const dailyPersistInterval = 30 * time.Second

func BeijingLocation() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

type DailyLimitConfig struct {
	ThresholdBytes int64
	SpeedLimit     int
	Location       *time.Location
	StatePath      string
	Now            func() time.Time
}

func (c DailyLimitConfig) Enabled() bool {
	return c.ThresholdBytes > 0 && c.SpeedLimit > 0
}

type Options struct {
	NodeSpeedLimit int
	DailyLimit     DailyLimitConfig
}

type RecordTrafficResult struct {
	Triggered      bool
	TotalBytes     int64
	ThresholdBytes int64
	AutoSpeedLimit int
	EffectiveLimit int
}

type dailyUserRecord struct {
	UID          int       `json:"uid,omitempty"`
	TrafficBytes int64     `json:"traffic_bytes"`
	Throttled    bool      `json:"throttled"`
	ThrottledAt  time.Time `json:"throttled_at,omitempty"`
}

type dailyTrafficSnapshot struct {
	Date           string                      `json:"date"`
	Timezone       string                      `json:"timezone"`
	ThresholdBytes int64                       `json:"threshold_bytes"`
	SpeedLimit     int                         `json:"speed_limit"`
	UpdatedAt      time.Time                   `json:"updated_at"`
	Users          map[string]*dailyUserRecord `json:"users"`
}

type dayResetInfo struct {
	occurred bool
	date     string
	cleared  int
	restored int
}

func (l *Limiter) initDailyStateLocked(now time.Time) (needPersist bool) {
	if !l.dailyCfg.Enabled() {
		return false
	}
	if l.dailyLoc == nil {
		l.dailyLoc = BeijingLocation()
	}
	today := dayKey(now, l.dailyLoc)
	l.dailyDate = today
	l.dailyUsers = make(map[string]*dailyUserRecord)

	if l.dailyCfg.StatePath == "" {
		return false
	}
	raw, err := os.ReadFile(l.dailyCfg.StatePath)
	if err != nil {
		if !os.IsNotExist(err) {
			log.WithFields(log.Fields{
				"path": l.dailyCfg.StatePath,
				"err":  err,
			}).Warn("read daily traffic state failed; starting fresh")
		}
		return false
	}

	var saved dailyTrafficSnapshot
	if err := json.Unmarshal(raw, &saved); err != nil {
		log.WithFields(log.Fields{
			"path": l.dailyCfg.StatePath,
			"err":  err,
		}).Warn("decode daily traffic state failed; starting fresh")
		return false
	}

	if saved.Date != today {
		// Stale state from a previous day: clear and persist a fresh empty state for today.
		l.dailyDirty = true
		return true
	}

	for uuid, rec := range saved.Users {
		if uuid == "" || rec == nil || rec.TrafficBytes <= 0 {
			continue
		}
		copied := &dailyUserRecord{
			UID:          rec.UID,
			TrafficBytes: rec.TrafficBytes,
		}
		if copied.TrafficBytes > l.dailyCfg.ThresholdBytes {
			copied.Throttled = true
			if !rec.ThrottledAt.IsZero() {
				copied.ThrottledAt = rec.ThrottledAt
			} else {
				copied.ThrottledAt = now.In(l.dailyLoc)
			}
		}
		l.dailyUsers[uuid] = copied
	}
	return false
}

func (l *Limiter) CurrentNodeSpeedLimit() int {
	if l == nil {
		return 0
	}
	l.dailyMu.Lock()
	limit := l.NodeSpeedLimit
	l.dailyMu.Unlock()
	return limit
}

func (l *Limiter) DailyLimitConfig() DailyLimitConfig {
	if l == nil {
		return DailyLimitConfig{}
	}
	l.dailyMu.Lock()
	cfg := l.dailyCfg
	l.dailyMu.Unlock()
	return cfg
}

func (l *Limiter) UpdateSpeedLimits(nodeSpeedLimit int, dailyCfg DailyLimitConfig) {
	if l == nil {
		return
	}
	if nodeSpeedLimit < 0 {
		nodeSpeedLimit = 0
	}
	if dailyCfg.ThresholdBytes < 0 {
		dailyCfg.ThresholdBytes = 0
	}
	if dailyCfg.SpeedLimit < 0 {
		dailyCfg.SpeedLimit = 0
	}

	l.dailyMu.Lock()
	if dailyCfg.Location == nil {
		if l.dailyLoc != nil {
			dailyCfg.Location = l.dailyLoc
		} else {
			dailyCfg.Location = BeijingLocation()
		}
	}
	if dailyCfg.StatePath == "" {
		dailyCfg.StatePath = l.dailyCfg.StatePath
	}
	if dailyCfg.Now == nil {
		dailyCfg.Now = l.dailyCfg.Now
	}

	wasEnabled := l.dailyCfg.Enabled()
	l.NodeSpeedLimit = nodeSpeedLimit
	l.dailyCfg = dailyCfg
	l.dailyLoc = dailyCfg.Location
	nowEnabled := l.dailyCfg.Enabled()
	now := l.nowLocked()

	var reset dayResetInfo
	needPersist := false
	if !wasEnabled && nowEnabled {
		needPersist = l.initDailyStateLocked(now)
	} else if wasEnabled && nowEnabled {
		reset = l.ensureCurrentDayLocked(now)
		for _, rec := range l.dailyUsers {
			if rec == nil {
				continue
			}
			if rec.TrafficBytes > l.dailyCfg.ThresholdBytes {
				if !rec.Throttled {
					rec.Throttled = true
					rec.ThrottledAt = now.In(l.dailyLoc)
				}
			} else {
				rec.Throttled = false
				rec.ThrottledAt = time.Time{}
			}
		}
		l.dailyDirty = true
		needPersist = true
	} else if wasEnabled && !nowEnabled {
		for _, rec := range l.dailyUsers {
			if rec != nil {
				rec.Throttled = false
				rec.ThrottledAt = time.Time{}
			}
		}
	}
	l.dailyMu.Unlock()

	if reset.occurred {
		l.handleDayReset(reset)
	} else {
		l.refreshAllBuckets()
		if needPersist {
			l.persistDailyState()
		}
	}

	if nowEnabled {
		l.ensureDailyLoopIfDesired()
	}
}

func (l *Limiter) nowLocked() time.Time {
	if l != nil && l.dailyCfg.Now != nil {
		return l.dailyCfg.Now()
	}
	return time.Now()
}

func (l *Limiter) now() time.Time {
	l.dailyMu.Lock()
	nowFn := l.dailyCfg.Now
	l.dailyMu.Unlock()
	if nowFn != nil {
		return nowFn()
	}
	return time.Now()
}

func dayKey(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = BeijingLocation()
	}
	return t.In(loc).Format("2006-01-02")
}

func nextMidnight(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = BeijingLocation()
	}
	local := t.In(loc)
	return time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, loc)
}

func (l *Limiter) ensureCurrentDayLocked(now time.Time) dayResetInfo {
	today := dayKey(now, l.dailyLoc)
	if l.dailyDate == "" {
		l.dailyDate = today
		if l.dailyUsers == nil {
			l.dailyUsers = make(map[string]*dailyUserRecord)
		}
		return dayResetInfo{}
	}
	if l.dailyDate == today {
		return dayResetInfo{}
	}

	cleared := len(l.dailyUsers)
	restored := 0
	for _, rec := range l.dailyUsers {
		if rec != nil && rec.Throttled {
			restored++
		}
	}
	l.dailyDate = today
	l.dailyUsers = make(map[string]*dailyUserRecord)
	l.dailyDirty = true
	return dayResetInfo{
		occurred: true,
		date:     today,
		cleared:  cleared,
		restored: restored,
	}
}

func (l *Limiter) handleDayReset(reset dayResetInfo) {
	if !reset.occurred {
		return
	}
	l.refreshAllBuckets()
	l.persistDailyState()
	log.WithFields(log.Fields{
		"date":           reset.date,
		"cleared_users":  reset.cleared,
		"restored_users": reset.restored,
	}).Info("daily traffic stats and auto speed limit list reset")
}

func (l *Limiter) ResetIfNewDay() bool {
	if l == nil {
		return false
	}
	l.dailyMu.Lock()
	if !l.dailyCfg.Enabled() {
		l.dailyMu.Unlock()
		return false
	}
	reset := l.ensureCurrentDayLocked(l.nowLocked())
	l.dailyMu.Unlock()
	if reset.occurred {
		l.handleDayReset(reset)
		return true
	}
	return false
}

func (l *Limiter) effectiveSpeedLimit(uuid string, userSpeedLimit int) int {
	l.dailyMu.Lock()
	nodeLimit := l.NodeSpeedLimit
	dailyEnabled := l.dailyCfg.Enabled()
	dailySpeedLimit := l.dailyCfg.SpeedLimit
	var reset dayResetInfo
	throttled := false
	if dailyEnabled && uuid != "" {
		reset = l.ensureCurrentDayLocked(l.nowLocked())
		if !reset.occurred {
			rec := l.dailyUsers[uuid]
			throttled = rec != nil && rec.Throttled
		}
	}
	l.dailyMu.Unlock()

	if reset.occurred {
		l.handleDayReset(reset)
	}

	limit := DetermineSpeedLimit(nodeLimit, userSpeedLimit)
	if throttled {
		limit = DetermineSpeedLimit(limit, dailySpeedLimit)
	}
	return limit
}

func (l *Limiter) RecordTraffic(uuid string, uid int, bytes int64) RecordTrafficResult {
	if l == nil || uuid == "" || bytes <= 0 {
		return RecordTrafficResult{}
	}

	l.dailyMu.Lock()
	if !l.dailyCfg.Enabled() {
		l.dailyMu.Unlock()
		return RecordTrafficResult{}
	}
	now := l.nowLocked()
	reset := l.ensureCurrentDayLocked(now)
	rec, ok := l.dailyUsers[uuid]
	if !ok {
		rec = &dailyUserRecord{}
		l.dailyUsers[uuid] = rec
	}
	if uid > 0 {
		rec.UID = uid
	} else if rec.UID == 0 {
		rec.UID = l.UserID(uuid)
	}
	rec.TrafficBytes += bytes
	totalBytes := rec.TrafficBytes
	l.dailyDirty = true

	thresholdBytes := l.dailyCfg.ThresholdBytes
	autoSpeedLimit := l.dailyCfg.SpeedLimit
	nodeSpeedLimit := l.NodeSpeedLimit

	triggered := false
	if !rec.Throttled && rec.TrafficBytes > thresholdBytes {
		rec.Throttled = true
		rec.ThrottledAt = now.In(l.dailyLoc)
		triggered = true
	}
	needPeriodicPersist := l.dailyCfg.StatePath != "" && l.dailyDirty && now.Sub(l.lastPersist) >= dailyPersistInterval
	l.dailyMu.Unlock()

	if reset.occurred {
		l.handleDayReset(reset)
	}

	effectiveLimit := 0
	if triggered {
		baseUserLimit := 0
		if infoValue, ok := l.UserLimitInfo.Load(uuid); ok {
			baseUserLimit = infoValue.(*UserLimitInfo).SpeedLimit
		}
		effectiveLimit = DetermineSpeedLimit(DetermineSpeedLimit(nodeSpeedLimit, baseUserLimit), autoSpeedLimit)
		l.updateBucket(uuid, effectiveLimit)
		l.persistDailyState()
	} else if needPeriodicPersist {
		l.persistDailyState()
	}

	return RecordTrafficResult{
		Triggered:      triggered,
		TotalBytes:     totalBytes,
		ThresholdBytes: thresholdBytes,
		AutoSpeedLimit: autoSpeedLimit,
		EffectiveLimit: effectiveLimit,
	}
}

func (l *Limiter) DailyTrafficBytes(uuid string) int64 {
	if l == nil || uuid == "" {
		return 0
	}
	l.dailyMu.Lock()
	if !l.dailyCfg.Enabled() {
		l.dailyMu.Unlock()
		return 0
	}
	reset := l.ensureCurrentDayLocked(l.nowLocked())
	var total int64
	if !reset.occurred {
		if rec := l.dailyUsers[uuid]; rec != nil {
			total = rec.TrafficBytes
		}
	}
	l.dailyMu.Unlock()
	if reset.occurred {
		l.handleDayReset(reset)
		return 0
	}
	return total
}

func (l *Limiter) FlushDailyStateIfDirty() {
	if l == nil {
		return
	}
	l.dailyMu.Lock()
	shouldFlush := l.dailyCfg.Enabled() && l.dailyCfg.StatePath != "" && l.dailyDirty
	l.dailyMu.Unlock()
	if shouldFlush {
		l.persistDailyState()
	}
}

func (l *Limiter) persistDailyState() {
	if l == nil {
		return
	}
	l.persistMu.Lock()
	defer l.persistMu.Unlock()

	l.dailyMu.Lock()
	if !l.dailyCfg.Enabled() || l.dailyCfg.StatePath == "" {
		l.dailyMu.Unlock()
		return
	}
	statePath := l.dailyCfg.StatePath
	now := l.nowLocked()
	users := make(map[string]*dailyUserRecord, len(l.dailyUsers))
	for uuid, rec := range l.dailyUsers {
		if rec == nil {
			continue
		}
		copied := *rec
		users[uuid] = &copied
	}
	tzName := "Asia/Shanghai"
	if l.dailyLoc != nil {
		tzName = l.dailyLoc.String()
	}
	snapshot := dailyTrafficSnapshot{
		Date:           l.dailyDate,
		Timezone:       tzName,
		ThresholdBytes: l.dailyCfg.ThresholdBytes,
		SpeedLimit:     l.dailyCfg.SpeedLimit,
		UpdatedAt:      now.In(l.dailyLoc),
		Users:          users,
	}
	l.dailyDirty = false
	l.lastPersist = now
	l.dailyMu.Unlock()

	body, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		log.WithError(err).Warn("marshal daily traffic state failed")
		return
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0755); err != nil {
		log.WithError(err).Warn("create daily traffic state directory failed")
		return
	}
	tmpPath := statePath + ".tmp"
	if err := os.WriteFile(tmpPath, body, 0600); err != nil {
		log.WithError(err).Warn("write daily traffic state failed")
		return
	}
	if err := os.Rename(tmpPath, statePath); err != nil {
		log.WithError(err).Warn("commit daily traffic state failed")
	}
}

func (l *Limiter) StartDailyResetLoop() {
	if l == nil {
		return
	}
	l.dailyLoopMu.Lock()
	l.dailyLoopDesired = true
	l.dailyLoopMu.Unlock()
	l.ensureDailyLoopIfDesired()
}

func (l *Limiter) ensureDailyLoopIfDesired() {
	if l == nil {
		return
	}
	l.dailyMu.Lock()
	enabled := l.dailyCfg.Enabled()
	l.dailyMu.Unlock()
	if !enabled {
		return
	}

	l.dailyLoopMu.Lock()
	if !l.dailyLoopDesired || l.dailyLoopRunning || l.dailyLoopClosed {
		l.dailyLoopMu.Unlock()
		return
	}
	l.dailyLoopRunning = true
	l.dailyLoopWG.Add(1)
	l.dailyLoopMu.Unlock()

	go func() {
		defer l.dailyLoopWG.Done()
		for {
			l.dailyMu.Lock()
			loc := l.dailyLoc
			now := l.nowLocked()
			l.dailyMu.Unlock()

			wait := nextMidnight(now, loc).Sub(now)
			if wait <= 0 {
				wait = time.Second
			} else if wait > time.Minute {
				wait = time.Minute
			}
			timer := time.NewTimer(wait)
			select {
			case <-l.dailyStopCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return
			case <-timer.C:
				l.ResetIfNewDay()
				l.FlushDailyStateIfDirty()
			}
		}
	}()
}

func (l *Limiter) Close() {
	if l == nil {
		return
	}
	l.dailyLoopMu.Lock()
	if !l.dailyLoopClosed {
		l.dailyLoopClosed = true
		close(l.dailyStopCh)
	}
	l.dailyLoopMu.Unlock()
	l.dailyLoopWG.Wait()
	l.FlushDailyStateIfDirty()
}
