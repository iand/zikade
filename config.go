package zikade

import (
	"fmt"
	"log/slog"
	"time"

	ds "github.com/ipfs/go-datastore"
	leveldb "github.com/ipfs/go-ds-leveldb"
	"github.com/ipfs/go-libdht/kad/triert"
	logging "github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/core/protocol"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap/exp/zapslog"

	"github.com/iand/xorbie/routing"
	"github.com/probe-lab/zikade/internal/cplutil"
	"github.com/probe-lab/zikade/kadt"
)

// ServiceName is used to scope incoming streams for the resource manager.
const ServiceName = "libp2p.DHT"

const (
	// ProtocolIPFS is the protocol identifier for the main Amino DHT network.
	// If the DHT is configured with this protocol, you must configure backends
	// for IPNS, Public Key, and provider records (ipns, pk, and providers
	// namespaces). Configuration validation will fail if backends are missing.
	ProtocolIPFS protocol.ID = "/ipfs/kad/1.0.0"

	// ProtocolFilecoin is the protocol identifier for Filecoin mainnet. If this
	// protocol is configured, the DHT won't automatically add support for any
	// of the above record types.
	ProtocolFilecoin protocol.ID = "/fil/kad/testnetnet/kad/1.0.0"
)

type (
	// ModeOpt describes in which mode this [DHT] process should operate in.
	// Possible options are client, server, and any variant that switches
	// between both automatically based on public reachability. The [DHT] receives
	// reachability updates from libp2p via the EvtLocalReachabilityChanged
	// event. A [DHT] that operates in client mode won't register a stream handler
	// for incoming requests and therefore won't store, e.g., any provider or
	// IPNS records. A [DHT] in server mode, on the other hand, does all of that.
	//
	// The unexported "mode" type, on the other hand, captures the current state
	// that the [DHT] is in. This can either be client or server.
	ModeOpt string

	// mode describes in which mode the [DHT] currently operates. Because the [ModeOpt]
	// type has options that automatically switch between client and server mode
	// based on public connectivity, the [DHT] mode at any point in time can differ
	// from the desired mode. Therefore, we define this second mode type that
	// only has the two forms: client or server.
	mode string

	// Datastore is an interface definition that gathers the datastore
	// requirements. The [DHT] requires the datastore to support batching and
	// transactions. Example datastores that implement both features are leveldb
	// and badger. leveldb can also be used in memory - this is used as the
	// default datastore.
	Datastore interface {
		ds.Datastore
		ds.BatchingFeature
		ds.TxnFeature
	}

	AddressFilter func([]ma.Multiaddr) []ma.Multiaddr
)

const (
	// ModeOptClient configures the DHT to only operate in client mode
	// regardless of potential public reachability.
	ModeOptClient ModeOpt = "client"

	// ModeOptServer configures the DHT to always operate in server mode
	// regardless of potentially not being publicly reachable.
	ModeOptServer ModeOpt = "server"

	// ModeOptAutoClient configures the DHT to start operating in client mode
	// and if publicly reachability is detected to switch to server mode.
	ModeOptAutoClient ModeOpt = "auto-client"

	// ModeOptAutoServer configures the DHT to start operating in server mode,
	// and if it is detected that we don't have public reachability switch
	// to client mode.
	ModeOptAutoServer ModeOpt = "auto-server"

	// modeClient means that the [DHT] is currently operating in client [mode].
	// For more information, check ModeOpt documentation.
	modeClient mode = "client"

	// modeServer means that the [DHT] is currently operating in server [mode].
	// For more information, check ModeOpt documentation.
	modeServer mode = "server"
)

