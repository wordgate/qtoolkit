package nextpay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
)

// testResponse is the success/error envelope helper for mock responses.
type testResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message,omitempty"`
	Data    any    `json:"data,omitempty"`
}

// items wraps a list payload the way the server's List/ItemsAll envelopes do.
func items(list ...any) map[string]any {
	return map[string]any{"items": list}
}

// mock spins up a test server that runs assert on the request and writes resp,
// points the viper configuration at it, and returns a cleanup func.
func mock(t *testing.T, assert func(*testing.T, *http.Request), resp testResponse) func() {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Access-Key") != "test-key" {
			t.Errorf("X-Access-Key = %q, want test-key", r.Header.Get("X-Access-Key"))
		}
		if r.Header.Get("Authorization") != "" {
			t.Errorf("Authorization must be empty; access-key auth uses X-Access-Key")
		}
		if assert != nil {
			assert(t, r)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	useFake(t, "test-key", server.URL)
	return server.Close
}

// useFake configures the process-wide client the way a service's test does.
func useFake(t *testing.T, accessKey, endpoint string) {
	t.Helper()
	viper.Set("nextpay.access_key", accessKey)
	viper.Set("nextpay.endpoint", endpoint)
	ResetForTest()
	t.Cleanup(func() { viper.Reset(); ResetForTest() })
}

func decodeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var raw map[string]any
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		t.Fatalf("failed to decode request body: %v", err)
	}
	return raw
}

// --- Checkout ---

func TestCreateOrder_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/checkout/order" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		body := decodeBody(t, r)
		if body["userId"] != "user123" || body["email"] != "u@example.com" {
			t.Errorf("unexpected body: %v", body)
		}
		if body["amount"].(float64) != 999 {
			t.Errorf("amount = %v, want 999", body["amount"])
		}
	}, testResponse{Data: map[string]any{
		"orderId": "ord_1", "paymentUrl": "https://pay/ord_1", "amount": 999, "currency": "usd", "productName": "Premium",
	}})()

	res, err := CreateOrder(t.Context(), &OrderRequest{UserID: "user123", Email: "u@example.com", ProductName: "Premium", Amount: 999})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.OrderID != "ord_1" || res.PaymentURL == "" {
		t.Errorf("unexpected result: %+v", res)
	}
}

func TestConfirmPayment_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/checkout/ord_1/confirm" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		body := decodeBody(t, r)
		if body["paymentMethod"] != "more" {
			t.Errorf("paymentMethod = %v, want more", body["paymentMethod"])
		}
	}, testResponse{Data: map[string]any{
		"checkoutUrl": "https://checkout.stripe.com/c/pay/cs_test_1",
	}})()

	res, err := ConfirmPayment(context.Background(), "ord_1", &ConfirmPaymentRequest{PaymentMethod: "more"})
	if err != nil {
		t.Fatalf("ConfirmPayment: %v", err)
	}
	if res.CheckoutURL != "https://checkout.stripe.com/c/pay/cs_test_1" {
		t.Errorf("CheckoutURL = %q", res.CheckoutURL)
	}
}

