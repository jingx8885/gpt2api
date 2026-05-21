# GROK 视频生成账号链路排查

日期：2026-05-21

## 结论摘要

当前“GROK 视频生成无法使用”不是前端没有发请求，也不是后端没有选中账号。后端已经选中了当前唯一的 GROK 账号，并且请求打到了 `https://grok.com/rest/app-chat/conversations/new`，但 GROK 上游返回：

```text
HTTP 429
{"error":{"code":8,"message":"Too many requests","details":[]}}
```

这说明链路已经到达 GROK，但在“当前账号 + 当前视频生成 payload / 模型链路”这一层被上游拒绝。

目前最关键的判断是：

- 账号本身还能访问 GROK，文本模型额度接口是通的。
- 数据库里的 `grok_quota` 只证明 `auto/fast/expert/heavy` 等文本/聊天模式还有额度，不证明视频模型可用。
- 用同一账号探测 `imagine-video-gen`、`grok-imagine-video`、`video` 的 `rate-limits` 时，上游返回 `404 Model not found`，说明当前后台没有拿到明确的视频模型额度信息。
- 代码里虽然定义了 `videoModelName = "imagine-video-gen"`，但当前视频生成实际 payload 是从 `chatPayload(message, "grok-3")` 改出来的：外层仍走聊天会话接口，再通过 `toolOverrides.videoGen=true` 和 `responseMetadata.modelConfigOverride...videoGenModelConfig` 触发视频。这条模型链路需要和当前 Grok 网页真实请求重新对齐。

## 本次排查范围

本文件只梳理 GROK 账号和视频模型链路，不覆盖 ChatGPT 生图、不覆盖结果缓存、不覆盖前端样式。

涉及代码入口：

- `frontend/apps/user/src/pages/create/CreateStudioPage.tsx`
- `backend/internal/handler/generation_handler.go`
- `backend/internal/provider/grok/grok.go`
- `backend/internal/provider/grok/web_client.go`
- `backend/internal/service/account_test_service.go`
- `backend/internal/service/generation_service.go`
- `backend/internal/service/account_pool.go`

## 复现任务与时间线

### 任务 1：真实打到 GROK 后 429

任务：

```text
task_id = 587ecc663f444c03ab9f8e07f7
provider = grok
model = grok-imagine-video
kind = video
mode = t2v
prompt = 生成下雨的视频，1s 钟
ratio = 16:9
quality = hd
duration = 6
account_id = 3
```

时间线：

```text
2026-05-21 09:07:55 创建任务
2026-05-21 09:07:55 选中 GROK 账号 3
2026-05-21 09:07:58 video.conversation 返回 429
2026-05-21 09:08:02 第二次重试仍返回 429
2026-05-21 09:08:07 第三次重试仍返回 429
2026-05-21 09:08:07 任务失败并退款
```

上游阶段记录：

```text
stage = video.conversation
method = POST
url = https://grok.com/rest/app-chat/conversations/new
status_code = 429
response = {"error":{"code":8,"message":"Too many requests","details":[]}}
```

这证明请求不是卡在本地，也不是没有账号，而是 GROK 上游明确返回限流/额度类错误。

### 任务 2：账号冷却期间直接无可用账号

任务：

```text
task_id = 3f96f4eabfb549d684f55e8488
provider = grok
model = grok-imagine-video
kind = video
status = failed
error = pick account: 暂无可用账号
```

这个任务发生在上一个任务 429 之后。当时账号 3 被标记进入短暂冷却，所以账号池无法取出可用账号。这不是新的上游错误，而是上一轮 429 后的账号池状态结果。

## 当前 GROK 账号状态

当前只有一个 GROK 账号参与调度：

```text
account_id = 3
provider = grok
auth_type = cookie
proxy_id = 1
status = enabled
last_test_status = success
plan_type = basic
```

代理也存在并启用：

```text
proxy_id = 1
protocol = http
host = speedup.hitoor.com
port = 8001
status = enabled
last_check_ok = success
```

说明：

- 账号不是空账号。
- 账号测试曾成功。
- 请求走了代理。
- 上游返回 JSON 429，说明不是 DNS/网络不通。

## 账号额度信息的误区

账号 `oauth_meta.grok_quota` 当前包含这些模式：

