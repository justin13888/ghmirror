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

# ops_answers: one new connection to the ops Service got its answer.
ops_answers() { [ "$(ops /healthz)" = ok ]; }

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

# check_image <image> <version>: the image by itself, before any cluster
# sees it: who it runs as, that its root can be read-only, its init process,
# and that exit codes come through.
check_image() {
  step "the image runs as 65532 on a read-only root, behind tini"
  local image="$1" version="$2" out status
  out="$("$CONTAINER_ENGINE" run --rm --read-only "$image" version)"
  [ "$out" = "ghmirror $version" ] || fail "'$image version' printed '$out', want 'ghmirror $version'"
  status=0
  "$CONTAINER_ENGINE" run --rm --read-only "$image" no-such-command >/dev/null 2>&1 || status=$?
  [ "$status" = 2 ] || fail "a usage error exited $status through the entrypoint, want 2"
  out="$("$CONTAINER_ENGINE" run --rm --read-only --entrypoint /sbin/tini "$image" -- sh -c 'id -u; id -g; cat /proc/1/comm; touch /probe 2>/dev/null || echo read-only; git --version')"
  case "$out" in
    "65532"$'\n'"65532"$'\n'"tini"$'\n'"read-only"$'\n'"git version "*) ;;
    *) fail "inside the image: '$out', want UID 65532, GID 65532, PID 1 tini, a read-only root and git" ;;
  esac
  out="$("$CONTAINER_ENGINE" inspect --format '{{json .Config.Entrypoint}} {{index .Config.Labels "org.opencontainers.image.licenses"}} {{.Config.User}}' "$image")"
  [ "$out" = '["/sbin/tini","--","/usr/local/bin/ghmirror"] AGPL-3.0-only 65532:65532' ] || fail "image configuration: $out"
}

check_flux_ready() {
  step "wait for the OCIRepository, the HelmRelease and the pod"
  k wait ocirepository/ghmirror --for=condition=Ready --timeout=180s
  # The README's `semver: "0.x"` selected the chart the test pushed.
  local revision
  revision="$(k get ocirepository ghmirror -o jsonpath='{.status.artifact.revision}')"
  case "$revision" in 0.1.0@*) ;; *) fail "the OCIRepository resolved '$revision', want 0.1.0@<digest>" ;; esac
  [ "$(k get ocirepository ghmirror -o jsonpath='{.spec.ref.semver}')" = 0.x ] || fail "the OCIRepository does not use the README's semver selector"
  k wait helmrelease/ghmirror --for=condition=Ready --timeout=600s
  k rollout status statefulset/ghmirror --timeout=300s
  k wait pod/ghmirror-0 --for=condition=Ready --timeout=120s
  [ "$(k get statefulset ghmirror -o jsonpath='{.spec.replicas}')" = 1 ] || fail "the StatefulSet does not have exactly one replica"
  # Ready is the kubelet's own probe; it does not promise that another pod can
  # connect through the Service yet. On CI that first connection has hung for
  # all of its 10 seconds while the pod was healthy, so new ones get a minute.
  # The first is made outside wait_until, which would hide its error.
  if ! ops_answers; then
    echo "e2e:k8s: the first request to the ops Service failed; trying again for 60s" >&2
    wait_until 60 "/healthz on the ops Service to answer ok" ops_answers
  fi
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

# SIGTERM to PID 1 (tini) must reach ghmirror, which shuts down cleanly, and
# its exit code must be the container's.
check_sigterm_through_init() {
  step "SIGTERM reaches ghmirror through the init process and it exits 0"
  [ "$(k exec ghmirror-0 -- cat /proc/1/comm)" = tini ] || fail "PID 1 in the pod is not tini"
  k exec ghmirror-0 -- kill -TERM 1
  restarted() {
    [ "$(k get pod ghmirror-0 -o jsonpath='{.status.containerStatuses[0].restartCount}')" = 1 ] && pod_ready
  }
  wait_until 180 "the container to restart after SIGTERM" restarted
  local code
  code="$(k get pod ghmirror-0 -o jsonpath='{.status.containerStatuses[0].lastState.terminated.exitCode}')"
  [ "$code" = 0 ] || fail "ghmirror exited $code after SIGTERM, want 0"
  wait_until 180 "a completed sync cycle after the SIGTERM restart" completed_cycle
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
  step "a changed value and a larger volume reconcile through Flux on the same claim"
  local claim before
  claim="$(pvc_uid)"
  before="$(k get helmrelease ghmirror -o jsonpath='{.status.history[0].version}')"
  # k3s's local-path volumes are directories nothing resizes, so this proves
  # that the larger request reaches the claim, not that a filesystem grew.
  kubectl patch storageclass local-path --type merge -p '{"allowVolumeExpansion":true}'
  k patch helmrelease ghmirror --type merge -p '{"spec":{"values":{"logLevel":"debug","persistence":{"size":"2Gi"}}}}'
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
  local size
  size="$(k get pvc data-ghmirror-0 -o jsonpath='{.spec.resources.requests.storage}')"
  [ "$size" = 2Gi ] || fail "the claim requests '$size' after persistence.size was raised, want 2Gi"
  k exec ghmirror-0 -- test -e /data/.e2e-marker || fail "the data volume lost its content in the upgrade"
  wait_until 180 "a completed sync cycle after the upgrade" completed_cycle
  expect_metric 'ghmirror_repos{status="ok"}' '==' 2
}

