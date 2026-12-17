# api

The HTTP contract shared by qtoolkit services.

```json
{"code": 0, "data": {}}
{"code": 0, "data": {"items": [], "pagination": {"page": 1, "pageSize": 10, "total": 0}}}
{"code": 422, "message": "invalid argument", "fields": {"title": "required"}}
```

- `api.Bind(c, &req)` reads at most 1 MiB of JSON and checks the `binding` tags. `api.Validate(v)` does only the check.
- `api.OK`, `api.List` and `api.Fail` answer. `api.Answer(c, v, err)` at the end of an endpoint is `Fail` if there is an error, else `OK`.
- A code is an HTTP status, or a status followed by three digits: `api.NewError(403007, "...")` is sent with status 403.
- `Fail` shows the client only an `*api.Error`. Any other error becomes a plain 500; its text goes to `c.Errors` for the request logger.
- `?page` starts at 1. `?pageSize` defaults to 10 and is capped at 100.

No configuration.
