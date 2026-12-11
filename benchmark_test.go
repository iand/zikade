package zikade

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	ds "github.com/ipfs/go-datastore"
	dsq "github.com/ipfs/go-datastore/query"
	dssync "github.com/ipfs/go-datastore/sync"
	"github.com/libp2p/go-libp2p"
	record "github.com/libp2p/go-libp2p-record"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/routing"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/libp2p/go-msgio"
	ma "github.com/multiformats/go-multiaddr"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/proto"

	"github.com/probe-lab/zikade/kadt"
	"github.com/probe-lab/zikade/pb"
)

// benchRoutingTableSize is the number of peers in a benchmark server's routing table.
const benchRoutingTableSize = 250

// benchRecords is the number of values and provider records placed on a benchmark server.
const benchRecords = 100

var benchStores = []string{"leveldb", "map"}

func BenchmarkInbound(b *testing.B) {
	for _, store := range benchStores {
		b.Run("store="+store, func(b *testing.B) {
			srv := newBenchServer(b, store, otel.GetTracerProvider())
			for _, typ := range []pb.Message_MessageType{
				pb.Message_FIND_NODE,
				pb.Message_GET_VALUE,
				pb.Message_PUT_VALUE,
				pb.Message_ADD_PROVIDER,
				pb.Message_GET_PROVIDERS,
				pb.Message_PING,
			} {
				b.Run("msg="+typ.String(), func(b *testing.B) {
					srv.run(b, typ)
				})
			}
		})
	}
}

func BenchmarkInboundTracing(b *testing.B) {
	recording := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	b.Cleanup(func() { _ = recording.Shutdown(context.Background()) })

	for _, tc := range []struct {
		name string
		tp   trace.TracerProvider
	}{
		{name: "global", tp: otel.GetTracerProvider()},
		{name: "noop", tp: noop.NewTracerProvider()},
		{name: "recording", tp: recording},
	} {
		b.Run("tracer="+tc.name, func(b *testing.B) {
			srv := newBenchServer(b, "map", tc.tp)
			srv.run(b, pb.Message_FIND_NODE)
		})
	}
}

