<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/readme-banner/banner-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset=".github/readme-banner/banner-light.svg">
    <img src=".github/readme-banner/banner-light.svg" alt="wago" width="100%">
  </picture>
</h1>

<p align="center">
  a wonderfully quick, compact, and extensible webassembly runtime for go
</p>

<p align="center">
  <a href="https://github.com/wago-org/wago/actions/workflows/ci.yml"><img src="https://github.com/wago-org/wago/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/go-%3E%3D1.22-00ADD8.svg" alt="Go >= 1.22"></a>
  <a href="https://github.com/wago-org/wago/releases"><img src="https://img.shields.io/github/v/release/wago-org/wago?include_prereleases&label=release" alt="Release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/wago-org/wago" alt="License"></a>
  <a href="https://wago.sh/discord"><img src="https://img.shields.io/badge/discord-join-5865F2?logo=discord&logoColor=white" alt="Discord"></a>
</p>

<p align="center">
  <a href="https://docs.wago.sh">documentation</a> ·
  <a href="https://docs.wago.sh/getting-started">getting started</a> ·
  <a href="https://plugins.wago.sh">plugins</a> ·
  <a href="https://wago.sh/#performance">benchmarks</a> ·
  <a href="https://wago.sh/discord">discord</a> ·
  <a href="https://github.com/sponsors/JairusSW">sponsor us</a>
</p>

Wago is a pure-Go WebAssembly engine that compiles Wasm directly to native
machine code.

> [!NOTE]
> Wago is still beta. If you'd like to have a hand in its future, please join our [Discord](https://wago.sh/discord)

## Why Wago?

* **Fast and lightweight.** Using a few *kilobytes* of ram, we compile _5x quicker_ and execute _1.9x faster_ than wazero.
* **Pure Go.** Embed Wago without CGO while keeping straightforward Go builds
  and cross-compilation.
