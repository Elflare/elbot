# Changelog

## Unreleased

### Added


### Changed

- `/usage` 会跳过缺失或无效用量。
- app.toml不再兼容旧elnis配置
- Chat 与 Responses 统一对话、流式输出和工具批次处理。Responses 的工具前回复先发送即时附加项，再提交正文；总结轮不执行意外返回的工具调用。

### Fixed

- 修复 QQ OneBot 单页通知的 JSON 数组正文被桥接器当作消息段而拒绝发送的问题。


## 历史 change log 看 release
