//go:build example

// A runnable demo: go run -tags example ./example -dsn 'user:pass@tcp(127.0.0.1:3306)/growth?parseTime=true&loc=UTC'
// Open http://localhost:8099/, click through, then watch the funnel update.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/wordgate/qtoolkit/growth"
)

var checkout = growth.Funnel("checkout", "Checkout",
	growth.Step("Landed", "page_view").Where("client", "web"),
	growth.Step("Saw pricing", "pricing_view"),
	growth.Step("Clicked pay", "pay_click"),
	growth.Step("Paid", "paid"),
).Within(24 * time.Hour).Ask("Of the people who land, how many pay?")

func init() { growth.ServerOnly("paid") }

const page = `<!doctype html><meta charset=utf-8><title>growth demo</title>
<script src="/growth/growth.js"></script>
<body style="font-family:system-ui;max-width:52em;margin:2em auto">
<h1>growth demo</h1>
<p><button id=pricing>View pricing</button> <button id=pay>Pay</button>
<button id=login>Log in as user 42</button> <button id=out>Opt out</button></p>
<growth-funnel funnel="checkout" group="source"></growth-funnel>
<script>
growth.track('page_view');
const f = document.querySelector('growth-funnel');
const refresh = () => setTimeout(() => f.setAttribute('group', f.getAttribute('group') === 'source' ? 'props.plan' : 'source'), 2500);
pricing.onclick = () => { growth.track('pricing_view'); refresh(); };
pay.onclick = async () => { growth.track('pay_click', {plan: 'pro'}); await fetch('/pay', {method: 'POST'}); refresh(); };
login.onclick = () => { document.cookie = 'uid=42; path=/'; growth.track('login'); };
out.onclick = () => growth.optOut();
</script>`

func main() {
	dsn := flag.String("dsn", "", "MySQL DSN")
	flag.Parse()
	viper.Set("database.dsn", *dsn)
	if err := growth.Migrate(); err != nil {
		log.Fatal(err)
	}
	growth.Events("login")
	userID := func(c *gin.Context) string { v, _ := c.Cookie("uid"); return v }

	r := gin.Default()
	growth.Mount(r.Group("/growth"), growth.Hooks{
		Scope:  func(*gin.Context) string { return "demo" },
		UserID: userID,
		Admin:  func(*gin.Context) ([]string, bool) { return nil, true },
	})
	r.GET("/", func(c *gin.Context) { c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(page)) })
	r.POST("/pay", func(c *gin.Context) {
		uid := userID(c)
		if uid == "" {
			c.Status(http.StatusUnauthorized)
			return
		}
		growth.Track(context.Background(), growth.Event{Name: "paid", Scope: "demo", UserID: uid, Value: 990, Props: growth.Props{"plan": "pro"}})
		c.Status(http.StatusNoContent)
	})
	log.Fatal(r.Run("127.0.0.1:8099"))
}
