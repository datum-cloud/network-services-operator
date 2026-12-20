# shellcheck shell=sh
# secret_kept NAME
#
# Reads the Secret NAME in $NAMESPACE every 2 seconds for 30 seconds. The
# garbage collector removes a dependent within seconds of its owner, so 30
# seconds is enough to see it act. Returns non-zero when the Secret is gone,
# is Terminating or has an owner reference.
secret_kept() {
  _name="$1"
  _interval=2
  _window=30
  for _i in $(seq 1 $((_window / _interval))); do
    _state=$(kubectl -n "${NAMESPACE}" get secret "${_name}" \
      -o jsonpath='{.metadata.deletionTimestamp}{.metadata.ownerReferences}') || return 1
    if [ -n "${_state}" ]; then
      echo "ERROR: the Secret ${_name} is Terminating or has an owner: ${_state}"
      return 1
    fi
    sleep "${_interval}"
  done
  echo "OK: the Secret ${_name} stayed for ${_window}s, with no owner"
}