// Config contains all the configuration options for a [DHT]. Use [DefaultConfig]
// to build up your own configuration struct. The [DHT] constructor [New] uses the
// below method [*Config.Validate] to test for violations of configuration invariants.
type Config struct {
	// Mode defines if the DHT should operate as a server or client or switch
	// between both automatically (see ModeOpt).
	Mode ModeOpt

	// Query holds the configuration used for queries managed by the DHT.
	Query *QueryConfig

	// Publish holds the configuration used for the provider records and values the DHT stores
	// with other peers.
	Publish *PublishConfig

	// Network holds the limits on the requests the DHT has queued or in flight to other peers.
	Network *NetworkConfig

	// BucketSize determines the number of closer peers to return
	BucketSize int

	// MaxCloserPeers is the most closer peers a reply may hold before it is rejected as
	// invalid and the request counted as failed. Zero means twice BucketSize.
	MaxCloserPeers int

	// BootstrapPeers is the list of peers that should be used to bootstrap
	// into the DHT network.
	BootstrapPeers []peer.AddrInfo

	// BootstrapMinimumPopulation is the routing table population below which the DHT
	// bootstraps itself from BootstrapPeers, without [DHT.Bootstrap] being called. Zero
	// means the DHT only bootstraps when it is asked to.
	BootstrapMinimumPopulation int

	// ProtocolID represents the DHT [protocol] we can query with and respond to.
	//
	// [protocol]: https://docs.libp2p.io/concepts/fundamentals/protocols/
	ProtocolID protocol.ID

	// RoutingTable holds a reference to the specific routing table
	// implementation that this DHT should use. If this field is nil, the
	// [triert.TrieRT] routing table will be used. This field will be nil
	// in the default configuration because a routing table requires information
	// about the local node.
	RoutingTable kadt.RoutingTable

	// The Backends field holds a map of key namespaces to their corresponding
	// backend implementation. For example, if we received an IPNS record, the
	// key will have the form "/ipns/$binary_id". We will forward the handling
	// of this record to the corresponding backend behind the "ipns" key in this
	// map. A backend does record validation and handles the storage of the
	// record. If this map stays empty, it will be populated with the default
	// IPNS ([NewBackendIPNS]), PublicKey ([NewBackendPublicKey]), and
	// Providers ([NewBackendProvider]) backends.
	//
	// Backends that implement the [io.Closer] interface will get closed when
	// the DHT is closed.
	Backends map[string]Backend

	// Datastore will be used to construct the default backends. If this is nil,
	// an in-memory leveldb from [InMemoryDatastore] will be used for all
	// backends.
	// If you want to use individual datastores per backend, you will need to
	// construct them individually and register them with the above Backends
	// map. Note that if you configure the DHT to use [ProtocolIPFS] it is
	// required to register backends for the ipns, pk, and providers namespaces.
	//
	// This datastore must be thread-safe.
	Datastore Datastore

	// Logger can be used to configure a custom structured logger instance.
	// By default go.uber.org/zap is used (wrapped in ipfs/go-log).
	Logger *slog.Logger

	// TimeoutStreamIdle is the duration we're reading from a stream without
	// receiving before closing/resetting it. The timeout gets reset every time
	// we have successfully read a message from the stream.
	TimeoutStreamIdle time.Duration

	// CloserPeersAddrTTL is how long the peerstore holds the addresses of peers named in the
	// closer peers of a reply. These addresses are unauthenticated, so the TTL only needs to
	// cover the dials made by the lookup that received them.
	CloserPeersAddrTTL time.Duration

	// AddressFilter selects the addresses the DHT accepts from other peers and serves to them.
	// It applies to the closer peers in replies, to [DHT.AddAddresses], to the closer peers
	// and provider records the DHT serves, and to provider records it stores. It does not
	// apply to BootstrapPeers or to addresses the host learns for itself, such as through
	// identify. The default, [AddrFilterPrivate], removes private addresses.
	AddressFilter AddressFilter

	// MeterProvider provides access to named Meter instances. It's used to,
	// e.g., expose prometheus metrics. Check out the [opentelemetry docs]:
	//
	// [opentelemetry docs]: https://opentelemetry.io/docs/specs/otel/metrics/api/#meterprovider
	MeterProvider metric.MeterProvider

	// TracerProvider provides Tracers that are used by instrumentation code to
	// trace computational workflows. Check out the [opentelemetry docs]:
	//
	// The default is the global provider from [otel.GetTracerProvider]. Set it to the provider
	// from [go.opentelemetry.io/otel/trace/noop.NewTracerProvider] to turn tracing off.
	//
	// [opentelemetry docs]: https://opentelemetry.io/docs/concepts/signals/traces/#tracer-provider
	TracerProvider trace.TracerProvider

	// EnableProviderReprovide runs the region survey that reprovides the CIDs passed to
	// [DHT.Provide] on the ReprovideInterval schedule.
	EnableProviderReprovide bool

	// ReprovideInterval is the time within which every region holding a provided CID is
	// reprovided once.
	ReprovideInterval time.Duration

	// ReprovideRegionPrefixBits is the prefix length the reprovide region map is seeded with,
	// giving 2^ReprovideRegionPrefixBits regions to survey.
	ReprovideRegionPrefixBits int
}

