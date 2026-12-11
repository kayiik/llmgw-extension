#!/bin/sh
# check-pins.sh — the version pins in README.md, docker-compose.yml, and
# go.mod must agree with each other, and the extension's own pin must not
# lag the latest release. That is the drift this repo already shipped once:
# README and compose both said 0.0.4 while the repo was at 0.0.8, so a new
# user following them deployed a four-release-old image. The same lag check
# also covers the family dependency pins (llmgw-core, llm-provider-auth,
# llm-translate): llm-translate sat at 0.0.7 while 0.0.9 was latest, and
# the old script never noticed because it only checked the extension pin.
#
# Usage: scripts/check-pins.sh
# It needs no network for the consistency checks. The lag check reads the
# latest published release through `gh api .../releases/latest` when gh is
# available (CI sets GH_TOKEN), and falls back to local git tags. With
# CHECK_PINS_STRICT=1 (CI) an undeterminable latest release fails the
# check instead of skipping it; locally it warns and skips only the lag
# check.
set -eu
cd "$(dirname "$0")/.."

fail() { printf 'check-pins: %s\n' "$*" >&2; exit 1; }

# older A B is true when version A is older than version B.
older() {
	[ "$1" = "$2" ] && return 1
	[ "$(printf '%s\n%s\n' "$1" "$2" | sort -V | head -n 1)" = "$1" ]
}

pick() { # pick FILE REGEX: first capture group of the first matching line
	sed -n "s|$2|\\1|p" "$1" | head -n 1
}

readme_ext=$(pick README.md '.*ghcr.io/kayiik/llmgw-extension:\([0-9][0-9.]*\).*')
compose_ext=$(pick docker-compose.yml '.*ghcr.io/kayiik/llmgw-extension:\([0-9][0-9.]*\).*')
compose_gw=$(pick docker-compose.yml '.*ghcr.io/kayiik/llm-gateway:\([0-9][0-9.]*\).*')
readme_gw=$(pick README.md '.*current matching release is `\([0-9][0-9.]*\)`.*')
[ -n "$readme_ext" ] || fail "README.md names no llmgw-extension container pin"
[ -n "$compose_ext" ] || fail "docker-compose.yml names no llmgw-extension image pin"
[ -n "$compose_gw" ] || fail "docker-compose.yml names no llm-gateway image pin"
[ -n "$readme_gw" ] || fail "README.md names no current matching llm-gateway release"
[ "$readme_ext" = "$compose_ext" ] || fail "extension pin differs: README $readme_ext, compose $compose_ext"
[ "$readme_gw" = "$compose_gw" ] || fail "gateway pin differs: README current matching release $readme_gw, compose $compose_gw"
readme_compat=$(pick README.md '^### Compatibility for \([0-9][0-9.]*\).*')
[ -n "$readme_compat" ] || fail "README.md names no compatibility version"
[ "$readme_compat" = "$readme_ext" ] || fail "compatibility heading $readme_compat differs from extension pin $readme_ext"

# The dependency pins README states must be the ones go.mod requires.
for module in llmgw-core llm-provider-auth llm-translate; do
	readme_dep=$(pick README.md "^-[[:space:]]*\`$module \([0-9][0-9.]*\)\`.*")
	gomod_dep=$(pick go.mod "^[[:space:]]*github.com/kayiik/$module v\([0-9][0-9.]*\).*")
	[ -n "$readme_dep" ] || fail "README.md names no $module pin"
	[ -n "$gomod_dep" ] || fail "go.mod requires no $module"
	[ "$readme_dep" = "$gomod_dep" ] || fail "$module pin differs: README $readme_dep, go.mod $gomod_dep"
done

# The extension pin must not lag the latest release.
latest=""
if command -v gh >/dev/null 2>&1; then
	latest=$(gh api repos/kayiik/llmgw-extension/releases/latest --jq '.tag_name' 2>/dev/null || true)
fi
if [ -z "$latest" ]; then
	latest=$(git tag --sort=-v:refname 2>/dev/null | head -n 1 || true)
fi
latest=${latest#v}
if [ -z "$latest" ]; then
	if [ "${CHECK_PINS_STRICT:-}" = "1" ]; then
		fail "could not determine the latest release"
	fi
	printf 'check-pins: warning: could not determine the latest release; skipping the lag check\n' >&2
	exit 0
fi
if older "$readme_ext" "$latest"; then
	fail "extension pin $readme_ext lags the latest release $latest; bump README.md and docker-compose.yml"
fi

# Each family dependency pin must not lag that module's latest release.
for module in llmgw-core llm-provider-auth llm-translate; do
	dep_pin=$(pick go.mod "^[[:space:]]*github.com/kayiik/$module v\\([0-9][0-9.]*\\).*")
	dep_latest=""
	if command -v gh >/dev/null 2>&1; then
		dep_latest=$(gh api "repos/kayiik/$module/releases/latest" --jq '.tag_name' 2>/dev/null || true)
	fi
	dep_latest=${dep_latest#v}
	if [ -z "$dep_latest" ]; then
		if [ "${CHECK_PINS_STRICT:-}" = "1" ]; then
			fail "could not determine the latest release of $module"
		fi
		printf 'check-pins: warning: could not determine the latest release of %s; skipping its lag check\n' "$module" >&2
		continue
	fi
	if older "$dep_pin" "$dep_latest"; then
		fail "$module pin $dep_pin lags the latest release $dep_latest; bump go.mod and README.md"
	fi
done

printf 'check-pins: ok (extension %s, gateway %s, latest release %s)\n' "$readme_ext" "$compose_gw" "$latest"
