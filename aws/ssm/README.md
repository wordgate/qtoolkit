# aws/ssm

Reads a parameter from AWS SSM Parameter Store, decrypted if it is a SecureString.

```go
value, err := ssm.GetParameter("/app/secret_key")
```

A request that takes more than 30 seconds fails.

The keys are in [ssm_config.yml](ssm_config.yml). The IAM identity needs `ssm:GetParameter`, and `kms:Decrypt` for a
SecureString under a key of your own.
