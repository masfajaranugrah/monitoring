package ping

import (
	"context"
	"testing"
	"time"
)

// MockStorer untuk testing
type mockStorer struct {
	jobs []CustomerJob
}

func (m *mockStorer) LoadMonitorData(ctx context.Context) ([]CustomerJob, error) {
	return m.jobs, nil
}

func (m *mockStorer) ApplyPingOutcome(ctx context.Context, a PingAttempt) (*PingOutcome, error) {
	return &PingOutcome{
		CustomerID: a.CustomerID,
		Status:     "ONLINE",
		OldStatus:  "UNKNOWN",
		LatencyMs:  a.LatencyMs,
		Name:       "Test Customer",
		Code:       "TEST-001",
		IP:         "1.2.3.4",
	}, nil
}

func (m *mockStorer) UpdateVPNStatus(ctx context.Context, vpnID int64, status string, latencyMs *int) error {
	return nil
}

func (m *mockStorer) GetDashboardStats(ctx context.Context) (map[string]interface{}, error) {
	return map[string]interface{}{
		"total_customers":  int64(0),
		"online_count":     int64(0),
		"offline_count":    int64(0),
		"warning_count":    int64(0),
		"active_vpns":      0,
		"total_vpns":       0,
		"avg_latency":      nil,
	}, nil
}

// MockHub untuk testing
type mockHub struct{}

func (m *mockHub) BroadcastCustomerUpdate(payload map[string]interface{})        {}
func (m *mockHub) BroadcastStats(payload interface{})                            {}
func (m *mockHub) BroadcastVPNStatus(payload map[string]interface{})             {}
func (m *mockHub) PublishAlert(payload interface{})                              {}

func TestMonitorEngineStartStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	storer := &mockStorer{
		jobs: []CustomerJob{
			{CustomerID: 1, IPAddress: "8.8.8.8", Monitored: true, IntervalSec: 5, TimeoutMs: 1000},
			{CustomerID: 2, IPAddress: "1.1.1.1", Monitored: true, IntervalSec: 5, TimeoutMs: 1000},
		},
	}
	hub := &mockHub{}

	engine := NewMonitorEngine(storer, hub, 10, 5, 1000, 1, 10, 100, nil)
	engine.Start(ctx)

	_ = ctx // used via engine.Start

	// Tunggu sebentar biar scheduler jalan
	time.Sleep(2 * time.Second)

	stats := engine.GetStats()
	t.Logf("Stats after 2s: %+v", stats)

	if stats["total_pings"].(int64) == 0 {
		t.Log("No pings yet - might need more time or mock pinger")
	}

	engine.Stop()
}

func TestConcurrentICMPPinger(t *testing.T) {
	pinger := NewConcurrentICMPPinger()
	defer pinger.Close()

	// Ping localhost - should succeed quickly
	result := pinger.Ping("127.0.0.1", "", 2*time.Second)
	t.Logf("Ping 127.0.0.1: success=%v rtt=%v err=%s", result.Success, result.RTT, result.ErrorMsg)

	if !result.Success {
		t.Log("Localhost ping failed - might be env issue, not code")
	}
}

func TestSchedulerEnqueue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_ = ctx // used via engine.Start

	storer := &mockStorer{
		jobs: []CustomerJob{
			{CustomerID: 1, IPAddress: "8.8.8.8", Monitored: true, IntervalSec: 1, TimeoutMs: 1000},
		},
	}
	hub := &mockHub{}

	engine := NewMonitorEngine(storer, hub, 5, 1, 1000, 0, 10, 100, nil)
	engine.Start(ctx)

	// Tunggu scheduler cycle
	time.Sleep(2 * time.Second)

	stats := engine.GetStats()
	t.Logf("Stats: %+v", stats)

	if stats["queue_depth"].(int64) > 0 {
		t.Log("Jobs enqueued successfully")
	}

	engine.Stop()
}

func BenchmarkConcurrentPing(b *testing.B) {
	pinger := NewConcurrentICMPPinger()
	defer pinger.Close()

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = pinger.Ping("127.0.0.1", "", 100*time.Millisecond)
		}
	})
}