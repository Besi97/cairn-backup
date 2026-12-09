# Back up a Docker named volume

For a local Docker helper, run Cairn on the Docker host with access to its local Unix socket. A Unix
socket can be forwarded or mounted from another machine: it does **not** prove
that Docker resolves bind paths on the same filesystem. Before enabling this
feature, verify that the daemon is trusted and resolves every repository,
credential, and client-state path to the same host files, then explicitly set
`CAIRN_DOCKER_TRUST_SHARED_PATHS=1` for Cairn. Do not set it for a forwarded
socket or an unverified Docker Desktop/remote daemon. The Docker
CLI and the selected Cairn image must be available there. The helper runs with
the host Cairn process's numeric UID and primary GID; that user must be able to
read the volume and access the repository and credentials. Supplementary groups
are not passed to the container; grant access through the primary GID or UID.
Docker access is privileged: only grant it to trusted users.

## Remote Docker context

Remote Docker support is experimental. CI exercises an SSH context and a
separate SSH Borg endpoint on a single Linux runner, including a fresh-volume
restore; it does not cover every multi-host setup. Test your own backup and
restore before relying on it.
The client and daemon share the runner filesystem in this fixture, so it does
not prove filesystem separation or that daemon-host paths are inaccessible
from the client.

The remote integration fixture in `cli/scripts/test-remote-docker.sh` is intended
for a disposable Linux CI runner with a local Docker daemon, Borg, OpenSSH
server, Python, and passwordless sudo. It generates separate short-lived SSH
keys and host keys for a loopback Docker context and a Borg repository reachable
from the Docker bridge. The Borg listener binds all interfaces; run it only on
an isolated runner. Docker SSH access grants host-level control. The fixture
stores credentials under a temporary directory, does not upload them, and stops
its SSH servers and removes the directory on exit. The Docker client verifies
the generated Docker host key; the helper separately verifies the Borg host key,
including a negative mismatch test. `make remote-docker-integration-test`
requires the fixture variables and fails if the test is skipped.

Docker discovery, `docker_exec`, and volume workflows use the Docker CLI's
selected context and its normal `DOCKER_CONTEXT` and `DOCKER_HOST` precedence.
Secure and authenticate the Docker connection and daemon yourself; Cairn does
not validate Docker's SSH host keys or TLS configuration. Docker access grants
privileged control of that daemon.

For a helper on a different daemon host, configure `docker_remote` **once on
the repository**, not on each workflow task. Only SSH Borg repositories are
supported in this mode. Provision every path on the Docker daemon host; none
is read from or copied from the Cairn client. Paths must be absolute and must
exist before the run. Choose a numeric UID and GID that can read the volume,
credentials and keys and write the security and cache directories.

```yaml
repositories:
  backup:
    location: "backup@example.net:repo"
    identity_file: /client/ssh-identity  # for ordinary client-side operations
    passphrase_file: /client/passphrase
    docker_remote:
      identity_file: /srv/cairn/identity
      known_hosts_file: /srv/cairn/known_hosts
      passphrase_file: /srv/cairn/passphrase
      keys_dir: /srv/cairn/borg/keys
      security_dir: /srv/cairn/borg/security
      cache_dir: /srv/cairn/borg/cache
      uid: 1000
      gid: 1000
```

The helper uses strict host-key verification against the mapped known-hosts
file and its mapped identity. Persist the Borg keys and security directories
across runs; the cache can be rebuilt. The image can read all files in the keys
directory; use a dedicated directory and trusted image. The client-side paths
above remain for non-Docker operations and are not sent to the helper.
Provisioning and protecting the remote files is the operator's responsibility.
The helper uses the daemon host's `/etc/passwd` for SSH's numeric-user lookup.
For each volume task Cairn captures the selected Docker context name or
`DOCKER_HOST` before discovery and uses it throughout that task, including
cleanup. A context name does not freeze its definition: changing its endpoint
or TLS material can redirect later actions, including cleanup. The operator
must not edit or replace the context, endpoint, or TLS material during the run
or recovery; Cairn does not prevent or detect such changes. Selection is per
volume task, not a workflow-wide lock on Docker configuration.
Avoid embedding passwords or query credentials in `DOCKER_HOST`; such endpoints
are rejected. Configure Docker transport authentication separately.

```yaml
version: 1
repositories:
  backup:
    location: /srv/borg/repository
    passphrase_file: /etc/cairn/repository-passphrase
workflows:
  volumes:
    cron: "0 3 * * *"
    stages:
      - tasks:
          - type: docker_volume_backup
            repository: backup
            volume: application-data
            archive_prefix: application
            exclude: ["*.tmp"]
            stop_containers: ["application", "worker"]
```

Use an existing named volume. By default the helper uses the official
`ghcr.io/besi97/cairn-backup:v<VERSION>` image matching the running Cairn
release, never `latest`. Development or unversioned builds must set `image`
explicitly. Set `image` to override the default with a trusted compatible
Cairn image, including a digest-pinned image; it must support the same helper
protocol. Exactly one of `archive_prefix` and `archive_name` is required.
`lock_wait` and `exclude` have the same meaning as for a normal backup. The
same stage may contain at most one Docker volume task; use separate stages.
The volume root is archived as `.`; no other workflow tasks are sent to the helper.
The volume is mounted read-only, without a staging copy. Optionally,
`stop_containers` names an explicit list of up to 16 containers to stop before backup.
Alternatively set `auto_stop: true` instead of `stop_containers` to discover
running, unpaused consumers of the selected volume at execution time, including
read-only mounts. Consumers observed paused during discovery or the final
recheck are reported and skipped; the backup continues. The default is not to
stop any containers.
Names are resolved once to Docker IDs. Cairn skips containers observed stopped
and attempts to restart only those whose stop request succeeded. Restart
and helper removal are task cleanup, even after failure or cancellation; a
failed stop skips the backup and attempts to restart earlier successful stops.
Each restart attempt has its own 10-second deadline. Cleanup errors are
reported separately from the backup task outcome and fail the workflow. A failure or
ambiguous result may require manual recovery below.

