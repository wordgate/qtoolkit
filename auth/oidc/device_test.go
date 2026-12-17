package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type deviceAnswer struct {
	DeviceCode string `json:"device_code"`
	UserCode   string `json:"user_code"`
	URI        string `json:"verification_uri"`
	Complete   string `json:"verification_uri_complete"`
	ExpiresIn  int    `json:"expires_in"`
	Interval   int    `json:"interval"`
}

func (e *env) device(scope string) deviceAnswer {
	e.t.Helper()
	w := e.post("/device_authorization", form("client_id", "cli", "scope", scope))
	require.Equal(e.t, 200, w.Code, w.Body.String())
	var d deviceAnswer
	require.NoError(e.t, json.Unmarshal(w.Body.Bytes(), &d))
	return d
}

func (e *env) poll(d deviceAnswer) *httptest.ResponseRecorder { return e.pollAs("cli", d.DeviceCode) }

func (e *env) pollAs(client, code string) *httptest.ResponseRecorder {
	return e.post("/oauth/token", form("grant_type", "urn:ietf:params:oauth:grant-type:device_code", "client_id", client, "device_code", code))
}

func (b *browser) answerDevice(answer, userCode string) int {
	return b.do("POST", "/device/"+answer+"?user_code="+url.QueryEscape(userCode), url.Values{}).Code
}

func TestDevice_Flow(t *testing.T) {
	e := newEnv(t)
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{ID: map[string]any{"name": "Jane"}}, nil })
	d := e.device("openid offline_access email org:1 other")
	assert.Equal(t, 5, d.Interval)
	assert.Equal(t, 600, d.ExpiresIn)
	assert.Regexp(t, "^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$", d.UserCode)
	assert.Equal(t, testIssuer+"/device", d.URI)
	assert.Equal(t, testIssuer+"/device?user_code="+d.UserCode, d.Complete)

	w := e.poll(d)
	assert.Equal(t, 400, w.Code)
	assert.Equal(t, "authorization_pending", errorOf(w))

	b := e.browser()
	w = b.do("GET", "/device?user_code="+d.UserCode, nil)
	require.Equal(t, 200, w.Code)
	assert.JSONEq(t, `{"code":0,"data":{"ClientID":"cli","ClientName":"Command line","Scopes":["openid","offline_access","email"]}}`, w.Body.String())
	assert.Equal(t, 401, b.answerDevice("approve", d.UserCode), "nobody is signed in")
	b.login("u1", time.Hour)
	require.Equal(t, 200, b.answerDevice("approve", d.UserCode))

	e.clock.move(devicePoll)
	got := tokensOf(t, e.poll(d))
	assert.Equal(t, "openid offline_access email", got.Scope)
	id := part(t, got.ID, 1)
	assert.Equal(t, []string{"amr", "at_hash", "aud", "auth_time", "azp", "client_id", "exp", "iat", "iss", "name", "sub"}, keysOf(id))
	assert.Equal(t, []any{"cli"}, id["aud"])
	assert.Equal(t, "u1", id["sub"])
	assert.Equal(t, []any{"pwd"}, id["amr"])
	assert.InDelta(t, time.Now().Add(-time.Hour).Unix(), id["auth_time"], 3)
	assert.Equal(t, []any{"cli", "api"}, part(t, got.Access, 1)["aud"])
	status, _ := e.me(got.Access)
	assert.Equal(t, 200, status)
	tokensOf(t, e.refresh(got.Refresh))

	e.clock.move(devicePoll)
	assert.Equal(t, "access_denied", errorOf(e.poll(d)), "the code is spent")
	assert.Equal(t, 200, e.userInfo(got.Access).Code)
	var row deviceRow
	require.NoError(t, e.db.Take(&row).Error)
	assert.Equal(t, hash(d.DeviceCode), row.DeviceCodeHash)
}

func TestDevice_UserCodeForms(t *testing.T) {
	e := newEnv(t)
	d := e.device("openid")
	b := e.browser()
	plain := strings.ReplaceAll(d.UserCode, "-", "")
	for _, code := range []string{d.UserCode, plain, strings.ToLower(d.UserCode), " " + plain[:2] + " " + plain[2:] + "\t", plain[:4] + " - " + plain[4:]} {
		assert.Equal(t, 200, b.do("GET", "/device?user_code="+url.QueryEscape(code), nil).Code, "%q", code)
	}
	for _, code := range []string{"", "BBBB-BBBB", plain[:7], plain + "1", "%"} {
		assert.Equal(t, 404, b.do("GET", "/device?user_code="+url.QueryEscape(code), nil).Code, "%q", code)
		assert.Equal(t, 404, b.answerDevice("deny", code), "%q", code)
	}
	b.login("u1", 0)
	assert.Equal(t, 200, b.answerDevice("approve", strings.ToLower(plain)))
}

func TestDevice_SlowDown(t *testing.T) {
	e := newEnv(t)
	d := e.device("openid")
	assert.Equal(t, "authorization_pending", errorOf(e.poll(d)))
	e.clock.move(3 * time.Second)
	w := e.poll(d)
	assert.Equal(t, 400, w.Code)
	assert.Equal(t, "slow_down", errorOf(w))
	e.clock.move(2 * time.Second)
	assert.Equal(t, "authorization_pending", errorOf(e.poll(d)), "a refused poll does not count")

	require.Equal(t, 200, e.browser().login("u1", 0).answerDevice("approve", d.UserCode))
	assert.Equal(t, "slow_down", errorOf(e.poll(d)))
	e.clock.move(devicePoll)
	tokensOf(t, e.poll(d))
}

