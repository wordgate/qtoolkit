// Package unred creates and deletes short links on an Unred server.
//
//	link, err := unred.CreateLink("/s/abc", "https://example.com", 0)
package unred

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/viper"
)

var httpClient = &http.Client{Timeout: 30 * time.Second}

var (
	clientOnce sync.Once
	endpoint   string // host of the API, without a scheme
	secretKey  string
	initErr    error
)

// CreateLinkResponse is the server's answer to CreateLink.
type CreateLinkResponse struct {
	Success   bool   `json:"success"`
	Subdomain string `json:"subdomain,omitempty"`
	Path      string `json:"path,omitempty"`
	URL       string `json:"url,omitempty"`
	Message   string `json:"message,omitempty"`
}

// DeleteLinkResponse is the server's answer to DeleteLink.
type DeleteLinkResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
}

func initialize() {
	endpoint = strings.TrimSuffix(viper.GetString("unred.api_endpoint"), "/")
	secretKey = viper.GetString("unred.secret_key")
	initErr = nil
	switch {
	case endpoint == "":
		initErr = errors.New("unred.api_endpoint is required")
	case secretKey == "":
		initErr = errors.New("unred.secret_key is required")
	}
}

// send makes a request for path and decodes the answer into result. answered says that result was filled, which
// is so for a refusal too. An error never quotes the answer: errors end up in logs.
func send(method, path string, body []byte, result any, ok ...int) (answered bool, err error) {
	clientOnce.Do(initialize)
	if initErr != nil {
		return false, initErr
	}
	url := "https://" + endpoint + "/" + strings.TrimPrefix(path, "/")
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("unred: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Secret-Key", secretKey)

	resp, err := httpClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("unred: %w", err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, fmt.Errorf("unred: failed to read response: %w", err)
	}
	status := fmt.Sprintf("status=%d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	if json.Unmarshal(answer, result) != nil {
		return false, fmt.Errorf("unred: %s: response is not JSON", status)
	}
	if !slices.Contains(ok, resp.StatusCode) {
		return true, fmt.Errorf("unred: %s", status)
	}
	return true, nil
}

// CreateLink makes path redirect to targetURL until expireAt, a Unix time in seconds; 0 means for ever.
// When the server refuses, the response carries its message.
func CreateLink(path, targetURL string, expireAt int64) (*CreateLinkResponse, error) {
	body, err := json.Marshal(struct {
		TargetURL string `json:"target_url"`
		ExpireAt  int64  `json:"expire_at"`
	}{targetURL, max(expireAt, 0)})
	if err != nil {
		return nil, fmt.Errorf("unred: %w", err)
	}
	result := new(CreateLinkResponse)
	answered, err := send(http.MethodPut, path, body, result, http.StatusOK, http.StatusCreated)
	if !answered {
		return nil, err
	}
	return result, err
}

// DeleteLink removes the link at path.
func DeleteLink(path string) (*DeleteLinkResponse, error) {
	result := new(DeleteLinkResponse)
	answered, err := send(http.MethodDelete, path, nil, result, http.StatusOK)
	if !answered {
		return nil, err
	}
	return result, err
}
