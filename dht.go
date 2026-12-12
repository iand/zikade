package zikade

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ipfs/go-datastore/trace"
	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"

	"github.com/iand/xorbie"
	"github.com/iand/xorbie/netsize"
	"github.com/iand/xorbie/routing"
	"github.com/probe-lab/zikade/internal/cplutil"
	"github.com/probe-lab/zikade/kadt"
	"github.com/probe-lab/zikade/pb"
	"github.com/probe-lab/zikade/tele"
)

// aminoCoordinator is the neutral coordinator instantiated for the Amino wire types.
type aminoCoordinator = xorbie.Coordinator[kadt.Key, kadt.PeerID, *pb.Message]

// DHT is an implementation of Kademlia with S/Kademlia modifications.
// It is used to implement the base Routing module.
type DHT struct {
	// host holds a reference to the underlying libp2p host
	host host.Host

	// cfg holds a reference to the DHT configuration struct
	cfg *Config

	// mode indicates the current mode the DHT operates in. This can differ from
	// the desired mode if set to auto-client or auto-server. The desired mode
	// can be configured via the Config struct.
	modeMu sync.RWMutex
	mode   mode

	// kad is a reference to the coordinator
	kad *aminoCoordinator

	// router sends the coordinator's requests and those passed to SendMessage.
	router *router

	// routingAddrs holds the addresses of routing table peers, kept in step by routingNotifier.
	routingAddrs *routingAddrs

	// routingNotifier receives the coordinator's routing notifications.
	routingNotifier *routingNotifier

	// rt holds a reference to the routing table implementation. This can be
	// configured via the Config struct.
	rt routing.RoutingTableCpl[kadt.Key, kadt.PeerID]

	// backends
	backends map[string]Backend

	// datastore is the store the Amino backends and the provide set share.
	datastore Datastore

	// ownsDatastore is true when New created the datastore.
	ownsDatastore bool

	// provideKeys holds the Kademlia keys of the CIDs passed to Provide, so the region survey
	// can reprovide them.
	provideKeys *providerKeystore

	// ownProviders is the providers backend created by New, or nil when [Config.Backends] supplies
	// the backends.
	ownProviders *ProvidersBackend

	// log is a convenience accessor to the logging instance. It gets the value
	// of the logger field from the configuration.
	log *slog.Logger

	// sub holds a subscription to the libp2p event bus. The DHT subscribes to
	// these events in networkEventsSubscription and consumes them
	// asynchronously in consumeNetworkEvents.
	sub event.Subscription

	// tele holds a reference to a telemetry struct
	tele *Telemetry

	// indicates whether this DHT instance was stopped ([DHT.Close] was called).
	stopped atomic.Bool

	// stopMu orders the start of a tracked goroutine against Close setting stopped.
	stopMu sync.RWMutex

	// goroutines counts the DHT's own goroutines that Close waits for.
	goroutines sync.WaitGroup

	// lifetime is the context of work the DHT starts for itself, which Close cancels.
	lifetime       context.Context
	cancelLifetime context.CancelFunc
}

