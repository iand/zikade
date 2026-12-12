package zikade

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/ipfs/go-cid"
	ds "github.com/ipfs/go-datastore"
	record "github.com/libp2p/go-libp2p-record"
	recpb "github.com/libp2p/go-libp2p-record/pb"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/routing"
	"go.opentelemetry.io/otel/attribute"
	otel "go.opentelemetry.io/otel/trace"

	"github.com/iand/xorbie"
	"github.com/iand/xorbie/coordt"
	"github.com/probe-lab/zikade/kadt"
	"github.com/probe-lab/zikade/pb"
)

var _ routing.Routing = (*DHT)(nil)

func (d *DHT) FindPeer(ctx context.Context, id peer.ID) (peer.AddrInfo, error) {
	return d.FindPeerProgress(ctx, id, nil)
}

// FindPeerProgress is [DHT.FindPeer] with a callback invoked for each node that responds during
// the walk, in the order they respond, carrying the running query stats. onVisit may be nil.
func (d *DHT) FindPeerProgress(ctx context.Context, id peer.ID, onVisit func(node peer.ID, stats coordt.QueryStats)) (peer.AddrInfo, error) {
	ctx, span := d.tele.Tracer.Start(ctx, "DHT.FindPeer")
	defer span.End()

	// First check locally. If we are connected to the peer, return the
	// addresses from our peerstore unless the information doesn't contain any.
	//
	// This used to also match network.CanConnect ("recently connected,
	// terminated gracefully"), which go-libp2p has deprecated for removal. The
	// swarm never returns it, so that branch was already unreachable.
	switch d.host.Network().Connectedness(id) {
	case network.Connected:
		addrInfo := d.host.Peerstore().PeerInfo(id)
		if addrInfo.ID != "" && len(addrInfo.Addrs) > 0 {
			return addrInfo, nil
		}
	default:
		// we're not connected
	}

	var foundPeer peer.ID
	fn := func(ctx context.Context, visited kadt.PeerID, msg *pb.Message, stats coordt.QueryStats) error {
		if onVisit != nil {
			onVisit(visited.ID(), stats)
		}
		if visited.ID() == id {
			foundPeer = visited.ID()
			return coordt.ErrSkipRemaining
		}
		return nil
	}

	_, _, err := d.kad.QueryClosest(ctx, kadt.NewPeerID(id).Key(), fn, &xorbie.QueryOptions{NumResults: d.cfg.BucketSize})
	if err != nil {
		return peer.AddrInfo{}, fmt.Errorf("failed to run query: %w", err)
	}

	if foundPeer == "" {
		return peer.AddrInfo{}, fmt.Errorf("peer record not found")
	}

	return d.host.Peerstore().PeerInfo(foundPeer), nil
}

// Provide announces the given content and adds it to the reprovide set.
func (d *DHT) Provide(ctx context.Context, c cid.Cid, brdcst bool) error {
	b, err := d.providersBackendFor(c)
	if err != nil {
		return err
	}

	if d.provideKeys != nil {
		if err := d.provideKeys.Add(ctx, kadt.NewKey(c.Hash())); err != nil {
			return fmt.Errorf("register provide: %w", err)
		}
	}

	return d.provideOnce(ctx, b, c, brdcst)
}

// ProvideOnce announces the given content without adding it to the reprovide set.
func (d *DHT) ProvideOnce(ctx context.Context, c cid.Cid, brdcst bool) error {
	b, err := d.providersBackendFor(c)
	if err != nil {
		return err
	}

	return d.provideOnce(ctx, b, c, brdcst)
}

// providersBackendFor returns the providers backend, or an error when the DHT has none or c is
// undefined.
func (d *DHT) providersBackendFor(c cid.Cid) (Backend, error) {
	b, found := d.backends[namespaceProviders]
	if !found {
		return nil, routing.ErrNotSupported
	}

	if !c.Defined() {
		return nil, fmt.Errorf("invalid cid: undefined")
	}

	return b, nil
}

