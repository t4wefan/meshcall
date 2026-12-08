package router

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// ClusterStore is the shared store a Router cluster keeps what every node must
// agree on in (docs/router.md → Router cluster): membership and the instance
// directory, each entry attached to the lease of the node that wrote it so a
// dead node's entries expire. etcd in production (NewEtcdStore), in memory
// for tests and for several nodes embedded in one process (NewMemoryStore).
//
// Every method returns ErrStoreUnavailable (possibly wrapped) when the store
// cannot be reached; the cluster then degrades as documented instead of
// failing open or closed by accident.
type ClusterStore interface {
	// Grant creates a lease that expires after ttl without KeepAlive.
	Grant(ctx context.Context, ttl time.Duration) (int64, error)
	// KeepAlive renews a lease; ErrLeaseLost once it has expired.
	KeepAlive(ctx context.Context, lease int64) error
	// Revoke ends a lease and deletes every key attached to it at once.
	Revoke(ctx context.Context, lease int64) error
	// Create writes key under lease only if it does not exist.
	Create(ctx context.Context, key string, value []byte, lease int64) (bool, error)
	// Update overwrites key only while it is still attached to lease.
	Update(ctx context.Context, key string, value []byte, lease int64) (bool, error)
	// Delete removes key only while it is still attached to lease, so a node
	// never deletes an entry another node has since taken over.
	Delete(ctx context.Context, key string, lease int64) (bool, error)
	// Put writes key without a lease, for shared state that survives node loss.
	Put(ctx context.Context, key string, value []byte) error
	// PutIfExists overwrites key only if it already exists, so an update cannot
	// resurrect a concurrently deleted key.
	PutIfExists(ctx context.Context, key string, value []byte) (bool, error)
	// CompareAndPut overwrites key only if it currently exists with value expected.
	CompareAndPut(ctx context.Context, key string, expected, value []byte) (bool, error)
	// Get reads a single key's current value.
	Get(ctx context.Context, key string) ([]byte, bool, error)
	// DeleteKey removes an unleased key.
	DeleteKey(ctx context.Context, key string) error
	// List returns every key under prefix and the store revision it reflects.
	List(ctx context.Context, prefix string) ([]StoreKV, int64, error)
	// Watch streams changes under prefix after revision after. The channel
	// closes after a batch carrying Err (store lost, history compacted); the
	// caller lists again and watches from there.
	Watch(ctx context.Context, prefix string, after int64) <-chan StoreWatch
	Close() error
}

type StoreKV struct {
	Key   string
	Value []byte
}

type StoreEvent struct {
	Delete bool
	Key    string
	Value  []byte
}

// StoreWatch is the events of one or more revisions, never part of one.
type StoreWatch struct {
	Revision int64
	Events   []StoreEvent
	Err      error
}

var (
	ErrStoreUnavailable = errors.New("cluster store unavailable")
	ErrLeaseLost        = errors.New("cluster store lease lost")
)

// MemoryStore is a ClusterStore held in this process. Leases expire on their
// own; SetAvailable(false) simulates an outage (operations fail, watches end,
// leases neither expire nor renew, as with etcd, whose leader extends leases
// when it comes back).
type MemoryStore struct {
	mu        sync.Mutex
	available bool
	closed    bool
	revision  int64
	nextLease int64
	keys      map[string]memoryKey
	leases    map[int64]*memoryLease
	history   []StoreWatch
	watchers  map[*memoryWatcher]struct{}
	stop      chan struct{}
}

type memoryKey struct {
	value []byte
	lease int64
}

type memoryLease struct {
	ttl     time.Duration
	expires time.Time
}

type memoryWatcher struct {
	prefix string
	ch     chan StoreWatch
}

const memoryHistory = 10000

func NewMemoryStore() *MemoryStore {
	s := &MemoryStore{
		available: true, keys: make(map[string]memoryKey), leases: make(map[int64]*memoryLease),
		watchers: make(map[*memoryWatcher]struct{}), stop: make(chan struct{}),
	}
	go s.expireLoop()
	return s
}

// SetAvailable starts or ends a simulated outage.
func (s *MemoryStore) SetAvailable(available bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.available == available {
		return
	}
	s.available = available
	if !available {
		for w := range s.watchers {
			s.endWatch(w, ErrStoreUnavailable)
		}
		return
	}
	now := time.Now()
	for _, l := range s.leases {
		l.expires = now.Add(l.ttl)
	}
}

// ExpireLease ends a lease as if its holder had stopped renewing it.
func (s *MemoryStore) ExpireLease(lease int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revokeLocked(lease)
}

func (s *MemoryStore) expireLoop() {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case now := <-ticker.C:
			s.mu.Lock()
			if s.available {
				for id, l := range s.leases {
					if now.After(l.expires) {
						s.revokeLocked(id)
					}
				}
			}
			s.mu.Unlock()
		}
	}
}

func (s *MemoryStore) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return errors.Join(ErrStoreUnavailable, err)
	}
	if !s.available || s.closed {
		return ErrStoreUnavailable
	}
	return nil
}

func (s *MemoryStore) Grant(ctx context.Context, ttl time.Duration) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return 0, err
	}
	s.nextLease++
	s.leases[s.nextLease] = &memoryLease{ttl: ttl, expires: time.Now().Add(ttl)}
	return s.nextLease, nil
}

func (s *MemoryStore) KeepAlive(ctx context.Context, lease int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return err
	}
	l := s.leases[lease]
	if l == nil {
		return ErrLeaseLost
	}
	l.expires = time.Now().Add(l.ttl)
	return nil
}

