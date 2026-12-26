// Package nextpay is the SDK for the NextPay payment service: one-time orders, plans,
// subscriptions and wallets over its App-facing endpoints under /api/*, and its webhooks.
//
// It reads nextpay.access_key and nextpay.endpoint from viper on first use. A process that
// talks to NextPay as more than one app builds further clients with NewClient and WithClient.
//
// A call succeeds only on a 2xx answer with code 0; a non-zero code is an *APIError.
// Redirects are not followed and nothing is retried. A request ends after 30 seconds, or
// earlier with its context.
//
// Amounts are unsigned integers in cents. Timestamps are Unix seconds, except the period
// bounds of a grant, which are RFC3339 strings. A plan is referenced by its Code.
//
//	res, err := nextpay.CreateSubscription(ctx, &nextpay.SubscriptionRequest{
//	    UserID: "user123", Email: "u@example.com", Code: "pro-monthly",
//	})
package nextpay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/spf13/viper"
)

// Errors
var (
	ErrNotConfigured = errors.New("nextpay: not configured")
	ErrInvalidInput  = errors.New("nextpay: invalid input")
)

// APIError represents a non-zero code returned by the NextPay API.
type APIError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("nextpay: API error %d: %s", e.Code, e.Message)
}

// Config holds NextPay configuration.
type Config struct {
	AccessKey string `yaml:"access_key"`
	Endpoint  string `yaml:"endpoint"`
}

// A variable so that tests can shorten it.
var requestTimeout = 30 * time.Second

var (
	globalClient *Client
	initErr      error
	clientOnce   sync.Once
)

func defaultClient() (*Client, error) {
	clientOnce.Do(func() {
		cfg := Config{
			AccessKey: viper.GetString("nextpay.access_key"),
			Endpoint:  viper.GetString("nextpay.endpoint"),
		}
		if cfg.AccessKey == "" {
			initErr = fmt.Errorf("%w: nextpay.access_key is required", ErrNotConfigured)
			return
		}
		globalClient, initErr = NewClient(cfg)
	})
	return globalClient, initErr
}

// ResetForTest makes the next call read viper again.
func ResetForTest() {
	clientOnce = sync.Once{}
	globalClient, initErr = nil, nil
}

// Client is the NextPay API client.
type Client struct {
	config Config
	http   *http.Client
}

// envelope is the server's answer: {code, message, data}. Code is a pointer because a JSON
// body without it (a proxy's error, say) must not read as 0, success.
type envelope struct {
	Code    *int            `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// --- Data types (mirror the server DTOs) ---

// Plan is a subscription plan. It is identified by its stable Code.
type Plan struct {
	Code         string `json:"code"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	Amount       uint64 `json:"amount"`       // in cents
	Currency     string `json:"currency"`     // always "usd"
	IntervalType string `json:"intervalType"` // month | quarter | year | lifetime
	TrialDays    int    `json:"trialDays"`
	IsActive     bool   `json:"isActive"`
	CreatedAt    int64  `json:"createdAt"` // unix seconds
}

// User is the slim user view embedded in orders and subscriptions.
// The App side only ever sees its own UserID (the external id it supplied); the
// server's internal uuid is never exposed on these App-facing endpoints.
type User struct {
	UserID    string `json:"userId"` // app-side (external) user id
	Email     string `json:"email,omitempty"`
	Name      string `json:"name,omitempty"`
	CreatedAt int64  `json:"createdAt,omitempty"`
}

// Order is a user's order.
type Order struct {
	UUID                    string `json:"uuid"`
	Amount                  uint64 `json:"amount"`
	Currency                string `json:"currency"`
	Status                  string `json:"status"` // pending, processing, paid, failed, refunded, cancelled
	PaymentMethod           string `json:"paymentMethod"`
	IsSubscription          bool   `json:"isSubscription"`
	SinglePaymentEquivalent bool   `json:"singlePaymentEquivalent"`
	ProductName             string `json:"productName,omitempty"`
	ProductDescription      string `json:"productDescription,omitempty"`
	ObjectID                string `json:"objectId,omitempty"`
	Metadata                string `json:"metadata,omitempty"`
	SuccessURL              string `json:"successUrl"`
	CancelURL               string `json:"cancelUrl"`
	CreatedAt               int64  `json:"createdAt"`
	PaidAt                  int64  `json:"paidAt,omitempty"`
	User                    *User  `json:"user,omitempty"`
	Plan                    *Plan  `json:"plan,omitempty"`
}

