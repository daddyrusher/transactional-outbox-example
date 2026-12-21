#!/usr/bin/env bash
# Deploys everything to a new kind cluster, places orders while pods are being
# replaced, and checks that each one arrives. Uses its own kubeconfig, so it
# cannot touch any other cluster.
set -euo pipefail
cd "$(dirname "$0")/../.."

cluster=outbox-smoke
kind=(go run sigs.k8s.io/kind@v0.33.0)
work=$(mktemp -d)
export KUBECONFIG=$work/kubeconfig
infra_images=(postgres:18.7-alpine apache/kafka:4.4.0 ghcr.io/navikt/mock-oauth2-server:8.1.0)

cleanup() {
  status=$?
  if [[ $status -ne 0 ]]; then
    kubectl get pods -A || true
    kubectl logs -n orders -l app=order-service --tail 20 --prefix || true
    kubectl logs -n orders -l app=order-processor --tail 20 --prefix || true
  fi
  # shellcheck disable=SC2046
  kill $(jobs -p) 2>/dev/null || true
  "${kind[@]}" delete cluster --name "$cluster" --kubeconfig "$KUBECONFIG" || true
  rm -rf "$work"
  exit "$status"
}
trap cleanup EXIT

echo "--- images"
docker build -q --build-arg PROGRAM=order-service -t order-service:local .
docker build -q --build-arg PROGRAM=order-processor -t order-processor:local .
for image in "${infra_images[@]}"; do docker image inspect "$image" >/dev/null 2>&1 || docker pull -q "$image" & done
wait

echo "--- cluster"
"${kind[@]}" create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" --wait 120s
for image in order-service:local order-processor:local "${infra_images[@]}"; do
  docker save "$image" | docker exec -i "$cluster-control-plane" ctr --namespace=k8s.io images import - >/dev/null
done

echo "--- dependencies"
kubectl apply -f deploy/k8s/overlays/local/infra.yaml
kubectl create configmap postgres-init -n infra --from-file=deploy/postgres/init.sql
for name in order-service order-processor; do
  db=orders; [[ $name == order-processor ]] && db=processor
  for secret in "$name" "$name-migrate"; do
    kubectl create secret generic "$secret" -n orders \
      --from-literal=DATABASE_URL="postgres://demo:demo@postgres.infra:5432/$db?sslmode=disable"
  done
done
kubectl wait -n infra --for=condition=Ready pod --all --timeout=120s
for topic in orders orders.dlq; do
  kubectl exec -n infra kafka -- /opt/kafka/bin/kafka-topics.sh --bootstrap-server kafka.infra:9092 --create --topic "$topic" --partitions 3
done

echo "--- programs"
kubectl apply -k deploy/k8s/overlays/local/migrate
kubectl wait -n orders --for=condition=Complete job --all --timeout=90s
kubectl apply -k deploy/k8s/overlays/local
kubectl rollout status -n orders deployment/order-service --timeout=120s
kubectl rollout status -n orders deployment/order-processor --timeout=120s

echo "--- orders during a rolling restart"
kubectl port-forward -n infra svc/oidc 18082:8080 >/dev/null &
token=$(curl -sf --retry 20 --retry-connrefused --retry-delay 1 localhost:18082/default/token -u alice:any \
  -d grant_type=client_credentials -d scope=orders | tr -d '\n' | sed 's/.*"access_token"[^"]*"\([^"]*\)".*/\1/')
# A client inside the cluster: port-forward would stick to one pod.
kubectl rollout restart -n orders deployment/order-service deployment/order-processor
kubectl exec -i -n infra postgres -- sh -s "$token" <<'SH'
i=0
while [ $i -lt 100 ]; do
  i=$((i + 1))
  wget -q -O /dev/null -T 5 --header "Authorization: Bearer $1" --header "Idempotency-Key: smoke-$i" \
    --post-data '{"total_cents":100}' http://order-service.orders/orders || { echo "order $i was not accepted"; exit 1; }
  sleep 0.2
done
SH
kubectl rollout status -n orders deployment/order-service --timeout=180s
kubectl rollout status -n orders deployment/order-processor --timeout=180s

arrived=0
for _ in $(seq 60); do
  arrived=$(kubectl exec -n infra postgres -- psql -U demo -d processor -Atc 'SELECT count(*) FROM order_view')
  [[ $arrived == 100 ]] && break
  sleep 1
done
counted=$(kubectl exec -n infra postgres -- psql -U demo -d processor -Atc "SELECT events FROM order_stats WHERE event_type = 'OrderCreated'")
echo "accepted 100, arrived $arrived, counted $counted"
[[ $arrived == 100 && $counted == 100 ]]