func TestConfirmPayment_APIError(t *testing.T) {
	defer mock(t, nil, testResponse{Code: 400002, Message: "order is not pending"})()

	_, err := ConfirmPayment(context.Background(), "ord_1", &ConfirmPaymentRequest{PaymentMethod: "more"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 400002 {
		t.Fatalf("want *APIError 400002, got %v", err)
	}
}

func TestCreateSubscription_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/checkout/subscription" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		body := decodeBody(t, r)
		if body["code"] != "pro-monthly" {
			t.Errorf("code = %v, want pro-monthly", body["code"])
		}
		if _, bad := body["planId"]; bad {
			t.Error("found planId; subscription create must send code")
		}
	}, testResponse{Data: map[string]any{
		"orderId": "ord_2", "paymentUrl": "https://pay/ord_2", "amount": 4900,
		"plan": map[string]any{"code": "pro-monthly", "name": "Pro"},
	}})()

	res, err := CreateSubscription(t.Context(), &SubscriptionRequest{UserID: "user123", Email: "u@example.com", Code: "pro-monthly"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.OrderID != "ord_2" || res.Plan == nil || res.Plan.Code != "pro-monthly" {
		t.Errorf("unexpected result: %+v", res)
	}
}

func TestGrantSubscription_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/checkout/subscription/grant" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		body := decodeBody(t, r)
		if body["userId"] != "u_123" || body["code"] != "pro-monthly" || body["idempotencyKey"] != "grant-key" {
			t.Errorf("unexpected body: %v", body)
		}
		if _, bad := body["user_id"]; bad {
			t.Error("found snake_case user_id; grant must use camelCase")
		}
		if _, bad := body["planId"]; bad {
			t.Error("found planId; grant must send code")
		}
	}, testResponse{Data: map[string]any{
		"subscription": map[string]any{
			"uuid":               "sub_uuid_1",
			"plan":               map[string]any{"code": "pro-monthly", "name": "Pro"},
			"status":             "active",
			"currentPeriodStart": "2026-07-01T00:00:00Z",
			"currentPeriodEnd":   "2026-08-01T00:00:00Z",
		},
		"orderUuid": "order_uuid_1",
	}})()

	res, err := GrantSubscription(t.Context(), &GrantSubscriptionRequest{UserID: "u_123", Code: "pro-monthly", IdempotencyKey: "grant-key"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Subscription.UUID != "sub_uuid_1" || res.Subscription.Status != "active" {
		t.Errorf("unexpected subscription: %+v", res.Subscription)
	}
	if res.Subscription.Plan == nil || res.Subscription.Plan.Code != "pro-monthly" {
		t.Errorf("expected nested plan with code, got %+v", res.Subscription.Plan)
	}
	if res.Subscription.CurrentPeriodEnd != "2026-08-01T00:00:00Z" || res.OrderUUID != "order_uuid_1" {
		t.Errorf("unexpected result: %+v", res)
	}
}

func TestGrantSubscription_APIErrors(t *testing.T) {
	cases := []struct {
		name string
		code int
	}{
		{"already active", 400403},
		{"idempotency conflict", 400404},
		{"plan not found", 400301},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer mock(t, nil, testResponse{Code: tc.code, Message: tc.name})()

			_, err := GrantSubscription(t.Context(), &GrantSubscriptionRequest{UserID: "u_123", Code: "pro-monthly", IdempotencyKey: "k"})
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("expected *APIError, got %T (%v)", err, err)
			}
			if apiErr.Code != tc.code {
				t.Errorf("code = %d, want %d", apiErr.Code, tc.code)
			}
		})
	}
}

// --- Orders ---

func TestGetOrder_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/orders/ord_1" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
	}, testResponse{Data: map[string]any{
		"uuid": "ord_1", "status": "paid", "amount": 999,
		"user": map[string]any{"userId": "user123", "email": "u@example.com"},
	}})()

	order, err := GetOrder(t.Context(), "ord_1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if order.UUID != "ord_1" {
		t.Errorf("uuid = %s", order.UUID)
	}
	// App-facing responses expose only the external UserID, never the server uuid.
	if order.User == nil || order.User.UserID != "user123" {
		t.Errorf("unexpected user view: %+v", order.User)
	}
}

// --- Plans ---

func TestListPlans_ActiveOnly(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/plans" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		if r.URL.RawQuery != "" {
			t.Errorf("active-only list must send no query, got %q", r.URL.RawQuery)
		}
	}, testResponse{Data: items(
		map[string]any{"code": "pro-monthly", "name": "Pro", "amount": 999, "intervalType": "month", "isActive": true},
	)})()

	plans, err := ListPlans(t.Context(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(plans) != 1 || plans[0].Code != "pro-monthly" || !plans[0].IsActive {
		t.Errorf("unexpected plans: %+v", plans)
	}
}

func TestListPlans_IncludeInactive(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.URL.Query().Get("activeOnly") != "false" {
			t.Errorf("activeOnly = %q, want false", r.URL.Query().Get("activeOnly"))
		}
	}, testResponse{Data: items()})()

	if _, err := ListPlans(t.Context(), true); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestGetPlan_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/plans/pro-monthly" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
	}, testResponse{Data: map[string]any{"code": "pro-monthly", "name": "Pro", "amount": 999, "intervalType": "month"}})()

	plan, err := GetPlan(t.Context(), "pro-monthly")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if plan.Code != "pro-monthly" || plan.Amount != 999 {
		t.Errorf("unexpected plan: %+v", plan)
	}
}

