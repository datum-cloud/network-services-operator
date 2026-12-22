# shellcheck shell=sh
# secret_kept NAME [OWNER_KINDS]
#
# Reads the Secret NAME in $NAMESPACE every 2 seconds for 30 seconds. The
# garbage collector removes a dependent within seconds of its owner, so 30
# seconds is enough to see it act. Returns non-zero when the Secret is gone,
# is Terminating or has owners other than OWNER_KINDS: the kinds of its owner
# references, separated by spaces. With no OWNER_KINDS, the Secret has no owner.
secret_kept() {
  _name="$1"
  _owners="${2:-}"
  _interval=2
  _window=30
  for _i in $(seq 1 $((_window / _interval))); do
    _state=$(kubectl -n "${NAMESPACE}" get secret "${_name}" \
      -o jsonpath='{.metadata.deletionTimestamp}/{.metadata.ownerReferences[*].kind}') || return 1
    if [ "${_state}" != "/${_owners}" ]; then
      echo "ERROR: the Secret ${_name} is Terminating or has other owners: ${_state}"
      return 1
    fi
    sleep "${_interval}"
  done
  echo "OK: the Secret ${_name} stayed for ${_window}s, with owners: ${_owners:-none}"
}
