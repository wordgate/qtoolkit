package slack

import (
	"context"
	"errors"
	"fmt"
	"net/url"
)

// Web API errors
var (
	ErrNoBotToken   = errors.New("slack: bot_token not configured")
	ErrUserNotFound = errors.New("slack: user not found")
	ErrAPIFailed    = errors.New("slack: API call failed")
)

var slackAPIBase = "https://slack.com/api"

// SendDM sends a direct message to the user with this email address.
// Requires bot_token with the users:read.email and chat:write scopes.
func SendDM(email, message string) error {
	if message == "" {
		return ErrEmptyMessage
	}
	ctx := context.Background()
	var result struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := callAPI(ctx, "users.lookupByEmail", url.Values{"email": {email}}, nil, &result); err != nil {
		if slackErrorCode(err) == "users_not_found" {
			return fmt.Errorf("%w: %s", ErrUserNotFound, email)
		}
		return err
	}
	_, err := PostMessage(ctx, result.User.ID, message, nil)
	return err
}
