package ping

import (
	"bytes"
	"container/heap"
	"context"
	"log"
	"math/rand"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// MonitorEngine adalah layanan monitoring background dengan arsitektur
// producer-consumer: Scheduler (min-heap) → Job Channel → Worker Pool →
// Result Queue → Batch Writer. Mendukung 10.000+ pelanggan dengan interval
// 10 menit dan CPU/ram rendah.
type MonitorEngine struct {
	DB          Storer
	Hub         EventPublisher
	ensureRoute func(ip, iface string)

	// Konfigurasi
	concurrency   int           // jumlah worker ping concurrent
	intervalSec   int           // override interval global (detik), 0 = per-customer
	timeoutMs     int           // override timeout global (ms), 0 = per-customer
	jitterSec     int           // jitter antar siklus scheduler (detik), 0 = auto
	batchSize     int           // batch size DB write
	batchInterval time.Duration // flush interval batch writer

	// Scheduler state (min-heap + channel-driven)
	jobHeap  jobHeap            // min-heap ordered by nextRun time
	jobMap   map[int64]*CustomerJob // O(1) lookup by customer id
	jobChan  chan *CustomerJob  // channel untuk job yang sudah due
	resultCh chan *PingResult   // channel hasil ping untuk batch writer
	mu       sync.RWMutex

	// State
	cancel    context.CancelFunc
	running   bool
	wg        sync.WaitGroup
	stats     EngineStats
	pinger    *ConcurrentICMPPinger
	stopCh    chan struct{}
}

// EngineStats untuk monitoring performa engine.
type EngineStats struct {
	TotalPings     atomic.Int64
	SuccessfulPings atomic.Int64
	FailedPings    atomic.Int64
	QueueDepth     atomic.Int64
	WorkerBusy     atomic.Int64
	LastCycleTime  atomic.Int64 // nanoseconds
	DBWriteCount   atomic.Int64
	DBWriteErrors  atomic.Int64
}

// ConcurrentICMPPinger menggunakan SINGLE raw socket ICMP untuk semua goroutine.
// Thread-safe: WriteTo/ReadFrom dipakai concurrent, kernel handle demultiplexing via ID/Seq.
type ConcurrentICMPPinger struct {
	conn   *icmp.PacketConn
	ipConn *ipv4.PacketConn
	id     int32 // atomic counter untuk Echo ID
	seq    int32 // atomic counter untuk Sequence
	mu     sync.Mutex
	open   bool
}

// NewConcurrentICMPPinger membuat pinger concurrent. Jika raw socket tidak tersedia,
// fallback ke system ping (exec.Command) yang dipanggil per-worker.
func NewConcurrentICMPPinger() *ConcurrentICMPPinger {
	p := &ConcurrentICMPPinger{}
	if err := p.openSocket(); err != nil {
		log.Printf("[ping] privileged ICMP socket unavailable, using system ping fallback: %v", err)
	}
	return p
}

func (p *ConcurrentICMPPinger) openSocket() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	conn, err := icmp.ListenPacket("ip4:icmp", "0.0.0.0")
	if err != nil {
		return err
	}
	p.conn = conn
	p.ipConn = conn.IPv4PacketConn()
	p.open = true
	return nil
}

// Ping mengirim satu ICMP echo request dan menunggu reply.
// Thread-safe: bisa dipanggil concurrent dari banyak goroutine.
func (p *ConcurrentICMPPinger) Ping(address string, source string, timeout time.Duration) Result {
	// Fast path: privileged raw socket
	if p.open {
		if res, ok := p.pingPrivileged(address, source, timeout); ok {
			return res
		}
		// Fallback ke system ping jika error socket
	}
	return p.pingSystem(address, timeout)
}