func TestCreatePlan_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/plans" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		body := decodeBody(t, r)
		if body["code"] != "pro-monthly" || body["intervalType"] != "month" {
			t.Errorf("unexpected body: %v", body)
		}
		if body["amount"].(float64) != 999 {
			t.Errorf("amount = %v", body["amount"])
		}
	}, testResponse{Data: map[string]any{"code": "pro-monthly", "name": "Pro", "amount": 999, "intervalType": "month", "isActive": true}})()

	plan, err := CreatePlan(t.Context(), &CreatePlanRequest{Code: "pro-monthly", Name: "Pro", Amount: 999, IntervalType: "month"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if plan.Code != "pro-monthly" {
		t.Errorf("unexpected plan: %+v", plan)
	}
}

func TestUpdatePlan_Success(t *testing.T) {
	newAmount := uint64(1299)
	inactive := false
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "PUT" || r.URL.Path != "/api/plans/pro-monthly" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		body := decodeBody(t, r)
		if body["amount"].(float64) != 1299 {
			t.Errorf("amount = %v, want 1299", body["amount"])
		}
		if body["isActive"] != false {
			t.Errorf("isActive = %v, want false", body["isActive"])
		}
		// nil pointers must be omitted
		if _, sent := body["name"]; sent {
			t.Error("nil Name should be omitted from update body")
		}
	}, testResponse{Data: map[string]any{}})()

	if err := UpdatePlan(t.Context(), "pro-monthly", &UpdatePlanRequest{Amount: &newAmount, IsActive: &inactive}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestGetPlan_NotFound(t *testing.T) {
	defer mock(t, nil, testResponse{Code: 404, Message: "plan not found"})()

	_, err := GetPlan(t.Context(), "nope")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 404 {
		t.Fatalf("expected *APIError 404, got %v", err)
	}
}

// --- Subscriptions ---

func TestGetSubscription_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/subscriptions/sub_1" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
	}, testResponse{Data: map[string]any{"uuid": "sub_1", "status": "active"}})()

	sub, err := GetSubscription(t.Context(), "sub_1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sub.UUID != "sub_1" {
		t.Errorf("uuid = %s", sub.UUID)
	}
}

func TestSetAutoRenew_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/subscriptions/sub_1/auto-renew" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		body := decodeBody(t, r)
		if body["enabled"] != false {
			t.Errorf("enabled = %v, want false", body["enabled"])
		}
	}, testResponse{Data: map[string]any{}})()

	if err := SetAutoRenew(t.Context(), "sub_1", false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSetAutoRenew_APIError(t *testing.T) {
	defer mock(t, nil, testResponse{Code: 404, Message: "subscription not found"})()

	err := SetAutoRenew(t.Context(), "sub_404", false)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 404 {
		t.Fatalf("expected *APIError 404, got %v", err)
	}
}

func TestCancelSubscription_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/subscriptions/sub_1/cancel" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		body := decodeBody(t, r)
		// Immediate-only; "cancel at period end" is SetAutoRenew(t.Context(), id,false)'s job.
		if body["cancelAtPeriodEnd"] != false {
			t.Errorf("cancelAtPeriodEnd = %v, want false", body["cancelAtPeriodEnd"])
		}
	}, testResponse{Data: map[string]any{}})()

	if err := CancelSubscription(t.Context(), "sub_1"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRenewSubscription_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/subscriptions/sub_1/renew" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
	}, testResponse{Data: map[string]any{"orderId": "ord_r", "paymentUrl": "https://pay/ord_r"}})()

	res, err := RenewSubscription(t.Context(), "sub_1", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.OrderID != "ord_r" || res.PaymentURL == "" {
		t.Errorf("unexpected result: %+v", res)
	}
}

