package limiter

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/juju/ratelimit"
	panel "github.com/ssw-cloud/v2naive/internal/panel"
)

type DynamicBucket struct {
	bucket atomic.Pointer[ratelimit.Bucket]
}

func NewDynamicBucket(rate int64) *DynamicBucket {
	d := &DynamicBucket{}
	d.Update(rate)
	return d
}

func (d *DynamicBucket) Get() *ratelimit.Bucket {
	if d == nil {
		return nil
	}
	return d.bucket.Load()
}

func (d *DynamicBucket) Update(rate int64) {
	if rate <= 0 {
		d.bucket.Store(nil)
		return
	}
	d.bucket.Store(ratelimit.NewBucketWithQuantum(time.Second, rate, rate))
}

func (d *DynamicBucket) Wait(count int64) {
	if count <= 0 {
		return
	}
	if b := d.Get(); b != nil {
		b.Wait(count)
	}
}

type Limiter struct {
	NodeSpeedLimit int
	aliveMu        sync.RWMutex
	AliveList      map[int]int
	UserOnlineIP   *sync.Map
	OldUserOnline  *sync.Map
	UserLimitInfo  *sync.Map
	SpeedLimiter   *sync.Map

	dailyCfg         DailyLimitConfig
	dailyLoc         *time.Location
	dailyMu          sync.Mutex
	dailyDate        string
	dailyUsers       map[string]*dailyUserRecord
	dailyDirty       bool
	lastPersist      time.Time
	persistMu        sync.Mutex
	dailyStopCh      chan struct{}
	dailyLoopMu      sync.Mutex
	dailyLoopDesired bool
	dailyLoopRunning bool
	dailyLoopClosed  bool
	dailyLoopWG      sync.WaitGroup
}

type UserLimitInfo struct {
	UID               int
	SpeedLimit        int
	DeviceLimit       int
	DynamicSpeedLimit int
	ExpireTime        int64
}

func New(users []panel.UserInfo, aliveList map[int]int, nodeSpeedLimit int) *Limiter {
	return NewWithOptions(users, aliveList, Options{
		NodeSpeedLimit: nodeSpeedLimit,
	})
}

func NewWithOptions(users []panel.UserInfo, aliveList map[int]int, opts Options) *Limiter {
	nodeSpeedLimit := opts.NodeSpeedLimit
	if nodeSpeedLimit < 0 {
		nodeSpeedLimit = 0
	}
	dailyLoc := opts.DailyLimit.Location
	if dailyLoc == nil {
		dailyLoc = BeijingLocation()
	}
	opts.DailyLimit.Location = dailyLoc
	l := &Limiter{
		NodeSpeedLimit: nodeSpeedLimit,
		AliveList:      cloneAliveList(aliveList),
		UserOnlineIP:   new(sync.Map),
		OldUserOnline:  new(sync.Map),
		UserLimitInfo:  new(sync.Map),
		SpeedLimiter:   new(sync.Map),
		dailyCfg:       opts.DailyLimit,
		dailyLoc:       dailyLoc,
		dailyStopCh:    make(chan struct{}),
	}
	for _, user := range users {
		l.UserLimitInfo.Store(user.Uuid, &UserLimitInfo{
			UID:         user.Id,
			SpeedLimit:  user.SpeedLimit,
			DeviceLimit: user.DeviceLimit,
		})
	}
	l.dailyMu.Lock()
	needPersist := l.initDailyStateLocked(l.nowLocked())
	l.dailyMu.Unlock()
	if needPersist {
		l.persistDailyState()
	}
	return l
}

func (l *Limiter) SetAliveList(alive map[int]int) {
	l.aliveMu.Lock()
	l.AliveList = cloneAliveList(alive)
	l.aliveMu.Unlock()
}

func (l *Limiter) UpdateUsers(added, deleted, modified []panel.UserInfo) {
	for _, user := range deleted {
		l.UserLimitInfo.Delete(user.Uuid)
		l.UserOnlineIP.Delete(user.Uuid)
		if value, ok := l.SpeedLimiter.LoadAndDelete(user.Uuid); ok {
			value.(*DynamicBucket).Update(0)
		}
		l.aliveMu.Lock()
		delete(l.AliveList, user.Id)
		l.aliveMu.Unlock()
	}
	for _, user := range modified {
		if value, ok := l.UserLimitInfo.Load(user.Uuid); ok {
			info := value.(*UserLimitInfo)
			info.SpeedLimit = user.SpeedLimit
			info.DeviceLimit = user.DeviceLimit
			l.UserLimitInfo.Store(user.Uuid, info)
			l.updateBucket(user.Uuid, l.effectiveSpeedLimit(user.Uuid, user.SpeedLimit))
		}
	}
	for _, user := range added {
		l.UserLimitInfo.Store(user.Uuid, &UserLimitInfo{
			UID:         user.Id,
			SpeedLimit:  user.SpeedLimit,
			DeviceLimit: user.DeviceLimit,
		})
		l.updateBucket(user.Uuid, l.effectiveSpeedLimit(user.Uuid, user.SpeedLimit))
	}
}

func (l *Limiter) refreshAllBuckets() {
	l.SpeedLimiter.Range(func(key, value any) bool {
		uuid, ok := key.(string)
		if !ok {
			return true
		}
		userLimit := 0
		if infoValue, exists := l.UserLimitInfo.Load(uuid); exists {
			userLimit = infoValue.(*UserLimitInfo).SpeedLimit
		}
		limit := l.effectiveSpeedLimit(uuid, userLimit)
		value.(*DynamicBucket).Update(int64(limit) * 1000000 / 8)
		return true
	})
}