func (p *ConcurrentICMPPinger) pingPrivileged(dst, source string, timeout time.Duration) (Result, bool) {
	p.mu.Lock()
	conn := p.conn
	ipConn := p.ipConn
	p.mu.Unlock()

	if conn == nil {
		return Result{}, false
	}

	deadline := time.Now().Add(timeout)
	if err := conn.SetDeadline(deadline); err != nil {
		return Result{}, false
	}

	ipAddr, err := net.ResolveIPAddr("ip4", dst)
	if err != nil {
		return Result{false, 0, "cannot resolve"}, true
	}

	// Source IP routing hint (best effort)
	if source != "" && ipConn != nil {
		_ = ipConn.SetTOS(0x28) // low delay
		_ = source
	}

	// Atomic ID/Seq unik per call
	id := int(atomic.AddInt32(&p.id, 1) & 0xFFFF)
	seq := int(atomic.AddInt32(&p.seq, 1) & 0xFFFF)

	msg := icmp.Message{
		Type: ipv4.ICMPTypeEcho,
		Code: 0,
		Body: &icmp.Echo{
			ID:   id,
			Seq:  seq,
			Data: pingPayload[:],
		},
	}
	wb, err := msg.Marshal(nil)
	if err != nil {
		return Result{}, false
	}

	start := time.Now()
	if _, err := conn.WriteTo(wb, ipAddr); err != nil {
		return Result{false, 0, err.Error()}, true
	}

	rb := make([]byte, 1500)
	for {
		n, peer, err := conn.ReadFrom(rb)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				return Result{false, timeout, "timeout"}, true
			}
			return Result{false, 0, err.Error()}, true
		}
		if peer.String() != ipAddr.String() {
			continue // bukan reply untuk kita
		}
		rm, err := icmp.ParseMessage(1, rb[:n])
		if err != nil {
			return Result{false, 0, "invalid reply"}, true
		}
		switch rm.Type {
		case ipv4.ICMPTypeEchoReply:
			echo, ok := rm.Body.(*icmp.Echo)
			if !ok || echo.ID != id || echo.Seq != seq {
				continue // bukan reply kita
			}
			return Result{true, time.Since(start), ""}, true
		case ipv4.ICMPTypeDestinationUnreachable:
			return Result{false, 0, "destination unreachable"}, true
		}
		if time.Now().After(deadline) {
			return Result{false, timeout, "timeout"}, true
		}
	}
}

// pingPayload data tetap untuk ICMP echo.
var pingPayload = bytes.Repeat([]byte("monitoring"), 4)

func (p *ConcurrentICMPPinger) pingSystem(address string, timeout time.Duration) Result {
	timeoutSec := strconv.Itoa(int(timeout.Seconds()) + 1)
	cmd := exec.Command("ping", "-c", "1", "-W", timeoutSec, address)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	start := time.Now()
	if err := cmd.Run(); err != nil {
		return Result{false, time.Since(start), "timeout or unreachable"}
	}

	output := out.String()
	lines := strings.Split(output, "\n")
	for _, line := range lines {
		if idx := strings.Index(line, "time="); idx >= 0 {
			rest := line[idx+len("time="):]
			var msStr string
			for _, ch := range rest {
				if (ch >= '0' && ch <= '9') || ch == '.' {
					msStr += string(ch)
				} else {
					break
				}
			}
			if ms, err := strconv.ParseFloat(msStr, 64); err == nil {
				return Result{true, time.Duration(ms * float64(time.Millisecond)), ""}
			}
		}
	}
	return Result{true, time.Since(start), ""}
}

// Close menutup socket ICMP.
func (p *ConcurrentICMPPinger) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn != nil {
		p.conn.Close()
		p.conn = nil
		p.ipConn = nil
		p.open = false
	}
}

// ============================================================
// Min-heap untuk scheduling job berdasarkan nextRun
// ============================================================

// jobHeap implements heap.Interface dan menyimpan *CustomerJob terurut
// berdasarkan nextRun (yang paling awal di root).
type jobHeap []*CustomerJob

func (h jobHeap) Len() int           { return len(h) }
func (h jobHeap) Less(i, j int) bool { return h[i].nextRun.Before(h[j].nextRun) }
func (h jobHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *jobHeap) Push(x interface{}) {
	n := len(*h)
	job := x.(*CustomerJob)
	job.index = n
	*h = append(*h, job)
}

func (h *jobHeap) Pop() interface{} {
	old := *h
	n := len(old)
	job := old[n-1]
	old[n-1] = nil
	job.index = -1
	*h = old[:n-1]
	return job
}

// ============================================================
// MonitorEngine Public API
// ============================================================

