# shellcheck shell=sh
# secret_kept NAMESPACE NAME [OWNER_KINDS]
#
# Reads the Secret NAME in NAMESPACE every 2 seconds for 30 seconds. The
# garbage collector removes a dependent within seconds of its owner, so 30
# seconds is enough to see it act. OWNER_KINDS lists the kinds of the owner
# references that the Secret must have: all of them, in their order, separated
# by spaces. With no OWNER_KINDS, it expects no owner. Returns non-zero when the
# Secret is gone, is Terminating, or has owner kinds that are not OWNER_KINDS.
secret_kept() {
  _ns="$1"
  _name="$2"
  _kinds="${3:-}"
  _interval=2
  _window=30
  for _i in $(seq 1 $((_window / _interval))); do
    _state=$(kubectl -n "${_ns}" get secret "${_name}" \
      -o jsonpath='{.metadata.deletionTimestamp}/{.metadata.ownerReferences[*].kind}') || return 1
    if [ "${_state}" != "/${_kinds}" ]; then
      echo "ERROR: the Secret ${_name} is Terminating or its owner kinds are not '${_kinds}' (deletionTimestamp/owner kinds: ${_state})"
      return 1
    fi
    sleep "${_interval}"
  done
  echo "OK: the Secret ${_name} stayed for ${_window}s, with the owner kinds: ${_kinds:-none}"
}
