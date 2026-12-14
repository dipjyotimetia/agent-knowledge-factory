#!/usr/bin/env bash
# End-to-end test of the Helm chart and the container image in a kind cluster.
# It needs no credential and no network beyond image pulls.
#
#   deployments/kind/e2e.sh            # create the cluster, build, install, test
#   KEEP_CLUSTER=1 deployments/kind/e2e.sh
#
# What it proves:
#   1. The image builds and the chart installs on a fresh cluster: the
#      pre-install migration job migrates, grants akf_app and creates the
#      workspace; factoryd (2 replicas) and the worker become ready.
#   2. The API works through the Service: health, readiness, authentication,
#      row-level security on the workspace read, and a gap write and read.
#   3. Logs are JSON, as the chart configures.
#   4. A second helm upgrade re-runs the migration job idempotently.
#   5. A rolling restart of factoryd drops no request (preStop, readiness,
#      maxUnavailable 0, PDB), and the worker and factoryd exit on SIGTERM
#      before their termination grace period ends.
#   6. The serverless contract (deployments/kind/serverless.yaml): PORT,
#      inline AKF_CONFIG_YAML, no Temporal, and /factoryd -healthcheck.
#
# Environment:
#   KIND, KUBECTL, HELM, DOCKER  tool paths (default: from PATH)
#   KIND_CLUSTER                 cluster name (default akf-e2e)
#   KIND_NODE_IMAGE              node image (default: kind's own)
#   SKIP_BUILD=1                 reuse an existing akf:e2e image
#   KEEP_CLUSTER=1               keep the cluster afterwards
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
KIND="${KIND:-kind}"
KUBECTL="${KUBECTL:-kubectl}"
HELM="${HELM:-helm}"
DOCKER="${DOCKER:-docker}"
CLUSTER="${KIND_CLUSTER:-akf-e2e}"
NS=akf
RELEASE=akf
IMAGE=akf:e2e
CURL_IMAGE=curlimages/curl:8.17.0
CHART="$ROOT/deployments/helm/akf"
HERE="$ROOT/deployments/kind"

log() { printf '\n==> %s\n' "$*"; }
fail() { printf '\nFAIL: %s\n' "$*" >&2; exit 1; }
k() { "$KUBECTL" --context "kind-$CLUSTER" -n "$NS" "$@"; }

created_cluster=0
dump() {
  local rc=$?
  if [ "$rc" -ne 0 ]; then
    log "diagnostics (exit $rc)"
    k get all,jobs,pdb,events -o wide || true
    k describe pods || true
    for pod in $(k get pods -o name 2>/dev/null); do
      echo "--- logs $pod"
      k logs "$pod" --all-containers --tail=200 || true
      k logs "$pod" --all-containers --previous --tail=50 2>/dev/null || true
    done
  fi
  if [ "$created_cluster" = 1 ] && [ "${KEEP_CLUSTER:-0}" != 1 ]; then
    "$KIND" delete cluster --name "$CLUSTER" || true
  fi
  exit "$rc"
}
trap dump EXIT

# --- cluster -----------------------------------------------------------------
if ! "$KIND" get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  log "create kind cluster $CLUSTER"
  args=(create cluster --name "$CLUSTER" --wait 180s)
  [ -n "${KIND_NODE_IMAGE:-}" ] && args+=(--image "$KIND_NODE_IMAGE")
  "$KIND" "${args[@]}"
  created_cluster=1
fi
"$KUBECTL" --context "kind-$CLUSTER" create namespace "$NS" --dry-run=client -o yaml \
  | "$KUBECTL" --context "kind-$CLUSTER" apply -f -

# --- image -------------------------------------------------------------------
if [ "${SKIP_BUILD:-0}" != 1 ]; then
  log "build $IMAGE"
  "$DOCKER" build -f "$ROOT/deployments/Dockerfile" --build-arg VERSION=e2e -t "$IMAGE" "$ROOT"
fi
log "load images into kind"
"$KIND" load docker-image "$IMAGE" --name "$CLUSTER"

# --- dependencies ------------------------------------------------------------
log "deploy Postgres and Temporal"
k create configmap postgres-init --from-file="$ROOT/deployments/postgres-init" \
  --dry-run=client -o yaml | k apply -f -
k apply -f "$HERE/dependencies.yaml"
for d in postgres temporal-postgres temporal; do
  k rollout status "deploy/$d" --timeout=300s
