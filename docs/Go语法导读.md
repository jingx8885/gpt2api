# Go 语法导读：面向 C++ / Java 背景读者

> 目标读者：学过 C++、Java，有一年左右开发经验，但还不熟 Go。
>
> 阅读目标：读完后能顺着本项目的 Go 后端代码，看懂一次请求从 `cmd` 入口、`router`、`handler`、`service`、`repo` 到 `model/provider` 的主要语法和代码组织方式。

## 1. 先把 Go 和 C++ / Java 的差异放在脑子里

Go 看起来像 C 系语法，但它的编程模型更接近“简单组合 + 接口 + 显式错误处理”：

| 主题 | C++ / Java 常见写法 | Go 的写法 |
| --- | --- | --- |
| 类 | `class UserService { ... }` | 没有 class，用 `struct` + 方法 |
| 继承 | `extends` / `virtual` | 不鼓励继承，主要用组合和接口 |
| 接口 | `implements Interface` | 隐式实现：方法集匹配就算实现 |
| 异常 | `try/catch/throw` | 函数返回 `error`，调用方显式判断 |
| 泛型 | Java 泛型 / C++ template | Go 有泛型，但本项目大多数业务代码没有用 |
| 指针 | C++ 指针复杂，Java 无显式指针 | Go 有指针，但没有指针运算 |
| 包管理 | Maven/Gradle、CMake | `go.mod` + `go test` / `go build` |
| 并发 | Thread、Executor、Future | goroutine、channel、context、sync |

本项目后端是典型 Go Web 项目：

```text
backend/
  cmd/          每个服务的 main 入口
  internal/     项目内部业务代码，外部包不能 import
  pkg/          可复用基础库
  migrations/   数据库迁移
```

最重要的后端分层是：

```text
handler -> service -> repo -> model
```

读代码时不要一开始钻进所有文件。先找入口，再顺着调用链走。

## 2. module、package 和 import

Go 项目根模块由 `backend/go.mod` 定义：

```go
module github.com/kleinai/backend

go 1.24
```

这表示后端代码里的完整 import 路径都从 `github.com/kleinai/backend` 开始，比如：

```go
import (
    "net/http"

    "github.com/gin-gonic/gin"

    "github.com/kleinai/backend/internal/router"
    "github.com/kleinai/backend/pkg/logger"
)
```

Go 每个 `.go` 文件开头都要声明包名：

```go
package handler
```

同一个目录下的 `.go` 文件通常必须属于同一个 package。目录名和 package 名大多数时候一致，但 Go 真正认的是 `package xxx` 这一行。

### 2.1 `internal` 和 `pkg`

本项目的 `internal/` 是 Go 的特殊目录：只有 `github.com/kleinai/backend` 模块内部能 import 它，外部项目不能直接引用。

```text
backend/internal/service   项目内部业务服务
backend/pkg/errcode        可被复用的基础库
```

这点类似 Java 里希望隐藏实现细节，但 Go 是通过目录规则强制限制。

## 3. main 函数和服务入口

Go 程序从 `package main` 的 `func main()` 启动。本项目有多个二进制入口：

```text
backend/cmd/api/main.go       用户端 API
backend/cmd/admin/main.go     管理后台 API
backend/cmd/openai/main.go    OpenAI 兼容 API
backend/cmd/worker/main.go    后台 worker
```

以用户端 API 为例：

```go
package main

const serviceName = "api"

func main() {
    deps, err := bootstrap.Init(serviceName)
    if err != nil {
        panic(err)
    }
    defer logger.Sync()

    r := router.New(router.Options{ServiceName: serviceName, Deps: deps})
    router.MountAPI(r, deps)
}
```

这里有几个核心语法点：

- `const serviceName = "api"`：声明常量。
- `deps, err := ...`：短变量声明，可以一次接收多个返回值。
- `if err != nil { ... }`：Go 没有异常，错误通常作为最后一个返回值。
- `defer logger.Sync()`：当前函数结束前执行，常用于关闭资源、刷日志、释放锁。
- `router.Options{...}`：结构体字面量，类似 Java 里 new 一个对象并填字段，但 Go 没有构造器语法。

## 4. 变量、常量和零值

Go 常见变量声明方式：

