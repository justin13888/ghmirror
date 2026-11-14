#!/usr/bin/env bash
# The checks of `mise run e2e:k8s`; sourced by scripts/e2e-k8s.sh, which sets
# ns, work and KUBECONFIG. Every check exits non-zero with a message on the
# first thing that is not as the README and the chart promise.
#
# ns and work come from the caller; the small functions defined inside checks
# are called through wait_until.
# shellcheck disable=SC2154,SC2329

step() { printf '\n==> %s\n' "$*"; }

fail() {
  echo "e2e:k8s: $*" >&2
  exit 1
}

k() { kubectl -n "$ns" "$@"; }

# wait_until <seconds> <what> <command...>: poll until the command succeeds.
wait_until() {
  local timeout="$1" what="$2" start
  shift 2
  start="$(date +%s)"
  until "$@" >/dev/null 2>&1; do
    if [ $(($(date +%s) - start)) -ge "$timeout" ]; then
      fail "timed out after ${timeout}s waiting for: $what"
    fi
    sleep 2
  done
}

# The fakes' admin port is only reachable inside their pod.
fakes_admin() { k exec deploy/fakes -- wget -q -T 10 -O - "http://127.0.0.1:8082$1"; }
fakes_admin_post() { k exec deploy/fakes -- wget -q -T 10 -O - --post-data= "http://127.0.0.1:8082$1"; }

# ops <path>: GET on ghmirror's ops Service, from the pod the NetworkPolicy
# lets scrape it.
ops() { k exec deploy/fakes -- wget -q -T 10 -O - "http://ghmirror-ops.$ns.svc.cluster.local:9090$1"; }

# metric <series>: the sample's value, or nothing when the series is absent.
metric() { ops /metrics | awk -v series="$1" '$1 == series { print $2 }'; }

# metric_is <series> <op> <number>
metric_is() {
  local value
  value="$(metric "$1")"
  [ -n "$value" ] && awk -v v="$value" -v w="$3" "BEGIN { exit !(v $2 w) }"
}

expect_metric() {
  metric_is "$@" || fail "metric $1 is '$(metric "$1")', want $2 $3"
}

completed_cycle() { metric_is ghmirror_sync_last_completed_cycle_timestamp_seconds '>' 0; }

# How often the fake upstream served a pack: one per clone or fetch.
fetch_count() { fakes_admin /requests | grep -o '"Command":"fetch"' | wc -l | tr -d ' '; }

# mirror_rev <repo-id>: main of a mirror, read inside the pod.
mirror_rev() { k exec ghmirror-0 -- git --git-dir "/data/repos/$1.git" rev-parse refs/heads/main; }

pvc_uid() { k get pvc data-ghmirror-0 -o jsonpath='{.metadata.uid}'; }
pod_uid() { k get pod ghmirror-0 -o jsonpath='{.metadata.uid}'; }

pod_ready() {
  [ "$(k get pod ghmirror-0 -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" = True ]
}

check_flux_ready() {
  step "wait for the OCIRepository, the HelmRelease and the pod"
  k wait ocirepository/ghmirror --for=condition=Ready --timeout=180s
  k wait helmrelease/ghmirror --for=condition=Ready --timeout=600s
  k rollout status statefulset/ghmirror --timeout=300s
  k wait pod/ghmirror-0 --for=condition=Ready --timeout=120s
  [ "$(k get statefulset ghmirror -o jsonpath='{.spec.replicas}')" = 1 ] || fail "the StatefulSet does not have exactly one replica"
  [ "$(ops /healthz)" = ok ] || fail "/healthz on the ops Service did not answer ok"
  ops /readyz | grep -q '"status":"ready"' || fail "/readyz is not ready: $(ops /readyz)"
}

check_first_cycle() {
  step "a sync cycle completes and the expected repositories are mirrored"
  wait_until 180 "a completed sync cycle" completed_cycle
  expect_metric 'ghmirror_writer' '==' 1
  expect_metric 'ghmirror_repos{status="ok"}' '==' 2
  expect_metric 'ghmirror_repos{status="skipped"}' '==' 1
  expect_metric 'ghmirror_sync_repo_outcomes_total{outcome="ok"}' '>=' 2
  [ -z "$(metric 'ghmirror_sync_repo_outcomes_total{outcome="error"}')" ] || fail "a repository sync failed"
  local repos
  repos="$(k exec ghmirror-0 -- ls /data/repos | tr '\n' ' ')"
  [ "$repos" = "10.git 11.git " ] || fail "/data/repos holds '$repos', want 10.git and 11.git (12 is excluded)"
  [ "$(fetch_count)" = 2 ] || fail "the upstream served $(fetch_count) packs, want 2 (one clone per mirrored repository)"
}

