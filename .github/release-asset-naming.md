# Release asset names

## Channels and versions

- `canary` resolves the newest successful main commit with a retained host
  artifact. Its canonical identity is `canary@<40-character-commit-sha>`.
  Canaries create neither git tags nor GitHub Releases. Legacy tagged Canary
  module versions are retracted and remain available only for builds that
  request an exact old version.
- `beta` resolves the newest manually qualified beta, such as
  `v0.1.0-beta.1`. The immutable tag is the published identity; GitHub can
  report its release `target_commitish` as `main` when the tag already exists.
- `latest` resolves the newest stable `vMAJOR.MINOR.PATCH` release.

The Go-installable command is a separate module at
`github.com/wago-org/wago/cli/wago-installer`. Each qualified beta or stable
release also creates the matching immutable
`cli/wago-installer/<version>` tag. This keeps `go install ...@latest`
independent of legacy runtime tags. The nested module's Wago requirement and
the repository workspace replacement must equal the version being released.

The canary workflow builds automatically after main CI succeeds. Artifacts are
named `canary-<40-character-commit-sha>-<os>-<arch>` and retained for 90 days.
Manager and runtime installation
first attempt the matching host artifact and verify its bundled SHA-256 file.
Wago first asks an installed and authenticated GitHub CLI (`gh`) to download the
artifact. If that is unavailable, it tries the Actions API with
`WAGO_GITHUB_TOKEN`, `GH_TOKEN`, or `GITHUB_TOKEN`. If both transports fail, or
the archive is expired or invalid, installation builds the exact commit source
with the requested `go` or `tinygo` executable from `PATH`. Beta and stable
releases are dispatched through `release.yml` with an exact full commit SHA
that already passed main CI and canary builds; `release.yml` verifies CI
qualification and the prebuilt canary artifacts, tags the commit, and publishes
the platform asset set without rebuilding.

## Release notes

GitHub generates public notes for beta and stable releases. Pull requests carrying the
`enhancement` label appear under **New features**; all other included pull
requests appear under **Changelog**. GitHub also identifies first-time
contributors. Qualification details and asset hashes stay in
`release-manifest.json` instead of cluttering the public notes.

## Choose a file

Start with the Wago CLI that matches your operating system and CPU architecture:

`wago-<os>-<arch>`

The bootstrap scripts prefer the universal [Actually Portable Executable (APE)](https://jart.dev/ape.html)
installer packed with [`go-ape`](https://github.com/JairusSW/go-ape) (`go install github.com/JairusSW/go-ape/cmd/go-ape@latest`)
and fall back to the per-platform installer executable for older releases. The
installer manages the cross-platform installation flow. After installation, the
bootstrap script only refreshes `PATH` in its own shell when requested:

`wago-installer.com` (universal APE covering Windows, macOS, and Linux)
`wago-installer-<os>-<arch>` (per-platform installer binaries)

In canary workflow runs, the universal installer is published as the
`canary-<40-character-commit-sha>-installer-ape` artifact alongside the
per-platform `canary-<40-character-commit-sha>-<os>-<arch>` archives and is
promoted into GitHub Releases without rebuilding.

Before the first GitHub Release provides that executable, the `main` bootstrap
uses `go run github.com/wago-org/wago/cli/wago-installer@main` when Go is
available. Other channels do not fall back to source, and a machine without Go
gets an explicit message that no published installer is available.

The `Publish installers` workflow copies these bootstrap scripts to the
installer site. It stages the full site checkout so that removed bootstrap
files are also removed from the published site.

The CLI installs and switches runtimes. Runtime files use this name format:

`wago-runtime-<profile>-<build>-<os>-<arch>`

## Profiles

- `standard` — everything
- `minimal` — run only

## Builds

- `normal` — built with standard Go; choose this for the fastest runtime
- `tiny` — built with TinyGo; choose this for a smaller executable

For example, `wago-runtime-minimal-tiny-linux-arm64` is the smaller run-only
runtime for Linux arm64. Each binary has a sibling `.sha256` checksum file.
Normal builds are available for every successful platform. Tiny builds are
available where TinyGo supports all features required by that profile.
