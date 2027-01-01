# Changelog

## Unreleased

### Added

- 新增 `api_mode = "gemini"`，支持Gemini `GenerateContent` API。

### Changed

- 所有工具超时单位统一为秒。
- 优化 `edit_file` ，对llm更友好。
- Elnis 的 token 去掉了分类，同时支持多个了
- 更新文件引用输入
- `/usage` 会跳过缺失或无效用量。
- app.toml不再兼容旧elnis配置

### Fixed

- 修复切回压缩前的 Session 后 `/status` 仍显示后继的问题。
- 修复 Fork 自己的会话后已发现的工具丢失、需要重新发现的问题。
- 修复 QQ官方和OneBot 媒体过期bug
- 修复 `shell` 退出bug
- 修复 QQ OneBot 单页通知的 JSON 数组正文被桥接器当作消息段而拒绝发送的问题。

## 历史 change log 看 release