// DefaultConfig returns a configuration struct that can be used as-is to
// instantiate a fully functional [DHT] client. All fields that are nil require
// some additional information to instantiate. The default values for these
// fields come from separate top-level methods prefixed with Default.
func DefaultConfig() *Config {
	return &Config{
		Mode:                       ModeOptAutoClient,
		BucketSize:                 20, // MAGIC
		BootstrapPeers:             DefaultBootstrapPeers(),
		BootstrapMinimumPopulation: 10, // MAGIC
		ProtocolID:                 ProtocolIPFS,
		RoutingTable:               nil,                  // nil because a routing table requires information about the local node. triert.TrieRT will be used if this field is nil.
		Backends:                   map[string]Backend{}, // if empty and [ProtocolIPFS] is used, it'll be populated with the ipns, pk and providers backends
		Datastore:                  nil,
		Logger:                     slog.New(zapslog.NewHandler(logging.Logger("dht").Desugar().Core())),
		TimeoutStreamIdle:          time.Minute, // MAGIC
		CloserPeersAddrTTL:         peerstore.TempAddrTTL,
		AddressFilter:              AddrFilterPrivate,
		MeterProvider:              otel.GetMeterProvider(),
		TracerProvider:             otel.GetTracerProvider(),
		EnableProviderReprovide:    true,
		ReprovideInterval:          22 * time.Hour, // MAGIC
		ReprovideRegionPrefixBits:  7,              // MAGIC gives 128 regions for a network size of 4500 nodes
		Query:                      DefaultQueryConfig(),
		Publish:                    DefaultPublishConfig(),
		Network:                    DefaultNetworkConfig(),
	}
}

// DefaultRoutingTable returns a triert.TrieRT routing table. This routing table
// cannot be initialized in [DefaultConfig] because it requires information
// about the local peer.
func DefaultRoutingTable(nodeID kadt.PeerID) (routing.RoutingTableCpl[kadt.Key, kadt.PeerID], error) {
	rtCfg := triert.DefaultConfig[kadt.Key, kadt.PeerID]()
	rt, err := triert.New[kadt.Key, kadt.PeerID](nodeID, rtCfg)
	if err != nil {
		return nil, fmt.Errorf("new trie routing table: %w", err)
	}
	return rt, nil
}

// InMemoryDatastore returns an in-memory leveldb datastore.
func InMemoryDatastore() (Datastore, error) {
	return leveldb.NewDatastore("", nil)
}

// Validate validates the configuration struct it is called on. It returns
// an error if any configuration issue was detected and nil if this is
// a valid configuration.
func (c *Config) Validate() error {
	switch c.Mode {
	case ModeOptClient:
	case ModeOptServer:
	case ModeOptAutoClient:
	case ModeOptAutoServer:
	default:
		return fmt.Errorf("invalid mode option: %s", c.Mode)
	}

	if c.Query == nil {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("query configuration must not be nil"),
		}
	}

	if err := c.Query.Validate(); err != nil {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("invalid query configuration: %w", err),
		}
	}

	if c.Publish == nil {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("publish configuration must not be nil"),
		}
	}

	if err := c.Publish.Validate(); err != nil {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("invalid publish configuration: %w", err),
		}
	}

	if c.Network == nil {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("network configuration must not be nil"),
		}
	}

	if err := c.Network.Validate(); err != nil {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("invalid network configuration: %w", err),
		}
	}

	if c.BucketSize == 0 {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("bucket size must not be 0"),
		}
	}

	if c.MaxCloserPeers < 0 {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("max closer peers must not be negative"),
		}
	}

	if c.BootstrapMinimumPopulation < 0 {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("bootstrap minimum population must not be negative"),
		}
	}

	if c.ReprovideRegionPrefixBits < 1 || c.ReprovideRegionPrefixBits > cplutil.MaxPrefixBits {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("reprovide region prefix bits must be between 1 and %d", cplutil.MaxPrefixBits),
		}
	}

	if len(c.BootstrapPeers) == 0 {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("no bootstrap peer"),
		}
	}

	for _, bp := range c.BootstrapPeers {
		if len(bp.Addrs) == 0 {
			return &ConfigurationError{
				Component: "Config",
				Err:       fmt.Errorf("bootstrap peer with no address"),
			}
		}
	}

	if c.ProtocolID == "" {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("protocolID must not be empty"),
		}
	}

	if c.Logger == nil {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("logger must not be nil"),
		}
	}

	if c.TimeoutStreamIdle <= 0 {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("stream idle timeout must be a positive duration"),
		}
	}

	if c.CloserPeersAddrTTL <= 0 {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("closer peers address TTL must be a positive duration"),
		}
	}

	if c.ProtocolID == ProtocolIPFS && len(c.Backends) != 0 {
		if len(c.Backends) != 3 {
			return &ConfigurationError{
				Component: "Config",
				Err:       fmt.Errorf("ipfs protocol requires exactly three backends"),
			}
		}

		if _, found := c.Backends[namespaceIPNS]; !found {
			return &ConfigurationError{
				Component: "Config",
				Err:       fmt.Errorf("ipfs protocol requires an IPNS backend"),
			}
		}

		if _, found := c.Backends[namespacePublicKey]; !found {
			return &ConfigurationError{
				Component: "Config",
				Err:       fmt.Errorf("ipfs protocol requires a public key backend"),
			}
		}

		if _, found := c.Backends[namespaceProviders]; !found {
			return &ConfigurationError{
				Component: "Config",
				Err:       fmt.Errorf("ipfs protocol requires a providers backend"),
			}
		}
	}

	if c.AddressFilter == nil {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("address filter must not be nil - use AddrFilterIdentity to disable filtering"),
		}
	}

	if c.MeterProvider == nil {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("opentelemetry meter provider must not be nil"),
		}
	}

	if c.TracerProvider == nil {
		return &ConfigurationError{
			Component: "Config",
			Err:       fmt.Errorf("opentelemetry tracer provider must not be nil"),
		}
	}

	return nil
}

