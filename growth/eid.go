package growth

import (
	"crypto/sha1"
	"fmt"
)

var eidNS = [16]byte{0x40, 0x2b, 0x90, 0x65, 0xa3, 0xf8, 0x50, 0x0f, 0x91, 0x4c, 0x7b, 0xaf, 0x21, 0xff, 0xc1, 0xa8}

// EID returns a deterministic event id (RFC 4122 UUIDv5) for a server event
// derived from a business record, so retries of the same event are stored once.
func EID(kind, key string) string {
	h := sha1.New()
	h.Write(eidNS[:])
	h.Write([]byte(kind + ":" + key))
	b := h.Sum(nil)[:16]
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
