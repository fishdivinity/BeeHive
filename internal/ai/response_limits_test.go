package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

func TestPostChatRejectsOversizedResponse(t *testing.T) {
	client := newTestClient(func(r *http.Request) (*http.Response, error) {
		body := io.NopCloser(io.LimitReader(zeroReader{}, maxProviderResponseBytes+1))
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: body}, nil
	})
	_, err := PostChatAdaptive(context.Background(), client, "https://example.test/chat", nil,
		NewObject().Set("model", "m").Set("messages", []any{}), time.Second)
	if _, ok := errors.AsType[*transportResponseTooLargeError](err); !ok {
		t.Fatalf("err = %v (%T), want response too large", err, err)
	}
}

type notifyingBody struct {
	once  sync.Once
	close chan struct{}
}

func (b *notifyingBody) Read([]byte) (int, error) { return 0, io.EOF }
func (b *notifyingBody) Close() error {
	b.once.Do(func() { close(b.close) })
	return nil
}

type delayedTransport struct {
	delay time.Duration
	body  *notifyingBody
}

func (t *delayedTransport) RoundTrip(*http.Request) (*http.Response, error) {
	time.Sleep(t.delay)
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: t.body}, nil
}

func TestStartStreamClosesLateResponseBody(t *testing.T) {
	body := &notifyingBody{close: make(chan struct{})}
	client := &http.Client{Transport: &delayedTransport{delay: 40 * time.Millisecond, body: body}}
	resp, cancel, err := startStream(context.Background(), client, "https://example.test/chat", nil, NewObject(), 5*time.Millisecond)
	if resp != nil {
		_ = resp.Body.Close()
		t.Fatalf("startStream returned late response on timeout: %+v", resp)
	}
	if cancel != nil {
		cancel()
	}
	if _, ok := errors.AsType[*transportTimeoutError](err); !ok {
		t.Fatalf("startStream err = %v (%T), want transportTimeoutError", err, err)
	}
	select {
	case <-body.close:
	case <-time.After(time.Second):
		t.Fatal("late response body was not closed after timeout")
	}
}

func TestStreamRejectsOversizedLine(t *testing.T) {
	body := strings.Repeat("x", maxProviderSSELineBytes+1)
	client := newTestClient(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	err := StreamChatCompletion(context.Background(), &ChatProviderConfig{ProviderID: "p1", BaseURL: "https://example.test", APIKey: "k", Model: "m"},
		[]ChatMessage{{Role: "user", Content: "hi"}}, StreamOptions{HTTPClient: client, Timeout: time.Second}, func(string) error { return nil })
	if cp, ok := errors.AsType[*ChatProviderError](err); !ok || cp.Error() != "provider response too large" {
		t.Fatalf("stream err = %v, want provider response too large", err)
	}
}
