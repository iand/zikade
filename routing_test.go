package zikade

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ipfs/boxo/ipns"
	"github.com/ipfs/boxo/path"
	"github.com/ipfs/go-cid"
	"github.com/ipfs/go-datastore/failstore"
	"github.com/ipfs/go-libdht/kad/key/bitstr"
	recpb "github.com/libp2p/go-libp2p-record/pb"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/routing"
	mh "github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"google.golang.org/protobuf/proto"

	"github.com/iand/xorbie"
	"github.com/probe-lab/zikade/internal/kadtest"
	"github.com/probe-lab/zikade/kadt"
	"github.com/probe-lab/zikade/pb"
)

// newRandomContent reads 1024 bytes from crypto/rand and builds a content struct.
func newRandomContent(t testing.TB) cid.Cid {
	raw := make([]byte, 1024)
	_, err := rand.Read(raw)
	require.NoError(t, err)

	hash := sha256.New()
	hash.Write(raw)

	mhash, err := mh.Encode(hash.Sum(nil), mh.SHA2_256)
	require.NoError(t, err)

	return cid.NewCidV0(mhash)
}

func makePkKeyValue(t testing.TB) (string, []byte) {
	t.Helper()

	_, pub, _ := crypto.GenerateEd25519Key(rng)
	v, err := crypto.MarshalPublicKey(pub)
	require.NoError(t, err)

	id, err := peer.IDFromPublicKey(pub)
	require.NoError(t, err)

	return routing.KeyForPublicKey(id), v
}

func makeIPNSKeyValue(t testing.TB, priv crypto.PrivKey, seq uint64, ttl time.Duration) (string, []byte) {
	t.Helper()

	testPath, err := path.NewPath("/ipfs/bafkqac3jobxhgidsn5rww4yk")
	require.NoError(t, err)

	rec, err := ipns.NewRecord(priv, testPath, seq, time.Now().Add(ttl), ttl)
	require.NoError(t, err)

	remote, err := peer.IDFromPublicKey(priv.GetPublic())
	require.NoError(t, err)

	data, err := ipns.MarshalRecord(rec)
	require.NoError(t, err)

	return string(ipns.NameFromPeer(remote).RoutingKey()), data
}

func TestDHT_FindPeer_happy_path(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	top := NewTopology(t)
	d1 := top.AddServer(nil)
	d2 := top.AddServer(nil)
	d3 := top.AddServer(nil)
	d4 := top.AddServer(nil)
	top.ConnectChain(ctx, d1, d2, d3, d4)

	addrInfo, err := d1.FindPeer(ctx, d4.host.ID())
	require.NoError(t, err)
	assert.Equal(t, d4.host.ID(), addrInfo.ID)
}

func TestDHT_FindPeer_not_found(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	top := NewTopology(t)
	d1 := top.AddServer(nil)
	d2 := top.AddServer(nil)
	d3 := top.AddServer(nil)
	d4 := top.AddServer(nil)
	top.ConnectChain(ctx, d1, d2, d3)

	_, err := d1.FindPeer(ctx, d4.host.ID())
	assert.Error(t, err)
}

// TestDHTFindPeerAfterClose checks that a lookup on a closed DHT fails at once with the
// coordinator's closed error rather than waiting for its context to end.
func TestDHTFindPeerAfterClose(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	top := NewTopology(t)
	d1 := top.AddServer(nil)
	d2 := top.AddServer(nil)
	top.ConnectChain(ctx, d1, d2)

	require.NoError(t, d1.Close())

	_, err := d1.FindPeer(ctx, newPeerID(t))
	require.ErrorIs(t, err, xorbie.ErrClosed)
}

func TestDHT_FindPeer_already_connected(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	top := NewTopology(t)
	d1 := top.AddServer(nil)
	d2 := top.AddServer(nil)
	d3 := top.AddServer(nil)
	d4 := top.AddServer(nil)
	top.ConnectChain(ctx, d1, d2, d3)

	err := d1.host.Connect(ctx, peer.AddrInfo{
		ID:    d4.host.ID(),
		Addrs: d4.host.Addrs(),
	})
	require.NoError(t, err)

	_, err = d1.FindPeer(ctx, d4.host.ID())
	assert.NoError(t, err)
}

func TestDHT_PutValue_happy_path(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := kadtest.CtxBubble(t)

		top := NewBubbleTopology(t)
		d1 := top.AddServer(nil)
		d2 := top.AddServer(nil)

		top.ConnectChain(ctx, d1, d2)

		k, v := makePkKeyValue(t)

		err := d1.PutValue(ctx, k, v)
		require.NoError(t, err)

		// putting data to a remote peer is an asynchronous operation. Even after
		// PutValue returns, and although we have closed the stream on our end, an
		// acknowledgement that the other peer has received the data is not
		// guaranteed. The data will be flushed at this point, but the remote might
		// not have handled it yet. Waiting for the bubble to settle is exactly the
		// condition the test needs.
		synctest.Wait()

		val, err := d2.GetValue(ctx, k, routing.Offline)
		require.NoError(t, err)
		require.Equal(t, v, val)
	})
}

