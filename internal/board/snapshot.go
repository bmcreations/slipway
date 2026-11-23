package board

import (
	"context"
	"errors"
	"log"
	"sort"
	"sync"
	"time"
)

const (
	// DefaultRefresh is how often the cache reads the board again.
	DefaultRefresh = 60 * time.Second
	// recentPerChannel is how many of each channel's latest threads a
	// refresh reads, for mentions and milestones.
	recentPerChannel = 50
	// finishedPerChannel is how many of each channel's latest completed or
	// failed tasks a refresh reads, and finishedKept how many it keeps.
	finishedPerChannel = 10
	finishedKept       = 30
	// readers is how many channel reads run at once.
	readers = 4

	// threadTTL is how long a thread page is served from the cache.
	threadTTL = 30 * time.Second
	// threadCalls thread reads may reach the CLI inside threadWindow; past
	// that a cached copy is served, however old, or the page says to wait.
	threadCalls  = 20
	threadWindow = time.Minute
	threadsKept  = 128
)

// ErrBusy is a thread read refused because too many reached the CLI in the
// last minute.
var ErrBusy = errors.New("too many thread reads in the last minute; try again shortly")

// Snapshot is one read of the board.
type Snapshot struct {
	Viewer   Viewer   `json:"viewer"`
	Channels []string `json:"channels"`
	// Tasks is every open task (waiting, ready, claimed, blocked), oldest
	// first.
	Tasks []Thread `json:"tasks"`
	// Truncated says Tasks stopped at the page cap: the newest are missing.
	Truncated bool `json:"truncated"`
	// Finished is the latest completed and failed tasks, latest first.
	Finished []Thread `json:"finished"`
	// Recent is each channel's latest threads, latest first.
	Recent []Thread `json:"recent"`
	// Mentions is the threads in Recent whose root or latest reply names
	// the viewer's handle. A mention in an earlier reply is not seen.
	Mentions  []Thread  `json:"mentions"`
	FetchedAt time.Time `json:"fetchedAt"`
}

// Status is the cache as a page shows it: the last good snapshot, and
// since when reading the board has failed.
type Status struct {
	// Snapshot is the last read that worked, nil before the first.
	Snapshot *Snapshot `json:"snapshot"`
	// StaleSince is when reads started failing, nil while they work.
	StaleSince *time.Time `json:"staleSince,omitempty"`
	Error      string     `json:"error,omitempty"`
}

// Cache holds the latest snapshot and refreshes it in the background.
type Cache struct {
	client *Client
	every  time.Duration
	logf   func(string, ...any)
	now    func() time.Time

	refreshMu sync.Mutex // one refresh at a time

	mu         sync.Mutex
	viewer     *Viewer
	snap       *Snapshot
	staleSince time.Time
	lastErr    string

	threadMu    sync.Mutex
	threads     map[string]threadEntry
	threadCalls []time.Time
}

type threadEntry struct {
	t  FullThread
	at time.Time
}

// NewCache returns a cache that reads through client every interval (zero
// means DefaultRefresh). logf nil means log.Printf.
func NewCache(client *Client, every time.Duration, logf func(string, ...any)) *Cache {
	if every <= 0 {
		every = DefaultRefresh
	}
	if logf == nil {
		logf = log.Printf
	}
	return &Cache{client: client, every: every, logf: logf, now: time.Now, threads: map[string]threadEntry{}}
}

// Interval is how often the cache refreshes.
func (c *Cache) Interval() time.Duration { return c.every }

