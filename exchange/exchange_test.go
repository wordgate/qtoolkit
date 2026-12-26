package exchange

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/viper"
)

const testKey = "test-key"

// roundTrip is a fake service without a socket: a goroutine that waits for a socket keeps the clock
// of synctest from moving.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// resetState forgets the cache and the API key. A fetch of an earlier test must have ended.
func resetState() {
	apiKey = sync.OnceValues(readKey)
	entries = map[string]*entry{}
}

// fake makes the module new, puts f in the place of the service and returns the number of requests.
func fake(t *testing.T, f roundTrip) *atomic.Int32 {
	t.Helper()
	resetState()
	viper.Reset()
	viper.Set("exchange_rate.api_key", testKey)
	var calls atomic.Int32
	transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return f(r)
	})
	t.Cleanup(func() { transport = http.DefaultTransport })
	return &calls
}

func answer(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func cny(rate float64) (*http.Response, error) {
	return answer(200, fmt.Sprintf(`{"result":"success","conversion_rates":{"USD":1,"CNY":%v}}`, rate))
}

// after answers like a real transport: later, or with the error of the request's context.
func after(r *http.Request, d time.Duration, f func() (*http.Response, error)) (*http.Response, error) {
	select {
	case <-time.After(d):
		return f()
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
}

func mustRate(t *testing.T, want float64) {
	t.Helper()
	rates, err := GetRates(context.Background(), "USD")
	if err != nil || rates["CNY"] != want {
		t.Fatalf("GetRates = %v, %v; want CNY %v", rates, err, want)
	}
}

func TestRequest(t *testing.T) {
	resetState()
	viper.Reset()
	viper.Set("exchange_rate.api_key", testKey)
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		io.WriteString(w, `{"result":"success","conversion_rates":{"USD":1,"CNY":7.1}}`)
	}))
	defer server.Close()
	defer func(old string) { baseURL = old }(baseURL)
	baseURL = server.URL

	rates, err := GetRates(context.Background(), "usd")
	if err != nil || rates["CNY"] != 7.1 {
		t.Fatalf("GetRates = %v, %v", rates, err)
	}
	if want := "/v6/" + testKey + "/latest/USD"; path != want {
		t.Errorf("path = %q, want %q", path, want)
	}
}

func TestRatesAreCachedForAnHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rate := 7.0
		calls := fake(t, func(*http.Request) (*http.Response, error) { return cny(rate) })
		mustRate(t, 7)
		rate = 8
		time.Sleep(time.Hour - time.Second)
		mustRate(t, 7)
		if n := calls.Load(); n != 1 {
			t.Fatalf("%d fetches in the first hour, want 1", n)
		}
		time.Sleep(time.Second)
		mustRate(t, 8)
	})
}

// Each answer is a map of its own: fresh, shared by waiters, and stale.
func TestCallersCannotChangeTheCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fail := false
		fake(t, func(*http.Request) (*http.Response, error) {
			if fail {
				return answer(502, "")
			}
			return cny(7)
		})
		spoil := func() {
			t.Helper()
			rates, _ := GetRates(context.Background(), "USD")
			if rates["CNY"] != 7 {
				t.Errorf("CNY = %v, want 7", rates["CNY"])
			}
			rates["CNY"] = 999
		}
		spoil() // fetched
		spoil() // cached
		time.Sleep(time.Hour)
		fail = true
		spoil() // the fetch failed
		spoil() // back-off
		spoil()
	})
}

func TestWaiterGivesUp(t *testing.T) {
	for _, cached := range []bool{true, false} {
		t.Run(fmt.Sprintf("cached=%v", cached), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				slow := false
				calls := fake(t, func(r *http.Request) (*http.Response, error) {
					if slow {
						return after(r, 5*time.Second, func() (*http.Response, error) { return cny(8) })
					}
					return cny(7)
				})
				if cached {
					mustRate(t, 7)
					time.Sleep(time.Hour)
				}
				slow = true
				calls.Store(0)

				go GetRates(context.Background(), "USD")
				synctest.Wait()
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				start := time.Now()
				rates, err := GetRates(ctx, "USD")

				if waited := time.Since(start); waited != time.Second {
					t.Errorf("waited %v, want 1s", waited)
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("err = %v, want the cause", err)
				}
				if errors.Is(err, ErrStale) != cached {
					t.Errorf("err = %v, ErrStale wanted: %v", err, cached)
				}
				if cached && rates["CNY"] != 7 || !cached && rates != nil {
					t.Errorf("rates = %v", rates)
				}
				synctest.Wait()
				time.Sleep(5 * time.Second)
				mustRate(t, 8) // the fetch went on without the caller
				if n := calls.Load(); n != 1 {
					t.Errorf("%d fetches, want 1", n)
				}
			})
		})
	}
}

func TestFetchOutlivesItsFirstCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := fake(t, func(r *http.Request) (*http.Response, error) {
			return after(r, 5*time.Second, func() (*http.Response, error) { return cny(7) })
		})
		ctx, cancel := context.WithCancel(context.Background())
		first := make(chan error, 1)
		go func() {
			_, err := GetRates(ctx, "USD")
			first <- err
		}()
		synctest.Wait()
		second := make(chan error, 1)
		go func() {
			_, err := GetRates(context.Background(), "USD")
			second <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Errorf("the first caller got %v, want context.Canceled", err)
		}
		if err := <-second; err != nil {
			t.Errorf("the second caller got %v", err)
		}
		if n := calls.Load(); n != 1 {
			t.Errorf("%d fetches, want 1", n)
		}
	})
}

func TestManyCallersOneFetch(t *testing.T) {
	for _, status := range []int{200, 502} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := fake(t, func(r *http.Request) (*http.Response, error) {
					return after(r, time.Second, func() (*http.Response, error) {
						return answer(status, `{"result":"success","conversion_rates":{"CNY":7}}`)
					})
				})
				start := time.Now()
				var wg sync.WaitGroup
				for range 100 {
					wg.Go(func() {
						rates, err := GetRates(context.Background(), "USD")
						if (err == nil) != (status == 200) {
							t.Errorf("err = %v", err)
						}
						if err == nil {
							rates["CNY"] = 0 // the race detector sees a shared map
						}
					})
				}
				wg.Wait()
				if n := calls.Load(); n != 1 {
					t.Errorf("%d fetches, want 1", n)
				}
				if took := time.Since(start); took != time.Second {
					t.Errorf("took %v, want 1s", took)
				}
			})
		})
	}
}

func TestBackOffAfterAFailure(t *testing.T) {
	for _, cached := range []bool{true, false} {
		t.Run(fmt.Sprintf("cached=%v", cached), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cause := errors.New("connection refused")
				fail := false
				calls := fake(t, func(r *http.Request) (*http.Response, error) {
					if fail {
						return nil, cause
					}
					return cny(7)
				})
				if cached {
					mustRate(t, 7)
					time.Sleep(time.Hour)
				}
				fail = true
				calls.Store(0)
				check := func() {
					t.Helper()
					rates, err := GetRates(context.Background(), "USD")
					if !errors.Is(err, cause) || errors.Is(err, ErrStale) != cached {
						t.Errorf("err = %v, ErrStale wanted: %v", err, cached)
					}
					if cached && rates["CNY"] != 7 || !cached && rates != nil {
						t.Errorf("rates = %v", rates)
					}
					if n := calls.Load(); n != 1 {
						t.Errorf("%d fetches, want 1", n)
					}
				}
				check()
				check()
				time.Sleep(time.Minute - time.Second)
				check()
				time.Sleep(time.Second)
				fail = false
				mustRate(t, 7)
				if n := calls.Load(); n != 2 {
					t.Errorf("%d fetches after the back-off, want 2", n)
				}
			})
		})
	}
}

func TestCurrenciesDoNotWaitForEachOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake(t, func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/EUR") {
				return after(r, 5*time.Second, func() (*http.Response, error) { return answer(502, "") })
			}
			return cny(7)
		})
		eur := make(chan error, 1)
		go func() {
			_, err := GetRates(context.Background(), "EUR")
			eur <- err
		}()
		synctest.Wait()
		start := time.Now()
		mustRate(t, 7)
		if waited := time.Since(start); waited != 0 {
			t.Errorf("USD waited %v for EUR", waited)
		}
		if err := <-eur; err == nil {
			t.Error("EUR: want an error")
		}
	})
}

// silentBody is an answer whose headers come and whose body does not.
type silentBody struct{ ctx context.Context }

