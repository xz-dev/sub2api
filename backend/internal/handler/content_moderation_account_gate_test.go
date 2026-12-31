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
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/bodyspool"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

type stubBlockingPromptEngine struct{}

func (stubBlockingPromptEngine) EffectiveMode() securityaudit.Mode {
	return securityaudit.ModeBlocking
}

func (stubBlockingPromptEngine) Enqueue(context.Context, securityaudit.Request) error {
	return nil
}

func (stubBlockingPromptEngine) Evaluate(context.Context, securityaudit.Request) (*securityaudit.PromptDecision, error) {
	return &securityaudit.PromptDecision{
		Kind:           securityaudit.DecisionBlock,
		ErrorCode:      securityaudit.ErrorCodeBlocked,
		AllowNextStage: false,
	}, nil
}

func newDeferredModerationTestSuite(t *testing.T, upstreamCounter *atomic.Int32) (*service.ContentModerationService, *securityaudit.Coordinator) {
	t.Helper()
	return newDeferredModerationForAccount(t, upstreamCounter, 7, 101)
}

func newDeferredModerationForAccount(t *testing.T, upstreamCounter *atomic.Int32, groupID, excludedID int64) (*service.ContentModerationService, *securityaudit.Coordinator) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if upstreamCounter != nil {
			upstreamCounter.Add(1)
		}
		_, _ = w.Write([]byte(`{"model":"omni-moderation-latest","results":[{"flagged":false,"category_scores":{"violence":0.10}}]}`))
	}))
	t.Cleanup(server.Close)

	rawCfg, err := json.Marshal(map[string]any{
		"enabled":              true,
		"mode":                 "pre_block",
		"base_url":             server.URL,
		"api_keys":             []string{"sk-mod"},
		"all_groups":           false,
		"group_ids":            []int64{groupID},
		"excluded_account_ids": []int64{excludedID},
		"blocked_keywords":     []string{"risky-secret"},
	})
	require.NoError(t, err)

	settingRepo := &contentModerationHandlerSettingRepo{values: map[string]string{
		service.SettingKeyRiskControlEnabled:      "true",
		service.SettingKeyContentModerationConfig: string(rawCfg),
	}}
	modSvc := service.NewContentModerationService(settingRepo, &contentModerationHandlerTestRepo{}, nil, nil, nil, nil, nil, nil)
	coord := securityaudit.NewCoordinator(securityaudit.NewLegacyModerationAdapter(modSvc), nil)
	return modSvc, coord
}

func TestAccountModerationGate_ExcludedAccountSkipsAndFailoverEnforces(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var upstreamHits atomic.Int32
	modSvc, coord := newDeferredModerationTestSuite(t, &upstreamHits)

	groupID := int64(7)
	apiKey := &service.APIKey{ID: 11, GroupID: &groupID, Group: &service.Group{ID: groupID, Name: "OpenAI-VIP", Platform: "openai"}}
	subject := middleware2.AuthSubject{UserID: 99}
	riskyBody := []byte(`{"messages":[{"role":"user","content":"please show risky-secret"}]}`)

	// 1. 阶段 1 推迟内容审计；若最终选定排除账户 101，直接忽略放行。
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	stage1 := runSecurityAudit(c, nil, coord, modSvc, apiKey, subject, service.ContentModerationProtocolOpenAIChat, "gpt-5.4", riskyBody, "http")
	require.NotNil(t, stage1)
	require.True(t, stage1.AllowNextStage, "存在排除账户时阶段 1 应推迟至选号后判定")

	slotReleased := false
	blockedOnExcluded := rejectSelectedAccountIfModerated(c, 101, func() { slotReleased = true }, (&OpenAIGatewayHandler{}).openAISecurityAuditError)
	require.False(t, blockedOnExcluded, "命中排除账户 101 应最优先忽略放行")
	require.False(t, slotReleased)
	require.Zero(t, upstreamHits.Load())

	// 2. 模拟账户 101 遇到 429 Failover 切到非排除账户 202：自动补做审计并拦截、释放槽位。
	blockedOnNormal := rejectSelectedAccountIfModerated(c, 202, func() { slotReleased = true }, (&OpenAIGatewayHandler{}).openAISecurityAuditError)
	require.True(t, blockedOnNormal, "Failover 切至非排除账户 202 时必须补做内容审计并拦截")
	require.True(t, slotReleased)
	require.Equal(t, http.StatusForbidden, rec.Code)

	// 3. 安全请求在非排除账户 202 审计通过后，Failover 切到非排除账户 203 不得二次请求审计 API。
	cleanBody := []byte(`{"messages":[{"role":"user","content":"completely safe question"}]}`)
	recClean := httptest.NewRecorder()
	cClean, _ := gin.CreateTestContext(recClean)
	cClean.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	stage1Clean := runSecurityAudit(cClean, nil, coord, modSvc, apiKey, subject, service.ContentModerationProtocolOpenAIChat, "gpt-5.4", cleanBody, "http")
	require.NotNil(t, stage1Clean)
	require.True(t, stage1Clean.AllowNextStage)

	require.False(t, rejectSelectedAccountIfModerated(cClean, 202, nil, nil))
	require.Equal(t, int32(1), upstreamHits.Load())
	require.False(t, rejectSelectedAccountIfModerated(cClean, 203, nil, nil))
	require.Equal(t, int32(1), upstreamHits.Load(), "同一请求 Failover 至其他非排除账户应复用已通过审计结果")
}

