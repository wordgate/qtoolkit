# qt ts: TypeScript types and calls from the Go endpoints

Taskboard #11. Decided by the owner on 2026-12-18 after measuring five candidates; the others (api.Handle,
actions with parameters, lists with related rows, many-to-many) are not built now.

## Why

A front end that writes the server's types by hand drifts from them. Measured on 2026-12-18 by comparing every
typed call of a front end with the Go answer it reads:

| Front end | Endpoints whose hand-written answer type is wrong |
|---|---|
| platform `web` (on the kit) | 0 of 19 |
| k2app `web` | 13 of 157 |
| k2app `webapp` | 12 of 42 |
| k2app `sites/overleap` | 0 of 8 |
| nextpay `web` | 11 of 53 |

Two of them show wrong data, found by reading the code: k2app's cloud server page reads `memoryMB`, Go sends
`memoryMb`; nextpay's subscription list reads `autoRenew`, which the answer never has. k2app fixed one of the same
class on 2026-12-10 (`token` vs `accessToken`). platform says in `web/packages/api/src/api.ts` that it writes them by
hand until the server exports them.

A prototype moved platform's pages to the generated file in a copy: `api.ts` went from 78 to 8 hand-written lines
(sign-in and sign-out), 22 page lines changed, three local Go types got a name, and `pnpm run types` passed. Each
planted Go change (a renamed field, a changed type, a changed enum, a renamed body field, a renamed field of a local
type) failed the type check, except a renamed field that a page reads only through an Ant Design `dataIndex` string.

## What

```bash
qt ts [packages]  # default ./... ; run in the module root
```

writes to stdout one TypeScript file: the types and one call per route. The front end keeps it in the repository
and its check regenerates it and fails on a difference.

```ts
// Written by qt ts from the Go code. Do not edit.
import { request } from './client'

export interface Page<T> { items: T[]; pagination: { page: number; pageSize: number; total: number } }
export interface PageQuery { page: number; pageSize: number }
export type Role = 'owner' | 'admin' | 'member'
export type Member = { id: string; name: string; role: Role }

export const server = {
  listMembers: (space: string, q: PageQuery) => request<Page<Member>>('GET', `/spaces/${encodeURIComponent(space)}/members?page=${q.page}&pageSize=${q.pageSize}`),
  patchMe: (v: { name?: string }) => request<Account>('PATCH', `/me`, v),
}
```

The front end provides `request<T>(method, path, body?): Promise<T>` in `./client`: it adds the base path, sends
the JSON, and returns the `data` of the envelope.

### What it reads

The packages are loaded and type-checked from source (`golang.org/x/tools/go/packages`); a package that does not
compile is an error. A route is a call of `GET POST PUT PATCH DELETE` on a gin router whose last argument is a
function of the loaded packages. Its path is the group prefixes plus its own, followed through variables,
parameters and struct fields. The call is named after the handler.

In the handler, and in the functions of the loaded packages it passes its `*gin.Context` to:

- `api.Bind(c, &v)`: the body is the type of `v`;
- `api.OK(c, x)`, `api.Answer(c, x, err)`: the answer is the type of `x`; a `gin.H` literal has the types of its
  values; `nil` is `null`;
- `api.List(c, items, p)`: the answer is `Page<item>`;
- `api.PageFrom(c)`: the call takes a `PageQuery`.

### Types

- Struct fields follow `encoding/json`: the `json` name or the field name, `-` and unexported fields left out,
  embedded structs (also through a pointer) flattened.
- An answer field with `omitempty`/`omitzero` is optional, a pointer is `| null`. A body field is optional unless
  its `binding` has `required`. A body type is written inline, never declared, so a struct used as both body and
  answer keeps the optional fields of each.
- Package-level named structs and string types are declared under their Go name with the first letter upper-cased (an instance of a generic type is inline);
  a string type with constants is the union of them. Local and anonymous structs are inline.
- `time.Time` and `[]byte` are `string`, numbers `number`, maps `Record<string, V>`. Interfaces and types with their
  own `MarshalJSON` or `MarshalText` are `unknown`, which TypeScript does not let a page read without a check.

### Errors

The command writes nothing and names the place (`file:line`) when it cannot be right:

- a route's handler answers with none of `api.OK`, `api.Answer`, `api.List`, or with two different types;
- a GET binds a body (fetch cannot send one);
- the handler is a function literal (no name for the call), or the path is not a constant;
- two routes have one handler (the call would have two names), or two Go types get the same TypeScript name;
- a struct written inline (a body, a local type, an instance of a generic type) holds itself;
- a `crud.Resource` is mounted: resources are not supported yet. Add them when a service first mounts one.

A handler made by a call (`kit.PasswordLogin(...)`, `ready(d)`) and the routes a kit registers itself are not
seen; the front end writes those calls by hand.

## Not done

- Query parameters other than the page, and the form of `api.Fail` errors (the client's `ApiError` has them).
- `binding` rules other than `required` (`max`, `oneof`) are not types.
- A nil slice or map is sent as `null`; the type says array or record. Typing every one `| null` would make every
  page check it; the service answers with an empty one instead.

## Tests

`qt/ts/testdata/svc` is a small service module on gin and `api` (replaced by the repository's `api`); the test
loads it with `GOWORK=off` and compares the output with `want.ts`. Each error has a package of its own under
`testdata/svc/bad/` and a test that expects its message. The real check is platform: generate, replace its
hand-written types, run `pnpm run types`.