func TestRenewSubscription_SendsReturnURLs(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("body: %v", err)
		}
		if body["successUrl"] != "https://app.example/th/account" || body["cancelUrl"] != "" {
			t.Errorf("unexpected body: %v", body)
		}
	}, testResponse{Data: map[string]any{"orderId": "ord_r", "paymentUrl": "https://pay/ord_r"}})()

	res, err := RenewSubscription(t.Context(), "sub_1", &RenewOptions{SuccessURL: "https://app.example/th/account"})
	if err != nil || res.OrderID != "ord_r" {
		t.Fatalf("unexpected: %+v %v", res, err)
	}
}

// --- Wallets ---

func TestWalletDeposit_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/users/user123/wallet/deposit" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		body := decodeBody(t, r)
		if body["idempotencyKey"] != "dep_1" {
			t.Errorf("unexpected body: %v", body)
		}
	}, testResponse{Data: map[string]any{"transactionId": "tx_1", "amount": 1000, "balance": 1500}})()

	res, err := WalletDeposit(t.Context(), &WalletDepositRequest{
		UserID: "user123", Email: "u@example.com", Amount: 1000, IdempotencyKey: "dep_1",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.TransactionID != "tx_1" || res.Balance != 1500 {
		t.Errorf("unexpected result: %+v", res)
	}
}

func TestWalletDeduct_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/users/user123/wallet/deduct" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		body := decodeBody(t, r)
		if body["amount"].(float64) != 500 {
			t.Errorf("unexpected body: %v", body)
		}
	}, testResponse{Data: map[string]any{"transactionId": "tx_2", "amount": 500, "balance": 1000}})()

	res, err := WalletDeduct(t.Context(), &WalletDeductRequest{UserID: "user123", Amount: 500, IdempotencyKey: "ded_1"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Balance != 1000 {
		t.Errorf("unexpected result: %+v", res)
	}
}

func TestWalletDeduct_InsufficientBalance(t *testing.T) {
	defer mock(t, nil, testResponse{Code: 400901, Message: "insufficient balance"})()

	_, err := WalletDeduct(t.Context(), &WalletDeductRequest{UserID: "user123", Amount: 999999, IdempotencyKey: "ded_x"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 400901 {
		t.Fatalf("expected *APIError 400901, got %v", err)
	}
}

func TestGetWalletBalance_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/users/user123/wallet/balance" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
	}, testResponse{Data: map[string]any{"userId": "user123", "balance": 1500, "currency": "usd"}})()

	bal, err := GetWalletBalance(t.Context(), "user123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if bal.UserID != "user123" || bal.Balance != 1500 {
		t.Errorf("unexpected balance: %+v", bal)
	}
}

func TestGetWalletTransactions_Success(t *testing.T) {
	defer mock(t, func(t *testing.T, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/users/user123/wallet/transactions" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
	}, testResponse{Data: items(
		map[string]any{"uuid": "tx_1", "type": "deposit", "amount": 1000, "balanceAfter": 1500},
		map[string]any{"uuid": "tx_2", "type": "deduct", "amount": -500, "balanceAfter": 1000},
	)})()

	txs, err := GetWalletTransactions(t.Context(), "user123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(txs) != 2 || txs[1].Amount != -500 {
		t.Errorf("unexpected transactions: %+v", txs)
	}
}

// --- Transport ---

