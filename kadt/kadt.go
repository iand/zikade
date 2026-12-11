// Package kadt contains the kademlia types for interacting with go-libdht.
package kadt

import (
	"crypto/sha256"

	"github.com/ipfs/go-libdht/kad"
	"github.com/ipfs/go-libdht/kad/key/bit256"
	"github.com/libp2p/go-libp2p/core/peer"
)

// Key is a type alias for the type of key that's used with this DHT
// implementation. In the Amino DHT, we are sending around the preimage
// of the actual key that's used for calculating Kademlia distance. That's
// why this Key struct also holds the preimage bytes.
type Key struct {
	key      bit256.Key
	preimage []byte
}

var _ kad.Key[Key] = (*Key)(nil)

// NewKey initializes a new key struct based on the given preimage bytes. These
// bytes are SHA256 hashed and stored as the actual Kademlia key that's used
// to calculate distances in the XOR keyspace.
func NewKey(preimage []byte) Key {
	h := sha256.Sum256(preimage)
	return Key{
		key:      bit256.NewKey(h[:]),
		preimage: preimage,
	}
}

// MsgKey returns the bytes that should be used inside Kademlia RPC messages.
// The returned value is the preimage to the actual Kademlia key. To arrive
// at the Kademlia key, these MsgKey bytes must be SHA256 hashed
func (k Key) MsgKey() []byte {
	return k.preimage
}

func (k Key) BitLen() int {
	return k.key.BitLen()
}

func (k Key) Bit(i int) uint {
	return k.key.Bit(i)
}

func (k Key) Xor(other Key) Key {
	return Key{key: k.key.Xor(other.key)}
}

func (k Key) CommonPrefixLength(other Key) int {
	return k.key.CommonPrefixLength(other.key)
}

func (k Key) Compare(other Key) int {
	return k.key.Compare(other.key)
}

// HexString returns a string containing the hexadecimal representation of the key.
func (k Key) HexString() string {
	return k.key.HexString()
}

// PeerID is a [peer.ID] together with its Kademlia key, and implements the [kad.NodeID]
// interface. Create one with [NewPeerID].
//
// A PeerID cannot be compared with == or used as a map key, because its key holds a byte
// slice. Compare two with [PeerID.Equal], and key a map by [PeerID.ID].
type PeerID struct {
	id  peer.ID
	key Key
}

// assertion that PeerID implements the kad.NodeID interface
var _ kad.NodeID[Key] = PeerID{}

// NewPeerID returns the [PeerID] for id, computing its Kademlia key once.
func NewPeerID(id peer.ID) PeerID {
	return PeerID{id: id, key: NewKey([]byte(id))}
}

// ID returns the [peer.ID] of the PeerID.
func (p PeerID) ID() peer.ID {
	return p.id
}

// Key returns the Kademlia key of the PeerID, which is the SHA256 hash of the [peer.ID]. The
// zero PeerID has no stored key, so its key is computed on each call.
func (p PeerID) Key() Key {
	if p.key.key == (bit256.Key{}) {
		return NewKey([]byte(p.id))
	}
	return p.key
}

// String calls String on the underlying [peer.ID] and returns a string like
// QmFoo or 12D3KooBar.
func (p PeerID) String() string {
	return p.id.String()
}

// Equal compares the [PeerID] with another by comparing the underlying [peer.ID].
func (p PeerID) Equal(o PeerID) bool {
	return p.id == o.id
}

// RoutingTable is a mapping between [Key] and [PeerID] and provides methods to interact with the mapping
// and find PeerIDs close to a particular Key.
type RoutingTable interface {
	kad.RoutingTable[Key, PeerID]

	// Cpl returns the longest common prefix length the supplied key shares with the table's key.
	Cpl(kk Key) int

	// CplSize returns the number of nodes in the table whose longest common prefix with the table's key is of length cpl.
	CplSize(cpl int) int
}
