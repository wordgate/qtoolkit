package appstore

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Apple Root CA G3 issues certificates for many purposes. These extensions mark the ones for the App Store: on the leaf
// the signing of receipts, on the intermediate the Worldwide Developer Relations authority.
var (
	leafExtension         = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 11, 1}
	intermediateExtension = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 2, 1}
)

// VerifyTransaction checks a transaction signed by Apple (StoreKit's Transaction.jwsRepresentation) and returns it.
func VerifyTransaction(jws string) (*TransactionInfo, error) {
	var info TransactionInfo
	if err := verifyJWS(jws, &info); err != nil {
		return nil, err
	}
	// Apple signs renewals and notifications with the same certificate.
	if info.TransactionId == "" || info.OriginalTransactionId == "" {
		return nil, errors.New("signed by Apple, but not a transaction")
	}
	return &info, nil
}

func verifyRenewal(jws string) (*RenewalInfo, error) {
	var info RenewalInfo
	if err := verifyJWS(jws, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// ParseNotification checks an App Store Server Notification V2 (signedPayload in the request's body), with the signed
// transaction and renewal inside it, and returns it.
func ParseNotification(signedPayload string) (*Notification, error) {
	var payload NotificationPayload
	if err := verifyJWS(signedPayload, &payload); err != nil {
		return nil, err
	}
	// Every customer holds transactions signed with the same certificate and can send one here.
	if payload.NotificationType == "" {
		return nil, errors.New("signed by Apple, but not a notification")
	}
	n := &Notification{Payload: &payload}
	var err error
	if jws := payload.Data.SignedTransactionInfo; jws != "" {
		if n.TransactionInfo, err = VerifyTransaction(jws); err != nil {
			return nil, fmt.Errorf("signedTransactionInfo: %w", err)
		}
	}
	if jws := payload.Data.SignedRenewalInfo; jws != "" {
		if n.RenewalInfo, err = verifyRenewal(jws); err != nil {
			return nil, fmt.Errorf("signedRenewalInfo: %w", err)
		}
	}
	return n, nil
}

// verifyJWS is the only way from signed text to data: it fills out after the certificate chain and the signature hold.
func verifyJWS(jws string, out any) error {
	parts := strings.Split(jws, ".")
	if len(parts) != 3 {
		return errors.New("not a compact JWS")
	}
	rawHeader, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return fmt.Errorf("JWS header: %w", err)
	}
	var header struct {
		Alg string   `json:"alg"`
		X5c []string `json:"x5c"`
	}
	if err := json.Unmarshal(rawHeader, &header); err != nil {
		return fmt.Errorf("JWS header: %w", err)
	}
	if header.Alg != "ES256" {
		return fmt.Errorf("JWS with alg %q, want ES256", header.Alg)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return fmt.Errorf("JWS payload: %w", err)
	}

	// The certificates must have been valid when Apple signed, not now: a device keeps a transaction for years, a leaf
	// lives for about two. Apple's own libraries do the same when they do not ask for revocation. The date is not
	// verified yet and serves only this check: whoever could lie about it would need a key that Apple certified.
	var signed struct {
		Date int64 `json:"signedDate"`
	}
	if err := json.Unmarshal(payload, &signed); err != nil {
		return fmt.Errorf("JWS payload: %w", err)
	}
	key, err := verifyChain(header.X5c, time.UnixMilli(signed.Date))
	if err != nil {
		return err
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return fmt.Errorf("JWS signature: %w", err)
	}
	// Verify also refuses a signature that is not 64 bytes long.
	if err := jwt.SigningMethodES256.Verify(parts[0]+"."+parts[1], sig, key); err != nil {
		return fmt.Errorf("JWS signature: %w", err)
	}
	return json.Unmarshal(payload, out)
}

// verifyChain checks that x5c is an App Store signing chain, valid at that time, and returns the key of its leaf.
func verifyChain(x5c []string, at time.Time) (*ecdsa.PublicKey, error) {
	// Leaf, intermediate, root, as Apple documents it. The root is not read: the one we trust is AppleRootCAPEM.
	if len(x5c) != 3 {
		return nil, fmt.Errorf("x5c has %d certificates, want 3", len(x5c))
	}
	leaf, err := parseCertificate(x5c[0], leafExtension)
	if err != nil {
		return nil, fmt.Errorf("leaf certificate: %w", err)
	}
	intermediate, err := parseCertificate(x5c[1], intermediateExtension)
	if err != nil {
		return nil, fmt.Errorf("intermediate certificate: %w", err)
	}

	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	roots.AppendCertsFromPEM(AppleRootCAPEM)
	intermediates.AddCert(intermediate)
	chains, err := leaf.Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates, CurrentTime: at, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	if err != nil {
		return nil, fmt.Errorf("certificate chain: %w", err)
	}
	// A leaf issued by the root itself would verify without the intermediate, whose extension then proves nothing.
	if len(chains[0]) != 3 {
		return nil, errors.New("certificate chain: the intermediate did not issue the leaf")
	}

	key, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("leaf certificate: the key is not on P-256")
	}
	return key, nil
}

func parseCertificate(text string, extension asn1.ObjectIdentifier) (*x509.Certificate, error) {
	der, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	for _, e := range cert.Extensions {
		if e.Id.Equal(extension) {
			return cert, nil
		}
	}
	return nil, fmt.Errorf("Apple's extension %s is missing", extension)
}
