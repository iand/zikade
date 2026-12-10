package zikade

import (
	"context"
	"encoding/base64"
	"fmt"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-msgio"
	"github.com/libp2p/go-msgio/pbio"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"

	"github.com/iand/xorbie/coordt"
	"github.com/probe-lab/zikade/kadt"
	"github.com/probe-lab/zikade/pb"
	"github.com/probe-lab/zikade/tele"
)

type router struct {
	// the libp2p host to use for sending messages
	host host.Host

	// protocolID represents the DHT [protocol] we can query with and respond to.
	//
	// [protocol]: https://docs.libp2p.io/concepts/fundamentals/protocols/
	protocolID protocol.ID

	// tele holds a reference to a telemetry struct
	tele *Telemetry

	// addrs holds the addresses of routing table peers, used when the peerstore has none.
	addrs *routingAddrs

	// closerAddrTTL is the peerstore TTL given to addresses of peers named in a reply's closer peers.
	closerAddrTTL time.Duration

	// addrFilter is applied to the addresses of peers named in a reply's closer peers.
	addrFilter AddressFilter
}

var _ coordt.Router[kadt.Key, kadt.PeerID, *pb.Message] = (*router)(nil)

func (r *router) SendMessage(ctx context.Context, to kadt.PeerID, req *pb.Message, deadline time.Time) (resp *pb.Message, err error) {
	spanOpts := []trace.SpanStartOption{
		trace.WithAttributes(tele.AttrMessageType(req.GetType().String())),
		trace.WithAttributes(tele.AttrPeerID(to.String())),
		trace.WithAttributes(tele.AttrKey(base64.RawStdEncoding.EncodeToString(req.GetKey()))),
	}
	ctx, span := r.tele.Tracer.Start(ctx, "router.SendMessage", spanOpts...)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	if err = r.ensureAddrs(peer.ID(to)); err != nil {
		return nil, err
	}

	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(ctx)
	defer cancel()

	var s network.Stream
	s, err = r.host.NewStream(ctx, peer.ID(to), r.protocolID)
	if err != nil {
		return nil, fmt.Errorf("stream creation: %w", err)
	}
	defer s.Close()

	if err = s.SetDeadline(deadline); err != nil {
		return nil, fmt.Errorf("set stream deadline: %w", err)
	}

	w := pbio.NewDelimitedWriter(s)
	reader := msgio.NewVarintReaderSize(s, network.MessageSizeMax)

	if !req.ExpectResponse() {
		err = w.WriteMsg(req)
		r.tele.SentMessages.Add(ctx, 1)
		if err != nil {
			r.tele.SentMessageErrors.Add(ctx, 1)
			return nil, fmt.Errorf("write message: %w", err)
		}
		r.tele.SentBytes.Record(ctx, int64(req.Size()))
		r.confirmAddrs(peer.ID(to))
		return nil, nil
	}

	start := time.Now()

	err = w.WriteMsg(req)
	r.tele.SentRequests.Add(ctx, 1)
	if err != nil {
		r.tele.SentRequestErrors.Add(ctx, 1)
		return nil, fmt.Errorf("write message: %w", err)
	}
	r.tele.SentBytes.Record(ctx, int64(req.Size()))

	span.End()
	ctx, span = r.tele.Tracer.Start(ctx, "router.ReadMessage", spanOpts...)

	data, err := reader.ReadMsg()
	if err != nil {
		r.tele.SentRequestErrors.Add(ctx, 1)
		return nil, fmt.Errorf("read message: %w", err)
	}

	protoResp := pb.Message{}
	if err = proto.Unmarshal(data, &protoResp); err != nil {
		r.tele.SentRequestErrors.Add(ctx, 1)
		return nil, err
	}
	r.tele.OutboundRequestLatency.Record(ctx, float64(time.Since(start))/float64(time.Millisecond))
	r.confirmAddrs(peer.ID(to))

	for _, info := range protoResp.CloserPeersAddrInfos() {
		_ = r.addToPeerStore(ctx, info, r.closerAddrTTL)
	}

	return &protoResp, err
}

func (r *router) GetClosestNodes(ctx context.Context, to kadt.PeerID, target kadt.Key, deadline time.Time) ([]kadt.PeerID, error) {
	req := &pb.Message{
		Type: pb.Message_FIND_NODE,
		Key:  target.MsgKey(),
	}

	resp, err := r.SendMessage(ctx, to, req, deadline)
	if err != nil {
		return nil, err
	}

	return resp.CloserNodes(), nil
}

// ensureAddrs adds the routing table's copy of p's addresses to the peerstore with TempAddrTTL
// when the peerstore holds none.
func (r *router) ensureAddrs(p peer.ID) error {
	ps := r.host.Peerstore()
	if len(ps.Addrs(p)) > 0 {
		return nil
	}
	held := r.addrs.get(p)
	if len(held) == 0 {
		return fmt.Errorf("no address for peer %s", p)
	}
	ps.AddAddrs(p, held, peerstore.TempAddrTTL)
	return nil
}

// confirmAddrs refreshes the routing table's copy of the addresses of p, which has just answered.
func (r *router) confirmAddrs(p peer.ID) {
	r.addrs.update(p, r.host.Peerstore().Addrs(p))
}

func (r *router) addToPeerStore(ctx context.Context, ai peer.AddrInfo, ttl time.Duration) error {
	// Don't add addresses for self or our connected peers. We have better ones.
	if ai.ID == r.host.ID() || r.host.Network().Connectedness(ai.ID) == network.Connected {
		return nil
	}

	addrs := r.addrFilter(ai.Addrs)
	if len(addrs) == 0 {
		return nil
	}

	r.host.Peerstore().AddAddrs(ai.ID, addrs, ttl)
	return nil
}
