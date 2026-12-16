#!/bin/bash
#
# Tests that changes to the host's AWS credentials take effect, without having
# to restart the service. It uses made-up credentials and doesn't call AWS.
#

set -euo pipefail

TEST_AWS_DIR=$(mktemp -d)
export TEST_AWS_DIR
export COMPOSE_FILE="compose.refresh.yml"

cleanup() {
  local status=$?
  if [[ ${status} -ne 0 ]]; then
    docker compose logs metadock || true
  fi
  docker compose down --volumes --timeout 2 || true
  rm -rf "${TEST_AWS_DIR}"
  exit "${status}"
}
trap cleanup EXIT

topic() {
  echo
  echo "--> $*"
}

fail() {
  echo "FAILED: $*" >&2
  exit 1
}

# replaces the file atomically, as the AWS CLI and editors do
write_credentials() {
  cat > "${TEST_AWS_DIR}/credentials.tmp" <<EOF
[default]
aws_access_key_id = $1
aws_secret_access_key = secret-$1
aws_session_token = session-$1
EOF
  mv "${TEST_AWS_DIR}/credentials.tmp" "${TEST_AWS_DIR}/credentials"
}

# uses the AWS CLI (botocore) with its default timeout of 1s and single attempt
current_key() {
  docker compose exec -T test aws configure export-credentials --format env-no-export 2> /dev/null \
    | sed -n 's/^AWS_ACCESS_KEY_ID=//p' || true
}

health_status() {
  docker compose exec -T test curl -s -o /dev/null -w '%{http_code}' http://metadock/health/ || true
}

expect_key() {
  local deadline=$((SECONDS + 5)) key
  while true; do
    key=$(current_key)
    [[ "${key}" == "$1" ]] && break
    [[ ${SECONDS} -lt ${deadline} ]] || fail "expected key '$1', got '${key}'"
    sleep 0.2
  done
  echo "Got ${key}"
}

started_at() {
  docker inspect --format '{{.Id}} {{.State.StartedAt}} {{.RestartCount}}' "$(docker compose ps -q metadock)"
}

topic "Starts without credentials"
docker compose up --force-recreate --detach
STARTED_AT=$(started_at)
for _ in {1..20}; do
  STATUS=$(health_status)
  [[ "${STATUS}" == "503" ]] && break
  sleep 0.5
done
[[ "${STATUS}" == "503" ]] || fail "expected health status 503, got '${STATUS}'"
KEY=$(current_key)
[[ -z "${KEY}" ]] || fail "unexpected key '${KEY}'"
echo "Service is running, and is unhealthy"

topic "Credentials are created"
write_credentials AKIAFIRST
expect_key AKIAFIRST

topic "Becomes healthy"
docker compose up --no-recreate --detach --wait --wait-timeout 60 metadock

topic "Credentials are replaced"
write_credentials AKIASECOND
expect_key AKIASECOND

topic "AWS CLI succeeds consistently"
for _ in {1..10}; do
  KEY=$(current_key)
  [[ "${KEY}" == "AKIASECOND" ]] || fail "got '${KEY}'"
done
echo "10 of 10 succeeded"

topic "Service wasn't restarted"
[[ "$(started_at)" == "${STARTED_AT}" ]] || fail "service was restarted"

echo
echo "All passed"
