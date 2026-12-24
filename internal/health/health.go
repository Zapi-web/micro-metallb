package health

import (
	"context"
	"crypto/rand"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"sync"
	"time"

	"k8s.io/client-go/util/workqueue"

	"github.com/zapi-web/micro-metallb/internal/domain"
)

const (
	defaultWorkerCount   = 3
	defaultCheckInterval = 5 * time.Second
	healthyThreshold     = 2
	unhealthyThreshold   = 3
)

//go:generate mockery --name Metrics
type Metrics interface {
	SetBackendUp(backend string, up bool)
	DeleteBackendUp(backend string)
}

type status struct {
	alive bool
	fails int
	ok    int
}

type Checker struct {
	backends       map[domain.Backend]int
	backendsStatus map[domain.Backend]status
	onChange       func(domain.Backend)
	metrics        Metrics
	workerCount    int
	checkInterval  time.Duration
	mu             sync.RWMutex
	wg             sync.WaitGroup
	queue          workqueue.TypedRateLimitingInterface[domain.Backend]
	cancel         context.CancelFunc
	probe          func(context.Context, domain.Backend) bool
}

func New(workerCount int, checkInterval time.Duration, metrics Metrics) *Checker {
	if workerCount <= 0 {
		slog.Warn(
			"worker count must be positive, falling back to default",
			"old",
			workerCount,
			"now",
			defaultWorkerCount,
		)
		workerCount = defaultWorkerCount
	}
	if checkInterval < time.Second {
		slog.Warn(
			"check interval is too low, falling back to default",
			"old",
			checkInterval,
			"now",
			defaultCheckInterval,
		)
		checkInterval = defaultCheckInterval
	}

	return &Checker{
		backends:       make(map[domain.Backend]int),
		backendsStatus: make(map[domain.Backend]status),
		workerCount:    workerCount,
		metrics:        metrics,
		checkInterval:  checkInterval,
		queue: workqueue.NewTypedRateLimitingQueue(
			workqueue.DefaultTypedControllerRateLimiter[domain.Backend](),
		),
		probe: ping,
	}
}

func (c *Checker) Run(ctx context.Context) {
	runCtx, cancel := context.WithCancel(ctx)

	c.mu.Lock()
	c.cancel = cancel
	c.mu.Unlock()

	for range c.workerCount {
		c.wg.Go(func() { c.work(runCtx) })
	}
}

func (c *Checker) Stop() {
	c.mu.Lock()
	cancel := c.cancel
	c.cancel = nil
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	c.queue.ShutDown()
	c.wg.Wait()
}

func (c *Checker) AddBackend(key domain.Backend) {
	c.mu.Lock()
	c.backends[key]++
	first := c.backends[key] == 1
	c.mu.Unlock()

	if first {
		c.metrics.SetBackendUp(ipLabel(key), false)
		c.queue.AddAfter(key, 0)
	}
}

func (c *Checker) RemoveBackend(key domain.Backend) {
	c.mu.Lock()
	defer c.mu.Unlock()

	val, ok := c.backends[key]
	if !ok {
		return
	}

	val--
	if val == 0 {
		delete(c.backends, key)
		delete(c.backendsStatus, key)
		c.metrics.DeleteBackendUp(ipLabel(key))
		return
	}
	c.backends[key] = val
}

func (c *Checker) work(ctx context.Context) {
	for {
		key, shutdown := c.queue.Get()
		if shutdown {
			return
		}
		c.process(ctx, key)
	}
}

func (c *Checker) process(ctx context.Context, key domain.Backend) {
	defer c.queue.Done(key)

	if !c.isRegistered(key) {
		c.queue.Forget(key)
		return
	}

	probeCtx, cancel := context.WithTimeout(ctx, c.checkInterval)
	alive := c.probe(probeCtx, key)
	cancel()

	c.setStatus(key, alive)
	c.queue.Forget(key)

	if c.isRegistered(key) {
		c.queue.AddAfter(key, jitteredInterval(c.checkInterval))
	}
}

func (c *Checker) GetStatus(key domain.Backend) (bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	res, ok := c.backendsStatus[key]
	if !ok {
		return false, domain.ErrNotFound
	}

	return res.alive, nil
}

func (c *Checker) SetOnChange(fn func(backend domain.Backend)) {
	c.mu.Lock()
	c.onChange = fn
	c.mu.Unlock()
}

func (c *Checker) isRegistered(key domain.Backend) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	_, ok := c.backends[key]
	return ok
}

func ping(ctx context.Context, backend domain.Backend) bool {
	addr := netip.AddrPortFrom(backend.IP, backend.Port).String()

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	if err = conn.Close(); err != nil {
		slog.ErrorContext(ctx, "failed to close connection after ping", "addr", addr, "err", err)
	}

	return true
}

func (c *Checker) setStatus(key domain.Backend, alive bool) {
	c.mu.Lock()
	if _, ok := c.backends[key]; !ok {
		c.mu.Unlock()
		return
	}

	backStatus := c.backendsStatus[key]
	oldAlive := backStatus.alive
	if alive {
		backStatus.fails = 0
		if backStatus.ok < healthyThreshold {
			backStatus.ok++
		}
		if backStatus.ok >= healthyThreshold {
			backStatus.alive = true
		}
	} else {
		backStatus.ok = 0
		if backStatus.fails < unhealthyThreshold {
			backStatus.fails++
		}
		if backStatus.fails >= unhealthyThreshold {
			backStatus.alive = false
		}
	}
	c.backendsStatus[key] = backStatus
	changed := oldAlive != backStatus.alive
	onChange := c.onChange
	c.mu.Unlock()
	if changed {
		c.metrics.SetBackendUp(ipLabel(key), backStatus.alive)
	}

	if changed && onChange != nil {
		onChange(key)
	}
}

func jitteredInterval(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	maxJitter := base / 10
	if maxJitter <= 0 {
		return base
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(maxJitter)+1))
	if err != nil {
		return base
	}

	return base + time.Duration(n.Int64())
}

func ipLabel(b domain.Backend) string {
	return netip.AddrPortFrom(b.IP, b.Port).String()
}
