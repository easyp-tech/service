package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"

	"github.com/easyp-tech/service/internal/auth"
	"github.com/easyp-tech/service/internal/ratelimiter"
)

type acceptGood struct{}

func (acceptGood) Authenticate(_ context.Context, md metadata.MD) (auth.Actor, error) {
	if values := md.Get("authorization"); len(values) == 1 && values[0] == "Bearer good" {
		return auth.Actor{Name: "ci", Kind: "static"}, nil
	}

	return auth.Actor{}, auth.ErrNoCredentials //nolint:exhaustruct // the zero actor is the point
}

// TestRequireBearerGatesMCP covers the surface require_authentication would
// otherwise miss. MCP is plain HTTP outside the gRPC interceptor chain, so
// closing the reads without this would close them everywhere except the one
// endpoint that carries no credential at all.
func TestRequireBearerGatesMCP(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		credential string
		wantCode   int
		wantReach  bool
	}{
		{
			name:      "no credential is refused",
			wantCode:  http.StatusUnauthorized,
			wantReach: false,
		},
		{
			name:       "a wrong credential is refused",
			credential: "Bearer wrong",
			wantCode:   http.StatusUnauthorized,
			wantReach:  false,
		},
		{
			name:       "the right credential is served",
			credential: "Bearer good",
			wantCode:   http.StatusOK,
			wantReach:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reached := false
			inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reached = true
				w.WriteHeader(http.StatusOK)
			})

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
			if tc.credential != "" {
				req.Header.Set("Authorization", tc.credential)
			}

			rec := httptest.NewRecorder()
			requireBearer(inner, acceptGood{}, true, slog.New(slog.DiscardHandler)).ServeHTTP(rec, req)

			require.Equal(t, tc.wantCode, rec.Code)
			require.Equal(t, tc.wantReach, reached)

			if tc.wantCode == http.StatusUnauthorized {
				// The same reticence the gRPC path shows: a caller learns
				// nothing from the difference between missing and wrong.
				require.Equal(t, "Bearer", rec.Header().Get("WWW-Authenticate"))
				require.NotContains(t, rec.Body.String(), "wrong")
			}
		})
	}
}

// TestRequireBearerIsInertByDefault pins that the default costs nothing: the
// public catalogue keeps serving MCP anonymously, and the handler is returned
// untouched rather than wrapped in a check that always passes.
func TestRequireBearerIsInertByDefault(t *testing.T) {
	t.Parallel()

	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	rec := httptest.NewRecorder()
	requireBearer(inner, acceptGood{}, false, slog.New(slog.DiscardHandler)).
		ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil))

	require.Equal(t, http.StatusOK, rec.Code)
}

func TestProtectMCPLimitsRateConcurrencyAndBody(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)
	trusted := []netip.Prefix{netip.MustParsePrefix("172.31.201.10/32")}

	t.Run("enforces per-IP rate limit using trusted proxy headers", func(t *testing.T) {
		t.Parallel()

		rl := ratelimiter.New(ratelimiter.Config{
			RequestsPerSecond: 1,
			Burst:             1,
			CleanupInterval:   time.Minute,
		}, nil, nil, log, nil, "test")

		inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		handler := protectMCP(inner, rl, nil, trusted)

		first := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
		first.RemoteAddr = "172.31.201.10:54321"
		first.Header.Set("X-Real-IP", "203.0.113.10")
		rec1 := httptest.NewRecorder()
		handler.ServeHTTP(rec1, first)
		require.Equal(t, http.StatusOK, rec1.Code)

		second := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
		second.RemoteAddr = "172.31.201.10:54322"
		second.Header.Set("X-Real-IP", "203.0.113.10")
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, second)
		require.Equal(t, http.StatusTooManyRequests, rec2.Code)

		otherClient := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
		otherClient.RemoteAddr = "172.31.201.10:54323"
		otherClient.Header.Set("X-Real-IP", "203.0.113.11")
		rec3 := httptest.NewRecorder()
		handler.ServeHTTP(rec3, otherClient)
		require.Equal(t, http.StatusOK, rec3.Code)
	})

	t.Run("ignores spoofed proxy headers from untrusted peer", func(t *testing.T) {
		t.Parallel()

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
		req.RemoteAddr = "198.51.100.7:12345"
		req.Header.Set("X-Real-IP", "203.0.113.99")
		req.Header.Set("X-Forwarded-For", "203.0.113.88")

		require.Equal(t, "198.51.100.7", httpClientIP(req, trusted))
	})

	t.Run("enforces per-IP concurrency limit", func(t *testing.T) {
		t.Parallel()

		cl := ratelimiter.NewConcurrencyLimiter(1, nil, nil, log, nil, "test")
		started := make(chan struct{})
		release := make(chan struct{})

		inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(started)
			<-release
			w.WriteHeader(http.StatusOK)
		})
		handler := protectMCP(inner, nil, cl, nil)

		done := make(chan int, 1)
		go func() {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
			req.RemoteAddr = "198.51.100.20:1000"
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			done <- rec.Code
		}()

		<-started

		req2 := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
		req2.RemoteAddr = "198.51.100.20:1001"
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, req2)
		require.Equal(t, http.StatusTooManyRequests, rec2.Code)

		close(release)
		require.Equal(t, http.StatusOK, <-done)
	})

	t.Run("rejects oversized request body", func(t *testing.T) {
		t.Parallel()

		var readErr error
		inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, readErr = io.ReadAll(r.Body)
			if readErr != nil {
				http.Error(w, readErr.Error(), http.StatusRequestEntityTooLarge)

				return
			}
			w.WriteHeader(http.StatusOK)
		})
		handler := protectMCP(inner, nil, nil, nil)

		oversized := bytes.Repeat([]byte("a"), int(mcpMaxBodyBytes)+1)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", bytes.NewReader(oversized))
		req.RemoteAddr = "198.51.100.30:1000"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		require.Error(t, readErr)
	})
}