func NewMonitorEngine(db Storer, hub EventPublisher, workerCount, intervalSec, timeoutMs, jitterSec, batchSize, batchIntervalMs int, ensureRoute func(ip, iface string)) *MonitorEngine {
	if workerCount <= 0 {
		workerCount = 100 // default concurrency untuk 10k+ customers
	}
	if intervalSec < 0 {
		intervalSec = 0
	}
	if timeoutMs < 0 {
		timeoutMs = 0
	}
	if jitterSec < 0 {
		jitterSec = 0
	}
	if batchSize <= 0 {
		batchSize = 100
	}
	if batchIntervalMs <= 0 {
		batchIntervalMs = 500
	}

	return &MonitorEngine{
		DB:            db,
		Hub:           hub,
		ensureRoute:   ensureRoute,
		concurrency:   workerCount,
		intervalSec:   intervalSec,
		timeoutMs:     timeoutMs,
		jitterSec:     jitterSec,
		batchSize:     batchSize,
		batchInterval: time.Duration(batchIntervalMs) * time.Millisecond,
		jobHeap:       make(jobHeap, 0),
		jobMap:        make(map[int64]*CustomerJob),
		jobChan:       make(chan *CustomerJob, workerCount*2),
		resultCh:      make(chan *PingResult, workerCount*2),
		stopCh:        make(chan struct{}),
		pinger:        NewConcurrentICMPPinger(),
	}
}

func (m *MonitorEngine) Start(ctx context.Context) {
	ctx, m.cancel = context.WithCancel(ctx)
	m.running = true

	// Load initial jobs
	if jobs, err := m.DB.LoadMonitorData(ctx); err == nil {
		m.replaceJobs(jobs)
		log.Printf("[monitor] loaded %d customers", len(jobs))
	} else {
		log.Printf("[monitor] load monitor data failed: %v", err)
	}

	// Start components
	m.wg.Add(1)
	go m.schedulerLoop(ctx)

	for i := 0; i < m.concurrency; i++ {
		m.wg.Add(1)
		go m.workerLoop(ctx, i)
	}

	m.wg.Add(1)
	go m.batchWriterLoop(ctx)

	// Stats reporter
	m.wg.Add(1)
	go m.statsReporter(ctx)

	log.Printf("[monitor] engine started (concurrent: %d workers, batch: %d, interval: %ds, timeout: %dms)",
		m.concurrency, m.batchSize, m.intervalSec, m.timeoutMs)
}

func (m *MonitorEngine) Stop() {
	if m.cancel != nil {
		m.cancel()
	}
	close(m.stopCh)
	m.wg.Wait()
	m.pinger.Close()
	close(m.jobChan)
	m.running = false
	log.Println("[monitor] engine stopped")
}

func (m *MonitorEngine) IsRunning() bool { return m.running }

func (m *MonitorEngine) Reload() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	jobs, err := m.DB.LoadMonitorData(ctx)
	if err != nil {
		log.Printf("[monitor] load monitor data failed: %v", err)
		return
	}
	m.replaceJobs(jobs)
	log.Printf("[monitor] reloaded %d customers", len(jobs))
}

// replaceJobs mengganti seluruh job set secara atomic dan membangun ulang min-heap.
func (m *MonitorEngine) replaceJobs(jobs []CustomerJob) {
	m.mu.Lock()
	defer m.mu.Unlock()

	heap.Init(&m.jobHeap)
	m.jobMap = make(map[int64]*CustomerJob, len(jobs))
	now := time.Now()
	for i := range jobs {
		j := &jobs[i] // pointer ke elemen slice
		if j.Monitored {
			interval := m.effectiveInterval(j)
			j.nextRun = now.Add(time.Duration(rand.Intn(interval)) * time.Second)
			heap.Push(&m.jobHeap, j)
			m.jobMap[j.CustomerID] = j
		}
	}
}

// effectiveInterval mengembalikan interval efektif (detik) untuk job.
func (m *MonitorEngine) effectiveInterval(j *CustomerJob) int {
	if m.intervalSec > 0 {
		return m.intervalSec
	}
	if j.IntervalSec > 0 {
		return j.IntervalSec
	}
	return 300 // default DB
}

// effectiveTimeout mengembalikan timeout efektif untuk job.
func (m *MonitorEngine) effectiveTimeout(j *CustomerJob) time.Duration {
	if m.timeoutMs > 0 {
		return time.Duration(m.timeoutMs) * time.Millisecond
	}
	if j.TimeoutMs > 0 {
		return time.Duration(j.TimeoutMs) * time.Millisecond
	}
	return 1000 * time.Millisecond // default 1s
}