**This is not a snapshot:** other containers, host processes, or external
actors can still start or restart containers, write to the volume, or change
mounts and container state after discovery or during the backup, including
unpausing a skipped consumer. For both explicit and automatic stops, state
checks and Docker stop requests are not atomic. Docker may report a successful
stop even if another actor already stopped the container; Cairn may then restart
it. If another actor pauses a container after the final check, Docker stop may
resume and stop it. **Coordinate stack state changes during backup**, and arrange
application-level quiescence if required.

Run `cairn volume consumers application-data` to list attached containers,
including stopped containers, with their state, mount mode and destination.
In the TUI, select the volume task and press `v` to discover consumers in its
inspector. Discovery requires access to the selected Docker daemon.
Results are a momentary view, not a lock or consistency guarantee; containers
and mounts may change immediately afterward. Discovery neither stops containers
nor prevents backing up a shared volume. A failure does not establish that the
volume has no consumers.

The TUI task inspector shows configured settings. The start confirmation shows
the volume, repository, prepared image and archive. Progress identifies the
volume task; helper cleanup is part of that task, not a separate `finally`
task or progress event.
Removal can fail or be uncertain; use the CLI for diagnostics and recovery.
When Cairn detects a potentially retained helper intent, the TUI completion
message points to the recovery steps below, including after cancellation.
The confirmation waits for point-in-time auto-stop matches or a discovery error.
The run distinguishes discovered candidates, skipped paused consumers and
successful stop requests. A successful request does not prove another actor
didn't change the container immediately beforehand. Neither discovery prevents
subsequent external changes.

Docker can automatically create a missing named volume during container
creation, including with `volume-nocopy`. Cairn inspects first, but this cannot
atomically prevent deletion and recreation between inspection and creation.
**Operators must not remove, prune, or recreate the selected volume during
backup.** If they do, the backup can contain an empty or wrong volume. Cairn
does not prevent this race.

Local repositories are mounted read-write. Passphrase files and SSH identity
files are mounted read-only. SSH repositories require `identity_file` and the
host user's `~/.ssh/known_hosts`; host keys are checked strictly. Agent
forwarding, `BORG_PASSCOMMAND`, inherited passphrase descriptors, `BORG_RSH`
and `BORG_KEY_FILE` are rejected rather than interpreted inside the helper.
Borg keys, security state and cache directories are mounted from the host,
including explicit `BORG_KEYS_DIR`, `BORG_SECURITY_DIR`, and `BORG_CACHE_DIR`
paths. All Cairn processes coordinating the same configuration must use the
same persistent `XDG_STATE_HOME` (or home directory) and lock environment.
Changing or unsetting that location can hide an existing intent. Non-Docker
workflows without a configured state location retain their previous behavior,
so they cannot discover markers left under a different environment.
The image is trusted with the volume, passphrase, SSH identity and client state.
The entire Borg keys directory is mounted **read-only**, not filtered by
repository, so the image can read unrelated keys. Use a dedicated account and
keys directory and a trusted, pinned image to limit exposure.

## Recovery after uncertain cleanup

An interrupted host or Docker failure can leave a helper running. Cairn fails
closed rather than starting the same workflow or a replacement agent while an
intent remains or cannot be inspected. Stop the affected agent and ensure no
other Cairn process is running the workflow. Use the same state environment as
the affected run: the state directory is `XDG_STATE_HOME` if absolute, otherwise
`$HOME/.local/state` (with an absolute `HOME`). Inspect its
`cairn-helper-intents/` directory. Legacy markers contain the generated helper
name. For configured stop targets, a version 1 JSON marker also records the
helper name and lifecycle and the resolved container IDs and states. An
inaccessible, empty or incomplete marker may not identify all affected
containers. Never treat a partial name or ID as an identity.

New records also contain `docker_context` when a named context was selected,
or `docker_host_sha256` when `DOCKER_HOST` selected the endpoint. The hash is
over the exact `DOCKER_HOST` value and is not a connection string. Compare it
locally with `printf %s "$DOCKER_HOST" | sha256sum` without printing credentials.
The context name does not prove its configuration is unchanged: verify its
endpoint and authentication before acting, and keep them unchanged throughout
recovery. Older or incomplete markers may not
record either field. In that case establish the original daemon independently;
do not assume the currently selected context is the correct one.

States `stop_requested` and `restart_requested` mean the result is unknown,
not that the action succeeded or failed. `stopped` means Cairn recorded a
successful stop request, not proof that it caused the stop; `restarted` means
it recorded a successful restart request.
`initially_stopped` was not stopped by this run. `skipped` means an auto-stop
candidate was paused or stopped on recheck and no stop was requested by Cairn.
A crash between a Docker
action and its durable record can leave even the preceding state stale. Check
Docker and application state, including the actions of other actors, before
deciding what to do. Cairn never replays a stale marker automatically.

For a reliably identified helper, use `docker inspect` and remove that exact
container with `docker rm -f NAME` if it exists. Only remove its marker after
Docker confirms the helper is absent and all target containers have been
investigated and safely restored as appropriate. If the marker cannot be read or the
helper cannot be identified, keep the marker: investigate permissions, Cairn
diagnostics and Docker's container list (`docker ps -a --no-trunc`) to establish
what happened. A failed intent persistence occurs before helper creation for
that attempt, but marker contents alone do not establish its history. If Docker
cannot be contacted or absence cannot be established, do not remove the marker
or restart the workflow. Keep unrelated markers and containers intact.