func answering(t *testing.T, status int, body func(*http.Request) string) context.Context {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body(r))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(Config{AccessKey: "secret-access-key", Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return WithClient(context.Background(), client)
}

func TestOnlyA2xxWithCodeZeroIsSuccess(t *testing.T) {
	calls := map[string]func(context.Context) error{
		"CancelSubscription": func(ctx context.Context) error { return CancelSubscription(ctx, "sub_1") },
		"WalletDeduct": func(ctx context.Context) error {
			_, err := WalletDeduct(ctx, &WalletDeductRequest{UserID: "u1", Amount: 1, IdempotencyKey: "k"})
			return err
		},
	}
	answers := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"502 JSON without code", 502, `{"error":"bad gateway","data":{}}`, "502"},
		{"502 with code 0", 502, `{"code":0,"data":{}}`, "502"},
		{"502 HTML", 502, `<html>Bad Gateway</html>`, "502"},
		{"200 without code", 200, `{"data":{}}`, "code"},
		{"200 with code", 200, `{"code":400901,"message":"insufficient balance"}`, "400901"},
	}
	for _, a := range answers {
		for name, call := range calls {
			t.Run(a.name+"/"+name, func(t *testing.T) {
				err := call(answering(t, a.status, func(*http.Request) string { return a.body }))
				if err == nil || !strings.Contains(err.Error(), a.want) {
					t.Errorf("err = %v, want one naming %q", err, a.want)
				}
			})
		}
	}
}

// A proxy's error page may echo the request headers.
func TestErrorHidesAccessKey(t *testing.T) {
	ctx := answering(t, 502, func(r *http.Request) string { return "<pre>" + r.Header.Get("X-Access-Key") + "</pre>" })
	err := CancelSubscription(ctx, "sub_1")
	if err == nil || strings.Contains(err.Error(), "secret-access-key") {
		t.Errorf("err = %v, want one without the access key", err)
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var leaked []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = append(leaked, r.Header.Get("X-Access-Key"))
		_, _ = io.WriteString(w, `{"code":0,"data":{}}`)
	}))
	t.Cleanup(other.Close)
	front := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	t.Cleanup(front.Close)
	client, err := NewClient(Config{AccessKey: "secret-access-key", Endpoint: front.URL})
	if err != nil {
		t.Fatal(err)
	}

	err = CancelSubscription(WithClient(context.Background(), client), "sub_1")
	if err == nil || !strings.Contains(err.Error(), "307") {
		t.Errorf("err = %v, want one naming 307", err)
	}
	if len(leaked) != 0 {
		t.Errorf("redirect target got the access key %q", leaked)
	}
}

func TestEmptyWebhookSecret(t *testing.T) {
	body := []byte(`{"id":"evt_1","type":"order.paid","data":{}}`)
	evt, err := ParseWebhook(body, signBody(1, body, ""), "")
	if !errors.Is(err, ErrNotConfigured) {
		t.Errorf("evt = %v, err = %v, want ErrNotConfigured", evt, err)
	}
}

// silentServer never answers.
func silentServer(t *testing.T) string {
	t.Helper()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(func() { close(release); server.Close() })
	return server.URL
}

func TestContextShortensTheLimit(t *testing.T) {
	useFake(t, "test-key", silentServer(t))
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := CancelSubscription(ctx, "sub_1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the context's deadline", err)
	}
}

func TestRequestLimitWithoutADeadline(t *testing.T) {
	if requestTimeout != 30*time.Second {
		t.Errorf("limit = %v, want 30s", requestTimeout)
	}
	defer func(d time.Duration) { requestTimeout = d }(requestTimeout)
	requestTimeout = 50 * time.Millisecond
	useFake(t, "test-key", silentServer(t))
	if err := CancelSubscription(context.Background(), "sub_1"); err == nil {
		t.Error("a silent server must end the call")
	}
}

func TestViperIsReadAfterReset(t *testing.T) {
	for _, key := range []string{"first-app", "second-app"} {
		var got string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.Header.Get("X-Access-Key")
			_, _ = io.WriteString(w, `{"code":0}`)
		}))
		defer server.Close()
		useFake(t, key, server.URL)
		if err := CancelSubscription(t.Context(), "sub_1"); err != nil || got != key {
			t.Errorf("err = %v, the fake got key %q, want %q", err, got, key)
		}
	}
}

func TestNotConfigured(t *testing.T) {
	useFake(t, "", "")
	err := CancelSubscription(t.Context(), "sub_1")
	if !errors.Is(err, ErrNotConfigured) || !strings.Contains(err.Error(), "nextpay.access_key is required") {
		t.Errorf("err = %v", err)
	}
}