// ============================================================
// Scheduler: min-heap driven, channel-based dispatch
// ============================================================

func (m *MonitorEngine) schedulerLoop(ctx context.Context) {
	defer m.wg.Done()

	// Ticker resolution: 1 detik cukup untuk interval >= 5 detik.
	// Untuk interval 600 detik (10 menit) ini sangat hemat CPU.
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		case now := <-ticker.C:
			m.scheduleDue(now)
		}
	}
}

// scheduleDue memindahkan semua job yang nextRun-nya sudah lewat dari heap
// ke jobChan agar worker bisa memprosesnya. Setelah diproses, jadwal berikutnya
// dihitung dan job dikembalikan ke heap.
func (m *MonitorEngine) scheduleDue(now time.Time) {
	m.mu.Lock()

	// Pop semua job yang due dari heap
	var due []*CustomerJob
	for m.jobHeap.Len() > 0 {
		top := m.jobHeap[0] // lihat root tanpa pop
		if now.Before(top.nextRun) {
			break // belum ada yang due
		}
		job := heap.Pop(&m.jobHeap).(*CustomerJob)
		due = append(due, job)
	}

	if len(due) == 0 {
		m.mu.Unlock()
		return
	}

	// Kirim ke jobChan (non-blocking dengan backpressure)
	for _, j := range due {
		select {
		case m.jobChan <- j:
			m.stats.QueueDepth.Add(1)
		default:
			// Channel penuh (backpressure), jadwalkan ulang segera
			interval := m.effectiveInterval(j)
			j.nextRun = now.Add(time.Duration(interval) * time.Second)
			heap.Push(&m.jobHeap, j)
			log.Printf("[monitor] job channel full, rescheduling customer %d", j.CustomerID)
		}
	}

	m.mu.Unlock()
}

// ============================================================
// Worker Pool: consume jobChan, ping, push ke resultCh
// ============================================================

func (m *MonitorEngine) workerLoop(ctx context.Context, workerID int) {
	defer m.wg.Done()

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		case job, ok := <-m.jobChan:
			if !ok {
				return // channel ditutup
			}
			m.stats.QueueDepth.Add(-1)
			m.stats.WorkerBusy.Add(1)
			m.stats.TotalPings.Add(1)

			m.doPing(ctx, job)

			// Jadwalkan ulang job untuk cycle berikutnya (tidak ada di heap saat ini)
			m.rescheduleJob(job)

			m.stats.WorkerBusy.Add(-1)
		}
	}
}

// rescheduleJob menghitung nextRun berikutnya dan memasukkan job kembali ke heap.
func (m *MonitorEngine) rescheduleJob(job *CustomerJob) {
	interval := m.effectiveInterval(job)
	nextRun := time.Now().Add(time.Duration(interval) * time.Second)

	m.mu.Lock()
	job.nextRun = nextRun
	heap.Push(&m.jobHeap, job)
	m.mu.Unlock()
}

func (m *MonitorEngine) doPing(ctx context.Context, job *CustomerJob) {
	timeout := m.effectiveTimeout(job)

	// Context dengan timeout ping + buffer kecil
	tctx, cancel := context.WithTimeout(ctx, timeout+time.Second)
	defer cancel()

	// Ensure VPN route jika perlu
	if job.Interface != "" && m.ensureRoute != nil {
		m.ensureRoute(job.IPAddress, job.Interface)
	}

	// PING
	result := m.pinger.Ping(job.IPAddress, job.SourceIP, timeout)

	var latency *int
	if result.Success {
		ms := int(result.RTT.Milliseconds())
		latency = &ms
		m.stats.SuccessfulPings.Add(1)
	} else {
		m.stats.FailedPings.Add(1)
	}

	// Push ke result channel untuk batch writer
	select {
	case m.resultCh <- &PingResult{
		CustomerID: job.CustomerID,
		VPNID:      job.VPNID,
		Success:    result.Success,
		LatencyMs:  latency,
		FailReason: result.ErrorMsg,
		Timestamp:  time.Now(),
	}:
	case <-tctx.Done():
		// Context cancelled, drop result
	case <-ctx.Done():
	}
}

// ============================================================
// Batch Writer: kumpulkan result, write ke DB batch, broadcast
// ============================================================