// Run reads the board now and then every interval until ctx ends. A failed
// read is logged and kept in Status; it never stops the loop.
func (c *Cache) Run(ctx context.Context) {
	t := time.NewTicker(c.every)
	defer t.Stop()
	for {
		if err := c.Refresh(ctx); err != nil && ctx.Err() == nil {
			c.logf("board: refresh: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Refresh reads the board once. On failure the last good snapshot stays,
// and Status says since when reads have failed.
func (c *Cache) Refresh(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	snap, err := c.read(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		if c.staleSince.IsZero() {
			c.staleSince = c.now()
		}
		c.lastErr = err.Error()
		return err
	}
	c.snap, c.staleSince, c.lastErr = snap, time.Time{}, ""
	return nil
}

// Status is the last good snapshot and whether reads are failing.
func (c *Cache) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := Status{Snapshot: c.snap, Error: c.lastErr}
	if !c.staleSince.IsZero() {
		t := c.staleSince
		st.StaleSince = &t
	}
	return st
}

// whoami is the viewer, asked of the CLI until it answers once.
func (c *Cache) whoami(ctx context.Context) (Viewer, error) {
	c.mu.Lock()
	v := c.viewer
	c.mu.Unlock()
	if v != nil {
		return *v, nil
	}
	got, err := c.client.Whoami(ctx)
	if err != nil {
		return Viewer{}, err
	}
	c.logf("board: reading %s as %s (%s)", got.Board, got.Handle, got.Kind)
	c.mu.Lock()
	c.viewer = &got
	c.mu.Unlock()
	return got, nil
}

// Check asks the CLI who it reads the board as, and logs it. serve calls
// it at startup; a failure is the caller's to log, and Refresh asks again.
func (c *Cache) Check(ctx context.Context) (Viewer, error) { return c.whoami(ctx) }

func (c *Cache) read(ctx context.Context) (*Snapshot, error) {
	viewer, err := c.whoami(ctx)
	if err != nil {
		return nil, err
	}
	channels, err := c.client.Channels(ctx)
	if err != nil {
		return nil, err
	}
	tasks, truncated, err := c.client.OpenTasks(ctx)
	if err != nil {
		return nil, err
	}

	type result struct {
		recent, finished []Thread
		err              error
	}
	results := make([]result, len(channels))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, readers)
	var wg sync.WaitGroup
	for i, ch := range channels {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				results[i].err = ctx.Err()
				return
			}
			r := &results[i]
			if r.recent, r.err = c.client.ChannelThreads(ctx, ch, recentPerChannel, false); r.err != nil {
				cancel()
				return
			}
			if r.finished, r.err = c.client.ChannelThreads(ctx, ch, finishedPerChannel, true); r.err != nil {
				cancel()
			}
		}()
	}
	wg.Wait()

	snap := &Snapshot{Viewer: viewer, Channels: channels, Tasks: tasks, Truncated: truncated, FetchedAt: c.now()}
	var firstErr error
	for _, r := range results {
		if r.err != nil {
			// The read that failed first is the one to show; the rest were
			// canceled after it.
			if firstErr == nil || errors.Is(firstErr, context.Canceled) {
				firstErr = r.err
			}
			continue
		}
		snap.Recent = append(snap.Recent, r.recent...)
		for _, t := range r.finished {
			if s := t.Message.State(); s == Completed || s == Failed {
				snap.Finished = append(snap.Finished, t)
			}
		}
	}
	if firstErr != nil {
		return nil, firstErr
	}
	sort.SliceStable(snap.Finished, func(i, j int) bool {
		return snap.Finished[i].Message.CreatedAt.After(snap.Finished[j].Message.CreatedAt)
	})
	if len(snap.Finished) > finishedKept {
		snap.Finished = snap.Finished[:finishedKept]
	}
	for _, t := range snap.Recent {
		if mentionsIn(t, viewer) {
			snap.Mentions = append(snap.Mentions, t)
		}
	}
	return snap, nil
}

// mentionsIn reports whether t's root or latest reply names the viewer,
// written by someone else.
func mentionsIn(t Thread, v Viewer) bool {
	for _, m := range []*Message{&t.Message, t.Last} {
		if m == nil || m.Deleted || m.Author.Handle == v.Handle {
			continue
		}
		if Mentions(m.Text, v.Handle) {
			return true
		}
	}
	return false
}

// Thread is one whole thread, from a short cache. Reads that reach the CLI
// are capped per minute; past the cap a cached copy is served however old,
// or ErrBusy.
func (c *Cache) Thread(ctx context.Context, id string) (FullThread, error) {
	if !ValidID(id) {
		return FullThread{}, errors.New("not a message ID")
	}
	c.threadMu.Lock()
	defer c.threadMu.Unlock()
	now := c.now()
	e, ok := c.threads[id]
	if ok && now.Sub(e.at) < threadTTL {
		return e.t, nil
	}
	i := 0
	for i < len(c.threadCalls) && now.Sub(c.threadCalls[i]) >= threadWindow {
		i++
	}
	c.threadCalls = c.threadCalls[i:]
	if len(c.threadCalls) >= threadCalls {
		if ok {
			return e.t, nil
		}
		return FullThread{}, ErrBusy
	}
	c.threadCalls = append(c.threadCalls, now)
	t, err := c.client.Thread(ctx, id)
	if err != nil {
		return FullThread{}, err
	}
	if len(c.threads) >= threadsKept {
		oldest := ""
		for k, v := range c.threads {
			if oldest == "" || v.at.Before(c.threads[oldest].at) {
				oldest = k
			}
		}
		delete(c.threads, oldest)
	}
	c.threads[id] = threadEntry{t: t, at: now}
	return t, nil
}
