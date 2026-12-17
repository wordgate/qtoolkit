# Typed endpoints: `api.Handle` and actions with input

Status: proposal, not approved. After the first release of the kits.

## Why

`crud` covers list, get, create, update and delete. In k2app (`f4d132704`) about 370 routes exist; 51 end in `/:id`,
78 are a verb on one row. The rest are flows, statistics and lists that are written by hand, and each repeats the same
steps: read the input, validate it, answer errors, wrap the result. This is what a model writes again for each endpoint,
and where one gets forgotten.

## `api.Handle`

```go
func Handle[In, Out any](f func(ctx context.Context, in In) (Out, error)) gin.HandlerFunc
```

```go
type RefundInput struct {
	OrderID uint64 `path:"id" json:"-"`
	Amount  int64  `json:"amount" binding:"required,min=1"`
	Reason  string `json:"reason" binding:"max=200"`
}

r.POST("/orders/:id/refund", api.Handle(refund))

func refund(ctx context.Context, in RefundInput) (Refund, error) { ... }
```

- A field comes from exactly one place: `path:"id"`, `query:"from"`, or else the JSON body. A field with `path` or
  `query` must have `json:"-"`, so that a body cannot set it. `Handle` panics at startup when this is broken, when a type
  cannot be read from text, or when an exported field has no tag at all.
- The body is read only if a field comes from it, with the limits of `api.Bind`. An unknown key is a 422, as in `crud`.
  `binding` rules are checked once, when all fields are set.
- The result goes through `api.OK`, an error through `api.Fail`. Nothing else is new for the client.
- The user and the tenant are in `ctx` already (`auth.From`, `tenant.From`). Permissions stay middleware on the route.
- The function has no Gin in it, so a test calls it directly.

Not covered, and still ordinary Gin handlers: files, streams, redirects, webhooks that verify the raw body, and routes
that set cookies. There is no option for them.

Gin's own `ShouldBindUri` and `ShouldBindQuery` are not used: each runs the rules on the half-filled struct, and a field
without a tag is filled from a parameter with the name of the Go field, so `?Amount=1` would get past `json` names.

## Actions with input

```go
var Resource = crud.New[Order]().Action("cancel", cancel).ActionIn("refund", crud.In(refund))

func refund(ctx context.Context, tx *gorm.DB, row *Order, in RefundInput) error { ... }
```

The input is the JSON body, read and validated before the row is locked. The rest is as for `Action`: scope, lock, save
and roll back. `crud.In` exists because a Go method cannot have type parameters of its own.

Use an action when the request changes one row of a resource, and `api.Handle` for everything else.

## Left for later, decided by the pilot

- Related rows in lists (`With("Author")`, loaded in one query per relation).
- TypeScript types and calls for the front end, read from the `Handle` functions in the source. No registry at run time.

## Pilot

Three groups of real endpoints, written once by hand as today and once on the kits, by the same model from the same
description: a CRUD resource, a list with related rows, a flow with a transaction. Compare lines written by hand, tokens,
whether the tests pass at the first attempt, and the indexes used. What does not help is not built.