func (b silentBody) Read([]byte) (int, error) { <-b.ctx.Done(); return 0, b.ctx.Err() }
func (b silentBody) Close() error             { return nil }

func TestSilentServiceEndsAfterTenSeconds(t *testing.T) {
	for name, f := range map[string]roundTrip{
		"no answer": func(r *http.Request) (*http.Response, error) { return after(r, time.Hour, nil) },
		"no body": func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: silentBody{r.Context()}}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake(t, f)
				start := time.Now()
				_, err := GetRates(context.Background(), "USD")
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("err = %v, want DeadlineExceeded", err)
				}
				if waited := time.Since(start); waited != 10*time.Second {
					t.Errorf("waited %v, want 10s", waited)
				}
			})
		})
	}
}

func TestPanicIsAFailedFetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := fake(t, func(r *http.Request) (*http.Response, error) { panic("boom at " + r.URL.String()) })
		for range 2 {
			_, err := GetRates(context.Background(), "USD")
			if err == nil || !strings.Contains(err.Error(), "boom") {
				t.Errorf("err = %v, want the panic", err)
			}
			if err != nil && strings.Contains(err.Error(), testKey) {
				t.Errorf("the API key is in %q", err)
			}
		}
		if n := calls.Load(); n != 1 {
			t.Errorf("%d fetches, want 1", n)
		}
	})
}

// No error may hold the API key, which is a part of the URL.
func TestUnusableAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"not JSON":      {200, "<html>/v6/" + testKey + "/latest/USD</html>", "invalid character"},
		"error result":  {200, `{"result":"error","error-type":"quota-reached"}`, "quota-reached"},
		"no result":     {200, `{"conversion_rates":{"CNY":7}}`, "result"},
		"no rates":      {200, `{"result":"success"}`, "no rates"},
		"zero rate":     {200, `{"result":"success","conversion_rates":{"USD":1,"CNY":0}}`, "CNY"},
		"negative rate": {200, `{"result":"success","conversion_rates":{"USD":1,"CNY":-7}}`, "CNY"},
		"null rate":     {200, `{"result":"success","conversion_rates":{"USD":1,"CNY":null}}`, "CNY"},
		"refused":       {403, `{"result":"error","error-type":"invalid-key"}`, "403: invalid-key"},
		"error page":    {404, "no page /v6/" + testKey + "/latest/USD", "404"},
		"redirect":      {302, "", "302"},
	} {
		t.Run(name, func(t *testing.T) {
			fake(t, func(*http.Request) (*http.Response, error) {
				resp, err := answer(tc.status, tc.body)
				resp.Header.Set("Location", "https://elsewhere.example/v6/"+testKey+"/latest/USD")
				return resp, err
			})
			rates, err := GetRates(context.Background(), "USD")
			if err == nil || rates != nil {
				t.Fatalf("GetRates = %v, %v; want an error", rates, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q in it", err, tc.want)
			}
			if strings.Contains(err.Error(), testKey) {
				t.Errorf("the API key is in %q", err)
			}
		})
	}
}

// A key pasted with a line end must not come back in the error about the URL.
func TestKeyWithALineEnd(t *testing.T) {
	fake(t, func(*http.Request) (*http.Response, error) {
		return answer(403, `{"result":"error","error-type":"invalid-key"}`)
	})
	viper.Set("exchange_rate.api_key", testKey+"\n")
	_, err := GetRates(context.Background(), "USD")
	if err == nil || strings.Contains(err.Error(), testKey) || !strings.Contains(err.Error(), "invalid-key") {
		t.Errorf("err = %v, want the service's answer without the key", err)
	}
}

func TestKeyIsRequired(t *testing.T) {
	calls := fake(t, func(*http.Request) (*http.Response, error) { return cny(7) })
	viper.Reset()
	_, err := GetRates(context.Background(), "USD")
	if err == nil || err.Error() != "exchange_rate.api_key is required" {
		t.Errorf("err = %v", err)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d fetches, want 0", n)
	}
}

func TestInvalidCurrency(t *testing.T) {
	calls := fake(t, func(*http.Request) (*http.Response, error) { return cny(7) })
	for _, c := range []string{"", "US", "USDX", "U$D", "../x"} {
		if _, err := GetRates(context.Background(), c); err == nil {
			t.Errorf("GetRates(%q): want an error", c)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d fetches, want 0", n)
	}
}