// Subscription is a user's subscription.
type Subscription struct {
	UUID               string `json:"uuid"`
	Status             string `json:"status"` // active, trialing, past_due, paused, cancelled, expired
	AutoRenew          bool   `json:"autoRenew"`
	CurrentPeriodStart int64  `json:"currentPeriodStart"` // unix seconds
	CurrentPeriodEnd   int64  `json:"currentPeriodEnd"`   // unix seconds
	CancelAtPeriodEnd  bool   `json:"cancelAtPeriodEnd"`
	PauseAtPeriodEnd   bool   `json:"pauseAtPeriodEnd"`
	PaymentMethodLast4 string `json:"paymentMethodLast4,omitempty"`
	PaymentMethodBrand string `json:"paymentMethodBrand,omitempty"`
	PausedAt           int64  `json:"pausedAt,omitempty"`
	CancelledAt        int64  `json:"cancelledAt,omitempty"`
	CreatedAt          int64  `json:"createdAt"`
	Plan               *Plan  `json:"plan,omitempty"`
	User               *User  `json:"user,omitempty"`
}

// --- Request/result types ---

// OrderRequest creates a one-time payment order.
type OrderRequest struct {
	UserID             string `json:"userId"`
	Email              string `json:"email"`
	Name               string `json:"name,omitempty"`
	ProductName        string `json:"productName"`
	ProductDescription string `json:"productDescription,omitempty"`
	Amount             uint64 `json:"amount"` // in cents, > 0
	Currency           string `json:"currency,omitempty"`
	ObjectID           string `json:"objectId,omitempty"`
	SuccessURL         string `json:"successUrl,omitempty"`
	CancelURL          string `json:"cancelUrl,omitempty"`
	Metadata           string `json:"metadata,omitempty"`
	// Locale of the hosted pages; see SubscriptionRequest.Locale.
	Locale string `json:"locale,omitempty"`
	// ExpiresInSeconds: how long the order stays payable (300-86400). 0 = the app's default.
	ExpiresInSeconds int `json:"expiresInSeconds,omitempty"`
}

// OrderResult is the result of CreateOrder.
type OrderResult struct {
	OrderID     string `json:"orderId"`
	PaymentURL  string `json:"paymentUrl"`
	Amount      uint64 `json:"amount"`
	Currency    string `json:"currency"`
	ProductName string `json:"productName"`
}

// ConfirmPaymentRequest picks the rail for a pending one-time order created by
// CreateOrder. PaymentMethod is one of card | alipay | wechat_pay | crypto |
// more — "more" lets Stripe Checkout list every method enabled on the account.
type ConfirmPaymentRequest struct {
	PaymentMethod string `json:"paymentMethod"`
}

// ConfirmPaymentResult is the result of ConfirmPayment. CheckoutURL is the
// Stripe-hosted Checkout page (checkout.stripe.com) — send the payer straight
// there; no NextPay-hosted page is involved.
type ConfirmPaymentResult struct {
	CheckoutURL string `json:"checkoutUrl"`
	RedirectURL string `json:"redirectUrl,omitempty"`
}

// SubscriptionRequest creates a subscription checkout order.
type SubscriptionRequest struct {
	UserID              string `json:"userId"`
	Email               string `json:"email"`
	Name                string `json:"name,omitempty"`
	Code                string `json:"code"`             // plan code (required)
	Period              string `json:"period,omitempty"` // monthly | quarterly | yearly | lifetime
	Amount              uint64 `json:"amount,omitempty"` // optional custom price (first-order discount)
	DiscountDescription string `json:"discountDescription,omitempty"`
	ObjectID            string `json:"objectId,omitempty"`
	SuccessURL          string `json:"successUrl,omitempty"`
	CancelURL           string `json:"cancelUrl,omitempty"`
	// Locale of the hosted pages: en-GB, ar, he, fil, id, ms, th, tr, vi, zh-Hans, zh-Hant.
	// Empty keeps the default (zh-Hans); an unsupported value falls back to en-GB.
	Locale string `json:"locale,omitempty"`
	// ExpiresInSeconds: how long the order stays payable (300-86400). 0 = the app's default.
	ExpiresInSeconds int `json:"expiresInSeconds,omitempty"`
	// Metadata: opaque string (at most 2000 characters) echoed in every subscription.* event and
	// in the orders of the subscription.
	Metadata string `json:"metadata,omitempty"`
}

