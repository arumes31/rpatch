#!/bin/sh
# End-to-end test: enroll a Debian host with the real installer, then check,
# patch with a busy dpkg lock, survive a control-plane restart in the middle
# of a job, and run a patch window. A container cannot reboot, so reboots are
# covered by the integration tests and the production canary, not here.
set -eu
cd "$(dirname "$0")"

ADMIN_TOKEN=$(openssl rand -hex 16)
JWT_SECRET=$(openssl rand -hex 32)
REGISTRATION_SECRET=$(openssl rand -hex 32)
COMMAND_SIGNING_KEY=$(openssl rand -base64 32)
export ADMIN_TOKEN JWT_SECRET REGISTRATION_SECRET COMMAND_SIGNING_KEY
B=http://localhost:8080

cleanup() {
  status=$?
  rm -f installer.sh
  if [ $status -ne 0 ]; then
    docker compose logs --no-color server 2>/dev/null | tail -80 || true
    docker compose exec -T agent tail -80 /var/log/rpatch-agent.log 2>/dev/null || true
  fi
  docker compose down -v >/dev/null 2>&1 || true
  exit $status
}
trap cleanup EXIT

api() { curl -fsS -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' "$@"; }
fail() { echo "FAIL: $*" >&2; exit 1; }
# JSON can hold backslash escapes, which dash's echo would expand.
# wait_for <seconds> <description> <command...>
wait_for() {
  t=$1; what=$2; shift 2
  while ! "$@" >/dev/null 2>&1; do
    t=$((t - 2)); [ $t -gt 0 ] || fail "timed out waiting for $what"
    sleep 2
  done
}
online() { [ "$(api $B/api/v1/stats | jq .online)" = 1 ]; }
start_agent() {
  docker compose exec -T -d agent sh -c 'set -a; . /etc/rpatch/agent.env; exec /usr/local/bin/rpatch-agent >>/var/log/rpatch-agent.log 2>&1'
}
# job <action> -> prints the finished job (JSON)
job() {
  id=$(api -X POST -d "{\"action\":\"$1\"}" "$B/api/v1/nodes/$NODE/action" | jq -r .job_id)
  [ -n "$id" ] && [ "$id" != null ] || fail "could not start $1"
  finished "$id"
}
finished() {
  t=600
  while :; do
    j=$(api "$B/api/v1/jobs/$1")
    case $(printf '%s\n' "$j" | jq -r .state) in ok | failed) printf '%s\n' "$j"; return ;; esac
    t=$((t - 2)); [ $t -gt 0 ] || fail "job $1 did not finish"
    sleep 2
  done
}
expect_ok() { [ "$(printf '%s\n' "$2" | jq -r .state)" = ok ] || fail "$1: $(printf '%s\n' "$2" | jq -c '{state,error}')"; echo "ok: $1"; }

echo "== start stack"
docker compose up -d --build --wait net postgres server
docker compose up -d agent
docker compose exec -T agent sh -c 'apt-get update -qq && apt-get install -y -qq curl python3-minimal procps >/dev/null'

echo "== install agent with the real installer"
api "$B/api/v1/setup?os=linux" > installer.sh
# Step 4 (service) needs systemd or OpenRC, which the container lacks.
docker compose exec -T agent sh -s < installer.sh || true
rm -f installer.sh
docker compose exec -T agent test -x /usr/local/bin/rpatch-agent || fail "installer did not install the agent"
start_agent
wait_for 60 "agent online" online
NODE=$(api $B/api/v1/nodes | jq -r '.[0].id')
echo "ok: enrolled $NODE"

echo "== check updates, host metrics"
expect_ok check_updates "$(job check_updates)"
[ "$(api $B/api/v1/nodes | jq '.[0].metrics.mem_total > 0')" = true ] || fail "no host metrics in the heartbeat"
echo "ok: metrics"

echo "== patch while another process holds the dpkg lock"
docker compose exec -T -d agent python3 -c 'import fcntl,time;f=open("/var/lib/dpkg/lock-frontend","w");fcntl.lockf(f,fcntl.LOCK_EX);time.sleep(20)'
sleep 1
started=$(date +%s)
j=$(job apply_updates)
expect_ok "patch with a busy lock" "$j"
# The lock is held for 20 s: a patch that finished earlier did not wait.
[ $(($(date +%s) - started)) -ge 15 ] || fail "apt did not wait for the lock"

echo "== control-plane restart during a job"
docker compose exec -T -d agent python3 -c 'import fcntl,time;f=open("/var/lib/dpkg/lock-frontend","w");fcntl.lockf(f,fcntl.LOCK_EX);time.sleep(15)'
sleep 1
id=$(api -X POST -d '{"action":"apply_updates"}' "$B/api/v1/nodes/$NODE/action" | jq -r .job_id)
sleep 3
docker compose restart server >/dev/null
docker compose up -d --wait server >/dev/null
expect_ok "job across a server restart" "$(finished "$id")"
wait_for 60 "agent reconnect" online

echo "== agent restart"
docker compose exec -T agent pkill -x rpatch-agent
start_agent
wait_for 60 "agent back" online
echo "ok: agent restarted"

echo "== patch window"
api -X POST "$B/api/v1/window/run" >/dev/null
# The window first gives agents 3 minutes to reconnect after the restart.
t=600
while :; do
  sched=$(api "$B/api/v1/jobs?limit=20" | jq '[.[] | select(.trigger == "schedule")]')
  if [ "$(printf '%s\n' "$sched" | jq length)" -gt 0 ] && [ "$(api $B/api/v1/window | jq .running)" = false ]; then break; fi
  t=$((t - 5)); [ $t -gt 0 ] || fail "window did not finish"
  sleep 5
done
[ "$(printf '%s\n' "$sched" | jq -r '.[0].state')" = ok ] || fail "window job: $(printf '%s\n' "$sched" | jq -c '.[0]')"
echo "ok: window"

echo "== agent --version and --status (as an unprivileged user)"
[ -n "$(docker compose exec -T agent /usr/local/bin/rpatch-agent --version)" ] || fail "--version printed nothing"
st=$(docker compose exec -T -u nobody agent /usr/local/bin/rpatch-agent --status) || fail "--status: not connected: $st"
printf '%s\n' "$st" | grep -q "Node ID: *$NODE" || fail "--status: $st"
echo "ok: --status"

echo "== uninstall and remove the host"
expect_ok "uninstall" "$(job self_destruct)"
wait_for 30 "agent files removed" docker compose exec -T agent test ! -e /usr/local/bin/rpatch-agent
api -X DELETE "$B/api/v1/nodes/$NODE" >/dev/null || fail "delete host"
[ "$(api $B/api/v1/nodes | jq length)" = 0 ] || fail "host still listed"
[ "$(api "$B/api/v1/jobs?node=$NODE" | jq '[.[] | select(.hostname != "")] | length > 3')" = true ] || fail "jobs of the deleted host lost their hostname"
echo "ok: host removed, jobs kept"

echo "== all end-to-end checks passed"
