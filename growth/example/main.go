//go:build example

// A runnable demo: go run -tags example ./example -dsn 'user:pass@tcp(127.0.0.1:3306)/growth?parseTime=true&loc=UTC'
// Open http://localhost:8099/, click through, then watch the funnel update.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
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
<p><a href="/next">Next page (no UTM)</a> <a href="/">Home</a></p>
<p><button id=pricing>View pricing</button> <button id=pay>Pay</button>
<button id=login>Log in as user 42</button> <button id=out>Opt out</button></p>
<growth-funnel funnel="checkout" group="source"></growth-funnel>
<h2>Funnel only, custom colors</h2>
<growth-funnel funnel="checkout" show="funnel" style="--growth-bg:#0f2a24;--growth-border:#0f2a24;
  --growth-text:#e8f5f0;--growth-muted:#9cc5b8;--growth-color:#2fbf8f;--growth-track:#1d4a3f"></growth-funnel>
<script>
growth.track('page_view');
const f = document.querySelector('growth-funnel');
const refresh = () => setTimeout(() => f.setAttribute('group', f.getAttribute('group') === 'source' ? 'props.plan' : 'source'), 2500);
pricing.onclick = () => { growth.track('pricing_view'); refresh(); };
pay.onclick = async () => { growth.track('pay_click', {plan: 'pro'}); await fetch('/pay?order=' + crypto.randomUUID(), {method: 'POST'}); refresh(); };
login.onclick = () => { document.cookie = 'uid=42; path=/'; growth.track('login'); };
out.onclick = () => growth.optOut();
</script>`

func main() {
	dsn := flag.String("dsn", "", "MySQL DSN")
	secret := flag.String("secret", "demo-secret-demo-secret-demo-32b", "growth.secret, at least 32 bytes")
	flag.Parse()
	viper.Set("database.dsn", *dsn)
	viper.Set("growth.secret", *secret)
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
	servePage := func(c *gin.Context) { c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(page)) }
	r.GET("/", servePage)
	r.GET("/next", servePage)
	r.GET("/link", func(c *gin.Context) {
		tok, err := growth.Token(c.Query("uid"), time.Hour)
		if err != nil {
			c.String(http.StatusInternalServerError, err.Error())
			return
		}
		c.String(http.StatusOK, "/next?gt="+tok)
	})
	r.POST("/pay", func(c *gin.Context) {
		uid := userID(c)
		if uid == "" {
			c.Status(http.StatusUnauthorized)
			return
		}
		growth.Track(context.Background(), growth.Event{Name: "paid", EID: growth.EID("paid", c.Query("order")), Scope: "demo", UserID: uid, AnonID: growth.AnonID(c), Value: 990, Props: growth.Props{"plan": "pro"}})
		c.Status(http.StatusNoContent)
	})

	srv := &http.Server{Addr: "127.0.0.1:8099", Handler: r}
	go func() {
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	if err := growth.Close(ctx); err != nil {
		log.Print(err)
	}
}
