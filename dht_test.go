package zikade

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	record "github.com/libp2p/go-libp2p-record"
	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/probe-lab/zikade/internal/kadtest"
	"github.com/probe-lab/zikade/kadt"
	"github.com/probe-lab/zikade/pb"
)

func TestNew(t *testing.T) {
	h := newTestHost(t, libp2p.NoListenAddrs)
	t.Cleanup(func() { _ = h.Close() })

	tests := []struct {
		name        string
		cfgBuilder  func(*Config) *Config
		wantBuilder func(*DHT) *DHT
		wantErr     bool
	}{
		{
			name: "mode set to server",
			cfgBuilder: func(c *Config) *Config {
				c.Mode = ModeOptServer
				return c
			},
			wantBuilder: func(dht *DHT) *DHT {
				dht.mode = modeServer
				return dht
			},
			wantErr: false,
		},
		{
			name: "mode set to auto client",
			cfgBuilder: func(c *Config) *Config {
				c.Mode = ModeOptAutoClient
				return c
			},
			wantBuilder: func(dht *DHT) *DHT {
				dht.mode = modeClient
				return dht
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			d, err := New(h, c)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Close() })

			got, err := New(h, tt.cfgBuilder(c))
			if (err != nil) != tt.wantErr {
				t.Errorf("New() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			t.Cleanup(func() { _ = got.Close() })

			want := tt.wantBuilder(d)

			assert.Equal(t, want.mode, got.mode)
		})
	}
}

func TestAddAddresses(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	top := NewTopology(t)
	local := top.AddClient(nil)
	remote := top.AddServer(nil)

	// local routing table should not contain the node
	require.False(t, local.kad.IsRoutable(ctx, kadt.NewPeerID(remote.host.ID())))

	remoteAddrInfo := peer.AddrInfo{
		ID:    remote.host.ID(),
		Addrs: remote.host.Addrs(),
	}
	require.NotEmpty(t, remoteAddrInfo.ID)
	require.NotEmpty(t, remoteAddrInfo.Addrs)

	// Add remote's addresss to the local dht
	err := local.AddAddresses(ctx, []peer.AddrInfo{remoteAddrInfo}, time.Minute)
	require.NoError(t, err)

	// the include state machine runs in the background and eventually should add the node to routing table
	_, err = top.ExpectRoutingUpdated(ctx, local, remote.host.ID())
	require.NoError(t, err)

	// the routing table should now contain the node
	require.True(t, local.kad.IsRoutable(ctx, kadt.NewPeerID(remote.host.ID())))
}

func TestAddAddresses_address_filter(t *testing.T) {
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
			d := newFilterTestDHT(t)

			pid := newPeerID(t)
			err := d.AddAddresses(kadtest.CtxShort(t), []peer.AddrInfo{{ID: pid, Addrs: tc.addrs}}, time.Hour)
			require.NoError(t, err)

			assert.Equal(t, tc.want, addrStrings(d.host.Peerstore().Addrs(pid)))
		})
	}
}

func TestDHT_Close_idempotent(t *testing.T) {
	d := newTestDHT(t)

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			assert.NoError(t, d.Close())
		})
	}
	wg.Wait()
}

// TestDHT_Close_refuses_new_streams checks that a server DHT stops accepting DHT streams once it
// is closed.
func TestDHT_Close_refuses_new_streams(t *testing.T) {
	ctx := kadtest.CtxShort(t)
	client, serverDHT := newPeerPair(t)

	require.NoError(t, serverDHT.Close())

	// negotiation can be deferred until the stream is first used, and the refusal then arrives
	// either as a multistream reply or as a reset of the stream
	s, err := client.NewStream(ctx, serverDHT.host.ID(), serverDHT.cfg.ProtocolID)
	if err == nil {
		trw := newTestReadWriter(s)
		if err = trw.WriteMsg(&pb.Message{Type: pb.Message_PING}); err == nil {
			_, err = trw.ReadMsg()
		}
	}
	require.Error(t, err)

	var serr *network.StreamError
	refused := strings.Contains(err.Error(), "protocols not supported") ||
		(errors.As(err, &serr) && serr.ErrorCode == network.StreamProtocolNegotiationFailed)
	require.True(t, refused, "stream was not refused during protocol negotiation: %v", err)
}

