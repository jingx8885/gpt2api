// Package service 生成任务编排：创建 → 预扣 → 调度账号 → 调用 provider → 结算 / 退款。
//
// 当前实现为同步 inline 执行（开发期）。生产建议替换为 asynq 投递到 worker。
package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/kleinai/backend/internal/model"
	"github.com/kleinai/backend/internal/provider"
	"github.com/kleinai/backend/internal/repo"
	"github.com/kleinai/backend/pkg/crypto"
	"github.com/kleinai/backend/pkg/errcode"
	"github.com/kleinai/backend/pkg/jwtpayload"
	"github.com/kleinai/backend/pkg/logger"
)

const codexOAuthClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
const generationResultURLMaxLen = 512
const generationLogPromptMaxLen = 240

type generationTaskRepo interface {
	GetByIdem(ctx context.Context, userID uint64, idem string) (*model.GenerationTask, error)
	Create(ctx context.Context, t *model.GenerationTask) error
	SetFailed(ctx context.Context, taskID, reason string) error
	SetRunning(ctx context.Context, taskID string, accountID uint64) error
	SetSucceeded(ctx context.Context, taskID string, results []*model.GenerationResult) error
	CreateUpstreamLog(ctx context.Context, log *model.GenerationUpstreamLog) error
}

// GenerationService 生成调度服务。
type GenerationService struct {
	db        *gorm.DB
	repo      generationTaskRepo
	pool      *AccountPool
	billing   *BillingService
	providers map[string]provider.Provider // key: "gpt" / "grok"
	priceFn   PriceFunc
	aes       *crypto.AESGCM // 用于解密 account.credential_enc
	proxySvc  *ProxyService
	cfg       *SystemConfigService
}

// PriceFunc 模型计费：返回单次成本（点 *100）。
type PriceFunc func(modelCode string, kind provider.Kind, params map[string]any) int64

// NewGenerationService 构造。aes 必须非空（账号凭证加密强制）。
func NewGenerationService(db *gorm.DB, r *repo.GenerationRepo, pool *AccountPool, billing *BillingService, providers map[string]provider.Provider, priceFn PriceFunc, aes *crypto.AESGCM, proxySvc *ProxyService, cfg *SystemConfigService) *GenerationService {
	return &GenerationService{
		db:        db,
		repo:      r,
		pool:      pool,
		billing:   billing,
		providers: providers,
		priceFn:   priceFn,
		aes:       aes,
		proxySvc:  proxySvc,
		cfg:       cfg,
	}
}

// CreateRequest 创建生成请求 DTO（被 handler 填充）。
type CreateRequest struct {
	UserID    uint64
	APIKeyID  *uint64
	Kind      provider.Kind
	Mode      provider.Mode
	ModelCode string
	Provider  string
	Prompt    string
	NegPrompt string
	Params    map[string]any
	RefAssets []string
	Count     int
	IdemKey   string
	ClientIP  string
}

// Create 同步创建 + 触发任务。返回最终 task。
func (s *GenerationService) Create(ctx context.Context, req CreateRequest) (*model.GenerationTask, error) {
	if req.Count <= 0 {
		req.Count = 1
	}
	if req.IdemKey == "" {
		req.IdemKey = uuid.NewString()
	}

	if existing, err := s.repo.GetByIdem(ctx, req.UserID, req.IdemKey); err == nil && existing != nil {
		return existing, nil
	}

	cost := int64(0)
	if s.priceFn != nil {
		cost = s.priceFn(req.ModelCode, req.Kind, req.Params) * int64(req.Count)
	}
	if cost < 0 {
		return nil, errcode.InvalidParam.WithMsg("model price not configured")
	}

	taskID := newULID()
	req.RefAssets = s.normalizeInputRefs(ctx, &model.GenerationTask{TaskID: taskID}, req.RefAssets)
	req.Params = compactLargeInlineParams(req.Params)
	paramsJSON, _ := json.Marshal(req.Params)
	var refJSON *string
	if len(req.RefAssets) > 0 {
		b, _ := json.Marshal(req.RefAssets)
		s := string(b)
		refJSON = &s
	}
	t := &model.GenerationTask{
		TaskID:       taskID,
		UserID:       req.UserID,
		Kind:         string(req.Kind),
		Mode:         string(req.Mode),
		ModelCode:    req.ModelCode,
		Prompt:       req.Prompt,
		Params:       string(paramsJSON),
		RefAssets:    refJSON,
		Count:        req.Count,
		CostPoints:   cost,
		IdemKey:      req.IdemKey,
		Provider:     req.Provider,
		Status:       model.GenStatusPending,
		FromAPIKeyID: req.APIKeyID,
	}
	if req.NegPrompt != "" {
		ng := req.NegPrompt
		t.NegPrompt = &ng
	}
	if req.ClientIP != "" {
		ip := req.ClientIP
		t.ClientIP = &ip
	}

	if err := s.repo.Create(ctx, t); err != nil {
		return nil, errcode.DBError.Wrap(err)
	}
	logger.FromCtx(ctx).Info("generation.task_created",
		append(generationTaskBaseFields(t), generationTaskDetailFields(t, req.Params, req.RefAssets)...)...,
	)

	if cost > 0 {
		if err := s.billing.PreDeduct(ctx, PreDeductReq{
			UserID:     req.UserID,
			TaskID:     taskID,
			Kind:       string(req.Kind),
			ModelCode:  req.ModelCode,
			Count:      req.Count,
			UnitPoints: cost / int64(req.Count),
		}); err != nil {
			_ = s.repo.SetFailed(ctx, taskID, err.Error())
			return nil, err
		}
	}

	go s.runTask(context.Background(), t)
	return t, nil
}

