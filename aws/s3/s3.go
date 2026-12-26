// Package s3 uploads files to Amazon S3 and returns the address they are served from.
//
//	url, err := s3.UploadBytes("users/1/avatar.jpeg", data)
package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/viper"
)

// Without a limit a stalled endpoint holds the caller's request for good.
var uploadTimeout = 5 * time.Minute

var (
	globalClient *s3.Client
	bucket       string
	urlPrefix    string
	clientOnce   sync.Once
	initErr      error
)

// setting reads aws.s3.<key>, then aws.<key>.
func setting(key string) string {
	if v := viper.GetString("aws.s3." + key); v != "" {
		return v
	}
	return viper.GetString("aws." + key)
}

func initialize() {
	bucket = viper.GetString("aws.s3.bucket")
	if bucket == "" {
		initErr = errors.New("aws.s3.bucket is required")
		return
	}
	// Without it the address returned would be a path, which callers would store.
	urlPrefix = strings.TrimRight(viper.GetString("aws.s3.url_prefix"), "/")
	if urlPrefix == "" {
		initErr = errors.New("aws.s3.url_prefix is required")
		return
	}
	region := setting("region")
	if region == "" {
		initErr = errors.New("aws.s3.region is required (or aws.region)")
		return
	}
	options := []func(*config.LoadOptions) error{config.WithRegion(region)}

	useIMDS := viper.GetBool("aws.use_imds")
	if viper.IsSet("aws.s3.use_imds") {
		useIMDS = viper.GetBool("aws.s3.use_imds")
	}
	if !useIMDS {
		accessKey, secretKey := setting("access_key"), setting("secret_key")
		if accessKey == "" {
			initErr = errors.New("aws.s3.access_key is required (or aws.access_key) unless use_imds is true")
			return
		}
		if secretKey == "" {
			initErr = errors.New("aws.s3.secret_key is required (or aws.secret_key) unless use_imds is true")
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
	globalClient = s3.NewFromConfig(awsCfg)
}

// Upload stores body under objKey and returns its address under aws.s3.url_prefix. It gives up after 5 minutes.
func Upload(objKey string, body io.Reader) (string, error) {
	clientOnce.Do(initialize)
	if initErr != nil {
		return "", initErr
	}
	objKey = strings.TrimLeft(objKey, "/")

	ctx, cancel := context.WithTimeout(context.Background(), uploadTimeout)
	defer cancel()
	_, err := globalClient.PutObject(ctx, &s3.PutObjectInput{
		Bucket: awsv2.String(bucket),
		Key:    awsv2.String(objKey),
		Body:   body,
	})
	if err != nil {
		return "", err
	}
	return urlPrefix + "/" + objKey, nil
}

// UploadBytes is Upload for data in memory.
func UploadBytes(objKey string, data []byte) (string, error) {
	return Upload(objKey, bytes.NewReader(data))
}
