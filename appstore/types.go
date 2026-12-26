package appstore

// Dates are UNIX times in milliseconds. A field that Apple left out is zero.

// Notification is a verified App Store Server Notification V2. TransactionInfo and RenewalInfo are nil if it carries
// none, as TEST and the SUMMARY of a RENEWAL_EXTENSION do.
type Notification struct {
	Payload         *NotificationPayload
	TransactionInfo *TransactionInfo
	RenewalInfo     *RenewalInfo
}

// NotificationPayload is Apple's responseBodyV2DecodedPayload. It has either data or a summary; both are empty for the
// rare types that carry something else (externalPurchaseToken, appData, unclaimInfo), which is not read here.
type NotificationPayload struct {
	NotificationType string         `json:"notificationType"`
	Subtype          string         `json:"subtype"`
	NotificationUUID string         `json:"notificationUUID"` // the same when Apple sends the notification again
	Version          string         `json:"version"`
	SignedDate       int64          `json:"signedDate"`
	Data             PayloadData    `json:"data"`
	Summary          PayloadSummary `json:"summary"`
}

// PayloadData says which app and subscription a notification is about. ParseNotification has verified the signed parts.
type PayloadData struct {
	AppAppleId            int64  `json:"appAppleId"` // not in the sandbox
	BundleId              string `json:"bundleId"`
	BundleVersion         string `json:"bundleVersion"`
	Environment           string `json:"environment"`
	SignedRenewalInfo     string `json:"signedRenewalInfo"`
	SignedTransactionInfo string `json:"signedTransactionInfo"`
	Status                int32  `json:"status"` // SubscriptionStatus_*
}

// PayloadSummary is the result of extending the renewal date for all subscribers.
type PayloadSummary struct {
	RequestIdentifier      string   `json:"requestIdentifier"`
	AppAppleId             int64    `json:"appAppleId"` // not in the sandbox
	BundleId               string   `json:"bundleId"`
	ProductId              string   `json:"productId"`
	Environment            string   `json:"environment"`
	StorefrontCountryCodes []string `json:"storefrontCountryCodes"`
	FailedCount            int64    `json:"failedCount"`
	SucceededCount         int64    `json:"succeededCount"`
}

// TransactionInfo is Apple's JWSTransactionDecodedPayload.
type TransactionInfo struct {
	AppAccountToken             string `json:"appAccountToken"`
	BundleId                    string `json:"bundleId"`
	Currency                    string `json:"currency"`
	Environment                 string `json:"environment"`
	ExpiresDate                 int64  `json:"expiresDate"`
	InAppOwnershipType          string `json:"inAppOwnershipType"`
	IsUpgraded                  bool   `json:"isUpgraded"`
	OfferIdentifier             string `json:"offerIdentifier"`
	OfferType                   int32  `json:"offerType"`
	OriginalPurchaseDate        int64  `json:"originalPurchaseDate"`
	OriginalTransactionId       string `json:"originalTransactionId"`
	Price                       int64  `json:"price"` // in thousandths of the currency's unit
	ProductId                   string `json:"productId"`
	PurchaseDate                int64  `json:"purchaseDate"`
	Quantity                    int32  `json:"quantity"`
	RevocationDate              int64  `json:"revocationDate"` // not zero: refunded or revoked
	RevocationReason            int32  `json:"revocationReason"`
	SignedDate                  int64  `json:"signedDate"`
	StoreFront                  string `json:"storefront"`
	StoreFrontId                string `json:"storefrontId"`
	SubscriptionGroupIdentifier string `json:"subscriptionGroupIdentifier"`
	TransactionId               string `json:"transactionId"`
	TransactionReason           string `json:"transactionReason"`
	Type                        string `json:"type"`
	WebOrderLineItemId          string `json:"webOrderLineItemId"`
}

