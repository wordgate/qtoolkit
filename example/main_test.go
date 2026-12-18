package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/auth"
	"github.com/wordgate/qtoolkit/auth/authtest"
	"github.com/wordgate/qtoolkit/crud/crudtest"
	"github.com/wordgate/qtoolkit/db"
	"github.com/wordgate/qtoolkit/example/internal/access"
	"github.com/wordgate/qtoolkit/example/internal/course"
	"github.com/wordgate/qtoolkit/mail/mailtest"
	"github.com/wordgate/qtoolkit/tenant"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

// redisAddr starts a redis for this run: login limits outlive a run on a real one.
var redisAddr = sync.OnceValue(func() string {
	m, err := miniredis.Run()
	if err != nil {
		panic(err)
	}
	return m.Addr()
})

type app struct {
	t *testing.T
	r *gin.Engine
	s *gorm.DB
}

// start starts the service as main does, on the test database of this package.
// Rows stay between tests: each uses its own tenants and users.
func start(t *testing.T) *app {
	gin.SetMode(gin.TestMode)
	authtest.Configure(t)
	mailtest.Configure(t)
	viper.Set("auth.trusted_origins", []string{"https://app.example.com"})
	viper.Set("database.dsn", crudtest.DSN(t))
	viper.Set("redis.addr", redisAddr())
	r, s, err := service()
	require.NoError(t, err)
	return &app{t, r, s}
}

// do sends a request and returns the status and the data of the answer.
func (a *app) do(token, method, path, body string, headers ...string) (int, map[string]any) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	a.r.ServeHTTP(w, req)
	a.t.Logf("%s %s %s -> %d %s", method, path, body, w.Code, w.Body)
	var out struct{ Data map[string]any }
	require.NoError(a.t, json.Unmarshal(w.Body.Bytes(), &out))
	return w.Code, out.Data
}

// member adds a user to a tenant and signs in through the login endpoint.
func (a *app) member(email string, tenantID int, role string) (tokens map[string]any, accessToken string) {
	password, err := access.Add(context.Background(), a.s, email, tenantID, role)
	require.NoError(a.t, err)
	status, tokens := a.do("", "POST", "/auth/login", fmt.Sprintf(`{"email":%q,"password":%q}`, email, password))
	require.Equal(a.t, 200, status)
	return tokens, tokens["accessToken"].(string)
}

func TestExample_TenantFromPrincipal(t *testing.T) {
	a := start(t)
	_, ann := a.member("ann@principal.test", 11, "admin")
	_, bob := a.member("bob@principal.test", 12, "admin")

	status, created := a.do(ann, "POST", "/tenants/11/courses", `{"title":"Go","credits":3}`)
	require.Equal(t, 200, status)
	row := fmt.Sprintf("/courses/%v", created["id"])

	for _, c := range []struct {
		name, token, method, path, body string
		status                          int
	}{
		{"own row", ann, "GET", "/tenants/11" + row, "", 200},
		{"other tenant's list", bob, "GET", "/tenants/11/courses", "", 403},
		{"other tenant's row", bob, "GET", "/tenants/11" + row, "", 403},
		{"write to the other tenant", bob, "POST", "/tenants/11/courses", `{"title":"x","credits":1}`, 403},
		{"other tenant's row in the own tenant", bob, "GET", "/tenants/12" + row, "", 404},
		{"tenant in the body", bob, "POST", "/tenants/12/courses", `{"title":"x","credits":1,"tenantId":11}`, 422},
		{"not a tenant", bob, "GET", "/tenants/12x/courses", "", 403},
		{"tenant zero", bob, "GET", "/tenants/0/courses", "", 403},
		{"not signed in", "", "GET", "/tenants/11/courses", "", 401},
	} {
		t.Run(c.name, func(t *testing.T) {
			status, _ := a.do(c.token, c.method, c.path, c.body)
			assert.Equal(t, c.status, status)
		})
	}
	_, list := a.do(bob, "GET", "/tenants/12/courses", "")
	assert.Empty(t, list["items"])

	// The membership is read on every request: no new login is needed to lose access.
	require.NoError(t, a.s.WithContext(tenant.With(context.Background(), 11)).Where("role = ?", "admin").Delete(&access.Member{}).Error)
	status, _ = a.do(ann, "GET", "/tenants/11/courses", "")
	assert.Equal(t, 403, status)
}

