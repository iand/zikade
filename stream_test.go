package zikade

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-msgio"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/probe-lab/zikade/internal/kadtest"
	"github.com/probe-lab/zikade/pb"
)

type testReadWriter struct {
	w msgio.WriteCloser
	r msgio.ReadCloser
}

func newTestReadWriter(s network.Stream) *testReadWriter {
	return &testReadWriter{
		w: msgio.NewVarintWriter(s),
		r: msgio.NewVarintReader(s),
	}
}

func (trw testReadWriter) ReadMsg() (*pb.Message, error) {
	msg, err := trw.r.ReadMsg()
	if err != nil {
		return nil, err
	}

	resp := &pb.Message{}
	return resp, proto.Unmarshal(msg, resp)
}

func (trw testReadWriter) WriteMsg(msg *pb.Message) error {
	data, err := proto.Marshal(msg)
	if err != nil {
		return err
	}

	return trw.w.WriteMsg(data)
}

func newPeerPair(t testing.TB) (host.Host, *DHT) {
	cfg := DefaultConfig()
	// test peers have loopback addresses, which the default filter would discard
	cfg.AddressFilter = AddrFilterIdentity
	return newPeerPairWithConfig(t, cfg)
}

// newPeerPairWithConfig returns a client host connected to a server DHT built from cfg, whose
// mode it sets to server.
func newPeerPairWithConfig(t testing.TB, cfg *Config) (host.Host, *DHT) {
	listenAddr := libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0")
	client := newTestHost(t, listenAddr)
	server := newTestHost(t, listenAddr)

	cfg.Mode = ModeOptServer
	serverDHT, err := New(server, cfg)
	require.NoError(t, err)

	fillRoutingTable(t, serverDHT, 250)

	t.Cleanup(func() {
		if err = serverDHT.Close(); err != nil {
			t.Logf("failed closing DHT: %s", err)
		}

		if err = client.Close(); err != nil {
			t.Logf("failed closing client host: %s", err)
		}

		if err = server.Close(); err != nil {
			t.Logf("failed closing client host: %s", err)
		}
	})

	ctx := context.Background()
	err = client.Connect(ctx, peer.AddrInfo{
		ID:    server.ID(),
		Addrs: server.Addrs(),
	})
	require.NoError(t, err)

	return client, serverDHT
}

// TestDHT_handleStream_log_attributes_per_message checks that the log lines for each message on a
// stream carry that message's type and key and no earlier message's.
func TestDHT_handleStream_log_attributes_per_message(t *testing.T) {
	ctx := kadtest.CtxShort(t)

	logs := newRecordingHandler()
	cfg := DefaultConfig()
	cfg.Logger = slog.New(logs)
	client, serverDHT := newPeerPairWithConfig(t, cfg)

	s, err := client.NewStream(ctx, serverDHT.host.ID(), serverDHT.cfg.ProtocolID)
	require.NoError(t, err)
	trw := newTestReadWriter(s)

	reqs := []*pb.Message{
		{Type: pb.Message_FIND_NODE, Key: []byte("first-key")},
		{Type: pb.Message_PING},
		{Type: pb.Message_GET_PROVIDERS, Key: []byte(newRandomContent(t).Hash())},
	}
	for _, req := range reqs {
		require.NoError(t, trw.WriteMsg(req))
		_, err := trw.ReadMsg()
		require.NoError(t, err)
	}

	handled := logs.withMessage("handled message")
	require.Len(t, handled, len(reqs))
	for i, req := range reqs {
		assert.Equal(t, []string{req.GetType().String()}, handled[i]["type"], "message %d", i)
		assert.Equal(t, []string{base64.StdEncoding.EncodeToString(req.GetKey())}, handled[i]["key"], "message %d", i)
	}
}

// recordingHandler is a slog handler that records the attributes of every record at every level,
// including those added with WithAttrs.
type recordingHandler struct {
	mu      *sync.Mutex
	records *[]recordedLog
	attrs   []slog.Attr
}

type recordedLog struct {
	msg   string
	attrs map[string][]string
}

func newRecordingHandler() *recordingHandler {
	return &recordingHandler{mu: &sync.Mutex{}, records: &[]recordedLog{}}
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	rec := recordedLog{msg: r.Message, attrs: map[string][]string{}}
	for _, a := range h.attrs {
		rec.attrs[a.Key] = append(rec.attrs[a.Key], a.Value.String())
	}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = append(rec.attrs[a.Key], a.Value.String())
		return true
	})
	h.mu.Lock()
	*h.records = append(*h.records, rec)
	h.mu.Unlock()
	return nil
}

