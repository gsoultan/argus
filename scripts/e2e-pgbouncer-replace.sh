#!/bin/sh
# Replace PgBouncer end to end under real systemd, in a throwaway container:
# Ubuntu's Postgres on 5432, its PgBouncer on 6432 sending "*" there, the
# package's own /etc/argus (0750, as servers installed before 0751 have it),
# and the test run inside argus-agent.service's sandbox. Unit tests run the
# proxy in-process as root and cannot see what this does.
#
#   scripts/e2e-pgbouncer-replace.sh        # needs docker with --privileged
#   scripts/e2e-pgbouncer-replace.sh full   # Postgres at max_connections,
#                                           # every slot held by PgBouncer
set -eu
full=${1:-}
# BASE picks the distribution: Ubuntu 24.04 has PgBouncer 1.22, 25.10 has
# 1.24, whose SIGTERM and systemd notifications differ.
base=${BASE:-ubuntu:24.04}
image=argus-e2e-pgb-$(echo "$base" | tr ':.' '--')
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'docker rm -f argus-e2e-pgb >/dev/null 2>&1 || true; rm -rf "$work"' EXIT

cat >"$work/Dockerfile" <<EOF
FROM $base
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update -qq && apt-get install -y -qq systemd systemd-sysv postgresql pgbouncer postgresql-client dbus >/dev/null && apt-get clean
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
EOF
docker image inspect "$image" >/dev/null 2>&1 || docker build -q -t "$image" "$work" >/dev/null

CGO_ENABLED=0 go build -o "$work/argus-agent" ./cmd/argus-agent
CGO_ENABLED=0 go test -c -o "$work/agent.test" ./internal/agent/

# The test, as a transient unit with argus-agent.service's sandbox.
{
	echo '#!/bin/sh'
	printf 'exec systemd-run --wait --pipe --quiet --collect --unit=argus-e2e '
	printf -- '--setenv=ARGUS_E2E_PGBOUNCER=/etc/pgbouncer/pgbouncer.ini "--setenv=ARGUS_E2E_DATABASES=Athena_etl_db shop" --setenv=ARGUS_E2E_FULL=%s ' "$full"
	awk '/^\[Service\]/{s=1;next} /^\[/{s=0} s && /^[A-Z]/ && !/^(Type|ExecStart|Restart|RestartSec|TimeoutStopSec|EnvironmentFile|RuntimeDirectoryPreserve)=/ {printf "\"--property=%s\" ", $0}' packaging/systemd/argus-agent.service
	echo '/usr/local/bin/agent.test -test.run "^TestReplacePgBouncerOnARealServer$" -test.v -test.count=1'
} >"$work/run-e2e.sh"

docker run -d --name argus-e2e-pgb --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw \
	--tmpfs /run --tmpfs /run/lock "$image" >/dev/null
until docker exec argus-e2e-pgb systemctl is-system-running --wait >/dev/null 2>&1; do sleep 1; done
docker cp "$work/argus-agent" argus-e2e-pgb:/usr/bin/argus-agent
docker cp "$work/agent.test" argus-e2e-pgb:/usr/local/bin/agent.test
docker cp "$work/run-e2e.sh" argus-e2e-pgb:/usr/local/bin/run-e2e.sh
docker cp packaging/scripts/postinstall.sh argus-e2e-pgb:/usr/local/share/postinstall.sh

docker exec argus-e2e-pgb sh -eu -c '
# A host shares its mounts; docker'"'"'s --tmpfs /run does not, which hides
# every unit'"'"'s LoadCredential.
mount --make-rshared /
sh /usr/local/share/postinstall.sh >/dev/null
chmod 0750 /etc/argus
mkdir -p /var/lib/argus
chmod +x /usr/local/bin/run-e2e.sh
su postgres -c "psql -q -c \"CREATE ROLE app LOGIN PASSWORD '"'"'apppw'"'"'\" -c \"CREATE DATABASE \\\"Athena_etl_db\\\" OWNER app\" -c \"CREATE DATABASE shop OWNER app\""
v=$(su postgres -c "psql -tAc \"SELECT rolpassword FROM pg_authid WHERE rolname = '"'"'app'"'"'\"")
printf "\"app\" \"%s\"\n" "$v" >/etc/pgbouncer/userlist.txt
chown postgres:postgres /etc/pgbouncer/userlist.txt
chmod 0640 /etc/pgbouncer/userlist.txt
sed -i "s/^\[databases\]/[databases]\n* = host=127.0.0.1 port=5432/; s/^auth_type = md5/auth_type = scram-sha-256/" /etc/pgbouncer/pgbouncer.ini
systemctl restart pgbouncer
if [ -n "'"$full"'" ]; then
	# 9 connections for anyone but a superuser.
	su postgres -c "psql -q -c \"ALTER SYSTEM SET max_connections = 12\" -c \"ALTER SYSTEM SET superuser_reserved_connections = 3\""
	systemctl restart postgresql
	# Nine clients each idle in a transaction through PgBouncer: its server
	# connections take every slot that is not a superuser'"'"'s, and close
	# when PgBouncer stops, as a busy PgBouncer'"'"'s do.
	for i in 1 2 3 4 5 6 7 8 9; do
		(echo "BEGIN; SELECT 1;"; sleep 3600) | PGPASSWORD=apppw setsid psql -q -h 127.0.0.1 -p 6432 -U app -d shop >/dev/null 2>&1 &
	done
	sleep 3
	if PGPASSWORD=apppw psql -h 127.0.0.1 -p 5432 -U app -d shop -tAc "select 1" >/dev/null 2>&1; then
		echo "Postgres is not full" >&2; exit 1
	fi
fi
/usr/local/bin/run-e2e.sh'