```go
var page int
page = 1

pageSize := 20

var total int64 = 0
```

`:=` 只能在函数内部使用，是 Go 里最常见的局部变量声明。

Go 有“零值”概念，变量即使不显式初始化，也有默认值：

| 类型 | 零值 |
| --- | --- |
| `int` / `int64` / `uint64` | `0` |
| `bool` | `false` |
| `string` | `""` |
| 指针、slice、map、interface、function | `nil` |
| struct | 每个字段都是对应零值 |

例如本项目里常见写法：

```go
count := req.Count
if count <= 0 {
    count = 1
}
```

这表示如果请求没有传 `count`，或者传了非法的非正数，就使用默认值 `1`。

## 5. 基本类型和本项目常见类型

本项目常见类型：

```go
string
bool
int
int8
int64
uint64
time.Time
time.Duration
map[string]any
[]string
```

需要注意：

- `uint64` 经常用于数据库主键，比如 `UserID uint64`。
- `int8` 常用于小状态码，比如任务状态 `Status int8`。
- `time.Duration` 表示时间长度，比如 `30 * time.Second`。
- `any` 是 `interface{}` 的别名，表示“任意类型”，类似 Java 的 `Object`，但更轻量。

示例：

```go
params := req.Params
if params == nil {
    params = map[string]any{}
}
params["quality"] = req.Quality
```

这里 `map[string]any` 表示 key 是字符串，value 可以是任意类型。

## 6. 结构体：Go 里的“数据对象”

Go 没有 class，数据结构用 `struct`。

本项目 DTO 示例：

```go
type CreateImageReq struct {
    ModelCode string         `json:"model"      binding:"required,max=64"`
    Prompt    string         `json:"prompt"     binding:"required,min=1,max=4000"`
    Count     int            `json:"count"      binding:"omitempty,min=1,max=4"`
    Params    map[string]any `json:"params"     binding:"omitempty"`
}
```

这相当于 Java 里的请求类：

```java
class CreateImageReq {
    String modelCode;
    String prompt;
    int count;
    Map<String, Object> params;
}
```

但 Go 的字段后面还经常带反引号 tag：

```go
`json:"model" binding:"required,max=64"`
```

tag 是反射读取的元数据。本项目里常见 tag：

- `json:"model"`：JSON 字段名。
- `binding:"required"`：Gin 参数绑定校验规则。
- `gorm:"column:task_id;size:26"`：GORM 数据库映射规则。

## 7. 大小写就是可见性

Go 没有 `public/private/protected` 关键字。标识符首字母是否大写决定可见性：

```go
type GenerationHandler struct { ... } // 包外可见
func NewGenerationHandler(...) ...    // 包外可见

type publicModelResp struct { ... }   // 只在 handler 包内可见
func normalizeVideoDuration(...) ...  // 只在当前包内可见
```

可以粗略理解为：

- 大写开头：`public`
- 小写开头：包内私有

这个规则对类型、函数、方法、字段、常量、变量都适用。

## 8. 指针、值和 nil

Go 有指针：

```go
svc *service.GenerationService
```

`*T` 表示指向 `T` 的指针。它和 C++ 指针长得像，但 Go 不允许指针运算，所以安全很多。

本项目大量使用指针有几个原因：

1. 避免复制大的结构体。
2. 允许修改同一个对象。
3. 用 `nil` 表示“没有值”。
4. 和 GORM、Gin、Redis 等库的 API 习惯保持一致。

例如 model 里：

```go
NegPrompt  *string    `gorm:"column:neg_prompt;type:text" json:"neg_prompt,omitempty"`
StartedAt  *time.Time `gorm:"column:started_at" json:"started_at,omitempty"`
AccountID  *uint64    `gorm:"column:account_id" json:"account_id,omitempty"`
```

为什么不用普通 `string` / `time.Time` / `uint64`？

- 普通 `string` 的零值是 `""`，无法区分“没填”和“填了空字符串”。
- 普通 `time.Time` 的零值是 `0001-01-01...`，不如 `nil` 清楚。
- 普通 `uint64` 的零值是 `0`，但数据库外键可能需要真正的 NULL。

所以可选字段常用指针。

## 9. 函数和多返回值

Go 函数格式：

```go
func 函数名(参数名 参数类型) 返回类型 {
    ...
}
```

