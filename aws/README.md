# aws

One module per AWS service; a service imports only the ones it uses.

| Module | What it does |
|---|---|
| [`s3`](s3/README.md) | uploads a file and returns its address |
| [`ssm`](ssm/README.md) | reads a parameter from Parameter Store |
| [`sqs`](sqs/README.md) | sends and consumes messages |
| `ec2` | creates and terminates instances, gives them addresses, runs commands on them |
| `cloudwatch` | a logrus hook that sends lines to CloudWatch Logs; it does not work with `qtoolkit/log`, which uses slog |

## Configuration

[`aws_config.yml`](aws_config.yml) describes the keys. `s3`, `ssm`, `sqs` and `ec2` read `region`, `access_key`,
`secret_key` and `use_imds` from `aws.<service>.*` first, then from `aws.*`; a queue reads
`aws.sqs.queues.<name>.*` before both. `cloudwatch` has its own template, `cloudwatch/cloudwatch_config.yml`.

Without `use_imds: true` the two keys must be in the configuration: the `AWS_ACCESS_KEY_ID` and
`AWS_SECRET_ACCESS_KEY` variables are not read. On EC2 set `use_imds: true` and leave the keys out: the instance's role
is used.
