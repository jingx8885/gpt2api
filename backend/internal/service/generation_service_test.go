package service

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/kleinai/backend/internal/model"
)

func TestProviderCooldownGrokForbiddenIsTransient(t *testing.T) {
	err := errors.New(`grok upload HTTP 403: <!DOCTYPE html><html><head><title>Just a moment...</title></head></html>`)
	if got := providerCooldown(err); got != 0 {
		t.Fatalf("expected transient cooldown 0, got %s", got)
	}
}

func TestProviderCooldownRetryable429StillCooldowns(t *testing.T) {
	err := errors.New(`provider call: grok video HTTP 429: {"error":{"code":8,"message":"Too many requests"}}`)
	got := providerCooldown(err)
	if got < 30*time.Minute {
		t.Fatalf("expected 429 cooldown >= 30m, got %s", got)
	}
}

func TestChatGPTWebChallengeIsNotRetryableOrFatal(t *testing.T) {
	err := errors.New(`provider call: chatgpt_web_challenge: web.bootstrap HTTP 403`)
	if !isChatGPTWebChallengeError(err) {
		t.Fatalf("expected chatgpt web challenge")
	}
	if retryableProviderError(err) {
		t.Fatalf("challenge should not retry through account rotation")
	}
	if isFatalOAuthRefreshError(err) {
		t.Fatalf("challenge should not be treated as an OAuth refresh failure")
	}
	if got := providerCooldown(err); got != 5*time.Minute {
		t.Fatalf("expected short cooldown 5m, got %s", got)
	}
}

func TestChatGPTWebChallengeUserFacingError(t *testing.T) {
	got := userFacingGenerationError(`provider call: chatgpt_web_challenge: web.bootstrap HTTP 403`)
	want := "ChatGPT Web 触发验证/风控，请在管理后台检查账号代理或切换 HTTP 协议后重试"
	if got != want {
		t.Fatalf("userFacingGenerationError() = %q, want %q", got, want)
	}
}

func TestChatGPTWebContentPolicyUserFacingError(t *testing.T) {
	err := errors.New(`provider call: chatgpt_web_content_policy: content_policy: 非常抱歉，生成的图片可能违反了我们的内容政策。如果你认为此判断有误，请重试或修改提示语。`)
	if !isChatGPTWebContentPolicyError(err) {
		t.Fatalf("expected ChatGPT web content policy error")
	}
	if retryableProviderError(err) {
		t.Fatalf("content policy rejection should not retry through account rotation")
	}
	if got := providerCooldown(err); got != 0 {
		t.Fatalf("providerCooldown() = %s, want 0", got)
	}
	got := userFacingGenerationError(err.Error())
	want := "上游拒绝生成：提示词可能触发内容政策，请修改提示后重试"
	if got != want {
		t.Fatalf("userFacingGenerationError() = %q, want %q", got, want)
	}
}

func TestChatGPTWebImageLimitIsQuotaLimitedUserFacingError(t *testing.T) {
	err := errors.New(`provider call: chatgpt_web_image_limit: image_limit: You've hit the free plan limit for image generation requests. You can create more images when the limit resets in 20 hours and 22 minutes.`)
	if !isChatGPTWebImageLimitError(err) {
		t.Fatalf("expected ChatGPT web image limit error")
	}
	if !isUsageLimitReachedError(err) {
		t.Fatalf("expected image limit to be treated as usage limit")
	}
	if !retryableProviderError(err) {
		t.Fatalf("image limit should retry through account rotation when another account is available")
	}
	got := userFacingGenerationError(err.Error())
	want := "ChatGPT 图片生成额度已用尽，请等待额度重置或更换账号后重试"
	if got != want {
		t.Fatalf("userFacingGenerationError() = %q, want %q", got, want)
	}
}