本项目常见：

```go
func (r *GenerationRepo) GetByTaskID(ctx context.Context, taskID string) (*model.GenerationTask, error) {
    var t model.GenerationTask
    err := r.db.WithContext(ctx).
        Where("task_id = ? AND deleted_at IS NULL", taskID).
        First(&t).Error
    if err != nil {
        return nil, mapErr(err)
    }
    return &t, nil
}
```

关键点：

- `(*model.GenerationTask, error)`：返回两个值。
- 成功时返回 `&t, nil`。
- 失败时返回 `nil, err`。
- `&t` 是取地址。
- `nil` 类似 Java 的 `null`，但只能用于指针、slice、map、channel、function、interface 等类型。

## 10. 方法：给 struct 绑定行为

Go 方法是在函数名前面加 receiver：

```go
func (r *GenerationRepo) Create(ctx context.Context, t *model.GenerationTask) error {
    return r.db.WithContext(ctx).Create(t).Error
}
```

`(r *GenerationRepo)` 表示这个函数属于 `GenerationRepo`，类似 Java 的实例方法：

```java
class GenerationRepo {
    Error create(Context ctx, GenerationTask t) { ... }
}
```

receiver 常见两种：

```go
func (r GenerationRepo) Foo()     // 值接收者，会复制一份
func (r *GenerationRepo) Foo()    // 指针接收者，不复制，可修改对象
```

本项目 service、repo、handler 大多用指针接收者：

```go
func (h *GenerationHandler) CreateImage(c *gin.Context) { ... }
func (s *GenerationService) Create(ctx context.Context, req CreateRequest) (*model.GenerationTask, error) { ... }
func (r *GenerationRepo) SetFailed(ctx context.Context, taskID, reason string) error { ... }
```

因为它们内部持有 DB、配置、缓存、锁、依赖对象，不应该每次调用都复制。

## 11. 构造函数：Go 没有 constructor，但常用 NewXxx

Go 没有 Java/C++ 那种构造函数语法。惯例是写一个普通函数：

```go
func NewGenerationRepo(db *gorm.DB) *GenerationRepo {
    return &GenerationRepo{db: db}
}
```

handler 也是这样：

```go
func NewGenerationHandler(
    svc *service.GenerationService,
    chatSvc *service.ChatService,
    r *repo.GenerationRepo,
    accRepo *repo.AccountRepo,
    cfg *service.SystemConfigService,
    aes *crypto.AESGCM,
) *GenerationHandler {
    return &GenerationHandler{
        svc: svc,
        chatSvc: chatSvc,
        repo: r,
        accRepo: accRepo,
        cfg: cfg,
        aes: aes,
    }
}
```

这就是依赖注入。`router` 负责把 repo、service、handler 组装起来。

## 12. 接口：隐式实现

Go interface 定义“需要哪些方法”：

```go
type Provider interface {
    Name() string
    Generate(ctx context.Context, req *Request) (*Result, error)
}
```

任何类型只要实现了这两个方法，就自动满足 `provider.Provider` 接口，不需要写：

```java
implements Provider
```

本项目 `GenerationService` 只依赖接口：

```go
providers map[string]provider.Provider
```

好处是 service 不关心 GPT、GROK、mock 的具体实现，只要它们都有 `Generate` 方法即可。

这和 Java 面向接口编程很像，但 Go 是隐式匹配，少了显式声明。

## 13. 数组、slice 和 map

Go 里很少直接用数组，更多用 slice。

```go
RefAssets []string
```

`[]string` 是字符串 slice，类似 Java 的 `List<String>`，但更接近动态数组视图。

常见操作：

```go
parts := []map[string]any{{"type": "text", "text": req.Prompt}}

for _, u := range req.Images {
    if strings.TrimSpace(u) != "" {
        parts = append(parts, map[string]any{
            "type": "image_url",
            "image_url": map[string]any{"url": strings.TrimSpace(u)},
        })
    }
}
```

这里有几个语法点：

- `[]map[string]any{...}`：创建一个 slice，元素类型是 map。
- `for _, u := range req.Images`：遍历 slice。
- `_` 表示忽略索引。
- `append(parts, x)` 返回新的 slice，要重新赋值给 `parts`。

map 示例：