done
# A toolbox pod for in-cluster HTTP checks through the Services.
k run toolbox --image="$CURL_IMAGE" --restart=Never --dry-run=client -o yaml \
  --command -- sleep 3600 | k apply -f -
k wait pod/toolbox --for=condition=Ready --timeout=180s

# --- secrets (throwaway values) ----------------------------------------------
log "create secrets"
AGENT_TOKEN="$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
secret() { k create secret generic "$@" --dry-run=client -o yaml | k apply -f -; }
secret akf-database --from-literal=url='postgres://akf_app:akf@postgres:5432/akf?sslmode=disable'
secret akf-database-installer --from-literal=url='postgres://akf:akf@postgres:5432/akf?sslmode=disable'
secret akf-factoryd --from-literal=AKF_AGENT_TOKEN="$AGENT_TOKEN"
# The worker reads no GitHub App in this test; the Secret must still exist.
secret akf-worker --from-literal=AKF_E2E=1

# --- install -----------------------------------------------------------------
install() {
  "$HELM" --kube-context "kind-$CLUSTER" upgrade --install "$RELEASE" "$CHART" \
    -n "$NS" -f "$HERE/values-e2e.yaml" --wait --timeout 10m
}
log "helm install"
install
k rollout status deploy/akf-factoryd --timeout=300s
k rollout status deploy/akf-worker --timeout=300s

# --- API checks --------------------------------------------------------------
# http METHOD URL [TOKEN] [BODY] prints "<status> <body>".
http() {
  local method=$1 url=$2 token=${3:-} body=${4:-}
  local args=(-sS -m 10 -o /tmp/out -w '%{http_code}' -X "$method")
  [ -n "$token" ] && args+=(-H "Authorization: Bearer $token")
  [ -n "$body" ] && args+=(-H 'Content-Type: application/json' --data "$body")
  # Truncate first: a request that never connects writes no body, and the
  # previous request's body must not show up in its failure message.
  k exec toolbox -- sh -c ': >/tmp/out; curl "$@"; echo; cat /tmp/out' _ "${args[@]}" "$url"
}
# reachable URL waits until URL answers from the toolbox pod. A pod can be
# Ready before kube-proxy has programmed a Service created alongside it, and
# until then connections to the ClusterIP time out.
reachable() {
  local url=$1 i
  for i in $(seq 1 30); do
    k exec toolbox -- curl -fsS -m 2 -o /dev/null "$url" 2>/dev/null && return 0
    sleep 2
  done
  fail "$url not reachable through its Service after 60s"
}
expect() {
  local want=$1; shift
  local out status
  out="$(http "$@")"
  status="$(printf '%s' "$out" | head -n1)"
  [ "$status" = "$want" ] || fail "$1 $2: status $status, want $want: $(printf '%s' "$out" | tail -n +2)"
  printf '%s' "$out" | tail -n +2
}

API=http://akf-factoryd:8080
log "API checks"
reachable "$API/healthz"
expect 200 GET "$API/healthz" >/dev/null
expect 200 GET "$API/readyz" >/dev/null
expect 401 GET "$API/v1/workspace" >/dev/null
expect 200 GET "$API/v1/workspace" "$AGENT_TOKEN" | grep -q '"e2e"' || fail "workspace read did not name e2e"
gap="$(expect 202 POST "$API/v1/gaps" "$AGENT_TOKEN" '{
  "workspace_id": "e2e",
  "agent_run_id": "run-e2e-1",
  "task_kind": "e2e",
  "category": "missing-procedure",
  "summary": "kind end-to-end gap",
  "observed": "no procedure for the e2e check",
  "expected": "a documented procedure",
  "client_event_id": "e2e-gap-1"
}')"
gap_id="$(printf '%s' "$gap" | sed -n 's/.*"id"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
[ -n "$gap_id" ] || fail "gap answer has no id: $gap"
expect 200 GET "$API/v1/gaps/$gap_id" "$AGENT_TOKEN" >/dev/null
echo "gap $gap_id stored and read back"

log "JSON logs"
for d in akf-factoryd akf-worker; do
  logs="$(k logs "deploy/$d" --tail=200)"
  [ -n "$logs" ] || fail "$d wrote no logs"
  if printf '%s\n' "$logs" | grep -v '^{'; then
    fail "$d wrote log lines that are not JSON (above)"
  fi
