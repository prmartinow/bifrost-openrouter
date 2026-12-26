#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
pin=8dd4e5ce78e8571546a0020561ae66b141cc4ceb
src=.deps/bifrost
if [ ! -e "$src" ]; then
    mkdir -p .deps
    git init -q "$src"
    git -C "$src" fetch --no-tags --depth=1 https://github.com/maximhq/bifrost.git "$pin"
    git -C "$src" checkout --quiet --detach "$pin"
fi
test -f "$src/core/go.mod" && test "$(git -C "$src" rev-parse HEAD)" = "$pin" && test -z "$(git -C "$src" status --porcelain -- core)" || {
    echo 'Expected clean Bifrost core at the pinned revision in .deps/bifrost' >&2
    exit 1
}
