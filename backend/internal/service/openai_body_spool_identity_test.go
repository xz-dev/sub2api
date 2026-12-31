//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/bodyspool"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCanonicalIdentityFallbackAndPassthrough(t *testing.T) {
	key := "data:," + strings.Repeat("x", bodyspool.DefaultThreshold)
	raw := []byte(`{"model":"gpt-5.1","stream":false,"instructions":"test","input":"test","prompt_cache_key":"` + key + `","client_metadata":{"session_id":"` + key + `"}}`)
	path := filepath.Join(t.TempDir(), "spool")
	require.NoError(t, os.Mkdir(path, 0o700))
	dir, err := bodyspool.OpenDir(path, 1)
	require.NoError(t, err)
	file, err := dir.Create()
	require.NoError(t, err)
	defer file.Close()
	sp, sk, err := bodyspool.Ingest(bytes.NewReader(raw), file, bodyspool.Options{KeepPrefix: bodyspool.DefaultKeepPrefix})
	require.NoError(t, err)
	require.Equal(t, 2, sp.Blobs())
	c := ginWithSpool(sp, "")
	prompt := gjson.GetBytes(sk, "prompt_cache_key").String()
	session := gjson.GetBytes(sk, "client_metadata.session_id").String()
	require.NotEqual(t, prompt, session)
	_, _, err = resolveCodexIdentity(c, prompt, session)
	require.ErrorIs(t, err, bodyspool.ErrMarkerUnresolved)

	// The API-key passthrough must splice the original body with no identity budget.
	up := &httpUpstreamRecorder{err: errors.New("fixture failover")}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: up}
	api := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture"}, Extra: map[string]any{"openai_passthrough": true, "openai_responses_mode": "force_responses"}}
	_, err = svc.Forward(c.Request.Context(), c, api, sk)
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
	require.Len(t, up.requests, 1)
	require.True(t, bytes.Equal(raw, up.lastBody))
	require.EqualValues(t, len(raw), up.lastReq.ContentLength)

	// A missing instructions field schedules a real raw edit before the OAuth
	// map decode. This is the successful edit path, not a forced patch error.
	oauth := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "fixture", "chatgpt_account_id": "fixture"}}
	patchedInput := bytes.Replace(sk, []byte(`"instructions":"test",`), nil, 1)
	forward := func(deny bool) {
		t.Helper()
		ctx := ginWithSpool(sp, "")
		origin := &httpUpstreamRecorder{err: errors.New("fixture failover")}
		gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: origin}
		charged := false
		ctx.Set(RequestConversionChargeKey, func() error { charged = true; return nil })
		reservations := 0
		SetRequestIdentityCharge(ctx, func(n int64) error {
			require.True(t, charged)
			require.Empty(t, origin.requests)
			require.EqualValues(t, 2*len(key), n)
			reservations++
			if deny {
				return ErrRequestConversionRefused
			}
			return nil
		})
		defer SetRequestIdentityCharge(ctx, nil)
		_, err := gateway.Forward(ctx.Request.Context(), ctx, oauth, patchedInput)
		require.Equal(t, 1, reservations)
		if deny {
			require.ErrorIs(t, err, ErrRequestConversionRefused)
			require.Empty(t, origin.requests)
			return
		}
		var failure *UpstreamFailoverError
		require.ErrorAs(t, err, &failure)
		require.Len(t, origin.requests, 1)
		require.NotEmpty(t, gjson.GetBytes(origin.lastBody, "instructions").String())
		want := scopeCodexAccountIdentityValue(oauth, 0, "session", key)
		require.Equal(t, want, gjson.GetBytes(origin.lastBody, "prompt_cache_key").String())
		require.Equal(t, want, gjson.GetBytes(origin.lastBody, "client_metadata.session_id").String())
		wantHeader := isolateOpenAIUpstreamSessionID(0, oauth, key)
		require.Equal(t, wantHeader, origin.lastReq.Header.Get("session_id"))
		require.Equal(t, wantHeader, origin.lastReq.Header.Get("conversation_id"))
	}
	forward(false)

	charged := false
	c.Set(RequestConversionChargeKey, func() error { charged = true; return nil })
	var reserved int64
	SetRequestIdentityCharge(c, func(n int64) error {
		require.True(t, charged)
		reserved += n
		return nil
	})
	for _, bad := range []string{prompt + "tail", prompt + session, prompt[:len(prompt)-1]} {
		_, _, err := resolveCodexIdentity(c, bad, session)
		require.ErrorIs(t, err, bodyspool.ErrMarkerUnresolved)
	}
	require.Zero(t, reserved)
	charged = false

	// Helper-only fallback: Forward does not schedule this edit under an array.
	view := newOpenAIRequestView(bytes.Replace(sk, []byte(`"stream":false`), []byte(`"reasoning":[1]`), 1))
	view.MarkPatchSet("reasoning.effort", "none")
	_, err = view.ApplyPatches(context.Background())
	require.Error(t, err)
	decoded, err := view.DecodeFullBody(RequestConversionCharger(c))
	require.NoError(t, err)
	require.True(t, charged)
	view.MovePatchesTo(decoded)
	require.NoError(t, restoreCodexIdentity(c, decoded))
	require.True(t, key == decoded["prompt_cache_key"])
	require.True(t, key == decoded["client_metadata"].(map[string]any)["session_id"])
	require.EqualValues(t, 2*len(key), reserved)
	require.NoError(t, sp.Close())
	// With a closed spool and a fresh cache, refusal must win over a read error.
	forward(true)
	// Reuse original strings across namespaces, without rereading the file.
	for _, id := range []string{"first", "second"} {
		account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": id}}
		got, changed, err := applyCodexAccountIdentityClientMetadataRawForRequest(c, sk, account, 99, "")
		require.NoError(t, err)
		require.True(t, changed)
		want := scopeCodexAccountIdentityValue(account, 99, "session", key)
		require.Equal(t, want, gjson.GetBytes(got, "prompt_cache_key").String())
		require.Equal(t, want, gjson.GetBytes(got, "client_metadata.session_id").String())
	}
	require.EqualValues(t, 2*len(key), reserved)
	SetRequestIdentityCharge(c, nil)
	_, _, err = resolveCodexIdentity(c, prompt, session)
	require.ErrorIs(t, err, bodyspool.ErrMarkerUnresolved)
	SetRequestIdentityCharge(c, func(int64) error { return ErrRequestConversionRefused })
	_, _, err = resolveCodexIdentity(c, prompt, session)
	require.ErrorIs(t, err, ErrRequestConversionRefused)
}
