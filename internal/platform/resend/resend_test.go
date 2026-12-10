package resend_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"paysplit/internal/email"
	"paysplit/internal/platform/resend"
)

const apiKey = "re_SECRET_KEY"

func msg() email.Message {
	return email.Message{To: "ada@example.com", Subject: "Hello", Text: "Body text", Key: "email:verify_email:abc"}
}

func client(t *testing.T, h http.HandlerFunc) (*resend.Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := resend.NewClient(resend.Config{APIKey: apiKey, From: "PaySplit <noreply@example.com>", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return c, srv
}

func TestSendPostsTheRightRequest(t *testing.T) {
	var gotPath, gotAuth, gotKey, gotType string
	var body map[string]any
	c, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotKey, gotType = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Idempotency-Key"), r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"id":"x"}`))
	})
	if err := c.Send(context.Background(), msg()); err != nil {
		t.Fatal(err)
	}
	to, _ := body["to"].([]any)
	if gotPath != "/emails" || gotAuth != "Bearer "+apiKey || gotKey != "email:verify_email:abc" || gotType != "application/json" ||
		body["from"] != "PaySplit <noreply@example.com>" || len(to) != 1 || to[0] != "ada@example.com" ||
		body["subject"] != "Hello" || body["text"] != "Body text" {
		t.Fatalf("path %q auth %q key %q type %q body %v", gotPath, gotAuth, gotKey, gotType, body)
	}
}

func TestStatusesSplitIntoRetryAndGiveUp(t *testing.T) {
	tests := []struct {
		status   int
		rejected bool
		ok       bool
	}{
		{200, false, true}, {202, false, true},
		{429, false, false}, {409, false, false}, {500, false, false}, {503, false, false},
		{400, true, false}, {401, true, false}, {403, true, false}, {422, true, false},
	}
	for _, tc := range tests {
		c, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(`{"message":"ada@example.com ` + apiKey + `"}`))
		})
		err := c.Send(context.Background(), msg())
		if (err == nil) != tc.ok || errors.Is(err, email.ErrRejected) != tc.rejected {
			t.Errorf("status %d: err=%v rejected=%v", tc.status, err, errors.Is(err, email.ErrRejected))
		}
		if err != nil && (strings.Contains(err.Error(), "ada@example.com") || strings.Contains(err.Error(), apiKey)) {
			t.Errorf("status %d: error text leaks: %v", tc.status, err)
		}
	}
}

func TestAnUnreachableProviderIsRetriedNotGivenUp(t *testing.T) {
	c, srv := client(t, func(http.ResponseWriter, *http.Request) {})
	srv.Close()
	err := c.Send(context.Background(), msg())
	if err == nil || errors.Is(err, email.ErrRejected) || strings.Contains(err.Error(), apiKey) || strings.Contains(err.Error(), "ada@example.com") {
		t.Fatalf("err = %v", err)
	}
}

func TestACancelledContextStopsTheSend(t *testing.T) {
	c, _ := client(t, func(http.ResponseWriter, *http.Request) {})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Send(ctx, msg()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestNewClientNeedsKeyAndFrom(t *testing.T) {
	for _, cfg := range []resend.Config{{}, {APIKey: "k"}, {From: "a@b.co"}, {APIKey: " ", From: " "}} {
		if _, err := resend.NewClient(cfg); err == nil {
			t.Errorf("%+v accepted", cfg)
		}
	}
	c, err := resend.NewClient(resend.Config{APIKey: " k\r\n", From: " a@b.co "})
	if err != nil || c == nil {
		t.Fatal(err)
	}
}