check_storage_and_hardening() {
  step "the volume is bound and the pod is locked down"
  [ "$(k get pvc data-ghmirror-0 -o jsonpath='{.status.phase}')" = Bound ] || fail "the PersistentVolumeClaim data-ghmirror-0 is not Bound"
  [ "$(k exec ghmirror-0 -- id -u)" = 65532 ] || fail "the container does not run as UID 65532"
  [ "$(k exec ghmirror-0 -- id -g)" = 65532 ] || fail "the container does not run as GID 65532"
  local path
  for path in /probe /usr/local/bin/probe /etc/probe /home/probe; do
    if k exec ghmirror-0 -- touch "$path" 2>/dev/null; then
      fail "the root filesystem is writable: created $path"
    fi
  done
  k exec ghmirror-0 -- touch /data/.e2e-marker || fail "/data is not writable"
  k exec ghmirror-0 -- touch /tmp/probe || fail "/tmp is not writable"
  if k exec ghmirror-0 -- test -e /var/run/secrets/kubernetes.io/serviceaccount/token; then
    fail "a ServiceAccount token is mounted"
  fi
  local sc
  sc="$(k get pod ghmirror-0 -o jsonpath='{.spec.containers[0].securityContext}')"
  for want in '"readOnlyRootFilesystem":true' '"allowPrivilegeEscalation":false' '"runAsNonRoot":true' '"drop":["ALL"]'; do
    case "$sc" in *"$want"*) ;; *) fail "the live container's securityContext lacks $want: $sc" ;; esac
  done
}

check_network_policy() {
  step "the ops port is closed to pods the NetworkPolicy does not name"
  k get networkpolicy ghmirror >/dev/null || fail "no NetworkPolicy was created"
  if k exec deploy/outsider -- wget -q -T 5 -O /dev/null "http://ghmirror-ops.$ns.svc.cluster.local:9090/healthz" 2>/dev/null; then
    fail "a pod outside networkPolicy.opsFrom reached the ops port"
  fi
  [ "$(ops /healthz)" = ok ] || fail "the pod inside networkPolicy.opsFrom cannot reach the ops port"
}

check_restart_keeps_data() {
  step "deleting the pod brings it back with its data and without a re-clone"
  local claim fetches old_pod sha
  claim="$(pvc_uid)"
  fetches="$(fetch_count)"
  old_pod="$(pod_uid)"
  k delete pod ghmirror-0 --wait=true --timeout=120s
  new_pod_ready() { [ "$(pod_uid)" != "$old_pod" ] && pod_ready; }
  wait_until 180 "the StatefulSet to recreate ghmirror-0" new_pod_ready
  wait_until 180 "a completed sync cycle after the restart" completed_cycle
  [ "$(pvc_uid)" = "$claim" ] || fail "the PersistentVolumeClaim was recreated"
  k exec ghmirror-0 -- test -e /data/.e2e-marker || fail "the data volume lost its content"
  expect_metric 'ghmirror_repos{status="ok"}' '==' 2
  [ -z "$(metric 'ghmirror_git_command_duration_seconds_count{command="init",outcome="ok"}')" ] ||
    fail "a repository was initialised again after the restart"
  [ "$(fetch_count)" = "$fetches" ] || fail "the upstream served $(fetch_count) packs, $fetches before the restart: something was cloned again"

  # And it still mirrors: a new upstream commit arrives.
  sha="$(fakes_admin_post "/commit?repo=acme/app")"
  [ "${#sha}" = 40 ] || fail "the fake upstream did not create a commit: '$sha'"
  arrived() { [ "$(mirror_rev 10)" = "$sha" ]; }
  wait_until 120 "the new upstream commit $sha in the mirror" arrived
}

check_upgrade_through_flux() {
  step "a changed value reconciles through Flux without touching the volume"
  local claim before
  claim="$(pvc_uid)"
  before="$(k get helmrelease ghmirror -o jsonpath='{.status.history[0].version}')"
  k patch helmrelease ghmirror --type merge -p '{"spec":{"values":{"logLevel":"debug"}}}'
  upgraded() {
    local now
    now="$(k get helmrelease ghmirror -o jsonpath='{.status.history[0].version}')"
    [ "$now" -gt "$before" ] &&
      [ "$(k get helmrelease ghmirror -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" = True ] &&
      [ "$(k get helmrelease ghmirror -o jsonpath='{.status.observedGeneration}')" = "$(k get helmrelease ghmirror -o jsonpath='{.metadata.generation}')" ]
  }
  wait_until 420 "the HelmRelease to upgrade past revision $before" upgraded
  k rollout status statefulset/ghmirror --timeout=300s
  wait_until 120 "the upgraded pod to be Ready" pod_ready
  [ "$(k exec ghmirror-0 -- printenv GHM_LOG_LEVEL)" = debug ] || fail "the upgraded pod does not carry the new value"
  [ "$(pvc_uid)" = "$claim" ] || fail "the upgrade recreated the PersistentVolumeClaim"
  k exec ghmirror-0 -- test -e /data/.e2e-marker || fail "the data volume lost its content in the upgrade"
  wait_until 180 "a completed sync cycle after the upgrade" completed_cycle
  expect_metric 'ghmirror_repos{status="ok"}' '==' 2
}

