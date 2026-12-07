// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package trustd

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"google.golang.org/grpc"
)

const (
	listenMinBackoff = 200 * time.Millisecond
	listenMaxBackoff = 10 * time.Second
)

// grpcServer is the part of the gRPC server used by the listener set.
type grpcServer interface {
	Serve(net.Listener) error
}

// listenerSet keeps the set of listeners of a single gRPC server in sync with the list of addresses.
//
// Each address has its own listener, which is opened as soon as possible: if the address can't be bound
// (e.g. it is gone already, or not assigned yet), opening is retried with a backoff,
// and it never affects the listeners of the other addresses.
type listenerSet struct {
	server grpcServer
	// listen opens a listener on the address.
	listen func(ctx context.Context, address string) (net.Listener, error)
	logf   func(format string, args ...any)

	minBackoff, maxBackoff time.Duration

	// entries is accessed only by Reconcile and Close, which must not be called concurrently.
	entries map[string]context.CancelFunc
	ctx     context.Context //nolint:containedctx
	wg      sync.WaitGroup
}

func newListenerSet(
	ctx context.Context,
	server grpcServer,
	listen func(ctx context.Context, address string) (net.Listener, error),
	logf func(format string, args ...any),
) *listenerSet {
	return &listenerSet{
		server:     server,
		listen:     listen,
		logf:       logf,
		minBackoff: listenMinBackoff,
		maxBackoff: listenMaxBackoff,
		entries:    map[string]context.CancelFunc{},
		ctx:        ctx,
	}
}

// Reconcile opens listeners for the new addresses, and closes the listeners of the addresses which are gone.
//
// Listeners of the addresses which are present in both the old and the new list are left untouched,
// and the connections accepted by the closed listeners are not interrupted.
func (s *listenerSet) Reconcile(addresses []string) {
	desired := make(map[string]struct{}, len(addresses))

	for _, address := range addresses {
		desired[address] = struct{}{}
	}

	for address, cancel := range s.entries {
		if _, ok := desired[address]; !ok {
			s.logf("stop listening on %s", address)

			cancel()
			delete(s.entries, address)
		}
	}

	// iterate over the slice to start the listeners in the order of the list
	for _, address := range addresses {
		if _, ok := s.entries[address]; ok {
			continue
		}

		ctx, cancel := context.WithCancel(s.ctx)
		s.entries[address] = cancel

		s.wg.Go(func() { s.serveAddress(ctx, address) })
	}
}

// Close closes all the listeners and waits for them to stop.
func (s *listenerSet) Close() {
	for address, cancel := range s.entries {
		cancel()
		delete(s.entries, address)
	}

	s.wg.Wait()
}

func (s *listenerSet) serveAddress(ctx context.Context, address string) {
	var (
		backoff = s.minBackoff
		lastErr string
	)

	for {
		listener, err := s.listen(ctx, address)

		switch {
		case err == nil:
			lastErr = ""
			backoff = s.minBackoff

			s.logf("listening on %s", listener.Addr())

			stop := context.AfterFunc(ctx, func() { listener.Close() }) //nolint:errcheck

			// Serve returns nil if the server was stopped, an error otherwise
			// (including the case when the listener was closed because the address is gone)
			err = s.server.Serve(listener)

			stop()

			if ctx.Err() != nil || err == nil || errors.Is(err, grpc.ErrServerStopped) {
				return
			}

			s.logf("serving on %s failed: %s", address, err)
		case ctx.Err() != nil:
			return
		case err.Error() != lastErr:
			// don't repeat the same error on each retry
			lastErr = err.Error()

			s.logf("failed to listen on %s, will retry: %s", address, err)
		}

		timer := time.NewTimer(backoff)

		select {
		case <-ctx.Done():
			timer.Stop()

			return
		case <-timer.C:
		}

		backoff = min(backoff*2, s.maxBackoff)
	}
}
