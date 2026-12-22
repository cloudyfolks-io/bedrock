# The suite changes cluster state that is not its own fixture: it turns on
# addons that are off by default, management of every Host, and creates
# namespaces outside the project. Before such a change a step records how
# to put back what was there (restore_record, once per key), and the
# records are played back newest first: by the step itself where later
# steps do not need the change (restore_run with the key prefix of the
# step, in its cleanup), and for everything that is left by the EXIT trap
# of hack/e2e-tenant.sh, on success and on failure.
#
# The journal is a file, so a step that runs in a subshell records too.
# Each line is "<key><TAB><command>", the command quoted with printf %q
# and run with eval, so only restore_record writes it.

restore_journal() {
  echo "${E2E_RESTORE_JOURNAL:-$workdir/restore}"
}

# restore_recorded KEY: whether KEY has a record.
restore_recorded() {
  local journal
  journal=$(restore_journal)
  [ -e "$journal" ] && awk -F '\t' -v key="$1" '$1 == key { found = 1 } END { exit !found }' "$journal"
}

# restore_record KEY COMMAND [ARG...]: record COMMAND, which puts back the
# state before the change that KEY names, unless KEY has a record already
# (the first record holds the state from before the suite).
restore_record() {
  local key=$1 command
  shift
  case "$key" in
    '' | *$'\t'* | *$'\n'*) echo "restore_record: bad key '$key'" >&2; return 1 ;;
  esac
  [ "$#" -gt 0 ] || { echo "restore_record: no command for $key" >&2; return 1; }
  restore_recorded "$key" && return 0
  printf -v command '%q ' "$@"
  printf '%s\t%s\n' "$key" "${command% }" >>"$(restore_journal)"
}

# restore_run [PREFIX]: run the records whose key starts with PREFIX (all
# without it), newest first. A record that fails stays in the journal for
# the next run and the status is 1; the others are removed.
restore_run() {
  local prefix=${1:-} journal status=0 key command i
  local -a lines=() kept=()
  journal=$(restore_journal)
  [ -e "$journal" ] || return 0
  mapfile -t lines <"$journal"
  for ((i = ${#lines[@]} - 1; i >= 0; i--)); do
    key=${lines[i]%%$'\t'*}
    command=${lines[i]#*$'\t'}
    if [[ $key != "$prefix"* ]]; then
      kept=("${lines[i]}" "${kept[@]}")
      continue
    fi
    echo "--- restore $key"
    if ! (eval "$command") </dev/null; then
      echo "Could not restore $key: $command" >&2
      kept=("${lines[i]}" "${kept[@]}")
      status=1
    fi
  done
  if [ "${#kept[@]}" -eq 0 ]; then
    rm -f "$journal"
  else
    printf '%s\n' "${kept[@]}" >"$journal.tmp" && mv "$journal.tmp" "$journal"
  fi
  return "$status"
}

# restore_addon NAME SPEC: put back the spec of an Addon and, when the
# addon was off, wait until it is off and delete the volume claims it left
# that were not there before (CLAIMS, one name per line, of NAMESPACE).
restore_addon() {
  local name=$1 spec=$2 namespace=${3:-} claims=${4:-} claim
  kubectl patch addon "$name" --type json \
    -p "$(jq -cn --argjson spec "$spec" '[{op: "replace", path: "/spec", value: $spec}]')" || return 1
  [ "$(jq -r '.enabled // false' <<<"$spec")" = true ] && return 0
  wait_reason 300 addon "$name" Ready Disabled || return 1
  [ -n "$namespace" ] || return 0
  for claim in $(addon_claims "$name" "$namespace"); do
    grep -qxF -- "$claim" <<<"$claims" && continue
    kubectl -n "$namespace" delete pvc "$claim" --ignore-not-found --wait=false || return 1
  done
}

# addon_claims NAME NAMESPACE: the volume claims of the StatefulSet NAME
# (<template>-NAME-<ordinal>).
addon_claims() {
  kubectl -n "$2" get pvc -o json |
    jq -r --arg name "$1" '.items[].metadata.name | select(test("^[a-z0-9-]+-" + $name + "-[0-9]+$"))'
}

# record_addon NAME [NAMESPACE]: record the spec of the Addon NAME (and the
# volume claims of its StatefulSet in NAMESPACE) before a step changes it.
record_addon() {
  local name=$1 namespace=${2:-} spec claims=
  restore_recorded "addon/$name" && return 0
  spec=$(kubectl get addon "$name" -o json | jq -c '.spec // {}') || return 1
  if [ -n "$namespace" ]; then
    claims=$(addon_claims "$name" "$namespace") || return 1
  fi
  restore_record "addon/$name" restore_addon "$name" "$spec" "$namespace" "$claims"
}

# record_namespace NAME: record that the namespace NAME, which a step is
# about to create, is to be deleted again, unless it is there already.
record_namespace() {
  restore_recorded "namespace/$1" && return 0
  if kubectl get namespace "$1" >/dev/null 2>&1; then
    restore_record "namespace/$1" true
  else
    restore_record "namespace/$1" restore_namespace_absent "$1"
  fi
}

restore_namespace_absent() {
  kubectl delete namespace "$1" --ignore-not-found --wait=false && wait_gone 300 namespace "$1"
}

# record_setting NAME: record the spec of the Setting NAME before a step
# changes it and keeps the change for later steps.
record_setting() {
  local spec
  restore_recorded "setting/$1" && return 0
  spec=$(kubectl get setting "$1" -o json | jq -c '.spec // {}') || return 1
  restore_record "setting/$1" restore_setting "$1" "$spec"
}

# restore_setting NAME SPEC: put back the spec of a Setting.
restore_setting() {
  kubectl patch setting "$1" --type json \
    -p "$(jq -cn --argjson spec "$2" '[{op: "add", path: "/spec", value: $spec}]')"
}

# record_management_cidr PREFIX: record that spec.managementCIDR of the
# Cluster is to be removed again when it is empty before a step sets it.
record_management_cidr() {
  local current
  current=$(kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.spec.managementCIDR}') || return 1
  [ -n "$current" ] && return 0
  restore_record "$1/management-cidr" kubectl patch cluster.platform.cloudyfolks.io cluster --type merge -p '{"spec":{"managementCIDR":null}}'
}

# record_host_management PREFIX: record spec.management.enabled of every
# Host (true, false or unset) before a step turns management on.
record_host_management() {
  local prefix=$1 hosts host enabled
  hosts=$(kubectl get hosts -o json | jq -r '.items[] | [.metadata.name, (.spec.management.enabled | tojson)] | @tsv') || return 1
  while IFS=$'\t' read -r host enabled; do
    [ -n "$host" ] || continue
    restore_record "$prefix/management/$host" restore_host_management "$host" "$enabled" || return 1
  done <<<"$hosts"
}

# restore_host_management HOST ENABLED: put back spec.management.enabled
# (null removes it) and wait until the agent reports management off.
restore_host_management() {
  local host=$1 enabled=$2
  kubectl patch host "$host" --type merge \
    -p "$(jq -cn --argjson enabled "$enabled" '{spec: {management: {enabled: $enabled}}}')" || return 1
  [ "$enabled" = true ] && return 0
  wait_reason 300 host "$host" ManagementApplied ManagementDisabled
}
