package limiter

import (
	"path/filepath"
	"testing"
	"time"

	panel "github.com/ssw-cloud/v2naive/internal/panel"
)

func TestDetermineSpeedLimit(t *testing.T) {
	cases := []struct {
		name   string
		limit1 int
		limit2 int
		want   int
	}{
		{name: "both unlimited", limit1: 0, limit2: 0, want: 0},
		{name: "only node limit", limit1: 100, limit2: 0, want: 100},
		{name: "only user limit", limit1: 0, limit2: 50, want: 50},
		{name: "user lower than node", limit1: 100, limit2: 50, want: 50},
		{name: "user higher than node", limit1: 100, limit2: 200, want: 100},
		{name: "equal limits", limit1: 80, limit2: 80, want: 80},
		{name: "negative ignored", limit1: -10, limit2: 40, want: 40},
	}

	for _, tc := range cases {
		if got := DetermineSpeedLimit(tc.limit1, tc.limit2); got != tc.want {
			t.Fatalf("%s: DetermineSpeedLimit(%d, %d) = %d, want %d", tc.name, tc.limit1, tc.limit2, got, tc.want)
		}
	}
}

func TestLimiterAppliesNodeSpeedLimitCap(t *testing.T) {
	l := New([]panel.UserInfo{
		{Id: 1, Uuid: "unlimited-user", SpeedLimit: 0},
		{Id: 2, Uuid: "lower-user", SpeedLimit: 20},
		{Id: 3, Uuid: "higher-user", SpeedLimit: 200},
	}, nil, 100)

	cases := []struct {
		uuid string
		want int
	}{
		{uuid: "unlimited-user", want: 100},
		{uuid: "lower-user", want: 20},
		{uuid: "higher-user", want: 100},
	}
	for _, tc := range cases {
		got, reject := l.Authorize(tc.uuid, "1.2.3.4")
		if reject {
			t.Fatalf("expected user %s to be allowed", tc.uuid)
		}
		if got != tc.want {
			t.Fatalf("user %s: expected speed limit %d, got %d", tc.uuid, tc.want, got)
		}
	}

	l.UpdateUsers(nil, nil, []panel.UserInfo{
		{Id: 2, Uuid: "lower-user", SpeedLimit: 150},
	})
	got, reject := l.Authorize("lower-user", "1.2.3.4")
	if reject {
		t.Fatal("expected modified user to be allowed")
	}
	if got != 100 {
		t.Fatalf("expected modified user to be capped at 100, got %d", got)
	}
}

func TestCheckLimitCreatesBucketForNodeSpeedLimit(t *testing.T) {
	l := New([]panel.UserInfo{
		{Id: 1, Uuid: "user-1", SpeedLimit: 0},
	}, nil, 50)

	bucket, reject := l.CheckLimit("user-1", "1.2.3.4")
	if reject {
		t.Fatal("expected user-1 to be allowed")
	}
	if bucket == nil || bucket.Get() == nil {
		t.Fatal("expected non-nil rate limit bucket when node speed limit is configured")
	}
	wantCapacity := int64(50) * 1000000 / 8
	if bucket.Get().Capacity() != wantCapacity {
		t.Fatalf("expected bucket capacity %d, got %d", wantCapacity, bucket.Get().Capacity())
	}
}

