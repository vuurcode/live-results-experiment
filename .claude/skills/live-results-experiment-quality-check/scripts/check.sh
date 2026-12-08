#!/usr/bin/env bash
# Runs the linters and unit tests of every part of the project, as CI does, and prints one line per step.
# The end-to-end specs are not part of it (SKILL.md says how to run them). Exits 1 when a step failed.
set -u
root=$(cd "$(dirname "$0")/../../../.." && pwd)
lint=${GOLANGCI_LINT:-golangci-lint}
log=$(mktemp -d)
failed=0

step() { # step <name> <dir> <command...>
	local name=$1 dir=$2
	shift 2
	if (cd "$root/$dir" && "$@") >"$log/${name//[^A-Za-z0-9]/_}.log" 2>&1; then
		echo "ok    $name"
	else
		echo "FAIL  $name   ($log/${name//[^A-Za-z0-9]/_}.log)"
		failed=1
	fi
}

gofmt_clean() { test -z "$(gofmt -l .)"; }

# the mockserver reads its settings from MOCKSERVER_*; a dev container may set them, CI does not
clean_env=()
for v in $(env | grep -o '^MOCKSERVER[A-Z_]*'); do clean_env+=(-u "$v"); done

for m in src/backend/src src/mockserver src/dts src/marathon-live-results-forwarder; do
	n=${m#src/}; n=${n%/src}
	step "$n gofmt" "$m" gofmt_clean
	step "$n golangci-lint" "$m" "$lint" run ./...
	step "$n vet" "$m" go vet ./...
	step "$n build" "$m" go build ./...
	step "$n test -race" "$m" env "${clean_env[@]}" CGO_ENABLED=1 go test -race ./...
done
step "forwarder build.sh" src/marathon-live-results-forwarder ./build.sh

step "frontend lint" src/frontend npm run lint
step "frontend typecheck" src/frontend npm run typecheck
step "frontend unit tests" src/frontend npm test -- --watch=false
step "frontend build" src/frontend npm run build
step "frontend audit" src/frontend npm audit --audit-level=high
step "frontend nginx-check" src/frontend npm run nginx-check

for f in dev-services.sh entrypoint.sh .githooks/pre-commit src/frontend/e2e/nginx-check.sh src/marathon-live-results-forwarder/build.sh; do
	step "bash -n $(basename "$f")" . bash -n "$f"
done
for tool in shellcheck hadolint actionlint; do
	command -v "$tool" >/dev/null || echo "skip  $tool is not installed"
done

exit $failed
