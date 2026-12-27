# Real export ZIP multipart recovery

This opt-in gate opens the actual project data editor in Chromium and uses the checkout's ordinary hashing, IndexedDB and OSS upload code. An isolated PostgreSQL schema supplies a scoped editor and a target version. The TEST037 loopback store speaks the OSS multipart protocol and keeps the archive bytes in memory.

Use a disposable frontend checkout with its documented Node version, `npm ci` and `npx playwright install chromium`. Follow the [isolated environment guide](testing-isolated-environment.md) to set up the backend. Supply the absolute paths to the frontend checkout and to a private game-produced ZIP, plus the SHA-256 recorded when the game produced it. The gate requires at least four production-size parts and fits the fixture's 64 MiB allowance.

```sh
MCMODS_RUN_DB_INTEGRATION=1 MCMODS_RUN_REAL_GAME_MULTIPART=1 \
MCMODS_AUDIT_FRONTEND_REPO=/absolute/path/to/isolated/frontend \
MCMODS_AUDIT_GAME_PACKAGE=/absolute/path/to/private/export.zip \
MCMODS_AUDIT_GAME_SHA256="$recorded_sha256" \
go test ./internal/httpapi -run '^TestRealGameMultipartResumeIntegration$' -count=1 -timeout=8m -v
```

The browser leaves after IndexedDB records parts 1 and 3, reopens the editor, transfers the remaining parts under the original upload ID and repeats the completion request. The `MULTIPART_BINDING` line records part numbers, both HTTP statuses, the hashes of both object bodies and the database binding, plus user and daily quotas. The standalone fixture accepts the original import request and stops before worker execution.

An owner of a running `TestAuditLiveGameJourneyFixture` can run the browser against its existing Next process to continue the *same* upload through its worker. Set `MCMODS_AUDIT_JOURNEY_RUNTIME` to that private fixture's runtime JSON, and set `MCMODS_AUDIT_FRONTEND_REPO` to its installed checkout. Use `node tools/testing/export_multipart/browser.mjs --live-fixture` with stdout redirected inside the fixture's owner-only directory. The fixture inspects the active binding and writes `multipart-binding-proof.json` before releasing the original job request. Keep the ZIP, runtime, credentials and identifying checkpoints private. The binding proof contains only counts, sizes, hashes and verification results.

For a complete Minecraft 1.20.1 vanilla namespace export, keep the same live fixture, frontend and environment. After the browser receives HTTP 202, run `node tools/testing/export_multipart/published.mjs` from the backend checkout. It opens the job returned by the editor, signs in as the independent reviewer and checks the anonymous resource, torch recipe, rendered image and sign mesh against the original package. The script expects actual vanilla entries and the existing multipart result in the owner-only journey directory. The two small loader fixtures use the general game browser test instead.

## 私有交接与像素复核

浏览器仅在运行目录写入 `multipart-browser-result.json`，禁止把该文件、路径、会话或签名 URL 上传到公开日志。后续脚本核对样本摘要与任务身份，一次提取所需纹理并限制解包总量。逐槽比较时检查完整画布，允许一像素采样边缘，框外额外变化会使验收失败。