* **Standards Compliant** We pass the [official WebAssembly test suite](https://github.com/WebAssembly/testsuite), millions of fuzzes, and many real-world corpora.
* **Extensible by design.** WASI, the Component Model, and other host
  capabilities live outside the core runtime as plugins.
* **Standalone executables** Compile your `.wasm` to _tiny_ native executables. Great for CLIs.

> Pronounced wag-oh

## Install

On macOS and Linux:

```sh
curl -fsSL https://install.wago.sh/unix | sh
```

On Windows, in PowerShell:

```powershell
irm https://install.wago.sh/ps | iex
```

Or run the installer with Go:

```sh
go run github.com/wago-org/wago/cli/wago-installer@latest
```

## Run a module

Download and run a small Fibonacci module:

```sh
curl -fsSL https://wago.sh/corpora/fib.wasm -o fib.wasm
wago fib.wasm 30
```

```text
832040
```

Build a standalone executable:

```sh
wago compile fib.wasm -o fib
./fib 30
```
> [!NOTE]
> If you have any questions or want to invest in the community, please join our [Discord](https://wago.sh/discord)

## Use Wago from Go

Add Wago to your module:

```sh
go get github.com/wago-org/wago
```

Run the complete Go API example:

```sh
go run github.com/wago-org/wago/examples/23-public-api@latest
```

The example loads a checked-in `.wasm` fixture, registers host functions,
compiles and instantiates it, and invokes exports by name and through a resolved
`WasmFunc`.
See
[Embed Wago in Go](https://docs.wago.sh/guides/embed-wago) for the complete guide.

Register synchronous imports with ordinary Go functions. Wago infers supported
hot signatures once and dispatches them without reflection or allocation:

```go
imports := wago.NewImports()
imports.HostFunc("env", "add", func(a, b int32) int32 { return a + b })
imports.HostFunc("math", "hypot", func(a, b float64) float64 { return math.Hypot(a, b) })
```

For arbitrary arity, mixed scalar types, or references, use the same `HostFunc`
method with `func(wago.HostCall)`. The call is a borrowed logical view supported
under both Go and TinyGo. Eligible wide scalar signatures use the parked
argument/result slots directly. High-arity adapters can process the borrowed raw
ABI slices directly with `ParamSlots()` and `ResultSlots()`. V128 values are
intentionally unsupported at host callback boundaries for now.

Resolve an export once when it will be called repeatedly:

```go
step, err := instance.WasmFunc("step")
if err != nil {
	return err
}
out, err := step.Invoke(wago.I32(41))
```

`Invoke` handles every supported arity. The returned slice is borrowed until
the next invocation on that instance; copy slots that must survive another
call. A `WasmFunc` does not hold an execution reservation between calls.

For high-frequency one-way `(i32) -> ()` imports, `wago.I32HostEvent` avoids a
Go stack transition for every call. Events are delivered in order after the
native invocation returns. This is an explicit deferred contract; use a normal
host function when Wasm must observe the callback's effects immediately.

## Build with selected WebAssembly features

Set the Core release and proposal overrides in `wago.json`.

```json
{
  "settings": {
    "build": {
      "core": "1.0",
      "features": { "bulk-memory-operations": true }
    }
  }
}
```

Use `wago config set build.core 1.0` and
`wago config set build.features.bulk-memory-operations on` to write the same
settings. Use `--global` for defaults across projects. The release can be
`1.0`, `2.0`, `3.0`, or `auto` for the full feature set available on the target.
Proposal overrides apply after the release. The Core 2.0 build includes fixed
SIMD, and the Core 3.0 build adds relaxed SIMD. The `relaxed-simd` build setting
can override that selection. Runtime settings still control which compiled
features a particular runtime accepts. For example, threads remain opt-in
when the build includes them.

From a Wago source checkout, `just build runtime` reads the build profile and
produces `wago-runtime-standard-normal`. Use
`just build runtime minimal tinygo` for the Minimal CLI built with TinyGo.
`wago compile` applies the same profile to standalone executables.

For a Go application that imports Wago, run this from the application's project
directory.

```sh
tags=$(wago config build-tags)
go build -trimpath -ldflags="-s -w" -tags "$tags" ./...
```

Use the same tags with TinyGo or add them to your existing build tags.
`wago.SupportedFeatures()` reports availability in the linked library.

From the source checkout, `scripts/check-build-profile-dce.sh` checks linked
code and data in Go runtime and embedding binaries. Add `--tinygo` to check
the native TinyGo binaries with a compatible toolchain.

## Performance

[**View the benchmarks (wasm.fyi) →**](https://wasm.fyi/benchmarks)

## Add host capabilities

Wago keeps host integrations outside the core runtime. For example, add WASI to
a project with:

```sh
wago init
wago add wago-org/wasi
```

Use `wago add --allow-all wago-org/wasi` to install all subpackages, grant their
requested Authorities, and accept the proposed exact Contract bindings without
prompting. Explicit `--scopes` still narrows grants. `-f` / `--force` does not
approve an installation.

See [Use plugins](https://docs.wago.sh/guides/plugins) or browse the
[plugin registry](https://plugins.wago.sh).

## Platforms

Wago supports Linux on amd64, arm64, and riscv64, plus macOS and Windows on
amd64 and arm64. Linux/riscv64 uses standard Go builds. WebAssembly feature
support varies by backend and host.

See the feature support on [wasm.fyi](https://wasm.fyi/features/?m=m1&lang=Go)

## Learn more

> 💖 We develop wago free-of-charge. If you or your company benefits from using wago or you'd like developement to continue, *please* consider sponsoring us! It'd truly mean the world

Wago is licensed under the [Mozilla Public License 2.0](LICENSE).
See [NOTICE](NOTICE) for contributors and retained third-party attributions.

[Documentation](https://docs.wago.sh) ·
[Examples](examples/README.md) ·
[Features](FEATURES.md) ·
[Architecture](ARCHITECTURE.md) ·
[Benchmarks](bench/README.md) ·
[Roadmap](ROADMAP.md) ·
[Contributing](CONTRIBUTING.md) ·
[Issues](https://github.com/wago-org/wago/issues) ·
[Sponsor us!](https://github.com/sponsors/JairusSW)

P.S. *pleaseeeee* consider leaving us a star! i really believe in wago and if it makes it big some day, you'll know cuz you starred it!