// New constructs a new [DHT] for the given underlying host and with the given
// configuration. Use [DefaultConfig] to construct a configuration.
func New(h host.Host, cfg *Config) (_ *DHT, err error) {
	if cfg == nil {
		cfg = DefaultConfig()
	} else if err = cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate DHT config: %w", err)
	}

	d := &DHT{
		host: h,
		cfg:  cfg,
		log:  cfg.Logger,
	}
	d.lifetime, d.cancelLifetime = context.WithCancel(context.Background())
	defer func() {
		if err != nil {
			d.closeFailedNew()
		}
	}()

	nid := kadt.NewPeerID(d.host.ID())

	// Use the configured routing table if it was provided
	if cfg.RoutingTable != nil {
		d.rt = cfg.RoutingTable
	} else if d.rt, err = DefaultRoutingTable(nid); err != nil {
		return nil, fmt.Errorf("new trie routing table: %w", err)
	}

	// initialize a new telemetry struct
	d.tele, err = NewTelemetry(cfg.MeterProvider, cfg.TracerProvider)
	if err != nil {
		return nil, fmt.Errorf("init telemetry: %w", err)
	}

	if err := registerRoutingTableMetrics(cfg.MeterProvider, d.rt); err != nil {
		return nil, fmt.Errorf("register routing table metrics: %w", err)
	}

	// initialize backends
	if len(cfg.Backends) != 0 {
		d.backends = maps.Clone(cfg.Backends)
	} else if cfg.ProtocolID == ProtocolIPFS {
		d.backends, err = d.initAminoBackends()
		if err != nil {
			return nil, fmt.Errorf("init amino backends: %w", err)
		}
	}

	// wrap all backends with tracing
	for ns, be := range d.backends {
		d.backends[ns] = traceWrapBackend(ns, be, d.tele.Tracer)
	}

	if d.datastore != nil {
		d.provideKeys, err = newProviderKeystore(context.Background(), d.datastore)
		if err != nil {
			return nil, fmt.Errorf("new provider keystore: %w", err)
		}
	}

	// instantiate a new Kademlia DHT coordinator.
	coordCfg := xorbie.DefaultCoordinatorConfig[kadt.Key, kadt.PeerID, *pb.Message]()
	coordCfg.Logger = cfg.Logger
	coordCfg.MeterProvider = cfg.MeterProvider
	coordCfg.TracerProvider = cfg.TracerProvider
	coordCfg.ReplicationFactor = cfg.BucketSize
	coordCfg.MaxCloserNodes = cfg.maxCloserPeers()

	coordCfg.Query.Logger = cfg.Logger.With("behaviour", "query")
	coordCfg.Query.Concurrency = cfg.Query.Concurrency
	coordCfg.Query.Timeout = cfg.Query.Timeout
	coordCfg.Query.RequestConcurrency = cfg.Query.RequestConcurrency
	coordCfg.Query.RequestTimeout = cfg.Query.RequestTimeout

	coordCfg.Routing.Logger = cfg.Logger.With("behaviour", "routing")
	coordCfg.Routing.BootstrapPeers = d.addBootstrapPeers()
	coordCfg.Routing.BootstrapMinimumPopulation = cfg.BootstrapMinimumPopulation
	coordCfg.Routing.EnableExplore = true
	coordCfg.Routing.ExploreCplFunc = cplutil.GenRandPeerID

	coordCfg.Publish.Logger = cfg.Logger.With("behaviour", "publish")
	coordCfg.Publish.VerifyResponse = verifyStoredRecord
	coordCfg.Publish.PoolConcurrency = cfg.Publish.Concurrency
	coordCfg.Publish.OptimisticRequestConcurrency = cfg.Publish.OptimisticRequestConcurrency
	coordCfg.Publish.FollowUpRequestConcurrency = cfg.Publish.FollowUpRequestConcurrency
	if d.provideKeys != nil {
		coordCfg.Publish.Keystore = d.provideKeys
		coordCfg.Publish.RecordSource = d.provideRecord
		coordCfg.Publish.SurveyTargetFunc = cplutil.GenRandKeyForPrefix
		coordCfg.Publish.EnableSurvey = cfg.EnableProviderReprovide
		coordCfg.Publish.SurveyInterval = cfg.ReprovideInterval
		coordCfg.Publish.SurveyInitialPrefixLen = cfg.ReprovideRegionPrefixBits
		coordCfg.Publish.SurveyMinPopulation = cfg.BucketSize
		coordCfg.Publish.SurveyMaxPopulation = 2 * cfg.BucketSize
	}

	coordCfg.Network.Logger = cfg.Logger.With("behaviour", "network")
	coordCfg.Network.Capacity = cfg.Network.Capacity
	coordCfg.Network.NodeCapacity = cfg.Network.NodeCapacity

	d.routingAddrs = newRoutingAddrs()
	d.router = &router{
		host:           h,
		protocolID:     cfg.ProtocolID,
		tele:           d.tele,
		logger:         cfg.Logger,
		addrs:          d.routingAddrs,
		closerAddrTTL:  cfg.CloserPeersAddrTTL,
		addrFilter:     cfg.AddressFilter,
		maxCloserPeers: cfg.maxCloserPeers(),
	}
	d.kad, err = xorbie.NewCoordinator(kadt.NewPeerID(d.host.ID()), d.router, d.rt, coordCfg)
	if err != nil {
		return nil, fmt.Errorf("new coordinator: %w", err)
	}
	d.routingNotifier = &routingNotifier{addrs: d.routingAddrs, book: h.Peerstore()}
	d.kad.SetRoutingNotifier(d.routingNotifier)

	// determine mode to start in
	switch cfg.Mode {
	case ModeOptClient, ModeOptAutoClient:
		d.setClientMode()
	case ModeOptServer, ModeOptAutoServer:
		d.setServerMode()
	default:
		// should never happen because of the configuration validation above
		return nil, fmt.Errorf("invalid dht mode %s", cfg.Mode)
	}

	// create subscription to various network events
	d.sub, err = d.networkEventsSubscription()
	if err != nil {
		return nil, fmt.Errorf("failed subscribing to event bus: %w", err)
	}

	// consume these events asynchronously
	d.goroutines.Go(func() { d.consumeNetworkEvents(d.sub) })

	// the coordinator and provider garbage collection start after the last step of New that
	// can fail, and the coordinator after its routing notifier is set, so that the notifier
	// receives every routing update
	if err := d.kad.Start(); err != nil {
		return nil, fmt.Errorf("start coordinator: %w", err)
	}
	if d.ownProviders != nil {
		d.ownProviders.StartGarbageCollection()
	}

	return d, nil
}

