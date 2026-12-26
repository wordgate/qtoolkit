// Package appstore asks Apple's App Store Server API about in-app purchases and reads what Apple signs: the answers of
// that API, App Store Server Notifications V2 and the transactions a device sends.
//
//	info, err := appstore.GetTransaction(ctx, "com.example.app", transactionID)
//	n, err := appstore.ParseNotification(signedPayload)
//
// Nothing signed is returned before its signature and certificate chain are checked. A valid signature says that Apple
// made the content, not that it is about your app or your user: the README lists what the caller checks.
package appstore

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	_ "embed"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/xid"
	"github.com/spf13/viper"
)

// AppleRootCAPEM is Apple Root CA G3, the only certificate this package trusts. It is a variable for tests, which put
// their own root here.
//
//go:embed certs/AppleRootCA-G3.pem
var AppleRootCAPEM []byte

// Variables for the tests.
var (
	productionURL = "https://api.storekit.itunes.apple.com"
	sandboxURL    = "https://api.storekit-sandbox.itunes.apple.com"
)

var httpClient = &http.Client{Timeout: 10 * time.Second}

// GetTransaction returns the transaction with this id, from production or else from the sandbox: Environment tells
// which. The id may come from a client.
func GetTransaction(ctx context.Context, bundleID, transactionID string) (*TransactionInfo, error) {
	var info *TransactionInfo
	err := lookup(ctx, bundleID, "transactions", transactionID, "", func(body []byte) error {
		var answer struct {
			SignedTransactionInfo string `json:"signedTransactionInfo"`
		}
		if err := json.Unmarshal(body, &answer); err != nil {
			return err
		}
		var err error
		info, err = VerifyTransaction(answer.SignedTransactionInfo)
		return err
	})
	if err != nil {
		return nil, err
	}
	return info, nil
}

// GetAllSubscriptionStatuses returns the subscriptions of the customer who made this transaction, from production or
// else from the sandbox. With statuses (SubscriptionStatus_*) it returns only those.
func GetAllSubscriptionStatuses(ctx context.Context, bundleID, transactionID string, statuses ...int32) (*StatusResponse, error) {
	query := url.Values{}
	for _, s := range statuses {
		query.Add("status", strconv.Itoa(int(s)))
	}
	var answer *StatusResponse
	err := lookup(ctx, bundleID, "subscriptions", transactionID, query.Encode(), func(body []byte) error {
		answer = &StatusResponse{}
		return json.Unmarshal(body, answer)
	})
	if err != nil {
		return nil, err
	}
	return answer, nil
}

// apiError is an answer of Apple other than 200.
type apiError struct {
	status  int
	code    int64
	message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("App Store Server API: status %d, errorCode %d %s", e.status, e.code, e.message)
}

// transactionIDNotFound is Apple's TransactionIdNotFoundError. Production gives it for a sandbox transaction too.
const transactionIDNotFound = 4040010

// lookup asks production, and the sandbox only where production's answer can mean "this belongs to the sandbox". Any
// other failure is returned: the sandbox does not know a production transaction, so asking it during an outage would
// turn the outage into "no such transaction".
func lookup(ctx context.Context, bundleID, resource, transactionID, query string, read func(body []byte) error) error {
	if bundleID == "" {
		return errors.New("bundle id is required")
	}
	// PathEscape leaves dots alone, and "." and ".." are steps in a path.
	if transactionID == "" || transactionID == "." || transactionID == ".." {
		return fmt.Errorf("invalid transaction id %q", transactionID)
	}
	path := "/inApps/v1/" + resource + "/" + url.PathEscape(transactionID)
	if query != "" {
		path += "?" + query
	}

	err := get(ctx, productionURL+path, bundleID, read)
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		return err
	}
	switch {
	case apiErr.status == http.StatusNotFound && apiErr.code == transactionIDNotFound:
		return get(ctx, sandboxURL+path, bundleID, read)
	case apiErr.status == http.StatusUnauthorized:
		// Production is reported to refuse the token of an app that is not released yet. A wrong key gets the same
		// 401, so without an answer from the sandbox production's error is the one to show.
		if get(ctx, sandboxURL+path, bundleID, read) == nil {
			return nil
		}
	}
	return err
}

func get(ctx context.Context, url, bundleID string, read func(body []byte) error) error {
	token, err := GenerateJwtToken(bundleID)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var answer struct {
			ErrorCode    int64  `json:"errorCode"`
			ErrorMessage string `json:"errorMessage"`
		}
		// Not every error has a JSON body; the status is enough then.
		_ = json.Unmarshal(body, &answer)
		return &apiError{resp.StatusCode, answer.ErrorCode, answer.ErrorMessage}
	}
	if err := read(body); err != nil {
		return fmt.Errorf("App Store Server API: %w", err)
	}
	return nil
}

// GenerateJwtToken returns a bearer token for the App Store Server API, valid for one hour, for a call this package
// does not have.
func GenerateJwtToken(bundleID string) (string, error) {
	for _, name := range []string{"appstore.iap.key", "appstore.iap.keyId", "appstore.iap.issuer"} {
		if viper.GetString(name) == "" {
			return "", errors.New(name + " is required")
		}
	}
	key, err := parseKey(viper.GetString("appstore.iap.key"))
	if err != nil {
		return "", fmt.Errorf("appstore.iap.key: %w", err)
	}
	now := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"iss":   viper.GetString("appstore.iap.issuer"),
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(), // the longest Apple accepts
		"aud":   "appstoreconnect-v1",
		"nonce": xid.New().String(),
		"bid":   bundleID,
	})
	token.Header["kid"] = viper.GetString("appstore.iap.keyId")
	return token.SignedString(key)
}

func parseKey(text string) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return nil, errors.New("not PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	ecKey, ok := key.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an ECDSA key")
	}
	return ecKey, nil
}
