# util

The few helpers several services share.

```go
util.SetConfigFile("config.yml") // read the config into viper, or panic
util.IsDev()                     // the is_dev key
```

The only key is `is_dev`; see `util_config.yml`.

## Invite codes

```go
enc, err := util.NewNumEncoder(6, seed, false) // length, seed, case sensitive
code, err := enc.Encode(id)
id, err := enc.Decode(code)
```

- The seed and the settings choose the codes. Once codes are issued, never change them.
- Length: 1 to 12 without case (32 characters, without `0`, `1`, `I`, `O`), 1 to 11 with case (55 characters). Ids go
  up to `32^length - 1` or `55^length - 1`: 1,073,741,823 for 6 without case.
- `Decode` returns an error for another length or a character outside the alphabet. Without case, lower case is
  accepted. Spaces are not trimmed.
- There is no checksum: a typo inside the alphabet gives another id.

## The rest

| Function | What it does |
|---|---|
| `DbIsDuplicatedErr(err)` | a broken unique key: gorm's `ErrDuplicatedKey` or MySQL error 1062 |
| `DbIsNotFoundErr(err)` | gorm's `ErrRecordNotFound` |
| `Filter(s, test)`, `Map(s, get)` | slice helpers |
| `GenerateUUID()` | a random UUID |
| `SecretEmail(email)` | `david@example.com` → `da***@example.com`; a name of one or two characters → `***@…`; a string without exactly one `@` is unchanged |
| `ImageToJpeg(ctx, bytes)` | JPEG, PNG or WebP to JPEG; a JPEG is returned as it is, transparency becomes white, over 40 megapixels (read from the header) is an error |