```go
params := map[string]any{}
params["ratio"] = req.Ratio
params["quality"] = req.Quality
```

读取 map 时常用“逗号 ok”：

```go
if v, ok := c.Get(string(CtxUID)); ok {
    if uid, ok2 := v.(uint64); ok2 {
        return uid
    }
}
```

`ok` 表示 key 是否存在，或者类型断言是否成功。

## 14. if、switch、for

Go 的控制流比 C++/Java 少：

- 没有 `while`，只有 `for`。
- `if` 条件不用括号。
- `switch` 默认不会自动 fallthrough。

### 14.1 if

```go
if req.Count <= 0 {
    req.Count = 1
}
```

Go 的 `if` 可以带短声明：

```go
if err := c.ShouldBindJSON(&req); err != nil {
    response.Fail(c, errcode.InvalidParam.Wrap(err))
    return
}
```

这里 `err` 只在这个 `if` 语句内可见。

### 14.2 switch

```go
switch strategy {
case "weighted_rr":
    return p.pickWeighted(bucket), nil
default:
    return p.pickRR(bucket), nil
}
```

Go 的 `switch` 每个 case 默认自带 break。

### 14.3 for

普通循环：

```go
for attempt := 1; attempt <= maxAttempts; attempt++ {
    ...
}
```

遍历 slice：

```go
for _, it := range bucket.items {
    ...
}
```

无限循环：

```go
for {
    ...
}
```

## 15. 错误处理：没有异常，显式返回 error

Go 的错误处理核心模式：

```go
result, err := doSomething()
if err != nil {
    return nil, err
}
return result, nil
```

本项目会把底层错误包装成业务错误：

```go
if err := c.ShouldBindJSON(&req); err != nil {
    response.Fail(c, errcode.InvalidParam.Wrap(err))
    return
}
```

`errcode.InvalidParam` 是预定义业务错误。`Wrap(err)` 会保留底层错误，方便日志和排查。

错误类型实现了 Go 内置的 `error` 接口：

```go
func (e *Error) Error() string {
    ...
}
```

只要一个类型有：

```go
Error() string
```

它就是一个 `error`。

### 15.1 `%w` 包装错误

Go 标准库里常用：

```go
return nil, fmt.Errorf("load config: %w", err)
```

`%w` 表示包装错误，后面可以用 `errors.Is` / `errors.As` 判断。

本项目在 `bootstrap.Init` 里经常这样写，含义是：在原始错误外面加一层上下文。

## 16. defer：延迟执行

`defer` 会在当前函数返回前执行：

```go
defer logger.Sync()
```

典型用途：

- 关闭文件。
- 释放锁。
- cancel context。
- 刷日志。

例如：

```go
rctx, cancel := context.WithTimeout(ctx, timeout)
out, err := prov.Generate(rctx, provReq)
cancel()
```

这里代码手动调用了 `cancel()`。很多场景也会写成：

```go
rctx, cancel := context.WithTimeout(ctx, timeout)
defer cancel()
```

但在循环里要小心，`defer` 会等函数退出才执行，不是本轮循环结束就执行。本项目在重试循环里直接 `cancel()`，是为了及时释放资源。

## 17. context：请求生命周期和取消信号

Go Web 项目几乎所有下游调用都会传 `context.Context`：

```go
func (s *GenerationService) Create(ctx context.Context, req CreateRequest) (*model.GenerationTask, error)
```

它通常承载：

- 请求取消信号。
- 超时时间。
- trace id / 用户 id 等请求级信息。

从 Gin 请求里取 context：

```go
c.Request.Context()
```

设置超时：

```go
rctx, cancel := context.WithTimeout(ctx, timeout)
out, err := prov.Generate(rctx, provReq)
cancel()
```

中间件里也会把 UID 写入 context：

```go
ctx := context.WithValue(c.Request.Context(), CtxUID, claims.UID)
c.Request = c.Request.WithContext(ctx)
```

实际业务代码一般不建议随意塞 value，更多用于框架、中间件、日志链路。

## 18. goroutine、channel 和并发

Go 并发最显眼的语法是 `go`：

```go
go s.runTask(context.Background(), t)
```

这表示启动一个 goroutine，在后台执行任务。可以类比成轻量级线程，但 goroutine 成本更低，由 Go runtime 调度。