// SubscriptionResult is the result of CreateSubscription.
type SubscriptionResult struct {
	OrderID    string `json:"orderId"`
	PaymentURL string `json:"paymentUrl"`
	Amount     uint64 `json:"amount"`
	Plan       *Plan  `json:"plan"`
}

// GrantSubscriptionRequest directly grants a user an active subscription with
// no first payment (comps, partnerships, operational make-goods).
type GrantSubscriptionRequest struct {
	UserID         string `json:"userId,omitempty"` // app-side user id (required)
	Email          string `json:"email,omitempty"`  // used when the grant creates the user
	Name           string `json:"name,omitempty"`   // optional display name
	Code           string `json:"code"`             // plan code (required)
	ObjectID       string `json:"objectId,omitempty"`
	Reason         string `json:"reason,omitempty"` // audit note
	IdempotencyKey string `json:"idempotencyKey"`   // required; unique per app, dedupes retries
}

// GrantedSubscription is the subscription returned by a grant. Its period bounds
// are RFC3339 strings (unlike Subscription, whose bounds are unix seconds).
type GrantedSubscription struct {
	UUID               string `json:"uuid"`
	Plan               *Plan  `json:"plan"`
	Status             string `json:"status"` // "active"
	CurrentPeriodStart string `json:"currentPeriodStart"`
	CurrentPeriodEnd   string `json:"currentPeriodEnd"`
}

// GrantResult is the result of GrantSubscription.
type GrantResult struct {
	Subscription GrantedSubscription `json:"subscription"`
	OrderUUID    string              `json:"orderUuid"`
}

// CreatePlanRequest creates or upserts a plan. When Code is set the call is an
// idempotent upsert on (app, code); omit Code for a one-off plan with no key.
type CreatePlanRequest struct {
	Code         string `json:"code,omitempty"`
	Name         string `json:"name"` // required
	Description  string `json:"description,omitempty"`
	Amount       uint64 `json:"amount"`             // required, > 0, in cents
	Currency     string `json:"currency,omitempty"` // defaults to "usd" (only usd supported)
	IntervalType string `json:"intervalType"`       // required: month|quarter|year|lifetime
	TrialDays    int    `json:"trialDays,omitempty"`
}

// UpdatePlanRequest patches a plan. Nil pointers are left unchanged; empty
// strings for Name/Description are ignored by the server.
type UpdatePlanRequest struct {
	Name         string  `json:"name,omitempty"`
	Description  string  `json:"description,omitempty"`
	Amount       *uint64 `json:"amount,omitempty"`
	IntervalType *string `json:"intervalType,omitempty"`
	IsActive     *bool   `json:"isActive,omitempty"`
}

// RenewOptions are the optional per-call settings of a manual renewal.
type RenewOptions struct {
	// SuccessURL / CancelURL: where the payer returns after paying or abandoning
	// this renewal (http/https). Empty = the app's default.
	SuccessURL string `json:"successUrl,omitempty"`
	CancelURL  string `json:"cancelUrl,omitempty"`
}

// RenewResult is the result of RenewSubscription (a renewal order + payment URL).
type RenewResult struct {
	OrderID    string `json:"orderId"`
	PaymentURL string `json:"paymentUrl"`
}

// WalletDepositRequest credits a user's wallet. The user (identified by UserID,
// the app-side user id) is created on demand, so Email is required here.
type WalletDepositRequest struct {
	UserID         string `json:"userId"` // app-side user id (external), auto-created
	Email          string `json:"email"`
	Name           string `json:"name,omitempty"`
	Amount         uint64 `json:"amount"` // in cents, > 0
	IdempotencyKey string `json:"idempotencyKey"`
	Description    string `json:"description,omitempty"`
	RelatedOrderID string `json:"relatedOrderId,omitempty"` // order uuid, optional
}