// runTask 后台执行：取池中账号 → 调 provider → 结算 / 退款。
func (s *GenerationService) runTask(ctx context.Context, t *model.GenerationTask) {
	log := logger.L().With(
		generationTaskBaseFields(t)...,
	)

	prov, ok := s.providers[t.Provider]
	if !ok {
		s.failTask(ctx, t, "provider not registered: "+t.Provider)
		return
	}

	var params map[string]any
	_ = json.Unmarshal([]byte(t.Params), &params)
	var refs []string
	if t.RefAssets != nil {
		_ = json.Unmarshal([]byte(*t.RefAssets), &refs)
	}
	refs = s.normalizeInputRefs(ctx, t, refs)
	log.Info("generation.task_started", generationTaskDetailFields(t, params, refs)...)

	timeout := 5 * time.Minute
	if t.Kind == "video" {
		timeout = 15 * time.Minute
	}
	if t.Provider == model.ProviderGPT && t.Kind == string(provider.KindImage) && strings.EqualFold(t.ModelCode, "gpt-image-2") && shouldUseGPTWebRoute(params) {
		timeout = 10 * time.Minute
	}
	maxAttempts := 3
	retryDelay := 800 * time.Millisecond
	if s.cfg != nil {
		timeout = s.cfg.RetryTimeout(ctx, timeout)
		maxAttempts = s.cfg.RetryMaxAttempts(ctx)
		retryDelay = s.cfg.RetryBaseDelay(ctx)
	}
	var acc *model.Account
	var res *provider.Result
	var lastErr error
	releaseAcc := func(a *model.Account) {
		if a != nil {
			s.pool.Release(a.ID)
		}
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		picked, err := s.pickAccountForTask(ctx, t, params)
		if err != nil {
			if lastErr != nil {
				s.failTask(ctx, t, fmt.Sprintf("provider call: %v", lastErr))
			} else {
				s.failTask(ctx, t, fmt.Sprintf("pick account: %v", err))
			}
			return
		}
		acc = picked
		if err := s.repo.SetRunning(ctx, t.TaskID, acc.ID); err != nil {
			log.Warn("set running failed", zap.Error(err))
		}
		log.Info("generation.account_selected", zap.Uint64("account_id", acc.ID), zap.Int("attempt", attempt))

		provReq := &provider.Request{
			TaskID:    t.TaskID,
			Kind:      provider.Kind(t.Kind),
			Mode:      provider.Mode(t.Mode),
			ModelCode: t.ModelCode,
			Prompt:    t.Prompt,
			Params:    params,
			RefAssets: refs,
			Count:     t.Count,
			Account:   acc,
		}
		if s.cfg != nil {
			provReq.WebHTTPVersion = s.cfg.GPTWebHTTPVersion(ctx)
		}
		provReq.UpstreamLog = s.makeUpstreamLogger(t, acc)
		if t.NegPrompt != nil {
			provReq.NegPrompt = *t.NegPrompt
		}
		if acc.BaseURL != nil {
			provReq.BaseURL = *acc.BaseURL
		} else if accountRequiresCodexRoute(t, params) && isCodexOAuthAccount(acc) {
			provReq.BaseURL = "https://chatgpt.com/backend-api/codex"
		}
		if proxyURL, perr := s.resolveProxyURL(ctx, acc); perr == nil {
			provReq.ProxyURL = proxyURL
		} else {
			log.Warn("resolve proxy failed", zap.Error(perr))
		}
		if s.aes != nil {
			cred, derr := s.providerCredential(ctx, acc, provReq.ProxyURL)
			if derr != nil {
				lastErr = derr
				if isFatalOAuthRefreshError(derr) {
					s.disableProviderAccount(ctx, acc, derr.Error())
				} else {
					s.markProviderFailed(ctx, acc, derr.Error(), 30*time.Minute)
				}
				releaseAcc(acc)
				acc = nil
				if attempt == maxAttempts || !retryableProviderError(derr) {
					s.failTask(ctx, t, fmt.Sprintf("provider call: %v", derr))
					return
				}
				sleepBeforeRetry(ctx, retryDelay, attempt)
				continue
			}
			provReq.Credential = cred
		}

		rctx, cancel := context.WithTimeout(ctx, timeout)
		out, err := prov.Generate(rctx, provReq)
		cancel()
		if err == nil {
			res = out
			fields := []zap.Field{zap.Uint64("account_id", acc.ID), zap.Int("attempt", attempt), zap.Int("result_count", len(out.Assets)), zap.Duration("latency", out.Latency)}
			fields = append(fields, providerAssetSummaryFields(out.Assets)...)
			log.Info("generation.provider_succeeded", fields...)
			break
		}
		lastErr = err
		if isUsageLimitReachedError(err) {
			s.markProviderQuotaLimited(ctx, acc, err.Error(), usageLimitResetAt(err))
		} else if isChatGPTWebChallengeError(err) {
			s.markProviderTransientCooldown(ctx, acc, err.Error(), providerCooldown(err))
		} else if isChatGPTWebContentPolicyError(err) {
			// Prompt-level upstream refusals should fail the task, not punish the account.
		} else if isTransientProviderPathError(t.Provider, err) {
			s.pool.MarkTransientFailed(ctx, acc.ID, err.Error())
		} else {
			cooldown := providerCooldown(err)
			s.markProviderFailed(ctx, acc, err.Error(), cooldown)
		}
		log.Warn("generation.provider_failed", zap.Uint64("account_id", acc.ID), zap.Int("attempt", attempt), zap.Error(err))
		releaseAcc(acc)
		acc = nil
		if attempt == maxAttempts || !retryableProviderError(err) {
			s.failTask(ctx, t, fmt.Sprintf("provider call: %v", err))
			return
		}
		log.Warn("provider retrying with next account", zap.Int("attempt", attempt), zap.Uint64("account_id", picked.ID), zap.Error(err))
		sleepBeforeRetry(ctx, retryDelay, attempt)
	}
	if res == nil {
		releaseAcc(acc)
		if lastErr != nil {
			s.failTask(ctx, t, fmt.Sprintf("provider call: %v", lastErr))
		} else {
			s.failTask(ctx, t, "provider call failed")
		}
		return
	}
	releaseAcc(acc)
	s.pool.MarkUsed(ctx, acc.ID)

	results := make([]*model.GenerationResult, 0, len(res.Assets))
	for i, a := range res.Assets {
		gr := &model.GenerationResult{
			TaskID: t.TaskID,
			UserID: t.UserID,
			Kind:   t.Kind,
			Seq:    int8(i),
			URL:    a.URL,
			Width:  intPtr(a.Width),
			Height: intPtr(a.Height),
		}
		if a.ThumbURL != "" {
			s := a.ThumbURL
			gr.ThumbURL = &s
		}
		if a.DurationMs > 0 {
			d := a.DurationMs
			gr.DurationMs = &d
		}
		if a.SizeBytes > 0 {
			b := a.SizeBytes
			gr.SizeBytes = &b
		}
		if len(a.Meta) > 0 {
			b, _ := json.Marshal(a.Meta)
			s := string(b)
			gr.Meta = &s
		}
		results = append(results, gr)
	}
	if err := s.cacheResultAssets(ctx, t, acc, results); err != nil {
		log.Warn("generation.cache_failed", zap.Uint64("account_id", acc.ID), zap.Int("result_count", len(results)), zap.Error(err))
		s.failTask(ctx, t, "cache generation result: "+err.Error())
		return
	}

	if !s.persistTaskSuccess(ctx, log, t, acc, results) {
		return
	}
	s.updateAccountUsageMeta(ctx, acc, t, len(results))
	if t.CostPoints > 0 {
		if err := s.billing.Settle(ctx, t.TaskID, &acc.ID); err != nil {
			log.Error("settle failed", zap.Error(err))
		}
	}
}

func (s *GenerationService) persistTaskSuccess(ctx context.Context, log *zap.Logger, t *model.GenerationTask, acc *model.Account, results []*model.GenerationResult) bool {
	if err := s.repo.SetSucceeded(ctx, t.TaskID, results); err != nil {
		log.Error("set succeeded failed", zap.Uint64("account_id", accountID(acc)), zap.Int("result_count", len(results)), zap.Error(err))
		s.failTask(ctx, t, "persist generation result: "+err.Error())
		return false
	}
	log.Info("generation.task_succeeded",
		append([]zap.Field{
			zap.Uint64("account_id", accountID(acc)),
			zap.Int("result_count", len(results)),
		}, generationResultSummaryFields(results)...)...,
	)
	return true
}

func (s *GenerationService) makeUpstreamLogger(t *model.GenerationTask, acc *model.Account) provider.UpstreamLogger {
	return func(ctx context.Context, e provider.UpstreamLogEntry) {
		if t == nil {
			return
		}
		meta := ""
		if len(e.Meta) > 0 {
			if b, err := json.Marshal(e.Meta); err == nil {
				meta = string(b)
			}
		}
		row := &model.GenerationUpstreamLog{
			TaskID:     t.TaskID,
			Provider:   e.Provider,
			Stage:      e.Stage,
			Method:     e.Method,
			URL:        truncate(e.URL, 512),
			StatusCode: e.StatusCode,
			DurationMs: e.DurationMs,
		}
		if row.Provider == "" {
			row.Provider = t.Provider
		}
		if acc != nil {
			row.AccountID = &acc.ID
		}
		if e.RequestExcerpt != "" {
			v := truncate(e.RequestExcerpt, 12000)
			row.RequestExcerpt = &v
		}
		if e.ResponseExcerpt != "" {
			v := truncate(e.ResponseExcerpt, 12000)
			row.ResponseExcerpt = &v
		}
		if e.Error != "" {
			v := truncate(e.Error, 4000)
			row.Error = &v
		}
		if meta != "" {
			row.Meta = &meta
		}
		if err := s.repo.CreateUpstreamLog(ctx, row); err != nil {
			logger.FromCtx(ctx).Warn("generation.upstream_log_failed", zap.String("task_id", t.TaskID), zap.String("stage", e.Stage), zap.Error(err))
		}
		fields := []zap.Field{
			zap.String("task_id", t.TaskID),
			zap.String("provider", row.Provider),
			zap.String("model", t.ModelCode),
			zap.String("stage", e.Stage),
			zap.String("method", e.Method),
			zap.Int("status_code", e.StatusCode),
			zap.Int64("duration_ms", e.DurationMs),
		}
		if acc != nil {
			fields = append(fields, zap.Uint64("account_id", acc.ID))
		}
		fields = append(fields, upstreamSummaryFields(e.Meta)...)
		if e.Error != "" {
			fields = append(fields, zap.String("error", truncate(e.Error, 500)))
			logger.FromCtx(ctx).Warn("generation.upstream", fields...)
			return
		}
		logger.FromCtx(ctx).Info("generation.upstream", fields...)
	}
}

