# Changelog

## 1.1.0 — 2026-07-16

- Added duplicate checks for static photos referenced by public `t.me/<channel>/<message>` links in authorized chats.
- Added bounded, proxy-aware Telegram Post Widget and CDN retrieval with strict URL validation and no redirects.
- Clarified target-channel administrator rights, storage requirements, and private security reporting.

## 1.0.0 — 2026-07-15

- Initial public release.
- Telegram channel image collection through Bot API updates.
- Full offline backfill from Telegram Desktop JSON exports.
- Optional MTProto backfill and reconciliation.
- Durable Redis-backed request queue and catalog generation switching.
- Exact, pHash/dHash, and structural RGB-SSIM duplicate detection.
- Channel Direct Messages and one allowlisted private owner chat.
- Proxy-aware healthchecks and resource-constrained Docker Compose deployment.
