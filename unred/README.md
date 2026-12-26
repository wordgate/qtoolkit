# unred

Creates and deletes short links on an Unred server.

```go
link, err := unred.CreateLink("/s/abc", "https://example.com", expireAt) // expireAt: Unix seconds, 0 for ever
if err != nil {
    return err // names the HTTP status
}
if !link.Success {
    return fmt.Errorf("unred: %s", link.Message)
}
fmt.Println(link.URL)

_, err = unred.DeleteLink("/s/abc")
```

Both keys in [unred_config.yml](unred_config.yml) are required. Requests go over https and time out after 30 seconds.
A redirect is not followed and is an error, so the secret key only reaches the configured host.

The path is taken literally: `?`, `#` and `%` are part of it, so do not escape it yourself. Paths with a `.` or `..`
segment or a control character are refused.