func upstreamSummaryFields(meta map[string]any) []zap.Field {
	if len(meta) == 0 {
		return nil
	}
	allowedStrings := map[string]struct{}{
		"route": {}, "http": {}, "ratio": {}, "mime": {}, "server": {}, "cf_ray": {},
		"content_type": {}, "response_proto": {},
		"category": {}, "conversation_id": {}, "rejection_excerpt": {},
		"response_dump_file": {}, "response_dump_error": {}, "response_sha256": {}, "response_excerpt": {},
		"main_model": {}, "tool_model": {}, "size": {}, "quality": {}, "action": {}, "oauth_client": {},
		"event_types": {}, "output_types": {}, "text_excerpt": {}, "error_message": {}, "error_type": {}, "error_code": {}, "response_status": {},
	}
	allowedBools := map[string]struct{}{
		"proxy": {}, "challenge": {}, "has_token": {}, "has_proof_token": {}, "has_so_token": {}, "has_conduit": {},
		"binary_response": {},
	}
	allowedNumbers := map[string]struct{}{
		"count": {}, "ref_count": {}, "poll_count": {}, "direct_urls": {}, "resolved_urls": {},
		"asset_count": {}, "download_errors": {}, "file_ids": {}, "sediment_ids": {},
		"response_bytes": {}, "account_id": {}, "image_quota_remaining": {}, "image_quota_total": {},
		"event_count": {}, "image_candidates": {}, "partial_image_candidates": {},
	}
	fields := make([]zap.Field, 0, len(meta))
	for k, v := range meta {
		if _, ok := allowedStrings[k]; ok {
			if vals, ok := v.([]string); ok && len(vals) > 0 {
				fields = append(fields, zap.String(k, truncate(strings.Join(vals, ","), 500)))
				continue
			}
			if vals, ok := v.([]any); ok && len(vals) > 0 {
				parts := make([]string, 0, len(vals))
				for _, val := range vals {
					parts = append(parts, fmt.Sprint(val))
				}
				fields = append(fields, zap.String(k, truncate(strings.Join(parts, ","), 500)))
				continue
			}
			if s, ok := v.(string); ok && s != "" {
				limit := 160
				if k == "response_dump_file" || k == "response_dump_error" {
					limit = 500
				}
				if k == "response_excerpt" || k == "text_excerpt" || k == "error_message" {
					limit = 1000
				}
				fields = append(fields, zap.String(k, truncate(s, limit)))
			}
			continue
		}
		if _, ok := allowedBools[k]; ok {
			if b, ok := v.(bool); ok {
				fields = append(fields, zap.Bool(k, b))
			}
			continue
		}
		if _, ok := allowedNumbers[k]; ok {
			if n, ok := summaryInt(v); ok {
				fields = append(fields, zap.Int(k, n))
			}
		}
	}
	return fields
}

func summaryInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int8:
		return int(x), true
	case int16:
		return int(x), true
	case int32:
		return int(x), true
	case int64:
		return int(x), true
	case uint:
		return int(x), true
	case uint8:
		return int(x), true
	case uint16:
		return int(x), true
	case uint32:
		return int(x), true
	case uint64:
		return int(x), true
	case float64:
		return int(x), true
	case []string:
		return len(x), true
	case []any:
		return len(x), true
	default:
		return 0, false
	}
}

func accountID(acc *model.Account) uint64 {
	if acc == nil {
		return 0
	}
	return acc.ID
}

func generationTaskBaseFields(t *model.GenerationTask) []zap.Field {
	if t == nil {
		return nil
	}
	return []zap.Field{
		zap.String("task_id", t.TaskID),
		zap.String("provider", t.Provider),
		zap.String("model", t.ModelCode),
		zap.String("kind", t.Kind),
	}
}

func generationTaskDetailFields(t *model.GenerationTask, params map[string]any, refs []string) []zap.Field {
	if t == nil {
		return nil
	}
	if params == nil && strings.TrimSpace(t.Params) != "" {
		_ = json.Unmarshal([]byte(t.Params), &params)
	}
	if refs == nil && t.RefAssets != nil {
		_ = json.Unmarshal([]byte(*t.RefAssets), &refs)
	}
	fields := []zap.Field{
		zap.Uint64("user_id", t.UserID),
		zap.String("mode", t.Mode),
		zap.Int("count", t.Count),
		zap.Int64("cost_points", t.CostPoints),
		zap.Int("prompt_chars", len([]rune(t.Prompt))),
		zap.String("prompt_excerpt", logPromptExcerpt(t.Prompt)),
		zap.Int("ref_count", len(refs)),
	}
	if t.NegPrompt != nil && strings.TrimSpace(*t.NegPrompt) != "" {
		fields = append(fields,
			zap.Int("neg_prompt_chars", len([]rune(*t.NegPrompt))),
			zap.String("neg_prompt_excerpt", logPromptExcerpt(*t.NegPrompt)),
		)
	}
	if t.FromAPIKeyID != nil {
		fields = append(fields, zap.Uint64("from_api_key_id", *t.FromAPIKeyID))
	}
	if t.ClientIP != nil && strings.TrimSpace(*t.ClientIP) != "" {
		fields = append(fields, zap.String("client_ip", strings.TrimSpace(*t.ClientIP)))
	}
	fields = appendTaskParamString(fields, params, "ratio", "ratio", "aspect_ratio")
	fields = appendTaskParamString(fields, params, "size", "size")
	fields = appendTaskParamString(fields, params, "resolution", "resolution")
	fields = appendTaskParamString(fields, params, "quality", "quality")
	fields = appendTaskParamString(fields, params, "style", "style")
	fields = appendTaskParamString(fields, params, "response_format", "response_format")
	fields = appendTaskParamString(fields, params, "operation", "operation")
	if duration, ok := taskParamInt(params, "duration"); ok {
		fields = append(fields, zap.Int("duration", duration))
	}
	if seed, ok := taskParamInt(params, "seed"); ok {
		fields = append(fields, zap.Int("seed", seed))
	}
	return fields
}

func appendTaskParamString(fields []zap.Field, params map[string]any, logKey string, keys ...string) []zap.Field {
	if v := taskParamString(params, keys...); v != "" {
		fields = append(fields, zap.String(logKey, v))
	}
	return fields
}

func taskParamString(params map[string]any, keys ...string) string {
	if len(params) == 0 {
		return ""
	}
	for _, key := range keys {
		raw, ok := params[key]
		if !ok || raw == nil {
			continue
		}
		var v string
		switch x := raw.(type) {
		case string:
			v = strings.TrimSpace(x)
		case json.Number:
			v = x.String()
		case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, bool:
			v = fmt.Sprint(x)
		default:
			continue
		}
		if v != "" {
			return truncate(v, 160)
		}
	}
	return ""
}

func taskParamInt(params map[string]any, key string) (int, bool) {
	if len(params) == 0 {
		return 0, false
	}
	raw, ok := params[key]
	if !ok || raw == nil {
		return 0, false
	}
	if n, ok := summaryInt(raw); ok {
		return n, true
	}
	if s, ok := raw.(string); ok {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		return n, err == nil
	}
	return 0, false
}

func logPromptExcerpt(prompt string) string {
	return truncate(strings.Join(strings.Fields(prompt), " "), generationLogPromptMaxLen)
}

func providerAssetSummaryFields(assets []provider.Asset) []zap.Field {
	if len(assets) == 0 {
		return nil
	}
	mimes := make([]string, 0, len(assets))
	dimensions := make([]string, 0, len(assets))
	urlTypes := make([]string, 0, len(assets))
	var totalBytes int64
	for _, asset := range assets {
		if asset.Mime != "" {
			mimes = append(mimes, truncate(asset.Mime, 80))
		}
		if asset.Width > 0 && asset.Height > 0 {
			dimensions = append(dimensions, fmt.Sprintf("%dx%d", asset.Width, asset.Height))
		}
		if asset.SizeBytes > 0 {
			totalBytes += asset.SizeBytes
		}
		urlTypes = append(urlTypes, generationAssetURLType(asset.URL))
	}
	fields := []zap.Field{zap.Strings("asset_url_types", urlTypes)}
	if len(mimes) > 0 {
		fields = append(fields, zap.Strings("asset_mimes", mimes))
	}
	if len(dimensions) > 0 {
		fields = append(fields, zap.Strings("asset_dimensions", dimensions))
	}
	if totalBytes > 0 {
		fields = append(fields, zap.Int64("asset_size_bytes_total", totalBytes))
	}
	return fields
}

func generationAssetURLType(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	switch {
	case u == "":
		return "empty"
	case strings.HasPrefix(u, "data:"):
		return "data_url"
	case strings.HasPrefix(u, "/api/v1/gen/cached/"):
		return "cached"
	case strings.HasPrefix(u, "http://"), strings.HasPrefix(u, "https://"):
		return "remote"
	default:
		return "relative"
	}
}

func generationResultSummaryFields(results []*model.GenerationResult) []zap.Field {
	if len(results) == 0 {
		return nil
	}
	urls := make([]string, 0, len(results))
	files := make([]string, 0, len(results))
	dimensions := make([]string, 0, len(results))
	var totalBytes int64
	for _, result := range results {
		if result == nil {
			continue
		}
		if u := safeLogResultURL(result.URL); u != "" {
			urls = append(urls, u)
		}
		if f := cachedResultFile(result.URL); f != "" {
			files = append(files, f)
		}
		if result.ThumbURL != nil {
			if f := cachedResultFile(*result.ThumbURL); f != "" {
				files = append(files, f)
			}
		}
		if result.Width != nil && result.Height != nil && *result.Width > 0 && *result.Height > 0 {
			dimensions = append(dimensions, fmt.Sprintf("%dx%d", *result.Width, *result.Height))
		}
		if result.SizeBytes != nil && *result.SizeBytes > 0 {
			totalBytes += *result.SizeBytes
		}
	}
	fields := make([]zap.Field, 0, 4)
	if len(urls) > 0 {
		fields = append(fields, zap.Strings("result_urls", urls))
	}
	if len(files) > 0 {
		fields = append(fields, zap.Strings("result_files", files))
	}
	if len(dimensions) > 0 {
		fields = append(fields, zap.Strings("result_dimensions", dimensions))
	}
	if totalBytes > 0 {
		fields = append(fields, zap.Int64("result_size_bytes_total", totalBytes))
	}
	return fields
}