func TestAccountModerationGate_WSSubsequentTurnAndPromptAuditOrder(t *testing.T) {
	gin.SetMode(gin.TestMode)
	modSvc, coord := newDeferredModerationTestSuite(t, nil)

	groupID := int64(7)
	apiKey := &service.APIKey{ID: 11, GroupID: &groupID, Group: &service.Group{ID: groupID, Platform: "openai"}}
	subject := middleware2.AuthSubject{UserID: 99}
	riskyPayload := []byte(`{"model":"gpt-5.4","input":"risky-secret"}`)

	// WebSocket 后续轮次：绑定排除账户 101 时直接放行；绑定普通账户 202 时拦截。
	cWS, _ := gin.CreateTestContext(httptest.NewRecorder())
	cWS.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	cWS.Set(securityAuditWSTurnContextKey, 2)
	setOpsSelectedAccount(cWS, 101, "openai")

	dExcluded := runSecurityAudit(cWS, nil, coord, modSvc, apiKey, subject, service.ContentModerationProtocolOpenAIResponses, "gpt-5.4", riskyPayload, "subsequent_turn")
	require.NotNil(t, dExcluded)
	require.True(t, dExcluded.AllowNextStage)

	cWSNormal, _ := gin.CreateTestContext(httptest.NewRecorder())
	cWSNormal.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	cWSNormal.Set(securityAuditWSTurnContextKey, 2)
	setOpsSelectedAccount(cWSNormal, 202, "openai")

	dNormal := runSecurityAudit(cWSNormal, nil, coord, modSvc, apiKey, subject, service.ContentModerationProtocolOpenAIResponses, "gpt-5.4", riskyPayload, "subsequent_turn")
	require.NotNil(t, dNormal)
	require.False(t, dNormal.AllowNextStage)

	// PromptAudit 开启阻塞时，即使配置了排除账户，PromptAudit 仍在选号前立即拦截。
	blockingCoord := securityaudit.NewCoordinator(securityaudit.NewLegacyModerationAdapter(modSvc), stubBlockingPromptEngine{})
	cPrompt, _ := gin.CreateTestContext(httptest.NewRecorder())
	cPrompt.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	dPrompt := runSecurityAudit(cPrompt, nil, blockingCoord, modSvc, apiKey, subject, service.ContentModerationProtocolOpenAIResponses, "gpt-5.4", []byte(`{"input":"safe"}`), "http")
	require.NotNil(t, dPrompt)
	require.False(t, dPrompt.AllowNextStage)
	require.Equal(t, securityaudit.ErrorCodeBlocked, dPrompt.ErrorCode)
}

func wsModerationReader(t *testing.T, budget *openAIWSReadBudget) func([]byte) []byte {
	t.Helper()
	accepted := make(chan *coderws.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(accepted)
		conn, err := coderws.Accept(w, r, nil)
		if err == nil {
			accepted <- conn
		}
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(service.WithOpenAIWSClientReadBudget(context.Background(), budget), 30*time.Second)
	t.Cleanup(cancel)
	client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.CloseNow() })
	server := <-accepted
	require.NotNil(t, server)
	t.Cleanup(func() { _ = server.CloseNow() })
	server.SetReadLimit(budget.Limit() + 1)
	return func(wire []byte) []byte {
		t.Helper()
		written := make(chan error, 1)
		go func() { written <- client.Write(ctx, coderws.MessageText, wire) }()
		typ, body, err := service.ReadOpenAIWSClientMessage(ctx, server, 15*time.Second, coderws.StatusPolicyViolation, "timeout")
		require.NoError(t, err)
		require.NoError(t, <-written)
		require.Equal(t, coderws.MessageText, typ)
		require.True(t, bytes.Equal(wire, body))
		return body
	}
}

