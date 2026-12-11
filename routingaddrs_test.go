package zikade

import (
	"context"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/host/peerstore/pstoremem"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"

	"github.com/iand/xorbie"
	"github.com/probe-lab/zikade/kadt"
	"github.com/probe-lab/zikade/pb"
)

var (
	addrA = ma.StringCast("/ip4/192.0.2.1/tcp/4001")
	addrB = ma.StringCast("/ip4/192.0.2.2/tcp/4001")
)

// TestRoutingAddrs checks the add, update, remove and get operations of routingAddrs.
func TestRoutingAddrs(t *testing.T) {
	p := peer.ID("p")

	testCases := []struct {
		name string
		ops  func(r *routingAddrs)
		want []ma.Multiaddr
	}{
		{
			name: "unknown peer",
			ops:  func(r *routingAddrs) {},
			want: nil,
		},
		{
			name: "added peer",
			ops:  func(r *routingAddrs) { r.add(p, []ma.Multiaddr{addrA}) },
			want: []ma.Multiaddr{addrA},
		},
		{
			name: "added with no addresses",
			ops:  func(r *routingAddrs) { r.add(p, nil) },
			want: nil,
		},
		{
			name: "update of a peer not in the table is ignored",
			ops:  func(r *routingAddrs) { r.update(p, []ma.Multiaddr{addrA}) },
			want: nil,
		},
		{
			name: "update replaces the addresses",
			ops: func(r *routingAddrs) {
				r.add(p, []ma.Multiaddr{addrA})
				r.update(p, []ma.Multiaddr{addrB})
			},
			want: []ma.Multiaddr{addrB},
		},
		{
			name: "update fills a peer added with no addresses",
			ops: func(r *routingAddrs) {
				r.add(p, nil)
				r.update(p, []ma.Multiaddr{addrB})
			},
			want: []ma.Multiaddr{addrB},
		},
		{
			name: "update with no addresses keeps the old ones",
			ops: func(r *routingAddrs) {
				r.add(p, []ma.Multiaddr{addrA})
				r.update(p, nil)
			},
			want: []ma.Multiaddr{addrA},
		},
		{
			name: "removed peer",
			ops: func(r *routingAddrs) {
				r.add(p, []ma.Multiaddr{addrA})
				r.remove(p)
			},
			want: nil,
		},
		{
			name: "update after removal is ignored",
			ops: func(r *routingAddrs) {
				r.add(p, []ma.Multiaddr{addrA})
				r.remove(p)
				r.update(p, []ma.Multiaddr{addrB})
			},
			want: nil,
		},
		{
			name: "add keeps a copy of the slice",
			ops: func(r *routingAddrs) {
				in := []ma.Multiaddr{addrA}
				r.add(p, in)
				in[0] = addrB
			},
			want: []ma.Multiaddr{addrA},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRoutingAddrs()
			tc.ops(r)
			require.Equal(t, tc.want, r.get(p))
		})
	}
}

// recordingNotifier is a [xorbie.RoutingNotifier] that records each notification it receives.
type recordingNotifier struct {
	events []xorbie.RoutingNotification
}

func (r *recordingNotifier) Notify(_ context.Context, ev xorbie.RoutingNotification) {
	r.events = append(r.events, ev)
}

// TestRoutingNotifierFollowsMembership checks that routingNotifier copies a peer's addresses when
// it joins the routing table, forgets them when it leaves, and passes every notification on.
func TestRoutingNotifierFollowsMembership(t *testing.T) {
	ctx := context.Background()
	p := newPeerID(t)

	book := pstoremem.NewAddrBook()
	t.Cleanup(func() { book.Close() })
	book.AddAddrs(p, []ma.Multiaddr{addrA}, time.Hour)

	next := &recordingNotifier{}
	n := &routingNotifier{addrs: newRoutingAddrs(), book: book}
	n.setNext(next)

	added := &xorbie.EventRoutingUpdated[kadt.Key, kadt.PeerID]{NodeID: kadt.NewPeerID(p)}
	n.Notify(ctx, added)
	require.Equal(t, []ma.Multiaddr{addrA}, n.addrs.get(p))

	// the copy outlives the peerstore's addresses
	book.ClearAddrs(p)
	require.Equal(t, []ma.Multiaddr{addrA}, n.addrs.get(p))

	removed := &xorbie.EventRoutingRemoved[kadt.Key, kadt.PeerID]{NodeID: kadt.NewPeerID(p)}
	n.Notify(ctx, removed)
	require.Nil(t, n.addrs.get(p))

	finished := &xorbie.EventBootstrapFinished{}
	n.Notify(ctx, finished)

	require.Equal(t, []xorbie.RoutingNotification{added, removed, finished}, next.events)
}

// TestRoutingTablePeerOutlivesPeerstoreAddrs checks that a peer in the routing table can still be
// sent a request and offered to other peers after its addresses have left the peerstore, and
// that it cannot once it has left the routing table.
func TestRoutingTablePeerOutlivesPeerstoreAddrs(t *testing.T) {
	testCases := []struct {
		name    string
		inTable bool
	}{
		{name: "in routing table", inTable: true},
		{name: "removed from routing table", inTable: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			top := NewTopology(t)
			a := top.AddServer(nil)
			b := top.AddServer(nil)
			top.Connect(ctx, a, b)

			bid := b.host.ID()
			require.NotEmpty(t, a.routingAddrs.get(bid), "a should hold b's addresses once b is in its routing table")

			if !tc.inTable {
				a.routingNotifier.Notify(ctx, &xorbie.EventRoutingRemoved[kadt.Key, kadt.PeerID]{NodeID: kadt.NewPeerID(bid)})
			}

			// simulate b's addresses expiring from a's peerstore after a disconnect
			require.NoError(t, a.host.Network().ClosePeer(bid))
			a.host.Peerstore().ClearAddrs(bid)

			closer := a.closerPeers(ctx, newPeerID(t), kadt.NewPeerID(bid).Key())
			var offered bool
			for _, cp := range closer {
				if peer.ID(cp.Id) == bid {
					offered = true
					require.NotEmpty(t, cp.Addrs)
				}
			}
			require.Equal(t, tc.inTable, offered, "whether closerPeers offers b")

			req := &pb.Message{Type: pb.Message_FIND_NODE, Key: kadt.NewPeerID(bid).Key().MsgKey()}
			_, err := a.router.SendMessage(ctx, kadt.NewPeerID(bid), req, time.Now().Add(10*time.Second))
			if tc.inTable {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "no address for peer")
			}
		})
	}
}

// TestRouterRefreshesHeldAddrs checks that a successful request replaces the held copy of a
// routing table peer's addresses with those in the peerstore.
func TestRouterRefreshesHeldAddrs(t *testing.T) {
	ctx := context.Background()
	top := NewTopology(t)
	a := top.AddServer(nil)
	b := top.AddServer(nil)
	top.Connect(ctx, a, b)

	bid := b.host.ID()
	a.host.Peerstore().AddAddrs(bid, []ma.Multiaddr{addrB}, time.Hour)
	require.NotContains(t, a.routingAddrs.get(bid), addrB)

	req := &pb.Message{Type: pb.Message_FIND_NODE, Key: kadt.NewPeerID(bid).Key().MsgKey()}
	_, err := a.router.SendMessage(ctx, kadt.NewPeerID(bid), req, time.Now().Add(10*time.Second))
	require.NoError(t, err)

	require.Contains(t, a.routingAddrs.get(bid), addrB)
}
