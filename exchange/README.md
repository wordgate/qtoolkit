# exchange

Currency conversion rates from [ExchangeRate-API](https://www.exchangerate-api.com/), cached in the process.

```yaml
exchange_rate:
  api_key: "YOUR_EXCHANGE_RATE_API_KEY" # required, the only key
```

```go
rates, err := exchange.GetRates(ctx, "USD")
switch {
case errors.Is(err, exchange.ErrStale):
	// No newer rates to be had: rates holds the last good ones, older than an hour.
	// err wraps the cause too. Use them or not, as the case needs.
case err != nil:
	return err // no rates at all
}
cny := rates["CNY"] // what one USD costs
```

`GetRates` and `ErrStale` are the whole API. The map belongs to the caller.

## What a caller can rely on

- Rates younger than an hour come at once, without a request.
- Otherwise one request per currency runs, however many callers wait. It ends after 10 s at the latest, and no caller
  can cancel it: a caller whose `ctx` ends leaves alone.
- If the request fails or `ctx` ends first, the last good rates come with `ErrStale`. Without any, only the cause does.
- For one minute after a failed request no new one is made; callers get the same answer at once.
- A failed request is also: a status other than 200 (redirects are not followed), an answer that is not JSON, whose
  `result` is not `success`, or without rates, and a single rate that is not positive.
- The API key is in no error.

A missing key and an invalid currency code are errors without a request.

## Tests

The tests use a fake service and the clock of `testing/synctest`. The protocol between the callers and the shared request
is modelled in `spec/RateFetch.tla`; change the model with the code.

To run a real program against a fake service, set its address when linking:

```bash
go build -ldflags "-X github.com/wordgate/qtoolkit/exchange.baseURL=http://127.0.0.1:8080" ./cmd/...
```