// WalletDeductRequest debits a user's wallet. Fails if the balance is
// insufficient or the user does not exist.
type WalletDeductRequest struct {
	UserID         string `json:"userId"` // app-side user id (external); must already exist
	Amount         uint64 `json:"amount"` // in cents, > 0
	IdempotencyKey string `json:"idempotencyKey"`
	Description    string `json:"description,omitempty"`
	RelatedOrderID string `json:"relatedOrderId,omitempty"` // order uuid, optional
}

// WalletOperation is the result of a deposit or deduct.
type WalletOperation struct {
	TransactionID string `json:"transactionId"`
	Amount        uint64 `json:"amount"`
	Balance       uint64 `json:"balance"` // balance after the operation
}

// WalletBalance is a user's current wallet balance.
type WalletBalance struct {
	UserID   string `json:"userId"` // app-side user id (external)
	Balance  uint64 `json:"balance"`
	Currency string `json:"currency"`
}

// WalletTransaction is one wallet ledger entry. Amount is signed: negative for
// deductions, positive for deposits.
type WalletTransaction struct {
	UUID           string `json:"uuid"`
	Type           string `json:"type"`
	Amount         int64  `json:"amount"`
	BalanceAfter   uint64 `json:"balanceAfter"`
	IdempotencyKey string `json:"idempotencyKey"`
	RelatedOrderID string `json:"relatedOrderId,omitempty"`
	Description    string `json:"description,omitempty"`
	CreatedAt      int64  `json:"createdAt"`
}

// --- Public API ---

// CreateOrder creates a one-time payment order.
func CreateOrder(ctx context.Context, req *OrderRequest) (*OrderResult, error) {
	return do(ctx, func(ctx context.Context, c *Client) (*OrderResult, error) { return c.createOrder(ctx, req) })
}

// ConfirmPayment locks the payment method of a pending order and returns the
// Stripe Checkout URL. The server rejects expired orders and orders that are no
// longer pending; both surface as *APIError.
func ConfirmPayment(ctx context.Context, orderUUID string, req *ConfirmPaymentRequest) (*ConfirmPaymentResult, error) {
	return do(ctx, func(ctx context.Context, c *Client) (*ConfirmPaymentResult, error) {
		return c.confirmPayment(ctx, orderUUID, req)
	})
}

// CreateSubscription creates a subscription checkout order.
func CreateSubscription(ctx context.Context, req *SubscriptionRequest) (*SubscriptionResult, error) {
	return do(ctx, func(ctx context.Context, c *Client) (*SubscriptionResult, error) {
		return c.createSubscription(ctx, req)
	})
}

// GrantSubscription directly grants a user an active subscription with no first
// payment. The subscription is active immediately (no payment page, no Stripe
// session, no wallet deduction); the first period is comped.
//
// Renewal semantics — read this before relying on "it keeps charging":
// a granted subscription carries NO saved card (grant never runs a Stripe
// authorization), so at period end the hourly renewal only has the wallet rail:
//   - paid plan, wallet funded (>= plan amount): auto-renews from wallet;
//   - paid plan, wallet short and no card: expires at period end (no grace);
//   - free plan (amount 0): renews forever.
//
// So to make a granted paid subscription keep auto-charging, keep the user's
// wallet topped up (see WalletDeposit) — renewal is wallet-first. Off-session
// card auto-renewal is NOT possible after a grant: that requires a card mandate
// the user established through normal checkout.
//
// Idempotent on req.IdempotencyKey: a retry with the same key and parameters
// returns the same subscription. No webhook is emitted — the caller already has
// the result from this HTTP response. Errors surface as *APIError (use
// errors.As, then switch on Code):
//   - 400404: the idempotency key was reused with different parameters
//   - 400403: the user already has an active subscription to this plan
//   - 400301: the plan does not exist
func GrantSubscription(ctx context.Context, req *GrantSubscriptionRequest) (*GrantResult, error) {
	return do(ctx, func(ctx context.Context, c *Client) (*GrantResult, error) { return c.grantSubscription(ctx, req) })
}

