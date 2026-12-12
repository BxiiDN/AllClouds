package rstore

import (
	"context"
	"sync/atomic"

	"golang.org/x/time/rate"
)

var downLimiter, upLimiter atomic.Pointer[rate.Limiter]

// SetLimits sets bandwidth limits in bytes per second (0 = unlimited).
func SetLimits(downBps, upBps int64) {
	set := func(p *atomic.Pointer[rate.Limiter], bps int64) {
		if bps <= 0 {
			p.Store(nil)
			return
		}
		p.Store(rate.NewLimiter(rate.Limit(bps), int(max(bps, 1<<20))))
	}
	set(&downLimiter, downBps)
	set(&upLimiter, upBps)
}

func wait(ctx context.Context, p *atomic.Pointer[rate.Limiter], n int64) error {
	l := p.Load()
	if l == nil {
		return nil
	}
	for n > 0 {
		c := min(n, int64(l.Burst()))
		if err := l.WaitN(ctx, int(c)); err != nil {
			return err
		}
		n -= c
	}
	return nil
}