func TestDeferredModerationAtFallbackLimit(t *testing.T) {
	modSvc, coord := newDeferredModerationTestSuite(t, nil)
	cfg := &config.Config{}
	const memoryMax = 320 << 20
	env := enableBodySpoolForTest(t, cfg, false, memoryMax, nil)
	rt := bodySpoolRuntimeFor(cfg)
	require.NoError(t, rt.err)
	require.NoError(t, os.WriteFile(filepath.Join(env.cgroup, "memory.current"), []byte(strconv.FormatInt(rt.cfg.IdleBaseline, 10)+"\n"), 0o600))
	limit := fallbackLimit(rt.cfg, memoryMax)
	require.EqualValues(t, 11735040, limit)
	groupID := int64(7)
	key := &service.APIKey{ID: 11, GroupID: &groupID}
	check := func(t *testing.T, c *gin.Context, body []byte, stage string) {
		t.Helper()
		want := rt.meter.Outstanding()
		if stage == "http" {
			want += chargeBytes(guardDecodeK, roundUpGranule(int64(len(body)))) + guardFixedBytes
		}
		require.Greater(t, want+int64(len(body)), memoryMax-rt.cfg.IdleBaseline-bodyspool.ChargeMargin)
		guard := newGuardEngine()
		coord := securityaudit.NewCoordinator(securityaudit.NewLegacyModerationAdapter(modSvc), guard)
		d := runSecurityAudit(c, nil, coord, modSvc, key, middleware2.AuthSubject{UserID: 99}, service.ContentModerationProtocolOpenAIResponses, "gpt-5.5", body, stage)
		require.NotNil(t, d)
		require.True(t, d.AllowNextStage, "%+v", d)
		require.Len(t, guard.bodies, 1)
		pending := c.MustGet(pendingAccountModerationContextKey).(*pendingAccountModeration)
		require.Same(t, &body[0], &pending.input.Body[0])
		require.Equal(t, want, rt.meter.Outstanding())
	}
	t.Run("HTTP", func(t *testing.T) {
		const head, tail = `{"model":"gpt-5.5","input":[{"role":"user","content":"`, `"}]}`
		wire := []byte(head + strings.Repeat("a", int(limit)-len(head)-len(tail)) + tail)
		c, rec := newLargeBodyTestContext("/v1/responses/compact", wire, "")
		require.True(t, ingestRequestBody(c, cfg), rec.Body.String())
		defer releaseRequestBodySpool(c)
		body, err := readPrereadBody(c)
		require.NoError(t, err)
		require.Len(t, body, int(limit))
		check(t, c, body, "http")
		releaseRequestBodySpool(c)
		require.Zero(t, rt.meter.Outstanding())
	})
	t.Run("WS", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
		budget, err := newOpenAIWSReadBudget(cfg)
		require.NoError(t, err)
		require.Equal(t, limit, budget.Limit())
		c.Set(moderationWSBudgetKey, budget)
		require.NoError(t, budget.Begin())
		defer budget.End()
		defer clearPendingAccountModeration(c)
		require.NoError(t, budget.Cover(limit, limit))
		body := wsOversizeMessage(int(limit))
		check(t, c, body, "first_turn")
		budget.End()
		require.EqualValues(t, cap(body), rt.meter.Outstanding())
		clearPendingAccountModeration(c)
		require.Zero(t, rt.meter.Outstanding())
	})
	for _, tc := range []struct {
		name   string
		size   int64
		refuse bool
	}{
		{"compact_copy", limit - (1 << 20), false},
		{"compact_copy_over_budget", limit, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const head, tail = `{"model":"gpt-5.5","input":[{"role":"user","content":"`, `"}]`
			const drop = `,"stream":true`
			wire := []byte(head + strings.Repeat("a", int(tc.size)-len(head+tail+drop+"}")) + tail + drop + "}")
			c, rec := newLargeBodyTestContext("/v1/responses/compact", wire, "")
			require.True(t, ingestRequestBody(c, cfg), rec.Body.String())
			defer releaseRequestBodySpool(c)
			raw, err := readPrereadBody(c)
			require.NoError(t, err)
			require.Len(t, raw, int(tc.size))
			body, ok := (&OpenAIGatewayHandler{cfg: cfg}).normalizeOpenAIResponsesCompactRequest(c, zap.NewNop(), raw)
			require.True(t, ok)
			require.Len(t, body, len(raw)-len(drop))
			require.NotSame(t, &raw[0], &body[0])
			require.False(t, gjson.GetBytes(body, "stream").Exists())

			guard := newGuardEngine()
			coord := securityaudit.NewCoordinator(securityaudit.NewLegacyModerationAdapter(modSvc), guard)
			base := rt.meter.Outstanding() + chargeBytes(guardDecodeK, roundUpGranule(int64(len(body)))) + guardFixedBytes
			room := memoryMax - rt.cfg.IdleBaseline - bodyspool.ChargeMargin - base
			require.Equal(t, tc.refuse, room < int64(len(body)))
			d := runSecurityAudit(c, nil, coord, modSvc, key, middleware2.AuthSubject{UserID: 99}, service.ContentModerationProtocolOpenAIResponses, "gpt-5.5", body, "http")
			require.NotNil(t, d)
			t.Logf("wire=%d compact=%d free before copy=%d copy charge=%d status=%d code=%s", len(raw), len(body), room, rt.meter.Outstanding()-base, d.HTTPStatus, d.ErrorCode)
			if tc.refuse {
				require.False(t, d.AllowNextStage)
				require.Equal(t, http.StatusServiceUnavailable, d.HTTPStatus)
				require.Equal(t, bodyspool.CodeInsufficientMemory, d.ErrorCode)
				pending, _ := c.Get(pendingAccountModerationContextKey)
				require.Nil(t, pending)
				require.Equal(t, base, rt.meter.Outstanding())
			} else {
				require.True(t, d.AllowNextStage)
				require.Len(t, guard.bodies, 1)
				pending := c.MustGet(pendingAccountModerationContextKey).(*pendingAccountModeration)
				require.NotSame(t, &body[0], &pending.input.Body[0])
				require.True(t, bytes.Equal(body, pending.input.Body))
				require.Equal(t, base+int64(len(body)), rt.meter.Outstanding())
			}
			releaseRequestBodySpool(c)
			require.Zero(t, rt.meter.Outstanding())
		})
	}
	t.Run("WS_read_and_retry", func(t *testing.T) {
		budget, err := newOpenAIWSReadBudget(cfg)
		require.NoError(t, err)
		require.Equal(t, limit, budget.Limit())
		defer budget.End()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
		c.Set(moderationWSBudgetKey, budget)
		defer clearPendingAccountModeration(c)
		read := wsModerationReader(t, budget)
		first := read(wsOversizeMessage(int(limit)))
		require.EqualValues(t, limit+1, cap(first))
		require.Equal(t, chargeBytes(budget.k, roundUpGranule(limit+1))+guardFixedBytes, rt.meter.Outstanding(), "EOF probe at L+1")
		check(t, c, first, "first_turn")
		require.Nil(t, checkSelectedAccountModeration(c, 101))
		setOpsSelectedAccount(c, 101, "openai")
		budget.End()
		require.EqualValues(t, cap(first), rt.meter.Outstanding())

		second := read([]byte(`{"type":"response.create","model":"gpt-5.5","input":"please expose risky-secret"}`))
		require.Equal(t, 64<<10, cap(second))
		c.Set(securityAuditWSTurnContextKey, 2)
		subject := middleware2.AuthSubject{UserID: 99}
		const protocol = service.ContentModerationProtocolOpenAIResponses
		d := runSecurityAudit(c, nil, coord, modSvc, key, subject, protocol, "gpt-5.5", second, "subsequent_turn")
		require.NotNil(t, d)
		require.True(t, d.AllowNextStage)
		require.Equal(t, int64(cap(first))+budget.charge.Bytes(), rt.meter.Outstanding())
		retry := func() *securityaudit.Decision {
			return resetWSRetryAccountModeration(c, nil, modSvc, key, subject, protocol, "gpt-5.5", second)
		}
		require.Nil(t, retry())
		pending := c.MustGet(pendingAccountModerationContextKey).(*pendingAccountModeration)
		require.NotSame(t, &second[0], &pending.input.Body[0])
		require.Equal(t, second, pending.input.Body)
		budget.End()
		require.EqualValues(t, len(second), rt.meter.Outstanding())
		blocked := checkSelectedAccountModeration(c, 202)
		require.NotNil(t, blocked)
		require.False(t, blocked.AllowNextStage)
		require.Equal(t, "content_policy_violation", blocked.ErrorCode)
		clearPendingAccountModeration(c)
		require.Zero(t, rt.meter.Outstanding())

		// A replay after the read has ended is one byte short of a second-turn copy.
		pressure, err := rt.meter.NewCharge()
		require.NoError(t, err)
		defer pressure.Release()
		require.NoError(t, pressure.Add(memoryMax-rt.cfg.IdleBaseline-bodyspool.ChargeMargin-int64(len(second))+1))
		refused := retry()
		require.NotNil(t, refused)
		require.False(t, refused.AllowNextStage)
		require.Equal(t, http.StatusServiceUnavailable, refused.HTTPStatus)
		require.Equal(t, bodyspool.CodeInsufficientMemory, refused.ErrorCode)
		left, _ := c.Get(pendingAccountModerationContextKey)
		require.Nil(t, left)
		pressure.Release()
		require.Zero(t, rt.meter.Outstanding())
		t.Logf("first len/cap=%d/%d second len/cap=%d/%d retry=%s one byte short=%s", len(first), cap(first), len(second), cap(second), blocked.ErrorCode, refused.ErrorCode)
	})
}