// GetOrder returns a single order by its uuid.
func GetOrder(ctx context.Context, orderUUID string) (*Order, error) {
	return do(ctx, func(ctx context.Context, c *Client) (*Order, error) { return c.getOrder(ctx, orderUUID) })
}

// ListPlans returns the app's plans. When includeInactive is false only active
// plans are returned.
func ListPlans(ctx context.Context, includeInactive bool) ([]Plan, error) {
	return do(ctx, func(ctx context.Context, c *Client) ([]Plan, error) { return c.listPlans(ctx, includeInactive) })
}

// GetPlan returns a single plan by its code.
func GetPlan(ctx context.Context, code string) (*Plan, error) {
	return do(ctx, func(ctx context.Context, c *Client) (*Plan, error) { return c.getPlan(ctx, code) })
}

// CreatePlan creates or upserts a plan. When req.Code is set, an existing plan
// with that code is updated (idempotent upsert); otherwise a new plan is created.
func CreatePlan(ctx context.Context, req *CreatePlanRequest) (*Plan, error) {
	return do(ctx, func(ctx context.Context, c *Client) (*Plan, error) { return c.createPlan(ctx, req) })
}

// UpdatePlan patches a plan identified by its code.
func UpdatePlan(ctx context.Context, code string, req *UpdatePlanRequest) error {
	_, err := do(ctx, func(ctx context.Context, c *Client) (struct{}, error) {
		return struct{}{}, c.updatePlan(ctx, code, req)
	})
	return err
}

// GetSubscription returns a single subscription by its uuid.
func GetSubscription(ctx context.Context, subscriptionUUID string) (*Subscription, error) {
	return do(ctx, func(ctx context.Context, c *Client) (*Subscription, error) {
		return c.getSubscription(ctx, subscriptionUUID)
	})
}

// SetAutoRenew enables or disables automatic renewal for a subscription.
// Passing false turns off auto-renew (cancel at period end); access is kept
// until the current period ends.
func SetAutoRenew(ctx context.Context, subscriptionUUID string, enabled bool) error {
	_, err := do(ctx, func(ctx context.Context, c *Client) (struct{}, error) {
		return struct{}{}, c.setAutoRenew(ctx, subscriptionUUID, enabled)
	})
	return err
}

// CancelSubscription immediately and permanently terminates a subscription.
//
// This is the hard "cancel now" path — typically an admin/support action
// (refund, fraud, account deletion). For an everyday customer flow prefer
// SetAutoRenew(id, false): stop auto-renew, keep access until the period end.
func CancelSubscription(ctx context.Context, subscriptionUUID string) error {
	_, err := do(ctx, func(ctx context.Context, c *Client) (struct{}, error) {
		return struct{}{}, c.cancelSubscription(ctx, subscriptionUUID)
	})
	return err
}

// RenewSubscription creates a manual renewal order and returns its payment URL.
// A repeated call for the same unpaid period returns the same order and applies
// the URLs given in that call. opts may be nil: the payer then returns to the
// app's default URLs.
func RenewSubscription(ctx context.Context, subscriptionUUID string, opts *RenewOptions) (*RenewResult, error) {
	return do(ctx, func(ctx context.Context, c *Client) (*RenewResult, error) {
		return c.renewSubscription(ctx, subscriptionUUID, opts)
	})
}

// WalletDeposit credits a user's wallet (creating the user on demand).
func WalletDeposit(ctx context.Context, req *WalletDepositRequest) (*WalletOperation, error) {
	return do(ctx, func(ctx context.Context, c *Client) (*WalletOperation, error) { return c.walletDeposit(ctx, req) })
}

// WalletDeduct debits a user's wallet.
func WalletDeduct(ctx context.Context, req *WalletDeductRequest) (*WalletOperation, error) {
	return do(ctx, func(ctx context.Context, c *Client) (*WalletOperation, error) { return c.walletDeduct(ctx, req) })
}

// GetWalletBalance returns a user's wallet balance. userID is the app-side user id.
func GetWalletBalance(ctx context.Context, userID string) (*WalletBalance, error) {
	return do(ctx, func(ctx context.Context, c *Client) (*WalletBalance, error) { return c.walletBalance(ctx, userID) })
}

