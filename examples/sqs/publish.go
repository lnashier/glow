package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/lnashier/glow/pipe"
)

const (
	maxSize      = 1 << 20 // bytes in one message, and also in one call
	maxPublishes = 4       // calls at the same time
	mostPublish  = 30 * time.Second

	// The attribute marks messages of this adapter. Its name, its type and its value count for the size
	markName, markType, markValue = "glow", "String", "1"
	markSize                      = len(markName) + len(markType) + len(markValue)
)

var (
	errTooLarge = fmt.Errorf("message is larger than %d bytes when it is encoded", maxSize)
	errNotText  = errors.New("the ID, the key and the headers must be valid UTF-8")
)

// envelope is the body of a message in SQS. SQS takes only text and no empty bodies, so all of the message is in there. JSON turns the
// body into Base64, which makes it a third larger.
type envelope struct {
	ID      string            `json:"id"`
	Key     string            `json:"key,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    []byte            `json:"body"`
}

// unpack returns the message in the envelope. A message without the mark comes from another program, and is returned as it is. So is
// one that can't be read, and then Decode sets it aside.
func unpack(m types.Message) pipe.Message {
	body := aws.ToString(m.Body)
	if _, ok := m.MessageAttributes[markName]; ok {
		var e envelope
		if err := json.Unmarshal([]byte(body), &e); err == nil && e.ID != "" {
			return pipe.Message{ID: e.ID, Key: e.Key, Headers: e.Headers, Body: e.Body}
		}
	}
	headers := make(map[string]string)
	for name, a := range m.MessageAttributes {
		if a.StringValue != nil && name != markName {
			headers[name] = *a.StringValue
		}
	}
	return pipe.Message{
		ID:      aws.ToString(m.MessageId),
		Key:     m.Attributes[string(types.MessageSystemAttributeNameMessageGroupId)],
		Headers: headers,
		Body:    []byte(body),
	}
}

func isText(m pipe.Message) bool {
	ok := utf8.ValidString(m.ID) && utf8.ValidString(m.Key)
	for name, value := range m.Headers {
		ok = ok && utf8.ValidString(name) && utf8.ValidString(value)
	}
	return ok
}

// pack returns what is sent to SQS. An error means that the message can never be stored.
func (q *Queue) pack(m pipe.Message) (e types.SendMessageBatchRequestEntry, err error) {
	if !isText(m) {
		return e, errNotText // JSON would replace the bad bytes, and two IDs could become the same
	}
	if m.ID == "" {
		m.ID = newID()
	}
	body, err := json.Marshal(envelope{m.ID, m.Key, m.Headers, m.Body})
	if err != nil {
		return e, err
	}
	if len(body)+markSize > maxSize {
		return e, errTooLarge
	}
	e.MessageBody = aws.String(string(body))
	e.MessageAttributes = map[string]types.MessageAttributeValue{markName: {DataType: aws.String(markType), StringValue: aws.String(markValue)}}
	if q.fifo {
		// Without a key, a message must not wait for any other
		e.MessageGroupId = hash("id", m.ID)
		if m.Key != "" {
			e.MessageGroupId = hash("key", m.Key)
		}
		e.MessageDeduplicationId = hash("id", m.ID)
	}
	return e, nil
}

// hash returns a text that SQS accepts, as it allows only 128 plain characters. The kind keeps a key apart from an equal ID.
func hash(kind, s string) *string {
	h := sha256.Sum256([]byte(kind + ":" + s))
	return aws.String(hex.EncodeToString(h[:]))
}

func newID() string { return rand.Text() }

// parcel is what goes into one call.
type parcel struct {
	entries []types.SendMessageBatchRequestEntry
	places  []int // of the messages in the arguments of Publish
	size    int
}

// Publish returns nil when SQS has stored all the messages. Otherwise, the error tells which ones are not stored.
func (q *Queue) Publish(ctx context.Context, messages ...pipe.Message) error {
	errs := make([]error, len(messages))
	var parcels []*parcel
	for i, m := range messages {
		e, err := q.pack(m)
		if err != nil {
			errs[i] = pipe.Permanent(err)
			continue
		}
		size := len(*e.MessageBody) + markSize
		var last *parcel
		if len(parcels) > 0 {
			last = parcels[len(parcels)-1]
		}
		if last == nil || len(last.entries) == maxBatch || last.size+size > maxSize {
			last = &parcel{}
			parcels = append(parcels, last)
		}
		last.entries, last.places, last.size = append(last.entries, e), append(last.places, i), last.size+size
	}

	var mu sync.Mutex
	var down error // set when a whole call has failed. The others would fail too, and that can take long
	var wg sync.WaitGroup
	calls := make(chan struct{}, maxPublishes)
	for _, p := range parcels {
		calls <- struct{}{}
		mu.Lock()
		err := down
		mu.Unlock()
		if err != nil {
			<-calls
			for _, i := range p.places {
				errs[i] = err
			}
			continue
		}
		wg.Go(func() {
			defer func() { <-calls }()
			results, err := q.send(ctx, p.entries)
			for i, place := range p.places {
				errs[place] = results[i] // each call has other places
			}
			if err != nil {
				mu.Lock()
				defer mu.Unlock()
				down = err
			}
		})
	}
	wg.Wait()
	return pipe.NewPublishError(errs)
}

// send makes one call, and returns the error of each message. The last result is an error if the whole call has failed.
func (q *Queue) send(ctx context.Context, entries []types.SendMessageBatchRequestEntry) ([]error, error) {
	for i := range entries {
		entries[i].Id = entryID(i)
	}
	callCtx, cancel := context.WithTimeout(ctx, mostPublish)
	defer cancel()
	out, err := q.client.SendMessageBatch(callCtx, &sqs.SendMessageBatchInput{QueueUrl: &q.url, Entries: entries})
	switch {
	case err == nil:
		ids := make([]*string, len(out.Successful))
		for i, s := range out.Successful {
			ids[i] = s.Id
		}
		errs := answers(len(entries), ids, out.Failed)
		for i, err := range errs {
			if isRefused(err) {
				errs[i] = pipe.Permanent(err)
			}
		}
		return errs, nil
	case !isRefused(err):
		err = fmt.Errorf("send to %s: %w", q.url, err)
		return sameError(err, len(entries)), err
	case len(entries) == 1:
		return []error{pipe.Permanent(err)}, nil
	}

	// One of the messages is to blame, for example because this queue has a lower limit for the size
	errs := make([]error, len(entries))
	for i := range entries {
		one, err := q.send(ctx, entries[i:i+1:i+1])
		if err != nil {
			copy(errs[i:], sameError(err, len(entries)-i))
			return errs, err
		}
		errs[i] = one[0]
	}
	return errs, nil
}

// isRefused reports whether SQS doesn't take the message as it is, so that trying again can't help.
func isRefused(err error) bool {
	if hasCode(err, "BatchRequestTooLong", "InvalidMessageContents") {
		return true
	}
	// These are also used for mistakes that have nothing to do with the message
	return hasCode(err, "InvalidParameterValue", "InvalidAttributeValue") && strings.Contains(strings.ToLower(err.Error()), "message")
}
