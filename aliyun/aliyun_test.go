package aliyun

import (
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"github.com/aliyun/alibaba-cloud-sdk-go/sdk/endpoints"
	"github.com/aliyun/alibaba-cloud-sdk-go/services/cms"
	"github.com/aliyun/alibaba-cloud-sdk-go/services/ecs"
	"github.com/spf13/viper"
)

// received holds the parameters of the requests that reached the fake over TLS. A request over plain
// http is answered with 400 by the server itself, so the caller sees an error.
var received []url.Values

func TestMain(m *testing.M) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		received = append(received, r.Form)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"Code":"200","Success":true,"Datapoints":"[]",
			"Regions":{"Region":[{"RegionId":"test-region"}]},
			"Instances":{"Instance":[{"InstanceId":"i-1"}]}}`))
	}))

	// The SDK builds its own transport, so the fake's certificate has to be a system root.
	// Set before the first TLS connection: Go reads the roots once (Linux).
	cert, err := os.CreateTemp("", "cert*.pem")
	if err != nil {
		panic(err)
	}
	pem.Encode(cert, &pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	cert.Close()
	os.Setenv("SSL_CERT_FILE", cert.Name())
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		os.Unsetenv(name)
	}

	for _, product := range []string{"Ecs", "Cms"} {
		endpoints.AddEndpointMapping("test-region", product, server.Listener.Addr().String())
	}
	viper.Set("aliyun.ecs.default.region", "test-region")
	viper.Set("aliyun.ecs.default.access_key", "key")
	viper.Set("aliyun.ecs.default.secret", "secret")

	code := m.Run()
	server.Close()
	os.Remove(cert.Name())
	os.Exit(code)
}

func TestClientsUseHTTPS(t *testing.T) {
	calls := map[string]func() error{
		"ClientGet": func() error {
			_, err := ClientGet("default").DescribeRegions(ecs.CreateDescribeRegionsRequest())
			return err
		},
		"ClientGetDefault": func() error {
			_, err := ClientGetDefault().DescribeRegions(ecs.CreateDescribeRegionsRequest())
			return err
		},
		"CmsClient": func() error {
			_, err := CmsClient("aliyun.ecs.default").DescribeMetricLast(cms.CreateDescribeMetricLastRequest())
			return err
		},
		"Regions": func() error {
			_, err := Regions("default")
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			if err := call(); err != nil {
				t.Errorf("not received over https: %v", err)
			}
		})
	}
}

const quotedID = `i-1","x":"y`

func TestDetailEncodesInstanceID(t *testing.T) {
	received = nil
	if _, err := Detail("default", quotedID); err != nil {
		t.Fatal(err)
	}

	sent := received[len(received)-1].Get("InstanceIds")
	var ids []string
	if err := json.Unmarshal([]byte(sent), &ids); err != nil || len(ids) != 1 || ids[0] != quotedID {
		t.Errorf("InstanceIds = %s, want the one id %q", sent, quotedID)
	}
}

func TestMetricsEncodesInstanceID(t *testing.T) {
	received = nil
	if _, err := Metrics("default", quotedID, "cpu_total", "60", "", ""); err != nil {
		t.Fatal(err)
	}

	sent := received[len(received)-1].Get("Dimensions")
	var dimensions []map[string]string
	if err := json.Unmarshal([]byte(sent), &dimensions); err != nil ||
		len(dimensions) != 1 || len(dimensions[0]) != 1 || dimensions[0]["instanceId"] != quotedID {
		t.Errorf("Dimensions = %s, want only instanceId %q", sent, quotedID)
	}
}
