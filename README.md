# postme

终端版 Postman —— 命令行 HTTP 测试工具。单二进制，可一次性执行，也可进入交互式 REPL。

```
post https://api.example.com/users \
  -h '{"Authorization":"Bearer abc","X-Trace-Id":"t1"}' \
  -d '{"name":"alice"}' \
  -t 10s
```

## 特性

- **简洁直观的参数格式**：headers 用一个 JSON 对象表达 (`-h '{"K":"V"}'`)，body 用 `-d`，超时用 `-t`，全部 shell-friendly
- **两种使用模式**：一次性 `postme <cmd>` 或交互式 REPL (`postme`)
- **环境变量**：`{{name}}` 占位符在 URL / headers / body 中均可使用
- **粘性请求模板**：上次请求的 headers / body / timeout 在下次自动继承，便于反复调
- **请求收藏**：保存常用请求按名调用
- **历史记录**：自动记录最近 1000 次请求，可重发
- **并发压测**：`repeat <N> -c <并发>`，自动统计 min / mean / P50 / P95 / P99 / max
- **可读错误**：DNS 失败、连接拒绝、超时、TLS 错误等都翻译成人话
- **JSON 自动格式化**：响应可选 pretty / raw / compact
- **响应限流**：单次响应上限 10 MiB，防止误下大文件 OOM
- **SIGINT 取消**：Ctrl-C 立即终止进行中的请求和 `repeat`

## 安装

需要 Go 1.25+。

```sh
go install github.com/postme@latest
```

或源码编译：

```sh
git clone <repo>
cd postme
go build
```

## 快速开始

```sh
# 一次性
postme get https://httpbin.org/get
postme post https://httpbin.org/post -h '{"Content-Type":"application/json"}' -d '{"a":1}'
postme get https://httpbin.org/delay/5 -t 2s

# 交互式
postme
📮 postme> get https://httpbin.org/get
📮 postme> set token=abc123
📮 postme> get https://api.example.com/me -h '{"Authorization":"Bearer {{token}}"}'
📮 postme> save profile
📮 postme> exit
```

## 命令参考

### HTTP 请求

```
get|post|put|patch|delete|head|options <url> [flags]
```

| flag | 说明 | 示例 |
|---|---|---|
| `-h, --headers` | 请求头 JSON 对象（值必须是字符串） | `-h '{"Authorization":"Bearer x"}'` |
| `-d, --data` | 请求体；自动识别 `json` / `form` / `raw` 并设置 Content-Type | `-d '{"a":1}'` |
| `-t, --timeout` | 请求超时 (Go duration)；不指定走默认 30s | `-t 5s` / `-t 2m` / `-t 500ms` |

**粘性继承**：上次请求的 `headers` / `body` / `timeout` 会自动应用到下次。要清空：
- 显式传 `-h '{}'` 清空 headers
- 显式传 `-d ''` 清空 body
- 用 `clearheaders` / `clearbody` 命令

### 环境变量

```
set <key>=<value>          # 设置一个变量
unset <key>                # 删除
env [list]                 # 查看所有
env load <file>            # 从 JSON 文件批量导入
env save <file>            # 导出到 JSON
```

变量在 URL / headers / body 中通过 `{{name}}` 引用。未命中的占位符原样保留。

```sh
postme set base=https://api.example.com
postme set token=abc
postme get '{{base}}/users' -h '{"Authorization":"Bearer {{token}}"}'
```

### 请求收藏

```
save <name>                # 把当前模板保存
load <name>                # 加载到当前模板
list                       # 列出全部
remove <name>              # 删除
```

收藏会连同 headers / body / timeout 一起序列化到磁盘。

### 增量编辑请求模板 (REPL 友好)

在交互式 REPL 里逐项编辑当前请求模板，避免反复输入整段 JSON：

```
header <key> <value>       # 设置一个请求头
headers                    # 显示当前所有请求头
clearheaders               # 清空请求头

body <json|form|raw> <data>  # 设置请求体
showbody                   # 显示当前请求体
clearbody                  # 清空请求体
```

下次 `get` / `post` 等不带 `-h` / `-d` 时会沿用这些值。

### 历史与重发

```
history                    # 显示全部记录（按时间倒序）
history <n>                # 只看最近 n 条
history clear              # 清空
last                       # 重发上一次请求
repeat <n> [-c <并发>]      # 并发重复发送当前请求 n 次，输出统计
```

`repeat` 输出示例：

```
⏳ 并发 5 重复发送 GET 请求 20 次 ...
  [1/20] 200  18.42ms
  [2/20] 200  20.11ms
  ...
📊 结果: 20/20 成功  min=15.83ms  mean=20.47ms  p50=19.20ms  p95=28.31ms  p99=31.50ms  max=33.12ms
```

### 显示与系统

```
format pretty|raw|compact  # JSON 响应格式（持久化）
cls / clear                # 清屏
help [命令]                # 显示帮助；命令名可选
exit / quit                # 退出
```

## 配置目录

状态默认存在 `$HOME/.postme/`，可通过 `POSTME_HOME` 环境变量覆盖。

| 文件 | 内容 |
|---|---|
| `env.json` | 环境变量 |
| `history.json` | 历史记录（最多 1000 条） |
| `collections.json` | 收藏请求 |
| `config.json` | 响应格式偏好 |

测试或多账号场景：

```sh
POSTME_HOME=/tmp/postme-test postme get https://example.com
```

## 错误信息

错误经过翻译，定位问题更快：

| 场景 | 显示 |
|---|---|
| 超时 | `❌ 请求超时 (500ms)，可用 -t 延长超时: ...` |
| 端口未监听 | `❌ 连接被拒绝: localhost:1 端口未监听或服务未启动` |
| DNS 失败 | `❌ DNS 解析失败: 无法找到主机 "nope.invalid"` |
| TLS / 证书错误 | `❌ TLS/证书错误 (host): ...` |
| 网络不可达 | `❌ 网络不可达: host` |
| Ctrl-C | `❌ 请求被取消 (Ctrl-C): ...` |
| 连接被重置 | `❌ 连接被对方关闭: host` |

底层错误用 `%w` 保留，需要时可看到原始消息。

## 行为细节

- URL 缺协议时自动补 `https://`
- 用户显式设置的 `Content-Type` 不会被覆盖；只在用户没设时按 `-d` 内容自动推断
- `repeat` 期间的请求不计入历史
- `-h` 严格 JSON 校验：`{"K":1}` / `{"K":null}` / 数组 / 非对象都会报错
- 单次响应读取上限 10 MiB（`io.LimitReader`），防止误下大文件
- 全局共享 `http.Client`，连接池复用（`MaxIdleConnsPerHost=10`，尝试 HTTP/2）

## 示例

带鉴权调一个 API：

```sh
postme set token=eyJhbGc...
postme post https://api.example.com/orders \
  -h '{"Authorization":"Bearer {{token}}","Content-Type":"application/json"}' \
  -d '{"item":"book","qty":2}' \
  -t 10s
postme save create-order
postme load create-order
postme last
```

简单压测：

```sh
postme get https://api.example.com/health
postme repeat 1000 -c 50
```

从 JSON 文件批量加载环境：

```json
// dev.json
{
  "base": "https://dev.example.com",
  "token": "dev-token-xxx"
}
```

```sh
postme env load dev.json
postme get '{{base}}/me' -h '{"Authorization":"Bearer {{token}}"}'
```

## License

MIT (见 LICENSE)
