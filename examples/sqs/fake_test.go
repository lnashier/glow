package main

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

// fake is SQS in memory, for what a real server doesn't do on request: calls that fail for some messages, that hang, or whose
// answers get lost. There is no network, so it works with simulated time. It is stricter than ElasticMQ where the documentation
// of AWS says so.
type fake struct {
	fifo    bool
	maxSize int
	poll    time.Duration // how often to look for messages while a call waits
	// before is called with each request. It can wait, and returns the status and the code of an error, or zero.
	before func(action string, in request) (status int, code string)
	// after can lose the answer by returning an error.
	after func(action string) error
	// refuse returns the code of an error for one message of a batch, or nothing.
	refuse func(action string, e entry) string

	mu       sync.Mutex
	messages []*fakeMessage
	seen     map[string]bool // deduplication IDs
	attempts map[string][]*fakeMessage
	receipts int
	calls    map[string]int
	most     map[string]int // most entries in one call
	bodies   []string       // accepted, in order
}

type fakeMessage struct {
	id, body, group, receipt string
	attributes               json.RawMessage
	count                    int
	first, visible           time.Time
}

type request struct {
	MaxNumberOfMessages     int
	VisibilityTimeout       int
	WaitTimeSeconds         int
	ReceiveRequestAttemptId string
	Entries                 []entry
}

type entry struct {
	Id, MessageBody, MessageGroupId, MessageDeduplicationId, ReceiptHandle string
	VisibilityTimeout                                                      int
	MessageAttributes                                                      json.RawMessage
}

func newFake(fifo bool) *fake {
	return &fake{fifo: fifo, maxSize: maxSize, poll: 5 * time.Millisecond, seen: map[string]bool{}, attempts: map[string][]*fakeMessage{}, calls: map[string]int{}, most: map[string]int{}}
}

func (f *fake) client() *sqs.Client {
	return sqs.New(sqs.Options{
		BaseEndpoint: aws.String("http://fake"), Region: "local", HTTPClient: f,
		Credentials: credentials.NewStaticCredentialsProvider("made-up", "made-up", ""),
	})
}

func (f *fake) url() string {
	if f.fifo {
		return "http://fake/1/q.fifo"
	}
	return "http://fake/1/q"
}

// change changes what the server does while it is in use.
func (f *fake) change(set func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	set()
}

func (f *fake) count(action string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[action]
}

func (f *fake) Len() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.messages)
}

type (
	object map[string]any
	list   []any
)

