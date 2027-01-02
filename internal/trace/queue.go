package trace

import (
	"context"
	"sync"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Queue keeps the commands that an agent ran until its server has them. The
// connection can be gone for a while, such as during a restart of the network.
type Queue struct {
	mu   sync.Mutex
	l    []queued
	send sync.Mutex // one at a time, so that their order stays
}

type queued struct {
	key string
	c   proto.TaskCommand
}

const (
	maxQueued = 500
	maxBatch  = 1 << 20
)

// With records the commands of the returned context under key. step, if any,
// says what part of the work is going on.
func (q *Queue) With(ctx context.Context, key string, step func() string) context.Context {
	return With(ctx, func(c proto.TaskCommand) {
		if step != nil && c.Step == "" {
			c.Step = step()
		}
		q.put(key, c)
	})
}

func (q *Queue) put(key string, c proto.TaskCommand) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.l {
		if q.l[i].key == key && q.l[i].c.ID == c.ID {
			if c.Step = q.l[i].c.Step; c.Done || !q.l[i].c.Done {
				q.l[i].c = c
			}
			return
		}
	}
	if len(q.l) >= maxQueued {
		q.l = append([]queued{}, q.l[len(q.l)-maxQueued+1:]...)
	}
	q.l = append(q.l, queued{key, c})
}

// Flush sends what is there. What could not be sent stays for the next time.
func (q *Queue) Flush(send func(*proto.Trace) error) error {
	q.send.Lock()
	defer q.send.Unlock()
	for {
		q.mu.Lock()
		if len(q.l) == 0 {
			q.mu.Unlock()
			return nil
		}
		t, n, size := proto.Trace{Key: q.l[0].key}, 0, 0
		for n < len(q.l) && q.l[n].key == t.Key && size < maxBatch {
			t.Commands = append(t.Commands, q.l[n].c)
			size += len(q.l[n].c.Line) + len(q.l[n].c.Output)
			n++
		}
		q.l = append([]queued{}, q.l[n:]...)
		q.mu.Unlock()
		if err := send(&t); err != nil {
			later := q.take()
			for _, c := range t.Commands {
				q.put(t.Key, c)
			}
			for _, x := range later {
				q.put(x.key, x.c)
			}
			return err
		}
	}
}

func (q *Queue) take() []queued {
	q.mu.Lock()
	defer q.mu.Unlock()
	l := q.l
	q.l = nil
	return l
}

// Run sends until ctx ends or the connection does.
func (q *Queue) Run(ctx context.Context, send func(*proto.Trace) error) {
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if q.Flush(send) != nil {
				return
			}
		}
	}
}