// GetWalletTransactions returns the first page of a user's wallet ledger. userID
// is the app-side user id.
func GetWalletTransactions(ctx context.Context, userID string) ([]WalletTransaction, error) {
	return do(ctx, func(ctx context.Context, c *Client) ([]WalletTransaction, error) {
		return c.walletTransactions(ctx, userID)
	})
}

// --- Transport ---

// do resolves the client and runs fn, so every public method shares one
// initialization + error path.
func do[T any](ctx context.Context, fn func(context.Context, *Client) (T, error)) (T, error) {
	var zero T
	// A client carried by the context (WithClient) wins over the process-wide one.
	if client, ok := ctx.Value(clientCtxKey{}).(*Client); ok && client != nil {
		return fn(ctx, client)
	}
	client, err := defaultClient()
	if err != nil {
		return zero, err
	}
	return fn(ctx, client)
}

// doRequest performs an authenticated request and returns the data of a successful answer.
// The response body never goes into an error: a proxy's error page may echo the access key.
func (c *Client) doRequest(ctx context.Context, method, path string, body any) (json.RawMessage, error) {
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("nextpay: marshal request: %w", err)
		}
		reqBody = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.config.Endpoint+path, reqBody)
	if err != nil {
		return nil, fmt.Errorf("nextpay: create request: %w", err)
	}

	// The server reads the access key from this header; it parses Authorization: Bearer as a JWT.
	req.Header.Set("X-Access-Key", c.config.AccessKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("nextpay: request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("nextpay: read response: %w", err)
	}

	var env envelope
	decodeErr := json.Unmarshal(respBody, &env)
	if env.Code != nil && *env.Code != 0 {
		return nil, &APIError{Code: *env.Code, Message: env.Message}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("nextpay: HTTP %d", resp.StatusCode)
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("nextpay: decode response: %w", decodeErr)
	}
	if env.Code == nil {
		return nil, fmt.Errorf("nextpay: HTTP %d: response has no code", resp.StatusCode)
	}
	return env.Data, nil
}

// decodeData unmarshals a single-object data payload into T.
func decodeData[T any](raw json.RawMessage) (*T, error) {
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("failed to decode result: %w", err)
	}
	return &out, nil
}