func (m *MonitorEngine) batchWriterLoop(ctx context.Context) {
	defer m.wg.Done()

	batch := make([]*PingResult, 0, m.batchSize)
	ticker := time.NewTicker(m.batchInterval)
	defer ticker.Stop()

	flush := func() {
		if len(batch) == 0 {
			return
		}
		m.writeBatch(ctx, batch)
		batch = batch[:0]
	}

	for {
		select {
		case <-ctx.Done():
			flush()
			return
		case <-m.stopCh:
			flush()
			return
		case result, ok := <-m.resultCh:
			if !ok {
				flush()
				return
			}
			batch = append(batch, result)
			if len(batch) >= m.batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

func (m *MonitorEngine) writeBatch(ctx context.Context, batch []*PingResult) {
	if len(batch) == 0 {
		return
	}

	m.stats.DBWriteCount.Add(1)

	// Process each result: ApplyPingOutcome + broadcast
	for _, r := range batch {
		tctx, cancel := context.WithTimeout(ctx, 5*time.Second)

		attempt := PingAttempt{
			CustomerID: r.CustomerID,
			Success:    r.Success,
			LatencyMs:  r.LatencyMs,
			VPNID:      r.VPNID,
			FailReason: r.FailReason,
		}

		outcome, err := m.DB.ApplyPingOutcome(tctx, attempt)
		cancel()

		if err != nil {
			m.stats.DBWriteErrors.Add(1)
			log.Printf("[monitor] apply outcome failed for customer %d: %v", r.CustomerID, err)
			continue
		}

		if m.Hub != nil && outcome != nil {
			payload := map[string]interface{}{
				"customer_id": outcome.CustomerID,
				"status":      outcome.Status,
				"latency_ms":  outcome.LatencyMs,
				"last_check":  r.Timestamp,
			}
			m.Hub.BroadcastCustomerUpdate(payload)

			if outcome.Status == "OFFLINE" && outcome.OldStatus != "OFFLINE" {
				m.Hub.PublishAlert(map[string]interface{}{
					"customer_id": outcome.CustomerID,
					"code":        outcome.Code,
					"name":        outcome.Name,
					"ip":          outcome.IP,
					"status":      "OFFLINE",
					"alert_type":  "OFFLINE",
					"severity":    "CRITICAL",
					"title":       "ROUTER DOWN",
					"time":        r.Timestamp,
				})
			}
		}
	}
}

// ============================================================
// Stats Reporter
// ============================================================

func (m *MonitorEngine) statsReporter(ctx context.Context) {
	defer m.wg.Done()

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.logStats()
			m.broadcastStats()
		}
	}
}

func (m *MonitorEngine) broadcastStats() {
	stats, err := m.DB.GetDashboardStats(context.Background())
	if err != nil {
		log.Printf("[monitor] broadcast stats failed: %v", err)
		return
	}
	if m.Hub != nil {
		m.Hub.BroadcastStats(stats)
	}
}

func (m *MonitorEngine) logStats() {
	total := m.stats.TotalPings.Load()
	succ := m.stats.SuccessfulPings.Load()
	fail := m.stats.FailedPings.Load()
	qd := m.stats.QueueDepth.Load()
	wb := m.stats.WorkerBusy.Load()
	dbw := m.stats.DBWriteCount.Load()
	dbe := m.stats.DBWriteErrors.Load()

	log.Printf("[monitor] stats: pings=%d (ok=%d fail=%d) queue=%d busy=%d db_writes=%d db_errors=%d",
		total, succ, fail, qd, wb, dbw, dbe)
}

// GetStats mengembalikan snapshot statistik engine.
func (m *MonitorEngine) GetStats() map[string]interface{} {
	return map[string]interface{}{
		"total_pings":       m.stats.TotalPings.Load(),
		"successful_pings":  m.stats.SuccessfulPings.Load(),
		"failed_pings":      m.stats.FailedPings.Load(),
		"queue_depth":       m.stats.QueueDepth.Load(),
		"workers_busy":      m.stats.WorkerBusy.Load(),
		"db_write_count":    m.stats.DBWriteCount.Load(),
		"db_write_errors":   m.stats.DBWriteErrors.Load(),
		"concurrency":       m.concurrency,
		"batch_size":        m.batchSize,
		"batch_interval_ms": m.batchInterval.Milliseconds(),
		"heap_size":         m.jobHeap.Len(),
		"job_map_size":      len(m.jobMap),
	}
}