// retainOwnProviderRecord reports whether p is this node and key is in the provide set.
func (d *DHT) retainOwnProviderRecord(ctx context.Context, key string, p peer.ID) bool {
	if p != d.host.ID() || d.provideKeys == nil {
		return false
	}

	ok, err := d.provideKeys.Has(ctx, kadt.NewKey([]byte(key)))
	if err != nil {
		d.warnErr(err, "failed checking provide set, keeping own provider record")
		return true
	}
	return ok
}

func (d *DHT) track() bool {
	d.stopMu.RLock()
	defer d.stopMu.RUnlock()
	if d.stopped.Load() {
		return false
	}
	d.goroutines.Add(1)
	return true
}

// addBootstrapPeers records the addresses of the configured bootstrap peers in the
// peerstore and returns their ids. The addresses must be known before the coordinator
// runs, since it starts bootstraps automatically.
func (d *DHT) addBootstrapPeers() []kadt.PeerID {
	ids := make([]kadt.PeerID, len(d.cfg.BootstrapPeers))
	for i, addrInfo := range d.cfg.BootstrapPeers {
		ids[i] = kadt.NewPeerID(addrInfo.ID)
		// TODO: how to handle TTL if BootstrapPeers become dynamic and don't
		// point to stable peers or consist of ephemeral peers that we have
		// observed during a previous run.
		d.host.Peerstore().AddAddrs(addrInfo.ID, addrInfo.Addrs, peerstore.PermanentAddrTTL)
	}
	return ids
}

// initAminoBackends initializes the default backends for the Amino DHT. This
// includes the ipns, public key, and providers backends. A [DHT] with these
// backends will support these three record types.
func (d *DHT) initAminoBackends() (map[string]Backend, error) {
	var (
		err    error
		dstore Datastore
	)

	if d.cfg.Datastore != nil {
		dstore = d.cfg.Datastore
	} else if dstore, err = InMemoryDatastore(); err != nil {
		return nil, fmt.Errorf("new default datastore: %w", err)
	} else {
		d.ownsDatastore = true
	}

	// wrap datastore in open telemetry tracing
	dstore = trace.New(dstore, d.tele.Tracer)
	d.datastore = dstore

	pbeCfg, err := DefaultProviderBackendConfig()
	if err != nil {
		return nil, fmt.Errorf("default provider config: %w", err)
	}
	pbeCfg.Logger = d.cfg.Logger
	pbeCfg.AddressFilter = d.cfg.AddressFilter
	pbeCfg.Tele = d.tele
	pbeCfg.Retain = d.retainOwnProviderRecord

	pbe, err := NewBackendProvider(d.host.Peerstore(), dstore, pbeCfg)
	if err != nil {
		return nil, fmt.Errorf("new provider backend: %w", err)
	}
	d.ownProviders = pbe

	rbeCfg, err := DefaultRecordBackendConfig()
	if err != nil {
		return nil, fmt.Errorf("default provider config: %w", err)
	}
	rbeCfg.Logger = d.cfg.Logger
	rbeCfg.Tele = d.tele

	ipnsBe, err := NewBackendIPNS(dstore, d.host.Peerstore(), rbeCfg)
	if err != nil {
		return nil, fmt.Errorf("new ipns backend: %w", err)
	}

	pkBe, err := NewBackendPublicKey(dstore, rbeCfg)
	if err != nil {
		return nil, fmt.Errorf("new public key backend: %w", err)
	}

	return map[string]Backend{
		namespaceIPNS:      ipnsBe,
		namespacePublicKey: pkBe,
		namespaceProviders: pbe,
	}, nil
}