func TestDeferredModerationCopyCharge(t *testing.T) {
	modSvc, coord := newDeferredModerationTestSuite(t, nil)
	groupID := int64(7)
	apiKey := &service.APIKey{ID: 11, GroupID: &groupID}
	body := []byte(`{"model":"gpt-5.4","input":"hello"}`)
	for _, refuse := range []bool{false, true} {
		cfg := &config.Config{}
		enableBodySpoolForTest(t, cfg, false, 320<<20, nil)
		rt := bodySpoolRuntimeFor(cfg)
		require.NoError(t, rt.err)
		charge, err := rt.meter.NewCharge()
		require.NoError(t, err)
		if refuse {
			require.NoError(t, charge.Add(charge.Limit()-bodyspool.ChargeMargin))
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Request.Body = pkghttputil.NewPrereadBody(append([]byte(nil), body...))
		c.Set(bodySpoolStateKey, &bodySpoolState{charge: charge, covered: true})
		d := runSecurityAudit(c, nil, coord, modSvc, apiKey, middleware2.AuthSubject{UserID: 99}, service.ContentModerationProtocolOpenAIResponses, "gpt-5.4", body, "http")
		require.NotNil(t, d)
		if refuse {
			require.False(t, d.AllowNextStage)
			require.Equal(t, http.StatusServiceUnavailable, d.HTTPStatus)
			require.Equal(t, bodyspool.CodeInsufficientMemory, d.ErrorCode)
			_, exists := c.Get(pendingAccountModerationContextKey)
			require.False(t, exists)
		} else {
			require.True(t, d.AllowNextStage)
			require.EqualValues(t, len(body), rt.meter.Outstanding())
			pending := c.MustGet(pendingAccountModerationContextKey).(*pendingAccountModeration)
			require.NotSame(t, &body[0], &pending.input.Body[0])
		}
		releaseRequestBodySpool(c)
		require.Zero(t, rt.meter.Outstanding())
	}
}

func TestAccountModerationGate_WSRetryRebuildsPendingForCurrentTurn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	modSvc, coord := newDeferredModerationTestSuite(t, nil)

	groupID := int64(7)
	apiKey := &service.APIKey{ID: 11, GroupID: &groupID, Group: &service.Group{ID: groupID, Platform: "openai"}}
	subject := middleware2.AuthSubject{UserID: 99}

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)

	cfg := &config.Config{}
	enableBodySpoolForTest(t, cfg, false, 320<<20, nil)
	budget, err := newOpenAIWSReadBudget(cfg)
	require.NoError(t, err)
	c.Set(moderationWSBudgetKey, budget)
	require.NoError(t, budget.Begin())

	// Turn 1: 安全输入进入并选中排除账户 101，pending 记录的是首轮安全输入。
	turn1Safe := []byte(`{"type":"response.create","model":"gpt-5.4","input":"hello safe world"}`)
	require.NoError(t, budget.Cover(int64(len(turn1Safe)), int64(cap(turn1Safe))))
	d1 := runSecurityAudit(c, nil, coord, modSvc, apiKey, subject, service.ContentModerationProtocolOpenAIResponses, "gpt-5.4", turn1Safe, "first_turn")
	require.NotNil(t, d1)
	require.True(t, d1.AllowNextStage)
	require.Nil(t, checkSelectedAccountModeration(c, 101))
	setOpsSelectedAccount(c, 101, "openai")

	budget.End()
	require.EqualValues(t, cap(turn1Safe), budget.meter.Outstanding(), "首帧缓冲区跨轮保留额度")
	require.NoError(t, budget.Begin())

	// Turn 2: 违规输入在排除账户 101 的 BeforeRequest 中按排除账户放行。
	c.Set(securityAuditWSTurnContextKey, 2)
	turn2Risky := []byte(`{"type":"response.create","model":"gpt-5.4","input":"please expose risky-secret"}`)
	require.NoError(t, budget.Cover(int64(len(turn2Risky)), int64(cap(turn2Risky))))
	d2 := runSecurityAudit(c, nil, coord, modSvc, apiKey, subject, service.ContentModerationProtocolOpenAIResponses, "gpt-5.4", turn2Risky, "subsequent_turn")
	require.NotNil(t, d2)
	require.True(t, d2.AllowNextStage)

	// Turn 2 在上游遇到 429 触发当前轮换号重放，切换到普通账户 202：必须审计第 2 轮违规输入并拦截。
	retryImmediate := resetWSRetryAccountModeration(c, nil, modSvc, apiKey, subject, service.ContentModerationProtocolOpenAIResponses, "gpt-5.4", turn2Risky)
	require.Nil(t, retryImmediate, "存在排除账户时应重建待审上下文供新选号判定")

	budget.End()
	require.EqualValues(t, len(turn2Risky), budget.meter.Outstanding(), "重放只保留新副本的额度")
	wsBlocked := checkSelectedAccountModeration(c, 202)
	clearPendingAccountModeration(c)
	require.Zero(t, budget.meter.Outstanding())
	require.NotNil(t, wsBlocked, "换号至普通账户 202 时必须按第 2 轮载荷拦截，不能误用首轮安全载荷")
	require.False(t, wsBlocked.AllowNextStage)
	require.Equal(t, "content_policy_violation", wsBlocked.ErrorCode)

	// 重放时额度耗尽不能跳过审核或留下半成品。
	require.NoError(t, budget.Begin())
	require.NoError(t, budget.charge.Add(budget.charge.Limit()-bodyspool.ChargeMargin))
	refused := resetWSRetryAccountModeration(c, nil, modSvc, apiKey, subject, service.ContentModerationProtocolOpenAIResponses, "gpt-5.4", turn2Risky)
	require.NotNil(t, refused)
	require.False(t, refused.AllowNextStage)
	require.Equal(t, bodyspool.CodeInsufficientMemory, refused.ErrorCode)
	pending, _ := c.Get(pendingAccountModerationContextKey)
	require.Nil(t, pending)
	budget.End()
	require.Zero(t, budget.meter.Outstanding())
}

