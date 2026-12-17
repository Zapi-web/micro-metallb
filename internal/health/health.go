package health

import (
	"context"
	"log/slog"
	"math/rand/v2"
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

type status struct {
	alive bool
	fails int
	ok    int
}

type Checker struct {
	backends       map[domain.Backend]struct{}
	backendsStatus map[domain.Backend]status
	workerCount    int
	checkInterval  time.Duration
	mu             sync.RWMutex
	wg             sync.WaitGroup
	queue          workqueue.TypedRateLimitingInterface[domain.Backend]
	cancel         context.CancelFunc
	probe          func(context.Context, domain.Backend) bool
}

func New(workerCount int, checkInterval time.Duration) *Checker {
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
		backends:       make(map[domain.Backend]struct{}),
		backendsStatus: make(map[domain.Backend]status),
		workerCount:    workerCount,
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
	_, exists := c.backends[key]
	if !exists {
		c.backends[key] = struct{}{}
	}
	c.mu.Unlock()

	if !exists {
		c.queue.AddAfter(key, randomDuration(c.checkInterval))
	}
}

func (c *Checker) RemoveBackend(key domain.Backend) {
	c.mu.Lock()
	delete(c.backends, key)
	delete(c.backendsStatus, key)
	c.mu.Unlock()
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
		slog.Error("failed to close connection after ping", "addr", addr, "err", err)
	}

	return true
}

func (c *Checker) setStatus(key domain.Backend, alive bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, ok := c.backends[key]; !ok {
		return
	}

	backStatus := c.backendsStatus[key]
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
}

func randomDuration(maxVal time.Duration) time.Duration {
	if maxVal <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(maxVal)))
}

func jitteredInterval(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	maxJitter := base / 10
	if maxJitter <= 0 {
		return base
	}
	return base + time.Duration(rand.Int64N(int64(maxJitter)+1))
}
