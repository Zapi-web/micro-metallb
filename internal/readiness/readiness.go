package readiness

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/zapi-web/micro-metallb/internal/domain"
)

type Check struct {
	Name          string
	CheckFunction func(context.Context) error
}

type Probe struct {
	ready        atomic.Bool
	checks       []Check
	checkTimeout time.Duration
}

func New(checkTimeout time.Duration, checks ...Check) *Probe {
	if checkTimeout <= 0 {
		checkTimeout = time.Second
	}

	return &Probe{checks: checks, checkTimeout: checkTimeout}
}

func (p *Probe) SetReady(ready bool) { p.ready.Store(ready) }

func (p *Probe) Ping(ctx context.Context) error {
	if !p.ready.Load() {
		return domain.ErrNotReady
	}

	var errs []error
	for _, v := range p.checks {
		checkCtx, cancel := context.WithTimeout(ctx, p.checkTimeout)
		if err := v.CheckFunction(checkCtx); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", v.Name, err))
		}
		cancel()
	}

	return errors.Join(errs...)
}