func (c *Config) maxCloserPeers() int {
	if c.MaxCloserPeers == 0 {
		return 2 * c.BucketSize
	}
	return c.MaxCloserPeers
}

// AddrFilterIdentity is an [AddressFilter] that does not apply any filtering
// and just returns that passed-in multi addresses without modification.
func AddrFilterIdentity(maddrs []ma.Multiaddr) []ma.Multiaddr {
	return maddrs
}

// AddrFilterPrivate filters out any multiaddresses that are private. It
// evaluates the [manet.IsPublicAddr] on each multiaddress, and if it returns
// true, the multiaddress will be in the result set.
func AddrFilterPrivate(maddrs []ma.Multiaddr) []ma.Multiaddr {
	return ma.FilterAddrs(maddrs, manet.IsPublicAddr)
}

// AddrFilterLoopback removes loopback addresses and keeps every other address, including
// private ones, which suits a DHT that runs on a local network.
func AddrFilterLoopback(maddrs []ma.Multiaddr) []ma.Multiaddr {
	return ma.FilterAddrs(maddrs, func(maddr ma.Multiaddr) bool { return !manet.IsIPLoopback(maddr) })
}

// QueryConfig contains the configuration options for queries managed by a [DHT].
type QueryConfig struct {
	// Concurrency defines the maximum number of in-flight queries that may be waiting for message responses at any one time.
	Concurrency int

	// Timeout defines the time to wait before terminating a query that is not making progress
	Timeout time.Duration

	// RequestConcurrency defines the maximum number of concurrent requests that each FindPeer or
	// FindProviders query may have in flight.
	RequestConcurrency int

	// ValueRequestConcurrency defines the maximum number of concurrent requests that each GetValue
	// or SearchValue query may have in flight.
	ValueRequestConcurrency int

	// RequestTimeout defines the time to wait before terminating a request to a node that has not responded.
	RequestTimeout time.Duration

	// DefaultQuorum specifies the minimum number of identical responses before
	// a SearchValue/GetValue operation returns. The responses must not only be
	// identical, but the responses must also correspond to the "best" records
	// we have observed in the network during the SearchValue/GetValue
	// operation. A DefaultQuorum of 0 means that we search the network until
	// we have exhausted the keyspace.
	DefaultQuorum int
}

// DefaultQueryConfig returns the default query configuration options for a DHT.
func DefaultQueryConfig() *QueryConfig {
	return &QueryConfig{
		Concurrency:             16,              // measured under load, 2026-12-12
		Timeout:                 5 * time.Minute, // MAGIC
		RequestConcurrency:      3,               // measured under load, 2026-12-12
		ValueRequestConcurrency: 10,              // matches libp2pkad, to be measured under load
		RequestTimeout:          time.Minute,     // MAGIC
		DefaultQuorum:           0,               // MAGIC
	}
}

