package sqs

import (
	"crypto/md5"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

// fakeQueue speaks the SQS JSON protocol: it hands out bodies one by one and counts what comes back.
type fakeQueue struct {
	bodies   []string
	failSend bool
	sent     int
	delay    float64
	deleted  int
}

func (q *fakeQueue) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	json.NewDecoder(r.Body).Decode(&in)
	// The SDK rejects an answer whose checksum does not match.
	sum := func(s string) string { return fmt.Sprintf("%x", md5.Sum([]byte(s))) }
	out := map[string]any{}
	switch r.Header.Get("X-Amz-Target") {
	case "AmazonSQS.ReceiveMessage":
		body := q.bodies[0]
		q.bodies = q.bodies[1:]
		out["Messages"] = []any{map[string]any{"MessageId": "id-1", "ReceiptHandle": "rh-1", "Body": body, "MD5OfBody": sum(body)}}
	case "AmazonSQS.SendMessage":
		q.delay, _ = in["DelaySeconds"].(float64)
		// SQS takes 0 to 900 (SendMessage, API reference).
		if q.failSend || q.delay > 900 {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"__type":"com.amazonaws.sqs#RequestThrottled","message":"throttled"}`))
			return
		}
		q.sent++
		out["MessageId"] = "id-2"
		out["MD5OfMessageBody"] = sum(in["MessageBody"].(string))
	case "AmazonSQS.DeleteMessage":
		q.deleted++
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.0")
	json.NewEncoder(w).Encode(out)
}

// Do ends the consuming goroutine, which never returns by itself, when it asks for more than the queue holds.
func (q *fakeQueue) Do(r *http.Request) (*http.Response, error) {
	if r.Header.Get("X-Amz-Target") == "AmazonSQS.ReceiveMessage" && len(q.bodies) == 0 {
		runtime.Goexit()
	}
	return http.DefaultClient.Do(r)
}

// run lets consume work through the queue and returns what it printed.
func run(t *testing.T, q *fakeQueue, consume func(*Client)) string {
	t.Helper()
	server := httptest.NewServer(q)
	defer server.Close()

	client := &Client{
		queueUrl: server.URL + "/1/queue",
		sqs: sqs.New(sqs.Options{
			Region:           "us-east-1",
			BaseEndpoint:     awsv2.String(server.URL),
			Credentials:      credentials.NewStaticCredentialsProvider("key", "secret", ""),
			RetryMaxAttempts: 1,
			HTTPClient:       q,
		}),
	}

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = writer
	done := make(chan struct{})
	go func() {
		defer close(done)
		consume(client)
	}()
	<-done
	os.Stdout = stdout
	writer.Close()
	printed, _ := io.ReadAll(reader)
	return string(printed)
}

// Each of these makes encoding/json quote a piece of the body in its error, or is a body that was printed whole.
var secretBodies = []string{
	`{"action":"mail","params":{"email":"SECRET@example.com"}}`,
	`Zed-SECRET`,
	`{"params":"SECRET","retryCount":99999999999999999999}`,
}

var secretParts = []string{"SECRET", "'Z'", "99999999999999999999"}

func assertNoBody(t *testing.T, printed string) {
	t.Helper()
	for _, part := range secretParts {
		if strings.Contains(printed, part) {
			t.Errorf("stdout contains %q of a message body:\n%s", part, printed)
		}
	}
}

func TestConsumeQueuePrintsNoBody(t *testing.T) {
	q := &fakeQueue{bodies: append([]string(nil), secretBodies...)}
	msgs := make(chan *Message, len(secretBodies))

	printed := run(t, q, func(c *Client) { c.ConsumeQueue(c.queueUrl, msgs) })

	assertNoBody(t, printed)
	if len(msgs) != 1 || (<-msgs).Action != "mail" {
		t.Errorf("the valid message did not arrive")
	}
}

func TestConsumePrintsNoBody(t *testing.T) {
	q := &fakeQueue{bodies: append([]string(nil), secretBodies...)}

	printed := run(t, q, func(c *Client) { c.Consume(func(Message) error { return nil }) })

	assertNoBody(t, printed)
}

func TestConsumeDeletes(t *testing.T) {
	fail := fmt.Errorf("handler failed")
	for _, tc := range []struct {
		name          string
		body          string
		handlerErr    error
		failSend      bool
		sent, deleted int
		delay         float64
	}{
		{name: "handled", body: `{"maxRetries":3}`, deleted: 1},
		{name: "retried", body: `{"maxRetries":3}`, handlerErr: fail, sent: 1, delay: 60, deleted: 1},
		{name: "retry not sent", body: `{"maxRetries":3}`, handlerErr: fail, failSend: true, delay: 60},
		{name: "no retry left", body: `{"retryCount":3,"maxRetries":3}`, handlerErr: fail, deleted: 1},
		{name: "fifth retry", body: `{"retryCount":4,"maxRetries":5}`, handlerErr: fail, sent: 1, delay: 900, deleted: 1},
		{name: "fortieth retry", body: `{"retryCount":39,"maxRetries":50}`, handlerErr: fail, sent: 1, delay: 900, deleted: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &fakeQueue{bodies: []string{tc.body}, failSend: tc.failSend}

			run(t, q, func(c *Client) { c.Consume(func(Message) error { return tc.handlerErr }) })

			if q.sent != tc.sent || q.deleted != tc.deleted || q.delay != tc.delay {
				t.Errorf("sent %d, delay %v, deleted %d; want %d, %v and %d", q.sent, q.delay, q.deleted, tc.sent, tc.delay, tc.deleted)
			}
		})
	}
}

func TestConsumeNamesTheMessageItGivesUp(t *testing.T) {
	q := &fakeQueue{bodies: []string{`{"params":"SECRET","retryCount":3,"maxRetries":3}`}}

	printed := run(t, q, func(c *Client) { c.Consume(func(Message) error { return fmt.Errorf("handler failed") }) })

	assertNoBody(t, printed)
	if !strings.Contains(printed, "id-1") || !strings.Contains(printed, "3 retries") {
		t.Errorf("stdout does not name the message and its retries:\n%s", printed)
	}
}