func (d *DHT) provideOnce(ctx context.Context, b Backend, c cid.Cid, brdcst bool) error {
	ctx, span := d.tele.Tracer.Start(ctx, "DHT.Provide", otel.WithAttributes(attribute.String("cid", c.String())))
	defer span.End()

	// store ourselves as one provider for that CID
	_, err := b.Store(ctx, string(c.Hash()), peer.AddrInfo{ID: d.host.ID()})
	if err != nil {
		return fmt.Errorf("storing own provider record: %w", err)
	}

	// if broadcast is "false" we won't query the DHT
	if !brdcst {
		return nil
	}

	// finally, publish the provider record to the nodes closest to the target key.
	key := kadt.NewKey(c.Hash())
	d.log.Debug("providing", "cid", c.String(), "key", key.HexString())
	stats, err := d.kad.Publish(ctx, d.provideRecord(key))
	if err != nil {
		return fmt.Errorf("publish error: %w", err)
	}

	if stats.StoreSuccess == 0 {
		return fmt.Errorf("no peers stored the provider record")
	}

	return nil
}

func (d *DHT) provideRecord(k kadt.Key) *pb.Message {
	return &pb.Message{
		Type: pb.Message_ADD_PROVIDER,
		Key:  k.MsgKey(),
		ProviderPeers: []*pb.Message_Peer{
			pb.FromAddrInfo(peer.AddrInfo{ID: d.host.ID(), Addrs: d.host.Addrs()}),
		},
	}
}

func (d *DHT) FindProvidersAsync(ctx context.Context, c cid.Cid, count int) <-chan peer.AddrInfo {
	peerOut := make(chan peer.AddrInfo)
	go d.findProvidersAsyncRoutine(ctx, c, count, peerOut)
	return peerOut
}

func (d *DHT) findProvidersAsyncRoutine(ctx context.Context, c cid.Cid, count int, out chan<- peer.AddrInfo) {
	_, span := d.tele.Tracer.Start(ctx, "DHT.findProvidersAsyncRoutine", otel.WithAttributes(attribute.String("cid", c.String()), attribute.Int("count", count)))
	defer span.End()

	defer close(out)

	// verify if this DHT supports provider records by checking
	// if a "providers" backend is registered.
	b, found := d.backends[namespaceProviders]
	if !found || !c.Defined() {
		span.RecordError(fmt.Errorf("no providers backend registered or CID undefined"))
		return
	}

	// send all providers onto the out channel until the desired count
	// was reached. If no count was specified, continue with network lookup.
	providers := map[peer.ID]struct{}{}

	// first fetch the record locally
	stored, err := b.Fetch(ctx, string(c.Hash()))
	if err != nil {
		if !errors.Is(err, ds.ErrNotFound) {
			span.RecordError(err)
			d.log.Warn("Fetching value from provider store", slog.String("cid", c.String()), slog.String("err", err.Error()))
			return
		}

		stored = &providerSet{}
	}

	ps, ok := stored.(*providerSet)
	if !ok {
		span.RecordError(err)
		d.log.Warn("Stored value is not a provider set", slog.String("cid", c.String()), slog.String("type", fmt.Sprintf("%T", stored)))
		return
	}

	for _, provider := range ps.providers {
		providers[provider.ID] = struct{}{}

		select {
		case <-ctx.Done():
			return
		case out <- provider:
		}

		if count != 0 && len(providers) == count {
			return
		}
	}

	// Craft message to send to other peers
	msg := &pb.Message{
		Type: pb.Message_GET_PROVIDERS,
		Key:  c.Hash(),
	}

	// handle node response
	fn := func(_ context.Context, id kadt.PeerID, resp *pb.Message, stats coordt.QueryStats) error {
		// loop through all providers that the remote peer returned
		for _, provider := range resp.ProviderAddrInfos() {

			// if we had already sent that peer on the channel -> do nothing
			if _, found := providers[provider.ID]; found {
				continue
			}

			// keep track that we will have sent this peer on the channel
			providers[provider.ID] = struct{}{}

			// actually send the provider information to the user
			select {
			case <-ctx.Done():
				return coordt.ErrSkipRemaining
			case out <- provider:
			}

			// if count is 0, we will wait until the query has exhausted the keyspace
			// if count isn't 0, we will stop if the number of providers we have sent
			// equals the number that the user has requested.
			if count != 0 && len(providers) == count {
				return coordt.ErrSkipRemaining
			}
		}

		return nil
	}

	_, _, err = d.kad.QueryMessage(ctx, msg, fn, &xorbie.QueryOptions{NumResults: d.cfg.BucketSize})
	if err != nil {
		span.RecordError(err)
		d.log.Warn("Failed querying", slog.String("cid", c.String()), slog.String("err", err.Error()))
		return
	}
}