// Validate checks the configuration options and returns an error if any have invalid values.
func (cfg *QueryConfig) Validate() error {
	if cfg.Concurrency < 1 {
		return &ConfigurationError{
			Component: "QueryConfig",
			Err:       fmt.Errorf("concurrency must be greater than zero"),
		}
	}
	if cfg.Timeout < 1 {
		return &ConfigurationError{
			Component: "QueryConfig",
			Err:       fmt.Errorf("timeout must be greater than zero"),
		}
	}

	if cfg.RequestConcurrency < 1 {
		return &ConfigurationError{
			Component: "QueryConfig",
			Err:       fmt.Errorf("request concurrency must be greater than zero"),
		}
	}

	if cfg.ValueRequestConcurrency < 1 {
		return &ConfigurationError{
			Component: "QueryConfig",
			Err:       fmt.Errorf("value request concurrency must be greater than zero"),
		}
	}

	if cfg.RequestTimeout < 1 {
		return &ConfigurationError{
			Component: "QueryConfig",
			Err:       fmt.Errorf("request timeout must be greater than zero"),
		}
	}

	if cfg.DefaultQuorum < 0 {
		return &ConfigurationError{
			Component: "QueryConfig",
			Err:       fmt.Errorf("default quorum must not be negative"),
		}
	}

	return nil
}

// PublishConfig contains the configuration options for the provider records and values a [DHT]
// stores with other peers.
type PublishConfig struct {
	// Concurrency is the maximum number of provides and value puts that may run at once. Further
	// ones wait for one to finish.
	Concurrency int

	// OptimisticRequestConcurrency is the maximum number of lookup requests a provide or value put
	// may have in flight once the DHT has an estimate of the network size.
	OptimisticRequestConcurrency int

	// FollowUpRequestConcurrency is the maximum number of lookup requests a provide or value put
	// may have in flight before the DHT has an estimate of the network size.
	FollowUpRequestConcurrency int
}

// DefaultPublishConfig returns the default publish configuration options for a DHT.
func DefaultPublishConfig() *PublishConfig {
	return &PublishConfig{
		Concurrency:                  3, // MAGIC
		OptimisticRequestConcurrency: 3, // MAGIC
		FollowUpRequestConcurrency:   3, // MAGIC
	}
}

// Validate checks the configuration options and returns an error if any have invalid values.
func (cfg *PublishConfig) Validate() error {
	if cfg.Concurrency < 1 {
		return &ConfigurationError{
			Component: "PublishConfig",
			Err:       fmt.Errorf("concurrency must be greater than zero"),
		}
	}

	if cfg.OptimisticRequestConcurrency < 1 {
		return &ConfigurationError{
			Component: "PublishConfig",
			Err:       fmt.Errorf("optimistic request concurrency must be greater than zero"),
		}
	}

	if cfg.FollowUpRequestConcurrency < 1 {
		return &ConfigurationError{
			Component: "PublishConfig",
			Err:       fmt.Errorf("follow up request concurrency must be greater than zero"),
		}
	}

	return nil
}

// NetworkConfig contains the limits on the requests a [DHT] has queued or in flight to other
// peers.
type NetworkConfig struct {
	// Capacity is the maximum number of requests that may be queued or in flight across all
	// peers.
	Capacity int

	// NodeCapacity is the maximum number of requests that may be queued or in flight to any one
	// peer.
	NodeCapacity int
}

// DefaultNetworkConfig returns the default network configuration options for a DHT.
func DefaultNetworkConfig() *NetworkConfig {
	return &NetworkConfig{
		Capacity:     256, // measured under load, 2026-12-12
		NodeCapacity: 3,   // measured under load, 2026-12-12
	}
}

// Validate checks the configuration options and returns an error if any have invalid values.
func (cfg *NetworkConfig) Validate() error {
	if cfg.Capacity < 1 {
		return &ConfigurationError{
			Component: "NetworkConfig",
			Err:       fmt.Errorf("capacity must be greater than zero"),
		}
	}

	if cfg.NodeCapacity < 1 {
		return &ConfigurationError{
			Component: "NetworkConfig",
			Err:       fmt.Errorf("node capacity must be greater than zero"),
		}
	}

	return nil
}