func safeLogResultURL(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return ""
	}
	if strings.HasPrefix(u, "/api/v1/gen/cached/") {
		return truncate(u, generationResultURLMaxLen)
	}
	if strings.HasPrefix(u, "data:") {
		return "data:<redacted>"
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return truncate(u, 160)
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return truncate(parsed.String(), 240)
}

func cachedResultFile(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(u, "/api/v1/gen/cached/") {
		return ""
	}
	rel := strings.TrimPrefix(u, "/api/v1/gen/cached/")
	if rel == "" || strings.Contains(rel, "..") {
		return ""
	}
	return filepath.Join(generationStorageRoot(), filepath.FromSlash(rel))
}

func generationStorageRoot() string {
	root := strings.TrimSpace(os.Getenv("KLEIN_STORAGE_ROOT"))
	if root == "" {
		return "/app/storage/public"
	}
	return root
}

func logCachedAssetSaved(ctx context.Context, driver, taskID string, seq int, thumb bool, sourceType, contentType string, sizeBytes int64, publicURL, file string) {
	logger.FromCtx(ctx).Info("asset.cache_saved",
		zap.String("task_id", taskID),
		zap.String("driver", driver),
		zap.Int("seq", seq),
		zap.Bool("thumb", thumb),
		zap.String("source_type", sourceType),
		zap.String("content_type", truncate(contentType, 120)),
		zap.Int64("size_bytes", sizeBytes),
		zap.String("public_url", safeLogResultURL(publicURL)),
		zap.String("file", file),
		zap.String("storage_root", generationStorageRoot()),
	)
}

func (s *GenerationService) providerCredential(ctx context.Context, acc *model.Account, proxyURL string) (string, error) {
	if acc == nil {
		return "", fmt.Errorf("missing account")
	}
	if acc.AuthType == model.AuthTypeOAuth && acc.Provider == model.ProviderGPT {
		return s.gptOAuthAccessToken(ctx, acc, proxyURL)
	}
	if len(acc.CredentialEnc) == 0 {
		return "", fmt.Errorf("account credential is empty")
	}
	plain, err := s.aes.Decrypt(acc.CredentialEnc)
	if err != nil {
		return "", fmt.Errorf("decrypt credential failed: %w", err)
	}
	cred := strings.TrimSpace(string(plain))
	if cred == "" {
		return "", fmt.Errorf("account credential is empty")
	}
	return cred, nil
}

func (s *GenerationService) pickAccountForTask(ctx context.Context, t *model.GenerationTask, params map[string]any) (*model.Account, error) {
	if t == nil {
		return nil, errcode.NoAvailableAcc
	}
	if t.Provider != model.ProviderGPT || t.Kind != string(provider.KindImage) || !strings.EqualFold(t.ModelCode, "gpt-image-2") {
		return s.pool.ReserveWhere(ctx, t.Provider, "round_robin", nil)
	}
	if accountRequiresCodexRoute(t, params) {
		acc, err := s.pool.ReserveWhere(ctx, t.Provider, "round_robin", func(acc *model.Account) bool {
			return isCodexOAuthAccount(acc) && !knownZeroCodexImageQuota(acc)
		})
		if err == nil {
			return acc, nil
		}
		if s.codexCandidatesKnownZero(ctx, t.Provider) {
			return nil, errcode.NoAvailableAcc.WithMsg("暂无可用 Codex 图片账号：候选账号图片额度为 0")
		}
		return nil, err
	}
	return s.pool.ReserveWhere(ctx, t.Provider, "round_robin", func(acc *model.Account) bool {
		if acc == nil {
			return false
		}
		return acc.AuthType == model.AuthTypeOAuth
	})
}

func accountRequiresCodexRoute(t *model.GenerationTask, params map[string]any) bool {
	if t == nil || t.Provider != model.ProviderGPT || t.Kind != string(provider.KindImage) || !strings.EqualFold(t.ModelCode, "gpt-image-2") {
		return false
	}
	return !shouldUseGPTWebRoute(params)
}

func shouldUseGPTWebRoute(params map[string]any) bool {
	tier := strings.ToUpper(strings.TrimSpace(strParamAny(params, "resolution", strParamAny(params, "size_tier", ""))))
	if tier == "" {
		size := strParamAny(params, "size", "")
		w, h := parseWH(size)
		if size == "" || w*h <= 1500000 {
			return true
		}
		return false
	}
	return tier == "1K" || tier == "1"
}

func isCodexOAuthAccount(acc *model.Account) bool {
	return acc != nil && acc.Provider == model.ProviderGPT && acc.AuthType == model.AuthTypeOAuth && strings.EqualFold(accountOAuthClientID(acc), codexOAuthClientID)
}

func knownZeroCodexImageQuota(acc *model.Account) bool {
	if !isCodexOAuthAccount(acc) {
		return false
	}
	remaining, ok := codexImageQuotaRemaining(acc)
	return ok && remaining <= 0
}

func codexImageQuotaRemaining(acc *model.Account) (int, bool) {
	meta := accountOAuthMeta(acc)
	return metaInt(meta, "image_quota_remaining")
}

func (s *GenerationService) codexCandidatesKnownZero(ctx context.Context, providerName string) bool {
	if s == nil || s.pool == nil {
		return false
	}
	bucket, err := s.pool.getBucket(ctx, providerName)
	if err != nil || bucket == nil || len(bucket.items) == 0 {
		return false
	}
	hasKnownZero := false
	for _, acc := range bucket.items {
		if !isCodexOAuthAccount(acc) {
			continue
		}
		remaining, ok := codexImageQuotaRemaining(acc)
		if !ok {
			return false
		}
		if remaining > 0 {
			return false
		}
		hasKnownZero = true
	}
	return hasKnownZero
}