func TestDHT_PutValue_local_only(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	top := NewTopology(t)
	d := top.AddServer(nil)

	key, v := makePkKeyValue(t)

	err := d.PutValue(ctx, key, v, routing.Offline)
	require.NoError(t, err)
}

func TestDHT_PutValue_invalid_key(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	top := NewTopology(t)
	d := top.AddClient(nil)

	_, v := makePkKeyValue(t)

	t.Run("unknown namespace", func(t *testing.T) {
		err := d.PutValue(ctx, "/unknown/some_key", v)
		assert.ErrorIs(t, err, routing.ErrNotSupported)
	})

	t.Run("no namespace", func(t *testing.T) {
		err := d.PutValue(ctx, "no namespace", v)
		assert.ErrorContains(t, err, "splitting key")
	})
}

func TestDHT_PutValue_routing_option_returns_error(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	errOption := func(opts *routing.Options) error {
		return fmt.Errorf("some error")
	}

	err := d.PutValue(ctx, "/ipns/some-key", []byte("some value"), errOption)
	assert.ErrorContains(t, err, "routing options")
}

func TestGetValueOnePeer(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	top := NewTopology(t)
	local := top.AddServer(nil)
	remote := top.AddServer(nil)

	// store the value on the remote DHT
	key, v := makePkKeyValue(t)
	err := remote.putValueLocal(ctx, key, v)
	require.NoError(t, err)

	// connect the two DHTs
	top.Connect(ctx, local, remote)

	// ask the local DHT to find the value
	val, err := local.GetValue(ctx, key)
	require.NoError(t, err)

	require.Equal(t, v, val)
}

func TestDHT_Provide_no_providers_backend_registered(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	delete(d.backends, namespaceProviders)
	err := d.Provide(ctx, newRandomContent(t), true)
	assert.ErrorIs(t, err, routing.ErrNotSupported)
}

// TestDHT_Provide_without_providers_backend_leaves_provide_set_empty checks that a DHT without a
// providers backend refuses to provide and does not record the key for reproviding.
func TestDHT_Provide_without_providers_backend_leaves_provide_set_empty(t *testing.T) {
	testCases := []struct {
		name    string
		provide func(d *DHT, ctx context.Context, c cid.Cid) error
	}{
		{
			name:    "Provide",
			provide: func(d *DHT, ctx context.Context, c cid.Cid) error { return d.Provide(ctx, c, true) },
		},
		{
			name:    "ProvideOnce",
			provide: func(d *DHT, ctx context.Context, c cid.Cid) error { return d.ProvideOnce(ctx, c, true) },
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := kadtest.CtxShort(t)
			d := newTestDHT(t)
			require.NotNil(t, d.provideKeys)

			delete(d.backends, namespaceProviders)
			c := newRandomContent(t)

			err := tc.provide(d, ctx, c)
			require.ErrorIs(t, err, routing.ErrNotSupported)

			has, err := d.provideKeys.Has(ctx, kadt.NewKey(c.Hash()))
			require.NoError(t, err)
			assert.False(t, has, "the key was added to the provide set")
		})
	}
}

func TestDHT_ProvideOnce_undefined_cid(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	err := d.ProvideOnce(ctx, cid.Cid{}, true)
	assert.ErrorContains(t, err, "invalid cid")
}

func TestDHT_Provide_undefined_cid(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	err := d.Provide(ctx, cid.Cid{}, true)
	assert.ErrorContains(t, err, "invalid cid")
}

func TestDHT_Provide_erroneous_datastore(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	testErr := fmt.Errorf("some error")

	// construct a datastore that fails for any operation
	memStore, err := InMemoryDatastore()
	require.NoError(t, err)

	dstore := failstore.NewFailstore(memStore, func(s string) error {
		return testErr
	})

	be, err := typedBackend[*ProvidersBackend](d, namespaceProviders)
	require.NoError(t, err)

	be.datastore = dstore

	err = d.Provide(ctx, newRandomContent(t), true)
	assert.ErrorIs(t, err, testErr)
}

func TestDHT_Provide_does_nothing_if_broadcast_is_false(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t) // unconnected DHT

	c := newRandomContent(t)
	err := d.Provide(ctx, c, false)
	assert.NoError(t, err)

	// still stored locally
	be, err := typedBackend[*ProvidersBackend](d, namespaceProviders)
	require.NoError(t, err)
	val, err := be.Fetch(ctx, string(c.Hash()))
	require.NoError(t, err)

	ps, ok := val.(*providerSet)
	require.True(t, ok)
	require.Len(t, ps.providers, 1)
	assert.Equal(t, d.host.ID(), ps.providers[0].ID)
}

