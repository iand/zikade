package zikade

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	ds "github.com/ipfs/go-datastore"
	dsq "github.com/ipfs/go-datastore/query"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/probe-lab/zikade/internal/kadtest"
)

var devnull = slog.New(slog.NewTextHandler(io.Discard, nil))

func newBackendProvider(t testing.TB, cfg *ProvidersBackendConfig) *ProvidersBackend {
	h := newTestHost(t, libp2p.NoListenAddrs)

	dstore, err := InMemoryDatastore()
	require.NoError(t, err)

	t.Cleanup(func() {
		if err = dstore.Close(); err != nil {
			t.Logf("closing datastore: %s", err)
		}

		if err = h.Close(); err != nil {
			t.Logf("closing host: %s", err)
		}
	})

	b, err := NewBackendProvider(h.Peerstore(), dstore, cfg)
	require.NoError(t, err)

	return b
}

func TestProvidersBackend_GarbageCollection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// the datastore's pool drain goroutine finishes shutting down on a timer of its
		// own, so the bubble needs a last tick of fake time once it has been closed.
		// Cleanups run last-registered-first.
		t.Cleanup(func() { time.Sleep(2 * time.Second) })

		cfg, err := DefaultProviderBackendConfig()
		require.NoError(t, err)

		cfg.Logger = devnull

		b := newBackendProvider(t, cfg)

		// start the garbage collection process
		b.StartGarbageCollection()
		t.Cleanup(func() { b.StopGarbageCollection() })

		// write random record to datastore and peerstore
		ctx := context.Background()
		p := newAddrInfo(t)

		// write to datastore
		dsKey := newDatastoreKey(namespaceProviders, "random-key", string(p.ID))
		rec := expiryRecord{expiry: time.Now()}
		err = b.datastore.Put(ctx, dsKey, rec.MarshalBinary())
		require.NoError(t, err)

		// write to peerstore
		b.addrBook.AddAddrs(p.ID, p.Addrs, time.Hour)

		// advance clock half the validity time and check if record is still there
		time.Sleep(cfg.ProvideValidity / 2)

		// we expect the record to still be there after half the ProvideValidity
		_, err = b.datastore.Get(ctx, dsKey)
		require.NoError(t, err)

		// advance clock another time and check if the record was GC'd now
		time.Sleep(cfg.ProvideValidity + cfg.GCInterval)

		// we expect the record to be GC'd now
		val, err := b.datastore.Get(ctx, dsKey)
		assert.ErrorIs(t, err, ds.ErrNotFound)
		assert.Nil(t, val)
	})
}

func TestProvidersBackend_GarbageCollection_lifecycle_thread_safe(t *testing.T) {
	cfg, err := DefaultProviderBackendConfig()
	require.NoError(t, err)

	cfg.Logger = devnull

	b := newBackendProvider(t, cfg)

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			b.StartGarbageCollection()
		}
	})

	wg.Go(func() {
		for range 100 {
			b.StopGarbageCollection()
		}
	})
	wg.Wait()

	b.StopGarbageCollection()

	assert.Nil(t, b.gcCancel)
	assert.Nil(t, b.gcDone)
}

func TestProvidersBackend_Validate(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	b := newBackendProvider(t, nil)

	pid := newPeerID(t)
	peer1 := peer.AddrInfo{ID: pid, Addrs: make([]multiaddr.Multiaddr, 0)}
	peer2 := peer.AddrInfo{ID: pid, Addrs: make([]multiaddr.Multiaddr, 1)}
	peer3 := peer.AddrInfo{ID: pid, Addrs: make([]multiaddr.Multiaddr, 2)}

	t.Run("no values", func(t *testing.T) {
		idx, err := b.Validate(ctx, "some-key")
		assert.Error(t, err)
		assert.Equal(t, -1, idx)
	})

	t.Run("nil value", func(t *testing.T) {
		idx, err := b.Validate(ctx, "some-key", nil)
		assert.Error(t, err)
		assert.Equal(t, -1, idx)
	})

	t.Run("nil values", func(t *testing.T) {
		idx, err := b.Validate(ctx, "some-key", nil, nil)
		assert.Error(t, err)
		assert.Equal(t, -1, idx)
	})

	t.Run("single valid value", func(t *testing.T) {
		idx, err := b.Validate(ctx, "some-key", peer1)
		assert.NoError(t, err)
		assert.Equal(t, 0, idx)
	})

	t.Run("increasing better values", func(t *testing.T) {
		idx, err := b.Validate(ctx, "some-key", peer1, peer2, peer3)
		assert.NoError(t, err)
		assert.Equal(t, 2, idx)
	})

	t.Run("mixed better values", func(t *testing.T) {
		idx, err := b.Validate(ctx, "some-key", peer1, peer3, peer2)
		assert.NoError(t, err)
		assert.Equal(t, 1, idx)
	})

	t.Run("mixed invalid values", func(t *testing.T) {
		idx, err := b.Validate(ctx, "some-key", peer1, nil, peer2, nil)
		assert.NoError(t, err)
		assert.Equal(t, 2, idx)
	})

	t.Run("identically good values", func(t *testing.T) {
		idx, err := b.Validate(ctx, "some-key", peer1, peer1)
		assert.NoError(t, err)
		assert.Equal(t, 0, idx)
	})
}

