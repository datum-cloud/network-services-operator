# shellcheck shell=sh
# build_id SELECTOR NAMESPACE
#
# Prints the highest build ID of the extension server pods that SELECTOR
# matches in NAMESPACE. It reads the build ID with parity-check, as
# capture-build-id.yaml does. PARITY_CHECK_BIN names a prebuilt binary, as in
# capture-build-id.yaml and assert-config-dump.yaml. With no PARITY_CHECK_BIN,
# it builds bin/parity-check only when the binary is not there, as
# wait-config-settle.yaml does. Returns non-zero when it reads no build ID.
build_id() {
  _bin="${PARITY_CHECK_BIN:-}"
  if [ -z "${_bin}" ]; then
    _root="$(git rev-parse --show-toplevel)"
    _bin="${_root}/bin/parity-check"
    [ -x "${_bin}" ] || go build -o "${_bin}" "${_root}/cmd/parity-check"
  fi
  _id="$("${_bin}" --print-build-id \
    --ext-exec-selector "$1" --ext-exec-namespace "$2" --timeout 90s | tr -dc '0-9')"
  [ -n "${_id}" ] || return 1
  printf '%s' "${_id}"
}