本项目创建生成任务后，先写入数据库并预扣费，然后后台调用 provider：

```text
handler CreateImage
  -> service.Create
    -> repo.Create
    -> billing.PreDeduct
    -> go s.runTask(...)
```

channel 示例在启动 HTTP 服务时出现：

```go
errCh := make(chan error, 1)
go func() {
    if err := srv.ListenAndServe(); err != nil {
        errCh <- err
    }
}()

select {
case err := <-errCh:
    return err
case <-ctx.Done():
    ...
}
```

语法点：

- `make(chan error, 1)`：创建一个容量为 1 的 error channel。
- `go func() { ... }()`：启动匿名函数 goroutine。
- `errCh <- err`：发送数据到 channel。
- `<-errCh`：从 channel 接收数据。
- `select`：等待多个 channel，哪个先就执行哪个 case。

## 19. sync、锁和只执行一次

本项目账号池里有锁：

```go
type AccountPool struct {
    mu      sync.RWMutex
    buckets map[string]*providerBucket
    busyMu  sync.Mutex
    busy    map[uint64]struct{}
}
```

`sync.RWMutex` 是读写锁：

```go
p.mu.RLock()
b, ok := p.buckets[provider]
p.mu.RUnlock()
```

写入时：

```go
p.mu.Lock()
p.buckets[provider] = b
p.mu.Unlock()
```

配置加载里使用了 `sync.Once`：

```go
var (
    cfg  *Config
    once sync.Once
)

func Load() (*Config, error) {
    once.Do(func() {
        cfg, loadErr = loadInternal()
    })
    return cfg, loadErr
}
```

含义：无论多少 goroutine 调用 `Load()`，`loadInternal()` 只执行一次。

## 20. struct tag：Gin、JSON、GORM 的桥梁

本项目大量依赖 struct tag。它们不是 Go 编译器直接使用，而是库通过反射读取。

DTO tag：

```go
ModelCode string `json:"model" binding:"required,max=64"`
```

含义：

- JSON 请求字段叫 `model`。
- Gin 绑定时必须存在。
- 最大长度 64。

GORM model tag：

```go
TaskID string `gorm:"column:task_id;size:26;not null;uniqueIndex:uk_task_id" json:"task_id"`
```

含义：

- 数据库列名是 `task_id`。
- 长度 26。
- 非空。
- 有唯一索引。
- JSON 输出字段名是 `task_id`。

和 Java 注解很像：

```java
@JsonProperty("task_id")
@Column(name = "task_id", nullable = false)
private String taskId;
```

只是 Go 用反引号字符串承载这些元数据。

## 21. Gin handler 怎么读

本项目 handler 典型模式：

```go
func (h *GenerationHandler) CreateImage(c *gin.Context) {
    var req dto.CreateImageReq
    if err := c.ShouldBindJSON(&req); err != nil {
        response.Fail(c, errcode.InvalidParam.Wrap(err))
        return
    }
    uid := middleware.MustUID(c)

    t, err := h.svc.Create(c.Request.Context(), service.CreateRequest{
        UserID:    uid,
        Kind:      provider.KindImage,
        ModelCode: req.ModelCode,
        Prompt:    req.Prompt,
    })
    if err != nil {
        response.Fail(c, err)
        return
    }
    response.OK(c, taskToResp(t, nil))
}
```

读法：

1. `var req dto.CreateImageReq`：声明请求对象。
2. `c.ShouldBindJSON(&req)`：把 JSON body 绑定到结构体，并执行 binding tag 校验。
3. `middleware.MustUID(c)`：从登录中间件取当前用户 ID。
4. `h.svc.Create(...)`：调用 service，handler 不写核心业务。
5. `response.Fail` / `response.OK`：统一响应。

handler 不应该做复杂业务判断。这个项目规则里也明确要求 handler 只做参数绑定、调用 service、响应组装。

## 22. service 怎么读

service 是业务编排层。以 `GenerationService.Create` 为例，它做了这些事：

```text
1. 设置默认 count / idem key
2. 查幂等任务
3. 计算费用
4. 生成 taskID
5. 组装 model.GenerationTask
6. repo.Create 写库
7. billing.PreDeduct 预扣点数
8. go s.runTask(...) 后台执行 provider 调用
```

