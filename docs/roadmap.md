# Roadmap (`podcaster`)

Architecture & specs: [`architecture.md`](architecture.md) · [`api.md`](api.md) · [`spec.md`](spec.md) · [`../CRITICAL.md`](../CRITICAL.md) · [`../DECISIONS.md`](../DECISIONS.md). There is no `TODO.md`.

## Where we are

`v0.6.0` is live at `https://boris.tvaroska.sk` (GKE `podcaster` + Cloud Run Job `podcaster-worker`, Cloud Build `21e2a685-3fa3-4367-9ea8-389156a155dc`), serving multi-show Kokoro-82M audio podcasts with curated ML/AI & silicon TTS phonetics + `TTS_PHONETICS_FILE` overlay, sample-accurate `[CHAPTER: <Title>]` WAV-frame timestamps, stateless MCP `2026-07-28` (`v0.6.0`, `server/discover`, `SEP-2663` async synthesis Tasks with pre-`LIMIT` filtering & cursors, `podcast://` Resources), M4/M5 publish/retry/credential correctness, and M6 storage immutability (`DoesNotExist`/`os.Link`), strict cloud-backend config guards, split `internal/api` + unified 8 MiB (`413`)/sanitized REST+MCP error parity, stable RSS `<pubDate>`, `READY`-gated `chapters.json`, digest-pinned + SHA-256-verified worker builds, and full CI parity (`go test -race ./...`, zero-CGO builds, Firestore emulator `Store` Port conformance, `JOB_BACKEND=noop` Kokoro/MCP container E2E, Trivy `0 HIGH/CRITICAL`, and SQLite migration tests).

## Milestones at a glance

| # | Milestone | Done when | Target |
| :--- | :--- | :--- | :--- |
| **M1** | `v0.2.0` — ML/AI, Quantization & Systems Pronunciation Lexicon | Curated technical phonetics lexicon, ampersand/brand normalization, plural/possessive boundary-safe matching within Kokoro's 510-phoneme budget, optional `TTS_PHONETICS_FILE` overlay, and table tests in `internal/tts/preprocess_test.go` pass `go test ./...`. | Shipped in `v0.4.0` |
| **M2** | `v0.3.0` — Sample-Accurate Chapter Anchors & MCP `2026-07-28` Upgrade | Inline `[CHAPTER: <Title>]` WAV-sample timestamp resolution in `cmd/worker` and stateless MCP `2026-07-28` (`SEP-2663` Tasks + episode/chapter URI resources) in `internal/mcp` pass `go test ./...` and `go vet ./...`. | Shipped in `v0.4.0` |
| **M3** | `v0.4.0` — CI Parity, Firestore/GCS E2E & Migration Tests | `go test -race ./...`, worker Trivy `os,library`, SQLite `ensureColumn` upgrade tests, Firestore-emulator Port-conformance tests, and container-to-container ingest → worker → RSS E2E pass in `deploy/cloudbuild.yaml`. | Shipped in `v0.4.0` |
| **M4** | `v0.4.2` — Publish, Retry & Credential Correctness | The five `P0` review findings and the nine items coupled to them (`AC-1`–`AC-5`, `AC-7`, `AC-9`, `AC-16`, `SG-1`–`SG-3`, `SG-5`, `SG-13`, `SG-14`) are fixed, each with its named test, and `bash scripts/gate.sh` passes. | Shipped in `v0.5.0` |
| **M5** | `v0.5.0` — Test, Gate & Boundary Hardening | The ten `P1` test, gate and verify-first items (`AC-6`, `AC-8`, `AC-10`, `AC-11`, `AC-17`, `SG-4`, `SG-6`–`SG-9`) are closed, and both verify-first probes have run (worker image, Firestore emulator). | Shipped in `v0.5.0` |
| **M6** | `v0.6.0` — Storage, Config, API/MCP Parity & Hygiene Hardening | All 15 remaining review items (`AC-12`–`AC-15`, `AC-18`–`AC-20`, `SG-10`–`SG-12`, `SG-15`–`SG-19`) are implemented, `bash scripts/gate.sh` passes, and `v0.6.0` is released and verified live. | Shipped in `v0.6.0` |

## Unscheduled backlog

None.

## Shipped

- **`v0.1.0`** — Multi-show pure-Go Kokoro-82M TTS platform, 3-tier API keys, SQLite/Firestore parity, Cloud Run Jobs reconciliation, RSS chapters, MCP server, and hygiene/gofmt CI gate — [archive](archive/roadmap-history.md#v010-multi-show-kokoro-tts-platform-and-mcp-server)
- **Completed (2026-11-29):** Milestone 1 — `v0.2.0`: ML/AI, Quantization & Systems Pronunciation Lexicon (`internal/tts/preprocess.go`); Milestone 2 — `v0.3.0`: Sample-Accurate Chapter Anchors & MCP `2026-07-28` Upgrade; Milestone 3 — `v0.4.0`: CI Parity, Firestore/GCS E2E & Migration Tests — [archive](archive/roadmap-history.md#completed-2026-11-29)
- **Completed (2026-12-07):** Milestone 4 — `v0.4.2`: Publish, Retry & Credential Correctness; Milestone 5 — `v0.5.0`: Test, Gate & Boundary Hardening — [archive](archive/roadmap-history.md#completed-2026-12-07)
- **Milestone 6 (`v0.6.0`) — Storage, Config, API/MCP Parity & Hygiene Hardening:** Milestone 6 (`v0.6.0`) — Storage, Config, API/MCP Parity & Hygiene Hardening — [archive](archive/roadmap-history.md#milestone-6-v060---storage-config-apimcp-parity-hygiene-hardening)