# A reader's path, from outside the cluster: sign in through the OIDC
# provider, mint a clone credential, clone through the http Service, and get
# a push refused.
check_public_server() {
  step "sign in, mint a clone credential, clone through the http Service, and get a push refused"
  k port-forward service/ghmirror 18080:8080 >"$work/port-forward-http.log" 2>&1 &
  k port-forward service/fakes 18083:8083 >"$work/port-forward-oidc.log" 2>&1 &
  wait_until 60 "the port-forward to the http Service" curl -s -o /dev/null http://127.0.0.1:18080/
  wait_until 60 "the port-forward to the OIDC provider" curl -sf -o /dev/null http://127.0.0.1:18083/.well-known/openid-configuration

  local cred head url
  cred="$(go run ./test/e2e/signin/cmd -public http://127.0.0.1:18080 \
    -resolve "fakes.$ns.svc.cluster.local:8083=127.0.0.1:18083")" || fail "sign-in through the OIDC provider failed"
  case "$cred" in ghm_*) ;; *) fail "no clone credential was minted: '$cred'" ;; esac
  url="http://git:$cred@127.0.0.1:18080"
  export GIT_TERMINAL_PROMPT=0 GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1

  git clone --quiet "$url/acme/app.git" "$work/clone" || fail "git clone through the http Service failed"
  head="$(git -C "$work/clone" rev-parse HEAD)"
  [ "$head" = "$(mirror_rev 10)" ] || fail "the clone is at $head, the mirror at $(mirror_rev 10)"
  if git clone --quiet "http://127.0.0.1:18080/acme/app.git" "$work/anonymous" 2>/dev/null; then
    fail "a clone without a credential succeeded"
  fi
  if git clone --quiet "http://git:ghm_wrong.credential@127.0.0.1:18080/acme/app.git" "$work/wrong" 2>/dev/null; then
    fail "a clone with a wrong credential succeeded"
  fi
  if git clone --quiet "$url/acme/secret-plans.git" "$work/excluded" 2>/dev/null; then
    fail "the excluded repository can be cloned"
  fi
  if git -C "$work/clone" push origin HEAD:refs/heads/e2e-push >"$work/push.log" 2>&1; then
    fail "a push was accepted"
  fi
  grep -q 403 "$work/push.log" || fail "the push was not refused with 403: $(cat "$work/push.log")"
  [ "$(mirror_rev 10)" = "$head" ] || fail "the refused push changed the mirror"
  expect_metric 'ghmirror_upload_pack_requests_total{outcome="ok"}' '>=' 1
}

# The commands README.md has a Kubernetes user run in the pod, as written
# there: only the repository and the example time are filled in.
check_readme_commands() {
  step "run the README's kubectl commands in the pod"
  local at line count=0
  at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  while IFS= read -r line; do
    count=$((count + 1))
    line="$(printf '%s' "$line" | sed -E -e 's|<owner>/<repo>|acme/app|g' -e "s|[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:]{8}Z|$at|g")"
    (cd "$work" && bash -c "$line" </dev/null >"readme-$count.out" 2>"readme-$count.log") ||
      fail "the README's command failed: $line: $(cat "$work/readme-$count.log" "$work/readme-$count.out")"
  done < <(grep -E '^kubectl -n ghmirror exec ghmirror-0 -- ghmirror ' README.md)
  [ "$count" = 3 ] || fail "README.md has $count 'kubectl -n ghmirror exec ghmirror-0 -- ghmirror' commands, want check, refs-at and export"
  grep -q 'mirror acme/app$' "$work/readme-1.out" || fail "'ghmirror check' in the pod does not list acme/app: $(cat "$work/readme-1.out")"
  grep -q 'skip acme/secret-plans ' "$work/readme-1.out" || fail "'ghmirror check' in the pod does not say why acme/secret-plans is skipped"
  grep -q "^$(mirror_rev 10) refs/heads/main$" "$work/readme-2.out" || fail "'ghmirror refs-at' in the pod: $(cat "$work/readme-2.out")"
  git clone --quiet "$work/repo.bundle" "$work/from-bundle" || fail "the bundle 'ghmirror export' wrote in the pod does not clone"
  [ "$(git -C "$work/from-bundle" rev-parse refs/remotes/origin/main)" = "$(mirror_rev 10)" ] || fail "the exported bundle is not at the mirror's main"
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
