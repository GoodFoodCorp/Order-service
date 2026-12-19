package outbox

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeStore struct {
	mu       sync.Mutex
	passes   int
	results  []int // events relayed per pass; then 0
	err      error
	messages []Message
}

func (s *fakeStore) Relay(ctx context.Context, _ int, publish func(context.Context, Message) error) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.passes++
	for _, m := range s.messages {
		if err := publish(ctx, m); err != nil {
			return 0, err
		}
	}
	s.messages = nil
	if s.err != nil {
		return 0, s.err
	}
	if len(s.results) == 0 {
		return 0, nil
	}
	n := s.results[0]
	s.results = s.results[1:]
	return n, nil
}

func (s *fakeStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.passes
}

type fakePublisher struct {
	mu   sync.Mutex
	sent []Message
}

func (p *fakePublisher) Publish(_ context.Context, m Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, m)
	return nil
}

func runRelay(t *testing.T, store *fakeStore, pub *fakePublisher, interval time.Duration, until func() bool) {
	t.Helper()
	r := NewRelay(store, pub, zerolog.Nop())
	r.interval = interval
	r.batch = 2
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	require.Eventually(t, until, 3*time.Second, 5*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not stop when the context ended")
	}
}

func TestNewRelayDefaults(t *testing.T) {
	r := NewRelay(&fakeStore{}, &fakePublisher{}, zerolog.Nop())
	assert.Equal(t, 2*time.Second, r.interval)
	assert.Equal(t, 100, r.batch)
}

func TestRunPublishesStoredMessagesThroughThePublisher(t *testing.T) {
	store := &fakeStore{messages: []Message{{ID: "1", RoutingKey: "order.confirmed", Body: []byte(`{}`)}}}
	pub := &fakePublisher{}
	runRelay(t, store, pub, time.Millisecond, func() bool { return store.count() >= 1 })
	require.Len(t, pub.sent, 1)
	assert.Equal(t, "order.confirmed", pub.sent[0].RoutingKey)
}

func TestRunDrainsAFullBatchWithoutWaiting(t *testing.T) {
	// A long interval: only the immediate follow-up of a full batch can reach pass 3 in time.
	store := &fakeStore{results: []int{2, 2}}
	runRelay(t, store, &fakePublisher{}, 50*time.Millisecond, func() bool { return store.count() >= 3 })
}

func TestRunSurvivesAFailingPass(t *testing.T) {
	store := &fakeStore{err: errors.New("db down")}
	runRelay(t, store, &fakePublisher{}, time.Millisecond, func() bool { return store.count() >= 2 })
}

func TestRunStopsWhenContextIsAlreadyDone(t *testing.T) {
	r := NewRelay(&fakeStore{}, &fakePublisher{}, zerolog.Nop())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run ignored the cancelled context")
	}
}