语法上重点看：

```go
type GenerationService struct {
    db        *gorm.DB
    repo      generationTaskRepo
    pool      *AccountPool
    billing   *BillingService
    providers map[string]provider.Provider
    priceFn   PriceFunc
    aes       *crypto.AESGCM
    proxySvc  *ProxyService
    cfg       *SystemConfigService
}
```

这就是 Go 里的“对象状态”。没有 class，但 `struct + method` 已经能表达 Java service class 的概念。

`generationTaskRepo` 是一个小接口：

```go
type generationTaskRepo interface {
    GetByIdem(ctx context.Context, userID uint64, idem string) (*model.GenerationTask, error)
    Create(ctx context.Context, t *model.GenerationTask) error
    SetFailed(ctx context.Context, taskID, reason string) error
}
```

这有利于测试：service 不一定必须依赖真实 DB repo，也可以用假的 repo 实现这个接口。

## 23. repo 和 GORM 怎么读

repo 负责数据库访问。典型写法：

```go
func (r *GenerationRepo) GetByTaskID(ctx context.Context, taskID string) (*model.GenerationTask, error) {
    var t model.GenerationTask
    err := r.db.WithContext(ctx).
        Where("task_id = ? AND deleted_at IS NULL", taskID).
        First(&t).Error
    if err != nil {
        return nil, mapErr(err)
    }
    return &t, nil
}
```

链式调用来自 GORM：

```go
r.db.WithContext(ctx).
    Where(...).
    First(&t).
    Error
```

类似 Java 里：

```java
repository.findFirstByTaskIdAndDeletedAtIsNull(taskId)
```

但 GORM 更像 builder。注意 `First(&t)` 传的是指针，因为 GORM 要把查询结果写入 `t`。

事务写法：

```go
return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
    if err := tx.Model(&model.GenerationTask{}).
        Where("task_id = ?", taskID).
        Updates(map[string]any{...}).Error; err != nil {
        return err
    }
    return nil
})
```

闭包返回 `nil` 表示提交事务，返回 error 表示回滚。

## 24. model 怎么读

model 是数据库实体：

```go
type GenerationTask struct {
    ID         uint64     `gorm:"primaryKey;column:id" json:"id"`
    TaskID     string     `gorm:"column:task_id;size:26;not null;uniqueIndex:uk_task_id" json:"task_id"`
    UserID     uint64     `gorm:"column:user_id;not null" json:"user_id"`
    Status     int8       `gorm:"column:status;not null;default:0" json:"status"`
    StartedAt  *time.Time `gorm:"column:started_at" json:"started_at,omitempty"`
    CreatedAt  time.Time  `gorm:"column:created_at;autoCreateTime" json:"created_at"`
}

func (GenerationTask) TableName() string {
    return "generation_task"
}
```

重点：

- 字段大写，GORM/JSON 才能从包外访问。
- `gorm` tag 负责数据库映射。
- `json` tag 负责 API 输出。
- `TableName()` 明确表名，不依赖 GORM 默认复数规则。

任务状态用常量：

```go
const (
    GenStatusPending   = 0
    GenStatusRunning   = 1
    GenStatusSucceeded = 2
    GenStatusFailed    = 3
    GenStatusRefunded  = 4
)
```

这类似 Java 里的 `static final int`。如果状态语义更复杂，Java 可能会用 enum；Go 里常用 const 分组。

## 25. provider 抽象怎么读

`backend/internal/provider/provider.go` 定义了上游能力的统一接口：

```go
type Kind string

const (
    KindChat  Kind = "chat"
    KindImage Kind = "image"
    KindVideo Kind = "video"
)

type Provider interface {
    Name() string
    Generate(ctx context.Context, req *Request) (*Result, error)
}
```

`Kind` 是基于 string 定义的新类型：

```go
type Kind string
```

它比直接用 `string` 更有领域语义。调用时会看到：

```go
Kind: provider.KindImage
```

这比裸写 `"image"` 更不容易写错。

`Provider` 接口让调度层不直接依赖 GPT/GROK 实现：

```go
prov, ok := s.providers[t.Provider]
if !ok {
    s.failTask(ctx, t, "provider not registered: "+t.Provider)
    return
}

out, err := prov.Generate(rctx, provReq)
```