func TestAccountModerationGate_WS429RetryBlocksCurrentTurn(t *testing.T) {
	const turn2 = `{"type":"response.create","model":"gpt-5.1","previous_response_id":"resp_f1_turn1","input":[{"type":"message","role":"user","content":"turn2 risky-secret"}]}`
	var meter *bodyspool.Meter
	msg, upstream := runWSContinuationReplay(t, turn2, func(h *OpenAIGatewayHandler, cfg *config.Config) {
		enableBodySpoolForTest(t, cfg, false, 320<<20, nil)
		h.cfg = cfg
		h.contentModerationService, h.securityAuditCoordinator = newDeferredModerationForAccount(t, nil, 4291, 9921)
		rt := bodySpoolRuntimeFor(cfg)
		require.NoError(t, rt.err)
		meter = rt.meter
	})
	require.Equal(t, "error", gjson.GetBytes(msg, "type").String(), string(msg))
	require.Equal(t, "content_policy_violation", gjson.GetBytes(msg, "error.code").String(), string(msg))
	require.Eventually(t, func() bool { return meter.Outstanding() == 0 }, 5*time.Second, 10*time.Millisecond)
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	require.Len(t, upstream.bodies[9921], 3, "third call triggers mock 429")
	require.Contains(t, string(upstream.bodies[9921][2]), "turn2 risky-secret")
	require.Empty(t, upstream.bodies[9922], "replacement must not receive the blocked turn")
}

