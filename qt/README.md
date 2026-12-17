# qt

Generates a `crud` resource: model, resource, hooks, actions, factory and contract test.
It writes each file once and never overwrites one.

```bash
qt make api Course title:string:required,max=200 credits:int level:string:oneof=a|b,default=a \
  --action publish [--dir internal] [--dry-run]
```

Run it in the repository root. Files go to `<dir>/<name>/` (`dir` defaults to `internal`);
a path that leaves the repository, by `..`, an absolute path or a symlink, is an error and
nothing is written. A file that exists is reported as `exists` and left alone.

## Fields

`name:type[:rule,...]`. Types: `string text int int64 bool time json`.
Rules: `required max=N min=N oneof=a|b default=x unique index filter create readonly`.

- A field is writable by clients (`crud:"write"`); `create` makes it writable on create only,
  `readonly` not at all. Rules become `binding` tags.
- `required` on anything but a string, a non-zero `default` on `int`, `int64` or `bool`, and every
  `time` field make the Go type a pointer, so that `0`, `false` and "absent" differ.
- `default` and `oneof` values may hold only letters, digits and `_ . -`.
- Money is `int64` in the smallest unit.

`--tenant` and `--from-table` are not available yet.
