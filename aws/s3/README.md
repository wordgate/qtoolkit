# aws/s3

Uploads a file to Amazon S3 and returns the address it is served from.

```go
url, err := s3.Upload("users/1/report.pdf", reader)
url, err := s3.UploadBytes("users/1/avatar.jpeg", data)
```

`url` is `aws.s3.url_prefix` + `/` + the key. An upload that takes more than 5 minutes fails.

The keys are in [s3_config.yml](s3_config.yml). `aws.s3.bucket` and `aws.s3.url_prefix` are required.
