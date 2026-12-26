# log

JSON log lines on `log/slog`, each with the id of the request it belongs to, and a request log for gin that masks
secrets.

```go
log.Infof(ctx, "order %d paid", id)
log.WithFields(ctx, map[string]any{"order": id}).Warn("paid twice")
log.Fatalf(ctx, "no database: %v", err) // logs, then exits with code 1
```

```text
{"time":"2026-12-26 06:36:47.570","level":"warning","msg":"paid twice","reqId":"dcnp7l84q4a9ebda5b40","order":7}
```

Levels are `debug`, `info`, `warning`, `error` and `fatal`; the time is local. `log_config.yml` describes the
configuration, which is read at the first call. What gin itself writes goes into the same log.

## Request id

`RequestId(ctx)` gives each request an id, kept in the gin context under `CTX_REQUEST_ID`. Pass the gin context, or one
derived from it. `c.Request.Context()` alone does not know the request: the id is `background`, as outside a request.

Gin reuses its contexts. Work that goes on after the answer must use `c.Copy()`, or it may log the id of another request.

## Request log

```go
router.Use(log.MiddlewareRequestLog(true)) // true: with the body of JSON answers
```

One line per request, after the answer; a status from 500 is an error, from 400 a warning. `request` holds `path` (the
route, not the URL), `method`, `params`, and except for GET `contentType` and `body`; `response` holds `contentType`,
`status`, `size`, `body` and, for a redirect, `location`.

- **Secrets are `***`.** A secret is the value of a key that contains `password`, `passwd`, `secret`, `token`,
  `authorization`, `accesskey`, `apikey`, `credential` or `privatekey`; case, `_` and `-` do not count. This holds for
  JSON at any depth, form values, the query, path parameters, the `location`, and JSON or a URL inside a string. In a URL,
  `key=value` text or JSON between words, nothing after the first secret is logged: `/cb?state=1&token=***`.
- **Everything else is logged as it is**: a secret under another name (`code`, `key`, `sign`), in words (`the password
  is x`), in a JSON key, or in a message of yours. Leave the middleware off routes with such data.
- **Sizes instead of text**, `<70000 bytes omitted>`: a body over 64 KB, which is not held in memory either; a query, path
  parameter or `location` over 64 KB; a body that is not what its content type says; in a string, JSON that cannot be read
  or is nested more than 5 levels deep, if it may hold a secret.
- Request bodies are logged for POST, PUT and PATCH, as JSON objects or forms. For another type, multipart too, `body`
  has only the query.

## Tests

`log.SetOutput(&buf)` sends all lines to a writer of the test.