func TestDailyAutoSpeedLimitTriggersPersistsAndResetsAtMidnight(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	currentTime := time.Date(2026, 12, 14, 23, 50, 0, 0, loc)
	nowFn := func() time.Time { return currentTime }
	statePath := filepath.Join(t.TempDir(), "daily-traffic.json")

	const threshold = int64(25) * 1024 * 1024 * 1024
	users := []panel.UserInfo{
		{Id: 1, Uuid: "user-a", SpeedLimit: 0},
		{Id: 2, Uuid: "user-b", SpeedLimit: 1},
		{Id: 3, Uuid: "user-c", SpeedLimit: 50},
	}

	l := NewWithOptions(users, nil, Options{
		NodeSpeedLimit: 100,
		DailyLimit: DailyLimitConfig{
			ThresholdBytes: threshold,
			SpeedLimit:     2,
			Location:       loc,
			StatePath:      statePath,
			Now:            nowFn,
		},
	})

	bucketA, reject := l.CheckLimit("user-a", "1.1.1.1")
	if reject || bucketA == nil || bucketA.Get() == nil {
		t.Fatal("expected user-a to be allowed with node speed limit bucket")
	}
	if bucketA.Get().Capacity() != int64(100)*1000000/8 {
		t.Fatalf("expected initial user-a bucket capacity for 100 Mbps, got %d", bucketA.Get().Capacity())
	}

	// Exactly equal to threshold does not trigger yet.
	res := l.RecordTraffic("user-a", 1, threshold)
	if res.Triggered {
		t.Fatal("expected exact threshold traffic not to trigger auto speed limit")
	}
	if limit, _ := l.Authorize("user-a", "1.1.1.1"); limit != 100 {
		t.Fatalf("expected user-a limit 100 before exceeding threshold, got %d", limit)
	}

	// Crossing threshold triggers 2 Mbps limit and updates live bucket immediately.
	res = l.RecordTraffic("user-a", 1, 1)
	if !res.Triggered || res.EffectiveLimit != 2 {
		t.Fatalf("expected auto speed limit trigger with effective=2, got %+v", res)
	}
	if limit, _ := l.Authorize("user-a", "1.1.1.1"); limit != 2 {
		t.Fatalf("expected user-a limit 2 after exceeding threshold, got %d", limit)
	}
	if bucketA.Get().Capacity() != int64(2)*1000000/8 {
		t.Fatalf("expected live bucketA to update to 2 Mbps, got %d", bucketA.Get().Capacity())
	}

	// User with lower speed limit (1 Mbps) stays at 1 Mbps after exceeding threshold.
	resB := l.RecordTraffic("user-b", 2, threshold+1024)
	if !resB.Triggered || resB.EffectiveLimit != 1 {
		t.Fatalf("expected user-b effective limit to stay 1, got %+v", resB)
	}
	if limit, _ := l.Authorize("user-b", "2.2.2.2"); limit != 1 {
		t.Fatalf("expected user-b limit 1, got %d", limit)
	}

	// User below threshold is unaffected.
	l.RecordTraffic("user-c", 3, int64(10)*1024*1024*1024)
	if limit, _ := l.Authorize("user-c", "3.3.3.3"); limit != 50 {
		t.Fatalf("expected user-c limit 50, got %d", limit)
	}

	// Panel user update does not clear active daily throttle.
	l.UpdateUsers(nil, nil, []panel.UserInfo{{Id: 1, Uuid: "user-a", SpeedLimit: 80}})
	if limit, _ := l.Authorize("user-a", "1.1.1.1"); limit != 2 {
		t.Fatalf("expected user-a to remain throttled at 2 after UpdateUsers, got %d", limit)
	}

	// Persisting and reloading on the same day preserves traffic and throttle list.
	l.Close()
	currentTime = time.Date(2026, 12, 14, 23, 55, 0, 0, loc)
	reloaded := NewWithOptions([]panel.UserInfo{
		{Id: 1, Uuid: "user-a", SpeedLimit: 80},
		{Id: 2, Uuid: "user-b", SpeedLimit: 1},
		{Id: 3, Uuid: "user-c", SpeedLimit: 50},
	}, nil, Options{
		NodeSpeedLimit: 100,
		DailyLimit: DailyLimitConfig{
			ThresholdBytes: threshold,
			SpeedLimit:     2,
			Location:       loc,
			StatePath:      statePath,
			Now:            nowFn,
		},
	})
	if limit, _ := reloaded.Authorize("user-a", "1.1.1.1"); limit != 2 {
		t.Fatalf("expected reloaded user-a to stay throttled at 2 on same day, got %d", limit)
	}
	if got := reloaded.DailyTrafficBytes("user-c"); got != int64(10)*1024*1024*1024 {
		t.Fatalf("expected reloaded user-c traffic 10GB, got %d", got)
	}
	reloadedBucketA, _ := reloaded.CheckLimit("user-a", "1.1.1.1")
	if reloadedBucketA.Get().Capacity() != int64(2)*1000000/8 {
		t.Fatalf("expected reloaded user-a bucket at 2 Mbps, got %d", reloadedBucketA.Get().Capacity())
	}

	// At 00:00 next day, all daily traffic stats and throttled users reset.
	currentTime = time.Date(2026, 12, 15, 0, 0, 0, 0, loc)
	if !reloaded.ResetIfNewDay() {
		t.Fatal("expected ResetIfNewDay to trigger at midnight")
	}
	if limit, _ := reloaded.Authorize("user-a", "1.1.1.1"); limit != 80 {
		t.Fatalf("expected user-a restored to 80 Mbps after midnight, got %d", limit)
	}
	if reloadedBucketA.Get().Capacity() != int64(80)*1000000/8 {
		t.Fatalf("expected live reloadedBucketA restored to 80 Mbps, got %d", reloadedBucketA.Get().Capacity())
	}
	if got := reloaded.DailyTrafficBytes("user-a"); got != 0 {
		t.Fatalf("expected user-a daily traffic cleared to 0, got %d", got)
	}
	if got := reloaded.DailyTrafficBytes("user-c"); got != 0 {
		t.Fatalf("expected user-c daily traffic cleared to 0, got %d", got)
	}
	reloaded.Close()

	// Stale state from previous day is ignored on startup next day.
	currentTime = time.Date(2026, 12, 16, 0, 1, 0, 0, loc)
	fresh := NewWithOptions(users, nil, Options{
		NodeSpeedLimit: 100,
		DailyLimit: DailyLimitConfig{
			ThresholdBytes: threshold,
			SpeedLimit:     2,
			Location:       loc,
			StatePath:      statePath,
			Now:            nowFn,
		},
	})
	if limit, _ := fresh.Authorize("user-a", "1.1.1.1"); limit != 100 {
		t.Fatalf("expected fresh next-day limiter to ignore stale state, got %d", limit)
	}
	fresh.Close()
}

