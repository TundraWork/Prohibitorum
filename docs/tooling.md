# Tooling & dependency architecture

`mise` is the single front door for **dev**, **CI**, and **prod-build**. `mise install` provisions every pinned, checksummed tool; `mise run <task>` is the one interface humans, CI, and the release build all call. This document is the source of truth for *how the project is built and its dependencies are managed* — distinct from `config.md` (runtime env vars) and `architecture.md` (what the software does).

> Run tasks with `mise run <task>` (not the `mise <task>` shorthand) — the shorthand can be shadowed by future mise subcommands.

## Tool inventory — pinned in `mise.toml`, locked in `mise.lock`

| Tool | Pin | Backend | Notes |
|------|-----|---------|-------|
| Go | `go = "1.26.12"` | core | Pinned patch within the 1.26 line; raise it when govulncheck reports standard-library advisories. `GOTOOLCHAIN=local` forbids auto-download |
| Node | `node = "24"` | core | Frontend runtime |
| pnpm | `pnpm = "12.4.2"` | registry | Frontend package manager, installed directly by mise |
| sqlc | `sqlc = "1.30.0"` | registry | `sqlc generate` → `pkg/db` (config `sqlc.yaml`) |
| goose | `aqua:pressly/goose = "3.27.0"` | aqua | DB migrations (`db/migrations`) |
| GoReleaser | `aqua:goreleaser/goreleaser = "2.16.0"` | aqua | Release builds + ko multi-arch OCI images + SBOMs + checksums |
| cosign | `aqua:sigstore/cosign = "3.1.1"` | aqua | Keyless signing; emits `checksums.txt.sigstore.json` via `--bundle` |
| syft | `aqua:anchore/syft = "1.27.1"` | aqua | SBOM generation; the GoReleaser archive-SBOM pipe shells out to it |
| actionlint | `aqua:rhysd/actionlint = "1.7.12"` | aqua | GitHub Actions workflow schema + shellcheck linting |
| zizmor | `aqua:zizmorcore/zizmor = "1.26.1"` | aqua | GitHub Actions supply-chain security audit |

`mise.lock` (enabled via `[settings] lockfile = true`) pins exact versions + checksums + provenance for every tool, cross-language. It pre-resolves download URLs so `mise install` is hermetic and never calls the GitHub API. Commit it. See <https://mise.jdx.dev/dev-tools/mise-lock.html>.

## Go

- **mise is the single Go source of truth.** No goenv `.go-version` (gitignored).
- `GOTOOLCHAIN=local` (set in mise `[env]`) — Go never auto-downloads a compiler behind mise's back (<https://go.dev/doc/toolchain>). `go.mod`'s `go 1.26.0` remains the language floor; `mise.toml` pins the exact patch (1.26.12) so release builds carry the standard-library security fixes.
- Reproducible build flags everywhere: `CGO_ENABLED=0 go build -tags nodynamic -trimpath -ldflags="-s -w"`.

## Frontend

The React/TypeScript dashboard is a Vite application in the `dashboard` pnpm workspace, using HeroUI, Tailwind v4, Lingui, Jotai and Biome. `tools/api-types` isolates the OpenAPI generator's TypeScript 5 dependency from the application's TypeScript 7 compiler.