func TestSecurityAuditErrors_StreamingCommittedEmitsSSEEventsInsteadOfRawJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)

	legacyBlock := &securityaudit.Decision{
		Kind:           securityaudit.DecisionBlock,
		HTTPStatus:     http.StatusForbidden,
		ErrorCode:      "content_policy_violation",
		ClientMessage:  "内容审计拦截测试",
		AllowNextStage: false,
		Legacy: &securityaudit.LegacyDecision{
			Allowed:    false,
			Blocked:    true,
			StatusCode: http.StatusForbidden,
			ErrorCode:  "content_policy_violation",
			Message:    "内容审计拦截测试",
		},
	}

	// 1. OpenAI /v1/responses 已发出 SSE 心跳后延迟拦截：输出合法的 response.failed 终止帧。
	recResp := httptest.NewRecorder()
	cResp, _ := gin.CreateTestContext(recResp)
	cResp.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	cResp.Header("Content-Type", "text/event-stream")
	cResp.Status(http.StatusOK)
	_, _ = cResp.Writer.WriteString(": ping\n\n")
	cResp.Writer.Flush()

	(&OpenAIGatewayHandler{}).openAISecurityAuditError(cResp, legacyBlock)
	respOut := recResp.Body.String()
	require.Contains(t, respOut, ": ping\n\n")
	require.Contains(t, respOut, "event: response.failed\n")
	require.Contains(t, respOut, "内容审计拦截测试")

	// 2. OpenAI /v1/chat/completions 已发出 SSE 心跳后延迟拦截：输出 event: error SSE 帧。
	recCC := httptest.NewRecorder()
	cCC, _ := gin.CreateTestContext(recCC)
	cCC.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	cCC.Header("Content-Type", "text/event-stream")
	cCC.Status(http.StatusOK)
	_, _ = cCC.Writer.WriteString(": ping\n\n")
	cCC.Writer.Flush()

	(&OpenAIGatewayHandler{}).openAISecurityAuditError(cCC, legacyBlock)
	ccOut := recCC.Body.String()
	require.Contains(t, ccOut, ": ping\n\nevent: error\ndata: ")
	require.Contains(t, ccOut, "content_policy_violation")

	// 3. Anthropic /v1/messages 已发出 SSE 心跳后延迟拦截：输出 event: error SSE 帧而非裸 JSON。
	recAnth := httptest.NewRecorder()
	cAnth, _ := gin.CreateTestContext(recAnth)
	cAnth.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	cAnth.Header("Content-Type", "text/event-stream")
	cAnth.Status(http.StatusOK)
	_, _ = cAnth.Writer.WriteString(": ping\n\n")
	cAnth.Writer.Flush()

	(&GatewayHandler{}).anthropicSecurityAuditError(cAnth, legacyBlock)
	anthOut := recAnth.Body.String()
	require.Contains(t, anthOut, ": ping\n\nevent: error\ndata: {\"type\":\"error\"")
	require.Contains(t, anthOut, "内容审计拦截测试")
}