func TestExample_AuthStoreBesideGuard(t *testing.T) {
	a := start(t)
	assert.ErrorIs(t, db.MustGet().Find(&[]course.Course{}).Error, tenant.ErrUnsafe, "the guard is open")

	tokens, _ := a.member("ann@store.test", 21, "admin")
	refresh := fmt.Sprintf(`{"refreshToken":%q}`, tokens["refreshToken"])
	status, fresh := a.do("", "POST", "/auth/refresh", refresh, "Content-Type", "application/json")
	require.Equal(t, 200, status)
	status, _ = a.do(fresh["accessToken"].(string), "GET", "/tenants/21/courses", "")
	assert.Equal(t, 200, status)

	refresh = fmt.Sprintf(`{"refreshToken":%q}`, fresh["refreshToken"])
	status, _ = a.do("", "POST", "/auth/logout", refresh, "Content-Type", "application/json")
	require.Equal(t, 200, status)
	status, _ = a.do("", "POST", "/auth/refresh", refresh, "Content-Type", "application/json")
	assert.Equal(t, 401, status)
}

func TestExample_PermissionOnOneOperation(t *testing.T) {
	a := start(t)
	_, admin := a.member("ann@permission.test", 31, "admin")
	_, member := a.member("bob@permission.test", 31, "member")

	status, created := a.do(member, "POST", "/tenants/31/courses", `{"title":"Go","credits":3}`)
	require.Equal(t, 200, status)
	row := fmt.Sprintf("/tenants/31/courses/%v", created["id"])
	for _, c := range []struct {
		token, method, path, body string
		status                    int
	}{
		{member, "GET", "/tenants/31/courses", "", 200},
		{member, "GET", row, "", 200},
		{member, "PATCH", row, `{"credits":4}`, 200},
		{member, "DELETE", row, "", 403},
		{admin, "DELETE", row, "", 200},
	} {
		status, _ := a.do(c.token, c.method, c.path, c.body)
		assert.Equal(t, c.status, status, "%s %s", c.method, c.path)
	}
}

func TestLogin(t *testing.T) {
	a := start(t)
	password, err := access.Add(context.Background(), a.s, "ann@login.test", 41, "member")
	require.NoError(t, err)
	wrong := `{"email":"ANN@login.test","password":"wrong password"}`

	t.Run("cross-site", func(t *testing.T) {
		// The right password: another site must still not get cookies for it.
		status, _ := a.do("", "POST", "/auth/login?cookies=1", fmt.Sprintf(`{"email":"ann@login.test","password":%q}`, password),
			"Sec-Fetch-Site", "cross-site", "Origin", "https://evil.example")
		assert.Equal(t, 403, status)
	})
	t.Run("trusted origin", func(t *testing.T) {
		status, _ := a.do("", "POST", "/auth/login?cookies=1", `{"email":"nobody@login.test","password":"wrong password"}`,
			"Sec-Fetch-Site", "same-site", "Origin", "https://app.example.com")
		assert.Equal(t, 401, status) // past the check: the password is wrong
	})
	t.Run("unknown user", func(t *testing.T) {
		status, _ := a.do("", "POST", "/auth/login", `{"email":"nobody@login.test","password":"wrong password"}`)
		assert.Equal(t, 401, status)
	})
	t.Run("a made-up address does not reset the limit", func(t *testing.T) {
		for i := range 10 {
			status, _ := a.do("", "POST", "/auth/login", wrong, "X-Forwarded-For", fmt.Sprintf("192.0.2.%d", i))
			require.Equal(t, 401, status)
		}
		status, _ := a.do("", "POST", "/auth/login", wrong, "X-Forwarded-For", "192.0.2.99")
		assert.Equal(t, 429, status)
	})
}

// code asks for a code at path and reads it from the mail.
func (a *app) code(path, login string) string {
	status, _ := a.do("", "POST", path, fmt.Sprintf(`{"email":%q}`, login))
	require.Equal(a.t, 200, status)
	return mailtest.Next(a.t, login).Code()
}