done

# --- upgrade -----------------------------------------------------------------
log "helm upgrade re-runs the migration job"
install
expect 200 GET "$API/v1/workspace" "$AGENT_TOKEN" >/dev/null

# --- rollout and shutdown ----------------------------------------------------
log "rolling restart of factoryd drops no request"
k delete pod probe --ignore-not-found --wait
k run probe --image="$CURL_IMAGE" --restart=Never --command -- sh -c '
  end=$(( $(date +%s) + 75 )); ok=0; bad=0
  while [ "$(date +%s)" -lt "$end" ]; do
    if curl -fsS -m 3 -o /dev/null http://akf-factoryd:8080/readyz; then ok=$((ok+1)); else bad=$((bad+1)); fi
    sleep 0.2
  done
  echo "ok=$ok failed=$bad"
  [ "$bad" -eq 0 ]'
k wait pod/probe --for=condition=Ready --timeout=120s
k rollout restart deploy/akf-factoryd
k rollout status deploy/akf-factoryd --timeout=300s
k wait pod/probe --for=jsonpath='{.status.phase}'=Succeeded --timeout=180s \
  || fail "requests failed during the rollout: $(k logs probe)"
k logs probe

# graceful POD GRACE: the pod must be gone before its grace period ends, so it
# exited on SIGTERM rather than SIGKILL.
graceful() {
  local pod=$1 grace=$2 start elapsed
  start=$(date +%s)
  k delete "$pod" --wait --timeout=$((grace + 30))s
  elapsed=$(( $(date +%s) - start ))
  echo "$pod stopped in ${elapsed}s (grace ${grace}s)"
  [ "$elapsed" -lt "$grace" ] || fail "$pod did not stop before its ${grace}s grace period"
}
log "SIGTERM shutdown"
graceful "$(k get pod -l app.kubernetes.io/component=worker -o name | head -n1)" \
  "$(k get deploy akf-worker -o jsonpath='{.spec.template.spec.terminationGracePeriodSeconds}')"
graceful "$(k get pod -l app.kubernetes.io/component=factoryd -o name | head -n1)" \
  "$(k get deploy akf-factoryd -o jsonpath='{.spec.template.spec.terminationGracePeriodSeconds}')"
k rollout status deploy/akf-worker --timeout=300s
k rollout status deploy/akf-factoryd --timeout=300s

# Restart the actual worker while Temporal has no endpoints. Kubernetes
# readiness must stay false for curation, but publication must reach ready.
log "cold-start publication without Temporal"
k scale deployment temporal --replicas=0
k wait --for=delete pod -l app=temporal --timeout=90s
old_worker="$(k get pod -l app.kubernetes.io/component=worker -o name)"
k rollout restart deployment akf-worker
k wait --for=delete "$old_worker" --timeout=120s
for i in $(seq 1 60); do
  worker_ip="$(k get pods -l app.kubernetes.io/component=worker     --field-selector=status.phase=Running -o jsonpath='{.items[*].status.podIP}')"
  if [ -n "$worker_ip" ] && [[ "$worker_ip" != *" "* ]]; then
    status="$(http GET "http://$worker_ip:8081/readyz/publication" 2>/dev/null | head -n1 || true)"
    [ "$status" != 200 ] || break
  fi
  sleep 2
done
[ "${status:-}" = 200 ] || fail "publication never became ready during Temporal outage"
expect 503 GET "http://$worker_ip:8081/readyz" >/dev/null
expect 200 GET "$API/readyz" >/dev/null
k scale deployment temporal --replicas=1
k rollout status deployment temporal --timeout=300s
k rollout status deployment akf-worker --timeout=300s

# --- serverless contract -----------------------------------------------------
log "serverless contract: PORT, AKF_CONFIG_YAML, -healthcheck"
k delete pod akf-serverless --ignore-not-found --wait
k apply -f "$HERE/serverless.yaml"
k wait pod/akf-serverless --for=condition=Ready --timeout=180s
SVL=http://akf-serverless
reachable "$SVL/healthz"
expect 200 GET "$SVL/healthz" >/dev/null
expect 200 GET "$SVL/readyz" >/dev/null
expect 401 GET "$SVL/v1/workspace" >/dev/null
expect 200 GET "$SVL/v1/workspace" "$AGENT_TOKEN" >/dev/null
graceful pod/akf-serverless 10

log "PASS"