func (h *recordingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &recordingHandler{mu: h.mu, records: h.records, attrs: append(slices.Clone(h.attrs), attrs...)}
}

func (h *recordingHandler) WithGroup(string) slog.Handler { return h }

// withMessage returns the attributes of the records logged with msg, in the order they were logged.
func (h *recordingHandler) withMessage(msg string) []map[string][]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []map[string][]string
	for _, r := range *h.records {
		if r.msg == msg {
			out = append(out, r.attrs)
		}
	}
	return out
}

func TestDHT_handleStream_find_node(t *testing.T) {
	ctx := context.Background()
	client, serverDHT := newPeerPair(t)

	s, err := client.NewStream(ctx, serverDHT.host.ID(), serverDHT.cfg.ProtocolID)
	require.NoError(t, err)

	trw := newTestReadWriter(s)

	req := &pb.Message{
		Type: pb.Message_FIND_NODE,
		Key:  []byte("random-key"),
	}

	err = trw.WriteMsg(req)
	require.NoError(t, err)

	resp, err := trw.ReadMsg()
	require.NoError(t, err)

	assert.Equal(t, pb.Message_FIND_NODE, resp.Type)
	assert.Equal(t, req.Key, resp.Key)
	assert.Len(t, resp.CloserPeers, 20)
	assert.Len(t, resp.ProviderPeers, 0)

	assert.NoError(t, s.Close())
}

func TestDHT_handleStream_unknown_message_type(t *testing.T) {
	ctx := context.Background()
	client, serverDHT := newPeerPair(t)

	s, err := client.NewStream(ctx, serverDHT.host.ID(), serverDHT.cfg.ProtocolID)
	require.NoError(t, err)

	trw := newTestReadWriter(s)

	req := &pb.Message{
		Type: pb.Message_MessageType(99),
		Key:  []byte("random-key"),
	}

	err = trw.WriteMsg(req)
	require.NoError(t, err)

	_, err = trw.ReadMsg()
	assert.ErrorIs(t, err, network.ErrReset)
}

func TestDHT_handleStream_supported_but_unregistered_message_type(t *testing.T) {
	ctx := context.Background()
	client, serverDHT := newPeerPair(t)

	// unregister providers
	delete(serverDHT.backends, namespaceProviders)

	s, err := client.NewStream(ctx, serverDHT.host.ID(), serverDHT.cfg.ProtocolID)
	require.NoError(t, err)

	trw := newTestReadWriter(s)

	req := &pb.Message{
		Type: pb.Message_GET_PROVIDERS,
		Key:  fmt.Appendf(nil, "/%s/random-key", namespaceProviders),
	}

	err = trw.WriteMsg(req)
	require.NoError(t, err)

	_, err = trw.ReadMsg()
	assert.ErrorIs(t, err, network.ErrReset)
}

func TestDHT_handleStream_reset_stream_without_message(t *testing.T) {
	ctx := context.Background()
	client, serverDHT := newPeerPair(t)

	s, err := client.NewStream(ctx, serverDHT.host.ID(), serverDHT.cfg.ProtocolID)
	require.NoError(t, err)

	err = s.Reset()
	require.NoError(t, err)
}

func TestDHT_handleStream_garbage_data(t *testing.T) {
	ctx := context.Background()
	client, serverDHT := newPeerPair(t)

	s, err := client.NewStream(ctx, serverDHT.host.ID(), serverDHT.cfg.ProtocolID)
	require.NoError(t, err)

	trw := newTestReadWriter(s)

	_, err = trw.w.Write([]byte("garbage-data"))
	require.NoError(t, err)

	_, err = trw.ReadMsg()
	assert.ErrorIs(t, err, network.ErrReset)
}

func TestDHT_handleStream_write_nil_data(t *testing.T) {
	ctx := context.Background()
	client, serverDHT := newPeerPair(t)

	s, err := client.NewStream(ctx, serverDHT.host.ID(), serverDHT.cfg.ProtocolID)
	require.NoError(t, err)

	trw := newTestReadWriter(s)

	_, err = trw.w.Write(nil)
	require.NoError(t, err)

	_, err = trw.ReadMsg()
	assert.ErrorIs(t, err, network.ErrReset)
}

func TestDHT_handleStream_graceful_close(t *testing.T) {
	ctx := context.Background()
	client, serverDHT := newPeerPair(t)

	s, err := client.NewStream(ctx, serverDHT.host.ID(), serverDHT.cfg.ProtocolID)
	require.NoError(t, err)

	err = s.Close()
	require.NoError(t, err)

	runtime.Gosched()
}
