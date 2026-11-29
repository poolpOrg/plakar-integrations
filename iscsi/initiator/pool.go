/*
 * Copyright (c) 2026 Gilles Chehade <gilles@poolp.org>
 *
 * Permission to use, copy, modify, and distribute this software for any
 * purpose with or without fee is hereby granted, provided that the above
 * copyright notice and this permission notice appear in all copies.
 *
 * THE SOFTWARE IS PROVIDED "AS IS" AND THE AUTHOR DISCLAIMS ALL WARRANTIES
 * WITH REGARD TO THIS SOFTWARE INCLUDING ALL IMPLIED WARRANTIES OF
 * MERCHANTABILITY AND FITNESS. IN NO EVENT SHALL THE AUTHOR BE LIABLE FOR
 * ANY SPECIAL, DIRECT, INDIRECT, OR CONSEQUENTIAL DAMAGES OR ANY DAMAGES
 * WHATSOEVER RESULTING FROM LOSS OF USE, DATA OR PROFITS, WHETHER IN AN
 * ACTION OF CONTRACT, NEGLIGENCE OR OTHER TORTIOUS ACTION, ARISING OUT OF
 * OR IN CONNECTION WITH THE USE OR PERFORMANCE OF THIS SOFTWARE.
 */

package initiator

import (
	"context"
	"sync"
)

// Pool holds up to a fixed number of warm, logged-in Sessions to the same LUN
// and hands them out one at a time. It replaces the step-2 "one login per
// extent" pattern: independent extents borrow a session, keeping the login cost
// amortised and letting several transfers run at once. Each Session is still
// used by one goroutine at a time (no MC/S); the pool is the concurrency unit.
type Pool struct {
	cfg  Config
	size int

	mu     sync.Mutex
	idle   []*Session
	opened int
	closed bool

	sem chan struct{} // bounds concurrent borrowers to size
}

// NewPool creates a pool of at most size sessions. It opens one session eagerly
// to validate the config and read the LUN capacity, and returns that session
// already checked out (as if by Get): the caller must return it with Put. size
// is clamped to at least 1.
func NewPool(ctx context.Context, cfg Config, size int) (*Pool, *Session, error) {
	if size < 1 {
		size = 1
	}
	first, err := Dial(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	if err := first.ReadCapacity(ctx); err != nil {
		first.Close()
		return nil, nil, err
	}
	p := &Pool{
		cfg:    cfg,
		size:   size,
		opened: 1,
		sem:    make(chan struct{}, size),
	}
	// Account for the checked-out first session by taking one sem slot, so the
	// caller's matching Put releases it correctly.
	p.sem <- struct{}{}
	return p, first, nil
}

// Get borrows a session, opening a new one if none is idle and the pool is
// under its size cap. It blocks (respecting ctx) when all sessions are busy.
func (p *Pool) Get(ctx context.Context) (*Session, error) {
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-p.sem
		return nil, context.Canceled
	}
	if n := len(p.idle); n > 0 {
		s := p.idle[n-1]
		p.idle = p.idle[:n-1]
		p.mu.Unlock()
		return s, nil
	}
	p.opened++
	p.mu.Unlock()

	s, err := Dial(ctx, p.cfg)
	if err != nil {
		p.mu.Lock()
		p.opened--
		p.mu.Unlock()
		<-p.sem
		return nil, err
	}
	if err := s.ReadCapacity(ctx); err != nil {
		s.Close()
		p.mu.Lock()
		p.opened--
		p.mu.Unlock()
		<-p.sem
		return nil, err
	}
	return s, nil
}

// Put returns a session to the pool. A session that errored should be returned
// with ok=false so it is closed and not reused.
func (p *Pool) Put(s *Session, ok bool) {
	defer func() { <-p.sem }()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || !ok {
		s.Close()
		p.opened--
		return
	}
	p.idle = append(p.idle, s)
}

// Close logs out every idle session. Sessions still checked out are closed when
// returned via Put.
func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for _, s := range p.idle {
		s.Logout()
	}
	p.idle = nil
}