func TestLoginWithACode(t *testing.T) {
	a := start(t)
	a.member("ann@code.test", 51, "member")
	code := a.code("/auth/code", "ann@code.test")
	status, tokens := a.do("", "POST", "/auth/code/login", fmt.Sprintf(`{"email":"ann@code.test","code":%q}`, code))
	require.Equal(t, 200, status)
	status, _ = a.do(tokens["accessToken"].(string), "GET", "/tenants/51/courses", "")
	assert.Equal(t, 200, status)
}

func TestNewPasswordWithACode(t *testing.T) {
	a := start(t)
	tokens, token := a.member("ann@reset.test", 61, "member")
	set := func(code, password string) int {
		status, _ := a.do("", "POST", "/auth/password", fmt.Sprintf(`{"email":"ann@reset.test","code":%q,"password":%q}`, code, password))
		return status
	}
	code := a.code("/auth/password/code", "ann@reset.test")
	require.Equal(t, 200, set(code, "a new password"))

	status, _ := a.do(token, "GET", "/tenants/61/courses", "")
	assert.Equal(t, 401, status, "the old access token")
	status, _ = a.do("", "POST", "/auth/refresh", fmt.Sprintf(`{"refreshToken":%q}`, tokens["refreshToken"]), "Content-Type", "application/json")
	assert.Equal(t, 401, status, "the old refresh token")
	status, _ = a.do("", "POST", "/auth/login", `{"email":"ann@reset.test","password":"a new password"}`)
	assert.Equal(t, 200, status)
	assert.Equal(t, 422, set(code, "another password"), "the code was for the old password")

	// A code that went to an address that is no longer hers.
	code = a.code("/auth/password/code", "ann@reset.test")
	users := db.MustGet().Model(&access.User{})
	require.NoError(t, users.Where("email = ?", "ann@reset.test").Update("email", "ann@moved.test").Error)
	status, _ = a.do("", "POST", "/auth/password", fmt.Sprintf(`{"email":"ann@moved.test","code":%q,"password":"another password"}`, code))
	assert.Equal(t, 422, status)
}

// The condition of the UPDATE, on the database itself.
func TestStorePassword(t *testing.T) {
	a := start(t)
	a.member("ann@store-password.test", 71, "member")
	g, ctx := db.MustGet(), context.Background()
	was, err := findAccount(g)(ctx, auth.Identity{Type: auth.Email, Value: "ann@store-password.test"})
	require.NoError(t, err)
	for name, change := range map[string]func(a *auth.Account){
		"another address":  func(a *auth.Account) { a.Identity.Value = "old@store-password.test" },
		"another password": func(a *auth.Account) { a.PasswordHash = "old" },
		"another user":     func(a *auth.Account) { a.ID = "0" },
	} {
		other := *was
		change(&other)
		stored, err := storePassword(g)(ctx, other, "new")
		require.NoError(t, err)
		assert.False(t, stored, name)
	}
	stored, err := storePassword(g)(ctx, *was, "new")
	require.NoError(t, err)
	assert.True(t, stored)
	stored, err = storePassword(g)(ctx, *was, "newer")
	require.NoError(t, err)
	assert.False(t, stored, "the same request twice")
}

// A user who comes from an older service, with the hash that service stored.
func TestOldPasswordHash(t *testing.T) {
	a := start(t)
	a.member("ann@old-hash.test", 72, "member")
	users := func() *gorm.DB { return db.MustGet().Model(&access.User{}).Where("email = ?", "ann@old-hash.test") }
	old, err := bcrypt.GenerateFromPassword([]byte("abc12"), bcrypt.MinCost)
	require.NoError(t, err)
	require.NoError(t, users().Update("password_hash", string(old)).Error)
	login := func(password string) int {
		status, _ := a.do("", "POST", "/auth/login", fmt.Sprintf(`{"email":"ann@old-hash.test","password":%q}`, password))
		return status
	}
	stored := func() (hash string) {
		require.NoError(t, users().Pluck("password_hash", &hash).Error)
		return hash
	}

	assert.Equal(t, 401, login("abc13"))
	assert.Equal(t, string(old), stored())
	assert.Equal(t, 200, login("abc12"))
	replaced := stored()
	assert.True(t, strings.HasPrefix(replaced, "$argon2id$"), replaced)
	assert.Equal(t, 200, login("abc12"))
	assert.Equal(t, 401, login("abc13"))
	assert.Equal(t, replaced, stored())
}
