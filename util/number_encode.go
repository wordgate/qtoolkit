package util

import (
	"errors"
	"math/bits"
	"math/rand"
	"strings"
)

// Codes already issued depend on these two alphabets, on the shuffle and on the
// arithmetic below: none of them may ever change.
const (
	charsetCaseSensitive   = "23456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghjkmnpqrstuvwxyz"
	charsetCaseInsensitive = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
)

var errInvalidCode = errors.New("invalid code")

// NumEncoder turns ids into fixed-length codes and back, for invite codes.
type NumEncoder struct {
	length        int
	coprime       int
	decodeFactor  uint16
	maxSupport    uint64
	charset       string // shuffled by the seed
	caseSensitive bool
	base          uint64
}

// NewNumEncoder returns the encoder of codes of the given length: 1 to 11
// characters with case, 1 to 12 without. The seed chooses the codes.
func NewNumEncoder(length uint8, seed int64, caseSensitive bool) (*NumEncoder, error) {
	if length == 0 {
		return nil, errors.New("code length must not be 0")
	}
	charset := charsetCaseInsensitive
	if caseSensitive {
		charset = charsetCaseSensitive
	}
	base := uint64(len(charset))

	// The number of ids, base^length, has to fit into a uint64.
	capacity := uint64(1)
	for range length {
		high, low := bits.Mul64(capacity, base)
		if high != 0 {
			return nil, errors.New("code length too large")
		}
		capacity = low
	}

	return &NumEncoder{
		length:        int(length),
		coprime:       int(minCoprime(uint64(length))),
		decodeFactor:  uint16(len(charset)) * uint16(length),
		maxSupport:    capacity - 1,
		charset:       shuffleCharset(charset, seed),
		caseSensitive: caseSensitive,
		base:          base,
	}, nil
}

// Encode returns the code of id.
func (g *NumEncoder) Encode(id uint64) (string, error) {
	if id > g.maxSupport {
		return "", errors.New("id out of range")
	}

	// Digits of id, each shifted by the first one so that neighbours differ.
	idx := make([]uint16, g.length)
	for i := 0; i < g.length; i++ {
		idx[i] = uint16(id % g.base)
		idx[i] = (idx[i] + uint16(i)*idx[0]) % uint16(g.base)
		id /= g.base
	}

	// The digits are written out of order.
	var buf strings.Builder
	buf.Grow(g.length)
	for i := 0; i < g.length; i++ {
		n := i * g.coprime % g.length
		buf.WriteByte(g.charset[idx[n]])
	}

	return buf.String(), nil
}

// Decode returns the id of a code. Anything Encode cannot have written is an
// error: another length, or a character outside the alphabet. When case does not
// count, lower case is accepted. A typo inside the alphabet gives another id.
func (g *NumEncoder) Decode(code string) (uint64, error) {
	if !g.caseSensitive {
		code = strings.ToUpper(code)
	}
	if len(code) != g.length {
		return 0, errInvalidCode
	}
	idx := make([]uint16, g.length)
	for i := 0; i < g.length; i++ {
		n := strings.IndexByte(g.charset, code[i])
		if n < 0 {
			return 0, errInvalidCode
		}
		idx[i*g.coprime%g.length] = uint16(n)
	}

	var id uint64
	for i := g.length - 1; i >= 0; i-- {
		id *= g.base
		idx[i] = (idx[i] + g.decodeFactor - idx[0]*uint16(i)) % uint16(g.base)
		id += uint64(idx[i])
	}

	return id, nil
}

// minCoprime returns the smallest number above 1 that is coprime to n.
func minCoprime(n uint64) uint64 {
	if n == 1 {
		return 2
	}
	for i := uint64(2); i < n; i++ {
		if isCoprime(i, n) {
			return i
		}
	}
	// Only n == 2 gets here; n+1 is always coprime to n.
	return n + 1
}

func isCoprime(n, m uint64) bool {
	return gcd(n, m) == 1
}

func gcd(n, m uint64) uint64 {
	if m == 0 {
		return n
	}
	return gcd(m, n%m)
}

// math/rand, not v2: issued codes depend on its sequence for a seed.
func shuffleCharset(charset string, seed int64) string {
	chars := []rune(charset)

	r := rand.New(rand.NewSource(seed))

	// Fisher-Yates.
	for i := len(chars) - 1; i > 0; i-- {
		j := r.Intn(i + 1)
		chars[i], chars[j] = chars[j], chars[i]
	}

	return string(chars)
}