```json
{
  "auto": {"remaining": 7, "total": 7},
  "fast": {"remaining": 27, "total": 30},
  "expert": {"remaining": 7, "total": 7},
  "heavy": {"remaining": 20, "total": 20},
  "grok-420-computer-use-sa": {"remaining": 0, "total": 0}
}
```

这些额度来自 `backend/internal/service/account_test_service.go` 中的 `/rest/rate-limits` 探测：

```text
modelName = auto
modelName = fast
modelName = expert
modelName = heavy
modelName = grok-420-computer-use-sa
```

但这里没有视频模型额度。因此后台看到的 `image_quota_remaining = 61` 实际是这些模式额度的汇总，不等于视频生成额度。

用同一账号和同一代理额外探测视频相关模型名时，结果是：

```text
modelName = imagine-video-gen    -> 404 Model not found
modelName = grok-imagine-video   -> 404 Model not found
modelName = video                -> 404 Model not found
```

这个结果说明：当前代码没有一个可靠的“GROK 视频额度 / 视频权限”探测来源。文本额度正常不能推出视频可用。

## 当前后端视频生成链路

用户端提交：

```text
POST /api/v1/gen/video
model = grok-imagine-video
duration = 6
ratio = 16:9
quality = hd
mode = t2v
```

后端 handler：

```go
CreateVideo -> GenerationService.Create
```

Provider 调用：

```go
grok.Provider.Generate
-> web.GenerateVideo
```

模型标准化：

```go
NormalizeVideoModel("grok-imagine-video") -> "grok-imagine-video"
```

但 `GenerateVideo` 内部真实构造 payload 时，关键逻辑是：

```go
message = prompt + " --mode=custom"
payload := c.chatPayload(message, "grok-3")
payload["modelMode"] = "custom"
payload["enableImageGeneration"] = true
payload["returnImageBytes"] = false
payload["toolOverrides"] = map[string]any{"videoGen": true}
payload["responseMetadata"] = {
  "modelConfigOverride": {
    "modelMap": {
      "videoGenModelConfig": {
        "parentPostId": parentPostID,
        "aspectRatio": "16:9",
        "videoLength": 6,
        "resolutionName": "1080p",
        "isVideoEdit": false,
        "mode": "custom",
        "originalPrompt": prompt
      }
    }
  }
}
```

也就是说，当前不是直接把外层模型设成某个明确的视频模型，而是：

```text
聊天模型 grok-3
+ modelMode custom
+ videoGen tool override
+ videoGenModelConfig
```

这条链路以前可能能用，但它高度依赖 Grok Web 当前前端协议。如果 Grok 已经改了视频生成的请求结构、模型名、tool override 字段或 entitlement 校验，就会出现当前这种“账号能登录、文本额度正常、视频接口 429”的情况。

## 已确认不是哪些问题

### 不是前端完全没有提交

日志中有：

```text
POST /api/v1/gen/video -> 200
generation.task_created
generation.task_started
```

说明前端请求已经提交到后端。

### 不是没有选中账号

日志中有：

```text
generation.account_selected account_id=3
```

说明账号池选中了当前 GROK 账号。

### 不是普通网络断开

上游返回的是 GROK JSON：

```json
{"error":{"code":8,"message":"Too many requests","details":[]}}
```

说明请求已经到达 GROK 服务。

### 不是文本模型额度耗尽

同一账号探测文本模式额度仍返回 200，并且有 remaining：

```text
auto remaining=7
fast remaining=27
expert remaining=7
heavy remaining=20
```

但这不代表视频额度可用。

## 当前高概率原因

### 1. 账号没有视频生成权限或视频额度已触发限制

账号 `plan_type = basic`。当前能确认的是文本/聊天额度还有剩余，无法确认视频额度。

GROK 对视频生成返回 429，可能表示：

- basic 账号没有视频生成权限。
- 视频生成额度独立于文本额度，已经耗尽。
- 当前 IP / 账号 / 视频生成接口触发频率限制。

### 2. 后端视频 payload 已经落后于 Grok Web 当前协议

代码里有 `videoModelName = "imagine-video-gen"`，但当前实际生成没有使用该常量作为外层模型。

当前请求仍走：

