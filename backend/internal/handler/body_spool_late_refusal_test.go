//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/bodyspool"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type lateRefusalSlotCache struct {
	helperConcurrencyCacheStub
	rec *httptest.ResponseRecorder
}

// Only the real queue loop can unblock a queued request, by flushing its first comment.
func (s *lateRefusalSlotCache) AcquireUserSlot(context.Context, int64, int, string) (bool, error) {
	return s.rec == nil || s.rec.Flushed, nil
}

func TestBodySpoolConversionRefusalAfterQueuePing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		queued bool
		status int
		code   string
	}{
		{"queued_413", true, http.StatusRequestEntityTooLarge, "request_too_large"},
		{"queued_503", true, http.StatusServiceUnavailable, "insufficient_memory"},
		{"precommit_413", false, http.StatusRequestEntityTooLarge, "request_too_large"},
		{"precommit_503", false, http.StatusServiceUnavailable, "insufficient_memory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &largeBodyDrainUpstream{}
			h := newLargeBodyTestHandler(t, up, "apikey_chat")
			env := enableBodySpoolForTest(t, h.cfg, true, 320<<20, nil)
			rt := bodySpoolRuntimeFor(h.cfg)
			require.NoError(t, rt.err)
			k := kConvFor(rt.cfg, "responses")
			limit := conversionLimit(rt.cfg, 320<<20, true, false, k)
			size := limit + 1<<20
			if tc.status == http.StatusServiceUnavailable {
				// 48 MiB free: enough for k_skel, not k_conv. Need includes the read buffer.
				size = 1 << 20
				require.Less(t, size, limit)
				limit = bodyspool.ReadBufferBytes + chargeBytes(k, size)
				require.NoError(t, os.WriteFile(filepath.Join(env.cgroup, "memory.current"), []byte(strconv.Itoa(240<<20)+"\n"), 0o600))
			}
			body := bytes.Replace(largeResponsesTextBody(int(size)+1), []byte(`"stream":false`), []byte(`"stream":true`), 1)
			require.Len(t, body, int(size))
			c, rec := newLargeBodyTestContext("/v1/responses", body, "")
			raw, reason := service.VerifiedRawResponsesRequest(body, c.Request.Header)
			require.True(t, raw, reason)
			ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
			c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100, Concurrency: 1})
			cache := &lateRefusalSlotCache{}
			if tc.queued {
				cache.rec = rec
				cache.waitAllowed = true
			}
			h.concurrencyHelper = NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatComment, 10*time.Millisecond)

			h.Responses(c)

			require.Zero(t, up.calls.Load())
			require.Zero(t, rt.meter.Outstanding())
			require.Equal(t, 1, cache.userReleaseCalls)
			require.True(t, c.IsAborted() && service.IsResponseCommitted(c))
			wire := rec.Body.String()
			require.ErrorIs(t, service.ChargeRequestConversion(c), service.ErrRequestConversionRefused)
			require.Equal(t, wire, rec.Body.String())
			var failure map[string]any
			if tc.queued {
				require.Equal(t, http.StatusOK, rec.Code)
				require.True(t, rec.Flushed)
				streamErr, ok := service.GetOpsStreamError(c)
				require.True(t, ok)
				require.Equal(t, tc.status, streamErr.IntendedStatus)
				require.Equal(t, "text/event-stream", rec.Result().Header.Get("Content-Type"))
				require.True(t, strings.HasPrefix(wire, string(SSEPingFormatComment)))
				for strings.HasPrefix(wire, string(SSEPingFormatComment)) {
					wire = strings.TrimPrefix(wire, string(SSEPingFormatComment))
				}
				_, failure = parseResponsesFailedSSE(t, wire)
			} else {
				require.Equal(t, tc.status, rec.Code)
				require.Contains(t, rec.Result().Header.Get("Content-Type"), "application/json")
				var out map[string]map[string]any
				require.NoError(t, json.Unmarshal([]byte(wire), &out))
				failure = out["error"]
				require.Len(t, failure, 5)
				require.NotEmpty(t, failure["type"])
			}
			require.Equal(t, tc.code, failure["code"])
			require.Equal(t, bodySpoolHop, failure["hop"])
			require.Equal(t, float64(limit), failure["limit_bytes"])
			require.NotEmpty(t, failure["message"])
		})
	}
}

func TestBodySpoolCapacityRefusalWireScope(t *testing.T) {
	refusal := tooLarge(0, "zero limit")
	for _, tc := range []struct {
		name, path, contentType string
		committed, event        bool
	}{
		{"responses", "/v1/responses/compact", "text/event-stream; charset=utf-8", true, true},
		{"header_only", "/v1/responses", "text/event-stream", false, false},
		{"non_sse", "/v1/responses", "application/json", true, false},
		{"other_endpoint", "/v1/chat/completions", "text/event-stream", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newGinContextForEndpoint(t, tc.path)
			c.Header("Content-Type", tc.contentType)
			if tc.committed {
				c.Writer.Flush()
			}
			writeCapacityRefusal(c, refusal)
			require.True(t, c.IsAborted())
			if tc.event {
				writeCapacityRefusal(c, refusal)
				_, failure := parseResponsesFailedSSE(t, rec.Body.String())
				require.Equal(t, float64(0), failure["limit_bytes"])
				return
			}
			if !tc.committed {
				require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
			}
			require.JSONEq(t, `{"error":{"type":"invalid_request_error","code":"request_too_large","hop":"sub2api","message":"sub2api: zero limit","limit_bytes":0}}`, rec.Body.String())
		})
	}
}

func TestBodySpoolCapacityRefusalAfterCompactHeartbeat(t *testing.T) {
	c, rec := newGinContextForEndpoint(t, EndpointResponses)
	service.MarkOpenAICompactClientStream(c)
	stop := service.StartOpenAICompactSSEKeepalive(c, 5*time.Millisecond)
	defer stop()
	require.Eventually(t, c.Writer.Written, time.Second, time.Millisecond)

	writeCapacityRefusal(c, tooLarge(0, "zero limit"))
	require.False(t, (&OpenAIGatewayHandler{}).ensureForwardErrorResponse(c, false))
	require.Equal(t, http.StatusOK, rec.Code)
	wire := rec.Body.String()
	require.True(t, strings.HasPrefix(wire, ": keepalive\n\n"))
	for strings.HasPrefix(wire, ": keepalive\n\n") {
		wire = strings.TrimPrefix(wire, ": keepalive\n\n")
	}
	_, failure := parseResponsesFailedSSE(t, wire)
	require.Equal(t, "request_too_large", failure["code"])
}
