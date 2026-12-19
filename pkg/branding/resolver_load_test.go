package branding

import (
	"context"
	"errors"
	"sync"
	"testing"
)

// failingStore fails the reads it is told to and otherwise answers from the
// embedded fake. Get honours its context, as the PostgreSQL store does.
type failingStore struct {
	*fakeStore
	mu       sync.Mutex
	failNext int
}

func (s *failingStore) Get(ctx context.Context) (Settings, error) {
	if err := ctx.Err(); err != nil {
		return Settings{}, err
	}
	s.mu.Lock()
	fail := s.failNext > 0
	if fail {
		s.failNext--
	}
	s.mu.Unlock()
	if fail {
		return Settings{}, errors.New("read failed")
	}
	return s.fakeStore.Get(ctx)
}

// A failed read is not cached: maintenance mode is back on the next request.
func TestResolver_ReadFailureIsNotCached(t *testing.T) {
	st := &failingStore{fakeStore: &fakeStore{maint: true}, failNext: 1}
	r := NewWithStore("Cfg", st)
	_, _ = r.Maintenance(context.Background())
	if on, _ := r.Maintenance(context.Background()); !on {
		t.Fatal("maintenance stayed off after one failed read")
	}
}

// A request that went away does not decide what the next one sees: the load
// does not run on the request's cancellation.
func TestResolver_CancelledRequestStillLoads(t *testing.T) {
	st := &failingStore{fakeStore: &fakeStore{maint: true}}
	r := NewWithStore("Cfg", st)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if on, _ := r.Maintenance(ctx); !on {
		t.Fatal("a cancelled request read maintenance as off")
	}
}

// blockingStore holds a read until released, so a read can be made to finish
// after an Invalidate that happened while it ran.
type blockingStore struct {
	*fakeStore
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingStore) Get(ctx context.Context) (Settings, error) {
	got, err := s.fakeStore.Get(ctx)
	s.once.Do(func() {
		close(s.started)
		<-s.release
	})
	return got, err
}

// A read that began before an Invalidate does not overwrite the cache with
// the value it read.
func TestResolver_StaleReadDoesNotOverwriteInvalidate(t *testing.T) {
	st := &blockingStore{fakeStore: &fakeStore{maint: false}, started: make(chan struct{}), release: make(chan struct{})}
	r := NewWithStore("Cfg", st)
	done := make(chan struct{})
	go func() {
		_, _ = r.Maintenance(context.Background())
		close(done)
	}()
	<-st.started
	st.maint = true
	r.Invalidate()
	close(st.release)
	<-done
	if on, _ := r.Maintenance(context.Background()); !on {
		t.Fatal("a read from before the change overwrote it")
	}
}