func TestDHT_Provide_fails_if_routing_table_is_empty(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	err := d.Provide(ctx, newRandomContent(t), true)
	assert.Error(t, err)
}

func TestDHTProvideAddsToReprovideSet(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	c := newRandomContent(t)
	err := d.Provide(ctx, c, false)
	require.NoError(t, err)

	assert.True(t, reprovideSetContains(d, c), "provided cid missing from the reprovide set")
}

func TestDHTProvideOnceDoesNotAddToReprovideSet(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	c := newRandomContent(t)
	err := d.ProvideOnce(ctx, c, false)
	require.NoError(t, err)

	assert.False(t, reprovideSetContains(d, c), "ProvideOnce added the cid to the reprovide set")
}

func reprovideSetContains(d *DHT, c cid.Cid) bool {
	for k := range d.provideKeys.KeysUnder(bitstr.Key("")) {
		if bytes.Equal(k.MsgKey(), c.Hash()) {
			return true
		}
	}
	return false
}

func TestDHT_FindProvidersAsync_empty_routing_table(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)
	c := newRandomContent(t)

	out := d.FindProvidersAsync(ctx, c, 1)
	kadtest.AssertClosed(t, ctx, out)
}

func TestDHT_FindProvidersAsync_dht_does_not_support_providers(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)
	fillRoutingTable(t, d, 250)

	delete(d.backends, namespaceProviders)

	out := d.FindProvidersAsync(ctx, newRandomContent(t), 1)
	kadtest.AssertClosed(t, ctx, out)
}

func TestDHT_FindProvidersAsync_providers_stored_locally(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)
	fillRoutingTable(t, d, 250)

	c := newRandomContent(t)
	provider := peer.AddrInfo{ID: newPeerID(t)}
	_, err := d.backends[namespaceProviders].Store(ctx, string(c.Hash()), provider)
	require.NoError(t, err)

	out := d.FindProvidersAsync(ctx, c, 1)

	val := kadtest.ReadItem(t, ctx, out)
	assert.Equal(t, provider.ID, val.ID)

	kadtest.AssertClosed(t, ctx, out)
}

func TestDHT_FindProvidersAsync_returns_only_count_from_local_store(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)
	fillRoutingTable(t, d, 250)

	c := newRandomContent(t)

	storedCount := 5
	requestedCount := 3

	// invariant for this test
	assert.Less(t, requestedCount, storedCount)

	for range storedCount {
		provider := peer.AddrInfo{ID: newPeerID(t)}
		_, err := d.backends[namespaceProviders].Store(ctx, string(c.Hash()), provider)
		require.NoError(t, err)
	}

	out := d.FindProvidersAsync(ctx, c, requestedCount)

	returnedCount := 0
LOOP:
	for {
		select {
		case _, more := <-out:
			if !more {
				break LOOP
			}
			returnedCount += 1
		case <-ctx.Done():
			t.Fatal("timeout")
		}
	}
	assert.Equal(t, requestedCount, returnedCount)
}

func TestDHT_FindProvidersAsync_queries_other_peers(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	c := newRandomContent(t)

	top := NewTopology(t)
	d1 := top.AddServer(nil)
	d2 := top.AddServer(nil)
	d3 := top.AddServer(nil)

	top.ConnectChain(ctx, d1, d2, d3)

	provider := peer.AddrInfo{ID: newPeerID(t)}
	_, err := d3.backends[namespaceProviders].Store(ctx, string(c.Hash()), provider)
	require.NoError(t, err)

	out := d1.FindProvidersAsync(ctx, c, 1)

	val := kadtest.ReadItem(t, ctx, out)
	assert.Equal(t, provider.ID, val.ID)

	kadtest.AssertClosed(t, ctx, out)
}

// TestDHT_FindProvidersAsync_unread_cancelled checks that cancelling the context of a provider
// search whose caller reads nothing closes the output channel while a provider found on a remote
// peer is waiting to be sent.
func TestDHT_FindProvidersAsync_unread_cancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := kadtest.CtxBubble(t)

		c := newRandomContent(t)

		top := NewBubbleTopology(t)
		d1 := top.AddServer(nil)
		d2 := top.AddServer(nil)
		top.Connect(ctx, d1, d2)

		_, err := d2.backends[namespaceProviders].Store(ctx, string(c.Hash()), peer.AddrInfo{ID: newPeerID(t)})
		require.NoError(t, err)

		searchCtx, cancel := context.WithCancel(ctx)
		out := d1.FindProvidersAsync(searchCtx, c, 0)

		// the search is now waiting to send the provider to a caller that does not read it
		synctest.Wait()
		cancel()
		synctest.Wait()

		select {
		case p, ok := <-out:
			require.False(t, ok, "search was still waiting to send %s after cancellation", p.ID)
		default:
			t.Fatal("output channel was not closed after cancellation")
		}
	})
}

