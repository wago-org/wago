set working-directory := '..'

tinygo := env('TINYGO', 'tinygo')
tinygo_opt := env('TINYGO_OPT', 'z')
tinygo_stack_size := env('TINYGO_STACK_SIZE', '256KB')

# Build the runtime-independent manager with Go.
[default]
manager version=env('WAGO_VERSION', '0.0.0'):
    CGO_ENABLED=0 go build -ldflags '-s -w -X main.version={{ version }}' -o wago ./cli/wago

# Build a runtime: `just build runtime [go|tinygo]`.
runtime compiler='go' version=env('WAGO_VERSION', '0.0.0') scheduler=env('TINYGO_SCHEDULER', 'tasks'):
    #!/usr/bin/env bash
    set -euo pipefail
    tags=wago_runtime,wago_runtime_no_plugins
    extra_tags=$(go run ./cli/wago config build-tags)
    [[ -z "$extra_tags" ]] || tags="$tags,$extra_tags"
    case '{{ compiler }}' in
      go)
        CGO_ENABLED=0 go build -tags "$tags" -ldflags '-s -w -X main.version={{ version }}' -o wago-runtime ./cli/wago
        ;;
      tinygo)
        build_args=(build)
        target_os=$(go env GOOS)
        target_arch=$(go env GOARCH)
        collector=$(bash scripts/tinygo-collector.sh "$target_os" "$target_arch")
        if [[ "$target_os/$target_arch" == darwin/arm64 ]]; then
          build_args+=(-llvm-features=+lse)
        fi
        {{ tinygo }} "${build_args[@]}" -scheduler='{{ scheduler }}' -stack-size='{{ tinygo_stack_size }}' -no-debug -opt='{{ tinygo_opt }}' "-gc=$collector" -tags "$tags,wago_lean" -ldflags '-X main.version={{ version }}' -o wago-runtime-tiny ./cli/wago
        ;;
      *) echo 'compiler must be go or tinygo' >&2; exit 2 ;;
    esac

# Build the manager and all supported runtime profiles.
release version=env('WAGO_VERSION', '0.0.0'):
    GOOS="$(go env GOOS)" GOARCH="$(go env GOARCH)" WAGO_VERSION='{{ version }}' scripts/build-release-assets.sh

# Build the universal APE installer (wago-installer.com) using go-ape.
installer-ape version=env('WAGO_VERSION', '0.0.0'):
    WAGO_VERSION='{{ version }}' scripts/build-installer-ape.sh

# Build the diagnostic TinyGo runtime.
engine version=env('WAGO_VERSION', '0.0.0') scheduler=env('TINYGO_SCHEDULER', 'tasks'):
    #!/usr/bin/env bash
    set -euo pipefail
    build_args=(build)
    target_os=$(go env GOOS)
    target_arch=$(go env GOARCH)
    collector=$(bash scripts/tinygo-collector.sh "$target_os" "$target_arch")
    if [[ "$target_os/$target_arch" == darwin/arm64 ]]; then
      build_args+=(-llvm-features=+lse)
    fi
    {{ tinygo }} "${build_args[@]}" -scheduler='{{ scheduler }}' -stack-size='{{ tinygo_stack_size }}' -no-debug -opt=z "-gc=$collector" -tags wago_runtime,wago_runtime_no_plugins,wago_lean -ldflags '-X main.version={{ version }}' -o wago-engine ./cli/wago
    if [[ "$(go env GOOS)" == linux ]]; then
      strip -s --strip-section-headers --remove-section=.eh_frame --remove-section=.eh_frame_hdr --remove-section=.comment wago-engine
    fi
    echo "wago-engine {{ version }}: $(du -h wago-engine | cut -f1)"

# Build the debug TinyGo runtime used by CI.
tinygo compiler=env('TINYGO', 'tinygo') scheduler=env('TINYGO_SCHEDULER', 'tasks'):
    {{ compiler }} build -scheduler='{{ scheduler }}' -stack-size='{{ tinygo_stack_size }}' -gc="$(bash scripts/tinygo-collector.sh "$(go env GOOS)" "$(go env GOARCH)")" -tags wago_runtime,wago_runtime_no_plugins,wago_lean -o wago-tinygo ./cli/wago
