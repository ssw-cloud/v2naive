package limiter

import (
	"testing"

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
	if bucket == nil {
		t.Fatal("expected non-nil rate limit bucket when node speed limit is configured")
	}
	wantCapacity := int64(50) * 1000000 / 8
	if bucket.Capacity() != wantCapacity {
		t.Fatalf("expected bucket capacity %d, got %d", wantCapacity, bucket.Capacity())
	}
}
