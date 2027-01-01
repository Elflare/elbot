<!-- This file is auto-translated from CHANGELOG.md. Do not edit manually. -->

# Changelog

## Unreleased

### Added

- Added `api_mode = "gemini"`, supporting the Gemini `GenerateContent` API.

### Changed

- All tool timeout units are unified to seconds.
- Optimized `edit_file` to be more LLM-friendly.
- Removed categories for Elnis tokens and added support for multiple tokens.
- Updated file reference input.
- `/usage` will now skip missing or invalid usage data.
- `app.toml` is no longer compatible with old Elnis configurations.

### Fixed

- Fixed an issue where `/status` still displayed the successor after switching back to a Session prior to context compaction.
- Fixed an issue where discovered tools were lost and required rediscovery after forking the current session.
- Fixed media expiration bugs in Official QQ and OneBot.
- Fixed a bug when exiting `shell`.
- Fixed an issue where the JSON array body of QQ OneBot single-page notifications was treated as message segments by the bridge and rejected for sending.

## See releases for historical change logs
