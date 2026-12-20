# shellcheck shell=sh
# build_id SELECTOR NAMESPACE
#
# Prints the highest build ID of the extension server pods that SELECTOR
# matches in NAMESPACE. It reads the build ID with parity-check, as
# capture-build-id.yaml does. Returns non-zero when it reads no build ID.
build_id() {
  _root="$(git rev-parse --show-toplevel)"
  go build -o "${_root}/bin/parity-check" "${_root}/cmd/parity-check"
  _id="$("${_root}/bin/parity-check" --print-build-id \
    --ext-exec-selector "$1" --ext-exec-namespace "$2" --timeout 90s | tr -dc '0-9')"
  [ -n "${_id}" ] || return 1
  printf '%s' "${_id}"
}
