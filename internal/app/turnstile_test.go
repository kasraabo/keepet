package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func mockTurnstileClient(status int, body string) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: status,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	}
}

func TestVerifyTurnstile(t *testing.T) {
	t.Setenv("TURNSTILE_SECRET_KEY", "test-secret")

	tests := []struct {
		name    string
		token   string
		status  int
		body    string
		wantErr bool
	}{
		{
			name:    "valid token",
			token:   "valid-token",
			status:  http.StatusOK,
			body:    `{"success":true}`,
			wantErr: false,
		},
		{
			name:    "invalid token",
			token:   "invalid-token",
			status:  http.StatusOK,
			body:    `{"success":false}`,
			wantErr: true,
		},
		{
			name:    "cloudflare unavailable",
			token:   "token",
			status:  http.StatusServiceUnavailable,
			body:    `{}`,
			wantErr: true,
		},
		{
			name:    "malformed response",
			token:   "token",
			status:  http.StatusOK,
			body:    `not-json`,
			wantErr: true,
		},
		{
			name:    "missing token",
			token:   "",
			status:  http.StatusOK,
			body:    `{"success":true}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := mockTurnstileClient(tt.status, tt.body)

			err := verifyTurnstile(
				context.Background(),
				client,
				tt.token,
			)

			if (err != nil) != tt.wantErr {
				t.Fatalf("verifyTurnstile() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestVerifyTurnstileMissingSecret(t *testing.T) {
	t.Setenv("TURNSTILE_SECRET_KEY", "")

	err := verifyTurnstile(
		context.Background(),
		mockTurnstileClient(http.StatusOK, `{"success":true}`),
		"valid-token",
	)

	if err == nil {
		t.Fatal("expected error when secret is missing")
	}
}

func TestVerifyTurnstileNetworkError(t *testing.T) {
	t.Setenv("TURNSTILE_SECRET_KEY", "test-secret")

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, errors.New("network failure")
		}),
	}

	err := verifyTurnstile(context.Background(), client, "token")

	if err == nil {
		t.Fatal("expected network error")
	}
}