// TestProvidersBackend_concurrent_stores_cached checks that concurrent stores for a cached key all
// appear in the next fetch.
func TestProvidersBackend_concurrent_stores_cached(t *testing.T) {
	ctx := context.Background()
	b := newBackendProvider(t, nil)

	key := string(newRandomContent(t).Hash())
	want := []peer.ID{newPeerID(t)}

	// the first store and fetch put the key in the cache
	_, err := b.Store(ctx, key, peer.AddrInfo{ID: want[0]})
	require.NoError(t, err)
	_, err = b.Fetch(ctx, key)
	require.NoError(t, err)

	for range 49 {
		want = append(want, newPeerID(t))
	}

	var wg sync.WaitGroup
	for _, id := range want[1:] {
		wg.Go(func() {
			_, err := b.Store(ctx, key, peer.AddrInfo{ID: id})
			assert.NoError(t, err)
		})
	}
	wg.Wait()

	assert.ElementsMatch(t, want, fetchedProviders(t, b, key))
}

// TestProvidersBackend_store_during_fetch checks that a provider stored while a fetch is reading the
// datastore appears in the next fetch.
func TestProvidersBackend_store_during_fetch(t *testing.T) {
	ctx := context.Background()

	h := newTestHost(t, libp2p.NoListenAddrs)
	t.Cleanup(func() { assert.NoError(t, h.Close()) })
	inner, err := InMemoryDatastore()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, inner.Close()) })

	dstore := &pausingDatastore{Datastore: inner, queried: make(chan struct{}), release: make(chan struct{})}
	b, err := NewBackendProvider(h.Peerstore(), dstore, nil)
	require.NoError(t, err)

	key := string(newRandomContent(t).Hash())
	first := peer.AddrInfo{ID: newPeerID(t)}
	second := peer.AddrInfo{ID: newPeerID(t)}

	_, err = b.Store(ctx, key, first)
	require.NoError(t, err)

	// the fetch reads the datastore, which holds only the first provider, then pauses
	dstore.pause.Store(true)
	fetched := make(chan error, 1)
	go func() {
		_, err := b.Fetch(ctx, key)
		fetched <- err
	}()
	<-dstore.queried
	dstore.pause.Store(false)

	// the second provider is stored before the fetch finishes
	_, err = b.Store(ctx, key, second)
	require.NoError(t, err)
	close(dstore.release)
	require.NoError(t, <-fetched)

	assert.ElementsMatch(t, []peer.ID{first.ID, second.ID}, fetchedProviders(t, b, key))
}

// pausingDatastore is a datastore whose queries, while pause is set, read their results and then
// wait for release.
type pausingDatastore struct {
	ds.Datastore
	pause   atomic.Bool
	queried chan struct{}
	release chan struct{}
}

func (p *pausingDatastore) Query(ctx context.Context, q dsq.Query) (dsq.Results, error) {
	res, err := p.Datastore.Query(ctx, q)
	if err != nil || !p.pause.Load() {
		return res, err
	}
	entries, err := res.Rest()
	if err != nil {
		return nil, err
	}
	p.queried <- struct{}{}
	<-p.release
	return dsq.ResultsWithEntries(q, entries), nil
}

// fetchedProviders returns the ids of the providers that a fetch of key returns.
func fetchedProviders(t *testing.T, b *ProvidersBackend, key string) []peer.ID {
	t.Helper()
	fetched, err := b.Fetch(context.Background(), key)
	require.NoError(t, err)
	set, ok := fetched.(*providerSet)
	require.True(t, ok, "fetched value is %T, want *providerSet", fetched)

	var ids []peer.ID
	for _, p := range set.providers {
		ids = append(ids, p.ID)
	}
	return ids
}

func TestProvidersBackend_Fetch_after_store_includes_new_provider(t *testing.T) {
	ctx := context.Background()
	b := newBackendProvider(t, nil)

	key := string(newRandomContent(t).Hash())
	first := peer.AddrInfo{ID: newPeerID(t)}
	second := peer.AddrInfo{ID: newPeerID(t)}

	_, err := b.Store(ctx, key, first)
	require.NoError(t, err)

	// The first fetch reads the datastore and caches the set.
	_, err = b.Fetch(ctx, key)
	require.NoError(t, err)

	_, err = b.Store(ctx, key, second)
	require.NoError(t, err)

	// The store removed the cached set, so the second fetch reads the datastore again.
	fetched, err := b.Fetch(ctx, key)
	require.NoError(t, err)

	set, ok := fetched.(*providerSet)
	require.True(t, ok, "fetched value is %T, want *providerSet", fetched)

	var ids []peer.ID
	for _, p := range set.providers {
		ids = append(ids, p.ID)
	}
	assert.ElementsMatch(t, []peer.ID{first.ID, second.ID}, ids)
}