// decodeItems unmarshals a list data payload ({items:[...]}) into []T.
func decodeItems[T any](raw json.RawMessage) ([]T, error) {
	var wrap struct {
		Items []T `json:"items"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil, fmt.Errorf("failed to decode list: %w", err)
	}
	return wrap.Items, nil
}

// --- Client methods: checkout ---

func (c *Client) createOrder(ctx context.Context, req *OrderRequest) (*OrderResult, error) {
	data, err := c.doRequest(ctx, "POST", "/api/checkout/order", req)
	if err != nil {
		return nil, err
	}
	return decodeData[OrderResult](data)
}

func (c *Client) createSubscription(ctx context.Context, req *SubscriptionRequest) (*SubscriptionResult, error) {
	data, err := c.doRequest(ctx, "POST", "/api/checkout/subscription", req)
	if err != nil {
		return nil, err
	}
	return decodeData[SubscriptionResult](data)
}

func (c *Client) confirmPayment(ctx context.Context, orderUUID string, req *ConfirmPaymentRequest) (*ConfirmPaymentResult, error) {
	data, err := c.doRequest(ctx, "POST", "/api/checkout/"+url.PathEscape(orderUUID)+"/confirm", req)
	if err != nil {
		return nil, err
	}
	return decodeData[ConfirmPaymentResult](data)
}

func (c *Client) grantSubscription(ctx context.Context, req *GrantSubscriptionRequest) (*GrantResult, error) {
	data, err := c.doRequest(ctx, "POST", "/api/checkout/subscription/grant", req)
	if err != nil {
		return nil, err
	}
	return decodeData[GrantResult](data)
}

// --- Client methods: orders ---

func (c *Client) getOrder(ctx context.Context, orderUUID string) (*Order, error) {
	data, err := c.doRequest(ctx, "GET", "/api/orders/"+url.PathEscape(orderUUID), nil)
	if err != nil {
		return nil, err
	}
	return decodeData[Order](data)
}

// --- Client methods: plans ---

func (c *Client) listPlans(ctx context.Context, includeInactive bool) ([]Plan, error) {
	path := "/api/plans"
	if includeInactive {
		path += "?activeOnly=false"
	}
	data, err := c.doRequest(ctx, "GET", path, nil)
	if err != nil {
		return nil, err
	}
	return decodeItems[Plan](data)
}

func (c *Client) getPlan(ctx context.Context, code string) (*Plan, error) {
	data, err := c.doRequest(ctx, "GET", "/api/plans/"+url.PathEscape(code), nil)
	if err != nil {
		return nil, err
	}
	return decodeData[Plan](data)
}

func (c *Client) createPlan(ctx context.Context, req *CreatePlanRequest) (*Plan, error) {
	data, err := c.doRequest(ctx, "POST", "/api/plans", req)
	if err != nil {
		return nil, err
	}
	return decodeData[Plan](data)
}

func (c *Client) updatePlan(ctx context.Context, code string, req *UpdatePlanRequest) error {
	_, err := c.doRequest(ctx, "PUT", "/api/plans/"+url.PathEscape(code), req)
	return err
}

// --- Client methods: subscriptions ---

func (c *Client) getSubscription(ctx context.Context, subscriptionUUID string) (*Subscription, error) {
	data, err := c.doRequest(ctx, "GET", "/api/subscriptions/"+url.PathEscape(subscriptionUUID), nil)
	if err != nil {
		return nil, err
	}
	return decodeData[Subscription](data)
}

func (c *Client) setAutoRenew(ctx context.Context, subscriptionUUID string, enabled bool) error {
	_, err := c.doRequest(ctx, "POST", "/api/subscriptions/"+url.PathEscape(subscriptionUUID)+"/auto-renew",
		map[string]any{"enabled": enabled})
	return err
}

func (c *Client) cancelSubscription(ctx context.Context, subscriptionUUID string) error {
	// cancelAtPeriodEnd=false -> terminate immediately. The "cancel at period
	// end" intent is owned solely by SetAutoRenew(id, false).
	_, err := c.doRequest(ctx, "POST", "/api/subscriptions/"+url.PathEscape(subscriptionUUID)+"/cancel",
		map[string]any{"cancelAtPeriodEnd": false})
	return err
}

func (c *Client) renewSubscription(ctx context.Context, subscriptionUUID string, opts *RenewOptions) (*RenewResult, error) {
	var body any // no body at all when there are no options
	if opts != nil && (opts.SuccessURL != "" || opts.CancelURL != "") {
		body = opts
	}
	data, err := c.doRequest(ctx, "POST", "/api/subscriptions/"+url.PathEscape(subscriptionUUID)+"/renew", body)
	if err != nil {
		return nil, err
	}
	return decodeData[RenewResult](data)
}

// --- Client methods: wallets ---

// walletPath builds the user-scoped wallet path. The user (external id) lives in
// the URL; the server takes it from there and ignores any userId in the body.
func walletPath(userID, action string) string {
	return "/api/users/" + url.PathEscape(userID) + "/wallet/" + action
}

func (c *Client) walletDeposit(ctx context.Context, req *WalletDepositRequest) (*WalletOperation, error) {
	data, err := c.doRequest(ctx, "POST", walletPath(req.UserID, "deposit"), req)
	if err != nil {
		return nil, err
	}
	return decodeData[WalletOperation](data)
}

func (c *Client) walletDeduct(ctx context.Context, req *WalletDeductRequest) (*WalletOperation, error) {
	data, err := c.doRequest(ctx, "POST", walletPath(req.UserID, "deduct"), req)
	if err != nil {
		return nil, err
	}
	return decodeData[WalletOperation](data)
}

func (c *Client) walletBalance(ctx context.Context, userID string) (*WalletBalance, error) {
	data, err := c.doRequest(ctx, "GET", walletPath(userID, "balance"), nil)
	if err != nil {
		return nil, err
	}
	return decodeData[WalletBalance](data)
}

func (c *Client) walletTransactions(ctx context.Context, userID string) ([]WalletTransaction, error) {
	data, err := c.doRequest(ctx, "GET", walletPath(userID, "transactions")+"?pageSize=100", nil)
	if err != nil {
		return nil, err
	}
	return decodeItems[WalletTransaction](data)
}
