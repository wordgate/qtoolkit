package appstore

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/spf13/viper"
)

type object = map[string]any

var (
	testLeafOID         = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 11, 1}
	testIntermediateOID = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 2, 1}
)

// chainOptions names what differs from a chain as Apple issues it.
type chainOptions struct {
	noLeafOID, noIntermediateOID bool
	leafCurve                    elliptic.Curve
	leafFrom, leafTo             time.Time
	leafIssuedByRoot             bool
}

// signer holds a certificate chain in the order of x5c and the key of its leaf.
type signer struct {
	rootPEM []byte
	x5c     []string
	key     *ecdsa.PrivateKey
}

func newSigner(t *testing.T, o chainOptions) *signer {
	t.Helper()
	if o.leafCurve == nil {
		o.leafCurve = elliptic.P256()
	}
	if o.leafFrom.IsZero() {
		o.leafFrom, o.leafTo = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	}
	mark := func(oid asn1.ObjectIdentifier, without bool) []pkix.Extension {
		if without {
			return nil
		}
		return []pkix.Extension{{Id: oid, Value: asn1.NullBytes}}
	}
	caFrom, caTo := time.Now().AddDate(-10, 0, 0), time.Now().AddDate(10, 0, 0)
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test Root"}, NotBefore: caFrom, NotAfter: caTo,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	intermediate := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "Test Intermediate"}, NotBefore: caFrom, NotAfter: caTo,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
		ExtraExtensions: mark(testIntermediateOID, o.noIntermediateOID),
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "Test Leaf"}, NotBefore: o.leafFrom, NotAfter: o.leafTo,
		KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true,
		ExtraExtensions: mark(testLeafOID, o.noLeafOID),
	}

	rootKey, intermediateKey, leafKey := newKey(t, elliptic.P384()), newKey(t, elliptic.P384()), newKey(t, o.leafCurve)
	rootDER := issue(t, root, root, &rootKey.PublicKey, rootKey)
	intermediateDER := issue(t, intermediate, root, &intermediateKey.PublicKey, rootKey)
	leafIssuer, leafIssuerKey := intermediate, intermediateKey
	if o.leafIssuedByRoot {
		leafIssuer, leafIssuerKey = root, rootKey
	}
	leafDER := issue(t, leaf, leafIssuer, &leafKey.PublicKey, leafIssuerKey)

	return &signer{
		rootPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER}),
		x5c: []string{
			base64.StdEncoding.EncodeToString(leafDER),
			base64.StdEncoding.EncodeToString(intermediateDER),
			base64.StdEncoding.EncodeToString(rootDER),
		},
		key: leafKey,
	}
}