// RenewalInfo is Apple's JWSRenewalInfoDecodedPayload.
type RenewalInfo struct {
	AutoRenewProductId          string `json:"autoRenewProductId"`
	AutoRenewStatus             int32  `json:"autoRenewStatus"`
	Environment                 string `json:"environment"`
	ExpirationIntent            int32  `json:"expirationIntent"`
	GracePeriodExpiresDate      int64  `json:"gracePeriodExpiresDate"`
	IsInBillingRetryPeriod      bool   `json:"isInBillingRetryPeriod"`
	OfferIdentifier             string `json:"offerIdentifier"`
	OfferType                   int32  `json:"offerType"`
	OriginalTransactionId       string `json:"originalTransactionId"`
	PriceIncreaseStatus         int32  `json:"priceIncreaseStatus"`
	ProductId                   string `json:"productId"`
	RecentSubscriptionStartDate int64  `json:"recentSubscriptionStartDate"`
	RenewalDate                 int64  `json:"renewalDate"`
	SignedDate                  int64  `json:"signedDate"`
}

// StatusResponse is the answer of Get All Subscription Statuses.
type StatusResponse struct {
	Environment string                            `json:"environment"`
	BundleId    string                            `json:"bundleId"`
	AppAppleId  int64                             `json:"appAppleId"`
	Data        []SubscriptionGroupIdentifierItem `json:"data"`
}

// SubscriptionGroupIdentifierItem is one subscription group with the last transaction of each subscription in it.
type SubscriptionGroupIdentifierItem struct {
	SubscriptionGroupIdentifier string                 `json:"subscriptionGroupIdentifier"`
	LastTransactions            []LastTransactionsItem `json:"lastTransactions"`
}

// LastTransactionsItem is the state of one subscription. The signed parts are not verified yet: read them with
// DecodeTransaction and DecodeRenewal.
type LastTransactionsItem struct {
	Status                int32  `json:"status"` // SubscriptionStatus_*
	OriginalTransactionId string `json:"originalTransactionId"`
	SignedTransactionInfo string `json:"signedTransactionInfo"`
	SignedRenewalInfo     string `json:"signedRenewalInfo"`
}

// DecodeTransaction verifies the signed transaction and returns it.
func (it *LastTransactionsItem) DecodeTransaction() (*TransactionInfo, error) {
	return VerifyTransaction(it.SignedTransactionInfo)
}

// DecodeRenewal verifies the signed renewal and returns it.
func (it *LastTransactionsItem) DecodeRenewal() (*RenewalInfo, error) {
	return verifyRenewal(it.SignedRenewalInfo)
}

// Apple's values that our services use. Apple's documentation lists all of them.
const (
	NotificationType_CONSUMPTION_REQUEST       = "CONSUMPTION_REQUEST"
	NotificationType_DID_CHANGE_RENEWAL_PREF   = "DID_CHANGE_RENEWAL_PREF"
	NotificationType_DID_CHANGE_RENEWAL_STATUS = "DID_CHANGE_RENEWAL_STATUS"
	NotificationType_DID_FAIL_TO_RENEW         = "DID_FAIL_TO_RENEW"
	NotificationType_DID_RENEW                 = "DID_RENEW"
	NotificationType_EXPIRED                   = "EXPIRED"
	NotificationType_GRACE_PERIOD_EXPIRED      = "GRACE_PERIOD_EXPIRED"
	NotificationType_OFFER_REDEEMED            = "OFFER_REDEEMED"
	NotificationType_REFUND                    = "REFUND"
	NotificationType_REFUND_DECLINED           = "REFUND_DECLINED"
	NotificationType_REVOKE                    = "REVOKE"
	NotificationType_SUBSCRIBED                = "SUBSCRIBED"

	Subtype_AUTO_RENEW_DISABLED = "AUTO_RENEW_DISABLED"
	Subtype_AUTO_RENEW_ENABLED  = "AUTO_RENEW_ENABLED"
	Subtype_BILLING_RETRY       = "BILLING_RETRY"
	Subtype_DOWNGRADE           = "DOWNGRADE"
	Subtype_UPGRADE             = "UPGRADE"

	Environment_Production = "Production"
	Environment_Sandbox    = "Sandbox"

	OwnershipType_PURCHASED     = "PURCHASED"
	OwnershipType_FAMILY_SHARED = "FAMILY_SHARED"

	AutoRenewStatus_Off = 0
	AutoRenewStatus_On  = 1
)

// The states of a subscription, all that Apple has.
const (
	SubscriptionStatus_Active             int32 = 1
	SubscriptionStatus_Expired            int32 = 2
	SubscriptionStatus_BillingRetry       int32 = 3
	SubscriptionStatus_BillingGracePeriod int32 = 4
	SubscriptionStatus_Revoked            int32 = 5
)
