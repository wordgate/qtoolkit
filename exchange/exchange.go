// Package exchange returns currency conversion rates from ExchangeRate-API, cached for one hour.
//
//	rates, err := exchange.GetRates(ctx, "USD")
//	switch {
//	case errors.Is(err, exchange.ErrStale):
//		// The service did not answer; rates holds the last good ones, older than an hour.
//	case err != nil:
//		return err // no rates
//	}
//	cny := rates["CNY"] // what one USD costs
//
// The only key is exchange_rate.api_key, see exchange_config.yml.
package exchange

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/spf13/viper"
)

// ErrStale is in the error that comes with rates older than an hour, next to the reason why there
// are no newer ones.
var ErrStale = errors.New("exchange rates are stale")

const (
	cacheTime  = time.Hour
	fetchLimit = 10 * time.Second
	backOff    = time.Minute // one failure must not cost every caller fetchLimit, nor use up the quota
)

// baseURL is a variable so that a program can be linked against a fake service:
// go build -ldflags "-X github.com/wordgate/qtoolkit/exchange.baseURL=http://127.0.0.1:8080"
var baseURL = "https://v6.exchangerate-api.com"

// transport is used without an http.Client: a client follows redirects and puts the URL, which holds
// the API key, into its errors.
var transport = http.DefaultTransport

var apiKey = sync.OnceValues(readKey)

func readKey() (string, error) {
	key := viper.GetString("exchange_rate.api_key")
	if key == "" {
		return "", errors.New("exchange_rate.api_key is required")
	}
	return key, nil
}

// entry is what is known about one currency. The maps in it are never changed, only replaced.
type entry struct {
	rates     map[string]float64 // the last good ones, nil before the first
	fetchedAt time.Time
	err       error // of the last fetch, nil if it was good
	failedAt  time.Time
	running   *call // nil if no fetch is running
}

// call is one fetch. rates and err are set before done is closed.
type call struct {
	done  chan struct{}
	rates map[string]float64
	err   error
}

var (
	mu      sync.Mutex // guards entries and what they hold; never held during a fetch
	entries = map[string]*entry{}
)

// GetRates returns what one unit of currency (a three-letter code) costs in every other currency.
//
// Rates younger than an hour are returned at once. Otherwise the caller waits, until ctx ends, for a
// fetch that all callers share and none can cancel. If it fails or ctx ends first, the last good rates
// come with an error that wraps ErrStale and the cause; without such rates there is only the cause.
// For a minute after a failed fetch callers get that answer at once.
//
// The map belongs to the caller.
func GetRates(ctx context.Context, currency string) (map[string]float64, error) {
	key, err := apiKey()
	if err != nil {
		return nil, err
	}
	currency = strings.ToUpper(currency)
	if !isCurrencyCode(currency) {
		return nil, fmt.Errorf("exchange: invalid currency code %q", currency)
	}

	mu.Lock()
	e := entries[currency]
	if e == nil {
		e = &entry{}
		entries[currency] = e
	}
	last := e.rates
	if last != nil && time.Since(e.fetchedAt) < cacheTime {
		mu.Unlock()
		return maps.Clone(last), nil
	}
	if e.running == nil {
		if e.err != nil && time.Since(e.failedAt) < backOff {
			err := e.err
			mu.Unlock()
			return stale(last, err)
		}
		e.running = &call{done: make(chan struct{})}
		go e.refresh(e.running, key, currency)
	}
	c := e.running
	mu.Unlock()

	select {
	case <-c.done:
		if c.err != nil {
			return stale(last, c.err)
		}
		return maps.Clone(c.rates), nil
	case <-ctx.Done():
		return stale(last, ctx.Err())
	}
}

// stale is the answer when there are no fresh rates because of cause.
func stale(last map[string]float64, cause error) (map[string]float64, error) {
	if last == nil {
		return nil, cause
	}
	return maps.Clone(last), fmt.Errorf("%w: %w", ErrStale, cause)
}

// refresh runs the fetch c and records how it ended. Its context is not the one of a caller: the
// others wait for it too.
func (e *entry) refresh(c *call, key, currency string) {
	ctx, cancel := context.WithTimeout(context.Background(), fetchLimit)
	defer cancel()
	c.rates, c.err = fetch(ctx, key, currency)

	mu.Lock()
	defer mu.Unlock()
	if c.err == nil {
		e.rates, e.fetchedAt = c.rates, time.Now()
	} else {
		e.failedAt = time.Now()
	}
	e.err = c.err
	e.running = nil
	close(c.done)
}

func fetch(ctx context.Context, key, currency string) (rates map[string]float64, err error) {
	key = url.PathEscape(key)
	// A panic in this goroutine would end the program, and without it callers would wait for ever.
	defer func() {
		if p := recover(); p != nil {
			rates, err = nil, fmt.Errorf("exchange: panic: %s", strings.ReplaceAll(fmt.Sprint(p), key, "***"))
		}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v6/"+key+"/latest/"+currency, nil)
	if err != nil {
		return nil, errors.New("exchange: the address of the service is not a URL") // err holds the key
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("exchange: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("exchange: read the answer: %w", err)
	}

	// Errors do not quote the body: an error page can repeat the URL and with it the key.
	var answer struct {
		Result    string             `json:"result"`
		ErrorType string             `json:"error-type"`
		Rates     map[string]float64 `json:"conversion_rates"`
	}
	decodeErr := json.Unmarshal(body, &answer)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("exchange: HTTP %d: %s", resp.StatusCode, answer.ErrorType)
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("exchange: decode the answer: %w", decodeErr)
	}
	if answer.Result != "success" {
		return nil, fmt.Errorf("exchange: result is not success: %s", answer.ErrorType)
	}
	if len(answer.Rates) == 0 {
		return nil, errors.New("exchange: the answer has no rates")
	}
	for code, rate := range answer.Rates {
		if rate <= 0 {
			return nil, fmt.Errorf("exchange: the rate of %s is %v", code, rate)
		}
	}
	return answer.Rates, nil
}

// isCurrencyCode also limits the cache to 26^3 entries and keeps other characters out of the URL.
func isCurrencyCode(s string) bool {
	return len(s) == 3 && strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == ""
}
