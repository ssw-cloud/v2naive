package proxy

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/ssw-cloud/v2naive/internal/limiter"
	panel "github.com/ssw-cloud/v2naive/internal/panel"
)

func TestTrafficSnapshotRequiresConfirm(t *testing.T) {
	server := New(&panel.NodeInfo{Id: 1}, []panel.UserInfo{
		{Id: 7, Uuid: "user-1"},
	}, nil, 0)

	counter := server.getCounter("user-1")
	counter.addUpload(100)
	counter.addDownload(200)

	traffic := server.GetUserTrafficSlice(0)
	if len(traffic) != 1 {
		t.Fatalf("expected one traffic report, got %+v", traffic)
	}
	if traffic[0].UID != 7 || traffic[0].UUID != "user-1" || traffic[0].Upload != 100 || traffic[0].Download != 200 {
		t.Fatalf("unexpected traffic snapshot: %+v", traffic[0])
	}
	if next := server.GetUserTrafficSlice(0); len(next) != 1 {
		t.Fatalf("expected traffic to stay pending before confirm, got %+v", next)
	}

	server.ConfirmUserTraffic(traffic)
	if next := server.GetUserTrafficSlice(0); len(next) != 0 {
		t.Fatalf("expected traffic to clear after confirm, got %+v", next)
	}
}

func TestPendingTrafficSurvivesUserDeleteUntilConfirm(t *testing.T) {
	server := New(&panel.NodeInfo{Id: 1}, []panel.UserInfo{
		{Id: 7, Uuid: "user-1"},
	}, nil, 0)

	counter := server.getCounter("user-1")
	counter.addUpload(100)
	counter.addDownload(200)
	server.UpdateUsers(nil, []panel.UserInfo{{Id: 7, Uuid: "user-1"}}, nil, nil)

	traffic := server.GetUserTrafficSlice(0)
	if len(traffic) != 1 || traffic[0].UID != 7 || traffic[0].Upload != 100 || traffic[0].Download != 200 {
		t.Fatalf("pending traffic was not preserved after delete: %+v", traffic)
	}

	server.ConfirmUserTraffic(traffic)
	if next := server.GetUserTrafficSlice(0); len(next) != 0 {
		t.Fatalf("expected deleted user's traffic to clear after confirm, got %+v", next)
	}
}

func TestNodeSpeedLimitCapsUserSpeedLimit(t *testing.T) {
	server := New(&panel.NodeInfo{Id: 1}, []panel.UserInfo{
		{Id: 1, Uuid: "unlimited", SpeedLimit: 0},
		{Id: 2, Uuid: "lower", SpeedLimit: 25},
		{Id: 3, Uuid: "higher", SpeedLimit: 150},
	}, nil, 60)

	cases := []struct {
		uuid string
		want int
	}{
		{uuid: "unlimited", want: 60},
		{uuid: "lower", want: 25},
		{uuid: "higher", want: 60},
	}
	for _, tc := range cases {
		got, reject := server.limiter.Authorize(tc.uuid, "1.2.3.4")
		if reject {
			t.Fatalf("%s: expected user to be allowed", tc.uuid)
		}
		if got != tc.want {
			t.Fatalf("%s: expected speed limit %d, got %d", tc.uuid, tc.want, got)
		}
	}
}

func TestDailyAutoSpeedLimitUpdatesLiveBucket(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	currentTime := time.Date(2026, 12, 14, 23, 58, 0, 0, loc)

	server := NewWithOptions(&panel.NodeInfo{Id: 1}, []panel.UserInfo{
		{Id: 7, Uuid: "user-7", SpeedLimit: 0},
	}, nil, limiter.Options{
		DailyLimit: limiter.DailyLimitConfig{
			ThresholdBytes: 1000,
			SpeedLimit:     2,
			Location:       loc,
			StatePath:      filepath.Join(t.TempDir(), "daily-traffic.json"),
			Now:            func() time.Time { return currentTime },
		},
	})
	defer server.Close()

	bucket, reject := server.limiter.CheckLimit("user-7", "1.2.3.4")
	if reject || bucket == nil {
		t.Fatal("expected user-7 to be allowed with dynamic bucket handle")
	}
	if bucket.Get() != nil {
		t.Fatal("expected unlimited user to start with nil inner bucket")
	}

	record := server.dailyTrafficRecorder(panel.UserInfo{Id: 7, Uuid: "user-7"})
	record(1200)
	if bucket.Get() == nil || bucket.Get().Capacity() != int64(2)*1000000/8 {
		t.Fatalf("expected live bucket to switch to 2 Mbps, got %v", bucket.Get())
	}

	currentTime = time.Date(2026, 12, 15, 0, 0, 0, 0, loc)
	server.limiter.ResetIfNewDay()
	if bucket.Get() != nil {
		t.Fatal("expected live bucket to return to unlimited after midnight reset")
	}
}
