package breezyhr

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"golang.org/x/time/rate"
)

// pacer starts at Breezy's documented limit, then follows the X-RateLimit
// headers, which count every request made with the token, including other runs'.
type pacer struct {
	limiter *rate.Limiter

	mu          sync.Mutex
	pausedUntil time.Time
}

func newPacer() *pacer {
	return &pacer{limiter: rate.NewLimiter(rateLimit, rateLimitBurst)}
}

func (p *pacer) wait(ctx context.Context) error {
	p.mu.Lock()
	pause := time.Until(p.pausedUntil)
	p.mu.Unlock()
	if pause > 0 {
		timer := time.NewTimer(pause)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	return p.limiter.Wait(ctx)
}

// observe spreads the remaining requests evenly until the window resets, and
// holds every request until the reset once none are left.
func (p *pacer) observe(h http.Header) {
	remaining, err := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	if err != nil {
		return
	}
	reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
	if err != nil {
		return
	}
	// The reset is epoch seconds, so measure it from the server's clock.
	now, err := http.ParseTime(h.Get("Date"))
	if err != nil {
		now = time.Now()
	}
	resetIn := time.Unix(reset, 0).Sub(now)
	if resetIn <= 0 {
		return
	}
	config.Debug("[BREEZYHR] rate limit: %d requests left, resets in %v", remaining, resetIn)
	if remaining <= 0 {
		p.mu.Lock()
		p.pausedUntil = time.Now().Add(resetIn)
		p.mu.Unlock()
		return
	}
	p.limiter.SetLimit(rate.Limit(float64(remaining) / resetIn.Seconds()))
	p.limiter.SetBurst(min(rateLimitBurst, remaining))
}
