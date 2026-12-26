<!-- This file is auto-translated from CHANGELOG.md. Do not edit manually. -->

# Changelog

## Unreleased

### Added

- Added `api_mode = "gemini"`, supporting the Gemini `GenerateContent` API.

### Changed

- Optimized `edit_file` to be more LLM-friendly.
- Removed categories from Elnis tokens and added support for multiple tokens.
- Updated file reference input.
- `/usage` will now skip missing or invalid usage data.
- `app.toml` is no longer compatible with old Elnis configurations.

### Fixed

- Fixed media expiration bug for Official QQ and OneBot
- Fixed `shell` exit bug
- Fixed an issue where the JSON array body of QQ OneBot single-page notifications was treated as a message segment by the bridge and refused to be sent.

## See releases for historical change logs
