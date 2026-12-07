// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package trustd

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeAddr string

func (a fakeAddr) Network() string { return "tcp" }
func (a fakeAddr) String() string  { return string(a) }

// fakeListener blocks in Accept until closed.
type fakeListener struct {
	addr   string
	closed chan struct{}
	once   sync.Once
}

func (l *fakeListener) Accept() (net.Conn, error) {
	<-l.closed

	return nil, net.ErrClosed
}

func (l *fakeListener) Close() error {
	l.once.Do(func() { close(l.closed) })

	return nil
}

func (l *fakeListener) Addr() net.Addr { return fakeAddr(l.addr) }

func (l *fakeListener) isClosed() bool {
	select {
	case <-l.closed:
		return true
	default:
		return false
	}
}

// fakeServer serves each listener until it is closed, as gRPC server does.
type fakeServer struct{}

func (fakeServer) Serve(l net.Listener) error {
	_, err := l.Accept()

	return err
}

type fakeNet struct {
	mu        sync.Mutex
	failures  map[string]int // remaining number of failures per address
	listeners map[string][]*fakeListener
	attempts  map[string]int
}

func newFakeNet() *fakeNet {
	return &fakeNet{
		failures:  map[string]int{},
		listeners: map[string][]*fakeListener{},
		attempts:  map[string]int{},
	}
}

func (f *fakeNet) listen(_ context.Context, address string) (net.Listener, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.attempts[address]++

	if f.failures[address] > 0 {
		f.failures[address]--

		return nil, errors.New("cannot assign requested address")
	}

	l := &fakeListener{addr: address, closed: make(chan struct{})}
	f.listeners[address] = append(f.listeners[address], l)

	return l, nil
}

// open returns the number of listeners ever opened and whether the latest one is still open.
func (f *fakeNet) open(address string) (opened int, active bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	ls := f.listeners[address]
	if len(ls) == 0 {
		return 0, false
	}

	return len(ls), !ls[len(ls)-1].isClosed()
}

func (f *fakeNet) attemptsFor(address string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.attempts[address]
}

func newTestSet(t *testing.T, fn *fakeNet) *listenerSet {
	t.Helper()

	set := newListenerSet(t.Context(), fakeServer{}, fn.listen, t.Logf)
	set.minBackoff = time.Millisecond
	set.maxBackoff = 5 * time.Millisecond

	t.Cleanup(set.Close)

	return set
}

func TestListenerSetReconcile(t *testing.T) {
	t.Parallel()

	fn := newFakeNet()
	set := newTestSet(t, fn)

	set.Reconcile([]string{"127.0.0.1", "10.0.0.2"})

	require.Eventually(t, func() bool {
		_, a := fn.open("127.0.0.1")
		_, b := fn.open("10.0.0.2")

		return a && b
	}, 5*time.Second, time.Millisecond)

	// an address is replaced: the unchanged one is not reopened, the removed one is closed
	set.Reconcile([]string{"127.0.0.1", "2001:db8::2"})

	require.Eventually(t, func() bool {
		_, removed := fn.open("10.0.0.2")
		_, added := fn.open("2001:db8::2")

		return !removed && added
	}, 5*time.Second, time.Millisecond)

	opened, active := fn.open("127.0.0.1")
	assert.Equal(t, 1, opened, "unchanged address must keep its listener")
	assert.True(t, active)

	// the same list again is a no-op
	set.Reconcile([]string{"127.0.0.1", "2001:db8::2"})
	set.Reconcile([]string{"127.0.0.1", "2001:db8::2", "127.0.0.1"})

	opened, _ = fn.open("2001:db8::2")
	assert.Equal(t, 1, opened)
}

func TestListenerSetRetriesOnlyFailedAddress(t *testing.T) {
	t.Parallel()

	fn := newFakeNet()
	fn.failures["10.0.0.2"] = 3

	set := newTestSet(t, fn)

	set.Reconcile([]string{"127.0.0.1", "10.0.0.2"})

	// the healthy address is up regardless of the failing one, and the failing one succeeds after the retries
	require.Eventually(t, func() bool {
		_, healthy := fn.open("127.0.0.1")
		_, retried := fn.open("10.0.0.2")

		return healthy && retried
	}, 5*time.Second, time.Millisecond)

	assert.Equal(t, 4, fn.attemptsFor("10.0.0.2"))
	assert.Equal(t, 1, fn.attemptsFor("127.0.0.1"))
}

func TestListenerSetStopsRetryingRemovedAddress(t *testing.T) {
	t.Parallel()

	fn := newFakeNet()
	fn.failures["10.0.0.2"] = 1 << 30

	set := newTestSet(t, fn)

	set.Reconcile([]string{"10.0.0.2"})

	require.Eventually(t, func() bool { return fn.attemptsFor("10.0.0.2") >= 2 }, 5*time.Second, time.Millisecond)

	set.Reconcile(nil)
	set.wg.Wait()

	attempts := fn.attemptsFor("10.0.0.2")

	time.Sleep(20 * time.Millisecond)

	assert.Equal(t, attempts, fn.attemptsFor("10.0.0.2"), "retries must stop once the address is removed")
}

func TestListenerSetClose(t *testing.T) {
	t.Parallel()

	fn := newFakeNet()
	set := newTestSet(t, fn)

	set.Reconcile([]string{"127.0.0.1", "10.0.0.2"})

	require.Eventually(t, func() bool {
		_, a := fn.open("127.0.0.1")
		_, b := fn.open("10.0.0.2")

		return a && b
	}, 5*time.Second, time.Millisecond)

	set.Close()

	for _, address := range []string{"127.0.0.1", "10.0.0.2"} {
		_, active := fn.open(address)
		assert.False(t, active, address)
	}
}

func TestListenerSetReopensAfterServeFailure(t *testing.T) {
	t.Parallel()

	fn := newFakeNet()
	set := newTestSet(t, fn)

	set.Reconcile([]string{"127.0.0.1"})

	require.Eventually(t, func() bool {
		_, active := fn.open("127.0.0.1")

		return active
	}, 5*time.Second, time.Millisecond)

	// the listener dies on its own (not removed from the list): it is opened again
	fn.mu.Lock()
	first := fn.listeners["127.0.0.1"][0]
	fn.mu.Unlock()

	first.Close() //nolint:errcheck

	require.Eventually(t, func() bool {
		opened, active := fn.open("127.0.0.1")

		return opened == 2 && active
	}, 5*time.Second, time.Millisecond)
}