// Do answers a request of the SDK.
func (f *fake) Do(r *http.Request) (*http.Response, error) {
	_, action, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
	var in request
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.calls[action]++
	f.most[action] = max(f.most[action], len(in.Entries))
	before, after := f.before, f.after
	f.mu.Unlock()
	if before != nil {
		done := make(chan struct{})
		var status int
		var code string
		go func() { defer close(done); status, code = before(action, in) }()
		select {
		case <-done:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		if status != 0 {
			return answer(status, object{"__type": "com.amazonaws.sqs#" + code, "message": "the message has a problem"}), nil
		}
	}
	var out any
	switch action {
	case "ReceiveMessage":
		out = f.receive(r, in)
	case "SendMessageBatch":
		size := 0
		for _, e := range in.Entries {
			size += len(e.MessageBody) + markSize
		}
		if size > f.maxSize {
			return answer(400, object{"__type": "com.amazonaws.sqs#BatchRequestTooLong", "message": "too long"}), nil
		}
		out = f.batch(action, in, f.store)
	case "DeleteMessageBatch":
		out = f.batch(action, in, f.remove)
	case "ChangeMessageVisibilityBatch":
		out = f.batch(action, in, f.hide)
	default:
		return nil, fmt.Errorf("unexpected action %q", action)
	}
	if after != nil {
		if err := after(action); err != nil {
			return nil, err
		}
	}
	return answer(200, out), nil
}

func answer(status int, body any) *http.Response {
	b, _ := json.Marshal(body)
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/x-amz-json-1.0"}}, Body: io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b))}
}

func (f *fake) batch(action string, in request, do func(entry) (object, string)) object {
	f.mu.Lock()
	defer f.mu.Unlock()
	good, bad := list{}, list{}
	for _, e := range in.Entries {
		code := ""
		if f.refuse != nil {
			code = f.refuse(action, e)
		}
		var o object
		if code == "" {
			o, code = do(e)
		}
		if code != "" {
			bad = append(bad, object{"Id": e.Id, "Code": code, "SenderFault": true, "Message": "refused"})
			continue
		}
		if o == nil {
			o = object{}
		}
		o["Id"] = e.Id
		good = append(good, o)
	}
	return object{"Successful": good, "Failed": bad}
}

func (f *fake) store(e entry) (object, string) {
	sum := md5.Sum([]byte(e.MessageBody))
	o := object{"MessageId": "id", "MD5OfMessageBody": hex.EncodeToString(sum[:])}
	if f.fifo {
		if e.MessageGroupId == "" || e.MessageDeduplicationId == "" {
			return nil, "MissingParameter"
		}
		if f.seen[e.MessageDeduplicationId] {
			return o, ""
		}
		f.seen[e.MessageDeduplicationId] = true
	}
	f.bodies = append(f.bodies, e.MessageBody)
	f.messages = append(f.messages, &fakeMessage{id: fmt.Sprintf("sqs-%d", len(f.bodies)), body: e.MessageBody, group: e.MessageGroupId, attributes: e.MessageAttributes})
	return o, ""
}

func (f *fake) find(receipt string) *fakeMessage {
	for _, m := range f.messages {
		if m.receipt == receipt {
			return m
		}
	}
	return nil
}

func (f *fake) remove(e entry) (object, string) {
	// With an old receipt, it reports success and does nothing
	f.messages = slices.DeleteFunc(f.messages, func(m *fakeMessage) bool { return m.receipt == e.ReceiptHandle })
	return nil, ""
}

func (f *fake) hide(e entry) (object, string) {
	m := f.find(e.ReceiptHandle)
	now := time.Now()
	until := now.Add(time.Duration(e.VisibilityTimeout) * time.Second)
	switch {
	case m == nil:
		return nil, "ReceiptHandleIsInvalid"
	case !now.Before(m.visible):
		return nil, "MessageNotInflight"
	case until.After(m.first.Add(12 * time.Hour)):
		return nil, "InvalidParameterValue"
	}
	m.visible = until
	return nil, ""
}

func (f *fake) receive(r *http.Request, in request) object {
	deadline := time.Now().Add(time.Duration(in.WaitTimeSeconds) * time.Second)
	for {
		if all := f.next(in); len(all) > 0 || !time.Now().Before(deadline) || r.Context().Err() != nil {
			return object{"Messages": all}
		}
		time.Sleep(f.poll)
	}
}

func (f *fake) next(in request) list {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	id := in.ReceiveRequestAttemptId
	found, again := f.attempts[id]
	if id == "" || !again {
		blocked := map[string]bool{}
		for _, m := range f.messages {
			if len(found) == in.MaxNumberOfMessages {
				break
			}
			// Only the oldest message of a group counts, as with ElasticMQ
			if blocked[m.group] {
				continue
			}
			if now.Before(m.visible) {
				blocked[m.group] = f.fifo
				continue
			}
			found = append(found, m)
		}
		if len(found) > 0 && id != "" {
			f.attempts[id] = found
		}
	}
	all := list{}
	for _, m := range found {
		if !again || id == "" {
			f.receipts++
			m.receipt = fmt.Sprintf("receipt-%d", f.receipts)
			m.count++
			m.first = now // each delivery has its own 12 hours
		}
		m.visible = now.Add(time.Duration(in.VisibilityTimeout) * time.Second)
		sum := md5.Sum([]byte(m.body))
		o := object{"MessageId": m.id, "ReceiptHandle": m.receipt, "Body": m.body, "MD5OfBody": hex.EncodeToString(sum[:]),
			"Attributes": object{"ApproximateReceiveCount": fmt.Sprint(m.count), "MessageGroupId": m.group}}
		if len(m.attributes) > 0 {
			o["MessageAttributes"] = m.attributes
		}
		all = append(all, o)
	}
	return all
}
