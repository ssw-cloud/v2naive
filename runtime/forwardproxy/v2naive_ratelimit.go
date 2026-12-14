package forwardproxy

import (
	"context"
	"sync"

	"golang.org/x/time/rate"
)

var v2naiveUserLimiters sync.Map

type dynamicRateLimiter struct {
	mu          sync.RWMutex
	limiter     *rate.Limiter
	bytesPerSec int
}

func getUserRateLimiter(user string, speedLimit int) *dynamicRateLimiter {
	if user == "" {
		return nil
	}
	value, _ := v2naiveUserLimiters.LoadOrStore(user, &dynamicRateLimiter{})
	limiter := value.(*dynamicRateLimiter)
	limiter.SetSpeedLimit(speedLimit)
	return limiter
}

func (d *dynamicRateLimiter) SetSpeedLimit(speedLimit int) {
	if d == nil {
		return
	}
	bytesPerSec := 0
	if speedLimit > 0 {
		bytesPerSec = speedLimit * 1000000 / 8
	}
	d.mu.Lock()
	if bytesPerSec <= 0 {
		d.limiter = nil
		d.bytesPerSec = 0
	} else if d.limiter == nil || d.bytesPerSec != bytesPerSec {
		d.limiter = rate.NewLimiter(rate.Limit(bytesPerSec), bytesPerSec)
		d.bytesPerSec = bytesPerSec
	}
	d.mu.Unlock()
}

func (d *dynamicRateLimiter) WaitN(n int) error {
	if d == nil || n <= 0 {
		return nil
	}
	d.mu.RLock()
	limiter := d.limiter
	burst := d.bytesPerSec
	d.mu.RUnlock()
	if limiter == nil || burst <= 0 {
		return nil
	}

	remaining := n
	for remaining > 0 {
		chunk := remaining
		if chunk > burst {
			chunk = burst
		}
		if err := limiter.WaitN(context.Background(), chunk); err != nil {
			return err
		}
		remaining -= chunk
	}
	return nil
}