func strParamAny(p map[string]any, key, def string) string {
	if p == nil {
		return def
	}
	if v, ok := p[key]; ok {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return def
}

func parseWH(size string) (int, int) {
	parts := strings.SplitN(strings.TrimSpace(size), "x", 2)
	if len(parts) != 2 {
		return 0, 0
	}
	var w, h int
	fmt.Sscanf(parts[0], "%d", &w)
	fmt.Sscanf(parts[1], "%d", &h)
	return w, h
}

func (s *GenerationService) markProviderFailed(ctx context.Context, acc *model.Account, reason string, desiredCooldown time.Duration) {
	if acc == nil {
		return
	}
	threshold := int64(3)
	cooldown := desiredCooldown
	if s.cfg != nil {
		threshold = s.cfg.CircuitFailureThreshold(ctx)
		if desiredCooldown > 0 {
			if sec := s.cfg.CircuitCooldownSeconds(ctx); sec > 0 {
				cooldown = time.Duration(sec) * time.Second
			}
		}
	}
	acc.ErrorCount++
	if threshold > 1 && int64(acc.ErrorCount) < threshold {
		cooldown = 0
	}
	s.pool.MarkFailed(ctx, acc.ID, reason, cooldown)
}

func (s *GenerationService) markProviderTransientCooldown(ctx context.Context, acc *model.Account, reason string, cooldown time.Duration) {
	if acc == nil || s.pool == nil {
		return
	}
	s.pool.MarkTransientCooldown(ctx, acc.ID, reason, cooldown)
}

func (s *GenerationService) disableProviderAccount(ctx context.Context, acc *model.Account, reason string) {
	if acc == nil || s.pool == nil || s.pool.repo == nil {
		return
	}
	now := time.Now().UTC()
	fields := map[string]any{
		"status":           model.AccountStatusDisabled,
		"last_error":       truncate(reason, 240),
		"last_test_status": model.AccountTestFail,
		"last_test_error":  truncate(reason, 240),
		"last_test_at":     now,
		"cooldown_until":   nil,
		"error_count":      gorm.Expr("error_count + 1"),
	}
	if err := s.pool.repo.Update(ctx, acc.ID, fields); err != nil {
		logger.FromCtx(ctx).Warn("account.disable_failed", zap.Uint64("account_id", acc.ID), zap.Error(err))
		return
	}
	acc.Status = model.AccountStatusDisabled
	s.pool.Reload(acc.Provider)
	logger.FromCtx(ctx).Warn("account.disabled_after_oauth_refresh_401", zap.Uint64("account_id", acc.ID), zap.String("provider", acc.Provider), zap.String("reason", truncate(reason, 240)))
}

func (s *GenerationService) markProviderQuotaLimited(ctx context.Context, acc *model.Account, reason string, until time.Time) {
	if acc == nil || s.pool == nil || s.pool.repo == nil {
		return
	}
	fields := map[string]any{
		"status":      model.AccountStatusBroken,
		"last_error":  truncate(reason, 240),
		"error_count": gorm.Expr("error_count + 1"),
	}
	if until.IsZero() {
		until = time.Now().UTC().Add(24 * time.Hour)
	}
	fields["cooldown_until"] = until.UTC()
	if err := s.pool.repo.Update(ctx, acc.ID, fields); err != nil {
		logger.FromCtx(ctx).Warn("account.quota_limit_failed", zap.Uint64("account_id", acc.ID), zap.Error(err))
		return
	}
	acc.Status = model.AccountStatusBroken
	s.pool.Reload(acc.Provider)
	logger.FromCtx(ctx).Warn("account.quota_limited", zap.Uint64("account_id", acc.ID), zap.String("provider", acc.Provider), zap.Time("cooldown_until", until), zap.String("reason", truncate(reason, 240)))
}

func sleepBeforeRetry(ctx context.Context, base time.Duration, attempt int) {
	if base <= 0 || attempt <= 0 {
		return
	}
	delay := base * time.Duration(attempt)
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (s *GenerationService) updateAccountUsageMeta(ctx context.Context, acc *model.Account, t *model.GenerationTask, units int) {
	if acc == nil || units <= 0 || t == nil || acc.OAuthMeta == nil || strings.TrimSpace(*acc.OAuthMeta) == "" {
		return
	}
	if t.Kind != string(provider.KindImage) && t.Kind != string(provider.KindVideo) {
		return
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(*acc.OAuthMeta), &meta); err != nil || meta == nil {
		return
	}
	remaining, ok := metaInt(meta, "image_quota_remaining")
	if !ok {
		return
	}
	remaining -= units
	if remaining < 0 {
		remaining = 0
	}
	meta["image_quota_remaining"] = remaining
	if total, ok := metaInt(meta, "image_quota_total"); ok && total >= remaining {
		meta["image_quota_used"] = total - remaining
	}
	meta["usage_updated_at"] = time.Now().UTC().Unix()
	raw, err := json.Marshal(meta)
	if err != nil {
		return
	}
	sv := string(raw)
	if err := s.db.WithContext(ctx).Model(&model.Account{}).Where("id = ?", acc.ID).Update("oauth_meta", sv).Error; err != nil {
		logger.FromCtx(ctx).Warn("account.usage_meta_update", zap.Uint64("id", acc.ID), zap.Error(err))
		return
	}
	acc.OAuthMeta = &sv
}

func metaInt(meta map[string]any, key string) (int, bool) {
	switch v := meta[key].(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	default:
		return 0, false
	}
}

func (s *GenerationService) gptOAuthAccessToken(ctx context.Context, acc *model.Account, proxyURL string) (string, error) {
	at, err := s.decryptOptional(acc.AccessTokenEnc)
	if err != nil {
		return "", fmt.Errorf("decrypt access_token failed: %w", err)
	}
	rt, err := s.decryptOptional(acc.RefreshTokenEnc)
	if err != nil {
		return "", fmt.Errorf("decrypt refresh_token failed: %w", err)
	}
	if rt == "" {
		rt, err = s.decryptOptional(acc.CredentialEnc)
		if err != nil {
			return "", fmt.Errorf("decrypt refresh credential failed: %w", err)
		}
	}
	if at != "" && rt == "" && !s.accessTokenNeedsRefresh(ctx, acc, at) {
		return at, nil
	}
	if at != "" && rt != "" && !s.accessTokenNeedsRefresh(ctx, acc, at) && !s.accessTokenShouldRefreshForCodex(acc) {
		return at, nil
	}
	if rt == "" {
		return "", fmt.Errorf("OAuth account missing refresh_token")
	}
	clientID, err := oauthRefreshClientID(acc)
	if err != nil {
		return "", err
	}
	oauth := NewOpenAIOAuthService(s.cfg)
	tr, err := oauth.RefreshToken(ctx, rt, clientID, proxyURL)
	if err != nil {
		return "", fmt.Errorf("refresh OAuth access_token failed: %w", err)
	}
	now := time.Now().UTC()
	updates := map[string]any{"last_refresh_at": now}
	atEnc, err := s.aes.Encrypt([]byte(strings.TrimSpace(tr.AccessToken)))
	if err != nil {
		return "", fmt.Errorf("encrypt access_token failed: %w", err)
	}
	updates["access_token_enc"] = atEnc
	if exp, ok := jwtpayload.ExpUnixFromJWT(tr.AccessToken); ok {
		t := time.Unix(exp, 0).UTC()
		updates["access_token_expires_at"] = t
	} else if tr.ExpiresIn > 0 {
		t := now.Add(time.Duration(tr.ExpiresIn) * time.Second)
		updates["access_token_expires_at"] = t
	}
	if strings.TrimSpace(tr.RefreshToken) != "" {
		rtEnc, err := s.aes.Encrypt([]byte(strings.TrimSpace(tr.RefreshToken)))
		if err != nil {
			return "", fmt.Errorf("encrypt refresh_token failed: %w", err)
		}
		updates["refresh_token_enc"] = rtEnc
		updates["credential_enc"] = rtEnc
	}
	meta := accountOAuthMeta(acc)
	meta["scope"] = tr.Scope
	meta["updated"] = now.Unix()
	if tr.IDToken != "" {
		meta["id_token_present"] = true
	}
	if raw, err := json.Marshal(meta); err == nil {
		updates["oauth_meta"] = string(raw)
	}
	if s.pool != nil && s.pool.repo != nil {
		if err := s.pool.repo.Update(ctx, acc.ID, updates); err != nil {
			return "", errcode.DBError.Wrap(err)
		}
	}
	acc.AccessTokenEnc = atEnc
	if v, ok := updates["access_token_expires_at"].(time.Time); ok {
		acc.AccessTokenExpiresAt = &v
	}
	if raw, ok := updates["oauth_meta"].(string); ok {
		acc.OAuthMeta = &raw
	}
	return strings.TrimSpace(tr.AccessToken), nil
}

func (s *GenerationService) accessTokenShouldRefreshForCodex(acc *model.Account) bool {
	if !isCodexOAuthAccount(acc) {
		return false
	}
	if acc.BaseURL != nil && strings.TrimSpace(*acc.BaseURL) != "" && !strings.Contains(strings.ToLower(*acc.BaseURL), "/codex") {
		return false
	}
	if acc.LastRefreshAt == nil {
		return true
	}
	return acc.LastRefreshAt.Before(time.Now().UTC().Add(-30 * time.Minute))
}

func oauthRefreshClientID(acc *model.Account) (string, error) {
	cid := strings.TrimSpace(accountOAuthClientID(acc))
	if isCodexOAuthAccount(acc) {
		return codexOAuthClientID, nil
	}
	if cid == "" {
		return "", fmt.Errorf("OAuth account missing client_id; ordinary ChatGPT accounts cannot fall back to Codex client_id")
	}
	return cid, nil
}

func (s *GenerationService) decryptOptional(cipher []byte) (string, error) {
	if len(cipher) == 0 {
		return "", nil
	}
	plain, err := s.aes.Decrypt(cipher)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(plain)), nil
}

func (s *GenerationService) accessTokenNeedsRefresh(ctx context.Context, acc *model.Account, at string) bool {
	if strings.TrimSpace(at) == "" {
		return true
	}
	expAt := acc.AccessTokenExpiresAt
	if expAt == nil {
		if exp, ok := jwtpayload.ExpUnixFromJWT(at); ok {
			t := time.Unix(exp, 0).UTC()
			expAt = &t
		}
	}
	if expAt == nil {
		return false
	}
	hours := int64(24)
	if s.cfg != nil {
		hours = s.cfg.RefreshBeforeHours(ctx)
	}
	return expAt.Before(time.Now().UTC().Add(time.Duration(hours) * time.Hour))
}

func (s *GenerationService) resolveProxyURL(ctx context.Context, acc *model.Account) (string, error) {
	if s.proxySvc == nil || s.cfg == nil {
		return "", nil
	}
	var (
		p   *model.Proxy
		err error
	)
	if acc != nil && acc.ProxyID != nil {
		p, err = s.proxySvc.GetByID(ctx, *acc.ProxyID)
	} else if s.cfg.GlobalProxyEnabled(ctx) {
		if s.cfg.GlobalProxySelectionMode(ctx) == "random" {
			p, err = s.proxySvc.PickEnabledRandom(ctx)
		} else {
			p, err = s.proxySvc.GetByID(ctx, s.cfg.GlobalProxyID(ctx))
		}
	}
	if err != nil || p == nil || p.Status != model.ProxyStatusEnabled {
		return "", err
	}
	u, err := s.proxySvc.BuildURL(p)
	if err != nil || u == nil {
		return "", err
	}
	return u.String(), nil
}

func (s *GenerationService) cacheResultAssets(ctx context.Context, t *model.GenerationTask, acc *model.Account, results []*model.GenerationResult) error {
	if len(results) == 0 {
		return nil
	}
	driver := s.resultCacheDriver(ctx)
	if driver == "off" {
		return ensureResultURLsPersistable(results)
	}
	var (
		cached       int
		cookie       string
		cookieLoaded bool
		cookieErr    error
	)
	loadCookie := func() string {
		if cookieLoaded {
			return cookie
		}
		cookieLoaded = true
		if s.aes == nil || acc == nil {
			cookieErr = fmt.Errorf("missing account credential for asset cache")
			return ""
		}
		plain, err := s.aes.Decrypt(acc.CredentialEnc)
		if err != nil {
			cookieErr = err
			logger.FromCtx(ctx).Warn("asset.cache.decrypt_failed", zap.Error(err))
			return ""
		}
		cookie = buildCookieForAssetDownload(string(plain))
		return cookie
	}
	for i, gr := range results {
		canCacheURL := true
		if needsCredentialForAssetCache(gr.URL) {
			_ = loadCookie()
			if cookieErr != nil {
				canCacheURL = false
			}
		}
		if canCacheURL {
			if u, ok := s.cacheOneAsset(ctx, driver, cookie, gr.URL, t.TaskID, i, false); ok {
				gr.URL = u
				cached++
			}
		}
		if gr.ThumbURL != nil && *gr.ThumbURL != "" {
			canCacheThumb := true
			if needsCredentialForAssetCache(*gr.ThumbURL) {
				_ = loadCookie()
				if cookieErr != nil {
					canCacheThumb = false
				}
			}
			if canCacheThumb {
				if u, ok := s.cacheOneAsset(ctx, driver, cookie, *gr.ThumbURL, t.TaskID, i, true); ok {
					gr.ThumbURL = &u
					cached++
				}
			}
		}
	}
	if err := ensureResultURLsPersistable(results); err != nil {
		return err
	}
	logger.FromCtx(ctx).Info("generation.cache_completed",
		append([]zap.Field{
			zap.String("task_id", t.TaskID),
			zap.String("driver", driver),
			zap.Int("result_count", len(results)),
			zap.Int("cached_count", cached),
			zap.String("storage_root", generationStorageRoot()),
		}, generationResultSummaryFields(results)...)...,
	)
	return nil
}

func (s *GenerationService) resultCacheDriver(ctx context.Context) string {
	driver := "local"
	if s != nil && s.cfg != nil {
		driver = strings.ToLower(strings.TrimSpace(s.cfg.GetString(ctx, "storage.result_cache_driver", "local")))
	}
	if driver == "off" || driver == "none" {
		return "off"
	}
	if driver == "oss" && (s == nil || s.cfg == nil || !s.cfg.GetBool(ctx, "oss.enabled", false)) {
		return "local"
	}
	if driver != "local" && driver != "oss" {
		return "local"
	}
	return driver
}

func needsCredentialForAssetCache(rawURL string) bool {
	u := strings.TrimSpace(rawURL)
	return u != "" && !strings.HasPrefix(u, "data:") && !strings.HasPrefix(u, "/api/v1/gen/cached/")
}

func ensureResultURLsPersistable(results []*model.GenerationResult) error {
	for _, gr := range results {
		if gr == nil {
			continue
		}
		if err := ensureResultURLPersistable("url", gr.URL); err != nil {
			return fmt.Errorf("result %s/%d %w", gr.TaskID, gr.Seq, err)
		}
		if gr.ThumbURL != nil && *gr.ThumbURL != "" {
			if err := ensureResultURLPersistable("thumb_url", *gr.ThumbURL); err != nil {
				return fmt.Errorf("result %s/%d %w", gr.TaskID, gr.Seq, err)
			}
		}
	}
	return nil
}

func ensureResultURLPersistable(field, rawURL string) error {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return fmt.Errorf("%s is empty", field)
	}
	if strings.HasPrefix(u, "data:") {
		return fmt.Errorf("%s remains inline data URL after cache", field)
	}
	if len(u) > generationResultURLMaxLen {
		return fmt.Errorf("%s length %d exceeds %d", field, len(u), generationResultURLMaxLen)
	}
	return nil
}

