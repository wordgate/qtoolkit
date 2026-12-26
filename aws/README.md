# AWS Module

AWS services integration for WordGate qtoolkit with automatic configuration loading.

## 架构升级 (v1.0)

所有 AWS 子模块已升级到自动配置加载模式：
- ✅ **自动配置加载** - 无需调用 `SetConfig()`，自动从 viper 读取
- ✅ **级联配置回退** - 服务配置自动回退到全局 AWS 配置
- ✅ **多区域支持** - 每个服务可使用不同的 AWS 区域
- ✅ **IAM 角色支持** - EC2 上使用 IMDS 获取凭证
- ✅ **按服务凭证** - 每个服务可覆盖全局凭证

## 子模块

- **s3/** - uploads to S3 ([README](s3/README.md))
- **ssm/** - reads SSM parameters ([README](ssm/README.md))
- **sqs/** - Simple Queue Service (消息队列)
- **ec2/** - EC2 实例管理

## 配置结构

所有 AWS 服务使用统一的级联配置结构：

```yaml
aws:
  # 全局 AWS 凭证（所有服务的默认值）
  access_key: "YOUR_AWS_ACCESS_KEY"
  secret_key: "YOUR_AWS_SECRET_KEY"
  region: "us-west-2"
  use_imds: false  # EC2 IAM 角色设为 true

  # S3: bucket and url_prefix are required, the rest overrides the global keys
  s3:
    bucket: "my-bucket"
    url_prefix: "https://my-bucket.s3.us-west-2.amazonaws.com"
    # region: "us-west-2"  # Optional: override the global region

  # SQS 配置
  sqs:
    # 按队列配置
    queues:
      notifications:
        region: "us-east-1"
      background-jobs:
        region: "us-west-2"
```

### 配置优先级

每个服务遵循以下回退链：

1. **服务特定配置** (如 `aws.s3.region`)
2. **全局 AWS 配置** (如 `aws.region`)

对于 SQS 队列：

1. **队列特定配置** (如 `aws.sqs.queues.notifications.region`)
2. **SQS 服务配置** (如 `aws.sqs.region`)
3. **全局 AWS 配置** (如 `aws.region`)

## 使用示例

### S3 upload

```go
url, err := s3.UploadBytes("path/to/file.jpg", data) // url_prefix + "/" + key
```

### SSM parameter

```go
value, err := ssm.GetParameter("/app/secret_key")
```

### SQS 消息队列

```go
import (
    "github.com/wordgate/qtoolkit/aws/sqs"
)

func main() {
    // 获取队列客户端（配置自动从 aws.sqs.queues.notifications 加载）
    client, err := sqs.Get("notifications")
    if err != nil {
        panic(err)
    }

    // 发送消息
    err = client.Send("user.registered", map[string]interface{}{
        "user_id": 123,
        "email": "user@example.com",
    })

    // 消费消息
    client.Consume(func(msg sqs.Message) error {
        fmt.Printf("Received: %s\n", msg.Action)
        return nil  // 返回 error 会触发重试
    })
}
```

## 安全最佳实践

1. **永不提交凭证** - 配置文件使用占位符
2. **使用环境变量** - 设置 `AWS_ACCESS_KEY_ID` 和 `AWS_SECRET_ACCESS_KEY`
3. **EC2 使用 IAM 角色** - 设置 `use_imds: true`，无需凭证
4. **定期轮换凭证**
5. **使用最小权限 IAM 策略**

## EC2 IMDS 支持

在 EC2 实例上运行时使用 IAM 角色：

```yaml
aws:
  use_imds: true  # 使用实例元数据服务
  region: "us-west-2"  # 仍需指定区域
  # 不需要 access_key 和 secret_key！
```

所有服务将自动使用 EC2 实例的 IAM 角色凭证。

## 开发

```bash
# 编译所有子模块
cd aws
go build ./...

# 运行测试
go test ./...

# 更新依赖
go mod tidy
```

## 模块文档

- [S3 README](s3/README.md)
- [SSM README](ssm/README.md)
- [SQS Module README](sqs/README.md) - 消息队列服务
- [AWS Configuration Template](aws_config.yml) - 完整配置示例

## 完成的工作总结

### ✅ v1.0 架构升级
1. **自动配置** - 所有模块支持 viper 自动加载
2. **级联回退** - 服务配置 → 全局配置的三级回退
3. **独立模块** - 每个 AWS 服务独立的 go.mod
4. **统一配置** - aws_config.yml 完整示例

### ✅ 已实现的模块
- **aws/s3** - S3 uploads
- **aws/ssm** - SSM parameters
- **aws/sqs** - SQS 队列服务
- **aws/ec2** - EC2 实例管理