```text
/rest/app-chat/conversations/new
modelName = grok-3
modelMode = custom
toolOverrides.videoGen = true
```

如果 Grok 当前网页已经改成其他模型名、其他 endpoint、其他 `responseMetadata` 或额外字段，那么后端请求会被上游按错误链路处理。GROK 返回 `Too many requests` 不一定只代表“次数太多”，也可能是该链路被上游统一用 code 8 拦掉。

### 3. 账号测试逻辑没有覆盖视频能力

当前 `testGrokSSO` 只探测这些 `rate-limits` 模式：

```text
auto
fast
expert
heavy
grok-420-computer-use-sa
```

它没有记录：

```text
video_quota_remaining
video_quota_total
video_quota_reset_at
video_entitled
```

所以管理后台显示账号正常，不等于视频生成链路正常。

## 需要下一步确认的事实

### A. 同一个账号在 Grok 官方页面是否能手动生成视频

这是判断“账号权限/额度问题”还是“后端协议问题”的最快方式。

如果官方网页也提示次数限制、不可用或需要升级，则主要是账号/套餐/视频额度问题。

如果官方网页可以正常生成视频，则后端 `GenerateVideo` payload 需要更新。

### B. 抓取 Grok 官方页面当前视频生成请求结构

需要对比这些字段：

```text
endpoint
modelName
modelMode
toolOverrides
responseMetadata.modelConfigOverride
videoGenModelConfig
parentPostId 生成方式
是否仍需要 MEDIA_POST_TYPE_VIDEO 的 parent post
是否需要新的 header / statsig / feature flag
```

抓包时不要保存 Cookie、SSO token、Authorization、完整敏感 header。

### C. 后端增加视频额度探测

如果 Grok 没有公开视频 `rate-limits` 模型名，需要从官方页面实际请求中找出正确的额度接口或响应字段。

后台应区分：

```text
文本/聊天额度
图片额度
视频额度
```

不要再把 `auto/fast/expert/heavy` 的额度合并成视频可用的依据。

## 建议修复方向

### 短期

1. 在账号详情或日志里明确显示：当前 `grok_quota` 是文本/聊天额度，不代表视频可用。
2. GROK 视频 429 时，不要连续对同一个账号重试 3 次；当前只有一个账号时，重复打三次只会更快触发/延长限流。
3. 对 `grok video HTTP 429` 做更准确的用户提示，例如：

```text
GROK 视频生成额度或频率受限，请检查该账号是否具备视频生成权限，或等待额度重置后重试
```

### 中期

1. 增加 `video_quota_*` 字段探测和展示。
2. 如果只有一个账号，429 后直接失败并冷却，不再“retrying with next account”。
3. `generation.upstream` 对 GROK 视频增加更完整但脱敏的 payload 摘要，至少包括：

```text
endpoint
modelName
modelMode
toolOverrides keys
videoLength
resolutionName
aspectRatio
parentPostId 是否存在
```

### 关键代码修复候选

等抓到 Grok 官方页面当前真实请求后，重点检查 `backend/internal/provider/grok/web_client.go`：

```go
payload := c.chatPayload(message, "grok-3")
payload["modelMode"] = defaultVideoMode
payload["toolOverrides"] = map[string]any{"videoGen": true}
payload["responseMetadata"] = ...
```

如果官方页面已经不再这么发，需要把这里改成当前协议。

同时检查未使用的常量：

```go
videoModelName = "imagine-video-gen"
```

当前它存在但没有参与 `GenerateVideo` 请求构造，这很可能是历史实现残留或未接完的模型链路。

## 当前判断

当前问题确实集中在“GROK 账号 + Grok Imagine Video 模型链路”上。

更精确地说：

```text
账号可登录，文本额度可查；
视频请求能到 GROK；
GROK 对当前视频生成 payload 返回 429；
现有账号测试没有证明视频能力；
现有后端视频 payload 使用聊天模型 + videoGen override，需和当前 Grok 网页协议重新对齐。
```

因此下一步不应继续查前端显示或 ChatGPT 链路，而应优先做两件事：

1. 用同一个账号在 Grok 官方网页手动确认视频生成是否可用。
2. 抓取官方网页当前视频生成请求，和后端 `GenerateVideo` payload 做字段级对比。