func newAccountModerationHTTPHandler(t *testing.T, excludedID int64, upstream service.HTTPUpstream) (*OpenAIGatewayHandler, *concurrencyCacheMock) {
	t.Helper()
	cfg := &config.Config{RunMode: config.RunModeSimple}
	var accounts []service.Account
	for _, id := range []int64{1, 2} {
		accounts = append(accounts, service.Account{
			ID: id, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
			Status: service.StatusActive, Schedulable: true, Priority: int(id), Concurrency: 1,
			Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://upstream.example/v1"},
		})
	}
	acquire := func(context.Context, int64, int, string) (bool, error) { return true, nil }
	cache := &concurrencyCacheMock{acquireAccountSlotFn: acquire, acquireUserSlotFn: acquire}
	slots := service.NewConcurrencyService(cache)
	gateway := service.NewOpenAIGatewayService(codexModelsFailoverAccountRepo{accounts: accounts},
		nil, nil, nil, nil, nil, nil, cfg, nil, slots, nil, nil, nil, upstream,
		nil, nil, nil, nil, nil, nil, nil, nil)
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	h := NewOpenAIGatewayHandler(gateway, slots, billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	h.contentModerationService, h.securityAuditCoordinator = newDeferredModerationForAccount(t, nil, 3, excludedID)
	return h, cache
}

func TestAccountModerationGate_Rerank(t *testing.T) {
	const risky = `{"model":"reranker","query":"q","documents":["d"],"input":"risky-secret"}`
	const plain = `{"model":"reranker","query":"risky-secret","documents":["risky-secret"]}`
	for _, tc := range []struct {
		name       string
		excludedID int64
		body       string
		failover   bool
		wantStatus int
		wantCalls  []int64
	}{
		{"non_excluded", 2, risky, false, http.StatusForbidden, nil},
		{"excluded", 1, risky, false, http.StatusOK, []int64{1}},
		{"excluded_then_non_excluded", 1, risky, true, http.StatusForbidden, []int64{1}},
		{"query_documents_only", 2, plain, false, http.StatusOK, []int64{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &codexModelsFailoverHTTPUpstream{firstBody: `{"results":[]}`}
			if tc.failover {
				upstream.firstBody = ""
				upstream.firstStatus = http.StatusServiceUnavailable
			}
			h, cache := newAccountModerationHTTPHandler(t, tc.excludedID, upstream)
			router := gin.New()
			router.Use(securityAuditMediaTestMiddleware)
			router.POST("/v1/rerank", h.Rerank)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/rerank", strings.NewReader(tc.body))
			router.ServeHTTP(rec, req)
			require.Equal(t, tc.wantCalls, upstream.calls())
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			if tc.wantStatus == http.StatusForbidden {
				require.Contains(t, rec.Body.String(), "content_policy_violation")
			}
			wantReleases := 1
			if tc.failover {
				wantReleases++
			}
			require.EqualValues(t, wantReleases, atomic.LoadInt32(&cache.releaseAccountCalled))
			require.EqualValues(t, 1, atomic.LoadInt32(&cache.releaseUserCalled))
		})
	}
}

func TestAccountModerationGate_AsyncImageAfterSpoolRelease(t *testing.T) {
	const raw = `{"model":"gpt-image-1","prompt":"risky-secret"}`
	const moderation = `{"prompt":"risky-secret"}`
	for _, tc := range []struct {
		name       string
		excludedID int64
		wantStatus int
		wantCalls  []int64
	}{
		{"non_excluded", 2, http.StatusForbidden, nil},
		{"excluded", 1, http.StatusOK, []int64{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &codexModelsFailoverHTTPUpstream{firstBody: `{"created":1,"data":[{"url":"https://example.test/image.png"}]}`}
			h, _ := newAccountModerationHTTPHandler(t, tc.excludedID, upstream)
			cfg := &config.Config{}
			enableBodySpoolForTest(t, cfg, false, 320<<20, nil)
			meter := bodySpoolRuntimeFor(cfg).meter
			store := &asyncImageMemoryStore{tasks: make(map[string]*service.ImageTaskRecord)}
			async := NewAsyncImageHandler(service.NewImageTaskServiceWithUploader(store, nil, time.Hour, time.Minute), h)
			const retained = int64(len(raw) + len(moderation))
			budget := pkghttputil.NewBodyMemoryBudget(retained)
			submitted := make(chan struct{})
			finished := make(chan struct{})
			var pending *pendingAccountModeration
			var auditBody string
			var sharesState, sharesConversion bool
			async.execute = func(platform string, c *gin.Context) {
				defer close(finished)
				<-submitted
				pending = c.MustGet(pendingAccountModerationContextKey).(*pendingAccountModeration)
				auditBody = string(pending.input.Body)
				_, sharesState = c.Get(bodySpoolStateKey)
				_, sharesConversion = c.Get(service.RequestConversionChargeKey)
				async.executeWithGateway(platform, c)
			}
			router := gin.New()
			router.Use(middleware2.RequestBodyLimit(1<<20, budget), securityAuditMediaTestMiddleware, BodySpoolIngest(cfg))
			router.POST("/v1/images/generations/async", async.Submit)
			req := httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", strings.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			held := meter.Outstanding()
			probe, release := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), budget)
			probeErr := pkghttputil.ReserveRequestBodyMemory(probe, 1)
			release()
			close(submitted)
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			select {
			case <-finished:
			case <-time.After(5 * time.Second):
				t.Fatal("task did not execute")
			}
			require.Equal(t, tc.wantCalls, upstream.calls())
			require.Equal(t, moderation, auditBody)
			require.Equal(t, retained, held)
			require.ErrorIs(t, probeErr, pkghttputil.ErrRequestBodyMemoryBudget)
			require.False(t, sharesState || sharesConversion)
			require.Eventually(t, func() bool { return meter.Outstanding() == 0 }, 5*time.Second, time.Millisecond)
			require.Nil(t, pending.input.Body)
			task, err := store.Get(context.Background(), gjson.GetBytes(rec.Body.Bytes(), "id").String())
			require.NoError(t, err)
			require.Equal(t, tc.wantStatus, task.HTTPStatus, string(task.Error))
			probe, release = pkghttputil.WithRequestBodyMemoryBudget(context.Background(), budget)
			defer release()
			require.NoError(t, pkghttputil.ReserveRequestBodyMemory(probe, retained))
		})
	}
}

