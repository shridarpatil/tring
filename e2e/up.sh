#!/bin/sh
# Bring up the real Tring stack for the e2e tests: tring (api + gateway roles,
# in one container unless E2E_SPLIT is set)
# and FreeSWITCH built from this checkout, plus Postgres and Redis. Writes .env on first run
# (kept on re-runs, so the bootstrap admin's password stays valid) and the
# test's settings to .e2e.env (sourced locally; appended to $GITHUB_ENV in CI).
#
#   e2e/up.sh                       build and start
#   E2E_SKIP_BUILD=1 e2e/up.sh      start images already built (CI builds them
#                                   with the GHA cache first)
#   E2E_SPLIT=1 e2e/up.sh           run the api and the gateway as two
#                                   containers (tring, tring-gateway), as
#                                   docker-compose.yml ships them, so the
#                                   inbound queue tests can stop the gateway
#                                   alone. The gateway gets no sounds folder
#                                   from the api: it plays from the database.
#                                   The park limit is 20 s here, and
#                                   webhooks may go to loopback (the tests'
#                                   own receiver).
#
# Browsers (the tests' fake agents) reach /rtc on the api, which relays it to
# the gateway: TRING_GATEWAY_PUBLIC_URL is the api's URL, set in the compose
# override too so a .env written before the relay still goes through it.
#
# Ports default to the stock ones. On a box where they're taken:
#   TRING_E2E_API_PORT (8085), TRING_E2E_REDIS_PORT (6379).
# Without TRING_E2E_DSN the stack uses .env's TRING_DSN: it applies the
# migrations to that database and creates the tests' tenants, calls and trunks
# in it. On a developer machine that is their own dev database (the compose
# Postgres, tring-db, that a local `make run` also uses). Set TRING_E2E_DSN to
# point the api and the gateway at another database instead, so the tests'
# data and migrations stay out of the developer's own.
set -eu
cd "$(dirname "$0")/.."

API_PORT=${TRING_E2E_API_PORT:-8085}
REDIS_PORT=${TRING_E2E_REDIS_PORT:-6379}
# An environment line for the tring services' overrides (blank when unset).
dsn_env=
if [ -n "${TRING_E2E_DSN:-}" ]; then
	dsn_env="      TRING_DSN: \"$TRING_E2E_DSN\""
fi
export TRING_TAG=${TRING_TAG:-e2e} # never clobber locally pulled :develop images

if [ ! -f .env ]; then
	rand() { od -An -tx1 -N24 /dev/urandom | tr -d ' \n'; }
	key32() { od -An -tx1 -N32 /dev/urandom | tr -d ' \n'; }
	sed -e "s|^TRING_JWT_SECRET=.*|TRING_JWT_SECRET=$(rand)$(rand)|" \
		-e "s|^TRING_SECRETS_KEY=.*|TRING_SECRETS_KEY=$(key32)|" \
		-e "s|^TRING_ESL_PASSWORD=.*|TRING_ESL_PASSWORD=$(rand)|" \
		-e "s|^TRING_REDIS_PASSWORD=.*|TRING_REDIS_PASSWORD=$(rand)|" \
		-e "s|^TRING_ADMIN_PASSWORD=.*|TRING_ADMIN_PASSWORD=$(rand)|" \
		-e "s|^TRING_REDIS_ADDR=.*|TRING_REDIS_ADDR=127.0.0.1:$REDIS_PORT|" \
		-e "s|^TRING_GATEWAY_PUBLIC_URL=.*|TRING_GATEWAY_PUBLIC_URL=http://127.0.0.1:$API_PORT|" \
		.env.example >.env
	cat >>.env <<EOF

# --- e2e (e2e/up.sh) ---
TRING_API_ADDR=:$API_PORT
TRING_FSPLUG_ENABLED=true
TRING_FSPLUG_SIP_ADVERTISE=127.0.0.1
TRING_INTERNAL_IP=127.0.0.1
TRING_API_UID=$(id -u)
TRING_API_GID=$(id -g)
EOF
	chmod 600 .env
fi
get() { sed -n "s/^$1=//p" .env | tail -n 1; }

PARK_SECONDS=20
services="postgres redis freeswitch tring"
: >.e2e.compose.yml
echo "services:" >>.e2e.compose.yml
if [ "$REDIS_PORT" != 6379 ]; then
	cat >>.e2e.compose.yml <<EOF
  redis:
    ports: !override
      - "127.0.0.1:$REDIS_PORT:6379"
