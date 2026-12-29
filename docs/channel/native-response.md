# 同协议响应透传

在渠道编辑的高级设置中开启「透传响应」。独立字段 `setting.pass_through_response_enabled` 默认为 `false`，沿用已有的渠道设置 JSON。保存并刷新渠道缓存后对新请求生效。关闭即可恢复普通响应处理，已建立的流保持原模式。

| 入站 | 可用上游 |
| --- | --- |
| Claude Messages | Anthropic |
| OpenAI Responses | OpenAI、Codex |
| Chat Completions | OpenAI |
| Gemini generateContent、streamGenerateContent | Gemini |

以上协议也支持匹配的高级自定义原生路由（`converter=none`）。`thinking_to_content`、`force_format`、跨协议适配、Responses compact 等会使用原处理路径。查看管理端消费记录的 `admin_info.native_response` 确认本次是否真正透传。回退时服务日志也会输出渠道编号和协议。

## 请求

要同时保留请求体原文，请另开 `pass_through_body_enabled`。仅开请求体透传不会改变 SSE 处理。两者都开时，非流式 `POST /v1/messages/count_tokens` 可用，沿用鉴权和渠道限流，不收生成费用。请确保上游支持该路径和原始模型名。关闭响应开关后，该路径会被拒绝，避免误发给生成端点。

原生 Claude 请求只从客户端复制媒体类型、User-Agent、Anthropic 版本和 beta、X-App、指定的 Stainless SDK 字段、客户端请求 ID 和 Claude Code 会话、代理及请求分类字段。缺失的客户端身份信息不补造。渠道负责上游认证。原生模式禁用通配、正则和 `{client_header:...}` 取值，保留管理员显式静态设置。不要使用不可信的上游。客户端仍需通过目标服务的准入检查。

## 响应和超时

逐字节针对成功响应解压后的 HTTP 实体。支持 identity 和 gzip。HTTP 分块、压缩表示、头部大小写、TCP 包边界和每次读取的长度可能改变。保留 Content-Type、缓存、请求 ID、限流等选定头，排除逐跳头、Cookie、旧编码与长度。非流式 JSON 也按原实体写出。可在相邻两端对解压后的原始字节做 SHA-256 校验，不要先用 SSE 客户端解析或规范化换行。

流每次读到字节即写出并刷新。不会注入心跳、补结束符或修改事件字段。`STREAMING_TIMEOUT` 默认 300 秒，流请求等待上游响应头和随后两次读到数据之间分别受此限制。`RELAY_TIMEOUT` 非零时仍限制 HTTP 请求总时长。单次客户端写入设置 30 秒期限。中间代理若有更短的空闲期限，静默流可能被提前断开。请调整代理超时或由源站提供心跳。

首字节前仍可按原策略换渠道或换密钥。开始写出后停止重试，不追加网关错误。客户端主动断开在内部记为 499，已发送的 HTTP 状态无法更改。流中失败记入 `stream_status`，已观察到的用量用于结算。

## 上游 HTTP 错误

同协议响应透传也适用于最终一次尝试收到的 HTTP 4xx 和 5xx。网关读取完整错误体后，用副本识别错误。`status_code_mapping` 仍影响内部重试、错误日志和熔断判断。重试耗尽时，即使内部把 502 归为服务不可用，客户端仍收到上游 502 和原始实体，不执行面向用户的错误改写，也不追加网关请求 ID。退款和违规计费仍按内部错误处理。请只对可信渠道开启，错误正文中的上游信息会直接发给客户端。

仅保留 `Content-Type`、`Retry-After`、`Request-Id`、`X-Request-Id`、`X-Goog-Request-Id`、`OpenAI-Processing-Ms` 和 `OpenAI-Version`。排除 `Connection` 指定的头、逐跳头、Cookie 及凭证。错误实体最多 1 MiB，支持 identity 和 gzip。超限、读取不完整或编码不支持时，返回网关格式错误，不返回截断正文。

如果上游已返回可透传的错误，重试时没有其他可用渠道（例如唯一渠道已被排除），客户端仍收到最后一次上游错误。首次选路就没有可用渠道时，返回网关错误。

一旦选到新渠道，前一次错误即失效。新渠道关闭透传、需要转换协议，或网关本地鉴权、额度检查、请求体读取、文件检查、连接上游等环节失败时，沿用网关原有格式和改写规则。

## 用量观察

用量观察队列最多 32 个 16 KiB 块，单事件解析上限 1 MiB，非流式 JSON 观察上限 8 MiB。这些限制只约束计费副本。队列饱和时丢弃旧副本，跳过不完整事件并重新同步。解析失败或超限仅记录汇总警告。优先使用上游计数，缺失时按协议用可用文本估算。无法从缺失数据中恢复准确用量，估算可能偏低。签名、工具标识、字段顺序和 token 数值均以上游实际提供的字节为准。