- `package.json` declares `"packageManager": "pnpm@12.4.2"`; `dashboard/pnpm-lock.yaml` is the active frontend lockfile.
- Dev, CI and production tasks run `pnpm install --frozen-lockfile`. Every triggered build installs, so lockfile changes are applied even when `node_modules` exists.
- English and Chinese PO catalogs live in `src/locales`; Lingui checks reject missing translations and compilation errors. Biome and Vitest run against the whole application.
- TanStack Devtools is development-only: `vite.config.ts` registers `devtools()` first (it must stay first), and `src/devtools/Devtools.tsx` mounts the shell once from `main.tsx`. The plugin injects source locations and removes every Devtools import and element from production builds. Console piping is disabled there: its `__tsd/console-pipe/sse` stream holds one HTTP/1.1 connection per loaded page (the injected client never closes it and the server sends no heartbeat), so a string of full reloads exhausts the browser's six-connections-per-origin budget and the next load hangs at its module requests.
- The open Devtools panel docks over the page, so `src/devtools/dock` watches it and narrows the page to the space that is left: it writes `--app-viewport-height`, `--app-sticky-offset` and the two `--app-gutter-*` properties on `<html>`, which `src/styles/index.css` defines and the full-height layouts consume. A detached (picture-in-picture) panel covers nothing, so the page keeps its full size. Like the rest of the Devtools code, it is installed only under `import.meta.env.DEV` and leaves no bytes in a production bundle.
- Routes (`dashboard/src/routes`): `/login` (passkeys, password + TOTP at `/login/totp`, recovery/reset at `/login/recovery`) and the signed-in home at `/`. The public flows beside it are `/consent` and `/saml-consent` (the OIDC and SAML consent pages), `/require-identity/$ticket` (an application requires an identity at a provider the account has not linked), `/enroll/$token` (enrollment links), `/welcome` (confirming an account a first federated sign-in prepared), `/setup-signin` (adding a local sign-in right after one), `/federation/flow/$flow` and `/verify/vrchat/$proof` (VRChat profile verification), `/pair` (signing this device in from one that is signed in already), `/choose-account` (picking which of the browser's signed-in accounts an application gets, or which one a console link opens as), `/sign-out` (confirming a sign-out an application asked for, one account at a time), `/error` (where the server sends a flow it cannot continue) and `/maintenance`. The signed-in console holds the account pages `/profile`, `/security`, `/apps` and `/devices`, plus the shared step-up prompt every sudo-guarded action uses. Its management area under `/admin` holds the application pages (`/admin/oidc-applications`, `/admin/forward-auth-apps`, `/admin/saml-applications`), open to admins and to accounts that manage at least one application; users, groups, invitations, identity providers, logs and settings are admin-only.

### API types and development forms

Run `mise run dev:api-types` after changing API schemas and commit `dashboard/src/api/generated/schema.d.ts`. `mise run ci:api-types` regenerates in a temporary directory and rejects drift; generation requires neither a database nor a frontend bundle. Raw config, login and logout paths supplement endpoints outside Huma's schema.

## Dev

- One-stop: `mise install` provisions every pinned tool (Go, Node, pnpm, sqlc, goose, GoReleaser, cosign).
- Dev DB: **`mise run db start`** — a Postgres container from `compose.yaml`, via `scripts/db.sh`, which auto-detects `podman compose` or `docker compose` (override with `PROHIBITORUM_COMPOSE`). The dev tasks (`dev:server`, `dev:seed`, `dev:enroll-admin`, the harnesses) call `scripts/db.sh ensure` to start it automatically when down.
- Env: `mise.toml` `[env]` sets the dev `PROHIBITORUM_*` vars — public origin `http://localhost:8080`, the `prohibitorum_dev` DSN, WebAuthn origins for `:8080` and the Vite server on `:5173`, and a data key generated once into `.dev/encryption-key`. Every `mise run` task and a `mise activate`d shell get them; a value already in the environment wins, and `mise.local.toml` holds lasting overrides. `ci:smoke` and the `dev:federation` / `dev:forward-auth` harnesses set their own origins.

## Prod — OCI image via GoReleaser + ko

The server is a single Go binary with the SPA embedded via `go:embed` (`pkg/webui/dist`), so the runtime image is **just the binary**. **GoReleaser + [ko](https://goreleaser.com/customization/ko/)** produces multi-arch images, SBOMs, checksums, and signed artifacts from one config.

`.goreleaser.yaml` shape:
- `before.hooks`: build the SPA (`mise run --force build:web` → `pkg/webui/dist`) so ko's Go build embeds a fresh bundle.
- `builds`: `env: [CGO_ENABLED=0]`, `flags: [-trimpath, -tags=nodynamic]`, `ldflags: [-s -w]`, `mod_timestamp: {{.CommitTimestamp}}`, `goos: [linux]`, `goarch: [amd64, arm64]`.
- `kos`: `repositories: [ghcr.io/tundrawork/prohibitorum]`, `bare: true`, `platforms: [linux/amd64, linux/arm64]`, `sbom: spdx`, `base_image: cgr.dev/chainguard/static:latest` (distroless, nonroot, CVE-minimal).
- Image signing + checksums via cosign (keyless, CI OIDC). goreleaser 2.16.0 + cosign 3.1.1 pinned in mise.

Triggered on tag by `.github/workflows/release.yml` (`mise run prod:release` after GHCR login; `id-token: write` for cosign). Dry-run locally: `mise run ci:release-snapshot`.

### Release workflow hardening

The release workflow is hardened against supply-chain attacks in several layers:

- **SHA-pinned actions** — every `uses:` is pinned to a full commit SHA with the version in a trailing comment. Mutable tags (`@v4`, `@main`) cannot be hijacked; a renovate/dependabot rule should keep the SHAs fresh.
- **Least privilege** — the top-level `permissions: {}` closes all defaults. The `release` job grants only `contents: write` (upload release assets), `packages: write` (push to GHCR), `id-token: write` (cosign OIDC), and `attestations: write` (SLSA provenance). No other job holds write permissions.
- **Concurrency guard** — `concurrency: group: release-${{ github.ref }}` with `cancel-in-progress: false` ensures exactly one release runs per tag and is never cancelled mid-publish.
- **`step-security/harden-runner` (egress `audit`)** — inserted as the first step of every job. Currently in audit mode (logs egress, never blocks). Once an audit run exposes the real endpoints, flip to `block` with an explicit allowlist.
- **SLSA build provenance** — `actions/attest@v4` attests both the binary archives (via `dist/checksums.txt`) and the OCI image (via `subject-name`/`subject-digest`, reading the multi-arch manifest digest from `dist/artifacts.json`). It does **not** use `dist/digests.txt` for the image: GoReleaser writes that file as CSV, which `actions/attest`'s space-delimited `subject-checksums` parser cannot read. The attestations are anchored to the public-good Sigstore + Rekor log, so any consumer can verify them without trusting private keys.
- **cosign keyless signing** — GoReleaser's cosign pipe uses `--bundle`, emitting `checksums.txt.sigstore.json` alongside `checksums.txt`. `syft` is a pinned dependency (see table above) because the GoReleaser archive-SBOM pipe shells out to it.

### Manual GitHub setup (one-time, out-of-band)

1. **Settings ▸ Actions ▸ General ▸ Workflow permissions** → set to **Read repository contents and packages permissions** (read-only default). Individual jobs elevate their own permissions; nothing grants broad write access by default.
2. **GHCR needs no signup** — it authenticates with `GITHUB_TOKEN`. The first tagged release creates `ghcr.io/tundrawork/prohibitorum`; afterward set the package visibility to **public** and confirm it's linked to this repository. Ensure the org doesn't block Actions from creating packages.
3. **Cutting a release** — push an annotated `vX.Y.Z` tag. `prerelease: auto` in `.goreleaser.yaml` flags pre-release tags (e.g. `v1.2.3-rc1`) automatically.
4. **(Optional)** Enforce SHA-pinning org-wide via the allowed-actions policy; install the StepSecurity app for the harden-runner egress dashboard.

### Verifying a release (consumers)

```sh
# SLSA build provenance (public-good Sigstore)
gh attestation verify oci://ghcr.io/tundrawork/prohibitorum:<tag> --owner TundraWork
gh attestation verify prohibitorum_<version>_linux_amd64.tar.gz --owner TundraWork

# cosign keyless signature (checksums bundle)
cosign verify-blob --bundle checksums.txt.sigstore.json checksums.txt \
  --certificate-identity-regexp 'https://github.com/TundraWork/Prohibitorum/.+' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

# cosign keyless signature (image)
cosign verify ghcr.io/tundrawork/prohibitorum:<tag> \
  --certificate-identity-regexp 'https://github.com/TundraWork/Prohibitorum/.+' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

### Deferred (low severity)

`persist-credentials: false` on the release-workflow checkout is the one deliberately-deferred item. It has no practical impact here (no subsequent git operations in the job), but adding it would make the intent explicit and silence any future audit finding.

## CI — GitHub Actions running `mise run ci`

[`jdx/mise-action@v3`](https://github.com/jdx/mise-action) (or the [step-security hardened fork](https://github.com/step-security/mise-action)) runs the same tasks humans run. With `mise.lock` present the action auto-applies `--locked`. `.github/workflows/ci.yml` runs:

- **gate** runs `mise run ci:api-types` before `mise run ci:go` (`go vet ./...` → `go build -tags nodynamic ./...` → `go test ./...`) and `mise run ci:frontend` (`pnpm install --frozen-lockfile` → `pnpm run check` → `pnpm run i18n:check` → `pnpm run test` → `pnpm run build`). The build script typechecks before Vite.
- **smoke** runs `mise run ci:smoke` (`scripts/db.sh start` → throwaway `prohibitorum_smoke` DB → server → `cmd/smoke`). It stops at once if something already answers on port 8080, such as a local `dev:server`. Pins `PROHIBITORUM_COMPOSE=docker compose` for determinism on the runner. The task holds an exclusive `flock` on `${XDG_RUNTIME_DIR:-/tmp}/prohibitorum-smoke/ci-smoke.lock` for the whole run, so two smokes — from the main repo, worktrees, or both — serialize instead of colliding on :8080/:18443/:18099/:18100 and the shared throwaway DB. A second run prints that it is waiting and queues for up to `PROHIBITORUM_SMOKE_LOCK_WAIT` seconds (default 1200 — a smoke takes ~200s, so several agents can run back to back; set it lower to fail fast instead), then fails naming the holder pid. The lock is per-user, so CI runners stay independent. `scripts/db.sh recreate-db prohibitorum_smoke` runs only with the lock descriptor `ci:smoke` hands it and refuses any other caller, because a drop outside the run kills the run's connections mid-test; a hand-started server or test run uses a database with its own name.
- **release-check** runs `mise run ci:release-check` (`goreleaser check`) + `mise run ci:lint-actions` (`actionlint` schema/shellcheck + `zizmor` supply-chain audit over `.github/workflows`) on every PR. A broken release config or workflow fails here, not on the first tag push.

`.github/workflows/release-dryrun.yml` runs `mise run ci:release-snapshot` (full multi-arch GoReleaser+ko build, no publish, `--skip=sign`) — path-filtered to changes that affect the release (`.goreleaser.yaml`, `mise.toml`, `mise.lock`, `go.*`, `cmd/**`, `pkg/**`, `dashboard/**`, the release workflow itself) plus `workflow_dispatch`. This catches build breakage without needing a real tag.

### Step statistics

Every check step inside the `ci:*` tasks runs through `scripts/gate.sh <gate> <command>`, which passes the step's exit code through and, on a local run, adds one to `<gate>.pass` or `<gate>.fail` in the stats card's `gate-stats` metadata. The counts show which steps ever stop a change, so the ones that never do can be removed. Increments are compare-and-set, so parallel runs in several worktrees keep every count. Counting is skipped in GitHub Actions, without `todou` or `jq`, or with `PROHIBITORUM_GATE_STATS=0`; `PROHIBITORUM_GATE_STATS_CARD` changes the card (default `PHB-105`). A failed write prints one line and never changes the step's result. Read the counts with `todou metadata get PHB-105 --namespace gate-stats`.

## Embedded `dist`

`pkg/webui/dist` is generated, never committed: only a `.gitkeep` placeholder is tracked, so `go:embed all:dist` still compiles on a clean checkout. Every path that produces a binary builds the SPA first — `ci:go`, `ci:smoke` and `prod:build` through `build:web`, and the image workflows and the GoReleaser before-hook through `mise run --force build:web`. Locally, `build:web`'s `sources`/`outputs` skip the rebuild while `dashboard/**` is unchanged.

The incremental inputs include source and PO catalogs, public assets, scripts, the API tooling workspace, generated declarations, the pnpm lockfile, and Lingui/Biome/Vite/Vitest/TypeScript configuration. Both frontend build tasks restore `.gitkeep` after Vite empties the output directory. Archive changes do not trigger `build:web` or the release snapshot path filter.

## Task namespaces

| Namespace | Context | Commands |
|-----------|---------|----------|
| `dev:*` | local development | `dev:server`, `dev:dashboard`, `dev:enroll-admin`, `dev:seed`, `dev:federation`, `dev:forward-auth`, `dev:openapi`, `dev:api-types` |
| `db` | local Postgres lifecycle (dev + smoke) | `mise run db start\|stop\|reset\|migrate\|status` |
| `ci:*` | the checks CI runs | `ci`, `ci:api-types`, `ci:smoke`, `ci:release-check`, `ci:lint-actions`, `ci:release-snapshot` (internal: `ci:go`, `ci:frontend`) |
| `prod:*` | **production** build + release | `prod:build`, `prod:release` |

The SPA bundle build is the hidden, `sources`/`outputs`-gated `build:web` task, shared by `dev:server`, `prod:build`, and the GoReleaser before-hook.

## Quick reference

```bash
mise install                       # provision the locked toolchain (Go, Node, pnpm, sqlc, goose, …)
mise run db start                  # start the dev Postgres (compose; podman or docker)
mise run dev:server                # start DB if needed + build SPA if changed + run server on :8080
mise run dev:dashboard             # frozen pnpm install + Vite hot reload on :5173
mise run dev:enroll-admin -- --new # bootstrap an admin
mise run ci                        # the full fast gate (what CI runs)
mise run ci:smoke                  # end-to-end smoke against a real server + DB
mise run prod:build                # SPA -> pkg/webui/dist, then compile ./prohibitorum
mise run prod:release              # release: binaries + OCI images (on a git tag in the release workflow)
mise run ci:release-snapshot       # dry-run release build: full build, no publish, no sign
mise lock                          # refresh mise.lock after changing [tools]
```

## `mise run dev:federation` — two-instance OIDC federation harness

Brings up two local instances: an **upstream** OP (`https://idp-a.example.test`) and a **downstream** RP (`https://idp-b.example.test`) that federates to it. Distinct hostnames give each its own cookie jar; nginx terminates TLS and proxies each to a loopback http backend (`127.0.0.1:18080` / `:18081`); the two databases (`prohibitorum_upstream` / `prohibitorum_downstream`) are separate from `prohibitorum_dev`.

The paths below can be walked in a browser as well as with the API. The harness provisions backend instances and API data; use `mise run ci:smoke` for automated backend protocol verification.

**Local config (never committed).** Real hostnames + cert paths live in the gitignored `.dev/dev-federation.env`. First run writes a commented template (`example.test` placeholders) and exits — fill in your real values (DNS names pinned to `127.0.0.1`, plus the wildcard cert nginx serves) and re-run.

**Setup:**

1. (optional) `mise run db start` — the harness auto-starts it otherwise.
2. `mise run dev:federation` — first run writes `.dev/dev-federation.env`; edit it.
3. `mise run dev:federation` again — seeds, wires, generates `.dev/nginx/prohibitorum-federation.conf`, and prints a one-time `sudo cp … && sudo nginx -t && sudo systemctl reload nginx` command. Run it.
4. The harness prints an admin-enrollment URL for each instance whose admin is not yet enrolled; open it in a browser to register a passkey.

**Manual-test paths:**

- Federated login (auto_provision): open the downstream → **Upstream** → consent on the upstream → `/welcome` confirm → session.
- Invite-gated (invite_only): open the federation-bound invite URL the harness prints → **Upstream (invite)** → invite redeemed + identity linked.
- Direct OP test: paste the printed `test-rp` authorize URL → consent → read the `code` from the address bar → run the printed token + userinfo `curl`s.

**Idempotent by default** — existing DBs are reused so manual test state (e.g. enrolled passkeys) survives across runs. Pass `-- --fresh` to force a drop + recreate + reseed and print fresh admin enroll links for each instance.

**Upstream app-policy showcase (opt-in seed).** Every harness start wires the reciprocal `downstream-policy-demo` provider, then gives instance A (`prohibitorum_upstream`) the complete `dev-app` policy showcase: Alice is its delegated manager; `demo-manual-access` gives Bob `allow` and Carol `deny`; and the eleven rule groups cover leaf and composite connection, login, and avatar facts. The opt-in seed is idempotent on reused databases and is recreated after `--fresh`; instance B and a normal `dev-seed` do not receive the showcase. To load it explicitly against the loopback development database after federation wiring, set the upstream `PROHIBITORUM_PUBLIC_ORIGIN`, `PROHIBITORUM_DATABASE_URL`, and `PROHIBITORUM_DATA_ENCRYPTION_KEY_V1`, then run `prohibitorum dev-seed --app-policy-demo`.
