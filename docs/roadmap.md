# Roadmap (`podcaster`)

Architecture & specs: [`architecture.md`](architecture.md) · [`api.md`](api.md) · [`spec.md`](spec.md) · [`../CRITICAL.md`](../CRITICAL.md) · [`../DECISIONS.md`](../DECISIONS.md). There is no `TODO.md`.

## Where we are

`v0.6.2` is live at `https://boris.tvaroska.sk` (GKE `podcaster` + Cloud Run Job `podcaster-worker`, Cloud Build `b5b24b55-5dd8-4670-bc2b-685a2560e077` 9/9 steps including Firestore emulator + Trivy `0 HIGH/CRITICAL`, `DISABLE_DEFAULT_FEED=true` reconciled via GitOps, and live `demo`-user synthesis verified on `ep_3ab618150e6f345d` with Kokoro-82M `v0.6.2`, `PS-12` angle-bracket/chapter preservation, routed channel `<link>`, and GCS V4 signed URLs). Split service accounts (`podcaster-worker-sa`, `cloudbuild-ci-sa`) and `ci/trigger.yaml` are provisioned; all 42 findings across the `2026-12-09` and `2026-12-14` reviews shipped across **Milestone 7 (`v0.6.1`)** and **Milestone 8 (`v0.6.2`)**.

## Milestones at a glance

| # | Milestone | Done when | Target |
| :--- | :--- | :--- | :--- |
| **M1** | `v0.2.0` — ML/AI, Quantization & Systems Pronunciation Lexicon | Curated technical phonetics lexicon, ampersand/brand normalization, plural/possessive boundary-safe matching within Kokoro's 510-phoneme budget, optional `TTS_PHONETICS_FILE` overlay, and table tests in `internal/tts/preprocess_test.go` pass `go test ./...`. | Shipped in `v0.4.0` |
| **M2** | `v0.3.0` — Sample-Accurate Chapter Anchors & MCP `2026-07-28` Upgrade | Inline `[CHAPTER: <Title>]` WAV-sample timestamp resolution in `cmd/worker` and stateless MCP `2026-07-28` (`SEP-2663` Tasks + episode/chapter URI resources) in `internal/mcp` pass `go test ./...` and `go vet ./...`. | Shipped in `v0.4.0` |
| **M3** | `v0.4.0` — CI Parity, Firestore/GCS E2E & Migration Tests | `go test -race ./...`, worker Trivy `os,library`, SQLite `ensureColumn` upgrade tests, Firestore-emulator Port-conformance tests, and container-to-container ingest → worker → RSS E2E pass in `deploy/cloudbuild.yaml`. | Shipped in `v0.4.0` |
| **M4** | `v0.4.2` — Publish, Retry & Credential Correctness | The five `P0` review findings and the nine items coupled to them (`AC-1`–`AC-5`, `AC-7`, `AC-9`, `AC-16`, `SG-1`–`SG-3`, `SG-5`, `SG-13`, `SG-14`) are fixed, each with its named test, and `bash scripts/gate.sh` passes. | Shipped in `v0.5.0` |
| **M5** | `v0.5.0` — Test, Gate & Boundary Hardening | The ten `P1` test, gate and verify-first items (`AC-6`, `AC-8`, `AC-10`, `AC-11`, `AC-17`, `SG-4`, `SG-6`–`SG-9`) are closed, and both verify-first probes have run (worker image, Firestore emulator). | Shipped in `v0.5.0` |
| **M6** | `v0.6.0` — Storage, Config, API/MCP Parity & Hygiene Hardening | All 15 remaining review items (`AC-12`–`AC-15`, `AC-18`–`AC-20`, `SG-10`–`SG-12`, `SG-15`–`SG-19`) are implemented, `bash scripts/gate.sh` passes, and `v0.6.0` is released and verified live. | Shipped in `v0.6.0` |
| **M7** | `v0.6.1` — Firestore Parity, Worker/Cover Integrity & Surface Hardening | All 21 findings of the `2026-12-09` review (7 `P1`: `PC-1`..`PC-4`, `PS-1`..`PS-3`; 14 `P2`/`P3`) and the 8 `P0`/`P1` findings of the `2026-12-14` review (`PS-12`, `PC-12`, `PC-14`, `PC-15`, `PC-19`, `PS-11`, `PS-17`, `PS-18`) fixed with `gate test podcaster` green. | Shipped in `v0.6.1` |
| **M8** | `v0.6.2` — Deploy Contract, Gate Coverage & Test Hygiene | All 13 `P2`–`P4` findings of the `2026-12-14` review (`PC-13`, `PC-16`, `PC-20`, `PC-21`, `PS-13`, `PS-14`, `PS-15`, `PC-17`, `PC-22`, `PS-16`, `PS-19`, `PS-20`, `PC-18`) fixed with `gate test podcaster` green. | Shipped in `v0.6.2` |

## Unscheduled backlog

_No open items._

## Shipped

- **`v0.1.0`** — Multi-show pure-Go Kokoro-82M TTS platform, 3-tier API keys, SQLite/Firestore parity, Cloud Run Jobs reconciliation, RSS chapters, MCP server, and hygiene/gofmt CI gate — [archive](archive/roadmap-history.md#v010-multi-show-kokoro-tts-platform-and-mcp-server)
- **Completed (2026-11-29):** Milestone 1 — `v0.2.0`: ML/AI, Quantization & Systems Pronunciation Lexicon (`internal/tts/preprocess.go`); Milestone 2 — `v0.3.0`: Sample-Accurate Chapter Anchors & MCP `2026-07-28` Upgrade; Milestone 3 — `v0.4.0`: CI Parity, Firestore/GCS E2E & Migration Tests — [archive](archive/roadmap-history.md#completed-2026-11-29)
- **Completed (2026-12-07):** Milestone 4 — `v0.4.2`: Publish, Retry & Credential Correctness; Milestone 5 — `v0.5.0`: Test, Gate & Boundary Hardening — [archive](archive/roadmap-history.md#completed-2026-12-07)
- **Milestone 6 (`v0.6.0`) — Storage, Config, API/MCP Parity & Hygiene Hardening:** Milestone 6 (`v0.6.0`) — Storage, Config, API/MCP Parity & Hygiene Hardening — [archive](archive/roadmap-history.md#milestone-6-v060---storage-config-apimcp-parity-hygiene-hardening)
- **Milestone 7 (`v0.6.1`) — Firestore Parity, Worker/Cover Integrity & Surface Hardening:** Closed all 21 findings from the `2026-12-09` review, all 8 `P0`/`P1` findings from the `2026-12-14` review, and Go `1.26.12` / `x/net v0.64.0` CVE bumps — [archive](archive/roadmap-history.md#milestone-7-v061---firestore-parity-workercover-integrity-surface-hardening)
- **Milestone 8 (`v0.6.2`) — Deploy Contract, Gate Coverage & Test Hygiene:** Closed all 13 `P2`–`P4` findings from the `2026-12-14` review (`DISABLE_DEFAULT_FEED`, local deferred retry, job/worker contract pinning, GCS/emulator gate coverage, split `internal/api` tests) — [archive](archive/roadmap-history.md#milestone-8-v062---deploy-contract-gate-coverage-test-hygiene)