// closeFailedNew releases what a failed [New] created and leaves the backends supplied in
// [Config.Backends] open for the caller.
func (d *DHT) closeFailedNew() {
	if len(d.cfg.Backends) != 0 {
		d.backends = nil
	}
	_ = d.Close()
}

// Close stops the DHT, waits for its goroutines to exit and releases its resources.
func (d *DHT) Close() error {
	d.stopMu.Lock()
	alreadyStopped := d.stopped.Swap(true)
	d.stopMu.Unlock()
	if alreadyStopped {
		return nil
	}

	d.modeMu.Lock()
	d.host.RemoveStreamHandler(d.cfg.ProtocolID)
	d.modeMu.Unlock()

	if d.sub != nil {
		if err := d.sub.Close(); err != nil {
			d.debugErr(err, "failed closing event bus subscription")
		}
	}

	// kill all active streams using the DHT protocol.
	for _, c := range d.host.Network().Conns() {
		for _, s := range c.GetStreams() {
			if s.Protocol() != d.cfg.ProtocolID {
				continue
			}

			if err := s.Reset(); err != nil {
				d.debugErr(err, "failed closing stream")
			}
		}
	}

	d.cancelLifetime()
	if d.kad != nil {
		if err := d.kad.Close(); err != nil {
			d.debugErr(err, "failed closing coordinator")
		}
	}

	d.goroutines.Wait()

	for ns, b := range d.backends {
		closer, ok := b.(io.Closer)
		if !ok {
			continue
		}

		if err := closer.Close(); err != nil {
			d.warnErr(err, "failed closing backend", "namespace", ns)
		}
	}

	if d.ownsDatastore {
		if err := d.datastore.Close(); err != nil {
			d.warnErr(err, "failed closing in memory datastore")
		}
	}

	return nil
}

// setServerMode advertises (via libp2p identify updates) that we are able to
// respond to DHT queries for the configured protocol and sets the appropriate
// stream handler. This method is safe to call even if the DHT is already in
// server mode.
func (d *DHT) setServerMode() {
	d.modeMu.Lock()
	defer d.modeMu.Unlock()
	if d.stopped.Load() {
		return
	}

	d.log.Info("Activating DHT server mode")

	d.mode = modeServer
	d.host.SetStreamHandler(d.cfg.ProtocolID, d.streamHandler)
}

// setClientMode stops advertising (and rescinds advertisements via libp2p
// identify updates) that we are able to respond to DHT queries for the
// configured protocol and removes the registered stream handlers. We also kill
// all inbound streams that were utilizing the handled protocols. If we are
// already in client mode, this method is a no-op. This method is safe to call
// even if the DHT is already in client mode.
func (d *DHT) setClientMode() {
	d.modeMu.Lock()
	defer d.modeMu.Unlock()
	if d.stopped.Load() {
		return
	}

	d.log.Info("Activating DHT client mode")

	d.mode = modeClient
	d.host.RemoveStreamHandler(d.cfg.ProtocolID)

	// kill all active inbound streams using the DHT protocol. Note that if we
	// request something from a remote peer behind a NAT that succeeds with a
	// connection reversal, the connection would be inbound but the stream would
	// still be outbound and therefore not reset here.
	for _, c := range d.host.Network().Conns() {
		for _, s := range c.GetStreams() {

			if s.Protocol() != d.cfg.ProtocolID {
				continue
			}

			switch s.Stat().Direction {
			case network.DirUnknown:
			case network.DirInbound:
			case network.DirOutbound:
				// don't reset outbound connections because these are queries
				// that we have initiated.
				continue
			}

			if err := s.Reset(); err != nil {
				d.debugErr(err, "failed closing stream")
			}
		}
	}
}