// FindProviders looks up providers for c, returning up to count of them, or all it finds if count
// is not greater than zero. It reads the local provider store before walking the network.
func (d *DHT) FindProviders(ctx context.Context, c cid.Cid, count int) ([]peer.AddrInfo, error) {
	return d.FindProvidersProgress(ctx, c, count, nil)
}

// FindProvidersProgress is [DHT.FindProviders] with a callback invoked for each node that responds
// during the walk, in the order they respond, carrying the running query stats. onVisit may be nil.
func (d *DHT) FindProvidersProgress(ctx context.Context, c cid.Cid, count int, onVisit func(node peer.ID, stats coordt.QueryStats)) ([]peer.AddrInfo, error) {
	ctx, span := d.tele.Tracer.Start(ctx, "DHT.FindProviders", otel.WithAttributes(attribute.String("cid", c.String()), attribute.Int("count", count)))
	defer span.End()

	// verify that this DHT supports provider records by checking that a "providers" backend is
	// registered.
	b, found := d.backends[namespaceProviders]
	if !found {
		return nil, routing.ErrNotSupported
	}

	if !c.Defined() {
		return nil, fmt.Errorf("invalid cid: undefined")
	}

	seen := map[peer.ID]struct{}{}
	var providers []peer.AddrInfo

	// add records a provider, reporting whether the requested count has been reached.
	add := func(p peer.AddrInfo) bool {
		if _, ok := seen[p.ID]; ok {
			return false
		}
		seen[p.ID] = struct{}{}
		providers = append(providers, p)
		return count > 0 && len(providers) >= count
	}

	// fetch the providers held locally first
	stored, err := b.Fetch(ctx, string(c.Hash()))
	if err != nil {
		if !errors.Is(err, ds.ErrNotFound) {
			return nil, fmt.Errorf("fetch providers from store: %w", err)
		}
		stored = &providerSet{}
	}

	ps, ok := stored.(*providerSet)
	if !ok {
		return nil, fmt.Errorf("stored value is not a provider set, got %T", stored)
	}

	if slices.ContainsFunc(ps.providers, add) {
		return providers, nil
	}

	msg := &pb.Message{
		Type: pb.Message_GET_PROVIDERS,
		Key:  c.Hash(),
	}

	fn := func(ctx context.Context, id kadt.PeerID, resp *pb.Message, stats coordt.QueryStats) error {
		if onVisit != nil {
			onVisit(id.ID(), stats)
		}

		if slices.ContainsFunc(resp.ProviderAddrInfos(), add) {
			return coordt.ErrSkipRemaining
		}

		return nil
	}

	if _, _, err := d.kad.QueryMessage(ctx, msg, fn, &xorbie.QueryOptions{NumResults: d.cfg.BucketSize}); err != nil {
		return nil, fmt.Errorf("failed to run query: %w", err)
	}

	return providers, nil
}

// PutValue satisfies the [routing.Routing] interface and will add the given
// value to the k-closest nodes to keyStr. The parameter keyStr should have the
// format `/$namespace/$binary_id`. Namespace examples are `pk` or `ipns`. To
// identify the closest peers to keyStr, that complete string will be SHA256
// hashed.
func (d *DHT) PutValue(ctx context.Context, keyStr string, value []byte, opts ...routing.Option) error {
	ctx, span := d.tele.Tracer.Start(ctx, "DHT.PutValue")
	defer span.End()

	// first parse the routing options
	rOpt := routing.Options{} // routing config
	if err := rOpt.Apply(opts...); err != nil {
		return fmt.Errorf("apply routing options: %w", err)
	}

	// then always store the given value locally
	if err := d.putValueLocal(ctx, keyStr, value); err != nil {
		return fmt.Errorf("put value locally: %w", err)
	}

	// if the routing system should operate in offline mode, stop here
	if rOpt.Offline {
		return nil
	}

	// construct Kademlia-key. Yes, we hash the complete key string which
	// includes the namespace prefix.
	msg := &pb.Message{
		Type:   pb.Message_PUT_VALUE,
		Key:    []byte(keyStr),
		Record: record.MakePutRecord(keyStr, value),
	}

	// finally, publish the record to the nodes closest to the target key.
	stats, err := d.kad.Publish(ctx, msg)
	if err != nil {
		return fmt.Errorf("publish error: %w", err)
	}

	if stats.StoreSuccess == 0 {
		return fmt.Errorf("no peers stored the record")
	}

	return nil
}