// TestDHT_Close_mode_change_after_close checks that a mode change arriving after Close does not
// register the stream handler again.
func TestDHT_Close_mode_change_after_close(t *testing.T) {
	d := newTestDHT(t)
	require.NoError(t, d.Close())

	d.setServerMode()
	require.NotContains(t, d.host.Mux().Protocols(), d.cfg.ProtocolID)
}

// TestDHT_Close_waits_for_goroutines checks that no goroutine running DHT code remains once Close
// returns, including the handler of a stream that is open when Close is called.
func TestDHT_Close_waits_for_goroutines(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	before := goroutineIDs()
	client, serverDHT := newPeerPair(t)

	// complete one request so the stream handler is running and waiting for the next message
	s, err := client.NewStream(ctx, serverDHT.host.ID(), serverDHT.cfg.ProtocolID)
	require.NoError(t, err)
	trw := newTestReadWriter(s)
	require.NoError(t, trw.WriteMsg(&pb.Message{Type: pb.Message_FIND_NODE, Key: []byte("random-key")}))
	_, err = trw.ReadMsg()
	require.NoError(t, err)

	require.NoError(t, serverDHT.Close())

	for id, stack := range zikadeGoroutines() {
		if !before[id] {
			t.Errorf("goroutine running DHT code remains after Close:\n%s", stack)
		}
	}
}

// TestNew_leaves_supplied_backends_unchanged checks that New wraps supplied backends without
// changing the caller's map, so that a second New with the same config wraps them once.
func TestNew_leaves_supplied_backends_unchanged(t *testing.T) {
	supplied := &closingBackend{}

	cfg := DefaultConfig()
	cfg.Logger = devnull
	cfg.BootstrapMinimumPopulation = 0
	cfg.ProtocolID = ProtocolFilecoin
	cfg.Backends = map[string]Backend{namespaceProviders: supplied}

	for i := range 2 {
		d := newTestDHTWithConfig(t, cfg)

		assert.Same(t, supplied, cfg.Backends[namespaceProviders], "New %d changed the supplied map", i+1)

		traced, ok := d.backends[namespaceProviders].(*tracedBackend)
		require.True(t, ok, "New %d did not wrap the backend: %T", i+1, d.backends[namespaceProviders])
		assert.Same(t, supplied, traced.backend, "New %d wrapped the backend more than once", i+1)
	}
}

// refusingBus is an [event.Bus] whose Subscribe always fails.
type refusingBus struct {
	event.Bus
}

func (refusingBus) Subscribe(any, ...event.SubscriptionOpt) (event.Subscription, error) {
	return nil, errors.New("subscription refused")
}

// refusingHost is a [host.Host] whose event bus refuses subscriptions, which makes [New] fail
// after it has created the coordinator.
type refusingHost struct {
	host.Host
}

func (h refusingHost) EventBus() event.Bus {
	return refusingBus{Bus: h.Host.EventBus()}
}

// TestNew_failure_releases_resources checks that a New that fails after creating the
// coordinator leaves no goroutine running, removes its stream handler and leaves supplied
// backends open.
func TestNew_failure_releases_resources(t *testing.T) {
	testCases := []struct {
		name     string
		supplied bool // the config supplies the backends
	}{
		{name: "default backends", supplied: false},
		{name: "supplied backends", supplied: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHost(t, libp2p.NoListenAddrs)
			t.Cleanup(func() { h.Close() })

			cfg := DefaultConfig()
			cfg.Logger = devnull
			cfg.Mode = ModeOptServer
			cfg.BootstrapMinimumPopulation = 0

			supplied := &closingBackend{}
			if tc.supplied {
				cfg.ProtocolID = ProtocolFilecoin
				cfg.Backends = map[string]Backend{namespaceProviders: supplied}
			}

			before := goroutineIDs()

			d, err := New(refusingHost{Host: h}, cfg)
			require.ErrorContains(t, err, "subscription refused")
			require.Nil(t, d)

			// the in-memory datastore's pool goroutine waits up to a second before it exits, and
			// goroutines the host starts for itself, such as identify's, belong to the host
			var remaining []string
			for range 100 {
				remaining = remaining[:0]
				for id, stack := range goroutineStacks() {
					if !before[id] && !strings.Contains(stack, "github.com/libp2p/go-libp2p/p2p/") {
						remaining = append(remaining, stack)
					}
				}
				if len(remaining) == 0 {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			for _, stack := range remaining {
				t.Errorf("goroutine started by New remains after it failed:\n%s", stack)
			}

			assert.NotContains(t, h.Mux().Protocols(), cfg.ProtocolID)
			assert.False(t, supplied.closed, "a supplied backend was closed")
		})
	}
}

// goroutineStacks returns the stack of every goroutine except the caller's, keyed by goroutine id.
func goroutineStacks() map[string]string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}

	stacks := map[string]string{}
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		header, _, _ := strings.Cut(g, "\n")
		if strings.Contains(header, "[running]") {
			continue
		}
		fields := strings.Fields(header)
		if len(fields) < 2 {
			continue
		}
		stacks[fields[1]] = g
	}
	return stacks
}

