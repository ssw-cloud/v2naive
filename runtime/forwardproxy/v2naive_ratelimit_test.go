package forwardproxy

import "testing"

func TestDynamicRateLimiterTransitionsBetweenUnlimitedAndLimited(t *testing.T) {
	user := "test-dynamic-user"
	t.Cleanup(func() {
		v2naiveUserLimiters.Delete(user)
	})

	limiter := getUserRateLimiter(user, 0)
	if limiter == nil {
		t.Fatal("expected non-nil limiter handle even when initially unlimited")
	}
	if err := limiter.WaitN(4096); err != nil {
		t.Fatalf("expected WaitN to succeed while unlimited, got %v", err)
	}

	limiter.SetSpeedLimit(2)
	limiter.mu.RLock()
	gotRate := limiter.bytesPerSec
	hasInner := limiter.limiter != nil
	limiter.mu.RUnlock()
	if !hasInner || gotRate != 2*1000000/8 {
		t.Fatalf("expected active 2 Mbps limiter, hasInner=%v bytesPerSec=%d", hasInner, gotRate)
	}

	same := getUserRateLimiter(user, 2)
	if same != limiter {
		t.Fatal("expected getUserRateLimiter to return the same shared handle")
	}

	limiter.SetSpeedLimit(0)
	limiter.mu.RLock()
	gotRate = limiter.bytesPerSec
	hasInner = limiter.limiter != nil
	limiter.mu.RUnlock()
	if hasInner || gotRate != 0 {
		t.Fatalf("expected limiter cleared back to unlimited, hasInner=%v bytesPerSec=%d", hasInner, gotRate)
	}
}