// warnErr is a helper method that uses the slogger of the DHT and writes a
// warning log line with the given message alongside the error. args is a list of
// key/value pairs or slog.Attrs that will be included with the log message. If the error
// is nil, this method is a no-op.
func (d *DHT) warnErr(err error, msg string, args ...any) {
	if err == nil {
		return
	}

	if len(args) == 0 {
		d.log.Warn(msg, tele.LogAttrError(err))
		return
	}
	d.log.With(args...).Warn(msg, tele.LogAttrError(err))
}

// debugErr is a helper method that uses the slogger of the DHT and writes a
// debug log line with the given message alongside the error. args is a list of
// key/value pairs or slog.Attrs that will be included with the log message. If the error
// is nil, this method is a no-op.
func (d *DHT) debugErr(err error, msg string, args ...any) {
	if err == nil {
		return
	}
	if len(args) == 0 {
		d.log.Debug(msg, tele.LogAttrError(err))
		return
	}
	d.log.With(args...).Debug(msg, tele.LogAttrError(err))
}

// NetworkSize reports the estimated number of nodes in the network, measured from the results
// of the lookups this DHT has performed. It returns [netsize.ErrNotEnoughData] when too few
// lookups have completed for an estimate to be made.
func (d *DHT) NetworkSize() (netsize.Estimate, error) {
	return d.kad.NetworkSize()
}

// SendMessage sends req to p on a new stream and returns the response, or a nil response for a
// message that draws none, such as ADD_PROVIDER.
//
// The stream deadline is the earlier of the context deadline and [QueryConfig.RequestTimeout]
// from now. The response is returned unchecked; a PUT_VALUE response echoes the record the peer
// stored. Closer peers in the response are added to the peerstore, unless the response holds
// more than [Config.MaxCloserPeers], in which case it is rejected with an error and none are.
func (d *DHT) SendMessage(ctx context.Context, p peer.ID, req *pb.Message) (*pb.Message, error) {
	if req == nil {
		return nil, fmt.Errorf("nil request")
	}

	deadline := time.Now().Add(d.cfg.Query.RequestTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}

	return d.router.SendMessage(ctx, kadt.NewPeerID(p), req, deadline)
}

// AddAddresses suggests peers and their associated addresses to be added to the routing table.
// Addresses that pass [Config.AddressFilter] are added to the peerstore with the supplied time
// to live.
func (d *DHT) AddAddresses(ctx context.Context, ais []peer.AddrInfo, ttl time.Duration) error {
	ctx, span := d.tele.Tracer.Start(ctx, "DHT.AddAddresses")
	defer span.End()

	ids := make([]kadt.PeerID, 0, len(ais))

	ps := d.host.Peerstore()
	for _, ai := range ais {
		ps.AddAddrs(ai.ID, d.cfg.AddressFilter(ai.Addrs), ttl)
		ids = append(ids, kadt.NewPeerID(ai.ID))
	}

	return d.kad.AddNodes(ctx, ids)
}

// typedBackend returns the backend at the given namespace. It is casted to the
// provided type. If the namespace doesn't exist or the type cast failed, this
// function returns an error. Can't be a method on [DHT] because of the generic
// type constraint [0].
//
// This method is only used in tests and the [DHT.Close] method. It would be
// great if we wouldn't need this method.
//
// [0]: https://github.com/golang/go/issues/49085
func typedBackend[T Backend](d *DHT, namespace string) (T, error) {
	// check if backend was registered
	be, found := d.backends[namespace]
	if !found {
		return *new(T), fmt.Errorf("backend for namespace %s not found", namespace)
	}

	// try to cast to the desired type
	cbe, ok := be.(T) // casted backend
	if !ok {
		// that didn't work... check if the desired backend was wrapped
		// into a traced backend
		tbe, ok := be.(*tracedBackend)
		if !ok {
			return *new(T), fmt.Errorf("backend at namespace is no traced backend nor %T", *new(T))
		}

		cbe, ok := tbe.backend.(T)
		if !ok {
			return *new(T), fmt.Errorf("traced backend doesn't contain %T", *new(T))
		}

		return cbe, nil
	}

	return cbe, nil
}
