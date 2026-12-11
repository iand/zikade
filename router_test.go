package zikade

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-msgio/pbio"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/iand/xorbie"
	"github.com/probe-lab/zikade/internal/kadtest"
	"github.com/probe-lab/zikade/kadt"
	"github.com/probe-lab/zikade/pb"
)

// TestRouterRequestTimesOutOnSilentPeer checks that a request to a peer which accepts the
// stream and never answers fails once the request deadline passes, releasing the
// goroutine waiting on it.
func TestRouterRequestTimesOutOnSilentPeer(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	cfg := DefaultConfig()
	cfg.Logger = devnull

	timeout := 100 * time.Millisecond

	listenAddr := libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0")

	local := newTestHost(t, listenAddr)
	t.Cleanup(func() { local.Close() })

	// a peer that accepts the stream, reads the request and never replies
	silent := newTestHost(t, listenAddr)
	t.Cleanup(func() { silent.Close() })
	silent.SetStreamHandler(cfg.ProtocolID, func(s network.Stream) {
		<-ctx.Done()
	})

	local.Peerstore().AddAddrs(silent.ID(), silent.Addrs(), time.Hour)

	tele, err := NewTelemetry(cfg.MeterProvider, cfg.TracerProvider)
	require.NoError(t, err)

	rtr := &router{
		host:       local,
		protocolID: cfg.ProtocolID,
		tele:       tele,
	}

	start := time.Now()
	deadline := start.Add(timeout)

	done := make(chan error, 1)
	go func() {
		_, err := rtr.GetClosestNodes(ctx, kadt.NewPeerID(silent.ID()), kadt.NewPeerID(local.ID()).Key(), deadline)
		done <- err
	}()

	select {
	case err := <-done:
		require.Error(t, err)
		// a deadline set in the past would fail the request too, without bounding anything
		require.GreaterOrEqual(t, time.Since(start), timeout)
	case <-time.After(20 * timeout):
		t.Fatalf("request to a silent peer did not fail within %s", 20*timeout)
	}
}

// TestRouterFiltersCloserPeersAddrs checks that only the addresses of a reply's closer peers
// that pass the address filter are written to the peerstore.
func TestRouterFiltersCloserPeersAddrs(t *testing.T) {
	public := ma.StringCast("/ip4/99.99.99.99/tcp/2000")
	private := ma.StringCast("/ip4/127.0.0.1/tcp/2000")

	testCases := []struct {
		name  string
		addrs []ma.Multiaddr
		want  []string
	}{
		{
			name:  "public and private",
			addrs: []ma.Multiaddr{public, private},
			want:  []string{"/ip4/99.99.99.99/tcp/2000"},
		},
		{
			name:  "private only",
			addrs: []ma.Multiaddr{private},
			want:  []string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := kadtest.CtxShort(t)

			cfg := DefaultConfig()
			listenAddr := libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0")

			local := newTestHost(t, listenAddr)
			t.Cleanup(func() { local.Close() })

			named := peer.AddrInfo{ID: newPeerID(t), Addrs: tc.addrs}

			// a peer that answers every request with the named peer as its only closer peer
			remote := newTestHost(t, listenAddr)
			t.Cleanup(func() { remote.Close() })
			remote.SetStreamHandler(cfg.ProtocolID, func(s network.Stream) {
				defer s.Close()
				var req pb.Message
				if err := pbio.NewDelimitedReader(s, network.MessageSizeMax).ReadMsg(&req); err != nil {
					return
				}
				resp := &pb.Message{
					Type:        req.GetType(),
					CloserPeers: []*pb.Message_Peer{pb.FromAddrInfo(named)},
				}
				_ = pbio.NewDelimitedWriter(s).WriteMsg(resp)
			})

			local.Peerstore().AddAddrs(remote.ID(), remote.Addrs(), time.Hour)

			tele, err := NewTelemetry(cfg.MeterProvider, cfg.TracerProvider)
			require.NoError(t, err)

			rtr := &router{
				host:           local,
				protocolID:     cfg.ProtocolID,
				tele:           tele,
				logger:         devnull,
				addrs:          newRoutingAddrs(),
				closerAddrTTL:  time.Hour,
				addrFilter:     AddrFilterPrivate,
				maxCloserPeers: cfg.maxCloserPeers(),
			}

			_, err = rtr.GetClosestNodes(ctx, kadt.NewPeerID(remote.ID()), kadt.NewPeerID(local.ID()).Key(), time.Now().Add(time.Second))
			require.NoError(t, err)

			assert.Equal(t, tc.want, addrStrings(local.Peerstore().Addrs(named.ID)))
		})
	}
}