func (l *Limiter) updateBucket(uuid string, speedLimit int) {
	limit := int64(speedLimit) * 1000000 / 8
	if value, ok := l.SpeedLimiter.Load(uuid); ok {
		value.(*DynamicBucket).Update(limit)
		return
	}
	if limit <= 0 {
		return
	}
	l.SpeedLimiter.Store(uuid, NewDynamicBucket(limit))
}

func (l *Limiter) CheckLimit(uuid, ip string) (*DynamicBucket, bool) {
	ip = strings.TrimPrefix(ip, "::ffff:")
	speedLimit, reject := l.Authorize(uuid, ip)
	if reject {
		return nil, true
	}
	rateBytes := int64(speedLimit) * 1000000 / 8
	if value, ok := l.SpeedLimiter.Load(uuid); ok {
		bucket := value.(*DynamicBucket)
		if rateBytes <= 0 {
			if bucket.Get() != nil {
				bucket.Update(0)
			}
		} else if existing := bucket.Get(); existing == nil || existing.Capacity() != rateBytes {
			bucket.Update(rateBytes)
		}
		return bucket, false
	}
	bucket := NewDynamicBucket(rateBytes)
	actual, loaded := l.SpeedLimiter.LoadOrStore(uuid, bucket)
	if loaded {
		existingBucket := actual.(*DynamicBucket)
		if rateBytes <= 0 {
			if existingBucket.Get() != nil {
				existingBucket.Update(0)
			}
		} else if existing := existingBucket.Get(); existing == nil || existing.Capacity() != rateBytes {
			existingBucket.Update(rateBytes)
		}
		return existingBucket, false
	}
	return bucket, false
}

func (l *Limiter) Authorize(uuid, ip string) (int, bool) {
	info, reject := l.admit(uuid, ip)
	if reject {
		return 0, true
	}
	return l.effectiveSpeedLimit(uuid, info.SpeedLimit), false
}

func (l *Limiter) UserID(uuid string) int {
	if infoValue, ok := l.UserLimitInfo.Load(uuid); ok {
		return infoValue.(*UserLimitInfo).UID
	}
	return 0
}

func (l *Limiter) ReleaseIP(uuid, ip string) {
	ip = strings.TrimPrefix(ip, "::ffff:")
	value, ok := l.UserOnlineIP.Load(uuid)
	if ok {
		ipMap := value.(*sync.Map)
		ipMap.Delete(ip)

		empty := true
		ipMap.Range(func(_, _ any) bool {
			empty = false
			return false
		})
		if empty {
			l.UserOnlineIP.Delete(uuid)
		}
	}

	if cachedUID, existed := l.OldUserOnline.Load(ip); existed {
		if infoValue, ok := l.UserLimitInfo.Load(uuid); ok {
			info := infoValue.(*UserLimitInfo)
			if cachedUID.(int) == info.UID {
				l.OldUserOnline.Delete(ip)
			}
		}
	}
}

func (l *Limiter) GetOnlineDevice() []panel.OnlineUser {
	var users []panel.OnlineUser
	l.OldUserOnline = new(sync.Map)
	l.UserOnlineIP.Range(func(key, value any) bool {
		ipMap := value.(*sync.Map)
		ipMap.Range(func(ip, uid any) bool {
			l.OldUserOnline.Store(ip.(string), uid.(int))
			users = append(users, panel.OnlineUser{UID: uid.(int), IP: ip.(string)})
			return true
		})
		l.UserOnlineIP.Delete(key)
		return true
	})
	return users
}

func DetermineSpeedLimit(limit1, limit2 int) int {
	if limit1 < 0 {
		limit1 = 0
	}
	if limit2 < 0 {
		limit2 = 0
	}
	if limit1 == 0 {
		return limit2
	}
	if limit2 == 0 {
		return limit1
	}
	if limit1 < limit2 {
		return limit1
	}
	return limit2
}

func (l *Limiter) admit(uuid, ip string) (*UserLimitInfo, bool) {
	ip = strings.TrimPrefix(ip, "::ffff:")
	infoValue, ok := l.UserLimitInfo.Load(uuid)
	if !ok {
		return nil, true
	}
	info := infoValue.(*UserLimitInfo)
	deviceLimit := info.DeviceLimit
	aliveIP := l.aliveCount(info.UID)

	ipMap := new(sync.Map)
	ipMap.Store(ip, info.UID)
	if value, loaded := l.UserOnlineIP.LoadOrStore(uuid, ipMap); loaded {
		oldMap := value.(*sync.Map)
		if _, seen := oldMap.LoadOrStore(ip, info.UID); !seen {
			if cachedUID, existed := l.OldUserOnline.Load(ip); existed {
				if cachedUID.(int) == info.UID {
					l.OldUserOnline.Delete(ip)
				}
			} else if deviceLimit > 0 && deviceLimit <= aliveIP {
				oldMap.Delete(ip)
				return nil, true
			}
		}
	} else if cachedUID, existed := l.OldUserOnline.Load(ip); existed {
		if cachedUID.(int) == info.UID {
			l.OldUserOnline.Delete(ip)
		}
	} else if deviceLimit > 0 && deviceLimit <= aliveIP {
		l.UserOnlineIP.Delete(uuid)
		return nil, true
	}

	return info, false
}

func (l *Limiter) aliveCount(uid int) int {
	l.aliveMu.RLock()
	defer l.aliveMu.RUnlock()
	return l.AliveList[uid]
}

func cloneAliveList(in map[int]int) map[int]int {
	out := make(map[int]int, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}