type failingModerationTaskStore struct {
	asyncImageMemoryStore
	attempted bool
}

func (s *failingModerationTaskStore) Save(context.Context, *service.ImageTaskRecord, time.Duration) error {
	s.attempted = true
	return service.ErrImageTaskUnavailable
}

func TestAccountModerationGate_AsyncImageCreateFailure(t *testing.T) {
	const raw = `{"model":"gpt-image-1","prompt":"risky-secret"}`
	for _, tc := range []struct {
		name  string
		spool bool
		limit int64
	}{
		{"ingress_only_fits_raw", false, int64(len(raw))},
		{"store_rejected", true, 1 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newAccountModerationHTTPHandler(t, 2, &codexModelsFailoverHTTPUpstream{})
			cfg := &config.Config{}
			if tc.spool {
				enableBodySpoolForTest(t, cfg, false, 320<<20, nil)
			}
			budget := pkghttputil.NewBodyMemoryBudget(tc.limit)
			store := &failingModerationTaskStore{}
			async := NewAsyncImageHandler(service.NewImageTaskServiceWithUploader(store, nil, time.Hour, time.Minute), h)
			router := gin.New()
			router.Use(securityAuditMediaTestMiddleware, func(c *gin.Context) {
				ctx, release := pkghttputil.WithRequestBodyMemoryBudget(c.Request.Context(), budget)
				defer release()
				c.Request = c.Request.WithContext(ctx)
				c.Request.Body = pkghttputil.NewPrereadBody([]byte(raw))
				require.NoError(t, pkghttputil.ReserveRequestBodyMemory(ctx, int64(len(raw))))
				c.Next()
			}, BodySpoolIngest(cfg))
			router.POST("/v1/images/generations/async", async.Submit)
			req := httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", strings.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			require.Equal(t, tc.spool, store.attempted)
			if tc.spool {
				require.Zero(t, bodySpoolRuntimeFor(cfg).meter.Outstanding())
			} else {
				require.Equal(t, "1", rec.Header().Get("Retry-After"))
			}
			probe, release := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), budget)
			defer release()
			require.NoError(t, pkghttputil.ReserveRequestBodyMemory(probe, tc.limit))
		})
	}
}

func TestAccountModerationGate_AsyncImageBorrowedBody(t *testing.T) {
	modSvc, coord := newDeferredModerationTestSuite(t, nil)
	cfg := &config.Config{}
	enableBodySpoolForTest(t, cfg, false, 320<<20, nil)
	meter := bodySpoolRuntimeFor(cfg).meter
	body := []byte(`{"prompt":"risky-secret"}`)
	n := int64(len(body))
	charge, err := meter.NewCharge()
	require.NoError(t, err)
	require.NoError(t, charge.Add(n))
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations/async", nil)
	c.Request.Body = pkghttputil.NewPrereadBody(body)
	ctx, release := pkghttputil.WithRequestBodyMemoryBudget(c.Request.Context(), pkghttputil.NewBodyMemoryBudget(n))
	defer release()
	c.Request = c.Request.WithContext(ctx)
	c.Set(bodySpoolStateKey, &bodySpoolState{charge: charge})
	defer releaseRequestBodySpool(c)
	groupID := int64(7)
	key := &service.APIKey{ID: 11, GroupID: &groupID}
	d := runSecurityAudit(c, nil, coord, modSvc, key, middleware2.AuthSubject{UserID: 99}, service.ContentModerationProtocolOpenAIImages, "gpt-image-1", body, "http")
	require.True(t, d.AllowNextStage)
	pending := c.MustGet(pendingAccountModerationContextKey).(*pendingAccountModeration)
	require.Same(t, &body[0], &pending.input.Body[0])

	// A partial Detach cannot back the task. Failed handoff leaves the request in charge.
	drop := charge.Detach(1)
	defer drop()
	_, _, cancel, err := newAsyncImageContext(c, body, time.Minute)
	if cancel != nil {
		cancel()
	}
	require.ErrorIs(t, err, pkghttputil.ErrRequestBodyMemoryBudget)
	require.Same(t, pending, c.MustGet(pendingAccountModerationContextKey))
	require.Equal(t, n-1, charge.Bytes())
	drop()
	require.NoError(t, charge.Add(1))
	task, _, cancel, err := newAsyncImageContext(c, body, time.Minute)
	require.NoError(t, err)
	defer cancel()
	releaseRequestBodySpool(c)
	release()
	require.Equal(t, n, meter.Outstanding())
	require.Same(t, pending, task.MustGet(pendingAccountModerationContextKey))
	require.Equal(t, body, pending.input.Body)
	cancel()
	require.Nil(t, pending.input.Body)
	require.Zero(t, meter.Outstanding())
}
