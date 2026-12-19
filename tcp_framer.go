package breeze

import (
	"encoding/binary"
	"errors"
	"fmt"
)

var (
	ErrTCPFrameTooLarge  = errors.New("breeze: frame exceeds configured maximum")
	ErrTCPMalformedFrame = errors.New("breeze: malformed frame")
	ErrTCPPendingBytes   = errors.New("breeze: connection pending-byte limit reached")
)

// Framer returns the next payload and the total bytes consumed, including its
// prefix. (nil, 0, nil) means incomplete. Returned payload may alias buf and is
// valid only during OnFrame unless the implementation copies it.
type Framer interface {
	NextFrame(buf []byte, maxFrame int) (payload []byte, consumed int, err error)
}

type FramerFunc func([]byte, int) ([]byte, int, error)

func (f FramerFunc) NextFrame(buf []byte, max int) ([]byte, int, error) { return f(buf, max) }

// NewLengthPrefixFramer frames an unsigned big/little-endian length prefix of
// 1, 2, 4 or 8 bytes. The prefix is not included in the delivered payload.
func NewLengthPrefixFramer(order binary.ByteOrder, prefixBytes int) (Framer, error) {
	if order == nil || (prefixBytes != 1 && prefixBytes != 2 && prefixBytes != 4 && prefixBytes != 8) {
		return nil, errors.New("breeze: length prefix needs a byte order and 1, 2, 4 or 8 bytes")
	}
	return FramerFunc(func(buf []byte, max int) ([]byte, int, error) {
		if len(buf) < prefixBytes {
			return nil, 0, nil
		}
		var n uint64
		switch prefixBytes {
		case 1:
			n = uint64(buf[0])
		case 2:
			n = uint64(order.Uint16(buf))
		case 4:
			n = uint64(order.Uint32(buf))
		case 8:
			n = order.Uint64(buf)
		}
		if max > 0 && n > uint64(max) {
			return nil, 0, ErrTCPFrameTooLarge
		}
		if n > uint64(^uint(0)>>1)-uint64(prefixBytes) {
			return nil, 0, ErrTCPFrameTooLarge
		}
		total := uint64(prefixBytes) + n
		if uint64(len(buf)) < total {
			return nil, 0, nil
		}
		return buf[prefixBytes:total], int(total), nil
	}), nil
}

// VarintFramer frames an unsigned varint length followed by that many bytes.
func VarintFramer() Framer {
	return FramerFunc(func(buf []byte, max int) ([]byte, int, error) {
		n, prefix := binary.Uvarint(buf)
		if prefix == 0 {
			return nil, 0, nil
		}
		if prefix < 0 {
			return nil, 0, ErrTCPMalformedFrame
		}
		if max > 0 && n > uint64(max) {
			return nil, 0, ErrTCPFrameTooLarge
		}
		if n > uint64(^uint(0)>>1)-uint64(prefix) {
			return nil, 0, ErrTCPFrameTooLarge
		}
		total := uint64(prefix) + n
		if uint64(len(buf)) < total {
			return nil, 0, nil
		}
		return buf[prefix:total], int(total), nil
	})
}

// AppendLengthPrefix appends a frame to dst. It is the encoding counterpart of
// NewLengthPrefixFramer and is useful for clients as well as protocol handlers.
func AppendLengthPrefix(dst, payload []byte, order binary.ByteOrder, prefixBytes int) ([]byte, error) {
	if prefixBytes != 1 && prefixBytes != 2 && prefixBytes != 4 && prefixBytes != 8 {
		return nil, fmt.Errorf("breeze: unsupported prefix size %d", prefixBytes)
	}
	if len(payload) > int(^uint(0)>>1)-prefixBytes {
		return nil, ErrTCPFrameTooLarge
	}
	switch prefixBytes {
	case 1:
		if len(payload) > 255 {
			return nil, ErrTCPFrameTooLarge
		}
	case 2:
		if len(payload) > 65535 {
			return nil, ErrTCPFrameTooLarge
		}
	case 4:
		if uint64(len(payload)) > uint64(^uint32(0)) {
			return nil, ErrTCPFrameTooLarge
		}
	}

	start := len(dst)
	needed := prefixBytes + len(payload)
	if needed > cap(dst)-start {
		grown := make([]byte, start+needed)
		copy(grown, dst)
		dst = grown
	} else {
		dst = dst[:start+needed]
	}
	// A reused backing array can contain stale bytes beyond len(dst); clear only
	// the appended window so append semantics are preserved with one allocation.
	clear(dst[start:])
	switch prefixBytes {
	case 1:
		dst[start] = byte(len(payload))
	case 2:
		order.PutUint16(dst[start:], uint16(len(payload)))
	case 4:
		order.PutUint32(dst[start:], uint32(len(payload)))
	case 8:
		order.PutUint64(dst[start:], uint64(len(payload)))
	}
	copy(dst[start+prefixBytes:], payload)
	return dst, nil
}
