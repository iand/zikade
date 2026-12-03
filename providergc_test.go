package zikade

import (
	"context"
	"errors"
	"testing"
	"time"

	ds "github.com/ipfs/go-datastore"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/probe-lab/zikade/kadt"
)

// putProviderRecord writes a record for key and provider, stored at storedAt, directly to the
// datastore of b and returns its datastore key.
func putProviderRecord(t *testing.T, b *ProvidersBackend, key string, provider peer.ID, storedAt time.Time) ds.Key {
	t.Helper()

	dsKey := newDatastoreKey(namespaceProviders, key, string(provider))
	rec := expiryRecord{expiry: storedAt}
	require.NoError(t, b.datastore.Put(context.Background(), dsKey, rec.MarshalBinary()))
	return dsKey
}

// TestDHTRunsProviderGarbageCollection checks that a DHT using the default backends starts
// garbage collection on its providers backend in either mode, and that Close stops it.
func TestDHTRunsProviderGarbageCollection(t *testing.T) {
	testCases := []struct {
		name string
		mode ModeOpt
	}{
		{name: "server", mode: ModeOptServer},
		{name: "client", mode: ModeOptClient},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Logger = devnull
			cfg.Mode = tc.mode

			d := newTestDHTWithConfig(t, cfg)
			b := d.ownProviders
			require.NotNil(t, b, "a DHT using the default backends should own its providers backend")

			b.gcCancelMu.RLock()
			running := b.gcCancel != nil
			b.gcCancelMu.RUnlock()
			require.True(t, running, "garbage collection should be running after New")

			require.NoError(t, d.Close())

			b.gcCancelMu.RLock()
			running = b.gcCancel != nil
			b.gcCancelMu.RUnlock()
			require.False(t, running, "garbage collection should have stopped on Close")
		})
	}
}

// TestDHTLeavesSuppliedProviderBackendAlone checks that a DHT given its own backends does not
// start garbage collection on them.
func TestDHTLeavesSuppliedProviderBackendAlone(t *testing.T) {
	pbeCfg, err := DefaultProviderBackendConfig()
	require.NoError(t, err)
	pbeCfg.Logger = devnull
	pbe := newBackendProvider(t, pbeCfg)

	// config validation requires the three Amino backends only for ProtocolIPFS
	cfg := DefaultConfig()
	cfg.Logger = devnull
	cfg.ProtocolID = ProtocolFilecoin
	cfg.Backends = map[string]Backend{namespaceProviders: pbe}

	d := newTestDHTWithConfig(t, cfg)
	require.Nil(t, d.ownProviders)

	pbe.gcCancelMu.RLock()
	defer pbe.gcCancelMu.RUnlock()
	require.Nil(t, pbe.gcCancel, "garbage collection should not have been started")
}

// TestDHTRetainsOwnProviderRecords checks that an expired provider record survives garbage
// collection and Fetch only when this node is the provider and the key is in the provide set.
func TestDHTRetainsOwnProviderRecords(t *testing.T) {
	testCases := []struct {
		name     string
		own      bool   // the record names this node as the provider
		provided bool   // the key is in the provide set
		via      string // "gc" runs a garbage collection, "fetch" reads the key
		wantKept bool
	}{
		{name: "own provided gc", own: true, provided: true, via: "gc", wantKept: true},
		{name: "own provided fetch", own: true, provided: true, via: "fetch", wantKept: true},
		{name: "own not provided gc", own: true, provided: false, via: "gc", wantKept: false},
		{name: "own not provided fetch", own: true, provided: false, via: "fetch", wantKept: false},
		{name: "other provided gc", own: false, provided: true, via: "gc", wantKept: false},
		{name: "other provided fetch", own: false, provided: true, via: "fetch", wantKept: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			d := newTestDHT(t)
			b := d.ownProviders

			c := newRandomContent(t)
			key := string(c.Hash())
			if tc.provided {
				require.NoError(t, d.provideKeys.Add(ctx, kadt.NewKey(c.Hash())))
			}

			provider := newPeerID(t)
			if tc.own {
				provider = d.host.ID()
			}

			dsKey := putProviderRecord(t, b, key, provider, time.Now().Add(-(b.cfg.ProvideValidity + time.Minute)))

			switch tc.via {
			case "gc":
				b.collectGarbage(ctx)
			case "fetch":
				val, err := b.Fetch(ctx, key)
				if tc.wantKept {
					require.NoError(t, err)
					set, ok := val.(*providerSet)
					require.True(t, ok, "value is %T", val)
					require.Contains(t, set.set, provider)
				} else {
					require.ErrorIs(t, err, ds.ErrNotFound)
				}
			}

			has, err := b.datastore.Has(ctx, dsKey)
			require.NoError(t, err)
			require.Equal(t, tc.wantKept, has)
		})
	}
}

// closingBackend is a [Backend] whose Close records the call and returns err.
type closingBackend struct {
	Backend
	closed bool
	err    error
}

func (c *closingBackend) Close() error {
	c.closed = true
	return c.err
}

// TestTracedBackendClose checks that closing a traced backend closes the backend it wraps when
// that backend implements io.Closer.
func TestTracedBackendClose(t *testing.T) {
	errClose := errors.New("close failed")

	testCases := []struct {
		name    string
		backend Backend
		wantErr error
	}{
		{name: "closer", backend: &closingBackend{}},
		{name: "closer with error", backend: &closingBackend{err: errClose}, wantErr: errClose},
		{name: "not a closer", backend: &struct{ Backend }{}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tb := traceWrapBackend("test", tc.backend, noop.NewTracerProvider().Tracer("test"))

			err := tb.(*tracedBackend).Close()
			require.ErrorIs(t, err, tc.wantErr)

			if cb, ok := tc.backend.(*closingBackend); ok {
				require.True(t, cb.closed)
			}
		})
	}
}