EOF
fi
if [ -n "${E2E_SPLIT:-}" ]; then
	services="$services tring-gateway"
	gw_uid=$(get TRING_API_UID)
	gw_uid=${gw_uid:-1000}
	gw_gid=$(get TRING_API_GID)
	gw_gid=${gw_gid:-1000}
	cat >>.e2e.compose.yml <<EOF
  freeswitch:
    environment:
      TRING_PARK_SECONDS: "$PARK_SECONDS"
  tring:
    environment:
      TRING_OUTBOUND_ALLOW_CIDRS: 127.0.0.0/8
      TRING_GATEWAY_PUBLIC_URL: http://127.0.0.1:$API_PORT
$dsn_env
  tring-gateway:
    stop_grace_period: 40s
    environment:
      TRING_OUTBOUND_ALLOW_CIDRS: 127.0.0.0/8
      TRING_GATEWAY_DRAIN_SECONDS: "5"
$dsn_env
    # No sounds folder shared with the api, as on a gateway box of its own:
    # an empty one, which the gateway fills from the database as it plays.
    volumes: !override
      - ./recordings:/var/lib/tring/recordings
    tmpfs:
      - /var/lib/tring/sounds:uid=$gw_uid,gid=$gw_gid,mode=0750
EOF
else
	# Both roles in the tring container (no role flag), as before the compose
	# file split them: a gateway container left from a split run would fight
	# it for the ports.
	docker rm -f tring-gateway >/dev/null 2>&1 || true
	cat >>.e2e.compose.yml <<EOF
  tring:
    command: !reset []
    stop_grace_period: 345s
    environment:
      TRING_GATEWAY_PUBLIC_URL: http://127.0.0.1:$API_PORT
$dsn_env
EOF
fi
compose="docker compose -f docker-compose.yml -f .e2e.compose.yml"

if [ -z "${E2E_SKIP_BUILD:-}" ]; then
	$compose build tring freeswitch
fi
$compose up -d $services

# wait <what> <seconds> <command...>: poll until the command succeeds.
wait_for() {
	what=$1 secs=$2
	shift 2
	end=$(($(date +%s) + secs))
	until "$@" >/dev/null 2>&1; do
		if [ "$(date +%s)" -ge "$end" ]; then
			echo "e2e/up.sh: timed out after ${secs}s waiting for $what" >&2
			$compose logs --tail=50 tring tring-gateway freeswitch >&2 || true
			exit 1
		fi
		sleep 1
	done
	echo "e2e/up.sh: $what ready"
}
esl_pw=$(get TRING_ESL_PASSWORD)
fs_cli() { docker exec tring-fs fs_cli -p "$esl_pw" -x "$1"; }
wait_for api 120 curl -sf "http://127.0.0.1:$API_PORT/healthz"
wait_for gateway 60 curl -sf http://127.0.0.1:8087/healthz
wait_for freeswitch 120 sh -c "docker exec tring-fs fs_cli -p '$esl_pw' -x status | grep -q '^UP'"

trunk_ip=$(fs_cli 'global_getvar tring_trunk_ip' | tr -d '\r\n')
ext_port=$(fs_cli 'global_getvar external_sip_port' | tr -d '\r\n')
cat >.e2e.env <<EOF
export TRING_E2E=1
export TRING_E2E_API_PORT=$API_PORT
export TRING_E2E_ADMIN_EMAIL=$(get TRING_ADMIN_EMAIL)
export TRING_E2E_ADMIN_PASSWORD=$(get TRING_ADMIN_PASSWORD)
export TRING_E2E_TRUNK_IP=$trunk_ip
export TRING_E2E_FS_EXTERNAL=$trunk_ip:$ext_port
EOF
if [ -n "${E2E_SPLIT:-}" ]; then
	cat >>.e2e.env <<EOF
export TRING_E2E_GATEWAY_CONTAINER=tring-gateway
export TRING_E2E_PARK_SECONDS=$PARK_SECONDS
EOF
fi
if [ -n "${GITHUB_ENV:-}" ]; then
	sed 's/^export //' .e2e.env >>"$GITHUB_ENV"
fi
echo "e2e/up.sh: stack up; settings in .e2e.env"
