// Package ssm reads parameters from AWS SSM Parameter Store.
//
//	key, err := ssm.GetParameter("/app/secret_key")
package ssm

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/spf13/viper"
)

// Without a limit a stalled endpoint keeps a service from starting.
var getTimeout = 30 * time.Second

var (
	globalClient *ssm.Client
	clientOnce   sync.Once
	initErr      error
)

// setting reads aws.ssm.<key>, then aws.<key>.
func setting(key string) string {
	if v := viper.GetString("aws.ssm." + key); v != "" {
		return v
	}
	return viper.GetString("aws." + key)
}

func initialize() {
	region := setting("region")
	if region == "" {
		initErr = errors.New("aws.ssm.region is required (or aws.region)")
		return
	}
	options := []func(*config.LoadOptions) error{config.WithRegion(region)}

	useIMDS := viper.GetBool("aws.use_imds")
	if viper.IsSet("aws.ssm.use_imds") {
		useIMDS = viper.GetBool("aws.ssm.use_imds")
	}
	if !useIMDS {
		accessKey, secretKey := setting("access_key"), setting("secret_key")
		if accessKey == "" {
			initErr = errors.New("aws.ssm.access_key is required (or aws.access_key) unless use_imds is true")
			return
		}
		if secretKey == "" {
			initErr = errors.New("aws.ssm.secret_key is required (or aws.secret_key) unless use_imds is true")
			return
		}
		options = append(options, config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")))
	}

	awsCfg, err := config.LoadDefaultConfig(context.Background(), options...)
	if err != nil {
		initErr = fmt.Errorf("failed to load AWS config: %w", err)
		return
	}
	globalClient = ssm.NewFromConfig(awsCfg)
}

// GetParameter returns the value of a parameter, decrypted if it is a SecureString. It gives up after 30 seconds.
func GetParameter(name string) (string, error) {
	clientOnce.Do(initialize)
	if initErr != nil {
		return "", initErr
	}

	ctx, cancel := context.WithTimeout(context.Background(), getTimeout)
	defer cancel()
	result, err := globalClient.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           awsv2.String(name),
		WithDecryption: awsv2.Bool(true),
	})
	if err != nil {
		return "", fmt.Errorf("failed to get SSM parameter %s: %w", name, err)
	}
	if result.Parameter == nil || result.Parameter.Value == nil {
		return "", fmt.Errorf("SSM parameter %s is empty", name)
	}
	return *result.Parameter.Value, nil
}
