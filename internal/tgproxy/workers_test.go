package tgproxy

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
)

func TestPrivateWorkersFailOverWithoutRetryingTheUnavailableHost(t *testing.T) {
	s := &Server{Worker: "primary.example.com"}
	s.SetWorkerBackups([]string{"backup.example.com", "other.example.com"})
	var called []string
	dial := func(_ context.Context, host string) (*wsConn, error) {
		called = append(called, host)
		if host == s.Worker {
			return nil, errWorkerUnavailable
		}
		return &wsConn{}, nil
	}
	for range 2 {
		if _, err := s.tryPrivateWorkers(t.Context(), true, dial); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"primary.example.com", "backup.example.com", "backup.example.com"}
	if !slices.Equal(called, want) {
		t.Fatalf("attempted %v, want %v", called, want)
	}
}

func TestPrivateWorkersShareQuotaAndDoNotReplayOriginErrors(t *testing.T) {
	s := &Server{Worker: "primary.example.com"}
	s.SetWorkerBackups([]string{"backup.example.com"})
	originErr := &statusError{code: http.StatusBadGateway, platform: "tcp"}
	dial := func(_ context.Context, host string) (*wsConn, error) {
		if host != s.Worker {
			t.Fatalf("unexpected backup dial to %s", host)
		}
		return nil, originErr
	}
	if _, err := s.tryPrivateWorkers(t.Context(), true, dial); !errors.Is(err, originErr) {
		t.Fatalf("expected origin error, got %v", err)
	}
	if s.noteWorkerDial(&statusError{code: http.StatusTooManyRequests, body: "error code: 1015"}) {
		t.Fatal("temporary rate limit treated as daily exhaustion")
	}
	s.noteWorkerDial(&statusError{code: http.StatusTooManyRequests, body: "error code: 1027"})
	if _, err := s.tryPrivateWorkers(t.Context(), true, func(context.Context, string) (*wsConn, error) {
		t.Fatal("Worker dialed after the shared daily limit")
		return nil, nil
	}); !errors.Is(err, errWorkerLimit) {
		t.Fatalf("expected account limit error, got %v", err)
	}
}