func (s *GenerationService) cacheOneAsset(ctx context.Context, driver, cookie, rawURL, taskID string, seq int, thumb bool) (string, bool) {
	if strings.HasPrefix(strings.TrimSpace(rawURL), "data:") {
		return s.cacheDataURLAsset(ctx, driver, rawURL, taskID, seq, thumb)
	}
	source := normalizeAssetSourceURL(rawURL)
	if source == "" || strings.HasPrefix(source, "/api/v1/gen/cached/") {
		return rawURL, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return rawURL, false
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("Referer", "https://grok.com/")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "*/*")
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.download_failed", zap.String("url", source), zap.Error(err))
		return rawURL, false
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		logger.FromCtx(ctx).Warn("asset.cache.bad_status", zap.String("url", source), zap.Int("status", resp.StatusCode))
		return rawURL, false
	}
	ext := assetExt(source, resp.Header.Get("Content-Type"), thumb)
	now := time.Now()
	rel := path.Join("generated", now.Format("2006"), now.Format("01"), now.Format("02"), fmt.Sprintf("%s_%d%s%s", taskID, seq, map[bool]string{true: "_thumb", false: ""}[thumb], ext))
	root := generationStorageRoot()
	dst := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.mkdir_failed", zap.Error(err))
		return rawURL, false
	}
	f, err := os.Create(dst)
	if err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.create_failed", zap.Error(err))
		return rawURL, false
	}
	defer f.Close()
	written, err := io.Copy(f, resp.Body)
	if err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.write_failed", zap.Error(err))
		return rawURL, false
	}
	if written <= 0 {
		_ = f.Close()
		_ = os.Remove(dst)
		logger.FromCtx(ctx).Warn("asset.cache.empty_file", zap.String("url", source), zap.String("file", dst))
		return rawURL, false
	}
	localURL := "/api/v1/gen/cached/" + rel
	if driver == "oss" {
		if ossURL, err := s.uploadCachedAssetToOSS(ctx, dst, rel, resp.Header.Get("Content-Type")); err == nil && ossURL != "" {
			logCachedAssetSaved(ctx, driver, taskID, seq, thumb, "remote", resp.Header.Get("Content-Type"), written, ossURL, dst)
			return ossURL, true
		} else if err != nil {
			logger.FromCtx(ctx).Warn("asset.cache.oss_upload_failed", zap.String("file", dst), zap.Error(err))
		}
	}
	logCachedAssetSaved(ctx, driver, taskID, seq, thumb, "remote", resp.Header.Get("Content-Type"), written, localURL, dst)
	return localURL, true
}

func (s *GenerationService) cacheDataURLAsset(ctx context.Context, driver, rawURL, taskID string, seq int, thumb bool) (string, bool) {
	contentType, payload, ok := strings.Cut(strings.TrimSpace(rawURL), ",")
	if !ok || !strings.Contains(contentType, ";base64") {
		return rawURL, false
	}
	contentType = strings.TrimPrefix(contentType, "data:")
	if idx := strings.Index(contentType, ";"); idx >= 0 {
		contentType = contentType[:idx]
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.data_url_decode_failed", zap.Error(err))
		return rawURL, false
	}
	if len(data) == 0 {
		logger.FromCtx(ctx).Warn("asset.cache.data_url_empty")
		return rawURL, false
	}
	ext := assetExt("", contentType, thumb)
	now := time.Now()
	rel := path.Join("generated", now.Format("2006"), now.Format("01"), now.Format("02"), fmt.Sprintf("%s_%d%s%s", taskID, seq, map[bool]string{true: "_thumb", false: ""}[thumb], ext))
	root := generationStorageRoot()
	dst := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.mkdir_failed", zap.Error(err))
		return rawURL, false
	}
	if err := os.WriteFile(dst, data, 0644); err != nil {
		logger.FromCtx(ctx).Warn("asset.cache.write_failed", zap.Error(err))
		return rawURL, false
	}
	localURL := "/api/v1/gen/cached/" + rel
	if driver == "oss" {
		if ossURL, err := s.uploadCachedAssetToOSS(ctx, dst, rel, contentType); err == nil && ossURL != "" {
			logCachedAssetSaved(ctx, driver, taskID, seq, thumb, "data_url", contentType, int64(len(data)), ossURL, dst)
			return ossURL, true
		} else if err != nil {
			logger.FromCtx(ctx).Warn("asset.cache.oss_upload_failed", zap.String("file", dst), zap.Error(err))
		}
	}
	logCachedAssetSaved(ctx, driver, taskID, seq, thumb, "data_url", contentType, int64(len(data)), localURL, dst)
	return localURL, true
}