这就是本项目扩展新上游 provider 的核心入口。

## 26. JSON marshal / unmarshal

Go 标准库 `encoding/json` 常见用法：

```go
paramsJSON, _ := json.Marshal(req.Params)
```

把 Go 对象转成 JSON 字节。

```go
var params map[string]any
_ = json.Unmarshal([]byte(t.Params), &params)
```

把 JSON 字符串解析回 Go 对象。

注意这里示例里忽略了错误：

```go
paramsJSON, _ := json.Marshal(req.Params)
```

`_` 表示我知道有返回值，但这里主动忽略。业务代码里只有在确定错误不重要或不可能发生时才这样写。

## 27. 匿名函数和闭包

本项目里常见匿名函数：

```go
go func() {
    logger.L().Info("http listening", zap.String("addr", srv.Addr))
    if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
        errCh <- err
    }
}()
```

最后的 `()` 表示立即执行这个匿名函数。

它还能捕获外部变量，比如 `srv`、`errCh`。这就是闭包。

事务里也常用闭包：

```go
db.Transaction(func(tx *gorm.DB) error {
    ...
    return nil
})
```

库会调用你传入的函数，并根据返回值决定 commit 或 rollback。

## 28. 类型断言

Go interface 里装的是动态类型。要取出具体类型时用类型断言：

```go
if uid, ok := v.(uint64); ok {
    return uid
}
```

含义：

- 尝试把 `v` 当作 `uint64`。
- 成功则 `ok == true`。
- 失败不会 panic。

如果写成：

```go
uid := v.(uint64)
```

失败会 panic。业务代码里更推荐带 `ok` 的安全写法。

## 29. any、interface{} 和空接口

`any` 是 Go 1.18 后给 `interface{}` 起的别名：

```go
type any = interface{}
```

所以：

```go
map[string]any
```

等价于老写法：

```go
map[string]interface{}
```

它表示 value 可以是任意类型。适合 JSON 这种结构不固定的场景，但业务代码里不应滥用，否则类型安全会下降。

本项目里 `Params map[string]any` 是合理的，因为不同模型、不同生成模式的扩展参数不完全一样。

## 30. import cycle 和接口反向依赖

Go 不允许循环 import。比如：

```text
service import repo
repo import service
```

这是编译错误。

所以本项目强调分层：

```text
handler -> service -> repo -> model
```

如果 service 之间需要协作，优先用接口反向注入，而不是互相硬 import。

这和 Java 里用接口降低耦合类似，但 Go 对 import cycle 更严格，因此你会更频繁看到“小接口”。

## 31. 测试文件怎么读

Go 测试文件以 `_test.go` 结尾：

```text
backend/internal/service/generation_service_test.go
backend/pkg/outbound/client_test.go
```

测试函数通常长这样：

```go
func TestSomething(t *testing.T) {
    ...
}
```

运行：

```bash
cd backend
go test ./...
```

只跑某个包：

```bash
cd backend
go test ./internal/service
```

Go 社区常用表驱动测试：

```go
tests := []struct {
    name string
    input string
    want string
}{
    {name: "empty", input: "", want: "default"},
}

for _, tt := range tests {
    t.Run(tt.name, func(t *testing.T) {
        ...
    })
}
```

本项目修 service、middleware、provider、billing、账号池时，优先补对应测试。

## 32. 从 C++ / Java 切到 Go 最容易踩的坑

### 32.1 没有异常，不要漏掉 err

Go 里这类代码非常重要：

```go
if err != nil {
    return nil, err
}
```

不要觉得啰嗦就跳过。漏掉错误判断，后面很可能 nil pointer 或写入错误状态。

### 32.2 `:=` 可能产生变量遮蔽

```go
err := doA()
if err != nil {
    return err
}

if x, err := doB(); err != nil {
    return err
} else {
    _ = x
}
```

第二个 `err` 只在 if 内部有效。复杂函数里要注意不要误以为改到了外层变量。

### 32.3 struct 默认按值复制

```go
u2 := u1
```

如果 `u1` 是 struct，这会复制一份。修改 `u2` 不会修改 `u1`。想共享同一个对象要用指针：

```go
u2 := &u1
```