// putValueLocal stores a value in the local datastore without reaching out to
// the network.
func (d *DHT) putValueLocal(ctx context.Context, key string, value []byte) error {
	ctx, span := d.tele.Tracer.Start(ctx, "DHT.PutValueLocal")
	defer span.End()

	ns, path, err := record.SplitKey(key)
	if err != nil {
		return fmt.Errorf("splitting key: %w", err)
	}

	b, found := d.backends[ns]
	if !found {
		return routing.ErrNotSupported
	}

	rec := record.MakePutRecord(key, value)
	rec.TimeReceived = time.Now().UTC().Format(time.RFC3339Nano)

	_, err = b.Store(ctx, path, rec)
	if err != nil {
		return fmt.Errorf("store record locally: %w", err)
	}

	return nil
}

func (d *DHT) GetValue(ctx context.Context, key string, opts ...routing.Option) ([]byte, error) {
	ctx, span := d.tele.Tracer.Start(ctx, "DHT.GetValue")
	defer span.End()

	valueChan, err := d.SearchValue(ctx, key, opts...)
	if err != nil {
		return nil, err
	}

	var best []byte
	for val := range valueChan {
		best = val
	}

	if ctx.Err() != nil {
		return best, ctx.Err()
	}

	if best == nil {
		return nil, routing.ErrNotFound
	}

	return best, nil
}

// SearchValue will search in the DHT for keyStr. keyStr must have the form
// `/$namespace/$binary_id`
func (d *DHT) SearchValue(ctx context.Context, keyStr string, options ...routing.Option) (<-chan []byte, error) {
	_, span := d.tele.Tracer.Start(ctx, "DHT.SearchValue")
	defer span.End()

	// first parse the routing options
	rOpt := &routing.Options{} // routing config
	if err := rOpt.Apply(options...); err != nil {
		return nil, fmt.Errorf("apply routing options: %w", err)
	}

	ns, path, err := record.SplitKey(keyStr)
	if err != nil {
		return nil, fmt.Errorf("splitting key: %w", err)
	}

	b, found := d.backends[ns]
	if !found {
		return nil, routing.ErrNotSupported
	}

	val, err := b.Fetch(ctx, path)
	if err != nil {
		if !errors.Is(err, ds.ErrNotFound) {
			return nil, fmt.Errorf("fetch from backend: %w", err)
		}

		if rOpt.Offline {
			return nil, routing.ErrNotFound
		}

		out := make(chan []byte)
		go d.searchValueRoutine(ctx, b, ns, path, rOpt, out)
		return out, nil
	}

	rec, ok := val.(*recpb.Record)
	if !ok {
		return nil, fmt.Errorf("expected *recpb.Record from backend, got: %T", val)
	}

	if rOpt.Offline {
		out := make(chan []byte, 1)
		defer close(out)
		out <- rec.GetValue()
		return out, nil
	}

	out := make(chan []byte)
	go func() {
		select {
		case out <- rec.GetValue():
		case <-ctx.Done():
			close(out)
			return
		}
		d.searchValueRoutine(ctx, b, ns, path, rOpt, out)
	}()

	return out, nil
}