func (s *GenerationService) normalizeInputRefs(ctx context.Context, t *model.GenerationTask, refs []string) []string {
	if len(refs) == 0 || s == nil || s.cfg == nil {
		return refs
	}
	driver := strings.ToLower(strings.TrimSpace(s.cfg.GetString(ctx, "storage.result_cache_driver", "local")))
	if driver == "off" || driver == "none" {
		driver = "local"
	}
	if driver != "local" && driver != "oss" {
		driver = "local"
	}
	out := make([]string, 0, len(refs))
	for i, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		if strings.HasPrefix(ref, "data:") {
			if cached, ok := s.cacheDataURLAsset(ctx, driver, ref, t.TaskID, i, false); ok && cached != "" {
				out = append(out, cached)
				continue
			}
		}
		out = append(out, ref)
	}
	return out
}

func compactLargeInlineParams(params map[string]any) map[string]any {
	if len(params) == 0 {
		return params
	}
	out := make(map[string]any, len(params))
	for k, v := range params {
		out[k] = compactLargeInlineValue(v)
	}
	return out
}

func compactLargeInlineValue(v any) any {
	switch x := v.(type) {
	case string:
		if len(x) > 2048 && strings.HasPrefix(strings.TrimSpace(x), "data:image/") {
			return "[inline image cached in ref_assets]"
		}
		return x
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = compactLargeInlineValue(x[i])
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, vv := range x {
			out[k] = compactLargeInlineValue(vv)
		}
		return out
	default:
		return v
	}
}

func (s *GenerationService) uploadCachedAssetToOSS(ctx context.Context, filePath, rel, contentType string) (string, error) {
	if s.cfg == nil {
		return "", fmt.Errorf("missing system config")
	}
	provider := strings.ToLower(strings.TrimSpace(s.cfg.GetString(ctx, "oss.provider", "aliyun")))
	if provider != "" && provider != "aliyun" && provider != "oss" {
		return "", fmt.Errorf("unsupported oss provider %s", provider)
	}
	endpoint := strings.TrimSpace(s.cfg.GetString(ctx, "oss.endpoint", ""))
	bucket := strings.TrimSpace(s.cfg.GetString(ctx, "oss.bucket", ""))
	accessKeyID := strings.TrimSpace(s.cfg.GetString(ctx, "oss.access_key_id", ""))
	accessKeySecret := strings.TrimSpace(s.cfg.GetString(ctx, "oss.access_key_secret", ""))
	if endpoint == "" || bucket == "" || accessKeyID == "" || accessKeySecret == "" {
		return "", fmt.Errorf("oss config incomplete")
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	key := s.ossObjectKey(ctx, rel)
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	date := time.Now().UTC().Format(http.TimeFormat)
	resource := "/" + bucket + "/" + key
	signing := "PUT\n\n" + contentType + "\n" + date + "\n" + resource
	mac := hmac.New(sha1.New, []byte(accessKeySecret))
	_, _ = mac.Write([]byte(signing))
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	putURL := ossObjectURL(endpoint, bucket, key)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, putURL, f)
	if err != nil {
		return "", err
	}
	req.ContentLength = st.Size()
	req.Header.Set("Date", date)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "OSS "+accessKeyID+":"+signature)
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("oss upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	publicBase := strings.TrimRight(strings.TrimSpace(s.cfg.GetString(ctx, "oss.public_base_url", "")), "/")
	if publicBase != "" {
		return publicBase + "/" + key, nil
	}
	return ossObjectURL(endpoint, bucket, key), nil
}

func (s *GenerationService) ossObjectKey(ctx context.Context, rel string) string {
	prefix := "generated/{yyyy}/{mm}/{dd}"
	if s.cfg != nil {
		prefix = strings.TrimSpace(s.cfg.GetString(ctx, "oss.path_prefix", prefix))
	}
	now := time.Now()
	prefix = strings.Trim(prefix, "/")
	prefix = strings.ReplaceAll(prefix, "{yyyy}", now.Format("2006"))
	prefix = strings.ReplaceAll(prefix, "{mm}", now.Format("01"))
	prefix = strings.ReplaceAll(prefix, "{dd}", now.Format("02"))
	if prefix == "" {
		return path.Base(rel)
	}
	return prefix + "/" + path.Base(rel)
}

func ossObjectURL(endpoint, bucket, key string) string {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		endpoint = "https://" + endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return endpoint + "/" + escapePathSegments(key)
	}
	if !strings.HasPrefix(u.Host, bucket+".") {
		u.Host = bucket + "." + u.Host
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/" + escapePathSegments(key)
	u.RawQuery = ""
	return u.String()
}

func escapePathSegments(v string) string {
	parts := strings.Split(v, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func normalizeAssetSourceURL(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || strings.HasPrefix(v, "data:") {
		return ""
	}
	if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
		return v
	}
	return "https://assets.grok.com/" + strings.TrimLeft(v, "/")
}

func assetExt(source, contentType string, thumb bool) string {
	lower := strings.ToLower(source)
	for _, ext := range []string{".mp4", ".webm", ".png", ".jpg", ".jpeg", ".webp"} {
		if strings.Contains(lower, ext) {
			if ext == ".jpeg" {
				return ".jpg"
			}
			return ext
		}
	}
	ct := strings.ToLower(contentType)
	switch {
	case strings.Contains(ct, "video/webm"):
		return ".webm"
	case strings.Contains(ct, "video/"):
		return ".mp4"
	case strings.Contains(ct, "png"):
		return ".png"
	case strings.Contains(ct, "webp"):
		return ".webp"
	case thumb:
		return ".jpg"
	default:
		return ".bin"
	}
}

func buildCookieForAssetDownload(cred string) string {
	cred = strings.TrimSpace(cred)
	if strings.Contains(cred, "=") {
		if !strings.Contains(cred, "sso-rw=") {
			if token := extractCookieValue(cred, "sso"); token != "" {
				cred = strings.TrimRight(cred, "; ") + "; sso-rw=" + token
			}
		}
		return cred
	}
	return "sso=" + cred + "; sso-rw=" + cred
}

func extractCookieValue(cookie, name string) string {
	prefix := name + "="
	for _, part := range strings.Split(cookie, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, prefix) {
			return strings.TrimPrefix(part, prefix)
		}
	}
	return ""
}

func (s *GenerationService) failTask(ctx context.Context, t *model.GenerationTask, reason string) {
	if t == nil {
		return
	}
	displayReason := userFacingGenerationError(reason)
	fields := append(generationTaskBaseFields(t), generationTaskDetailFields(t, nil, nil)...)
	fields = append(fields,
		zap.String("error", truncate(displayReason, 500)),
	)
	logger.FromCtx(ctx).Warn("generation.task_failed", fields...)
	if err := s.repo.SetFailed(ctx, t.TaskID, displayReason); err != nil {
		logger.FromCtx(ctx).Warn("gen.fail.update_status", zap.Error(err))
	}
	if t.CostPoints > 0 {
		if err := s.billing.FailRefund(ctx, t.TaskID, displayReason); err != nil {
			logger.FromCtx(ctx).Warn("gen.fail.refund", zap.Error(err))
		}
	}
}

// ReapStaleTasks closes tasks that were left pending/running after a restart or
// a killed provider request. Normal in-flight jobs have much shorter context
// deadlines than these cutoffs, so this only catches genuinely abandoned rows.
func (s *GenerationService) ReapStaleTasks(ctx context.Context, userID uint64) {
	if s == nil || s.db == nil {
		return
	}
	now := time.Now().UTC()
	cutoff := now.Add(-1 * time.Hour)
	var tasks []*model.GenerationTask
	q := s.db.WithContext(ctx).
		Where("deleted_at IS NULL AND status IN ?", []int8{model.GenStatusPending, model.GenStatusRunning}).
		Where("(started_at IS NOT NULL AND started_at < ?) OR (started_at IS NULL AND created_at < ?)", cutoff, cutoff).
		Order("id ASC").
		Limit(200)
	if userID > 0 {
		q = q.Where("user_id = ?", userID)
	}
	if err := q.Find(&tasks).Error; err != nil {
		logger.FromCtx(ctx).Warn("gen.stale.query_failed", zap.Error(err))
		return
	}
	for _, t := range tasks {
		s.failTask(ctx, t, "任务执行超时，已自动结束")
	}
}