func TestDHT_FindProvidersAsync_respects_cancelled_context_for_local_query(t *testing.T) {
	// Test strategy:
	// We let d know about providersCount providers for the CID c
	// Then we ask it to find providers but pass it a cancelled context.
	// We assert that we are sending on the channel while also respecting a
	// cancelled context by checking if the number of returned providers is
	// less than the number of providers d knows about. Since it's random
	// which channel gets selected on, providersCount must be a significantly
	// large. This is a statistical test, and we should observe if it's a flaky
	// one.
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	c := newRandomContent(t)

	providersCount := 50
	for range providersCount {
		provider := peer.AddrInfo{ID: newPeerID(t)}
		_, err := d.backends[namespaceProviders].Store(ctx, string(c.Hash()), provider)
		require.NoError(t, err)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	out := d.FindProvidersAsync(cancelledCtx, c, 0)

	returnedCount := 0
LOOP:
	for {
		select {
		case _, more := <-out:
			if !more {
				break LOOP
			}
			returnedCount += 1
		case <-ctx.Done():
			t.Fatal("timeout")
		}
	}
	assert.Less(t, returnedCount, providersCount)
}

func TestDHT_FindProvidersAsync_does_not_return_same_record_twice(t *testing.T) {
	// Test setup:
	// There are two providers in the network for CID c.
	// d1 has information about one provider locally.
	// d2 has information about two providers. One of which is the one d1 knew about.
	// We assert that the locally known provider is only returned once.
	// The query should run until exhaustion.
	ctx := kadtest.CtxShort(t)

	c := newRandomContent(t)

	top := NewTopology(t)
	d1 := top.AddServer(nil)
	d2 := top.AddServer(nil)

	top.Connect(ctx, d1, d2)

	provider1 := peer.AddrInfo{ID: newPeerID(t)}
	provider2 := peer.AddrInfo{ID: newPeerID(t)}

	// store provider1 with d1
	_, err := d1.backends[namespaceProviders].Store(ctx, string(c.Hash()), provider1)
	require.NoError(t, err)

	// store provider1 with d2
	_, err = d2.backends[namespaceProviders].Store(ctx, string(c.Hash()), provider1)
	require.NoError(t, err)

	// store provider2 with d2
	_, err = d2.backends[namespaceProviders].Store(ctx, string(c.Hash()), provider2)
	require.NoError(t, err)

	out := d1.FindProvidersAsync(ctx, c, 0)
	count := 0
LOOP:
	for {
		select {
		case p, more := <-out:
			if !more {
				break LOOP
			}
			count += 1
			assert.True(t, p.ID == provider1.ID || p.ID == provider2.ID)
		case <-ctx.Done():
			t.Fatal("timeout")
		}
	}
	assert.Equal(t, 2, count)
}

func TestDHT_FindProvidersAsync_datastore_error(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	// construct a datastore that fails for any operation
	memStore, err := InMemoryDatastore()
	require.NoError(t, err)

	dstore := failstore.NewFailstore(memStore, func(s string) error {
		return fmt.Errorf("some error")
	})

	be, err := typedBackend[*ProvidersBackend](d, namespaceProviders)
	require.NoError(t, err)

	be.datastore = dstore

	out := d.FindProvidersAsync(ctx, newRandomContent(t), 0)
	kadtest.AssertClosed(t, ctx, out)
}

func TestDHT_FindProvidersAsync_invalid_key(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	out := d.FindProvidersAsync(ctx, cid.Cid{}, 0)
	kadtest.AssertClosed(t, ctx, out)
}

func TestDHT_GetValue_happy_path(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	cfg := DefaultConfig()
	// mocknet addresses are private, so the default filter would discard them
	cfg.AddressFilter = AddrFilterIdentity

	// generate new identity for the peer that issues the request
	priv, _, err := crypto.GenerateEd25519Key(rng)
	require.NoError(t, err)

	_, validValue := makeIPNSKeyValue(t, priv, 1, time.Hour)
	_, worseValue := makeIPNSKeyValue(t, priv, 0, time.Hour)
	key, betterValue := makeIPNSKeyValue(t, priv, 2, time.Hour) // higher sequence number means better value

	top := NewTopology(t)
	d1 := top.AddServer(cfg)
	d2 := top.AddServer(cfg)
	d3 := top.AddServer(cfg)
	d4 := top.AddServer(cfg)
	d5 := top.AddServer(cfg)

	top.ConnectChain(ctx, d1, d2, d3, d4, d5)

	err = d3.putValueLocal(ctx, key, validValue)
	require.NoError(t, err)

	err = d4.putValueLocal(ctx, key, worseValue)
	require.NoError(t, err)

	err = d5.putValueLocal(ctx, key, betterValue)
	require.NoError(t, err)

	val, err := d1.GetValue(ctx, key)
	assert.NoError(t, err)
	assert.Equal(t, betterValue, val)
}

func TestDHT_GetValue_returns_context_error(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	_, err := d.GetValue(cancelledCtx, "/"+namespaceIPNS+"/some-key")
	assert.ErrorIs(t, err, context.Canceled)
}

func TestDHT_GetValue_returns_not_found_error(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	valueChan, err := d.GetValue(ctx, "/"+namespaceIPNS+"/some-key")
	assert.ErrorIs(t, err, routing.ErrNotFound)
	assert.Nil(t, valueChan)
}

func TestDHT_SearchValue_simple(t *testing.T) {
	// Test setup:
	// There is just one other server that returns a valid value.
	ctx := kadtest.CtxShort(t)

	key, v := makePkKeyValue(t)

	top := NewTopology(t)
	d1 := top.AddServer(nil)
	d2 := top.AddServer(nil)

	top.Connect(ctx, d1, d2)

	err := d2.putValueLocal(ctx, key, v)
	require.NoError(t, err)

	valChan, err := d1.SearchValue(ctx, key)
	require.NoError(t, err)

	val := kadtest.ReadItem(t, ctx, valChan)
	assert.Equal(t, v, val)

	kadtest.AssertClosed(t, ctx, valChan)
}

func TestDHT_SearchValue_returns_best_values(t *testing.T) {
	// Test setup:
	// d2 returns no value
	// d3 returns valid value
	// d4 returns worse value (will get rejected because we already have a valid value)
	// d5 returns better value
	// all peers are connected in a chain from d1 to d5 (d1 initiates the query)
	// assert that we receive two values on the channel (valid + better)
	ctx := kadtest.CtxShort(t)
	cfg := DefaultConfig()
	// mocknet addresses are private, so the default filter would discard them
	cfg.AddressFilter = AddrFilterIdentity

	// generate new identity for the peer that issues the request
	priv, _, err := crypto.GenerateEd25519Key(rng)
	require.NoError(t, err)

	_, validValue := makeIPNSKeyValue(t, priv, 1, time.Hour)
	_, worseValue := makeIPNSKeyValue(t, priv, 0, time.Hour)
	key, betterValue := makeIPNSKeyValue(t, priv, 2, time.Hour) // higher sequence number means better value

	top := NewTopology(t)
	d1 := top.AddServer(cfg)
	d2 := top.AddServer(cfg)
	d3 := top.AddServer(cfg)
	d4 := top.AddServer(cfg)
	d5 := top.AddServer(cfg)

	top.ConnectChain(ctx, d1, d2, d3, d4, d5)

	err = d3.putValueLocal(ctx, key, validValue)
	require.NoError(t, err)

	err = d4.putValueLocal(ctx, key, worseValue)
	require.NoError(t, err)

	err = d5.putValueLocal(ctx, key, betterValue)
	require.NoError(t, err)

	valChan, err := d1.SearchValue(ctx, key)
	require.NoError(t, err)

	val := kadtest.ReadItem(t, ctx, valChan)
	assert.Equal(t, validValue, val)

	val = kadtest.ReadItem(t, ctx, valChan)
	assert.Equal(t, betterValue, val)

	kadtest.AssertClosed(t, ctx, valChan)
}

// In order for 'go test' to run this suite, we need to create
// a normal test function and pass our suite to suite.Run
func TestDHT_SearchValue_quorum_test_suite(t *testing.T) {
	suite.Run(t, new(SearchValueQuorumTestSuite))
}

type SearchValueQuorumTestSuite struct {
	suite.Suite

	d       *DHT
	servers []*DHT

	key         string
	validValue  []byte
	betterValue []byte
}

// Make sure that VariableThatShouldStartAtFive is set to five
// before each test
func (suite *SearchValueQuorumTestSuite) SetupTest() {
	// Test setup:
	// we create 1 DHT server that searches for values
	// we create 10 additional DHT servers and connect all of them in a chain
	// the first server holds an invalid record
	// the next three servers of the 10 DHT servers hold a valid record
	// the remaining 6 servers of the 10 DHT servers hold a better record
	// first test assertion: with quorum of 3 we expect the valid but old record
	// second test assertion: with a quorum of 5 we expect to receive the valid but also better record.

	t := suite.T()
	ctx := kadtest.CtxShort(t)
	cfg := DefaultConfig()
	// mocknet addresses are private, so the default filter would discard them
	cfg.AddressFilter = AddrFilterIdentity
	top := NewTopology(t)

	// init privileged DHT server
	suite.d = top.AddServer(cfg)

	// init remaining ones
	suite.servers = make([]*DHT, 10)
	for i := range 10 {
		suite.servers[i] = top.AddServer(cfg)
	}

	// connect all together
	top.ConnectChain(ctx, append([]*DHT{suite.d}, suite.servers...)...)

	// generate records
	remote, priv := newIdentity(t)
	invalidPutReq := newPutIPNSRequest(t, priv, 3, -time.Hour)
	suite.key, suite.validValue = makeIPNSKeyValue(t, priv, 1, time.Hour)
	suite.key, suite.betterValue = makeIPNSKeyValue(t, priv, 2, time.Hour) // higher sequence number means better value

	// store invalid (expired) record directly in the datastore of
	// the respective DHT server (bypassing any validation).
	invalidRec, err := proto.Marshal(invalidPutReq.Record)
	require.NoError(t, err)

	rbe, err := typedBackend[*RecordBackend](suite.servers[0], namespaceIPNS)
	require.NoError(t, err)

	dsKey := newDatastoreKey(namespaceIPNS, string(remote))
	err = rbe.datastore.Put(ctx, dsKey, invalidRec)
	require.NoError(t, err)

	// The first four DHT servers hold a valid but old value
	for i := 1; i < 4; i++ {
		err = suite.servers[i].putValueLocal(ctx, suite.key, suite.validValue)
		require.NoError(t, err)
	}

	// The remaining six DHT servers hold a valid and newer record
	for i := 4; i < 10; i++ {
		err = suite.servers[i].putValueLocal(ctx, suite.key, suite.betterValue)
		require.NoError(t, err)
	}

	// one of the remaining returns and old record again
	err = suite.servers[8].putValueLocal(ctx, suite.key, suite.betterValue)
	require.NoError(t, err)
}

func (suite *SearchValueQuorumTestSuite) TestQuorumReachedPrematurely() {
	t := suite.T()
	ctx := kadtest.CtxShort(t)
	out, err := suite.d.SearchValue(ctx, suite.key, RoutingQuorum(3))
	require.NoError(t, err)

	val := kadtest.ReadItem(t, ctx, out)
	assert.Equal(t, suite.validValue, val)

	kadtest.AssertClosed(t, ctx, out)
}

func (suite *SearchValueQuorumTestSuite) TestQuorumReachedAfterDiscoveryOfBetter() {
	t := suite.T()
	ctx := kadtest.CtxShort(t)
	out, err := suite.d.SearchValue(ctx, suite.key, RoutingQuorum(5))
	require.NoError(t, err)

	val := kadtest.ReadItem(t, ctx, out)
	assert.Equal(t, suite.validValue, val)

	val = kadtest.ReadItem(t, ctx, out)
	assert.Equal(t, suite.betterValue, val)

	kadtest.AssertClosed(t, ctx, out)
}

func (suite *SearchValueQuorumTestSuite) TestQuorumZero() {
	t := suite.T()
	ctx := kadtest.CtxShort(t)

	// search until query exhausted
	out, err := suite.d.SearchValue(ctx, suite.key, RoutingQuorum(0))
	require.NoError(t, err)

	val := kadtest.ReadItem(t, ctx, out)
	assert.Equal(t, suite.validValue, val)

	val = kadtest.ReadItem(t, ctx, out)
	assert.Equal(t, suite.betterValue, val)

	kadtest.AssertClosed(t, ctx, out)
}

func (suite *SearchValueQuorumTestSuite) TestQuorumUnspecified() {
	t := suite.T()
	ctx := kadtest.CtxShort(t)

	// search until query exhausted
	out, err := suite.d.SearchValue(ctx, suite.key)
	require.NoError(t, err)

	val := kadtest.ReadItem(t, ctx, out)
	assert.Equal(t, suite.validValue, val)

	val = kadtest.ReadItem(t, ctx, out)
	assert.Equal(t, suite.betterValue, val)

	kadtest.AssertClosed(t, ctx, out)
}

func TestDHT_SearchValue_routing_option_returns_error(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	errOption := func(opts *routing.Options) error {
		return fmt.Errorf("some error")
	}

	valueChan, err := d.SearchValue(ctx, "/ipns/some-key", errOption)
	assert.ErrorContains(t, err, "routing options")
	assert.Nil(t, valueChan)
}

func TestDHT_SearchValue_quorum_negative(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	out, err := d.SearchValue(ctx, "/"+namespaceIPNS+"/some-key", RoutingQuorum(-1))
	assert.ErrorContains(t, err, "quorum must not be negative")
	assert.Nil(t, out)
}

func TestDHT_SearchValue_invalid_key(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	valueChan, err := d.SearchValue(ctx, "invalid-key")
	assert.ErrorContains(t, err, "splitting key")
	assert.Nil(t, valueChan)
}

func TestDHT_SearchValue_key_for_unsupported_namespace(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	valueChan, err := d.SearchValue(ctx, "/unsupported/key")
	assert.ErrorIs(t, err, routing.ErrNotSupported)
	assert.Nil(t, valueChan)
}

func TestDHT_SearchValue_stops_with_cancelled_context(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// make sure we don't just stop because we don't know any other DHT server
	top := NewTopology(t)
	d1 := top.AddServer(nil)
	d2 := top.AddServer(nil)
	top.Connect(ctx, d1, d2)

	valueChan, err := d1.SearchValue(cancelledCtx, "/"+namespaceIPNS+"/some-key")
	assert.NoError(t, err)
	kadtest.AssertClosed(t, ctx, valueChan)
}

// TestDHT_SearchValue_unread_cancelled checks that cancelling the context of a search whose
// caller reads nothing closes the output channel, whether the waiting value came from the local
// store or from a remote peer.
func TestDHT_SearchValue_unread_cancelled(t *testing.T) {
	testCases := []struct {
		name   string
		holder func(local, remote *DHT) *DHT
	}{
		{name: "local", holder: func(local, remote *DHT) *DHT { return local }},
		{name: "remote", holder: func(local, remote *DHT) *DHT { return remote }},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := kadtest.CtxBubble(t)

				top := NewBubbleTopology(t)
				d1 := top.AddServer(nil)
				d2 := top.AddServer(nil)
				top.Connect(ctx, d1, d2)

				key, v := makePkKeyValue(t)
				require.NoError(t, tc.holder(d1, d2).putValueLocal(ctx, key, v))

				searchCtx, cancel := context.WithCancel(ctx)
				valChan, err := d1.SearchValue(searchCtx, key)
				require.NoError(t, err)

				// the search is now waiting to send the value to a caller that does not read it
				synctest.Wait()
				cancel()
				synctest.Wait()

				select {
				case val, ok := <-valChan:
					require.False(t, ok, "search was still waiting to send %x after cancellation", val)
				default:
					t.Fatal("output channel was not closed after cancellation")
				}
			})
		})
	}
}