func TestChatGPTCodexImageLimitIsQuotaLimitedUserFacingError(t *testing.T) {
	err := errors.New(`provider call: chatgpt_codex_image_limit: gpt image2 codex image_limit: You've hit the free plan limit for image generation requests. You can create more images when the limit resets in 20 hours and 22 minutes.`)
	if !isChatGPTWebImageLimitError(err) {
		t.Fatalf("expected ChatGPT codex image limit error")
	}
	if !isUsageLimitReachedError(err) {
		t.Fatalf("expected codex image limit to be treated as usage limit")
	}
	if !retryableProviderError(err) {
		t.Fatalf("codex image limit should retry through account rotation when another account is available")
	}
	got := userFacingGenerationError(err.Error())
	want := "ChatGPT 图片生成额度已用尽，请等待额度重置或更换账号后重试"
	if got != want {
		t.Fatalf("userFacingGenerationError() = %q, want %q", got, want)
	}
}

func TestKnownZeroCodexImageQuota(t *testing.T) {
	zeroMeta := `{"client_id":"app_EMoamEEZ73f0CkXaXp7hrann","image_quota_remaining":0,"image_quota_total":2}`
	nonZeroMeta := `{"client_id":"app_EMoamEEZ73f0CkXaXp7hrann","image_quota_remaining":1,"image_quota_total":2}`
	unknownMeta := `{"client_id":"app_EMoamEEZ73f0CkXaXp7hrann"}`

	if !knownZeroCodexImageQuota(&model.Account{Provider: model.ProviderGPT, AuthType: model.AuthTypeOAuth, OAuthMeta: &zeroMeta}) {
		t.Fatalf("expected known zero quota")
	}
	if knownZeroCodexImageQuota(&model.Account{Provider: model.ProviderGPT, AuthType: model.AuthTypeOAuth, OAuthMeta: &nonZeroMeta}) {
		t.Fatalf("non-zero quota should be available")
	}
	if knownZeroCodexImageQuota(&model.Account{Provider: model.ProviderGPT, AuthType: model.AuthTypeOAuth, OAuthMeta: &unknownMeta}) {
		t.Fatalf("unknown quota should not be treated as zero")
	}
}

func TestCodexZeroQuotaUserFacingError(t *testing.T) {
	got := userFacingGenerationError(`pick account: [502203] 暂无可用 Codex 图片账号：候选账号图片额度为 0`)
	want := "暂无可用 Codex 图片账号：候选账号图片额度为 0"
	if got != want {
		t.Fatalf("userFacingGenerationError() = %q, want %q", got, want)
	}
}

func TestChatGPTWebLocalPathErrorIsTransientProviderPath(t *testing.T) {
	err := errors.New(`provider call: gpt image2 web wait: context deadline exceeded`)
	if !isTransientProviderPathError(model.ProviderGPT, err) {
		t.Fatalf("expected ChatGPT web wait timeout to be a transient provider path error")
	}
	if isUsageLimitReachedError(err) {
		t.Fatalf("web wait timeout should not be treated as usage limit")
	}
	if retryableProviderError(err) {
		t.Fatalf("web wait timeout should not rotate through accounts")
	}
}

func TestChatGPTWebQuotaAndChallengeAreNotLocalPathErrors(t *testing.T) {
	quotaErr := errors.New(`provider call: chatgpt_web_image_limit: image_limit: You've hit the free plan limit for image generation requests.`)
	if isTransientProviderPathError(model.ProviderGPT, quotaErr) {
		t.Fatalf("quota limit should not be classified as local provider path error")
	}
	challengeErr := errors.New(`provider call: chatgpt_web_challenge: web.bootstrap HTTP 403`)
	if isTransientProviderPathError(model.ProviderGPT, challengeErr) {
		t.Fatalf("challenge should not be classified as local provider path error")
	}
}

func TestCacheResultAssetsStoresDataURLAsLocalShortURL(t *testing.T) {
	root := t.TempDir()
	t.Setenv("KLEIN_STORAGE_ROOT", root)
	svc := &GenerationService{}
	task := &model.GenerationTask{TaskID: "task-data-url"}
	raw := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("png-bytes"))
	results := []*model.GenerationResult{{TaskID: task.TaskID, Kind: "image", URL: raw}}

	if err := svc.cacheResultAssets(context.Background(), task, nil, results); err != nil {
		t.Fatalf("cacheResultAssets() error = %v", err)
	}
	if got := results[0].URL; !strings.HasPrefix(got, "/api/v1/gen/cached/generated/") {
		t.Fatalf("cached URL = %q, want generated cache URL", got)
	}
	if len(results[0].URL) > generationResultURLMaxLen {
		t.Fatalf("cached URL length = %d, want <= %d", len(results[0].URL), generationResultURLMaxLen)
	}
	rel := strings.TrimPrefix(results[0].URL, "/api/v1/gen/cached/")
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
		t.Fatalf("cached file missing: %v", err)
	}
}

