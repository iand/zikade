package tele

import (
	"log/slog"
)

// Attributes that can be used with logging or tracing
const (
	AttrKeyError    = "error"
	AttrKeyPeerID   = "peer_id"
	AttrKeyKey      = "key"
	AttrKeyCacheHit = "hit"
)

func LogAttrError(err error) slog.Attr {
	return slog.Attr{Key: AttrKeyError, Value: slog.AnyValue(err)}
}