// TestRouterSkipsSelfAndConnectedCloserPeers checks that the addresses a reply gives for the local
// node and for a connected peer are not added to the peerstore, and those of another peer are.
func TestRouterSkipsSelfAndConnectedCloserPeers(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	cfg := DefaultConfig()
	listenAddr := libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0")

	local := newTestHost(t, listenAddr)
	t.Cleanup(func() { local.Close() })

	remote := newTestHost(t, listenAddr)
	t.Cleanup(func() { remote.Close() })

	other := newPeerID(t)

	// the remote is connected while it answers, so it is the connected closer peer
	remote.SetStreamHandler(cfg.ProtocolID, func(s network.Stream) {
		defer s.Close()
		var req pb.Message
		if err := pbio.NewDelimitedReader(s, network.MessageSizeMax).ReadMsg(&req); err != nil {
			return
		}
		resp := &pb.Message{
			Type: req.GetType(),
			CloserPeers: []*pb.Message_Peer{
				pb.FromAddrInfo(peer.AddrInfo{ID: local.ID(), Addrs: []ma.Multiaddr{ma.StringCast("/ip4/99.99.99.1/tcp/1")}}),
				pb.FromAddrInfo(peer.AddrInfo{ID: remote.ID(), Addrs: []ma.Multiaddr{ma.StringCast("/ip4/99.99.99.2/tcp/2")}}),
				pb.FromAddrInfo(peer.AddrInfo{ID: other, Addrs: []ma.Multiaddr{ma.StringCast("/ip4/99.99.99.3/tcp/3")}}),
			},
		}
		_ = pbio.NewDelimitedWriter(s).WriteMsg(resp)
	})

	local.Peerstore().AddAddrs(remote.ID(), remote.Addrs(), time.Hour)

	tele, err := NewTelemetry(cfg.MeterProvider, cfg.TracerProvider)
	require.NoError(t, err)

	rtr := &router{
		host:           local,
		protocolID:     cfg.ProtocolID,
		tele:           tele,
		logger:         devnull,
		addrs:          newRoutingAddrs(),
		closerAddrTTL:  time.Hour,
		addrFilter:     func(addrs []ma.Multiaddr) []ma.Multiaddr { return addrs },
		maxCloserPeers: cfg.maxCloserPeers(),
	}

	_, err = rtr.GetClosestNodes(ctx, kadt.NewPeerID(remote.ID()), kadt.NewPeerID(local.ID()).Key(), time.Now().Add(time.Second))
	require.NoError(t, err)

	assert.NotContains(t, addrStrings(local.Peerstore().Addrs(local.ID())), "/ip4/99.99.99.1/tcp/1")
	assert.NotContains(t, addrStrings(local.Peerstore().Addrs(remote.ID())), "/ip4/99.99.99.2/tcp/2")
	assert.Equal(t, []string{"/ip4/99.99.99.3/tcp/3"}, addrStrings(local.Peerstore().Addrs(other)))
}

// TestRouterRejectsTooManyCloserPeers checks that a reply holding more closer peers than the
// limit fails without writing any of them to the peerstore, and a reply at the limit succeeds
// and writes them.
func TestRouterRejectsTooManyCloserPeers(t *testing.T) {
	const limit = 3

	testCases := []struct {
		name    string
		closer  int
		wantErr bool
	}{
		{name: "at limit", closer: limit, wantErr: false},
		{name: "over limit", closer: limit + 1, wantErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := kadtest.CtxShort(t)

			cfg := DefaultConfig()
			listenAddr := libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0")

			local := newTestHost(t, listenAddr)
			t.Cleanup(func() { local.Close() })

			named := make([]peer.AddrInfo, tc.closer)
			pbPeers := make([]*pb.Message_Peer, tc.closer)
			for i := range named {
				named[i] = peer.AddrInfo{ID: newPeerID(t), Addrs: []ma.Multiaddr{ma.StringCast("/ip4/99.99.99.99/tcp/2000")}}
				pbPeers[i] = pb.FromAddrInfo(named[i])
			}

			remote := newTestHost(t, listenAddr)
			t.Cleanup(func() { remote.Close() })
			remote.SetStreamHandler(cfg.ProtocolID, func(s network.Stream) {
				defer s.Close()
				var req pb.Message
				if err := pbio.NewDelimitedReader(s, network.MessageSizeMax).ReadMsg(&req); err != nil {
					return
				}
				_ = pbio.NewDelimitedWriter(s).WriteMsg(&pb.Message{Type: req.GetType(), CloserPeers: pbPeers})
			})

			local.Peerstore().AddAddrs(remote.ID(), remote.Addrs(), time.Hour)

			tele, err := NewTelemetry(cfg.MeterProvider, cfg.TracerProvider)
			require.NoError(t, err)

			rtr := &router{
				host:           local,
				protocolID:     cfg.ProtocolID,
				tele:           tele,
				logger:         devnull,
				addrs:          newRoutingAddrs(),
				closerAddrTTL:  time.Hour,
				addrFilter:     AddrFilterIdentity,
				maxCloserPeers: limit,
			}

			nodes, err := rtr.GetClosestNodes(ctx, kadt.NewPeerID(remote.ID()), kadt.NewPeerID(local.ID()).Key(), time.Now().Add(time.Second))
			if tc.wantErr {
				require.ErrorIs(t, err, xorbie.ErrTooManyCloserNodes)
				require.Empty(t, nodes)
			} else {
				require.NoError(t, err)
				require.Len(t, nodes, tc.closer)
			}

			for _, ai := range named {
				if tc.wantErr {
					assert.Empty(t, local.Peerstore().Addrs(ai.ID))
				} else {
					assert.Equal(t, []string{"/ip4/99.99.99.99/tcp/2000"}, addrStrings(local.Peerstore().Addrs(ai.ID)))
				}
			}
		})
	}
}