// === helpers ===

func intPtr(v int) *int {
	if v == 0 {
		return nil
	}
	return &v
}

// newULID 生成一个 26 字符 ULID（Crockford base32 简化版）。
//
// 用 UUID 转 hex 后截 26 位（在严格 ULID 库引入前的过渡方案）。
func newULID() string {
	id := uuid.NewString()
	clean := ""
	for i := 0; i < len(id); i++ {
		ch := id[i]
		if ch == '-' {
			continue
		}
		clean += string(ch)
		if len(clean) == 26 {
			break
		}
	}
	return clean
}

var _ = errors.New

var usageLimitResetAtRe = regexp.MustCompile(`"resets_at"\s*:\s*([0-9]+)`)

func isFatalOAuthRefreshError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "refresh oauth access_token failed") {
		return false
	}
	return strings.Contains(msg, " 401") ||
		strings.Contains(msg, "返回 401") ||
		strings.Contains(msg, "already been used") ||
		strings.Contains(msg, "please try signing in again") ||
		strings.Contains(msg, "invalid_request_error")
}

func retryableProviderError(err error) bool {
	if err == nil {
		return false
	}
	if isChatGPTWebChallengeError(err) {
		return false
	}
	if isChatGPTWebContentPolicyError(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return isFatalOAuthRefreshError(err) ||
		isUsageLimitReachedError(err) ||
		strings.Contains(msg, "http 429") ||
		strings.Contains(msg, "too many requests") ||
		isGrokRetryableForbiddenError(msg)
}

func isTransientProviderPathError(provider string, err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	switch provider {
	case model.ProviderGROK:
		return strings.Contains(msg, "http 403") && isGrokRetryableForbiddenError(msg)
	case model.ProviderGPT:
		return isChatGPTWebLocalPathError(err) || isChatGPTCodexLocalPathError(err)
	default:
		return false
	}
}

func isChatGPTWebLocalPathError(err error) bool {
	if err == nil ||
		isChatGPTWebChallengeError(err) ||
		isChatGPTWebContentPolicyError(err) ||
		isChatGPTWebImageLimitError(err) ||
		isFatalOAuthRefreshError(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "gpt image2 web wait:") ||
		strings.Contains(msg, "gpt image2 web returned 0 image") ||
		strings.Contains(msg, "gpt image2 web produced text instead of image")
}

func isChatGPTCodexLocalPathError(err error) bool {
	if err == nil ||
		isChatGPTWebImageLimitError(err) ||
		isFatalOAuthRefreshError(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "gpt image2 codex returned 0 image") ||
		strings.Contains(msg, "gpt image2 codex returned text instead of image") ||
		strings.Contains(msg, "gpt image2 codex error")
}

func isGrokRetryableForbiddenError(msg string) bool {
	if msg == "" {
		return false
	}
	return strings.Contains(msg, "grok upload http 403") ||
		strings.Contains(msg, "grok video http 403") ||
		strings.Contains(msg, "grok media post http 403") ||
		strings.Contains(msg, "grok http 403") ||
		strings.Contains(msg, "forbidden") ||
		strings.Contains(msg, "cloudflare") ||
		strings.Contains(msg, "just a moment") ||
		strings.Contains(msg, "request rejected by anti-bot rules")
}

func isChatGPTWebChallengeError(err error) bool {
	if err == nil {
		return false
	}
	return isChatGPTWebChallengeMessage(err.Error())
}

func isChatGPTWebChallengeMessage(msg string) bool {
	msg = strings.ToLower(msg)
	return strings.Contains(msg, provider.ErrorCodeChatGPTWebChallenge) ||
		(strings.Contains(msg, "web.bootstrap") && strings.Contains(msg, "cf-mitigated")) ||
		(strings.Contains(msg, "web.bootstrap") && strings.Contains(msg, "just a moment"))
}

func isChatGPTWebContentPolicyError(err error) bool {
	if err == nil {
		return false
	}
	return isChatGPTWebContentPolicyMessage(err.Error())
}

func isChatGPTWebContentPolicyMessage(msg string) bool {
	msg = strings.ToLower(strings.TrimSpace(msg))
	return strings.Contains(msg, provider.ErrorCodeChatGPTWebContentPolicy) ||
		strings.Contains(msg, "content_policy") ||
		strings.Contains(msg, "content policy") ||
		strings.Contains(msg, "内容政策") ||
		strings.Contains(msg, "生成的图片可能违反") ||
		strings.Contains(msg, "请重试或修改提示语")
}

func isChatGPTWebImageLimitError(err error) bool {
	if err == nil {
		return false
	}
	return isChatGPTWebImageLimitMessage(err.Error())
}

func isChatGPTWebImageLimitMessage(msg string) bool {
	msg = strings.ToLower(strings.TrimSpace(msg))
	msg = strings.ReplaceAll(msg, "’", "'")
	msg = strings.ReplaceAll(msg, "‘", "'")
	msg = strings.ReplaceAll(msg, "can’t", "can't")
	return strings.Contains(msg, provider.ErrorCodeChatGPTWebImageLimit) ||
		strings.Contains(msg, provider.ErrorCodeChatGPTCodexImageLimit) ||
		strings.Contains(msg, "gpt image2 codex image_limit") ||
		strings.Contains(msg, "image_limit") ||
		(strings.Contains(msg, "free plan limit") && strings.Contains(msg, "image generation")) ||
		(strings.Contains(msg, "image generation requests") && strings.Contains(msg, "limit resets")) ||
		strings.Contains(msg, "you can create more images when the limit resets")
}

func isUsageLimitReachedError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return isChatGPTWebImageLimitError(err) ||
		strings.Contains(msg, "usage_limit_reached") ||
		strings.Contains(msg, "the usage limit has been reached") ||
		strings.Contains(msg, "\"plan_type\":\"free\"") ||
		strings.Contains(msg, "\"plan_type\": \"free\"")
}

func usageLimitResetAt(err error) time.Time {
	if err == nil {
		return time.Time{}
	}
	m := usageLimitResetAtRe.FindStringSubmatch(err.Error())
	if len(m) != 2 {
		return time.Time{}
	}
	sec, e := strconv.ParseInt(m[1], 10, 64)
	if e != nil || sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

func providerCooldown(err error) time.Duration {
	if err == nil {
		return 5 * time.Minute
	}
	if isChatGPTWebChallengeError(err) {
		return 5 * time.Minute
	}
	if isChatGPTWebContentPolicyError(err) {
		return 0
	}
	msg := strings.ToLower(err.Error())
	if isGrokRetryableForbiddenError(msg) {
		return 0
	}
	switch {
	case strings.Contains(msg, "http 429"), strings.Contains(msg, "too many requests"):
		return 30 * time.Minute
	case strings.Contains(msg, "http 403"), strings.Contains(msg, "forbidden"),
		strings.Contains(msg, "cloudflare"), strings.Contains(msg, "just a moment"),
		strings.Contains(msg, "anti-bot"), strings.Contains(msg, "request rejected"):
		return 2 * time.Hour
	case strings.Contains(msg, "anti-bot"), strings.Contains(msg, "request rejected"):
		return 2 * time.Hour
	default:
		return 10 * time.Minute
	}
}

func userFacingGenerationError(reason string) string {
	msg := strings.ToLower(reason)
	switch {
	case isChatGPTWebContentPolicyMessage(msg):
		return "上游拒绝生成：提示词可能触发内容政策，请修改提示后重试"
	case isChatGPTWebImageLimitMessage(msg):
		return "ChatGPT 图片生成额度已用尽，请等待额度重置或更换账号后重试"
	case isChatGPTWebChallengeMessage(msg):
		return "ChatGPT Web 触发验证/风控，请在管理后台检查账号代理或切换 HTTP 协议后重试"
	case strings.Contains(msg, "候选账号图片额度为 0"):
		return "暂无可用 Codex 图片账号：候选账号图片额度为 0"
	case strings.Contains(msg, "just a moment"), strings.Contains(msg, "cloudflare"):
		return "GROK 触发了 Cloudflare 验证，请配置可用的 CF Cookie/代理后再试"
	case strings.Contains(msg, "grok video http 429"), strings.Contains(msg, "too many requests"):
		return "GROK 视频生成频率受限，请稍后重试，或更换可用账号/代理后再试"
	case strings.Contains(msg, "anti-bot"), strings.Contains(msg, "request rejected"):
		return "GROK 风控拦截了本次请求，请更换代理或稍后重试"
	default:
		return reason
	}
}
