package godaddy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/viper"
)

type godaddyResp struct {
	body []byte
}

func (r *godaddyResp) Sync(container interface{}) error {
	return json.Unmarshal(r.body, &container)
}

func godaddyRequest(method string, path string, data interface{}) (*godaddyResp, error) {
	baseUrl := viper.GetString("godaddy.base_url")
	key := viper.GetString("godaddy.key")
	secret := viper.GetString("godaddy.secret")

	var byt []byte
	if data != nil {
		byt, _ = json.Marshal(data)
	}
	buffer := bytes.NewBuffer(byt)

	url := strings.TrimRight(baseUrl, "/") + path

	req, err := http.NewRequest(method, url, buffer)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", fmt.Sprintf("sso-key %s:%s", key, secret))
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// https://developer.godaddy.com/doc/endpoint/domains#/v1/recordAdd
	if resp.StatusCode == http.StatusOK {
		body, err := io.ReadAll(resp.Body)
		return &godaddyResp{body: body}, err
	}
	return nil, fmt.Errorf("request godaddy err with status:%d", resp.StatusCode)
}

// pathOf joins the values into a path, each as one segment: the request is signed with our key, so a value
// must not reach another endpoint.
func pathOf(format string, values ...string) (string, error) {
	escaped := make([]any, len(values))
	for i, v := range values {
		if v == "" || v == "." || v == ".." {
			return "", fmt.Errorf("godaddy: %q is not a domain or record name", v)
		}
		escaped[i] = url.PathEscape(v)
	}
	return fmt.Sprintf(format, escaped...), nil
}

func DomainAddARecord(domain, name, data string) error {
	path, err := pathOf("/v1/domains/%s/records", domain)
	if err != nil {
		return err
	}
	body := []interface{}{
		map[string]interface{}{
			"data":     data,
			"name":     name,
			"port":     65535,
			"priority": 0,
			"protocol": "string",
			"service":  "string",
			"ttl":      600,
			"type":     "A",
			"weight":   1,
		},
	}
	_, err = godaddyRequest(http.MethodPatch, path, body)
	return err
}

func DomainDelARecord(domain, name string) error {
	path, err := pathOf("/v1/domains/%s/records/A/%s", domain, name)
	if err != nil {
		return err
	}
	_, err = godaddyRequest(http.MethodDelete, path, nil)
	return err
}

func DomainGetARecord(domain, name string) (string, error) {
	path, err := pathOf("/v1/domains/%s/records/A/%s", domain, name)
	if err != nil {
		return "", err
	}
	resp, err := godaddyRequest(http.MethodGet, path, nil)
	if err != nil {
		return "", err
	}
	data := []map[string]interface{}{}
	if err := resp.Sync(&data); err != nil {
		// Without the error of encoding/json, which quotes the answer.
		return "", fmt.Errorf("godaddy: the answer is not a list of records")
	}
	if len(data) == 0 {
		return "", fmt.Errorf("godaddy: %s has no A record %s", domain, name)
	}
	if v, ok := data[0]["data"]; ok {
		return v.(string), nil
	}
	return "", nil
}