// TestDHT_SearchValue_fixup_outlives_caller checks that a peer found holding an older record is
// sent the newer one when the caller cancels its context as soon as the search ends.
func TestDHT_SearchValue_fixup_outlives_caller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := kadtest.CtxBubble(t)

		_, priv := newIdentity(t)
		_, olderValue := makeIPNSKeyValue(t, priv, 1, time.Hour)
		key, newerValue := makeIPNSKeyValue(t, priv, 2, time.Hour)

		// d1 hears from d2 before it learns of d3, so d2 is the peer found holding the older record
		top := NewBubbleTopology(t)
		d1 := top.AddServer(nil)
		d2 := top.AddServer(nil)
		d3 := top.AddServer(nil)
		top.ConnectChain(ctx, d1, d2, d3)

		require.NoError(t, d2.putValueLocal(ctx, key, olderValue))
		require.NoError(t, d3.putValueLocal(ctx, key, newerValue))

		searchCtx, cancel := context.WithCancel(ctx)
		valChan, err := d1.SearchValue(searchCtx, key, RoutingQuorum(0))
		require.NoError(t, err)

		var last []byte
		for val := range valChan {
			last = val
		}
		cancel()
		require.Equal(t, newerValue, last)

		synctest.Wait()
		val, err := d2.GetValue(ctx, key, routing.Offline)
		require.NoError(t, err)
		require.Equal(t, newerValue, val)
	})
}

