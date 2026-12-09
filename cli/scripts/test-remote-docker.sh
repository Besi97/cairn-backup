#!/usr/bin/env bash
# Dedicated CI runner only: starts two temporary SSH servers and grants one
# ephemeral key Docker access. Docker access is equivalent to root on the host.
set -euo pipefail
umask 077
base=$(mktemp -d "${RUNNER_TEMP:-/tmp}/cairn-remote.XXXXXXXX")
chmod 755 "$base"
cleanup() {
  status=$?
  if (( status != 0 )); then
    for log in "$base"/sshd-*.log; do
      if [[ -f $log ]]; then sudo cat "$log"; fi
    done
  fi
  for pidfile in "$base"/sshd-*.pid; do
    if [[ -f $pidfile ]]; then sudo kill "$(sudo cat "$pidfile")" || true; fi
  done
  rm -rf "$base"
}
trap cleanup EXIT
user=$(id -un)
gateway=$(docker network inspect bridge --format '{{(index .IPAM.Config 0).Gateway}}')
mkdir -p "$base"/{bin,docker,keys,security,cache,init-security,init-cache,repo}
sudo mkdir -p /run/sshd
for key in docker-host borg-host docker-client borg-client wrong-host; do
  ssh-keygen -q -t ed25519 -N '' -f "$base/$key"
done
cp "$base/docker-client.pub" "$base/docker-authorized"
cp "$base/borg-client.pub" "$base/borg-authorized"
# Distinct high ports; the Borg listener is reachable from the helper's bridge.
read -r docker_port borg_port < <(python3 -c 'import socket
s = [socket.socket(), socket.socket()]
for x in s: x.bind(("0.0.0.0", 0))
print(*(x.getsockname()[1] for x in s))')
for service in docker borg; do
  port=$docker_port
  address=127.0.0.1
  if [[ $service == borg ]]; then port=$borg_port; address=0.0.0.0; fi
  cat > "$base/sshd-$service.conf" <<EOF
Port $port
ListenAddress $address
HostKey $base/$service-host
PidFile $base/sshd-$service.pid
AuthorizedKeysFile $base/$service-authorized
StrictModes no
PasswordAuthentication no
KbdInteractiveAuthentication no
PubkeyAuthentication yes
UsePAM yes
AllowUsers $user
LogLevel ERROR
EOF
  sudo /usr/sbin/sshd -t -f "$base/sshd-$service.conf"
  sudo /usr/sbin/sshd -f "$base/sshd-$service.conf" -E "$base/sshd-$service.log"
done
printf '[127.0.0.1]:%s %s\n' "$docker_port" "$(cat "$base/docker-host.pub")" > "$base/docker-known"
printf '[%s]:%s %s\n' "$gateway" "$borg_port" "$(cat "$base/borg-host.pub")" > "$base/borg-known"
printf '[%s]:%s %s\n' "$gateway" "$borg_port" "$(cat "$base/wrong-host.pub")" > "$base/borg-wrong"
cat > "$base/ssh-config" <<EOF
Host *
  IdentityFile $base/docker-client
  IdentitiesOnly yes
  UserKnownHostsFile $base/docker-known
  GlobalKnownHostsFile /dev/null
  StrictHostKeyChecking yes
  BatchMode yes
EOF
real_ssh=$(command -v ssh)
cat > "$base/bin/ssh" <<EOF
#!/bin/sh
exec "$real_ssh" -F "$base/ssh-config" "\$@"
EOF
chmod 700 "$base/bin/ssh"
export PATH="$base/bin:$PATH" DOCKER_CONFIG="$base/docker"
unset DOCKER_HOST DOCKER_CONTEXT
docker context create cairn-remote-ci --docker "host=ssh://$user@127.0.0.1:$docker_port"
export DOCKER_CONTEXT=cairn-remote-ci
docker info >/dev/null
printf 'integration-only passphrase\n' > "$base/passphrase"
BORG_KEYS_DIR="$base/keys" BORG_SECURITY_DIR="$base/init-security" BORG_CACHE_DIR="$base/init-cache" \
  BORG_PASSPHRASE='integration-only passphrase' borg init --encryption=repokey "$base/repo"
export CAIRN_REMOTE_FIXTURE="$base"
export CAIRN_REMOTE_REPOSITORY="ssh://$user@$gateway:$borg_port$base/repo"
export CAIRN_REMOTE_REQUIRED=1
make remote-docker-integration-test