# Sign-in, clone and the refused push need the public HTTP server
# (internal/server). Until it is in the tree this says so, loudly.
check_public_server() {
  if [ ! -d internal/server ]; then
    cat <<'BANNER'

==============================================================================
SKIPPED: sign-in, `git clone` and the refused push were NOT tested.
internal/server (the public HTTP server, pull request #11) is not in this
tree, so nothing listens on port 8080. These checks run by themselves as soon
as that directory exists.
==============================================================================

BANNER
    return 0
  fi
  step "sign in through Dex, mint a clone credential, clone, and get a push refused"
  k port-forward service/ghmirror 18080:8080 >"$work/pf-http.log" 2>&1 &
  k port-forward service/dex 15556:5556 >"$work/pf-dex.log" 2>&1 &
  wait_until 60 "the port-forward to the http Service" curl -s -o /dev/null http://127.0.0.1:18080/
  wait_until 60 "the port-forward to Dex" curl -sf -o /dev/null http://127.0.0.1:15556/dex/.well-known/openid-configuration

  local cred head url
  cred="$(go run ./test/e2e/signin/cmd -public http://127.0.0.1:18080 -email ada@example.com -password password \
    -resolve dex.ghmirror.svc.cluster.local:5556=127.0.0.1:15556)" || fail "sign-in through Dex failed"
  url="http://git:$cred@127.0.0.1:18080"
  export GIT_TERMINAL_PROMPT=0 GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null

  git clone --quiet "$url/acme/app.git" "$work/clone" || fail "git clone through the http Service failed"
  head="$(git -C "$work/clone" rev-parse HEAD)"
  [ "$head" = "$(mirror_rev 10)" ] || fail "the clone is at $head, the mirror at $(mirror_rev 10)"
  if git clone --quiet "http://127.0.0.1:18080/acme/app.git" "$work/anonymous" 2>/dev/null; then
    fail "a clone without a credential succeeded"
  fi
  if git clone --quiet "$url/acme/secret-plans.git" "$work/excluded" 2>/dev/null; then
    fail "the excluded repository can be cloned"
  fi
  git -C "$work/clone" -c user.name=e2e -c user.email=e2e@example.com commit --quiet --allow-empty -m "must be refused"
  if git -C "$work/clone" push --quiet origin HEAD:refs/heads/e2e-push 2>"$work/push.log"; then
    fail "a push was accepted"
  fi
  [ "$(mirror_rev 10)" = "$head" ] || fail "the refused push changed the mirror"
}

# collect_logs <dir>: everything worth reading after a failure.
collect_logs() {
  local dir="$1" pod
  mkdir -p "$dir"
  kubectl get nodes,pods,services,statefulsets,deployments,persistentvolumeclaims,networkpolicies,events -A -o wide >"$dir/objects.txt" 2>&1
  kubectl get ocirepositories,helmreleases,helmcharts -A -o yaml >"$dir/flux-objects.yaml" 2>&1
  kubectl describe pods -n "$ns" >"$dir/describe-pods.txt" 2>&1
  kubectl describe statefulset,pvc -n "$ns" >"$dir/describe-storage.txt" 2>&1
  for pod in $(kubectl get pods -n "$ns" -o name 2>/dev/null); do
    kubectl logs -n "$ns" "$pod" --all-containers --tail=2000 >"$dir/$(basename "$pod").log" 2>&1
    kubectl logs -n "$ns" "$pod" --all-containers --previous --tail=2000 >"$dir/$(basename "$pod").previous.log" 2>/dev/null
  done
  for pod in $(kubectl get pods -n flux-system -o name 2>/dev/null); do
    kubectl logs -n flux-system "$pod" --tail=2000 >"$dir/flux-$(basename "$pod").log" 2>&1
  done
  cp "$work"/*.log "$dir"/ 2>/dev/null
  return 0
}