func TestDevice_Endings(t *testing.T) {
	e := newEnv(t)
	b := e.browser().login("u1", 0)

	d := e.device("openid")
	require.Equal(t, 200, b.answerDevice("deny", d.UserCode))
	assert.Equal(t, "access_denied", errorOf(e.poll(d)))
	assert.Equal(t, 409, b.answerDevice("approve", d.UserCode))
	assert.Equal(t, 409, b.answerDevice("deny", d.UserCode))
	assert.Equal(t, 409, b.do("GET", "/device?user_code="+d.UserCode, nil).Code)

	d = e.device("openid")
	before := e.liveSessions("u1")
	require.Equal(t, 200, b.answerDevice("approve", d.UserCode))
	assert.Equal(t, 409, b.answerDevice("deny", d.UserCode))
	assert.Equal(t, 409, b.answerDevice("approve", d.UserCode))
	assert.Equal(t, before+1, e.liveSessions("u1"))
	assert.Equal(t, 400, e.pollAs("laptop", d.DeviceCode).Code)
	assert.Equal(t, "access_denied", errorOf(e.pollAs("cli", "unknown")))

	late := e.device("openid")
	e.clock.move(deviceTTL)
	assert.Equal(t, "expired_token", errorOf(e.poll(d)), "although approved")
	assert.Equal(t, "expired_token", errorOf(e.poll(late)))
	assert.Equal(t, 410, b.answerDevice("approve", late.UserCode))
	assert.Equal(t, 410, b.answerDevice("deny", late.UserCode))
	assert.Equal(t, 410, b.do("GET", "/device?user_code="+late.UserCode, nil).Code)
}

func TestDevice_AnotherClient(t *testing.T) {
	e := newEnv(t, func(*env) { setClients(change(2, "device", true)) })
	d := e.device("openid")
	w := e.post("/oauth/token", form("grant_type", "urn:ietf:params:oauth:grant-type:device_code", "device_code", d.DeviceCode), basic("web", webSecret)...)
	assert.Equal(t, "access_denied", errorOf(w))
	assert.Equal(t, "authorization_pending", errorOf(e.poll(d)), "and it does not count as a poll")

	// A confidential client works too, and only with its secret.
	assert.Equal(t, 401, e.post("/device_authorization", form("client_id", "web", "scope", "openid")).Code)
	w = e.post("/device_authorization", form("scope", "openid"), basic("web", webSecret)...)
	require.Equal(t, 200, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &d))
	require.Equal(t, 200, e.browser().login("u1", 0).answerDevice("approve", d.UserCode))
	tokensOf(t, e.post("/oauth/token", form("grant_type", "urn:ietf:params:oauth:grant-type:device_code", "device_code", d.DeviceCode), basic("web", webSecret)...))
}

func TestDevice_Parallel(t *testing.T) {
	e := newEnv(t)
	for range 5 {
		d := e.device("openid offline_access")
		require.Equal(t, 200, e.browser().login("u1", 0).answerDevice("approve", d.UserCode))
		var wg sync.WaitGroup
		status := make([]int, 20)
		for i := range status {
			wg.Add(1)
			go func() { defer wg.Done(); status[i] = e.poll(d).Code }()
		}
		wg.Wait()
		won := 0
		for _, s := range status {
			if s == 200 {
				won++
			} else {
				assert.Equal(t, 400, s)
			}
		}
		assert.Equal(t, 1, won)
	}
}

func TestDevice_Refused(t *testing.T) {
	e := newEnv(t)
	w := e.post("/device_authorization", form("client_id", "laptop", "scope", "openid"))
	assert.Equal(t, 400, w.Code)
	assert.Equal(t, "unauthorized_client", errorOf(w))
	w = e.post("/device_authorization", form("client_id", "cli", "scope", "email"))
	assert.Equal(t, 400, w.Code)
	assert.Equal(t, "invalid_scope", errorOf(w))
}

func TestDevice_RevokeUser(t *testing.T) {
	e := newEnv(t)
	d := e.device("openid")
	require.Equal(t, 200, e.browser().login("u1", 0).answerDevice("approve", d.UserCode))
	require.NoError(t, e.kit.RevokeUser(context.Background(), "u1"))
	w := e.poll(d)
	assert.Equal(t, 400, w.Code)
	assert.Equal(t, "access_denied", errorOf(w))
}

func TestDevice_Service(t *testing.T) {
	e := newEnv(t)
	d := e.device("openid")
	b := e.browser().login("u1", 0)
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, ErrDenied })
	assert.Equal(t, 403, b.answerDevice("approve", d.UserCode))
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, nil })
	require.Equal(t, 200, b.answerDevice("approve", d.UserCode))
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, errors.New("dial tcp") })
	w := e.poll(d)
	assert.Equal(t, 503, w.Code)
	assert.Equal(t, "temporarily_unavailable", errorOf(w))
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, ErrDenied })
	assert.Equal(t, "access_denied", errorOf(e.poll(d)))
	e.users.set(func(Grant) (TokenClaims, error) { return TokenClaims{}, nil })
	tokensOf(t, e.poll(d))
}
