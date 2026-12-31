//go:build unit

package handler

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/bodyspool"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/cespare/xxhash/v2"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type canonicalIdentityUpstream struct {
	service.HTTPUpstream
	sends  int
	body   []byte
	header http.Header
}

func (u *canonicalIdentityUpstream) Do(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.sends++
	u.body, u.header = nil, nil
	defer r.Body.Close()
	body, err := io.ReadAll(r.Body)
	if err != nil || int64(len(body)) != r.ContentLength {
		return nil, errors.New("invalid splice")
	}
	u.body, u.header = body, r.Header.Clone()
	return nil, errors.New("fixture failover")
}

func TestCanonicalIdentityAccountReuse(t *testing.T) {
	key := "data:," + strings.Repeat("a", bodyspool.DefaultThreshold)
	raw := []byte(`{"model":"gpt-5.1","input":[{"role":"user","content":"test"}],"instructions":"test","stream":false,"prompt_cache_key":"` + key + `","client_metadata":{"session_id":"` + key + `"}}`)
	inline := roundUpGranule(bodyspool.DefaultThreshold + 1)
	pair := int64(2 * len(key))
	for _, tc := range []struct {
		name  string
		first int
		short int64
	}{
		{"unscoped_then_scoped", 0, 0},
		{"scoped_then_unscoped", 1, 0},
		{"split_over_by_one", 0, 1},
		{"initial_pair_over_by_one", 1, 1},
		{"initial_base_over_by_one", 1, pair + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accounts := largeBodyTestAccounts("oauth")
			accounts[1].Credentials["chatgpt_account_id"] = "fixture"
			for i := range accounts {
				accounts[i].Extra = map[string]any{"openai_passthrough": true}
			}
			up := &canonicalIdentityUpstream{}
			cache := &stickyWritebackCache{finished: true}
			h := newLargeBodyTestHandlerWithDeps(t, up, accounts, cache, nil)
			limit := inline + pair - tc.short
			enableBodySpoolForTest(t, h.cfg, true, 320<<20, map[string]any{"inline_limit": limit, "ticketed_inline_limit": limit})
			h.cfg.Gateway.OpenAIWS.SessionHashDualWriteOld = true
			rt := bodySpoolRuntimeFor(h.cfg)
			meter := rt.meter
			c, rec := newLargeBodyTestContext("/v1/responses", raw, "")
			defer releaseRequestBodySpool(c)
			require.True(t, ingestRequestBody(c, h.cfg))
			sk, err := readPrereadBody(c)
			require.NoError(t, err)
			st := c.MustGet(bodySpoolStateKey).(*bodySpoolState)
			require.NotNil(t, st.spool)
			require.Equal(t, 2, st.spool.Blobs())
			current := h.gatewayService.GenerateSessionHash(c, sk)
			require.NoError(t, h.gatewayService.BindStickySession(c.Request.Context(), nil, current, accounts[0].ID))
			require.Len(t, cache.calls, 2)
			require.Equal(t, fmt.Sprintf("openai:%016x", xxhash.Sum64String(key)), cache.calls[0].session)
			require.Equal(t, fmt.Sprintf("openai:%x", sha256.Sum256([]byte(key))), cache.calls[1].session)
			// Observe the installed charger; only Forward may trigger the first top-up.
			verified, reason := service.VerifiedRawResponsesRequest(sk, c.Request.Header)
			require.True(t, verified, reason)
			base := meter.Outstanding()
			topUp := chargeBytes(st.kConv-rt.cfg.KSkel, inline)
			require.Positive(t, topUp)
			original := c.MustGet(service.RequestConversionChargeKey).(func() error)
			calls := 0
			c.Set(service.RequestConversionChargeKey, func() error {
				calls++
				if calls == 1 {
					_, routed := c.Get("openai_ws_transport_decision")
					require.False(t, routed, "first charge must happen before recording the transport decision")
					require.Zero(t, up.sends)
					require.Equal(t, base, meter.Outstanding())
				}
				err := original()
				if calls == 1 && limit >= inline {
					require.NoError(t, err)
					require.Equal(t, topUp, meter.Outstanding()-base)
				}
				return err
			})
			for attempt, i := range []int{tc.first, 1 - tc.first} {
				before := meter.Outstanding()
				_, err := h.gatewayService.Forward(c.Request.Context(), c, &accounts[i], sk)
				require.Positive(t, calls)
				if tc.short != 0 && i == 1 {
					require.ErrorIs(t, err, service.ErrRequestConversionRefused)
					require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
					require.Equal(t, limit, gjson.GetBytes(rec.Body.Bytes(), "error.limit_bytes").Int())
					require.ErrorIs(t, service.ChargeRequestConversion(c), service.ErrRequestConversionRefused)
					if attempt == 0 && limit >= inline {
						before += topUp
					}
					require.Equal(t, before, meter.Outstanding())
					require.Equal(t, attempt, up.sends)
					break
				}
				var failover *service.UpstreamFailoverError
				require.ErrorAs(t, err, &failover)
				require.Equal(t, attempt+1, up.sends)
				reserved := pair
				if attempt == 0 && i == 0 {
					reserved = int64(len(key))
				}
				require.Equal(t, topUp+chargeBytes(st.kConv, roundUpGranule(reserved)), meter.Outstanding()-base)
				prompt := gjson.GetBytes(up.body, "prompt_cache_key").String()
				require.NotEmpty(t, prompt)
				require.True(t, prompt == gjson.GetBytes(up.body, "client_metadata.session_id").String())
				want := fmt.Sprintf("%016x", xxhash.Sum64String("k99:"+key))
				if i == 1 {
					require.True(t, prompt != key)
					sum := sha256.Sum256([]byte("u99:achatgpt:fixture:" + prompt))
					want = fmt.Sprintf("%x", sum[:8])
				} else {
					require.True(t, prompt == key)
				}
				require.Equal(t, want, up.header.Get("session_id"))
				require.Equal(t, want, up.header.Get("conversation_id"))
			}
			if tc.short == 0 {
				// Direct OAuth decoding must reuse the unscoped pair, not the
				// previous attempt's projection or another memory reservation.
				accounts[1].Extra = nil
				_, err := h.gatewayService.Forward(c.Request.Context(), c, &accounts[1], sk)
				var failover *service.UpstreamFailoverError
				require.ErrorAs(t, err, &failover)
				require.Equal(t, 3, up.sends)
				prompt := gjson.GetBytes(up.body, "prompt_cache_key").String()
				require.True(t, prompt != "" && prompt != key && prompt == gjson.GetBytes(up.body, "client_metadata.session_id").String())
				sum := sha256.Sum256([]byte("u99:achatgpt:fixture:" + key))
				require.Equal(t, fmt.Sprintf("%x", sum[:8]), up.header.Get("session_id"))
				require.Equal(t, topUp+chargeBytes(st.kConv, roundUpGranule(pair)), meter.Outstanding()-base)
			}
			releaseRequestBodySpool(c)
			require.Zero(t, meter.Outstanding())
		})
	}
}