func TestDHT_SearchValue_has_record_locally(t *testing.T) {
	// Test setup:
	// There is just one other server that returns a valid value.
	ctx := kadtest.CtxShort(t)
	_, priv := newIdentity(t)
	_, validValue := makeIPNSKeyValue(t, priv, 1, time.Hour)
	key, betterValue := makeIPNSKeyValue(t, priv, 2, time.Hour)

	top := NewTopology(t)
	d1 := top.AddServer(nil)
	d2 := top.AddServer(nil)

	top.Connect(ctx, d1, d2)

	err := d1.putValueLocal(ctx, key, validValue)
	require.NoError(t, err)

	err = d2.putValueLocal(ctx, key, betterValue)
	require.NoError(t, err)

	valChan, err := d1.SearchValue(ctx, key)
	require.NoError(t, err)

	val := kadtest.ReadItem(t, ctx, valChan) // from local store
	assert.Equal(t, validValue, val)

	val = kadtest.ReadItem(t, ctx, valChan)
	assert.Equal(t, betterValue, val)

	kadtest.AssertClosed(t, ctx, valChan)
}

func TestDHT_SearchValue_offline(t *testing.T) {
	// Test setup:
	// There is just one other server that returns a valid value.
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)

	key, v := makePkKeyValue(t)
	err := d.putValueLocal(ctx, key, v)
	require.NoError(t, err)

	valChan, err := d.SearchValue(ctx, key, routing.Offline)
	require.NoError(t, err)

	val := kadtest.ReadItem(t, ctx, valChan)
	assert.Equal(t, v, val)

	kadtest.AssertClosed(t, ctx, valChan)
}