func newKey(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func issue(t *testing.T, cert, parent *x509.Certificate, pub *ecdsa.PublicKey, parentKey *ecdsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, cert, parent, pub, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// trusted returns a signer whose root takes the place of Apple's for this test.
func trusted(t *testing.T, o chainOptions) *signer {
	t.Helper()
	s := newSigner(t, o)
	old := AppleRootCAPEM
	AppleRootCAPEM = s.rootPEM
	t.Cleanup(func() { AppleRootCAPEM = old })
	return s
}

func (s *signer) sign(t *testing.T, payload object) string {
	t.Helper()
	return s.signWithHeader(t, object{"alg": "ES256", "x5c": s.x5c}, payload)
}

// signWithHeader makes a correct ES256 signature whatever the header says, so that only the header is wrong.
func (s *signer) signWithHeader(t *testing.T, header, payload object) string {
	t.Helper()
	input := encode(t, header) + "." + encode(t, payload)
	hash := sha256.Sum256([]byte(input))
	r, v, err := ecdsa.Sign(rand.Reader, s.key, hash[:])
	if err != nil {
		t.Fatal(err)
	}
	size := (s.key.Curve.Params().BitSize + 7) / 8
	sig := append(r.FillBytes(make([]byte, size)), v.FillBytes(make([]byte, size))...)
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func encode(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func now() int64 { return time.Now().UnixMilli() }

func transaction() object {
	return object{
		"transactionId": "TX1", "originalTransactionId": "OTX1", "bundleId": "com.example.app",
		"environment": "Sandbox", "signedDate": now(),
	}
}

func renewal() object {
	return object{"originalTransactionId": "OTX1", "productId": "P1", "autoRenewStatus": 1, "signedDate": now()}
}

func wantError(t *testing.T, err error, part string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want one with %q", part)
	}
	if !strings.Contains(err.Error(), part) {
		t.Fatalf("error %q does not contain %q", err, part)
	}
}

// ---------- JWS verification ----------

func TestVerifyTransaction(t *testing.T) {
	s := trusted(t, chainOptions{})
	payload := transaction()
	payload["price"] = int64(2_399_000_000) // VND 2,399,000 in milliunits does not fit in 32 bits
	got, err := VerifyTransaction(s.sign(t, payload))
	if err != nil {
		t.Fatal(err)
	}
	if got.TransactionId != "TX1" || got.Environment != "Sandbox" || got.Price != 2_399_000_000 {
		t.Fatalf("got %+v", got)
	}
}

func TestVerifyTransactionRefuses(t *testing.T) {
	// Every case is right except for the one thing it names, and the error says which check refused it.
	header := func(change func(h object, s *signer)) func(*testing.T, *signer) string {
		return func(t *testing.T, s *signer) string {
			h := object{"alg": "ES256", "x5c": s.x5c}
			change(h, s)
			return s.signWithHeader(t, h, transaction())
		}
	}
	signature := func(change func(sig []byte) []byte) func(*testing.T, *signer) string {
		return func(t *testing.T, s *signer) string {
			parts := strings.Split(s.sign(t, transaction()), ".")
			sig, err := base64.RawURLEncoding.DecodeString(parts[2])
			if err != nil {
				t.Fatal(err)
			}
			return parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString(change(sig))
		}
	}
	signedDate := func(date any) func(*testing.T, *signer) string {
		return func(t *testing.T, s *signer) string {
			payload := transaction()
			payload["signedDate"] = date
			return s.sign(t, payload)
		}
	}
	valid := func(t *testing.T, s *signer) string { return s.sign(t, transaction()) }

	tests := []struct {
		name  string
		chain chainOptions
		jws   func(*testing.T, *signer) string
		want  string
	}{
		{"empty", chainOptions{}, func(*testing.T, *signer) string { return "" }, "not a compact JWS"},
		{"no x5c", chainOptions{}, header(func(h object, _ *signer) { delete(h, "x5c") }), "0 certificates"},
		{"one certificate", chainOptions{}, header(func(h object, s *signer) { h["x5c"] = s.x5c[:1] }), "1 certificates"},
		{"two certificates", chainOptions{}, header(func(h object, s *signer) { h["x5c"] = s.x5c[:2] }), "2 certificates"},
		{"four certificates", chainOptions{}, header(func(h object, s *signer) {
			h["x5c"] = append(slices.Clone(s.x5c), s.x5c[2])
		}), "4 certificates"},
		{"alg none", chainOptions{}, header(func(h object, _ *signer) { h["alg"] = "none" }), `alg "none"`},
		{"alg none without signature", chainOptions{}, func(t *testing.T, s *signer) string {
			return encode(t, object{"alg": "none", "x5c": s.x5c}) + "." + encode(t, transaction()) + "."
		}, `alg "none"`},
		{"alg HS256", chainOptions{}, header(func(h object, _ *signer) { h["alg"] = "HS256" }), `alg "HS256"`},
		{"leaf without Apple's extension", chainOptions{noLeafOID: true}, valid, "extension 1.2.840.113635.100.6.11.1"},
		{"intermediate without Apple's extension", chainOptions{noIntermediateOID: true}, valid, "extension 1.2.840.113635.100.6.2.1"},
		{"leaf key on P-384", chainOptions{leafCurve: elliptic.P384()}, valid, "P-256"},
		{"leaf issued by the root, not by the intermediate", chainOptions{leafIssuedByRoot: true}, valid, "certificate chain"},
		{"an attacker's complete chain with its own root", chainOptions{}, func(t *testing.T, _ *signer) string {
			return newSigner(t, chainOptions{}).sign(t, transaction())
		}, "certificate chain"},
		{"an attacker's leaf under the real intermediate", chainOptions{}, func(t *testing.T, s *signer) string {
			forger := newSigner(t, chainOptions{})
			forger.x5c = []string{forger.x5c[0], s.x5c[1], s.x5c[2]}
			return forger.sign(t, transaction())
		}, "certificate chain"},
		{"signed by another key", chainOptions{}, func(t *testing.T, s *signer) string {
			forger := &signer{x5c: s.x5c, key: newKey(t, elliptic.P256())}
			return forger.sign(t, transaction())
		}, "signature"},
		{"payload changed after signing", chainOptions{}, func(t *testing.T, s *signer) string {
			parts := strings.Split(s.sign(t, transaction()), ".")
			changed := transaction()
			changed["transactionId"] = "TX2"
			return parts[0] + "." + encode(t, changed) + "." + parts[2]
		}, "signature"},
		{"signature of 63 bytes", chainOptions{}, signature(func(b []byte) []byte { return b[:63] }), "signature"},
		{"signature of 65 bytes", chainOptions{}, signature(func(b []byte) []byte { return append(b, 0) }), "signature"},
		{"signature in ASN.1", chainOptions{}, signature(func(b []byte) []byte {
			der, _ := asn1.Marshal(struct{ R, S *big.Int }{new(big.Int).SetBytes(b[:32]), new(big.Int).SetBytes(b[32:])})
			return der
		}), "signature"},
		{"signed after the leaf expired", chainOptions{}, signedDate(time.Now().Add(2 * time.Hour).UnixMilli()), "certificate chain"},
		{"signed before the leaf was valid", chainOptions{}, signedDate(time.Now().Add(-2 * time.Hour).UnixMilli()), "certificate chain"},
		{"no signedDate", chainOptions{}, signedDate(nil), "certificate chain"},
		{"a renewal, not a transaction", chainOptions{}, func(t *testing.T, s *signer) string {
			return s.sign(t, renewal())
		}, "not a transaction"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := trusted(t, tt.chain)
			got, err := VerifyTransaction(tt.jws(t, s))
			wantError(t, err, tt.want)
			if got != nil {
				t.Fatalf("returned %+v beside the error", got)
			}
		})
	}
}

// A device keeps a transaction for years; the leaf that signed it has expired since.
func TestVerifyTransactionSignedByASinceExpiredLeaf(t *testing.T) {
	s := trusted(t, chainOptions{leafFrom: time.Now().AddDate(-3, 0, 0), leafTo: time.Now().AddDate(-1, 0, 0)})
	payload := transaction()
	payload["signedDate"] = time.Now().AddDate(-2, 0, 0).UnixMilli()
	if _, err := VerifyTransaction(s.sign(t, payload)); err != nil {
		t.Fatal(err)
	}
}

// The certificates Apple signs with since September 2025, from the tests of its app-store-server-library-node: they
// show that our rules accept Apple's own chain, which no test chain can.
func TestVerifyChainAcceptsApplesCertificates(t *testing.T) {
	const (
		leaf         = "MIIEMTCCA7agAwIBAgIQR8KHzdn554Z/UoradNx9tzAKBggqhkjOPQQDAzB1MUQwQgYDVQQDDDtBcHBsZSBXb3JsZHdpZGUgRGV2ZWxvcGVyIFJlbGF0aW9ucyBDZXJ0aWZpY2F0aW9uIEF1dGhvcml0eTELMAkGA1UECwwCRzYxEzARBgNVBAoMCkFwcGxlIEluYy4xCzAJBgNVBAYTAlVTMB4XDTI1MDkxOTE5NDQ1MVoXDTI3MTAxMzE3NDcyM1owgZIxQDA+BgNVBAMMN1Byb2QgRUNDIE1hYyBBcHAgU3RvcmUgYW5kIGlUdW5lcyBTdG9yZSBSZWNlaXB0IFNpZ25pbmcxLDAqBgNVBAsMI0FwcGxlIFdvcmxkd2lkZSBEZXZlbG9wZXIgUmVsYXRpb25zMRMwEQYDVQQKDApBcHBsZSBJbmMuMQswCQYDVQQGEwJVUzBZMBMGByqGSM49AgEGCCqGSM49AwEHA0IABNnVvhcv7iT+7Ex5tBMBgrQspHzIsXRi0Yxfek7lv8wEmj/bHiWtNwJqc2BoHzsQiEjP7KFIIKg4Y8y0/nynuAmjggIIMIICBDAMBgNVHRMBAf8EAjAAMB8GA1UdIwQYMBaAFD8vlCNR01DJmig97bB85c+lkGKZMHAGCCsGAQUFBwEBBGQwYjAtBggrBgEFBQcwAoYhaHR0cDovL2NlcnRzLmFwcGxlLmNvbS93d2RyZzYuZGVyMDEGCCsGAQUFBzABhiVodHRwOi8vb2NzcC5hcHBsZS5jb20vb2NzcDAzLXd3ZHJnNjAyMIIBHgYDVR0gBIIBFTCCAREwggENBgoqhkiG92NkBQYBMIH+MIHDBggrBgEFBQcCAjCBtgyBs1JlbGlhbmNlIG9uIHRoaXMgY2VydGlmaWNhdGUgYnkgYW55IHBhcnR5IGFzc3VtZXMgYWNjZXB0YW5jZSBvZiB0aGUgdGhlbiBhcHBsaWNhYmxlIHN0YW5kYXJkIHRlcm1zIGFuZCBjb25kaXRpb25zIG9mIHVzZSwgY2VydGlmaWNhdGUgcG9saWN5IGFuZCBjZXJ0aWZpY2F0aW9uIHByYWN0aWNlIHN0YXRlbWVudHMuMDYGCCsGAQUFBwIBFipodHRwOi8vd3d3LmFwcGxlLmNvbS9jZXJ0aWZpY2F0ZWF1dGhvcml0eS8wHQYDVR0OBBYEFIFioG4wMMVA1ku9zJmGNPAVn3eqMA4GA1UdDwEB/wQEAwIHgDAQBgoqhkiG92NkBgsBBAIFADAKBggqhkjOPQQDAwNpADBmAjEA+qXnREC7hXIWVLsLxznjRpIzPf7VHz9V/CTm8+LJlrQepnmcPvGLNcX6XPnlcgLAAjEA5IjNZKgg5pQ79knF4IbTXdKv8vutIDMXDmjPVT3dGvFtsGRwXOywR2kZCdSrfeot"
		intermediate = "MIIDFjCCApygAwIBAgIUIsGhRwp0c2nvU4YSycafPTjzbNcwCgYIKoZIzj0EAwMwZzEbMBkGA1UEAwwSQXBwbGUgUm9vdCBDQSAtIEczMSYwJAYDVQQLDB1BcHBsZSBDZXJ0aWZpY2F0aW9uIEF1dGhvcml0eTETMBEGA1UECgwKQXBwbGUgSW5jLjELMAkGA1UEBhMCVVMwHhcNMjEwMzE3MjAzNzEwWhcNMzYwMzE5MDAwMDAwWjB1MUQwQgYDVQQDDDtBcHBsZSBXb3JsZHdpZGUgRGV2ZWxvcGVyIFJlbGF0aW9ucyBDZXJ0aWZpY2F0aW9uIEF1dGhvcml0eTELMAkGA1UECwwCRzYxEzARBgNVBAoMCkFwcGxlIEluYy4xCzAJBgNVBAYTAlVTMHYwEAYHKoZIzj0CAQYFK4EEACIDYgAEbsQKC94PrlWmZXnXgtxzdVJL8T0SGYngDRGpngn3N6PT8JMEb7FDi4bBmPhCnZ3/sq6PF/cGcKXWsL5vOteRhyJ45x3ASP7cOB+aao90fcpxSv/EZFbniAbNgZGhIhpIo4H6MIH3MBIGA1UdEwEB/wQIMAYBAf8CAQAwHwYDVR0jBBgwFoAUu7DeoVgziJqkipnevr3rr9rLJKswRgYIKwYBBQUHAQEEOjA4MDYGCCsGAQUFBzABhipodHRwOi8vb2NzcC5hcHBsZS5jb20vb2NzcDAzLWFwcGxlcm9vdGNhZzMwNwYDVR0fBDAwLjAsoCqgKIYmaHR0cDovL2NybC5hcHBsZS5jb20vYXBwbGVyb290Y2FnMy5jcmwwHQYDVR0OBBYEFD8vlCNR01DJmig97bB85c+lkGKZMA4GA1UdDwEB/wQEAwIBBjAQBgoqhkiG92NkBgIBBAIFADAKBggqhkjOPQQDAwNoADBlAjBAXhSq5IyKogMCPtw490BaB677CaEGJXufQB/EqZGd6CSjiCtOnuMTbXVXmxxcxfkCMQDTSPxarZXvNrkxU3TkUMI33yzvFVVRT4wxWJC994OsdcZ4+RGNsYDyR5gmdr0nDGg="
		root         = "MIICQzCCAcmgAwIBAgIILcX8iNLFS5UwCgYIKoZIzj0EAwMwZzEbMBkGA1UEAwwSQXBwbGUgUm9vdCBDQSAtIEczMSYwJAYDVQQLDB1BcHBsZSBDZXJ0aWZpY2F0aW9uIEF1dGhvcml0eTETMBEGA1UECgwKQXBwbGUgSW5jLjELMAkGA1UEBhMCVVMwHhcNMTQwNDMwMTgxOTA2WhcNMzkwNDMwMTgxOTA2WjBnMRswGQYDVQQDDBJBcHBsZSBSb290IENBIC0gRzMxJjAkBgNVBAsMHUFwcGxlIENlcnRpZmljYXRpb24gQXV0aG9yaXR5MRMwEQYDVQQKDApBcHBsZSBJbmMuMQswCQYDVQQGEwJVUzB2MBAGByqGSM49AgEGBSuBBAAiA2IABJjpLz1AcqTtkyJygRMc3RCV8cWjTnHcFBbZDuWmBSp3ZHtfTjjTuxxEtX/1H7YyYl3J6YRbTzBPEVoA/VhYDKX1DyxNB0cTddqXl5dvMVztK517IDvYuVTZXpmkOlEKMaNCMEAwHQYDVR0OBBYEFLuw3qFYM4iapIqZ3r6966/ayySrMA8GA1UdEwEB/wQFMAMBAf8wDgYDVR0PAQH/BAQDAgEGMAoGCCqGSM49BAMDA2gAMGUCMQCD6cHEFl4aXTQY2e3v9GwOAEZLuN+yRhHFD/3meoyhpmvOwgPUnPWTxnS4at+qIxUCMG1mihDK1A3UT82NQz60imOlM27jbdoXt2QfyFMm+YhidDkLF1vLUagM6BgD56KyKA=="
	)
	x5c := []string{leaf, intermediate, root}
	if _, err := verifyChain(x5c, time.UnixMilli(1761962975000)); err != nil {
		t.Fatal(err)
	}
	_, err := verifyChain(x5c, time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC))
	wantError(t, err, "certificate chain")
}

// ---------- notifications ----------

func notification(data object) object {
	return object{
		"notificationType": "REFUND", "notificationUUID": "U1", "version": "2.0", "signedDate": now(), "data": data,
	}
}

func TestParseNotification(t *testing.T) {
	s := trusted(t, chainOptions{})
	n, err := ParseNotification(s.sign(t, notification(object{
		"bundleId": "com.example.app", "environment": "Production", "appAppleId": 123,
		"signedTransactionInfo": s.sign(t, transaction()),
		"signedRenewalInfo":     s.sign(t, renewal()),
	})))
	if err != nil {
		t.Fatal(err)
	}
	if n.Payload.NotificationType != NotificationType_REFUND || n.Payload.NotificationUUID != "U1" ||
		n.Payload.Data.BundleId != "com.example.app" {
		t.Fatalf("payload %+v", n.Payload)
	}
	if n.TransactionInfo.TransactionId != "TX1" || n.RenewalInfo.AutoRenewStatus != AutoRenewStatus_On {
		t.Fatalf("transaction %+v, renewal %+v", n.TransactionInfo, n.RenewalInfo)
	}
}

func TestParseNotificationSummary(t *testing.T) {
	s := trusted(t, chainOptions{})
	n, err := ParseNotification(s.sign(t, object{
		"notificationType": "RENEWAL_EXTENSION", "subtype": "SUMMARY", "signedDate": now(),
		"summary": object{"appAppleId": int64(6_448_744_655), "succeededCount": 7},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if n.Payload.Summary.AppAppleId != 6_448_744_655 || n.Payload.Summary.SucceededCount != 7 {
		t.Fatalf("summary %+v", n.Payload.Summary)
	}
	if n.TransactionInfo != nil || n.RenewalInfo != nil {
		t.Fatalf("signed parts out of nowhere: %+v, %+v", n.TransactionInfo, n.RenewalInfo)
	}
}

func TestParseNotificationRefuses(t *testing.T) {
	s := trusted(t, chainOptions{})
	forger := newSigner(t, chainOptions{})
	tests := []struct{ name, jws, want string }{
		{"empty", "", "not a compact JWS"},
		{"forged", forger.sign(t, notification(object{})), "certificate chain"},
		{"forged transaction inside", s.sign(t, notification(object{
			"signedTransactionInfo": forger.sign(t, transaction()),
			"signedRenewalInfo":     s.sign(t, renewal()),
		})), "signedTransactionInfo"},
		{"forged renewal inside", s.sign(t, notification(object{
			"signedTransactionInfo": s.sign(t, transaction()),
			"signedRenewalInfo":     forger.sign(t, renewal()),
		})), "signedRenewalInfo"},
		// Every customer holds transactions that Apple has signed.
		{"a transaction, not a notification", s.sign(t, transaction()), "not a notification"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n, err := ParseNotification(tt.jws)
			wantError(t, err, tt.want)
			if n != nil {
				t.Fatalf("returned %+v beside the error", n)
			}
		})
	}
}

// ---------- App Store Server API ----------

func setIAPConfig(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key := newKey(t, elliptic.P256())
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	viper.Set("appstore.iap.key", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	viper.Set("appstore.iap.keyId", "KEY1")
	viper.Set("appstore.iap.issuer", "ISSUER1")
	t.Cleanup(viper.Reset)
	return key
}

func TestGenerateJwtToken(t *testing.T) {
	key := setIAPConfig(t)
	signed, err := GenerateJwtToken("com.example.app")
	if err != nil {
		t.Fatal(err)
	}
	claims := jwt.MapClaims{}
	token, err := jwt.ParseWithClaims(signed, claims, func(*jwt.Token) (any, error) { return &key.PublicKey, nil },
		jwt.WithValidMethods([]string{"ES256"}), jwt.WithAudience("appstoreconnect-v1"), jwt.WithIssuer("ISSUER1"),
		jwt.WithExpirationRequired())
	if err != nil {
		t.Fatal(err)
	}
	if token.Header["kid"] != "KEY1" || claims["bid"] != "com.example.app" {
		t.Fatalf("header %v, claims %v", token.Header, claims)
	}
}

func TestGenerateJwtTokenNamesTheMissingKey(t *testing.T) {
	for _, key := range []string{"appstore.iap.key", "appstore.iap.keyId", "appstore.iap.issuer"} {
		t.Run(key, func(t *testing.T) {
			setIAPConfig(t)
			viper.Set(key, "")
			_, err := GenerateJwtToken("com.example.app")
			wantError(t, err, key+" is required")
		})
	}
}

// fakeApple is one environment of the App Store Server API: it gives one answer and notes what was asked.
type fakeApple struct {
	status   int
	body     string
	requests []string
}

func (f *fakeApple) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.requests = append(f.requests, r.RequestURI)
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		http.Error(w, "no token", http.StatusTeapot)
		return
	}
	w.WriteHeader(f.status)
	_, _ = w.Write([]byte(f.body))
}

func startApple(t *testing.T, production, sandbox *fakeApple) {
	t.Helper()
	setIAPConfig(t)
	oldProduction, oldSandbox := productionURL, sandboxURL
	t.Cleanup(func() { productionURL, sandboxURL = oldProduction, oldSandbox })
	for url, fake := range map[*string]*fakeApple{&productionURL: production, &sandboxURL: sandbox} {
		server := httptest.NewServer(fake)
		t.Cleanup(server.Close)
		*url = server.URL
	}
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// lookups are the two functions that ask Apple. ask returns the environment named in the answer.
var lookups = []struct {
	name, path string
	answer     func(t *testing.T, s *signer, environment string) string
	ask        func(id string) (string, error)
}{
	{
		"GetTransaction", "/inApps/v1/transactions/",
		func(t *testing.T, s *signer, environment string) string {
			payload := transaction()
			payload["environment"] = environment
			return toJSON(t, object{"signedTransactionInfo": s.sign(t, payload)})
		},
		func(id string) (string, error) {
			info, err := GetTransaction(context.Background(), "com.example.app", id)
			if err != nil {
				return "", err
			}
			return info.Environment, nil
		},
	},
	{
		"GetAllSubscriptionStatuses", "/inApps/v1/subscriptions/",
		func(t *testing.T, _ *signer, environment string) string {
			return toJSON(t, object{"environment": environment})
		},
		func(id string) (string, error) {
			statuses, err := GetAllSubscriptionStatuses(context.Background(), "com.example.app", id)
			if err != nil {
				return "", err
			}
			return statuses.Environment, nil
		},
	},
}

func TestLookupFallback(t *testing.T) {
	const notFound = `{"errorCode":4040010,"errorMessage":"Transaction id not found."}`
	tests := []struct {
		name                          string
		production, sandbox           int
		productionBody, sandboxBody   string // empty: a good answer for 200
		wantEnvironment, wantErr      string
		wantSandboxAsked, unreachable bool
	}{
		{name: "found in production", production: 200, wantEnvironment: "Production"},
		{name: "unknown in production", production: 404, productionBody: notFound, sandbox: 200,
			wantSandboxAsked: true, wantEnvironment: "Sandbox"},
		{name: "unknown in both", production: 404, productionBody: notFound, sandbox: 404, sandboxBody: notFound,
			wantSandboxAsked: true, wantErr: "4040010"},
		{name: "unknown in production, sandbox down", production: 404, productionBody: notFound, sandbox: 503,
			wantSandboxAsked: true, wantErr: "503"},
		{name: "unauthorized in production only", production: 401, sandbox: 200,
			wantSandboxAsked: true, wantEnvironment: "Sandbox"},
		{name: "unauthorized, then unknown in the sandbox", production: 401, sandbox: 404, sandboxBody: notFound,
			wantSandboxAsked: true, wantErr: "401"},
		{name: "unauthorized, then an unusable answer", production: 401, sandbox: 200, sandboxBody: "<html>",
			wantSandboxAsked: true, wantErr: "401"},
		{name: "404 for another reason", production: 404, productionBody: `{"errorCode":4040003}`, sandbox: 200, wantErr: "4040003"},
		{name: "404 that is not JSON", production: 404, productionBody: "<html>", sandbox: 200, wantErr: "404"},
		{name: "bad request", production: 400, productionBody: `{"errorCode":4000006}`, sandbox: 200, wantErr: "4000006"},
		{name: "rate limit", production: 429, sandbox: 200, wantErr: "429"},
		{name: "server error", production: 500, sandbox: 200, wantErr: "500"},
		{name: "unusable answer", production: 200, productionBody: "<html>", sandbox: 200, wantErr: "invalid character"},
		{name: "unreachable", unreachable: true, sandbox: 200, wantErr: "connect"},
	}
	for _, lookup := range lookups {
		for _, tt := range tests {
			t.Run(lookup.name+"/"+tt.name, func(t *testing.T) {
				s := trusted(t, chainOptions{})
				production := &fakeApple{status: tt.production, body: tt.productionBody}
				sandbox := &fakeApple{status: tt.sandbox, body: tt.sandboxBody}
				if tt.production == 200 && tt.productionBody == "" {
					production.body = lookup.answer(t, s, "Production")
				}
				if tt.sandbox == 200 && tt.sandboxBody == "" {
					sandbox.body = lookup.answer(t, s, "Sandbox")
				}
				startApple(t, production, sandbox)
				if tt.unreachable {
					closed := httptest.NewServer(nil)
					closed.Close()
					productionURL = closed.URL
				}

				environment, err := lookup.ask("TX1")
				if tt.wantErr != "" {
					wantError(t, err, tt.wantErr)
				} else if err != nil {
					t.Fatal(err)
				}
				if environment != tt.wantEnvironment {
					t.Errorf("answer from %q, want %q", environment, tt.wantEnvironment)
				}
				if asked := len(sandbox.requests) > 0; asked != tt.wantSandboxAsked {
					t.Errorf("sandbox asked: %v, want %v", asked, tt.wantSandboxAsked)
				}
			})
		}
	}
}

// The id comes from the client: it must not lead our signed request to another endpoint.
func TestLookupTransactionID(t *testing.T) {
	escaped := map[string]string{
		"2000000123":        "2000000123",
		"../../v2/refund/1": "..%2F..%2Fv2%2Frefund%2F1",
		"1?status=1":        "1%3Fstatus=1",
		"1#x":               "1%23x",
		"%2e%2e":            "%252e%252e",
	}
	for _, lookup := range lookups {
		for id, want := range escaped {
			t.Run(lookup.name+"/"+id, func(t *testing.T) {
				production := &fakeApple{status: 500}
				startApple(t, production, &fakeApple{status: 500})
				_, _ = lookup.ask(id)
				if !slices.Equal(production.requests, []string{lookup.path + want}) {
					t.Fatalf("asked %q, want %q", production.requests, lookup.path+want)
				}
			})
		}
		for _, id := range []string{"", ".", ".."} {
			t.Run(fmt.Sprintf("%s/refuses %q", lookup.name, id), func(t *testing.T) {
				production, sandbox := &fakeApple{status: 500}, &fakeApple{status: 500}
				startApple(t, production, sandbox)
				_, err := lookup.ask(id)
				wantError(t, err, "transaction id")
				if len(production.requests)+len(sandbox.requests) > 0 {
					t.Fatalf("asked %q %q", production.requests, sandbox.requests)
				}
			})
		}
	}
}

func TestGetTransactionRefusesAForgedAnswer(t *testing.T) {
	trusted(t, chainOptions{})
	sandbox := &fakeApple{status: 200}
	startApple(t, &fakeApple{status: 200, body: toJSON(t, object{
		"signedTransactionInfo": newSigner(t, chainOptions{}).sign(t, transaction()),
	})}, sandbox)
	info, err := GetTransaction(context.Background(), "com.example.app", "TX1")
	wantError(t, err, "certificate chain")
	if info != nil || len(sandbox.requests) > 0 {
		t.Fatalf("info %+v, sandbox asked %q", info, sandbox.requests)
	}
}

func TestGetAllSubscriptionStatuses(t *testing.T) {
	s, forger := trusted(t, chainOptions{}), newSigner(t, chainOptions{})
	production := &fakeApple{status: 200, body: toJSON(t, object{
		"bundleId": "com.example.app", "appAppleId": 123,
		"data": []object{{"subscriptionGroupIdentifier": "G1", "lastTransactions": []object{
			{"status": 1, "originalTransactionId": "OTX1",
				"signedTransactionInfo": s.sign(t, transaction()), "signedRenewalInfo": s.sign(t, renewal())},
			{"status": 5, "originalTransactionId": "OTX2",
				"signedTransactionInfo": forger.sign(t, transaction()), "signedRenewalInfo": forger.sign(t, renewal())},
		}}},
	})}
	startApple(t, production, &fakeApple{status: 500})

	statuses, err := GetAllSubscriptionStatuses(context.Background(), "com.example.app", "TX1",
		SubscriptionStatus_Active, SubscriptionStatus_Revoked)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/inApps/v1/subscriptions/TX1?status=1&status=5"}; !slices.Equal(production.requests, want) {
		t.Fatalf("asked %q, want %q", production.requests, want)
	}
	good, forged := statuses.Data[0].LastTransactions[0], statuses.Data[0].LastTransactions[1]
	if good.Status != SubscriptionStatus_Active || good.OriginalTransactionId != "OTX1" {
		t.Fatalf("got %+v", good)
	}
	info, err := good.DecodeTransaction()
	if err != nil || info.TransactionId != "TX1" {
		t.Fatalf("transaction %+v, %v", info, err)
	}
	renewalInfo, err := good.DecodeRenewal()
	if err != nil || renewalInfo.ProductId != "P1" {
		t.Fatalf("renewal %+v, %v", renewalInfo, err)
	}
	if info, err = forged.DecodeTransaction(); err == nil || info != nil {
		t.Errorf("forged transaction accepted: %+v, %v", info, err)
	}
	if renewalInfo, err = forged.DecodeRenewal(); err == nil || renewalInfo != nil {
		t.Errorf("forged renewal accepted: %+v, %v", renewalInfo, err)
	}
}

func TestLookupWithoutBundleID(t *testing.T) {
	startApple(t, &fakeApple{status: 500}, &fakeApple{status: 500})
	_, err := GetTransaction(context.Background(), "", "TX1")
	wantError(t, err, "bundle id")
	_, err = GetAllSubscriptionStatuses(context.Background(), "", "TX1")
	wantError(t, err, "bundle id")
}