// goroutineIDs returns the ids of every goroutine except the caller's.
func goroutineIDs() map[string]bool {
	ids := map[string]bool{}
	for id := range goroutineStacks() {
		ids[id] = true
	}
	return ids
}

// zikadeGoroutines returns the stacks of the goroutines that are running code from this package
// outside its tests.
func zikadeGoroutines() map[string]string {
	found := map[string]string{}
	for id, stack := range goroutineStacks() {
		if strings.Contains(stack, "github.com/probe-lab/zikade.") && !strings.Contains(stack, "_test.go") {
			found[id] = stack
		}
	}
	return found
}

// TestDHT_bootstrap_peer_addresses_known_at_startup checks that the addresses of the
// configured bootstrap peers are in the peerstore once the DHT is built, since it may
// bootstrap from them before anything asks it to.
func TestDHT_bootstrap_peer_addresses_known_at_startup(t *testing.T) {
	top := NewTopology(t)
	remote := top.AddServer(nil)

	cfg := DefaultConfig()
	cfg.BootstrapPeers = []peer.AddrInfo{
		{ID: remote.host.ID(), Addrs: remote.host.Addrs()},
	}
	local := top.AddServer(cfg)

	require.NotEmpty(t, local.host.Peerstore().Addrs(remote.host.ID()))
}

func TestSendMessage(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	serverCfg := DefaultConfig()
	serverCfg.Logger = devnull
	serverCfg.Mode = ModeOptServer
	serverHost := newTestHost(t, libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	server, err := New(serverHost, serverCfg)
	if err != nil {
		t.Fatalf("new server dht: %v", err)
	}
	t.Cleanup(func() {
		_ = server.Close()
		_ = serverHost.Close()
	})

	client := newTestDHT(t)
	if err := client.host.Connect(ctx, peer.AddrInfo{ID: serverHost.ID(), Addrs: serverHost.Addrs()}); err != nil {
		t.Fatalf("connect client to server: %v", err)
	}

	key, value := makePkKeyValue(t)

	testCases := []struct {
		name    string
		to      peer.ID
		req     *pb.Message
		wantErr bool
		check   func(t *testing.T, resp *pb.Message)
	}{
		{
			name: "find_node",
			to:   serverHost.ID(),
			req:  &pb.Message{Type: pb.Message_FIND_NODE, Key: []byte(newPeerID(t))},
			check: func(t *testing.T, resp *pb.Message) {
				if resp.GetType() != pb.Message_FIND_NODE {
					t.Errorf("got response type %s, want FIND_NODE", resp.GetType())
				}
			},
		},
		{
			name: "put_value_echoes_record",
			to:   serverHost.ID(),
			req: &pb.Message{
				Type:   pb.Message_PUT_VALUE,
				Key:    []byte(key),
				Record: record.MakePutRecord(key, value),
			},
			check: func(t *testing.T, resp *pb.Message) {
				if !bytes.Equal(resp.GetRecord().GetValue(), value) {
					t.Errorf("got echoed value %x, want %x", resp.GetRecord().GetValue(), value)
				}
			},
		},
		{
			name: "add_provider_draws_no_response",
			to:   serverHost.ID(),
			req:  newAddProviderRequest(newRandomContent(t).Hash(), peer.AddrInfo{ID: client.host.ID(), Addrs: client.host.Addrs()}),
			check: func(t *testing.T, resp *pb.Message) {
				if resp != nil {
					t.Errorf("got response %v, want nil", resp)
				}
			},
		},
		{
			name:    "peer_without_address",
			to:      newPeerID(t),
			req:     &pb.Message{Type: pb.Message_PING},
			wantErr: true,
		},
		{
			name:    "nil_request",
			to:      serverHost.ID(),
			req:     nil,
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := client.SendMessage(ctx, tc.to, tc.req)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("got no error, want one")
				}
				return
			}
			if err != nil {
				t.Fatalf("send message: %v", err)
			}
			tc.check(t, resp)
		})
	}
}