func TestCacheResultAssetsRejectsInlineDataURLWhenCacheFails(t *testing.T) {
	rootFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(rootFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KLEIN_STORAGE_ROOT", rootFile)
	svc := &GenerationService{}
	task := &model.GenerationTask{TaskID: "task-cache-fails"}
	raw := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("png-bytes"))
	results := []*model.GenerationResult{{TaskID: task.TaskID, Kind: "image", URL: raw}}

	err := svc.cacheResultAssets(context.Background(), task, nil, results)
	if err == nil {
		t.Fatal("cacheResultAssets() error = nil, want inline data URL rejection")
	}
	if !strings.Contains(err.Error(), "inline data URL") {
		t.Fatalf("cacheResultAssets() error = %q, want inline data URL", err)
	}
	if results[0].URL != raw {
		t.Fatalf("result URL changed to %q despite cache failure", results[0].URL)
	}
}

func TestPersistTaskSuccessFailureMarksTaskFailed(t *testing.T) {
	repo := &fakeGenerationRepo{setSucceededErr: errors.New("insert generation_result: data too long")}
	svc := &GenerationService{repo: repo}
	task := &model.GenerationTask{TaskID: "task-persist-fails", Provider: "gpt", ModelCode: "gpt-image-2", Kind: "image"}
	ok := svc.persistTaskSuccess(context.Background(), zap.NewNop(), task, &model.Account{ID: 2}, []*model.GenerationResult{{TaskID: task.TaskID, URL: "/api/v1/gen/cached/a.png"}})

	if ok {
		t.Fatal("persistTaskSuccess() = true, want false")
	}
	if repo.failedTaskID != task.TaskID {
		t.Fatalf("failedTaskID = %q, want %q", repo.failedTaskID, task.TaskID)
	}
	if !strings.Contains(repo.failedReason, "insert generation_result") {
		t.Fatalf("failedReason = %q, want persist error", repo.failedReason)
	}
}

func TestGenerationLogHelpersUseSafeURLsAndStorageRoot(t *testing.T) {
	root := t.TempDir()
	t.Setenv("KLEIN_STORAGE_ROOT", root)

	gotFile := cachedResultFile("/api/v1/gen/cached/generated/2026/05/20/task_0.png")
	wantFile := filepath.Join(root, "generated", "2026", "05", "20", "task_0.png")
	if gotFile != wantFile {
		t.Fatalf("cachedResultFile() = %q, want %q", gotFile, wantFile)
	}

	if got := safeLogResultURL("data:image/png;base64,secret"); got != "data:<redacted>" {
		t.Fatalf("safeLogResultURL(data) = %q", got)
	}
	if got := safeLogResultURL("https://example.test/path/image.png?token=secret#frag"); got != "https://example.test/path/image.png" {
		t.Fatalf("safeLogResultURL(remote) = %q", got)
	}
}

type fakeGenerationRepo struct {
	setSucceededErr error
	failedTaskID    string
	failedReason    string
}

func (f *fakeGenerationRepo) GetByIdem(context.Context, uint64, string) (*model.GenerationTask, error) {
	return nil, errors.New("not found")
}

func (f *fakeGenerationRepo) Create(context.Context, *model.GenerationTask) error { return nil }

func (f *fakeGenerationRepo) SetFailed(_ context.Context, taskID, reason string) error {
	f.failedTaskID = taskID
	f.failedReason = reason
	return nil
}

func (f *fakeGenerationRepo) SetRunning(context.Context, string, uint64) error { return nil }

func (f *fakeGenerationRepo) SetSucceeded(context.Context, string, []*model.GenerationResult) error {
	return f.setSucceededErr
}

func (f *fakeGenerationRepo) CreateUpstreamLog(context.Context, *model.GenerationUpstreamLog) error {
	return nil
}
