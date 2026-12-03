package growth

import (
	"net/http"
	"net/url"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
)

const (
	anonCookie  = "growth_anon"
	touchCookie = "growth_touch"
)

// touch is the last campaign touch of a visitor, kept in the growth_touch cookie.
type touch struct{ Source, Medium, Campaign, RefHost string }

func (t touch) encode() string {
	return url.Values{"s": {t.Source}, "m": {t.Medium}, "c": {t.Campaign}, "r": {t.RefHost}}.Encode()
}

func readTouch(c *gin.Context) (touch, bool) {
	raw, err := c.Cookie(touchCookie)
	if err != nil || raw == "" {
		return touch{}, false
	}
	v, err := url.ParseQuery(raw)
	if err != nil {
		return touch{}, false
	}
	return touch{Source: v.Get("s"), Medium: v.Get("m"), Campaign: v.Get("c"), RefHost: v.Get("r")}, true
}

// AnonID returns the growth_anon cookie value, or "" when absent or not a UUID.
func AnonID(c *gin.Context) string {
	v, err := c.Cookie(anonCookie)
	if err != nil || !uuidRE.MatchString(v) {
		return ""
	}
	return v
}

func setCookie(c *gin.Context, name, value string, maxAge int) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: name, Value: value, Path: "/", Domain: viper.GetString("growth.cookie_domain"),
		MaxAge: maxAge, SameSite: http.SameSiteLaxMode, Secure: c.Request.TLS != nil,
	})
}