func TestDHT_SearchValue_offline_not_found_locally(t *testing.T) {
	// Test setup:
	// We are connected to a peer that holds the record but require an offline
	// lookup. Assert that we don't receive the record
	ctx := kadtest.CtxShort(t)

	key, v := makePkKeyValue(t)

	top := NewTopology(t)
	d1 := top.AddServer(nil)
	d2 := top.AddServer(nil)

	top.Connect(ctx, d1, d2)

	err := d2.putValueLocal(ctx, key, v)
	require.NoError(t, err)

	valChan, err := d1.SearchValue(ctx, key, routing.Offline)
	assert.ErrorIs(t, err, routing.ErrNotFound)
	assert.Nil(t, valChan)
}

func TestDHT_Bootstrap_from_configured_peers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := kadtest.CtxBubble(t)

		top := NewBubbleTopology(t)
		d2 := top.AddServer(nil)
		d3 := top.AddServer(nil)

		// the bootstrap peers are read when the DHT is built, so the peers it will
		// bootstrap from have to exist first
		cfg := DefaultConfig()
		cfg.BootstrapPeers = []peer.AddrInfo{
			{ID: d2.host.ID(), Addrs: d2.host.Addrs()},
			{ID: d3.host.ID(), Addrs: d3.host.Addrs()},
		}
		d1 := top.AddServer(cfg)

		err := d1.Bootstrap(ctx)
		require.NoError(t, err)

		// bootstrapping is an asynchronous process, wait for it to finish
		synctest.Wait()

		_, found := d1.rt.GetNode(kadt.NewPeerID(d2.host.ID()).Key())
		require.True(t, found)
		_, found = d1.rt.GetNode(kadt.NewPeerID(d3.host.ID()).Key())
		require.True(t, found)

		_, found = d2.rt.GetNode(kadt.NewPeerID(d1.host.ID()).Key())
		require.True(t, found)
		_, found = d3.rt.GetNode(kadt.NewPeerID(d1.host.ID()).Key())
		require.True(t, found)
	})
}

