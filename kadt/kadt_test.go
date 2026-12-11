package kadt_test

import (
	"bytes"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/probe-lab/zikade/kadt"
)

const (
	idA = peer.ID("12D3KooWAaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	idB = peer.ID("12D3KooWBbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
)

func TestPeerID(t *testing.T) {
	testCases := []struct {
		name string
		id   peer.ID
	}{
		{name: "id", id: idA},
		{name: "empty id", id: ""},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			p := kadt.NewPeerID(tc.id)
			want := kadt.NewKey([]byte(tc.id))

			if p.Key().Compare(want) != 0 {
				t.Errorf("Key() = %s, want %s", p.Key().HexString(), want.HexString())
			}
			if !bytes.Equal(p.Key().MsgKey(), []byte(tc.id)) {
				t.Errorf("Key().MsgKey() = %x, want %x", p.Key().MsgKey(), []byte(tc.id))
			}
			if p.ID() != tc.id {
				t.Errorf("ID() = %q, want %q", p.ID(), tc.id)
			}
			if p.String() != tc.id.String() {
				t.Errorf("String() = %q, want %q", p.String(), tc.id.String())
			}
		})
	}
}

func TestPeerIDZeroValueKey(t *testing.T) {
	var p kadt.PeerID
	want := kadt.NewKey(nil)
	if p.Key().Compare(want) != 0 {
		t.Errorf("zero PeerID Key() = %s, want %s", p.Key().HexString(), want.HexString())
	}
}

func TestPeerIDEqual(t *testing.T) {
	testCases := []struct {
		name string
		a, b peer.ID
		want bool
	}{
		{name: "same id", a: idA, b: idA, want: true},
		{name: "different ids", a: idA, b: idB, want: false},
		{name: "id and empty id", a: idA, b: "", want: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := kadt.NewPeerID(tc.a).Equal(kadt.NewPeerID(tc.b)); got != tc.want {
				t.Errorf("Equal() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPeerIDKeyDoesNotAllocate(t *testing.T) {
	p := kadt.NewPeerID(idA)
	if allocs := testing.AllocsPerRun(100, func() { _ = p.Key() }); allocs != 0 {
		t.Errorf("Key() allocated %v times per call, want 0", allocs)
	}
}