func (s *MemoryStore) Revoke(ctx context.Context, lease int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return err
	}
	s.revokeLocked(lease)
	return nil
}

func (s *MemoryStore) revokeLocked(lease int64) {
	if s.leases[lease] == nil {
		return
	}
	delete(s.leases, lease)
	var events []StoreEvent
	for key, k := range s.keys {
		if k.lease == lease {
			delete(s.keys, key)
			events = append(events, StoreEvent{Delete: true, Key: key})
		}
	}
	s.commit(events)
}

func (s *MemoryStore) Create(ctx context.Context, key string, value []byte, lease int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return false, err
	}
	if _, exists := s.keys[key]; exists {
		return false, nil
	}
	if lease != 0 && s.leases[lease] == nil {
		return false, ErrLeaseLost
	}
	s.put(key, value, lease)
	return true, nil
}

func (s *MemoryStore) Update(ctx context.Context, key string, value []byte, lease int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return false, err
	}
	if k, exists := s.keys[key]; !exists || k.lease != lease {
		return false, nil
	}
	s.put(key, value, lease)
	return true, nil
}

func (s *MemoryStore) put(key string, value []byte, lease int64) {
	value = append([]byte(nil), value...)
	s.keys[key] = memoryKey{value: value, lease: lease}
	s.commit([]StoreEvent{{Key: key, Value: value}})
}

func (s *MemoryStore) Delete(ctx context.Context, key string, lease int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return false, err
	}
	if k, exists := s.keys[key]; !exists || k.lease != lease {
		return false, nil
	}
	delete(s.keys, key)
	s.commit([]StoreEvent{{Delete: true, Key: key}})
	return true, nil
}

func (s *MemoryStore) Put(ctx context.Context, key string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return err
	}
	s.put(key, value, 0)
	return nil
}

func (s *MemoryStore) PutIfExists(ctx context.Context, key string, value []byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return false, err
	}
	k, exists := s.keys[key]
	if !exists {
		return false, nil
	}
	s.put(key, value, k.lease)
	return true, nil
}

func (s *MemoryStore) CompareAndPut(ctx context.Context, key string, expected, value []byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return false, err
	}
	k, exists := s.keys[key]
	if !exists || !bytes.Equal(k.value, expected) {
		return false, nil
	}
	s.put(key, value, k.lease)
	return true, nil
}

func (s *MemoryStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return nil, false, err
	}
	k, exists := s.keys[key]
	if !exists {
		return nil, false, nil
	}
	return append([]byte(nil), k.value...), true, nil
}

func (s *MemoryStore) DeleteKey(ctx context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return err
	}
	if _, exists := s.keys[key]; !exists {
		return nil
	}
	delete(s.keys, key)
	s.commit([]StoreEvent{{Delete: true, Key: key}})
	return nil
}

func (s *MemoryStore) List(ctx context.Context, prefix string) ([]StoreKV, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return nil, 0, err
	}
	var out []StoreKV
	for key, k := range s.keys {
		if strings.HasPrefix(key, prefix) {
			out = append(out, StoreKV{Key: key, Value: k.value})
		}
	}
	return out, s.revision, nil
}

// commit records one revision and delivers it. Called under s.mu.
func (s *MemoryStore) commit(events []StoreEvent) {
	if len(events) == 0 {
		return
	}
	s.revision++
	batch := StoreWatch{Revision: s.revision, Events: events}
	s.history = append(s.history, batch)
	if len(s.history) > memoryHistory {
		s.history = s.history[len(s.history)-memoryHistory:]
	}
	for w := range s.watchers {
		s.deliver(w, batch)
	}
}

func (s *MemoryStore) deliver(w *memoryWatcher, batch StoreWatch) {
	var events []StoreEvent
	for _, e := range batch.Events {
		if strings.HasPrefix(e.Key, w.prefix) {
			events = append(events, e)
		}
	}
	if len(events) == 0 {
		return
	}
	select {
	case w.ch <- StoreWatch{Revision: batch.Revision, Events: events}:
	default:
		// A watcher that falls this far behind lists again.
		s.endWatch(w, errors.New("cluster store watch fell behind"))
	}
}

func (s *MemoryStore) endWatch(w *memoryWatcher, err error) {
	if _, ok := s.watchers[w]; !ok {
		return
	}
	delete(s.watchers, w)
	// The buffer may be full; the error must still arrive, so make room.
	select {
	case w.ch <- StoreWatch{Err: err}:
	default:
		select {
		case <-w.ch:
		default:
		}
		w.ch <- StoreWatch{Err: err}
	}
	close(w.ch)
}

func (s *MemoryStore) Watch(ctx context.Context, prefix string, after int64) <-chan StoreWatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := &memoryWatcher{prefix: prefix, ch: make(chan StoreWatch, 1024)}
	s.watchers[w] = struct{}{}
	if err := s.check(ctx); err != nil {
		s.endWatch(w, err)
		return w.ch
	}
	if len(s.history) > 0 && after < s.history[0].Revision-1 {
		s.endWatch(w, errors.New("cluster store history compacted"))
		return w.ch
	}
	for _, batch := range s.history {
		if batch.Revision > after {
			s.deliver(w, batch)
		}
	}
	go func() {
		select {
		case <-ctx.Done():
		case <-s.stop:
		}
		s.mu.Lock()
		s.endWatch(w, errors.Join(ErrStoreUnavailable, context.Canceled))
		s.mu.Unlock()
	}()
	return w.ch
}

func (s *MemoryStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.stop)
	}
	return nil
}