func (d *DHT) searchValueRoutine(ctx context.Context, backend Backend, ns string, path string, ropt *routing.Options, out chan<- []byte) {
	_, span := d.tele.Tracer.Start(ctx, "DHT.searchValueRoutine")
	defer span.End()
	defer close(out)

	routingKey := []byte(newRoutingKey(ns, path))

	req := &pb.Message{
		Type: pb.Message_GET_VALUE,
		Key:  routingKey,
	}

	// The currently known best value for /$ns/$path
	var best []byte

	// Peers that we identified to hold stale records
	var fixupPeers []kadt.PeerID

	// The peers that returned the best value, keyed by their peer ID
	quorumPeers := map[peer.ID]kadt.PeerID{}

	// The quorum that we require for terminating the query. This number tells
	// us how many peers must have responded with the "best" value before we
	// cancel the query.
	quorum := d.getQuorum(ropt)

	fn := func(evCtx context.Context, id kadt.PeerID, resp *pb.Message, stats coordt.QueryStats) error {
		rec := resp.GetRecord()
		if rec == nil {
			return nil
		}

		if !bytes.Equal(routingKey, rec.GetKey()) {
			return nil
		}

		idx, _ := backend.Validate(evCtx, path, best, rec.GetValue())
		switch idx {
		case 0: // "best" is still the best value
			if bytes.Equal(best, rec.GetValue()) {
				quorumPeers[id.ID()] = id
			}

		case 1: // rec.GetValue() is better than our current "best"

			// We have identified a better record. All peers that were currently
			// in our set of quorum peers need to be updated wit this new record
			for _, p := range quorumPeers {
				fixupPeers = append(fixupPeers, p)
			}

			// re-initialize the quorum peers set for this new record
			quorumPeers = map[peer.ID]kadt.PeerID{}
			quorumPeers[id.ID()] = id

			// submit the new value to the user
			best = rec.GetValue()
			select {
			case out <- best:
			case <-ctx.Done():
				return coordt.ErrSkipRemaining
			}
		case -1: // "best" and rec.GetValue() are both invalid
			return nil

		default:
			d.log.Warn("unexpected validate index", slog.Int("idx", idx))
		}

		// Check if we have reached the quorum
		if len(quorumPeers) == quorum {
			return coordt.ErrSkipRemaining
		}

		return nil
	}

	_, _, err := d.kad.QueryMessage(ctx, req, fn, &xorbie.QueryOptions{
		NumResults:         d.cfg.BucketSize,
		RequestConcurrency: d.cfg.Query.ValueRequestConcurrency,
	})
	if err != nil {
		d.warnErr(err, "Search value query failed")
		return
	}

	// check if we have peers that we found to hold stale records. If so,
	// update them asynchronously.
	if len(fixupPeers) == 0 || !d.track() {
		return
	}

	go func() {
		defer d.goroutines.Done()
		msg := &pb.Message{
			Type:   pb.Message_PUT_VALUE,
			Key:    routingKey,
			Record: record.MakePutRecord(string(routingKey), best),
		}

		ctx, cancel := context.WithTimeout(d.lifetime, d.cfg.Query.Timeout)
		defer cancel()
		if _, err := d.kad.PublishStatic(ctx, msg, fixupPeers, len(fixupPeers)); err != nil {
			d.log.Warn("Failed updating peer")
		}
	}()
}

// quorumOptionKey is a struct that is used as a routing options key to pass
// the desired quorum value into, e.g., SearchValue or GetValue.
type quorumOptionKey struct{}

// RoutingQuorum accepts the desired quorum that is required to terminate the
// search query. The quorum value must not be negative but can be 0 in which
// case we continue the query until we have exhausted the keyspace. If no
// quorum is specified, the [Config.DefaultQuorum] value will be used.
func RoutingQuorum(n int) routing.Option {
	return func(opts *routing.Options) error {
		if n < 0 {
			return fmt.Errorf("quorum must not be negative")
		}

		if opts.Other == nil {
			opts.Other = make(map[any]any, 1)
		}

		opts.Other[quorumOptionKey{}] = n

		return nil
	}
}

// getQuorum extracts the quorum value from the given routing options and
// returns [Config.DefaultQuorum] if no quorum value is present.
func (d *DHT) getQuorum(opts *routing.Options) int {
	quorum, ok := opts.Other[quorumOptionKey{}].(int)
	if !ok {
		quorum = d.cfg.Query.DefaultQuorum
	}

	return quorum
}

// Bootstrap starts a bootstrap of the routing table from the configured bootstrap peers.
// The DHT also bootstraps itself whenever its routing table is short of nodes, so calling
// this is not required.
func (d *DHT) Bootstrap(ctx context.Context) error {
	ctx, span := d.tele.Tracer.Start(ctx, "DHT.Bootstrap")
	defer span.End()
	d.log.Info("Starting bootstrap")

	return d.kad.Bootstrap(ctx)
}

// verifyStoredRecord checks that a remote node stored the record it was sent.
// Only PUT_VALUE draws an echoed record back.
func verifyStoredRecord(req, resp *pb.Message) error {
	if req.GetType() != pb.Message_PUT_VALUE {
		return nil
	}

	if resp == nil {
		return fmt.Errorf("no response to PUT_VALUE")
	}

	if !bytes.Equal(resp.GetRecord().GetValue(), req.GetRecord().GetValue()) {
		return fmt.Errorf("record not stored correctly")
	}

	return nil
}
