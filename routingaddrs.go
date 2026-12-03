package zikade

import (
	"context"
	"slices"
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/iand/xorbie"
	"github.com/probe-lab/zikade/kadt"
)

// routingAddrs holds the last confirmed addresses of each peer in the routing table.
type routingAddrs struct {
	mu    sync.RWMutex
	addrs map[peer.ID][]ma.Multiaddr
}

func newRoutingAddrs() *routingAddrs {
	return &routingAddrs{addrs: make(map[peer.ID][]ma.Multiaddr)}
}

// add records addrs for p, which has joined the routing table.
func (r *routingAddrs) add(p peer.ID, addrs []ma.Multiaddr) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addrs[p] = slices.Clone(addrs)
}

// update replaces the addresses held for p when p is in the routing table and addrs is not empty.
func (r *routingAddrs) update(p peer.ID, addrs []ma.Multiaddr) {
	if len(addrs) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.addrs[p]; ok {
		r.addrs[p] = slices.Clone(addrs)
	}
}

// remove deletes the entry for p, which has left the routing table.
func (r *routingAddrs) remove(p peer.ID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.addrs, p)
}

// get returns the addresses held for p, or nil when p is not in the routing table.
func (r *routingAddrs) get(p peer.ID) []ma.Multiaddr {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.addrs[p]
}

// routingNotifier keeps a [routingAddrs] in step with the routing table and passes each
// notification on to an optional further notifier.
type routingNotifier struct {
	addrs *routingAddrs
	book  peerstore.AddrBook

	mu   sync.RWMutex
	next xorbie.RoutingNotifier
}

var _ xorbie.RoutingNotifier = (*routingNotifier)(nil)

// Notify records a peer's addresses when it joins the routing table and deletes them when it
// leaves, then passes ev on.
func (n *routingNotifier) Notify(ctx context.Context, ev xorbie.RoutingNotification) {
	switch ev := ev.(type) {
	case *xorbie.EventRoutingUpdated[kadt.Key, kadt.PeerID]:
		p := peer.ID(ev.NodeID)
		n.addrs.add(p, n.book.Addrs(p))
	case *xorbie.EventRoutingRemoved[kadt.Key, kadt.PeerID]:
		n.addrs.remove(peer.ID(ev.NodeID))
	}

	n.mu.RLock()
	next := n.next
	n.mu.RUnlock()
	if next != nil {
		next.Notify(ctx, ev)
	}
}

// setNext sets the notifier that receives each notification after n.
func (n *routingNotifier) setNext(next xorbie.RoutingNotifier) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.next = next
}