func TestVerifyStoredRecord(t *testing.T) {
	value := []byte("stored value")

	putValue := func(v []byte) *pb.Message {
		return &pb.Message{
			Type:   pb.Message_PUT_VALUE,
			Key:    []byte("/pk/key"),
			Record: &recpb.Record{Key: []byte("/pk/key"), Value: v},
		}
	}

	testCases := []struct {
		name    string
		req     *pb.Message
		resp    *pb.Message
		wantErr bool
	}{
		{
			name:    "echoed record matches",
			req:     putValue(value),
			resp:    putValue(value),
			wantErr: false,
		},
		{
			name:    "echoed record differs",
			req:     putValue(value),
			resp:    putValue([]byte("something else")),
			wantErr: true,
		},
		{
			name:    "no response to put",
			req:     putValue(value),
			resp:    nil,
			wantErr: true,
		},
		{
			name:    "echoed record absent",
			req:     putValue(value),
			resp:    &pb.Message{Type: pb.Message_PUT_VALUE},
			wantErr: true,
		},
		{
			name:    "add provider without response",
			req:     &pb.Message{Type: pb.Message_ADD_PROVIDER, Key: []byte("key")},
			resp:    nil,
			wantErr: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyStoredRecord(tc.req, tc.resp)
			if tc.wantErr && err == nil {
				t.Errorf("got nil error, want an error")
			}
			if !tc.wantErr && err != nil {
				t.Errorf("got error %v, want nil", err)
			}
		})
	}
}

func TestDHT_FindProvidersAsync_repeated_local_lookup(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	d := newTestDHT(t)
	fillRoutingTable(t, d, 250)

	c := newRandomContent(t)
	provider := peer.AddrInfo{ID: newPeerID(t)}
	_, err := d.backends[namespaceProviders].Store(ctx, string(c.Hash()), provider)
	require.NoError(t, err)

	// The second lookup is answered from the provider cache filled by the first.
	for i := range 2 {
		out := d.FindProvidersAsync(ctx, c, 1)
		val := kadtest.ReadItem(t, ctx, out)
		assert.Equal(t, provider.ID, val.ID, "lookup %d", i+1)
		kadtest.AssertClosed(t, ctx, out)
	}
}