func BenchmarkRouterSendMessage(b *testing.B) {
	mn := mocknet.New()
	b.Cleanup(func() { _ = mn.Close() })

	client, err := mn.GenPeer()
	if err != nil {
		b.Fatal(err)
	}
	server, err := mn.GenPeer()
	if err != nil {
		b.Fatal(err)
	}
	if err := mn.LinkAll(); err != nil {
		b.Fatal(err)
	}
	if err := mn.ConnectAllButSelf(); err != nil {
		b.Fatal(err)
	}

	resp := &pb.Message{Type: pb.Message_FIND_NODE}
	for range 20 {
		resp.CloserPeers = append(resp.CloserPeers, pb.FromAddrInfo(benchAddrInfo(b)))
	}
	respBytes, err := proto.Marshal(resp)
	if err != nil {
		b.Fatal(err)
	}
	server.SetStreamHandler(ProtocolIPFS, func(s network.Stream) {
		defer s.Close()
		r := msgio.NewVarintReaderSize(s, network.MessageSizeMax)
		w := msgio.NewVarintWriter(s)
		for {
			msg, err := r.ReadMsg()
			if err != nil {
				return
			}
			r.ReleaseMsg(msg)
			if err := w.WriteMsg(respBytes); err != nil {
				return
			}
		}
	})

	tele, err := NewTelemetry(otel.GetMeterProvider(), otel.GetTracerProvider())
	if err != nil {
		b.Fatal(err)
	}
	cfg := DefaultConfig()
	rtr := &router{
		host:          client,
		protocolID:    ProtocolIPFS,
		tele:          tele,
		addrs:         newRoutingAddrs(),
		closerAddrTTL: cfg.CloserPeersAddrTTL,
		addrFilter:    cfg.AddressFilter,
	}
	to := kadt.NewPeerID(server.ID())
	req := &pb.Message{Type: pb.Message_FIND_NODE, Key: []byte(newPeerID(b))}
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		if _, err := rtr.SendMessage(ctx, to, req, time.Now().Add(time.Minute)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRouterAddCloserPeers(b *testing.B) {
	const closer = 20

	for _, connected := range []int{0, closer / 2, closer} {
		b.Run(fmt.Sprintf("connected=%d", connected), func(b *testing.B) {
			mn := mocknet.New()
			b.Cleanup(func() { _ = mn.Close() })

			local, err := mn.GenPeer()
			if err != nil {
				b.Fatal(err)
			}

			var peers []*pb.Message_Peer
			for i := range closer {
				h, err := mn.GenPeer()
				if err != nil {
					b.Fatal(err)
				}
				if _, err := mn.LinkPeers(local.ID(), h.ID()); err != nil {
					b.Fatal(err)
				}
				if i < connected {
					if _, err := mn.ConnectPeers(local.ID(), h.ID()); err != nil {
						b.Fatal(err)
					}
				}
				ai := benchAddrInfo(b)
				ai.ID = h.ID()
				peers = append(peers, pb.FromAddrInfo(ai))
			}

			rtr := &router{
				host:          local,
				closerAddrTTL: time.Hour,
				addrFilter:    func(addrs []ma.Multiaddr) []ma.Multiaddr { return addrs },
			}

			b.ReportAllocs()
			for b.Loop() {
				rtr.addCloserPeers(peers)
			}
		})
	}
}

func BenchmarkRecordBackend(b *testing.B) {
	ctx := context.Background()
	for _, store := range benchStores {
		b.Run("store="+store, func(b *testing.B) {
			be, err := NewBackendPublicKey(newBenchDatastore(b, store), nil)
			if err != nil {
				b.Fatal(err)
			}
			keys := make([]string, benchRecords)
			for i := range keys {
				key, value := benchPkKeyValue(b, fmt.Sprintf("fetch-%d", i))
				keys[i] = key[len("/pk/"):]
				if _, err := be.Store(ctx, keys[i], record.MakePutRecord(key, value)); err != nil {
					b.Fatal(err)
				}
			}

			b.Run("op=Store", func(b *testing.B) {
				b.ReportAllocs()
				i := 0
				for b.Loop() {
					b.StopTimer()
					key, value := benchPkKeyValue(b, fmt.Sprintf("store-%s-%d", store, i))
					rec := record.MakePutRecord(key, value)
					i++
					b.StartTimer()

					if _, err := be.Store(ctx, key[len("/pk/"):], rec); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("op=Fetch", func(b *testing.B) {
				b.ReportAllocs()
				i := 0
				for b.Loop() {
					if _, err := be.Fetch(ctx, keys[i%len(keys)]); err != nil {
						b.Fatal(err)
					}
					i++
				}
			})
		})
	}
}

func BenchmarkProvidersBackend(b *testing.B) {
	ctx := context.Background()
	for _, store := range benchStores {
		b.Run("store="+store, func(b *testing.B) {
			h := newTestHost(b, libp2p.NoListenAddrs)
			b.Cleanup(func() { _ = h.Close() })
			be, err := NewBackendProvider(h.Peerstore(), newBenchDatastore(b, store), nil)
			if err != nil {
				b.Fatal(err)
			}
			provider := benchAddrInfo(b)
			keys := make([]string, benchRecords)
			for i := range keys {
				keys[i] = string(benchMultihash(fmt.Sprintf("fetch-%d", i)))
				if _, err := be.Store(ctx, keys[i], provider); err != nil {
					b.Fatal(err)
				}
			}

			b.Run("op=Store", func(b *testing.B) {
				b.ReportAllocs()
				i := 0
				for b.Loop() {
					if _, err := be.Store(ctx, string(benchMultihash(fmt.Sprintf("store-%s-%d", store, i))), provider); err != nil {
						b.Fatal(err)
					}
					i++
				}
			})
			b.Run("op=Fetch", func(b *testing.B) {
				b.ReportAllocs()
				i := 0
				for b.Loop() {
					if _, err := be.Fetch(ctx, keys[i%len(keys)]); err != nil {
						b.Fatal(err)
					}
					i++
				}
			})
		})
	}
}

func BenchmarkFromAddrInfo(b *testing.B) {
	ai := benchAddrInfo(b)
	b.ReportAllocs()
	for b.Loop() {
		_ = pb.FromAddrInfo(ai)
	}
}

func BenchmarkCloserPeersAddrInfos(b *testing.B) {
	msg := &pb.Message{Type: pb.Message_FIND_NODE}
	for range 20 {
		msg.CloserPeers = append(msg.CloserPeers, pb.FromAddrInfo(benchAddrInfo(b)))
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = msg.CloserPeersAddrInfos()
	}
}

func BenchmarkPeerIDKey(b *testing.B) {
	id := kadt.NewPeerID(newPeerID(b))
	b.ReportAllocs()
	for b.Loop() {
		_ = id.Key()
	}
}

type benchServer struct {
	d        *DHT
	remote   peer.ID
	self     *pb.Message_Peer
	keys     []string
	contents [][]byte
	targets  [][]byte
	sn       int
}

func newBenchServer(b *testing.B, store string, tp trace.TracerProvider) *benchServer {
	b.Helper()

	cfg := DefaultConfig()
	cfg.Logger = devnull
	cfg.Mode = ModeOptServer
	cfg.BootstrapMinimumPopulation = 0
	cfg.EnableProviderReprovide = false
	cfg.TracerProvider = tp
	cfg.Datastore = newBenchDatastore(b, store)

	h := newTestHost(b, libp2p.NoListenAddrs)
	d, err := New(h, cfg)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		_ = d.Close()
		_ = h.Close()
	})

	for range benchRoutingTableSize {
		ai := benchAddrInfo(b)
		d.rt.AddNode(kadt.NewPeerID(ai.ID))
		h.Peerstore().AddAddrs(ai.ID, ai.Addrs, time.Hour)
	}

	remote := benchAddrInfo(b)
	h.Peerstore().AddAddrs(remote.ID, remote.Addrs, time.Hour)
	srv := &benchServer{d: d, remote: remote.ID, self: pb.FromAddrInfo(remote)}

	ctx := context.Background()
	for i := range benchRecords {
		key, value := benchPkKeyValue(b, fmt.Sprintf("value-%d", i))
		if _, err := d.handlePutValue(ctx, remote.ID, &pb.Message{Type: pb.Message_PUT_VALUE, Key: []byte(key), Record: record.MakePutRecord(key, value)}); err != nil {
			b.Fatal(err)
		}
		srv.keys = append(srv.keys, key)

		c := benchMultihash(fmt.Sprintf("content-%d", i))
		if _, err := d.handleAddProvider(ctx, remote.ID, &pb.Message{Type: pb.Message_ADD_PROVIDER, Key: c, ProviderPeers: []*pb.Message_Peer{srv.self}}); err != nil {
			b.Fatal(err)
		}
		srv.contents = append(srv.contents, c)
		srv.targets = append(srv.targets, []byte(newPeerID(b)))
	}
	return srv
}

func (s *benchServer) run(b *testing.B, typ pb.Message_MessageType) {
	b.Helper()

	oneWay := typ == pb.Message_ADD_PROVIDER
	resp := make([]byte, network.MessageSizeMax)
	var hdr [1]byte

	b.ReportAllocs()
	i := 0
	for b.Loop() {
		// Build the framed request outside the measured time.
		b.StopTimer()
		frame := benchFrame(b, s, typ, i)
		client, server := net.Pipe()
		st := &benchStream{pipe: server, remote: s.remote}
		var wg sync.WaitGroup
		i++
		b.StartTimer()

		// Run the handler as libp2p would, then send the request and read the response.
		wg.Go(func() { s.d.streamHandler(st) })
		if _, err := client.Write(frame); err != nil {
			b.Fatalf("write request: %v", err)
		}
		if !oneWay {
			n, err := benchReadUvarint(client, hdr[:])
			if err != nil {
				b.Fatalf("read response length: %v", err)
			}
			if _, err := io.ReadFull(client, resp[:n]); err != nil {
				b.Fatalf("read response: %v", err)
			}
		}
		_ = client.Close()
		wg.Wait()
	}
}

func benchFrame(b *testing.B, s *benchServer, typ pb.Message_MessageType, i int) []byte {
	b.Helper()
	var msg *pb.Message
	switch typ {
	case pb.Message_FIND_NODE:
		msg = &pb.Message{Type: typ, Key: s.targets[i%len(s.targets)]}
	case pb.Message_GET_VALUE:
		msg = &pb.Message{Type: typ, Key: []byte(s.keys[i%len(s.keys)])}
	case pb.Message_PUT_VALUE:
		s.sn++
		key, value := benchPkKeyValue(b, fmt.Sprintf("put-%d", s.sn))
		msg = &pb.Message{Type: typ, Key: []byte(key), Record: record.MakePutRecord(key, value)}
	case pb.Message_ADD_PROVIDER:
		s.sn++
		msg = &pb.Message{Type: typ, Key: benchMultihash(fmt.Sprintf("add-%d", s.sn)), ProviderPeers: []*pb.Message_Peer{s.self}}
	case pb.Message_GET_PROVIDERS:
		msg = &pb.Message{Type: typ, Key: s.contents[i%len(s.contents)]}
	case pb.Message_PING:
		msg = &pb.Message{Type: typ}
	}
	data, err := proto.Marshal(msg)
	if err != nil {
		b.Fatal(err)
	}
	return append(binary.AppendUvarint(nil, uint64(len(data))), data...)
}

func benchReadUvarint(r io.Reader, buf []byte) (uint64, error) {
	var x uint64
	var shift uint
	for {
		if _, err := io.ReadFull(r, buf[:1]); err != nil {
			return 0, err
		}
		x |= uint64(buf[0]&0x7f) << shift
		if buf[0] < 0x80 {
			return x, nil
		}
		shift += 7
	}
}

type benchStream struct {
	network.Stream
	pipe   net.Conn
	remote peer.ID
}

func (s *benchStream) Read(p []byte) (int, error)         { return s.pipe.Read(p) }
func (s *benchStream) Write(p []byte) (int, error)        { return s.pipe.Write(p) }
func (s *benchStream) Close() error                       { return s.pipe.Close() }
func (s *benchStream) Reset() error                       { return s.pipe.Close() }
func (s *benchStream) SetDeadline(t time.Time) error      { return s.pipe.SetDeadline(t) }
func (s *benchStream) SetReadDeadline(t time.Time) error  { return s.pipe.SetReadDeadline(t) }
func (s *benchStream) SetWriteDeadline(t time.Time) error { return s.pipe.SetWriteDeadline(t) }
func (s *benchStream) Scope() network.StreamScope         { return benchScope{} }
func (s *benchStream) Conn() network.Conn                 { return benchConn{remote: s.remote} }

type benchScope struct{ network.StreamScope }

func (benchScope) SetService(string) error { return nil }

type benchConn struct {
	network.Conn
	remote peer.ID
}

func (c benchConn) RemotePeer() peer.ID { return c.remote }

func benchAddrInfo(b testing.TB) peer.AddrInfo {
	b.Helper()
	return peer.AddrInfo{
		ID: newPeerID(b),
		Addrs: []ma.Multiaddr{
			ma.StringCast("/ip4/99.99.99.99/tcp/4001"),
			ma.StringCast("/ip4/99.99.99.99/udp/4001/quic-v1"),
		},
	}
}

func benchPkKeyValue(b testing.TB, label string) (string, []byte) {
	b.Helper()
	seed := sha256.Sum256([]byte(label))
	priv, err := crypto.UnmarshalEd25519PrivateKey(ed25519.NewKeyFromSeed(seed[:]))
	if err != nil {
		b.Fatal(err)
	}
	v, err := crypto.MarshalPublicKey(priv.GetPublic())
	if err != nil {
		b.Fatal(err)
	}
	id, err := peer.IDFromPublicKey(priv.GetPublic())
	if err != nil {
		b.Fatal(err)
	}
	return routing.KeyForPublicKey(id), v
}

func benchMultihash(label string) []byte {
	sum := sha256.Sum256([]byte(label))
	return append([]byte{0x12, 0x20}, sum[:]...)
}

func newBenchDatastore(b testing.TB, store string) Datastore {
	b.Helper()
	switch store {
	case "leveldb":
		d, err := InMemoryDatastore()
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = d.Close() })
		return d
	case "map":
		return &benchMapDatastore{MutexDatastore: dssync.MutexWrap(ds.NewMapDatastore())}
	default:
		b.Fatalf("unknown store %q", store)
		return nil
	}
}

type benchMapDatastore struct {
	*dssync.MutexDatastore
	txnMu sync.Mutex
}

func (d *benchMapDatastore) NewTransaction(ctx context.Context, readOnly bool) (ds.Txn, error) {
	d.txnMu.Lock()
	return &benchMapTxn{d: d, puts: map[ds.Key][]byte{}}, nil
}

type benchMapTxn struct {
	d    *benchMapDatastore
	puts map[ds.Key][]byte
	done bool
}

func (t *benchMapTxn) Get(ctx context.Context, key ds.Key) ([]byte, error) {
	if v, ok := t.puts[key]; ok {
		return v, nil
	}
	return t.d.Get(ctx, key)
}

func (t *benchMapTxn) Has(ctx context.Context, key ds.Key) (bool, error) {
	if _, ok := t.puts[key]; ok {
		return true, nil
	}
	return t.d.Has(ctx, key)
}

func (t *benchMapTxn) GetSize(ctx context.Context, key ds.Key) (int, error) {
	if v, ok := t.puts[key]; ok {
		return len(v), nil
	}
	return t.d.GetSize(ctx, key)
}

func (t *benchMapTxn) Query(ctx context.Context, q dsq.Query) (dsq.Results, error) {
	return t.d.Query(ctx, q)
}

func (t *benchMapTxn) Put(ctx context.Context, key ds.Key, value []byte) error {
	t.puts[key] = value
	return nil
}

func (t *benchMapTxn) Delete(ctx context.Context, key ds.Key) error {
	delete(t.puts, key)
	return t.d.Delete(ctx, key)
}

func (t *benchMapTxn) Commit(ctx context.Context) error {
	if t.done {
		return nil
	}
	defer t.end()
	for k, v := range t.puts {
		if err := t.d.Put(ctx, k, v); err != nil {
			return err
		}
	}
	return nil
}

func (t *benchMapTxn) Discard(ctx context.Context) {
	if !t.done {
		t.end()
	}
}

func (t *benchMapTxn) end() {
	t.done = true
	t.d.txnMu.Unlock()
}