### 32.4 nil map 不能写

```go
var m map[string]any
m["x"] = 1 // panic
```

要先初始化：

```go
m := map[string]any{}
// 或
m := make(map[string]any)
```

所以本项目会写：

```go
if params == nil {
    params = map[string]any{}
}
```

### 32.5 slice 可以 append 到 nil

```go
var items []string
items = append(items, "a")
```

这个是安全的。nil slice 和空 slice 大多数场景都能正常遍历。

### 32.6 未使用变量 / import 会编译失败

Go 很严格：

```go
import "fmt" // 如果没用，会编译失败

x := 1 // 如果没用，也会编译失败
```

这是 Go 保持代码干净的方式。临时忽略可以用 `_`，但正式代码不要滥用。

### 32.7 `time.Duration` 是纳秒单位

```go
timeout := 5 * time.Minute
retryDelay := 800 * time.Millisecond
```

不要裸写：

```go
timeout := 5
```

这只是整数 5，不是 5 秒。

## 33. 用一条请求链路练习读代码

建议你从“创建图片任务”开始读：

### 33.1 路由

文件：

```text
backend/internal/router/api.go
```

找到：

```go
gen.POST("/image", genH.CreateImage)
```

说明用户端 `POST /api/v1/gen/image` 会进入 `GenerationHandler.CreateImage`。

### 33.2 handler

文件：

```text
backend/internal/handler/generation_handler.go
```

重点看：

```go
func (h *GenerationHandler) CreateImage(c *gin.Context)
```

你要识别：

- 请求结构体是哪一个：`dto.CreateImageReq`
- JSON 怎么绑定：`c.ShouldBindJSON(&req)`
- 用户 ID 怎么来：`middleware.MustUID(c)`
- service 入参怎么组装：`service.CreateRequest{...}`
- 成功/失败怎么响应：`response.OK` / `response.Fail`

### 33.3 DTO

文件：

```text
backend/internal/dto/generation.go
```

重点看：

```go
type CreateImageReq struct { ... }
```

理解 JSON 字段、校验规则和 Go 字段类型。

### 33.4 service

文件：

```text
backend/internal/service/generation_service.go
```

重点看：

```go
func (s *GenerationService) Create(ctx context.Context, req CreateRequest) (*model.GenerationTask, error)
```

理解创建任务、幂等、计费、写库、后台执行。

### 33.5 repo / model

文件：

```text
backend/internal/repo/generation_repo.go
backend/internal/model/generation.go
```

理解 GORM 怎样查表、写表，以及 model 字段怎样映射数据库列。

### 33.6 provider

文件：

```text
backend/internal/provider/provider.go
```

理解 `Provider` 接口，知道真正的 GPT/GROK 适配只要实现 `Generate` 方法，就能被 service 调度。

## 34. 一份最小心智模型

看本项目 Go 代码时，可以用下面这套问题帮助自己定位：

```text
1. 这个文件属于哪个 package？
2. 这个函数是普通函数，还是某个 struct 的方法？
3. 大写开头的东西是不是被其他包调用？
4. 这个函数返回 error 吗？错误在哪里被处理？
5. 参数里有没有 context.Context？它来自请求还是后台任务？
6. struct tag 是给 JSON、Gin binding，还是 GORM 用的？
7. 这里用的是值还是指针？有没有可能是 nil？
8. 是否启动了 goroutine？有没有超时、取消、释放资源？
9. handler 是否只做入参/出参？业务是否在 service？
10. repo 是否只做数据访问？有没有混入业务规则？
```

## 35. 推荐继续阅读

本项目内建议按这个顺序补：

1. `docs/项目阅读指南.md`
2. `docs/02-后端规范.md`
3. `backend/cmd/api/main.go`
4. `backend/internal/router/api.go`
5. `backend/internal/handler/generation_handler.go`
6. `backend/internal/service/generation_service.go`
7. `backend/internal/repo/generation_repo.go`
8. `backend/internal/model/generation.go`
9. `backend/internal/provider/provider.go`

如果你只想先快速建立 Go 语法直觉，优先看：

```text
package/import/main
struct/tag
method/receiver
interface
error
slice/map
context
goroutine/channel
```

这八块掌握后，本项目后端 70% 以上的代码就能顺着读下去了。