func TestUpdateSpeedLimitsHotReloadAndReevaluatesDailyThrottle(t *testing.T) {
	loc := BeijingLocation()
	currentTime := time.Date(2026, 12, 14, 10, 0, 0, 0, loc)
	statePath := filepath.Join(t.TempDir(), "daily-traffic.json")

	l := NewWithOptions([]panel.UserInfo{
		{Id: 1, Uuid: "user-1", SpeedLimit: 0},
	}, nil, Options{
		NodeSpeedLimit: 0,
		DailyLimit: DailyLimitConfig{
			Location:  loc,
			StatePath: statePath,
			Now:       func() time.Time { return currentTime },
		},
	})
	defer l.Close()

	bucket, reject := l.CheckLimit("user-1", "1.1.1.1")
	if reject || bucket.Get() != nil {
		t.Fatalf("expected initially unlimited user, reject=%v bucket=%v", reject, bucket.Get())
	}

	// Enable node speed limit (80 Mbps) and auto speed limit (1000 B -> 2 Mbps) at runtime.
	l.UpdateSpeedLimits(80, DailyLimitConfig{
		ThresholdBytes: 1000,
		SpeedLimit:     2,
		Location:       loc,
		StatePath:      statePath,
		Now:            func() time.Time { return currentTime },
	})
	if limit, _ := l.Authorize("user-1", "1.1.1.1"); limit != 80 {
		t.Fatalf("expected hot-updated node speed limit 80, got %d", limit)
	}
	if bucket.Get() == nil || bucket.Get().Capacity() != int64(80)*1000000/8 {
		t.Fatalf("expected live bucket updated to 80 Mbps, got %v", bucket.Get())
	}

	// Exceed 1000 B threshold -> throttled to 2 Mbps.
	l.RecordTraffic("user-1", 1, 1500)
	if limit, _ := l.Authorize("user-1", "1.1.1.1"); limit != 2 {
		t.Fatalf("expected auto-throttled speed limit 2, got %d", limit)
	}

	// Raise threshold to 2000 B -> immediately unthrottled back to 80 Mbps.
	l.UpdateSpeedLimits(80, DailyLimitConfig{
		ThresholdBytes: 2000,
		SpeedLimit:     2,
		Location:       loc,
		StatePath:      statePath,
		Now:            func() time.Time { return currentTime },
	})
	if limit, _ := l.Authorize("user-1", "1.1.1.1"); limit != 80 {
		t.Fatalf("expected user-1 unthrottled to 80 after raising threshold, got %d", limit)
	}

	// Lower threshold back to 1000 B with 5 Mbps target -> immediately throttled to 5 Mbps.
	l.UpdateSpeedLimits(80, DailyLimitConfig{
		ThresholdBytes: 1000,
		SpeedLimit:     5,
		Location:       loc,
		StatePath:      statePath,
		Now:            func() time.Time { return currentTime },
	})
	if limit, _ := l.Authorize("user-1", "1.1.1.1"); limit != 5 {
		t.Fatalf("expected user-1 re-throttled to 5 after lowering threshold, got %d", limit)
	}

	// Disable auto speed limit and node limit -> restored to unlimited.
	l.UpdateSpeedLimits(0, DailyLimitConfig{
		Location:  loc,
		StatePath: statePath,
		Now:       func() time.Time { return currentTime },
	})
	if limit, _ := l.Authorize("user-1", "1.1.1.1"); limit != 0 {
		t.Fatalf("expected unlimited after disabling limits, got %d", limit)
	}
	if bucket.Get() != nil {
		t.Fatal("expected live bucket cleared to nil after disabling limits")
	}
}
