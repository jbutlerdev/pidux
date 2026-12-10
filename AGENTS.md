# pidux — agent notes

## Versioning

**Only ever increment the third (trailing) version number** — v1.5.1 →
v1.5.2 → v1.5.3 — unless the operator explicitly asks for a major or minor
bump. Feature or fix, it doesn't matter: trailing number only.

A version bump means editing `android/app/build.gradle.kts`:

- `versionName` — e.g. `"1.5.2"`
- `versionCode` — always +1 from the previous (it is the Play-style build
  number and must strictly increase)

Releases are cut from `versionName` by manually triggering the **Release**
workflow (`workflow_dispatch`, input `version: v1.5.2`); it tags, builds the
daemon (linux amd64 + arm64) and the signed APK, and publishes the GitHub
release. Rolling artifacts also exist: the `main` prerelease always carries
the latest R8-shrunk release APK (`releases/download/main/app-release.apk`; the unshrunk debug APK is deliberately NOT published there — old in-app updaters pick the first .apk asset and choked on the 20 MB debug build; build it locally for bisection).

Ship the usual way: branch → PR → wait for CI green → rebase-merge to main.

## The `main` tag trap

A git **tag** named `main` exists (the rolling-prerelease anchor — CI's
`tag_name: main`). It can point at stale history and makes `git fetch <url> main`
/ `git checkout main` on fresh clones ambiguous (tag vs branch). Never delete
it; when scripting, qualify branches: `refs/heads/main`.
